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
	"slices"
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
	refHeads = "refs/ctx/branches/"
	refAll   = "refs/ctx/"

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
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS_REQUIRE=never", "GCM_INTERACTIVE=never"}
	out, err := gitctx.Run(ctx, repo.Root, env, "ls-remote", remote, "HEAD", "refs/heads/*")
	if err != nil {
		return err
	}
	want := map[string]bool{}
	var refspecs strings.Builder
	for _, line := range strings.Split(out, "\n") {
		_, ref, _ := strings.Cut(line, "\t")
		local := refBase
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			local = refHeads + encodeBranch(name)
		} else if ref != "HEAD" {
			continue
		}
		want[local] = true
		fmt.Fprintf(&refspecs, "+%s:%s\n", ref, local)
	}
	if !want[refBase] {
		return errors.New("the remote has no default branch")
	}

	// Delete before fetching: a stale "a" would stand in the way of a new "a/b".
	have, err := gitctx.Run(ctx, repo.Root, nil, "for-each-ref", "--format=%(refname)", refAll)
	if err != nil {
		return err
	}
	var deletes strings.Builder
	for _, ref := range strings.Split(have, "\n") {
		if ref != "" && !want[ref] {
			fmt.Fprintf(&deletes, "delete %s\n", ref)
		}
	}
	if deletes.Len() > 0 {
		if _, err := gitctx.RunInput(ctx, repo.Root, nil, deletes.String(), "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	_, err = gitctx.RunInput(ctx, repo.Root, env, refspecs.String(),
		"-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--refmap=", // do not also update refs/remotes
		"--stdin", remote)
	return err
}

// encodeBranch turns a branch name into a ref name that is distinct on every file
// system. Git stores refs as files, so on macOS and Windows "Fix" and "fix" would
// overwrite each other, and Windows cannot store names such as "aux".
func encodeBranch(name string) string {
	var b strings.Builder
	b.WriteByte('_') // no path component is then a reserved name
	for _, c := range []byte(name) {
		switch {
		case c == '/':
			b.WriteString("/_")
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "=%02x", c)
		}
	}
	return b.String()
}

func decodeBranch(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		p = strings.TrimPrefix(p, "_")
		var b strings.Builder
		for j := 0; j < len(p); j++ {
			if p[j] == '=' && j+2 < len(p) {
				if v, err := strconv.ParseUint(p[j+1:j+3], 16, 8); err == nil {
					b.WriteByte(byte(v))
					j += 2
					continue
				}
			}
			b.WriteByte(p[j])
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, "/")
}

// Cache remembers simulated merges. Entries never go stale, because they are
// keyed by commit hashes. The zero value is ready to use.
type Cache struct {
	mu     sync.Mutex
	merges map[[2]string]*Effect
}

const maxCached = 2000

// Effect is what merging one commit into another would do.
type Effect struct {
	Files     []string // that change; a rename counts as both names
	Conflicts []string
	Decisions []decision.Decision // that are added
}

// Effect merges theirs into ours in memory.
func (cache *Cache) Effect(ctx context.Context, root, ours, theirs string) (*Effect, error) {
	f, closeFinder, err := cache.open(ctx, root)
	if err != nil {
		return nil, err
	}
	defer closeFinder()
	return f.merge(ours, theirs)
}

// open returns a finder whose simulated merges write their objects to a scratch
// directory, so that the user's repository does not accumulate garbage.
func (cache *Cache) open(ctx context.Context, root string) (*finder, func(), error) {
	f := &finder{cache: cache, ctx: ctx, root: root}
	objects, err := f.git("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, nil, err
	}
	scratch, err := os.MkdirTemp("", "ctx-objects")
	if err != nil {
		return nil, nil, err
	}
	f.env = []string{"GIT_OBJECT_DIRECTORY=" + scratch, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects}
	return f, func() { os.RemoveAll(scratch) }, nil
}

// Find compares HEAD with the last fetched state. known holds the IDs of
// decisions already in the working tree, which are not reported again.
func (cache *Cache) Find(ctx context.Context, repo *gitctx.Repo, paths []string, known map[string]bool) (*Report, error) {
	f, closeFinder, err := cache.open(ctx, repo.Root)
	if err != nil {
		return nil, err
	}
	defer closeFinder()
	f.paths, f.known = paths, known
	if f.head, err = f.git("rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return nil, err
	}
	if f.base, err = f.git("rev-parse", "--verify", refBase+"^{commit}"); err != nil {
		return nil, err
	}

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
	cache      *Cache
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
		c.Branch = decodeBranch(strings.TrimPrefix(field[1], refHeads))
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
	effect, err := f.merge(c.Base, c.Tip)
	if err != nil {
		return nil, err
	}
	for _, d := range effect.Decisions {
		if !f.known[d.ID] && slices.ContainsFunc(f.paths, d.AppliesTo) {
			c.Decisions = append(c.Decisions, d)
		}
	}
	for _, name := range effect.Files {
		if slices.ContainsFunc(f.paths, func(q string) bool {
			return q == "." || name == q || strings.HasPrefix(name, q+"/")
		}) {
			c.Files = append(c.Files, name)
		}
	}
	if len(c.Files) > 0 {
		// HEAD may already have the work, for example by cherry-pick.
		onHead, err := f.merge(f.head, c.Tip)
		if err != nil {
			return nil, err
		}
		c.Files = intersect(c.Files, onHead.Files)
		c.Conflicts = intersect(c.Files, onHead.Conflicts)
	}
	if len(c.Files) > 0 && c.Branch != "" {
		for _, target := range []string{f.base, f.head} {
			landed, err := f.landed(target, c.Tip, c.Files)
			if err != nil {
				return nil, err
			}
			if landed {
				c.Files, c.Conflicts = nil, nil
				break
			}
		}
	}
	if len(c.Files) == 0 && len(c.Decisions) == 0 {
		return nil, nil
	}
	return &c, nil
}

// merge merges theirs into ours in memory. It touches no ref, index or file.
func (f *finder) merge(ours, theirs string) (*Effect, error) {
	key := [2]string{ours, theirs}
	f.cache.mu.Lock()
	m := f.cache.merges[key]
	f.cache.mu.Unlock()
	if m != nil {
		return m, nil
	}

	out, err := f.git("merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", ours, theirs)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1 means conflicts
		return nil, err
	}
	parts := splitNul(out)
	if len(parts) == 0 {
		return nil, errors.New("git merge-tree printed nothing")
	}
	tree := parts[0]
	m = &Effect{Conflicts: parts[1:]}

	if out, err = f.git("diff-tree", "-r", "--no-renames", "--name-status", "-z", ours, tree); err != nil {
		return nil, err
	}
	parts = splitNul(out)
	var added []string
	for i := 0; i+1 < len(parts); i += 2 {
		status, name := parts[i], parts[i+1]
		if path.Dir(name) != decision.Dir || path.Ext(name) != ".json" {
			m.Files = append(m.Files, name)
		} else if status == "A" {
			added = append(added, name)
		}
	}
	if m.Decisions, err = f.readDecisions(tree, added); err != nil {
		return nil, err
	}

	f.cache.mu.Lock()
	defer f.cache.mu.Unlock()
	if f.cache.merges == nil || len(f.cache.merges) >= maxCached {
		f.cache.merges = map[[2]string]*Effect{}
	}
	f.cache.merges[key] = m
	return m, nil
}

// readDecisions skips malformed files: they are their branch's problem, and are
// reported once they are merged.
func (f *finder) readDecisions(tree string, names []string) ([]decision.Decision, error) {
	var input strings.Builder
	var asked []string
	for _, n := range names {
		if !strings.Contains(n, "\n") {
			asked = append(asked, n)
			fmt.Fprintf(&input, "%s:%s\n", tree, n)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	out, err := gitctx.RunInput(f.ctx, f.root, f.env, input.String(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	var found []decision.Decision
	for _, name := range asked {
		header, rest, _ := strings.Cut(out, "\n") // "<hash> blob <size>"
		size, err := strconv.Atoi(header[strings.LastIndexByte(header, ' ')+1:])
		if err != nil {
			return nil, fmt.Errorf("unexpected git cat-file output %q", header)
		}
		size = min(size, len(rest)) // the last newline of the output is trimmed
		if d, err := decision.Parse(path.Base(name), []byte(rest[:size])); err == nil {
			found = append(found, d)
		}
		out = strings.TrimPrefix(rest[size:], "\n")
	}
	return found, nil
}

func splitNul(s string) []string {
	if s = strings.TrimRight(s, "\x00"); s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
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
