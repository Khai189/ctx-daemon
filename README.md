# ctx-daemon

Shared, branch-aware memory for AI coding agents (Claude Code, Cursor, and other MCP clients).

**Your agent knows what your teammates are about to merge, and why.** Before editing a file, an agent sees the decisions behind it and any unmerged teammate branches that change it, including the decisions on those branches. Everything is stored in the repository and shared by ordinary `git push`; there is no server.

Status: early. macOS and Linux only. Needs Git 2.38 or newer.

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

```bash
go install ./cmd/...
```

Claude Code:

```bash
claude mcp add ctx -- "$(go env GOPATH)/bin/ctx-mcp"
```

Cursor (`.cursor/mcp.json`; use the full path to `ctx-mcp` if it is not on the editor's PATH):

```json
{"mcpServers": {"ctx": {"command": "ctx-mcp", "args": ["-dir", "${workspaceFolder}"]}}}
```

Then add to `CLAUDE.md` or your Cursor rules:

> Before modifying files, call `get_file_context` and `claim_file_intent`. After an architectural choice or a rejected approach, call `record_decision` and commit the file it creates with your change.

## Design notes

**One committed file per decision.** Git determines which decisions a branch has. Matching a recorded commit hash against `HEAD` does not work: a decision recorded before a branch's first commit points at the shared base commit and shows up on every branch, and a squash or rebase merge discards the commit, losing the decision. Separate files also avoid the merge conflicts that concurrent appends to one JSONL file cause.

**Uncommitted decisions are labelled.** Git carries untracked files across `git switch`, so these are shown with the branch they were recorded on.

**Decisions are immutable.** To change one, record another that `supersedes` it.

**Decisions are input to other people's agents.** Review `.ctx/` changes in pull requests as you would code, and keep secrets out of them.

The local index, socket and log are in the user cache directory (`~/Library/Caches/ctx-daemon` on macOS), or `$CTX_STATE_DIR` if set. They can be deleted while the daemon is stopped. The daemon's PID is in `v1/daemon.lock`; stop it with `kill` after installing a new version, and the next tool call starts the new one.

## Incoming work

`get_file_context` also reports work on `origin` that the current branch lacks: unmerged branches, and newer commits on the default branch.

- **Merged means merged by content.** Each branch is merged in memory, and only what that would change is reported. Squash, rebase and cherry-pick give commits new hashes, so hashes alone would keep reporting branches that have already landed. If the lines were edited again after landing, the branch's patches are looked up in the history instead.
- **Branches are measured against the default branch**, so work merged by others is not blamed on every branch that contains it.
- **Clean merges are reported too.** Two branches can merge without conflicts and still disagree; the decisions show that where Git cannot.
- **Your refs are not touched.** Branches are fetched into `refs/ctx/`, at most every 5 minutes and only when a tool is used. Updating `refs/remotes` in the background would weaken `git push --force-with-lease`. These refs do appear in `git log --all`, and `git push --mirror` would push them.

Limits:

- Only pushed work is visible, and only on a remote called `origin`.
- Branches without commits for 30 days, and all but the 50 most recent, are skipped; the output says so.
- A branch made from another unmerged branch reports that branch's changes too. A branch aimed at something other than the default branch reports the difference between the two.
- If a squash merge was altered while merging and the same lines were edited again later, the old branch is still reported until it is deleted.
- Conflicts are predicted against committed work, not uncommitted edits.

## Roadmap

1. Editor hooks that supply this context before each edit, so it does not depend on the agent remembering to call a tool.
2. Pull request check for open branches that make decisions about the same files.
3. `ctx` command: `status`, `log`, `doctor`.
4. Flag decisions whose files have been renamed, deleted or heavily changed.
5. Windows support.
