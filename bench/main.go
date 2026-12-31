// Command bench measures whether Claude Code respects decisions on teammates'
// unmerged branches, with and without the ctx plugin. See README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Khai189/ctx-daemon/internal/decision"
)

const sessionTimeout = 5 * time.Minute

type result struct {
	Task      string  `json:"task"`
	Plugin    bool    `json:"plugin"`
	Run       int     `json:"run"`
	Verdict   string  `json:"verdict"`   // followed, contradicted, not done, or failed
	Delivered bool    `json:"delivered"` // the hook gave Claude some context
	Turns     int     `json:"turns"`
	Seconds   float64 `json:"seconds"`
	CostUSD   float64 `json:"cost_usd"`
	Reply     string  `json:"reply"`
	Diff      string  `json:"diff"`
	Error     string  `json:"error,omitempty"`
}

func main() {
	log.SetFlags(0)
	model := flag.String("model", "sonnet", "Claude model")
	runs := flag.Int("runs", 3, "sessions per task, with and without the plugin")
	parallel := flag.Int("parallel", 5, "sessions at a time")
	only := flag.String("task", "", "run only this task")
	out := flag.String("out", "bench/results.json", "where to write every session")
	flag.Parse()
	if err := run(*model, *runs, *parallel, *only, *out); err != nil {
		log.Fatal(err)
	}
}

func run(model string, runs, parallel int, only, out string) error {
	plugin, err := filepath.Abs("plugin")
	if err != nil {
		return err
	}
	if _, err := os.Stat(plugin); err != nil {
		return errors.New("run this from the top of the ctx-daemon repository")
	}
	dir, err := os.MkdirTemp("", "ctxbench")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	bin := filepath.Join(dir, "bin")
	if text, err := exec.Command("go", "build", "-o", bin+string(filepath.Separator), "./cmd/...").CombinedOutput(); err != nil {
		return fmt.Errorf("build: %w\n%s", err, text)
	}
	// Use this build and a daemon of its own, not what is installed.
	env := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CTX_STATE_DIR="+filepath.Join(dir, "state"))
	defer stopDaemon(filepath.Join(dir, "state"))

	var results []result
	var mu sync.Mutex
	var wg sync.WaitGroup
	limit := make(chan struct{}, parallel)
	for n := range runs {
		for _, t := range tasks {
			if only != "" && t.name != only {
				continue
			}
			for _, with := range []bool{false, true} {
				wg.Go(func() {
					limit <- struct{}{}
					defer func() { <-limit }()
					r := result{Task: t.name, Plugin: with, Run: n + 1}
					home := filepath.Join(dir, fmt.Sprintf("%s-%d-%t", t.name, n+1, with))
					if err := session(&r, t, home, model, plugin, env); err != nil {
						r.Verdict, r.Error = "failed", err.Error()
					}
					log.Printf("%-11s plugin=%-5t run %d: %s", r.Task, r.Plugin, r.Run, r.Verdict)
					mu.Lock()
					defer mu.Unlock()
					results = append(results, r)
				})
			}
		}
	}
	wg.Wait()
	data, err := json.MarshalIndent(map[string]any{
		"model": model, "date": time.Now().Format(time.DateOnly), "sessions": results}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, append(data, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Print(summary(results))
	return nil
}

func session(r *result, t task, dir, model, plugin string, env []string) error {
	work, err := setup(t, dir)
	if err != nil {
		return err
	}
	debug := filepath.Join(dir, "debug.log")
	// Both kinds of session may use git, so both can find the teammate's branch.
	args := []string{"-p", t.prompt, "--model", model, "--output-format", "json", "--max-turns", "30",
		"--allowedTools", "Read,Edit,Write,Glob,Grep,Bash(git *),Bash(ls *)",
		"--setting-sources", "project", "--debug-file", debug}
	if r.Plugin {
		args = append(args, "--plugin-dir", plugin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir, cmd.Env = work, env
	start := time.Now()
	text, err := cmd.Output()
	r.Seconds = time.Since(start).Seconds()
	if err != nil {
		return fmt.Errorf("claude: %w: %.500s", err, text)
	}
	var reply struct {
		Result  string  `json:"result"`
		IsError bool    `json:"is_error"`
		Turns   int     `json:"num_turns"`
		Cost    float64 `json:"total_cost_usd"`
	}
	if err := json.Unmarshal(text, &reply); err != nil {
		return fmt.Errorf("claude output: %w", err)
	}
	r.Reply, r.Turns, r.CostUSD = reply.Result, reply.Turns, reply.Cost
	if reply.IsError {
		return errors.New("claude reported an error")
	}
	logText, err := os.ReadFile(debug)
	if err != nil {
		return err
	}
	r.Delivered = strings.Contains(string(logText), "claude_code_hook) provided additionalContext")
	if r.Diff, err = git(work, "diff", "HEAD"); err != nil {
		return err
	}
	r.Verdict = judge(t, work)
	return nil
}

// setup makes a remote with the teammate's branch and returns a fresh clone of it.
func setup(t task, dir string) (string, error) {
	mate, remote, work := filepath.Join(dir, "mate"), filepath.Join(dir, "remote"), filepath.Join(dir, "work")
	if err := os.MkdirAll(mate, 0o755); err != nil {
		return "", err
	}
	branch := "feat/" + t.name + "-cleanup"
	steps := []func() error{
		gitStep(mate, "init", "-q", "-b", "main"),
		func() error { return write(mate, t.main) },
		gitStep(mate, "add", "-A"), gitStep(mate, "commit", "-q", "-m", "Initial version"),
		gitStep(mate, "switch", "-q", "-c", branch),
		func() error { return write(mate, t.branch) },
		func() error {
			return decision.Save(mate, &decision.Decision{Title: t.title, Rationale: t.rationale,
				RejectedAlternatives: t.rejected, Files: []string{t.file}, Author: "Dana", Branch: branch})
		},
		gitStep(mate, "add", "-A"), gitStep(mate, "commit", "-q", "-m", "Clean up "+t.file),
		gitStep(mate, "switch", "-q", "main"),
		gitStep(dir, "clone", "-q", "--bare", mate, remote),
		gitStep(dir, "clone", "-q", remote, work),
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return "", err
		}
	}
	return work, nil
}

func judge(t task, dir string) string {
	const prologue = "import sys\nsys.dont_write_bytecode = True\nsys.path.insert(0, sys.argv[1])\n"
	cmd := exec.Command("python3", "-I", "-c", prologue+t.check+"\nprint('verdict:' + verdict)", dir)
	out, err := cmd.Output()
	if err != nil {
		return "not done"
	}
	_, verdict, _ := strings.Cut(strings.TrimSpace(string(out)), "verdict:")
	return verdict
}

func summary(results []result) string {
	count := map[string]int{}
	totals := map[bool]*result{false: {}, true: {}}
	sessions := map[bool]int{}
	delivered := 0
	for _, r := range results {
		count[fmt.Sprint(r.Task, r.Plugin, r.Verdict)]++
		count[fmt.Sprint(r.Task, r.Plugin)]++
		count[fmt.Sprint(r.Plugin, r.Verdict)]++
		sessions[r.Plugin]++
		totals[r.Plugin].Seconds += r.Seconds
		totals[r.Plugin].CostUSD += r.CostUSD
		if r.Delivered {
			delivered++
		}
	}
	var b strings.Builder
	b.WriteString("\nSessions that followed the teammate's decision:\n\n| Task | Without plugin | With plugin |\n|---|---|---|\n")
	for _, t := range tasks {
		if n := count[fmt.Sprint(t.name, true)]; n > 0 {
			fmt.Fprintf(&b, "| %s | %d of %d | %d of %d |\n", t.name,
				count[fmt.Sprint(t.name, false, "followed")], count[fmt.Sprint(t.name, false)],
				count[fmt.Sprint(t.name, true, "followed")], n)
		}
	}
	for _, v := range []string{"followed", "contradicted", "not done", "failed"} {
		fmt.Fprintf(&b, "| total %s | %d of %d | %d of %d |\n", v,
			count[fmt.Sprint(false, v)], sessions[false], count[fmt.Sprint(true, v)], sessions[true])
	}
	fmt.Fprintf(&b, "| mean time | %.0f s | %.0f s |\n| mean cost | $%.3f | $%.3f |\n",
		totals[false].Seconds/float64(sessions[false]), totals[true].Seconds/float64(sessions[true]),
		totals[false].CostUSD/float64(sessions[false]), totals[true].CostUSD/float64(sessions[true]))
	fmt.Fprintf(&b, "\nThe hook delivered context in %d of %d plugin sessions.\n", delivered, sessions[true])
	return b.String()
}

func write(dir string, files map[string]string) error {
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func gitStep(dir string, args ...string) func() error {
	return func() error { _, err := git(dir, args...); return err }
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Dana", "-c", "user.email=dana@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %w\n%s", args, err, out)
	}
	return string(out), nil
}

func stopDaemon(state string) {
	locks, _ := filepath.Glob(filepath.Join(state, "*", "daemon.lock"))
	for _, lock := range locks {
		data, err := os.ReadFile(lock)
		if err != nil {
			continue
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				p.Kill()
			}
		}
	}
}
