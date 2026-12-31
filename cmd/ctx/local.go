package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Khai189/ctx-daemon/internal/api"
	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/gitctx"
	"github.com/Khai189/ctx-daemon/internal/incoming"
	"github.com/Khai189/ctx-daemon/internal/ipc"
)

func show(paths []string) error {
	if len(paths) == 0 {
		return errors.New("show needs at least one path")
	}
	for i, p := range paths {
		abs, err := filepath.Abs(p) // relative to where the user is, not to the root
		if err != nil {
			return err
		}
		paths[i] = abs
	}
	args, err := json.Marshal(api.ContextArgs{Files: paths})
	if err != nil {
		return err
	}
	text, err := ipc.Call(api.Request{Op: api.ToolContext, Session: "ctx show", Editor: "ctx", Dir: ".", Args: args})
	if err != nil {
		return err
	}
	fmt.Print(text)
	return nil
}

func list() error {
	repo, err := gitctx.Inspect(".")
	if err != nil {
		return err
	}
	all, warnings, err := decision.Load(repo.Root)
	if err != nil {
		return err
	}
	uncommitted, err := repo.Uncommitted(decision.Dir)
	if err != nil {
		return err
	}
	replaced := map[string]bool{}
	for _, d := range all {
		for _, id := range d.Supersedes {
			replaced[id] = true
		}
	}
	slices.SortStableFunc(all, func(a, b decision.Decision) int { return b.CreatedAt.Compare(a.CreatedAt) })
	for _, d := range all {
		state := ""
		if replaced[d.ID] {
			state += " [replaced]"
		}
		if uncommitted[decision.Path(d.ID)] {
			state += " [uncommitted]"
		}
		fmt.Printf("%s  %s%s\n    %s, for %s\n    %s\n", d.CreatedAt.Format(time.DateOnly), d.Title, state,
			d.Author, strings.Join(d.Files, ", "), decision.Path(d.ID))
	}
	if len(all) == 0 {
		fmt.Println("No decisions on this branch.")
	}
	for _, w := range warnings {
		fmt.Println("warning:", w)
	}
	return nil
}

// doctor reports every problem it finds, with what to do about it.
func doctor() error {
	failed := false
	check := func(what string, err error, advice string) bool {
		if err == nil {
			fmt.Println("ok     ", what)
			return true
		}
		failed = true
		fmt.Printf("PROBLEM %s: %v\n        %s\n", what, err, advice)
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	version, err := gitctx.Run(ctx, ".", nil, "version")
	var major, minor int
	if err == nil {
		_, err = fmt.Sscanf(version, "git version %d.%d", &major, &minor)
	}
	if err == nil && (major < 2 || major == 2 && minor < 38) {
		err = errors.New(version)
	}
	check("git is recent enough", err, "Install Git 2.38 or newer.")
	for _, name := range []string{"ctx-mcp", "ctx-daemon"} {
		_, err := exec.LookPath(name)
		check(name+" is on the PATH", err, "Run: go install github.com/Khai189/ctx-daemon/cmd/...@latest, and add its folder to the PATH.")
	}

	repo, err := gitctx.Inspect(".")
	if check("this is a git repository", err, "Run ctx doctor inside a project.") {
		_, warnings, err := decision.Load(repo.Root)
		if err == nil && len(warnings) > 0 {
			err = errors.New(strings.Join(warnings, "; "))
		}
		check("decision files are readable", err, "Fix or update as described.")

		err = nil
		if _, ignored := gitctx.Run(ctx, repo.Root, nil, "check-ignore", "-q", decision.Path("x")); ignored == nil {
			err = errors.New(decision.Dir + " is ignored by git")
		}
		check("decisions can be committed", err, "Remove it from .gitignore, or teammates will never see your decisions.")

		if !incoming.HasRemote(ctx, repo) {
			fmt.Println("note    there is no remote called origin, so teammates' work cannot be shown")
		} else {
			check("teammates' branches can be fetched", incoming.Fetch(ctx, repo), "Check that git fetch origin works without asking for a password.")
		}
		_, err = ipc.Call(api.Request{Op: api.OpPrepare, Dir: repo.Root})
		dir, _ := ipc.StateDir()
		check("the daemon answers", err, "See "+filepath.Join(dir, "daemon.log")+".")
	}
	if failed {
		return errors.New("there are problems")
	}
	return nil
}
