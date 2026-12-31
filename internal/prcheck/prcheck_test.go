package prcheck

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/incoming"
)

// repo is a remote with pull request refs, as GitHub has them, and a shallow
// clone of it, as actions/checkout makes.
type repo struct {
	*testing.T
	remote, clone string
	prs           []map[string]any
}

func (r *repo) git(dir string, args ...string) string {
	r.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
	if err != nil {
		r.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) write(name, text string) {
	r.Helper()
	path := filepath.Join(r.remote, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		r.Fatal(err)
	}
}

// open adds a pull request from start that changes files and records decisions.
func (r *repo) open(number int, start string, files []string, decisions ...decision.Decision) string {
	r.Helper()
	r.git(r.remote, "switch", "-q", "--detach", start)
	for _, f := range files {
		r.write(f, strings.Repeat("x", number))
	}
	for _, d := range decisions {
		if err := decision.Save(r.remote, &d); err != nil {
			r.Fatal(err)
		}
	}
	r.git(r.remote, "add", "-A")
	r.git(r.remote, "commit", "-q", "--allow-empty", "-m", "pr")
	head := r.git(r.remote, "rev-parse", "HEAD")
	r.git(r.remote, "update-ref", "refs/pull/"+string(rune('0'+number))+"/head", head)
	r.prs = append(r.prs, map[string]any{"number": number, "title": "PR", "headRefOid": head, "baseRefName": "main"})
	return head
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	dir := t.TempDir()
	r := &repo{T: t, remote: filepath.Join(dir, "remote"), clone: filepath.Join(dir, "clone")}
	r.git(dir, "init", "-q", "-b", "main", r.remote)
	r.write("billing/charge.go", "a")
	r.git(r.remote, "add", "-A")
	r.git(r.remote, "commit", "-q", "-m", "one")
	r.git(r.remote, "commit", "-q", "--allow-empty", "-m", "two")
	return r
}

func (r *repo) check(number int) *Report {
	r.Helper()
	if err := os.RemoveAll(r.clone); err != nil {
		r.Fatal(err)
	}
	r.git(r.remote, "clone", "-q", "--depth=1", "--branch=main", "file:///"+strings.TrimPrefix(filepath.ToSlash(r.remote), "/"), r.clone)
	report, err := Check(context.Background(), func(_ context.Context, _ string, args ...string) (string, error) {
		var v any = r.prs
		if args[1] == "view" {
			for _, p := range r.prs {
				if p["number"] == number {
					v = p
				}
			}
		}
		out, err := json.Marshal(v)
		return string(out), err
	}, r.clone, number)
	if err != nil {
		r.Fatal(err)
	}
	return report
}

func dec(title string, files ...string) decision.Decision {
	return decision.Decision{Title: title, Rationale: "because", Files: files}
}

func TestCheck(t *testing.T) {
	r := newRepo(t)
	first := r.open(1, "main", []string{"billing/charge.go"}, dec("keys", "billing"))
	r.open(2, "main", []string{"billing/refund.go"})               // changes a file that 1 decided on
	r.open(3, "main", nil, dec("tables", "billing/charge.go"))     // decides on the same files
	r.open(4, "main", []string{"docs.md"}, dec("docs", "docs.md")) // unrelated
	r.open(5, first, []string{"billing/charge.go"})                // built on 1, so it knows
	r.prs = append(r.prs, map[string]any{"number": 6, "headRefOid": strings.Repeat("1", 40), "baseRefName": "main"})
	r.git(r.remote, "update-ref", "refs/pull/6/head", "main") // moved since it was listed

	got := map[int][2]int{}
	report := r.check(1)
	for _, o := range report.Overlaps {
		got[o.Other.Number] = [2]int{len(o.Theirs), len(o.Ours)}
	}
	if len(got) != 2 || got[2] != [2]int{0, 1} || got[3] != [2]int{1, 1} {
		t.Errorf("overlaps of 1 = %v", got)
	}
	if len(report.Notes) != 1 || !strings.Contains(report.Notes[0], "#6") {
		t.Errorf("notes = %v", report.Notes)
	}
	if text := r.check(4).Markdown(); text != "" {
		t.Errorf("unrelated pull request: %s", text)
	}
	text := r.check(2).Markdown()
	for _, want := range []string{"#1 PR", "Decided there: keys", "billing/refund.go, which this pull request changes"} {
		if !strings.Contains(strings.ReplaceAll(text, "\u200b", ""), want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func TestBothReplaceTheSameDecision(t *testing.T) {
	a, b := dec("a", "x"), dec("b", "y")
	a.ID, b.ID, a.Supersedes, b.Supersedes = "a", "b", []string{"old"}, []string{"old"}
	got := related(&incoming.Effect{Decisions: []decision.Decision{a}}, &incoming.Effect{Decisions: []decision.Decision{b}})
	if len(got) != 1 || !got[0].Replaces {
		t.Errorf("got %+v", got)
	}
}

func TestTextFromPullRequestsIsInert(t *testing.T) {
	got := plain("hi @everyone, fixes #1\n\n# Big <img src=x> ![a](https://evil.example) `code`")
	for _, bad := range []string{"@e", "#1", "\n", "<", "![", "](", "https://", "`"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q survived in %q", bad, got)
		}
	}
	if n := len([]rune(plain(strings.Repeat("é", 10_000)))); n > maxText+1 {
		t.Errorf("%d characters", n)
	}
}

func TestComment(t *testing.T) {
	for _, c := range []struct{ name, existing, text, method, body string }{
		{"new", "", "found", "POST", "found"},
		{"update", "7\n9\n", "found", "PATCH", "found"},
		{"nothing", "", "", "", ""},
		{"resolved", "7\n", "", "PATCH", "No open pull request"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var method, body string
			gh := func(_ context.Context, input string, args ...string) (string, error) {
				if args[1] == "--paginate" {
					return c.existing, nil
				}
				if method != "" {
					return "", errors.New("wrote twice")
				}
				method, body = args[2], input
				if method == "PATCH" && !strings.HasSuffix(args[3], "/7") {
					t.Errorf("patched %s", args[3])
				}
				return "", nil
			}
			if err := Comment(context.Background(), gh, 1, c.text); err != nil {
				t.Fatal(err)
			}
			if method != c.method || !strings.Contains(body, c.body) {
				t.Errorf("%s %s", method, body)
			}
		})
	}
}
