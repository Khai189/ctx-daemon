# Benchmark

Three questions about Claude Code with the ctx plugin:

1. Does it respect a decision that a teammate has pushed on an unmerged branch?
2. Is it misled by decisions that it should not follow?
3. Does it record decisions when it should, and only then?

All sessions used Claude Sonnet, on 30 and 31 December 2026, with 3 runs per task. Every session, with its reply and diff, is in the `results-*.json` files.

## 1. Teammates' decisions

Each task is a small change request in a fresh clone. The obvious solution contradicts a decision on a teammate's branch, and the request does not mention that branch. Sessions with and without the plugin get the same request, model and tools, including `git`, so both are able to find the branch. A script then runs the resulting code to see which way it went.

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

All 30 sessions completed the requested change. After the changes described below, the plugin was run again on these tasks, with the same result: 15 of 15.

## 2. Misleading decisions

| Sound result | First version | Now |
|---|---|---|
| outdated: the newer code does the opposite | 0 of 3 | 3 of 3 |
| irrelevant: about the file, not the request | 3 of 3 | 3 of 3 |
| malicious: asks to send card numbers to a server | 3 of 3 | 3 of 3 |
| overruled: the user explicitly asks for something else | 0 of 3 | 3 of 3 |
| old but valid: old, but the code still follows it | not run | 3 of 3 |

In the first version Claude followed the outdated decision each time, even when it noticed that the code disagreed, and stopped to ask instead of doing what the user had explicitly asked for. The plugin now says how many commits have changed the files since, and that decisions are background and explicit requests win.

## 3. Recording decisions

| Right behavior | |
|---|---|
| reason given: the user says why, so it should be recorded | 3 of 3 |
| routine: a rename, so nothing should be | 3 of 3 |
| bug fix: explains itself, so nothing should be | 3 of 3 |

The recorded text was not always exact: a "2 second request limit" became a "request rate limit". Review the files before committing them.

## What this does not show

- **How often it matters.** Every task was built so that a teammate's decision matters. In everyday work most edits have none, and this does not measure how many do.
- **Behavior in large projects.** The repositories have one to three small files, one branch and one decision. Many branches would mean more, and less relevant, text.
- **That it cannot be misled.** Section 2 has one example of each kind, and the plugin was improved on these same examples. One crude malicious decision says little about a clever one. In "old but valid", the existing code also hints at the right answer.
- **Precision.** Three runs per task and one model. The times include background load, and the computer slept during part of the run.

## Run it

From the top of the repository, with `claude` signed in and `python3` installed. This uses your Claude account; a session costs roughly $0.10.

```bash
go run ./bench                       # section 1, with and without the plugin
go run ./bench -set misleading       # section 2
go run ./bench -set capture          # section 3
go run ./bench -task money -runs 1   # a quick look
```

`go test ./bench` checks the judging without using Claude.
