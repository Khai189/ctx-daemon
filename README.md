# ctx-daemon

Shared, branch-aware memory for AI coding agents (Claude Code, Cursor, and other MCP clients).

**Your agent knows what your teammates are about to merge, and why.** Before editing a file, an agent sees the decisions behind it and any unmerged teammate branches that change it, including the decisions on those branches. Everything is stored in the repository and shared by ordinary `git push`; there is no server.

Status: early. macOS, Linux and Windows. Needs Git 2.38 or newer.

In a [small benchmark](bench/README.md) of tasks where a teammate's unmerged decision matters, Claude followed that decision in 15 of 15 sessions with the plugin and 0 of 15 without. The sessions with the plugin took about twice as long.

## How it works

```text
editor --stdio/MCP--> ctx-mcp --unix socket--> ctx-daemon --> .ctx/decisions/*.json  (shared, committed)
                                                          --> SQLite                 (local index and claims)
```

- **`ctx-mcp`** is started by each editor window. It forwards tool calls and starts the daemon if needed.
- **`ctx-daemon`** runs once per user. It reads decisions, searches them, and tracks which session is editing what.

| Tool | Purpose |
|---|---|
| `record_decision` | Save a decision, its reasons and rejected alternatives |
| `get_file_context` | Decisions on this branch, teammates' unmerged changes and decisions, and edit warnings |
| `claim_file_intent` | Announce edits for 15 minutes (advisory, this machine only) |

## Install

Everyone installs the two programs, on macOS, Linux or Windows 10 and later:

```bash
go install github.com/Khai189/ctx-daemon/cmd/...@latest
```

They go to `~/go/bin` (`%USERPROFILE%\go\bin` on Windows), which must be on the PATH that your editor sees.

**Claude Code:** install the plugin. It sets up the tools and the hooks:

```bash
claude plugin marketplace add Khai189/ctx-daemon
claude plugin install ctx@ctx-daemon
```

If you added the server with `claude mcp add` before, remove it, or every tool appears twice.

**Cursor** (`.cursor/mcp.json`):

```json
{"mcpServers": {"ctx": {"command": "ctx-mcp", "args": ["-dir", "${workspaceFolder}"]}}}
```

Then add this to `CLAUDE.md` or your Cursor rules. With the Claude Code plugin, only the second sentence is needed:

> Before modifying files, call `get_file_context` and `claim_file_intent`. After an architectural choice or a rejected approach, call `record_decision` and commit the file it creates with your change.

## Claude Code hooks

- **When Claude opens a file**, it is told about the decisions, unmerged work and other sessions that concern it. This happens on `Read` because text from a hook reaches Claude together with the tool's result: on `Edit`, that is after the edit.
- **When Claude edits a file**, the file is claimed for 15 minutes, so other sessions on the machine are warned. News since the file was read is passed on too.
- Each session is told once, and again when something changes or the conversation is compacted.
- The hooks never block a tool. Problems go to `daemon.log`.
- Files changed through shell commands do not trigger them.

## Mixed teams

People on different systems and versions can share one repository:

| Difference | Handling |
|---|---|
| Path separators, letter case, accented names | Decisions store paths exactly as Git spells them |
| Line endings | Decision files are read with either kind |
| Branches such as `Fix` and `fix`, or `aux` | Kept apart, also where the file system cannot |
| Older version reading newer decisions | Unknown fields are ignored; an incompatible format is reported, not misread |
| Two versions on one machine | Incompatible versions run separate daemons, which do not see each other's edit claims |

WSL and Windows count as two machines, so claims are not shared between them.

## Design notes

**One committed file per decision.** Git determines which decisions a branch has. Matching a recorded commit hash against `HEAD` does not work: a decision recorded before a branch's first commit points at the shared base commit and shows up on every branch, and a squash or rebase merge discards the commit, losing the decision. Separate files also avoid the merge conflicts that concurrent appends to one JSONL file cause.

**Uncommitted decisions are labelled.** Git carries untracked files across `git switch`, so these are shown with the branch they were recorded on.

**Decisions are immutable.** To change one, record another that `supersedes` it.

**Decisions are input to other people's agents.** Review `.ctx/` changes in pull requests as you would code, and keep secrets out of them.

The local index, socket and log are in the user cache directory (`~/Library/Caches/ctx-daemon`, `~/.cache/ctx-daemon` or `%LocalAppData%\ctx-daemon`), or `$CTX_STATE_DIR` if set. The daemon exits after an hour without requests and starts again when needed. To use a new version sooner, stop the process whose ID is in `daemon.lock`.

## Incoming work

`get_file_context` also reports work on `origin` that the current branch lacks: unmerged branches, and newer commits on the default branch.

- **Merged means merged by content.** Each branch is merged in memory, and only what that would change is reported. Squash, rebase and cherry-pick give commits new hashes, so hashes alone would keep reporting branches that have already landed. If the lines were edited again after landing, the branch's patches are looked up in the history instead.
- **Branches are measured against the default branch**, so work merged by others is not blamed on every branch that contains it.
- **Clean merges are reported too.** Two branches can merge without conflicts and still disagree; the decisions show that where Git cannot.
- **Your refs are not touched.** Branches are fetched into `refs/ctx/`, when a session starts and then at most every 5 minutes while tools are used. Updating `refs/remotes` in the background would weaken `git push --force-with-lease`. These refs do appear in `git log --all`, and `git push --mirror` would push them.

Limits:

- Only pushed work is visible, and only on a remote called `origin`.
- Branches without commits for 30 days, and all but the 50 most recent, are skipped; the output says so.
- A branch made from another unmerged branch reports that branch's changes too. A branch aimed at something other than the default branch reports the difference between the two.
- If a squash merge was altered while merging and the same lines were edited again later, the old branch is still reported until it is deleted.
- Conflicts are predicted against committed work, not uncommitted edits.

## Roadmap

1. Benchmark outdated and irrelevant decisions, and larger repositories.
2. Pull request check for open branches that make decisions about the same files.
3. `ctx` command: `status`, `log`, `doctor`.
4. Flag decisions whose files have been renamed, deleted or heavily changed.
