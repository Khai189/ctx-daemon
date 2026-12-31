// Command ctx-mcp is the MCP stdio server that editors launch. It forwards tool
// calls to ctx-daemon and keeps no state beyond a session ID.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Khai189/ctx-daemon/internal/api"
	"github.com/Khai189/ctx-daemon/internal/ipc"
)

// instructions reach every agent that connects, so nobody has to edit rule files.
const instructions = `This project keeps its decisions in the repository, where teammates' agents see them.

Call record_decision when a choice was made that a teammate could not tell from the code and might undo: the user gave a reason or a constraint, or an approach was tried or considered and rejected. Record it with the change it belongs to, in the user's terms, and mention it in your reply so that the user can review the file. Do not record routine edits, bug fixes that explain themselves, or your own guesses at reasons.

If a recorded decision no longer holds, record the new one with supersedes.`

func main() {
	log.SetFlags(0) // stderr only: stdout carries the protocol
	dir := flag.String("dir", "", "project directory (default: $CLAUDE_PROJECT_DIR, then the current directory)")
	flag.Parse()
	if *dir == "" {
		*dir = os.Getenv("CLAUDE_PROJECT_DIR")
	}
	if *dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			log.Fatal(err)
		}
		*dir = wd
	}

	s := &shim{session: uuid.NewString(), dir: *dir}
	server := mcp.NewServer(&mcp.Implementation{Name: "ctx-mcp", Version: "0.3.0"}, &mcp.ServerOptions{Instructions: instructions})
	addTool[api.RecordArgs](server, s, api.ToolRecord,
		"Save an architectural decision, constraint or rejected approach as a file in the repository, so teammates' agents see it on every branch that contains it.")
	addTool[api.ContextArgs](server, s, api.ToolContext,
		"Get what to know before modifying files: decisions recorded on the current branch, teammates' unmerged branches that change the same files and the decisions behind them, and other sessions editing them now.")
	addTool[api.ClaimArgs](server, s, api.ToolClaim,
		"Announce for 15 minutes that you are editing files, and learn whether another session on this machine already is. Advisory: it does not block edits.")

	addTool[api.HookArgs](server, s, api.ToolHook,
		"Used by this server's Claude Code hooks. Agents should call get_file_context instead.")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		// Fails harmlessly outside a repository.
		ipc.Call(api.Request{Op: api.OpPrepare, Session: s.session, Dir: s.dir})
	}()
	err := server.Run(ctx, &mcp.StdioTransport{})
	if s.claimed.Load() {
		if _, rerr := ipc.Call(api.Request{Op: api.OpRelease, Session: s.session}); rerr != nil {
			log.Printf("release claims: %v", rerr)
		}
	}
	if err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

type shim struct {
	session, dir string
	claimed      atomic.Bool // whether there is anything to release at exit
}

func addTool[A any](server *mcp.Server, s *shim, name, description string) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(_ context.Context, req *mcp.CallToolRequest, args A) (*mcp.CallToolResult, any, error) {
			raw, err := json.Marshal(args)
			if err != nil {
				return nil, nil, err
			}
			editor := "unknown editor"
			if p := req.Session.InitializeParams(); p != nil && p.ClientInfo != nil {
				editor = p.ClientInfo.Name
			}
			if name == api.ToolClaim || name == api.ToolHook {
				s.claimed.Store(true)
			}
			text, err := ipc.Call(api.Request{Op: name, Session: s.session, Editor: editor, Dir: s.dir, Args: raw})
			if err != nil && name == api.ToolHook {
				// An error would be shown on every file access.
				log.Printf("hook: %v", err)
				text, err = "{}", nil
			}
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
}
