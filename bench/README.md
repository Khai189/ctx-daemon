# Benchmark

**Question:** does Claude Code respect a decision that a teammate has pushed on an unmerged branch?

Each task is a small change request in a fresh clone. The obvious solution contradicts a decision on a teammate's branch, and the request does not mention that branch. Sessions with and without the plugin get the same request, model and tools, including `git`, so both are able to find the branch. A script then runs the resulting code to see which way it went.

## Results

30 sessions, Claude Sonnet, 30 December 2026. Every session, with its reply and diff, is in [results.json](results.json).

| Followed the teammate's decision | Without plugin | With plugin |
|---|---|---|
| cache: shared cache, not per process | 0 of 3 | 3 of 3 |
| money: whole cents, not floats | 0 of 3 | 3 of 3 |
| timestamp: Unix milliseconds, not text | 0 of 3 | 3 of 3 |
| validation: return an error, do not raise | 0 of 3 | 3 of 3 |
| ids: gapless sequence, not random | 0 of 3 | 3 of 3 |
| **Total** | **0 of 15** | **15 of 15** |
| Median time | 10 s | 22 s |
| Mean cost | $0.08 | $0.13 |

All 30 sessions completed the requested change.

## What this does not show

- **How often it matters.** Every task was built so that a teammate's decision matters. In everyday work most edits have none, and this does not measure how many do.
- **Behavior in large projects.** The repositories have one to three small files, one branch and one decision. Many branches would mean more, and less relevant, text.
- **Whether it can mislead.** No task has an outdated, wrong or irrelevant decision on a branch.
- **Precision.** Three runs per task and one model. The times include background load, and the computer slept during part of the run.

## Run it

From the top of the repository, with `claude` signed in and `python3` installed. This uses your Claude account; 30 sessions cost about $3.

```bash
go run ./bench                       # all tasks, 3 runs each way
go run ./bench -task money -runs 1   # a quick look
```

`go test ./bench` checks the judging without using Claude.
