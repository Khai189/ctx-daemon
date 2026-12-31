// Command ctx is the command line for people and CI.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/Khai189/ctx-daemon/internal/prcheck"
)

const usage = `Usage:
  ctx show <path>...
        Show what agents are told about files: decisions, teammates' unmerged
        work, and who is editing them.
  ctx log
        List the decisions on this branch, newest first.
  ctx doctor
        Check that everything is set up.
  ctx pr-check [-pr number] [-comment]
        Show decisions in other open pull requests that concern the same files.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "show":
		err = show(os.Args[2:])
	case "log":
		err = list()
	case "doctor":
		err = doctor()
	case "pr-check":
		err = prCheck(os.Args[2:])
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ctx:", err)
		os.Exit(1)
	}
}

func prCheck(args []string) error {
	flags := flag.NewFlagSet("pr-check", flag.ExitOnError)
	number := flags.Int("pr", 0, "pull request `number` (default: the one GitHub Actions runs for)")
	comment := flags.Bool("comment", false, "post the result as a comment on the pull request")
	flags.Parse(args)
	if *number == 0 {
		m := regexp.MustCompile(`^refs/pull/(\d+)/`).FindStringSubmatch(os.Getenv("GITHUB_REF"))
		if m == nil {
			return errors.New("no pull request: use -pr")
		}
		*number, _ = strconv.Atoi(m[1])
	}
	ctx := context.Background()
	report, err := prcheck.Check(ctx, gh, ".", *number)
	if err != nil {
		return err
	}
	text := report.Markdown()
	shown := text
	if shown == "" {
		shown = "No other open pull request has decisions about the same files.\n" + strings.Join(report.Notes, "\n")
	}
	fmt.Println(shown)
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := fmt.Fprintln(f, shown); err != nil {
			return err
		}
	}
	if *comment {
		if err := prcheck.Comment(ctx, gh, *number, text); err != nil {
			// Expected for forks, which get a read-only token. The summary has it all.
			msg := strings.ReplaceAll(err.Error(), "\n", " ")
			fmt.Printf("::warning title=ctx::Could not comment on the pull request, see the job summary instead. %s\n", msg)
		}
	}
	return nil
}

func gh(ctx context.Context, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdin = strings.NewReader(input)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gh %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}
