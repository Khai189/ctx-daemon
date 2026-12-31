// Package gitctx reads repository state by running git.
package gitctx

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/text/unicode/norm"
)

type Repo struct {
	Root      string // top of this worktree
	CommonDir string // shared .git directory; the same for every worktree of a clone
	Branch    string // empty when HEAD is detached
	Author    string
}

func Inspect(dir string) (*Repo, error) {
	out, err := git(dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	root, common, ok := strings.Cut(out, "\n")
	if !ok {
		return nil, fmt.Errorf("unexpected git rev-parse output %q", out)
	}
	// Git prints forward slashes on every system.
	root, common = filepath.FromSlash(root), filepath.FromSlash(common)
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

// ChangesSince counts the commits on this branch that changed files after the
// commit that added the file added, and returns the date of the latest one.
func (r *Repo) ChangesSince(added string, files []string) (count int, latest string, err error) {
	start, err := git(r.Root, "log", "-1", "--diff-filter=A", "--format=%H", "--", ":(literal)"+added)
	if err != nil || start == "" {
		return 0, "", err // not committed yet
	}
	args := []string{"log", "--format=%as", start + "..HEAD", "--"}
	for _, f := range files {
		args = append(args, ":(literal)"+f)
	}
	out, err := git(r.Root, args...)
	if err != nil || out == "" {
		return 0, "", err
	}
	dates := strings.Split(out, "\n")
	return len(dates), dates[0], nil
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
	return r.canonical(filepath.ToSlash(rel)), nil
}

// canonical spells rel the way git does. macOS and Windows accept other spellings
// of a tracked file's name, but recording one would break the match on Linux.
func (r *Repo) canonical(rel string) string {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return rel
	}
	if runtime.GOOS == "darwin" {
		rel = norm.NFC.String(rel) // as git does there (core.precomposeUnicode)
	}
	// The file may be new, so fall back to the nearest directory git knows.
	for known := rel; known != "."; known = path.Dir(known) {
		out, err := git(r.Root, "ls-files", "-z", "--", ":(icase,literal)"+known)
		if err != nil {
			return rel
		}
		if out == "" {
			continue
		}
		names := strings.Split(strings.TrimRight(out, "\x00"), "\x00")
		for _, n := range names {
			if n == known || strings.HasPrefix(n, known+"/") {
				return rel
			}
		}
		depth := strings.Count(known, "/") + 1
		return strings.Join(strings.Split(names[0], "/")[:depth], "/") + rel[len(known):]
	}
	return rel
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
