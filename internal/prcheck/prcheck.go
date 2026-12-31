// Package prcheck finds decisions in other open pull requests that concern the
// same files as a given one. Git merges such pull requests without complaint when
// they change different lines, even if their decisions contradict each other.
package prcheck

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/gitctx"
	"github.com/Khai189/ctx-daemon/internal/incoming"
)

const (
	maxPullRequests = 100 // that are compared
	maxListed       = 20  // in one comment
	maxText         = 500 // characters of each rationale
)

// GitHub runs the gh command, with optional standard input.
type GitHub func(ctx context.Context, input string, args ...string) (string, error)

type PullRequest struct {
	Number int
	Title  string
	Author struct{ Login string }
	Head   string `json:"headRefOid"`
	Base   string `json:"baseRefName"`

	effect *incoming.Effect
}

// Overlap is another pull request that has something to reconcile with ours.
type Overlap struct {
	Other        PullRequest
	Theirs, Ours []Related
}

// Related is a decision in one pull request that concerns the other.
type Related struct {
	decision.Decision
	Changed  []string // files under the decision that the other pull request changes
	Replaces bool     // both pull requests replace the same earlier decision
}

type Report struct {
	Overlaps []Overlap
	Notes    []string
}

// Check compares pull request number with the others that have the same target.
func Check(ctx context.Context, gh GitHub, root string, number int) (*Report, error) {
	const fields = "number,title,author,headRefOid,baseRefName"
	var ours PullRequest
	if err := query(ctx, gh, &ours, "pr", "view", strconv.Itoa(number), "--json", fields); err != nil {
		return nil, err
	}
	var all []PullRequest
	if err := query(ctx, gh, &all, "pr", "list", "--state", "open", "--base", ours.Base,
		"--limit", strconv.Itoa(maxPullRequests+1), "--json", fields); err != nil {
		return nil, err
	}
	report := &Report{}
	if len(all) > maxPullRequests {
		all = all[:maxPullRequests]
		report.Notes = append(report.Notes, fmt.Sprintf("Only the %d newest open pull requests were compared.", maxPullRequests))
	}
	others := slices.DeleteFunc(all, func(p PullRequest) bool { return p.Number == number })

	base, err := fetch(ctx, root, ours, others)
	if err != nil {
		return nil, err
	}
	var cache incoming.Cache
	if ours.effect, err = cache.Effect(ctx, root, base, ours.Head); err != nil {
		return nil, err
	}
	for _, other := range others {
		if other.effect, err = cache.Effect(ctx, root, base, other.Head); err != nil {
			report.Notes = append(report.Notes, fmt.Sprintf("#%d could not be compared.", other.Number))
			continue
		}
		if o := compare(ours, other); len(o.Theirs)+len(o.Ours) > 0 {
			report.Overlaps = append(report.Overlaps, o)
		}
	}
	slices.SortFunc(report.Overlaps, func(a, b Overlap) int { return cmp.Compare(a.Other.Number, b.Other.Number) })
	return report, nil
}

func query(ctx context.Context, gh GitHub, into any, args ...string) error {
	out, err := gh(ctx, "", args...)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(out), into)
}

// fetch gets the commits of all pull requests, including those from forks, and
// returns the target branch's commit. It creates no refs.
func fetch(ctx context.Context, root string, ours PullRequest, others []PullRequest) (string, error) {
	specs := "refs/heads/" + ours.Base + "\n"
	for _, p := range append(others[:len(others):len(others)], ours) {
		specs += fmt.Sprintf("refs/pull/%d/head\n", p.Number)
	}
	args := []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--refmap="}
	// CI usually checks out a single commit, but comparing needs the history.
	shallow, err := gitctx.Run(ctx, root, nil, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", err
	}
	if shallow == "true" {
		args = append(args, "--unshallow")
	}
	if _, err := gitctx.RunInput(ctx, root, nil, specs, append(args, "--stdin", "origin")...); err != nil {
		return "", err
	}
	out, err := gitctx.Run(ctx, root, nil, "ls-remote", "--exit-code", "origin", "refs/heads/"+ours.Base)
	if err != nil {
		return "", err
	}
	base, _, _ := strings.Cut(out, "\t")
	return base, nil
}

func compare(ours, other PullRequest) Overlap {
	return Overlap{Other: other, Theirs: related(other.effect, ours.effect), Ours: related(ours.effect, other.effect)}
}

// related returns the decisions in from that concern to.
func related(from, to *incoming.Effect) []Related {
	var found []Related
	for _, d := range from.Decisions {
		r := Related{Decision: d}
		// A pull request built on the other one already contains its decisions.
		if slices.ContainsFunc(to.Decisions, func(t decision.Decision) bool { return t.ID == d.ID }) {
			continue
		}
		for _, f := range to.Files {
			if d.AppliesTo(f) {
				r.Changed = append(r.Changed, f)
			}
		}
		overlaps := false
		for _, t := range to.Decisions {
			overlaps = overlaps || d.Overlaps(t)
			r.Replaces = r.Replaces || slices.ContainsFunc(d.Supersedes, func(id string) bool { return slices.Contains(t.Supersedes, id) })
		}
		if len(r.Changed) > 0 || overlaps || r.Replaces {
			found = append(found, r)
		}
	}
	return found
}

// Markdown renders the report, or returns "" if there is nothing to reconcile.
func (r *Report) Markdown() string {
	if len(r.Overlaps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("### Decisions to compare with other open pull requests\n\n" +
		"These pull requests concern the same files. Git may merge them without conflicts even if their decisions disagree, so please check before merging.\n")
	for i, o := range r.Overlaps {
		if i == maxListed {
			fmt.Fprintf(&b, "\n%d more pull requests are not shown.\n", len(r.Overlaps)-maxListed)
			break
		}
		fmt.Fprintf(&b, "\n#### #%d %s\n\n", o.Other.Number, plain(o.Other.Title))
		writeRelated(&b, "Decided there", "this pull request changes", o.Theirs)
		writeRelated(&b, "Decided here", fmt.Sprintf("#%d changes", o.Other.Number), o.Ours)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "\n_%s_\n", n)
	}
	return b.String()
}

func writeRelated(b *strings.Builder, where, changes string, related []Related) {
	for _, r := range related {
		fmt.Fprintf(b, "- **%s: %s**\n  %s\n", where, plain(r.Title), plain(r.Rationale))
		if len(r.Changed) > 0 {
			const most = 5
			files := make([]string, 0, most)
			for _, f := range r.Changed[:min(most, len(r.Changed))] {
				files = append(files, plain(f))
			}
			more := ""
			if n := len(r.Changed) - len(files); n > 0 {
				more = fmt.Sprintf(" and %d more", n)
			}
			fmt.Fprintf(b, "  _Covers %s%s, which %s._\n", strings.Join(files, ", "), more, changes)
		}
		if r.Replaces {
			b.WriteString("  _Both pull requests replace the same earlier decision._\n")
		}
	}
}

// plain makes text from a pull request safe to post under the bot's name: no
// formatting, links, images or HTML, and no notifications to mentioned people.
func plain(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText]) + "…"
	}
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == '@' || c == '#':
			b.WriteRune(c)
			b.WriteRune('\u200b') // zero-width space: "@name" and "#1" stay text
		case c == ':':
			b.WriteString(":\u200b") // "https://" stays text
		case strings.ContainsRune("\\`*_{}[]()<>&!|~$", c):
			fmt.Fprintf(&b, "&#%d;", c)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// marker identifies our comment, so that it is updated instead of repeated.
const marker = "<!-- ctx-daemon pr-check -->\n"

// Comment posts or updates the comment on a pull request. With empty text it only
// updates an existing comment, to say that nothing is left.
func Comment(ctx context.Context, gh GitHub, number int, text string) error {
	comments := fmt.Sprintf("repos/{owner}/{repo}/issues/%d/comments", number)
	// Only a bot's comment counts: anyone can write the marker in their own.
	out, err := gh(ctx, "", "api", "--paginate", comments, "--jq",
		`.[] | select(.user.type == "Bot" and (.body | startswith("`+strings.TrimSpace(marker)+`"))) | .id`)
	if err != nil {
		return err
	}
	id, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if text == "" {
		if id == "" {
			return nil
		}
		text = "No open pull request has decisions left to compare with this one.\n"
	}
	body, err := json.Marshal(map[string]string{"body": marker + text})
	if err != nil {
		return err
	}
	if id != "" {
		_, err = gh(ctx, string(body), "api", "--method", "PATCH", "repos/{owner}/{repo}/issues/comments/"+id, "--input", "-")
	} else {
		_, err = gh(ctx, string(body), "api", "--method", "POST", comments, "--input", "-")
	}
	return err
}
