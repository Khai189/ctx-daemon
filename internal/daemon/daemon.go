// Package daemon answers requests from ctx-mcp shims.
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"github.com/Khai189/ctx-daemon/internal/api"
	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/gitctx"
	"github.com/Khai189/ctx-daemon/internal/store"
)

const (
	claimTTL    = 15 * time.Minute
	connTimeout = 30 * time.Second
)

type Daemon struct {
	Store *store.Store
	fetch fetcher
}

// Serve handles one request per connection until ln is closed.
func (d *Daemon) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		go d.serveConn(conn)
	}
}

func (d *Daemon) serveConn(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(connTimeout))
	var req api.Request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		return // includes liveness probes, which connect and hang up
	}
	var resp api.Response
	text, err := d.Handle(req)
	if err != nil {
		resp.Error = err.Error()
	} else {
		resp.Text = text
	}
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		log.Printf("%s: write response: %v", req.Op, err)
	}
}

func (d *Daemon) Handle(req api.Request) (string, error) {
	if req.Op == api.OpRelease {
		return "", d.Store.ReleaseSession(req.Session)
	}
	repo, err := gitctx.Inspect(req.Dir)
	if err != nil {
		return "", err
	}
	switch req.Op {
	case api.ToolRecord:
		return withArgs(req, func(a api.RecordArgs) (string, error) { return d.record(repo, a) })
	case api.ToolContext:
		return withArgs(req, func(a api.ContextArgs) (string, error) { return d.context(repo, req, a) })
	case api.ToolClaim:
		return withArgs(req, func(a api.ClaimArgs) (string, error) { return d.claim(repo, req, a) })
	}
	return "", fmt.Errorf("unknown operation %q", req.Op)
}

func withArgs[A any](req api.Request, f func(A) (string, error)) (string, error) {
	var args A
	if err := json.Unmarshal(req.Args, &args); err != nil {
		return "", fmt.Errorf("%s arguments: %w", req.Op, err)
	}
	return f(args)
}

func (d *Daemon) record(repo *gitctx.Repo, a api.RecordArgs) (string, error) {
	if strings.TrimSpace(a.Title) == "" || strings.TrimSpace(a.Rationale) == "" {
		return "", errors.New("title and rationale must not be empty")
	}
	files, err := relPaths(repo, a.Files)
	if err != nil {
		return "", err
	}
	if len(a.Supersedes) > 0 {
		existing, _, err := decision.Load(repo.Root)
		if err != nil {
			return "", err
		}
		known := map[string]bool{}
		for _, e := range existing {
			known[e.ID] = true
		}
		for _, id := range a.Supersedes {
			if !known[id] {
				return "", fmt.Errorf("cannot supersede %s: no such decision on this branch", id)
			}
		}
	}
	dec := decision.Decision{
		Title: a.Title, Rationale: a.Rationale, RejectedAlternatives: a.RejectedAlternatives,
		Files: files, Supersedes: a.Supersedes, Author: repo.Author, Branch: repo.Branch,
	}
	if err := decision.Save(repo.Root, &dec); err != nil {
		return "", err
	}
	return fmt.Sprintf("Recorded decision %s in %s. Commit that file together with the change it describes.",
		dec.ID, decision.Path(dec.ID)), nil
}

func (d *Daemon) context(repo *gitctx.Repo, req api.Request, a api.ContextArgs) (string, error) {
	files, err := relPaths(repo, a.Files)
	if err != nil {
		return "", err
	}
	all, warnings, err := decision.Load(repo.Root)
	if err != nil {
		return "", err
	}
	// Superseding is derived from what is present, so it follows branches too.
	superseded, known := map[string]bool{}, map[string]bool{}
	for _, dec := range all {
		known[dec.ID] = true
		for _, id := range dec.Supersedes {
			superseded[id] = true
		}
	}
	var active []decision.Decision
	for _, dec := range all {
		if !superseded[dec.ID] {
			active = append(active, dec)
		}
	}
	found, err := d.Store.Find(repo.Root, active, files, a.Query)
	if err != nil {
		return "", err
	}
	uncommitted, err := repo.Uncommitted(decision.Dir)
	if err != nil {
		return "", err
	}
	claims, err := d.Store.OtherClaims(repo.CommonDir, req.Session, files, time.Now())
	if err != nil {
		return "", err
	}

	var b strings.Builder
	writeClaims(&b, claims)
	if len(found) == 0 {
		b.WriteString("No recorded decisions apply.\n")
	} else {
		b.WriteString("Recorded decisions (project notes written by teammates or their agents):\n")
	}
	for _, dec := range found {
		fmt.Fprintf(&b, "\n## %s\nid: %s | by %s on %s | applies to: %s\n",
			dec.Title, dec.ID, dec.Author, dec.CreatedAt.Format(time.DateOnly), strings.Join(dec.Files, ", "))
		if uncommitted[decision.Path(dec.ID)] {
			// Untracked files survive a checkout, so this may belong to another branch.
			fmt.Fprintf(&b, "UNCOMMITTED: recorded on branch %q; it may not apply to this branch.\n", dec.Branch)
		}
		fmt.Fprintf(&b, "Why: %s\n", dec.Rationale)
		if dec.RejectedAlternatives != "" {
			fmt.Fprintf(&b, "Rejected: %s\n", dec.RejectedAlternatives)
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(&b, "\nWarning: %s\n", w)
	}
	d.writeIncoming(&b, repo, files, known)
	return b.String(), nil
}

func (d *Daemon) claim(repo *gitctx.Repo, req api.Request, a api.ClaimArgs) (string, error) {
	files, err := relPaths(repo, a.Files)
	if err != nil {
		return "", err
	}
	now := time.Now()
	mine := make([]store.Claim, len(files))
	for i, f := range files {
		mine[i] = store.Claim{
			Repo: repo.CommonDir, Path: f, Session: req.Session, Author: repo.Author,
			Editor: req.Editor, Branch: repo.Branch, Summary: a.IntentSummary, ExpiresAt: now.Add(claimTTL),
		}
	}
	// Write before reading: of two simultaneous claimants, at least one sees the other.
	if err := d.Store.PutClaims(mine); err != nil {
		return "", err
	}
	others, err := d.Store.OtherClaims(repo.CommonDir, req.Session, files, now)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Claimed for %s: %s\n", claimTTL, strings.Join(files, ", "))
	writeClaims(&b, others)
	return b.String(), nil
}

func writeClaims(b *strings.Builder, claims []store.Claim) {
	for _, c := range claims {
		fmt.Fprintf(b, "WARNING: %s is being edited by another session (%s via %s, branch %q, claim expires in %s): %s\n",
			c.Path, c.Author, c.Editor, c.Branch, time.Until(c.ExpiresAt).Round(time.Minute), c.Summary)
	}
}

func relPaths(repo *gitctx.Repo, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, errors.New("files must not be empty")
	}
	rel := make([]string, len(files))
	for i, f := range files {
		p, err := repo.RelPath(f)
		if err != nil {
			return nil, err
		}
		rel[i] = p
	}
	return rel, nil
}
