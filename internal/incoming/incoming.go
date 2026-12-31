// Package incoming finds work on the remote that the current branch does not
// have yet: teammates' unmerged branches, and newer commits on the default branch.
//
// "Not merged" is decided by content, not by commit hash. Squash and rebase
// merges give merged work new hashes, so hashes alone would keep reporting a
// branch after it landed. Instead each branch is merged in memory, and only what
// that merge would change is reported.
package incoming

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/gitctx"
)

const (
	remote = "origin"

	// Fetched branches are kept apart from the user's refs/remotes. Moving those
	// in the background would defeat the protection of push --force-with-lease.
	refBase  = "refs/ctx/HEAD" // the remote's default branch
	refHeads = "refs/ctx/heads/"

	maxAge      = 30 * 24 * time.Hour
	maxBranches = 50
	parallel    = 8
)

// Change is work on one remote branch that affects the requested paths.
type Change struct {
	Branch    string // empty for the default branch
	Author    string // of the latest commit
	When      time.Time
	Base, Tip string // commits; "git diff Base...Tip" shows the branch's own work
	Files     []string
	Conflicts []string // the subset of Files that conflicts with the current HEAD
	Decisions []decision.Decision
}

type Report struct {
	Changes []Change
	Notes   []string // anything that makes the report incomplete
}

// HasRemote reports whether there is a remote to compare with.
func HasRemote(ctx context.Context, repo *gitctx.Repo) bool {
	_, err := gitctx.Run(ctx, repo.Root, nil, "remote", "get-url", remote)
	return err == nil
}

// Fetched reports whether a fetch has ever succeeded.
func Fetched(ctx context.Context, repo *gitctx.Repo) bool {
	_, err := gitctx.Run(ctx, repo.Root, nil, "rev-parse", "-q", "--verify", refBase)
	return err == nil
}

// Fetch updates the private copy of the remote's branches. It never prompts.
func Fetch(ctx context.Context, repo *gitctx.Repo) error {
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS_REQUIRE=never"}
	_, err := gitctx.Run(ctx, repo.Root, env,
		"-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--refmap=", // do not also update refs/remotes
		remote, "+HEAD:"+refBase, "+refs/heads/*:"+refHeads+"*")
	return err
}

// Find compares HEAD with the last fetched state. known holds the IDs of
// decisions already in the working tree, which are not reported again.
func Find(ctx context.Context, repo *gitctx.Repo, paths []string, known map[string]bool) (*Report, error) {
	f := &finder{ctx: ctx, root: repo.Root, paths: paths, known: known}
	var err error
	if f.head, err = f.git("rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return nil, err
	}
	if f.base, err = f.git("rev-parse", "--verify", refBase+"^{commit}"); err != nil {
		return nil, err
	}

	// Simulated merges write objects. Send them to a scratch directory so that
	// the user's repository does not accumulate garbage.
	objects, err := f.git("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp("", "ctx-objects")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	f.env = []string{"GIT_OBJECT_DIRECTORY=" + scratch, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects}

	branches, report, err := f.branches(repo.Branch)
	if err != nil {
		return nil, err
	}
	results := make([]*Change, len(branches))
	errs := make([]error, len(branches))
	limit := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, b := range branches {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			results[i], errs[i] = f.inspect(b)
		})
	}
	wg.Wait()
	for i, c := range results {
		if errs[i] != nil {
			name := branches[i].Branch
			if name == "" {
				name = "the default branch"
			}
			report.Notes = append(report.Notes, fmt.Sprintf("could not compare with %q: %v", name, errs[i]))
		} else if c != nil {
			report.Changes = append(report.Changes, *c)
		}
	}
	return report, nil
}

type finder struct {
	ctx        context.Context
	root       string
	env        []string
	head, base string
	paths      []string
	known      map[string]bool
}

func (f *finder) git(args ...string) (string, error) {
	return gitctx.Run(f.ctx, f.root, f.env, args...)
}

// branches lists what to inspect: the default branch if HEAD is behind it, then
// recent branches that neither it nor HEAD contains. The user's own branch is
// left out, as its pushed copy is only an older version of their work.
func (f *finder) branches(current string) ([]Change, *Report, error) {
	const format = "--format=%(objectname)%00%(refname)%00%(committerdate:unix)%00%(authorname)"
	report := &Report{}
	var list []Change

	base, err := f.git("for-each-ref", format, "--no-merged="+f.head, refBase)
	if err != nil {
		return nil, nil, err
	}
	heads, err := f.git("for-each-ref", format, "--sort=-committerdate",
		"--no-merged="+f.head, "--no-merged="+f.base, refHeads)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	old, extra := 0, 0
	for _, line := range strings.Split(base+"\n"+heads, "\n") {
		if line == "" {
			continue
		}
		field := strings.SplitN(line, "\x00", 4)
		if len(field) != 4 {
			return nil, nil, fmt.Errorf("unexpected for-each-ref output %q", line)
		}
		unix, err := strconv.ParseInt(field[2], 10, 64)
		if err != nil {
			return nil, nil, err
		}
		c := Change{Tip: field[0], Base: f.base, When: time.Unix(unix, 0), Author: field[3]}
		if field[1] == refBase {
			c.Base = f.head
			list = append(list, c)
			continue
		}
		c.Branch = strings.TrimPrefix(field[1], refHeads)
		switch {
		case c.Branch == current || seen[c.Tip]:
		case time.Since(c.When) > maxAge:
			old++
		case len(seen) >= maxBranches:
			extra++
		default:
			seen[c.Tip] = true
			list = append(list, c)
		}
	}
	if old > 0 {
		report.Notes = append(report.Notes, fmt.Sprintf("%d unmerged branches with no commits in 30 days were not checked", old))
	}
	if extra > 0 {
		report.Notes = append(report.Notes, fmt.Sprintf("only the %d most recent unmerged branches were checked; %d were not", maxBranches, extra))
	}
	return list, report, nil
}

// inspect returns nil if c would bring nothing relevant.
func (f *finder) inspect(c Change) (*Change, error) {
	// Measure a branch against the default branch, not HEAD. Otherwise, when HEAD
	// is behind, everything merged since would be blamed on every newer branch.
	merged, _, err := f.merge(c.Base, c.Tip)
	if err != nil {
		return nil, err
	}
	files, decisionFiles, err := f.changed(c.Base, merged)
	if err != nil {
		return nil, err
	}
	for _, p := range decisionFiles {
		data, err := f.git("cat-file", "blob", merged+":"+p)
		if err != nil {
			return nil, err
		}
		d, err := decision.Parse(path.Base(p), []byte(data))
		if err != nil || f.known[d.ID] {
			continue // a malformed file is its branch's problem, reported once merged
		}
		for _, q := range f.paths {
			if d.AppliesTo(q) {
				c.Decisions = append(c.Decisions, d)
				break
			}
		}
	}
	if len(files) > 0 {
		ours, conflicts, err := f.merge(f.head, c.Tip)
		if err != nil {
			return nil, err
		}
		// HEAD may already have the work, for example by cherry-pick.
		missing, _, err := f.changed(f.head, ours)
		if err != nil {
			return nil, err
		}
		files = intersect(files, missing)
		c.Conflicts = intersect(files, conflicts)
	}
	if len(files) > 0 && c.Branch != "" {
		for _, target := range []string{f.base, f.head} {
			landed, err := f.landed(target, c.Tip, files)
			if err != nil {
				return nil, err
			}
			if landed {
				files, c.Conflicts = nil, nil
				break
			}
		}
	}
	c.Files = files
	if len(c.Files) == 0 && len(c.Decisions) == 0 {
		return nil, nil
	}
	return &c, nil
}

// merge merges theirs into ours in memory. It touches no ref, index or file.
func (f *finder) merge(ours, theirs string) (tree string, conflicts []string, err error) {
	out, err := f.git("merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", ours, theirs)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1 means conflicts
		return "", nil, err
	}
	parts := strings.Split(strings.TrimRight(out, "\x00"), "\x00")
	return parts[0], parts[1:], nil
}

// changed lists the requested files that differ between two trees, and the
// decision files that the second one adds. A rename counts as both names.
func (f *finder) changed(from, to string) (files, decisionFiles []string, err error) {
	out, err := f.git("diff-tree", "-r", "--no-renames", "--name-status", "-z", from, to)
	if err != nil {
		return nil, nil, err
	}
	parts := strings.Split(strings.TrimRight(out, "\x00"), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		status, name := parts[i], parts[i+1]
		if path.Dir(name) == decision.Dir && path.Ext(name) == ".json" {
			if status == "A" {
				decisionFiles = append(decisionFiles, name)
			}
			continue
		}
		for _, q := range f.paths {
			if q == "." || name == q || strings.HasPrefix(name, q+"/") {
				files = append(files, name)
				break
			}
		}
	}
	return files, decisionFiles, nil
}

// landed detects work that target took by squash, rebase or cherry-pick and has
// edited again since, which a simulated merge alone would call a conflict. It
// looks for tip's patches, whole or commit by commit, among target's commits.
func (f *finder) landed(target, tip string, files []string) (bool, error) {
	fork, err := f.git("merge-base", target, tip)
	if err != nil {
		return false, err
	}
	commits := func(tip string) (map[string]bool, error) {
		args := []string{"log", "-p", "--no-merges", "--full-diff", "--no-ext-diff", "--no-textconv", fork + ".." + tip, "--"}
		for _, file := range files {
			args = append(args, ":(literal)"+file)
		}
		return f.patchIDs(args...)
	}
	theirs, err := commits(target)
	if err != nil || len(theirs) == 0 {
		return false, err
	}
	whole, err := f.patchIDs("diff-tree", "-p", fork, tip)
	if err != nil {
		return false, err
	}
	if len(whole) > 0 && subset(whole, theirs) {
		return true, nil
	}
	each, err := commits(tip)
	if err != nil {
		return false, err
	}
	return len(each) > 0 && subset(each, theirs), nil
}

// patchIDs hashes the patches that a git command prints, ignoring line numbers.
func (f *finder) patchIDs(args ...string) (map[string]bool, error) {
	patches, err := f.git(args...)
	if err != nil {
		return nil, err
	}
	out, err := gitctx.RunInput(f.ctx, f.root, f.env, patches+"\n", "patch-id", "--stable")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if id, _, ok := strings.Cut(line, " "); ok {
			ids[id] = true
		}
	}
	return ids, nil
}

func subset(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func intersect(a, b []string) []string {
	in := map[string]bool{}
	for _, s := range b {
		in[s] = true
	}
	var both []string
	for _, s := range a {
		if in[s] {
			both = append(both, s)
		}
	}
	return both
}
