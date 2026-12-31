// Package api holds the types exchanged between the ctx-mcp shim and the daemon.
// The *Args types also define the MCP tool input schemas.
package api

import "encoding/json"

const (
	ToolRecord  = "record_decision"
	ToolContext = "get_file_context"
	ToolClaim   = "claim_file_intent"
	// ToolHook is called by the Claude Code plugin's hooks, not by agents.
	ToolHook = "claude_code_hook"
	// OpPrepare is sent by the shim at startup, so that teammates' branches are
	// already fetched when the first file is opened. It is not an MCP tool.
	OpPrepare = "prepare"
	// OpRelease is sent by the shim when its editor disconnects. It is not an MCP tool.
	OpRelease = "release_session"
)

type RecordArgs struct {
	Title                string   `json:"title" jsonschema:"Short summary of the decision"`
	Rationale            string   `json:"rationale" jsonschema:"Why this approach was chosen. This is committed to the repository: never include secrets."`
	RejectedAlternatives string   `json:"rejected_alternatives,omitempty" jsonschema:"Approaches tried or considered and why they were rejected"`
	Files                []string `json:"files" jsonschema:"Files or directories this applies to, relative to the repository root. Use . for the whole repository."`
	Supersedes           []string `json:"supersedes,omitempty" jsonschema:"IDs of earlier decisions this one replaces"`
}

type ContextArgs struct {
	Files []string `json:"files" jsonschema:"Files about to be edited, relative to the repository root"`
	Query string   `json:"query,omitempty" jsonschema:"Optional keywords to also search all decisions for"`
}

type ClaimArgs struct {
	Files         []string `json:"files" jsonschema:"Files about to be edited, relative to the repository root"`
	IntentSummary string   `json:"intent_summary" jsonschema:"What you are about to change"`
}

type HookArgs struct {
	Event string `json:"event" jsonschema:"Hook event name"`
	Tool  string `json:"tool,omitempty" jsonschema:"Tool about to run"`
	File  string `json:"file,omitempty" jsonschema:"Absolute path the tool will use"`
	Agent string `json:"agent,omitempty" jsonschema:"Subagent ID, if any"`
}

type Request struct {
	Op      string          `json:"op"`
	Session string          `json:"session"`
	Editor  string          `json:"editor"`
	Dir     string          `json:"dir"`
	Args    json.RawMessage `json:"args,omitempty"`
}

type Response struct {
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}
