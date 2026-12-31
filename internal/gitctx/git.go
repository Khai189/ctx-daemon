// Package gitctx reads repository state by running git.
package gitctx

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Repo struct {
	Root      string // top of this worktree
	CommonDir string // shared .git directory; the same for every worktree of a clone
	Branch    string // empty when HEAD is detached
	Author    string
}

func Inspect(dir string) (*Repo, error) {
	root, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	common, err := git(root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	// These two fail legitimately: detached HEAD, and no configured name.
	branch, _ := git(root, "symbolic-ref", "--short", "-q", "HEAD")
	author, _ := git(root, "config", "user.name")
	if author == "" {
		author = "anonymous"
	}
	return &Repo{Root: root, CommonDir: common, Branch: branch, Author: author}, nil
}

// Uncommitted returns root-relative paths under dir that differ from HEAD or are untracked.
func (r *Repo) Uncommitted(dir string) (map[string]bool, error) {
	out, err := git(r.Root, "status", "--porcelain", "-z", "--no-renames", "--untracked-files=all", "--", dir)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, entry := range strings.Split(out, "\x00") {
		if len(entry) > 3 {
			paths[entry[3:]] = true
		}
	}
	return paths, nil
}

// RelPath converts p to a slash-separated path relative to the repository root.
// Relative input is taken to be root-relative already.
func (r *Repo) RelPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty file path")
	}
	abs := p
	if !filepath.IsAbs(p) {
		abs = filepath.Join(r.Root, p)
	} else {
		// git reports a symlink-free root, so resolve the input the same way.
		abs = filepath.Join(resolveDir(filepath.Dir(p)), filepath.Base(p))
	}
	rel, err := filepath.Rel(r.Root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside the repository %s", p, r.Root)
	}
	return filepath.ToSlash(rel), nil
}

// resolveDir resolves symlinks in dir, whose last components may not exist yet.
func resolveDir(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return dir
	}
	return filepath.Join(resolveDir(parent), filepath.Base(dir))
}

func git(dir string, args ...string) (string, error) {
	return Run(context.Background(), dir, nil, args...)
}

// Run runs git in dir with extra environment variables. Output is returned even
// on failure, because some commands use the exit status to report a result.
func Run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return RunInput(ctx, dir, env, "", args...)
}

// RunInput is Run with text for git to read on standard input.
func RunInput(ctx context.Context, dir string, env []string, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), append([]string{"LC_ALL=C"}, env...)...)
	cmd.Stdin = strings.NewReader(input)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	text := strings.TrimRight(out.String(), "\n")
	if err != nil {
		return text, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return text, nil
}
