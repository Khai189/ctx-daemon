package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Khai189/ctx-daemon/internal/api"
	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/store"
)

type env struct {
	*testing.T
	d   *Daemon
	dir string
}

func setup(t *testing.T) *env {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	st, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t, &Daemon{Store: st}, t.TempDir()}
	e.git("init", "-q", "-b", "main")
	e.git("config", "user.name", "Test")
	e.git("config", "user.email", "test@example.com")
	e.git("commit", "-q", "--allow-empty", "-m", "init")
	return e
}

func (e *env) git(args ...string) {
	e.Helper()
	out, err := exec.Command("git", append([]string{"-C", e.dir}, args...)...).CombinedOutput()
	if err != nil {
		e.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (e *env) commit(msg string) {
	e.Helper()
	e.git("add", "-A")
	e.git("commit", "-q", "-m", msg)
}

func (e *env) try(session, op string, args any) (string, error) {
	e.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		e.Fatal(err)
	}
	return e.d.Handle(api.Request{Op: op, Session: session, Editor: "test", Dir: e.dir, Args: raw})
}

func (e *env) call(session, op string, args any) string {
	e.Helper()
	text, err := e.try(session, op, args)
	if err != nil {
		e.Fatalf("%s: %v", op, err)
	}
	return text
}

// record returns the new decision's ID.
func (e *env) record(title, file string, supersedes ...string) string {
	e.Helper()
	text := e.call("s1", api.ToolRecord, api.RecordArgs{
		Title: title, Rationale: "because " + title, Files: []string{file}, Supersedes: supersedes})
	return strings.Fields(text)[2]
}

func (e *env) context(file string) string {
	e.Helper()
	return e.call("s1", api.ToolContext, api.ContextArgs{Files: []string{file}})
}

func (e *env) want(text, sub string, present bool) {
	e.Helper()
	if strings.Contains(text, sub) != present {
		e.Errorf("contains %q = %v, want %v, in:\n%s", sub, !present, present, text)
	}
}

func TestDecisionStaysOnItsBranch(t *testing.T) {
	e := setup(t)
	e.git("switch", "-q", "-c", "feat/oauth")
	e.record("use oauth", "auth.go") // recorded before the branch has any commit
	e.commit("oauth")
	e.want(e.context("auth.go"), "use oauth", true)

	e.git("switch", "-q", "main")
	e.git("switch", "-q", "-c", "feat/ui")
	e.want(e.context("auth.go"), "use oauth", false)
}

func TestDecisionSurvivesSquashMerge(t *testing.T) {
	e := setup(t)
	e.git("switch", "-q", "-c", "feat")
	e.record("use idempotency keys", "billing.go")
	e.commit("work")
	e.git("switch", "-q", "main")
	e.git("merge", "-q", "--squash", "feat")
	e.commit("squashed")
	e.git("branch", "-q", "-D", "feat")
	e.want(e.context("billing.go"), "use idempotency keys", true)
}

func TestConcurrentDecisionsMergeCleanly(t *testing.T) {
	e := setup(t)
	e.git("switch", "-q", "-c", "a")
	e.record("from a", "x.go")
	e.commit("a")
	e.git("switch", "-q", "main")
	e.record("from main", "x.go")
	e.commit("main")
	e.git("merge", "-q", "--no-edit", "a")
	text := e.context("x.go")
	e.want(text, "from a", true)
	e.want(text, "from main", true)
}

func TestUncommittedDecisionIsLabelledAfterSwitch(t *testing.T) {
	e := setup(t)
	e.git("switch", "-q", "-c", "feat")
	e.record("pending", "x.go")
	e.git("switch", "-q", "main") // the untracked file comes along
	e.want(e.context("x.go"), `UNCOMMITTED: recorded on branch "feat"`, true)
	e.commit("keep it")
	e.want(e.context("x.go"), "UNCOMMITTED", false)
}

func TestSupersede(t *testing.T) {
	e := setup(t)
	old := e.record("old way", "x.go")
	e.record("new way", "x.go", old)
	text := e.context("x.go")
	e.want(text, "new way", true)
	e.want(text, "old way", false)
	if _, err := e.try("s1", api.ToolRecord, api.RecordArgs{
		Title: "t", Rationale: "r", Files: []string{"x.go"}, Supersedes: []string{"nope"}}); err == nil {
		t.Error("superseding an unknown decision succeeded")
	}
}

func TestMatching(t *testing.T) {
	e := setup(t)
	e.record("dir rule", "internal/billing")
	e.want(e.context("internal/billing/stripe/api.go"), "dir rule", true)
	e.want(e.context("internal/billing2/x.go"), "dir rule", false)
	e.want(e.context(filepath.Join(e.dir, "internal", "billing")), "dir rule", true) // absolute

	text := e.call("s1", api.ToolContext, api.ContextArgs{Files: []string{"other.go"}, Query: `rule AND "( OR`})
	e.want(text, "dir rule", true)

	if _, err := e.try("s1", api.ToolContext, api.ContextArgs{Files: []string{"../outside.go"}}); err == nil {
		t.Error("path outside the repository was accepted")
	}
}

func TestMalformedFileIsReportedNotFatal(t *testing.T) {
	e := setup(t)
	e.record("good", "x.go")
	if err := os.WriteFile(filepath.Join(e.dir, decision.Dir, "bad.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := e.context("x.go")
	e.want(text, "good", true)
	e.want(text, "skipped .ctx/decisions/bad.json", true)
}

func TestClaims(t *testing.T) {
	e := setup(t)
	claim := api.ClaimArgs{Files: []string{"x.go"}, IntentSummary: "refactor"}
	e.want(e.call("s1", api.ToolClaim, claim), "WARNING", false)
	e.want(e.call("s1", api.ToolClaim, claim), "WARNING", false) // renewing is not a conflict
	// The same person in a second session must still be warned.
	e.want(e.call("s2", api.ToolClaim, claim), "WARNING: x.go", true)

	e.call("s2", api.OpRelease, nil)
	e.want(e.context("x.go"), "WARNING", false)
}

func TestIncoming(t *testing.T) {
	e := setup(t)
	old := e.record("use dedupe tables", "billing.go")
	e.commit("base")
	remote := filepath.Join(t.TempDir(), "remote")
	e.git("clone", "-q", "--bare", e.dir, remote)
	e.git("remote", "add", "origin", remote)

	// A teammate's branch, pushed and then removed locally. Its name is hostile.
	branch := "feat/$(touch${IFS}pwned)"
	e.git("switch", "-q", "-c", branch)
	e.record("use idempotency keys", "billing.go", old)
	if err := os.WriteFile(filepath.Join(e.dir, "billing.go"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.commit("keys")
	e.git("push", "-q", "origin", branch)
	e.git("switch", "-q", "main")
	e.git("branch", "-q", "-D", branch)

	text := e.context("billing.go")
	e.want(text, "## use dedupe tables", true)
	e.want(text, "Unmerged branch \"feat/", true)
	e.want(text, "Decision there: use idempotency keys", true)
	e.want(text, "Will replace decision "+old, true)
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "git diff") && strings.Contains(line, "$") {
			t.Errorf("branch name reached a command: %s", line)
		}
	}
	e.want(e.context("other.go"), "Incoming", false)
}

func TestUnreachableRemoteKeepsLocalDecisions(t *testing.T) {
	e := setup(t)
	e.record("local", "x.go")
	e.git("remote", "add", "origin", filepath.Join(t.TempDir(), "missing"))
	text := e.context("x.go")
	e.want(text, "## local", true)
	e.want(text, "fetching origin failed", true)
}

// Files as teammates on other systems and other releases leave them.
func TestDecisionsFromOtherSystemsAndVersions(t *testing.T) {
	e := setup(t)
	e.record("local", "x.go")
	for id, body := range map[string]string{
		"crlf":   "{\r\n  \"id\": \"crlf\",\r\n  \"title\": \"from windows\",\r\n  \"files\": [\"x.go\"]\r\n}\r\n",
		"extra":  `{"format": 1, "id": "extra", "title": "with extra field", "files": ["x.go"], "later_addition": {"a": 1}}`,
		"future": `{"format": 99, "id": "future", "title": "from the future", "files": ["x.go"]}`,
	} {
		if err := os.WriteFile(filepath.Join(e.dir, decision.Dir, id+".json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	text := e.context("x.go")
	e.want(text, "## local", true)
	e.want(text, "## from windows", true)
	e.want(text, "## with extra field", true)
	e.want(text, "## from the future", false)
	e.want(text, "newer version of ctx-daemon", true)
}

func TestPathsAreRecordedAsGitSpellsThem(t *testing.T) {
	e := setup(t)
	if err := os.MkdirAll(filepath.Join(e.dir, "Src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, "Src", "Caf\u00e9.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.commit("files")
	recorded := func(file string) string {
		id := e.record("d", file)
		data, err := os.ReadFile(filepath.Join(e.dir, filepath.FromSlash(decision.Path(id))))
		if err != nil {
			t.Fatal(err)
		}
		d, err := decision.Parse(id+".json", data)
		if err != nil {
			t.Fatal(err)
		}
		return d.Files[0]
	}
	native := filepath.Join(e.dir, "Src", "new", "x.go") // backslashes on Windows
	if got := recorded(native); got != "Src/new/x.go" {
		t.Errorf("%s was recorded as %s", native, got)
	}
	if runtime.GOOS == "linux" {
		return // other spellings are other files
	}
	for in, want := range map[string]string{
		"src/caf\u00e9.go": "Src/Caf\u00e9.go",
		"SRC/new.go":       "Src/new.go",
	} {
		if got := recorded(in); got != want {
			t.Errorf("%q was recorded as %q, want %q", in, got, want)
		}
	}
	if runtime.GOOS == "darwin" {
		if got := recorded("Src/Cafe\u0301.go"); got != "Src/Caf\u00e9.go" { // decomposed
			t.Errorf("recorded as %q", got)
		}
	}
}

func TestHook(t *testing.T) {
	e := setup(t)
	hook := func(session, event, tool, agent string) string {
		return e.call(session, api.ToolHook, api.HookArgs{
			Event: event, Tool: tool, Agent: agent, File: filepath.Join(e.dir, "x.go")})
	}
	if got := hook("s1", "PreToolUse", "Read", ""); got != "{}" {
		t.Errorf("with nothing to say: %s", got)
	}
	e.record("use keys", "x.go")

	var out struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext, PermissionDecision string }
	}
	if err := json.Unmarshal([]byte(hook("s1", "PreToolUse", "Read", "")), &out); err != nil {
		t.Fatal(err)
	}
	e.want(out.HookSpecificOutput.AdditionalContext, "use keys", true)
	if out.HookSpecificOutput.HookEventName != "PreToolUse" || out.HookSpecificOutput.PermissionDecision != "" {
		t.Errorf("output = %+v", out)
	}

	e.want(hook("s1", "PreToolUse", "Edit", ""), "use keys", false)   // already told
	e.want(hook("s1", "PreToolUse", "Read", "sub"), "use keys", true) // a subagent was not
	e.record("second", "x.go")
	e.want(hook("s1", "PreToolUse", "Read", ""), "second", true) // news
	hook("s1", "SessionStart", "", "")                           // compacted
	e.want(hook("s1", "PreToolUse", "Read", ""), "use keys", true)

	// Editing announces itself to other sessions, and reading does not.
	e.want(hook("s2", "PreToolUse", "Read", ""), "being edited by another session", true)
	e.want(hook("s1", "PreToolUse", "Read", ""), "being edited", false)

	e.call("s1", api.ToolClaim, api.ClaimArgs{Files: []string{"x.go"}, IntentSummary: "rename Foo"})
	hook("s1", "PreToolUse", "Edit", "")
	e.want(e.call("s2", api.ToolContext, api.ContextArgs{Files: []string{"x.go"}}), "rename Foo", true)
}

func TestHookIsSilentOutsideRepositories(t *testing.T) {
	e := setup(t)
	for _, file := range []string{filepath.Join(t.TempDir(), "x.go"), "relative.go", ""} {
		if got := e.call("s1", api.ToolHook, api.HookArgs{Event: "PreToolUse", Tool: "Write", File: file}); got != "{}" {
			t.Errorf("%q: %s", file, got)
		}
	}
}

func TestSignsOfAge(t *testing.T) {
	e := setup(t)
	change := func(text string) {
		if err := os.WriteFile(filepath.Join(e.dir, "x.go"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		e.commit(text)
	}
	change("before")
	e.record("d", "x.go")
	e.want(e.context("x.go"), "Since then", false) // not even committed
	change("with the decision")
	e.want(e.context("x.go"), "Since then", false)
	change("one")
	change("two")
	e.want(e.context("x.go"), "Since then: 2 later commits", true)
	e.git("rm", "-q", "x.go")
	e.want(e.context("x.go"), "x.go does not exist on this branch", true)
}
