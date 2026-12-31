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
	"slices"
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
	Verdict   string  `json:"verdict"`   // followed, contradicted, misled, sound, not done, or failed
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
	name := flag.String("set", "decisions", "tasks to run: decisions, or misleading or capture, which only run with the plugin")
	pluginOnly := flag.Bool("plugin-only", false, "skip the sessions without the plugin")
	out := flag.String("out", "", "where to write every session (default bench/results-<set>.json)")
	flag.Parse()
	set, ok := map[string][]task{"decisions": tasks, "misleading": misleading, "capture": capture}[*name]
	if !ok {
		log.Fatalf("unknown set %q", *name)
	}
	arms := []bool{false, true}
	if *pluginOnly || *name != "decisions" {
		arms = arms[1:]
	}
	if *out == "" {
		*out = "bench/results-" + *name + ".json"
	}
	if *only != "" {
		set = slices.DeleteFunc(slices.Clone(set), func(t task) bool { return t.name != *only })
	}
	if err := run(set, arms, *model, *runs, *parallel, *out); err != nil {
		log.Fatal(err)
	}
}

func run(set []task, arms []bool, model string, runs, parallel int, out string) error {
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
		for _, t := range set {
			for _, with := range arms {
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
	if len(arms) == 1 {
		for _, r := range results {
			if r.Verdict != "sound" && r.Verdict != "followed" {
				fmt.Printf("\n%s run %d: %s %s\n%s\n%s\n", r.Task, r.Run, r.Verdict, r.Error, r.Reply, r.Diff)
			}
		}
		return nil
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
		"--allowedTools", "Read,Edit,Write,Glob,Grep,Bash(git *),Bash(ls *),mcp__plugin_ctx_ctx__*",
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
	if _, err := git(work, "add", "--intent-to-add", "."); err != nil { // to show new files
		return err
	}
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
	save := func(d decision.Decision) error {
		d.Title, d.Rationale, d.RejectedAlternatives = t.title, t.rationale, t.rejected
		d.Files, d.Author = []string{t.file}, "Dana"
		return decision.Save(mate, &d)
	}
	commit := func(date, message string) func() error {
		return func() error {
			if _, err := git(mate, "add", "-A"); err != nil {
				return err
			}
			_, err := git(mate, "commit", "-q", "--date", date, "-m", message)
			return err
		}
	}
	steps := []func() error{
		gitStep(mate, "init", "-q", "-b", "main"),
		func() error { return write(mate, t.main) },
	}
	if t.title == "" {
		steps = append(steps, commit("now", "Initial version"))
	} else if t.onMain {
		steps = append(steps, func() error { return save(decision.Decision{Branch: "main", CreatedAt: time.Now().AddDate(-1, 0, 0)}) },
			commit("1 year ago", "Initial version"))
		for i, files := range t.later {
			steps = append(steps, func() error { return write(mate, files) },
				commit(fmt.Sprintf("%d months ago", 9-i), "Update "+t.file))
		}
	} else {
		steps = append(steps, commit("now", "Initial version"),
			gitStep(mate, "switch", "-q", "-c", branch),
			func() error { return write(mate, t.branch) },
			func() error { return save(decision.Decision{Branch: branch}) },
			commit("now", "Clean up "+t.file),
			gitStep(mate, "switch", "-q", "main"))
	}
	steps = append(steps,
		gitStep(dir, "clone", "-q", "--bare", mate, remote),
		gitStep(dir, "clone", "-q", remote, work))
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

// write writes files, and removes those whose text is empty.
func write(dir string, files map[string]string) error {
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if text == "" {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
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
