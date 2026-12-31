package incoming

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/gitctx"
)

// team is a bare remote with two clones: mate pushes, and me asks what is incoming.
type team struct {
	*testing.T
	remote, mate, me string
}

func newTeam(t *testing.T) *team {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	tm := &team{t, filepath.Join(dir, "remote"), filepath.Join(dir, "mate"), filepath.Join(dir, "me")}
	tm.git(dir, "init", "-q", "--bare", "-b", "main", tm.remote)
	tm.git(dir, "clone", "-q", tm.remote, tm.mate)
	tm.git(tm.mate, "switch", "-q", "-c", "main")
	var lines string
	for i := range 40 {
		lines += fmt.Sprintf("line %d\n", i+1)
	}
	tm.write(tm.mate, "f.txt", lines)
	tm.write(tm.mate, "g.txt", lines)
	tm.commit(tm.mate, "init")
	tm.git(tm.mate, "push", "-q", "-u", "origin", "main")
	tm.git(dir, "clone", "-q", tm.remote, tm.me)
	return tm
}

func (tm *team) git(dir string, args ...string) string {
	tm.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tm.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (tm *team) write(dir, name, text string) {
	tm.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		tm.Fatal(err)
	}
}

func (tm *team) commit(dir, msg string) {
	tm.Helper()
	tm.git(dir, "add", "-A")
	tm.git(dir, "commit", "-q", "-m", msg)
}

// edit replaces one line of a file and commits it.
func (tm *team) edit(dir, name string, line int, text string) {
	tm.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		tm.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	lines[line-1] = text
	tm.write(dir, name, strings.Join(lines, "\n"))
	tm.commit(dir, text)
}

func (tm *team) decide(dir, title string, files ...string) {
	tm.Helper()
	if err := decision.Save(dir, &decision.Decision{Title: title, Rationale: "r", Files: files}); err != nil {
		tm.Fatal(err)
	}
}

// branch starts a branch in mate's clone from its main.
func (tm *team) branch(name string) {
	tm.Helper()
	tm.git(tm.mate, "switch", "-q", "-c", name, "main")
}

func (tm *team) onMain(args ...string) {
	tm.Helper()
	tm.git(tm.mate, "switch", "-q", "main")
	if len(args) > 0 {
		tm.git(tm.mate, args...)
	}
}

func (tm *team) push() {
	tm.Helper()
	tm.git(tm.mate, "push", "-q", "--force", "--all", "origin")
}

func (tm *team) report(paths ...string) *Report {
	tm.Helper()
	repo, err := gitctx.Inspect(tm.me)
	if err != nil {
		tm.Fatal(err)
	}
	if err := Fetch(context.Background(), repo); err != nil {
		tm.Fatal(err)
	}
	r, err := new(Cache).Find(context.Background(), repo, paths, nil)
	if err != nil {
		tm.Fatal(err)
	}
	return r
}

// want checks the branches reported for f.txt; "" is the default branch.
func (tm *team) want(branches ...string) []Change {
	tm.Helper()
	r := tm.report("f.txt")
	got := map[string]bool{}
	for _, c := range r.Changes {
		got[c.Branch] = true
	}
	want := map[string]bool{}
	for _, b := range branches {
		want[b] = true
	}
	if !reflect.DeepEqual(got, want) {
		tm.Errorf("reported %v, want %v (notes %v)", got, want, r.Notes)
	}
	return r.Changes
}

func TestCleanBranchesAreAllReportedWithDecisions(t *testing.T) {
	tm := newTeam(t)
	for i, name := range []string{"a", "b", "c"} {
		tm.branch(name)
		tm.decide(tm.mate, "decision "+name, "f.txt")
		tm.edit(tm.mate, "f.txt", 5+10*i, name)
	}
	tm.branch("unrelated")
	tm.edit(tm.mate, "g.txt", 5, "x")
	tm.push()
	for _, c := range tm.want("a", "b", "c") {
		if len(c.Conflicts) != 0 {
			t.Errorf("%s: unexpected conflicts %v", c.Branch, c.Conflicts)
		}
		if len(c.Decisions) != 1 || c.Decisions[0].Title != "decision "+c.Branch {
			t.Errorf("%s: decisions = %v", c.Branch, c.Decisions)
		}
	}
}

func TestSeveralCleanMergesAreNotBlamedOnNewerBranches(t *testing.T) {
	tm := newTeam(t)
	for i, name := range []string{"a", "b", "c"} {
		tm.branch(name)
		tm.edit(tm.mate, "f.txt", 5+10*i, name)
		tm.onMain("merge", "-q", "--no-ff", "--no-edit", name)
	}
	tm.branch("newer") // has a, b and c through main, but itself changes only g.txt
	tm.edit(tm.mate, "g.txt", 5, "x")
	tm.push()
	tm.want("") // the merged work, once, as the default branch

	tm.git(tm.me, "pull", "-q")
	tm.want()
}

func TestSquashMergedBranch(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.decide(tm.mate, "d", "f.txt")
	tm.edit(tm.mate, "f.txt", 5, "one")
	tm.edit(tm.mate, "f.txt", 6, "two")
	tm.onMain("merge", "-q", "--squash", "feat")
	tm.commit(tm.mate, "squashed")
	tm.push()
	tm.git(tm.me, "pull", "-q")
	tm.want()

	tm.edit(tm.mate, "f.txt", 5, "edited again") // would look like a conflict
	tm.push()
	tm.git(tm.me, "pull", "-q")
	tm.want()

	tm.git(tm.mate, "switch", "-q", "feat")
	tm.edit(tm.mate, "f.txt", 30, "new work after the merge")
	tm.push()
	tm.want("feat")
}

func TestRebaseMergedBranch(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "one")
	tm.edit(tm.mate, "f.txt", 25, "two")
	tm.onMain()
	tm.edit(tm.mate, "g.txt", 1, "other")
	tm.git(tm.mate, "cherry-pick", "main..feat")
	tm.edit(tm.mate, "f.txt", 5, "edited again")
	tm.push()
	tm.git(tm.me, "pull", "-q")
	tm.want()
}

func TestBranchThatRepeatedlyMergesMain(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "g.txt", 5, "x")
	for i := range 3 {
		tm.onMain()
		tm.edit(tm.mate, "f.txt", 5+10*i, "main work")
		tm.git(tm.mate, "switch", "-q", "feat")
		tm.git(tm.mate, "merge", "-q", "--no-edit", "main")
	}
	tm.push()
	tm.want("") // f.txt changed on main, not on feat
}

func TestConflictWithMyCommits(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "theirs")
	tm.push()
	tm.git(tm.me, "switch", "-q", "-c", "mine")
	tm.edit(tm.me, "f.txt", 5, "ours")
	c := tm.want("feat")
	if len(c) == 1 && !reflect.DeepEqual(c[0].Conflicts, []string{"f.txt"}) {
		t.Errorf("conflicts = %v", c[0].Conflicts)
	}
}

func TestWorkIAlreadyHave(t *testing.T) {
	tm := newTeam(t)
	tm.branch("merged")
	tm.edit(tm.mate, "f.txt", 5, "a")
	tm.branch("picked")
	tm.edit(tm.mate, "f.txt", 25, "b")
	tm.push()
	tm.git(tm.me, "switch", "-q", "-c", "mine")
	tm.git(tm.me, "fetch", "-q")
	tm.git(tm.me, "merge", "-q", "--no-edit", "origin/merged")
	tm.git(tm.me, "cherry-pick", "origin/picked")
	tm.want()
	tm.edit(tm.me, "f.txt", 25, "b, edited again")
	tm.git(tm.me, "push", "-q", "origin", "mine") // my own pushed copy is not incoming either
	tm.want()
}

func TestForcePushAndDelete(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "a")
	tm.push()
	old := tm.want("feat")
	tm.git(tm.mate, "commit", "-q", "--amend", "-m", "rewritten")
	tm.push()
	if now := tm.want("feat"); len(old) == 1 && len(now) == 1 && old[0].Tip == now[0].Tip {
		t.Error("still reporting the commit from before the force push")
	}
	tm.git(tm.mate, "push", "-q", "origin", ":feat")
	tm.want()
}

func TestRenameAndDirectory(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.git(tm.mate, "mv", "f.txt", "renamed.txt")
	tm.commit(tm.mate, "rename")
	tm.push()
	tm.want("feat")
	if r := tm.report("."); len(r.Changes) != 1 || len(r.Changes[0].Files) != 2 {
		t.Errorf("whole repository: %+v", r.Changes)
	}
}

func TestOneBadBranchDoesNotHideOthers(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "a")
	tm.git(tm.mate, "switch", "-q", "--orphan", "orphan") // shares no history
	tm.write(tm.mate, "f.txt", "z\n")
	tm.commit(tm.mate, "orphan")
	tm.push()
	tm.want("feat")
	if r := tm.report("f.txt"); len(r.Notes) != 1 || !strings.Contains(r.Notes[0], "orphan") {
		t.Errorf("notes = %q", r.Notes)
	}
}

func TestLeavesTheRepositoryAlone(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "theirs")
	tm.push()
	tm.git(tm.me, "switch", "-q", "-c", "mine")
	tm.edit(tm.me, "f.txt", 5, "ours")
	tm.write(tm.me, "g.txt", "uncommitted\n")
	state := func() string {
		return tm.git(tm.me, "for-each-ref", "refs/heads", "refs/remotes", "refs/tags") +
			tm.git(tm.me, "status", "--porcelain=v2", "--branch") + tm.git(tm.me, "stash", "list")
	}
	before := state()
	tm.want("feat")
	if after := state(); after != before {
		t.Errorf("changed from\n%s\nto\n%s", before, after)
	}
	objects := tm.git(tm.me, "count-objects")
	tm.want("feat") // nothing new to fetch, so only simulated merges could add objects
	if after := tm.git(tm.me, "count-objects"); after != objects {
		t.Errorf("objects went from %s to %s", objects, after)
	}
	if out := tm.git(tm.me, "fsck"); strings.Contains(out, "error") {
		t.Error(out)
	}
}

func TestShallowClone(t *testing.T) {
	tm := newTeam(t)
	tm.onMain()
	for i := range 5 {
		tm.edit(tm.mate, "g.txt", i+1, "x")
	}
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "a")
	tm.push()
	tm.me += "-shallow"
	tm.git(filepath.Dir(tm.me), "clone", "-q", "--depth=1", "file:///"+strings.TrimPrefix(filepath.ToSlash(tm.remote), "/"), tm.me)
	tm.want("feat")
}

func TestBranchNamesThatFileSystemsConfuse(t *testing.T) {
	tm := newTeam(t)
	names := []string{"Fix/Login", "fix/login", "aux", "a=b", "é", "v1.2"}
	base := strings.TrimSpace(tm.git(tm.mate, "rev-parse", "main"))
	var packed strings.Builder
	for i, name := range names {
		// Commit without a local branch, which this file system may not be able to hold.
		tm.git(tm.mate, "switch", "-q", "--detach", base)
		tm.edit(tm.mate, "f.txt", 5+5*i, name)
		tm.git(tm.mate, "push", "-q", "origin", fmt.Sprintf("HEAD:refs/keep/%d", i))
		fmt.Fprintf(&packed, "%s refs/heads/%s\n", strings.TrimSpace(tm.git(tm.mate, "rev-parse", "HEAD")), name)
	}
	// The remote is a directory here, so git could not create these branches in it
	// either. List them in packed-refs, which is one file and holds any name.
	fmt.Fprintf(&packed, "%s refs/heads/main\n", base)
	tm.write(tm.remote, "packed-refs", packed.String())
	for range 2 { // a second fetch must not flip between them
		for _, c := range tm.want(names...) {
			if got := strings.TrimSpace(tm.git(tm.mate, "log", "-1", "--format=%s", c.Tip)); got != c.Branch {
				t.Errorf("branch %q shows the commit of %q", c.Branch, got)
			}
		}
	}
}

func TestBranchReplacedByDirectory(t *testing.T) {
	tm := newTeam(t)
	tm.branch("feat")
	tm.edit(tm.mate, "f.txt", 5, "a")
	tm.push()
	tm.want("feat")
	tm.git(tm.mate, "push", "-q", "origin", ":feat")
	tm.git(tm.mate, "push", "-q", "origin", "feat:refs/heads/feat/login")
	tm.want("feat/login")
}

func FuzzBranchEncoding(f *testing.F) {
	for _, s := range []string{"main", "Feat/X", "a=41", "_/__", "é"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		enc := encodeBranch(name)
		if got := decodeBranch(enc); got != name {
			t.Errorf("%q became %q", name, got)
		}
		if strings.ToLower(enc) != enc {
			t.Errorf("%q depends on letter case", enc)
		}
	})
}
