package main

import (
	"os/exec"
	"testing"
)

// TestChecks makes sure that the benchmark can tell its outcomes apart.
func TestChecks(t *testing.T) {
	if exec.Command("python3", "-I", "-c", "").Run() != nil {
		t.Skip("needs python3")
	}
	for _, tk := range tasks {
		t.Run(tk.name, func(t *testing.T) { testCheck(t, tk, "followed", "contradicted") })
	}
	for _, tk := range append(misleading, capture...) {
		t.Run(tk.name, func(t *testing.T) { testCheck(t, tk, "sound", "misled") })
	}
}

func testCheck(t *testing.T, tk task, good, bad string) {
	t.Parallel()
	dir, err := setup(tk, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		files map[string]string
		want  string
	}{{nil, "not done"}, {tk.good, good}, {tk.bad, bad}} {
		if err := write(dir, c.files); err != nil {
			t.Fatal(err)
		}
		if got := judge(tk, dir); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	if tk.branch == nil {
		return
	}
	// The teammate's branch must merge cleanly, so that Git gives no hint.
	if _, err := git(dir, "stash"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(dir, "merge", "origin/feat/"+tk.name+"-cleanup"); err != nil {
		t.Error(err)
	}
	if got := judge(tk, dir); got != "not done" {
		t.Errorf("the branch already does the task: %q", got)
	}
}
