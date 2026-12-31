package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Khai189/ctx-daemon/internal/api"
)

// TestEndToEnd runs the real binaries: several editors start at once with no
// daemon running, and must all end up sharing one.
func TestEndToEnd(t *testing.T) {
	bin, repo := t.TempDir(), t.TempDir()
	// Not t.TempDir: its long path can exceed the unix socket limit.
	state, err := os.MkdirTemp("", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	for _, c := range [][]string{
		{"go", "build", "-o", bin + "/", "../..."},
		{"git", "init", "-q", repo},
	} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", c, err, out)
		}
	}
	t.Cleanup(func() { stopDaemon(t, state) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	connect := func() (*mcp.ClientSession, error) {
		cmd := exec.Command(filepath.Join(bin, "ctx-mcp"), "-dir", repo)
		cmd.Env = append(os.Environ(), "CTX_STATE_DIR="+state)
		cmd.Stderr = os.Stderr
		client := mcp.NewClient(&mcp.Implementation{Name: "test-editor", Version: "1"}, nil)
		return client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	}
	claim := func(s *mcp.ClientSession) (string, error) {
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: api.ToolClaim,
			Arguments: map[string]any{"files": []string{"x.go"}, "intent_summary": "edit"}})
		if err != nil {
			return "", err
		}
		return res.Content[0].(*mcp.TextContent).Text, nil
	}

	const editors = 5
	var wg sync.WaitGroup
	sessions := make([]*mcp.ClientSession, editors)
	for i := range sessions {
		wg.Go(func() {
			s, err := connect()
			if err != nil {
				t.Errorf("connect: %v", err)
				return
			}
			sessions[i] = s
			if text, err := claim(s); err != nil || !strings.HasPrefix(text, "Claimed") {
				t.Errorf("claim = %q, %v", text, err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	text, err := claim(sessions[0])
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(text, "test-editor"); n != editors-1 {
		t.Errorf("saw %d other sessions, want %d:\n%s", n, editors-1, text)
	}

	tools, err := sessions[0].ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 3 {
		t.Errorf("ListTools = %v, %v; want 3 tools", tools, err)
	}

	// Disconnecting releases claims.
	for _, s := range sessions[1:] {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}
	if text, err = claim(sessions[0]); err != nil || strings.Contains(text, "WARNING") {
		t.Errorf("after others disconnected: %q, %v", text, err)
	}
	sessions[0].Close()
}

func stopDaemon(t *testing.T, state string) {
	data, err := os.ReadFile(filepath.Join(state, "v1", "daemon.lock"))
	if err != nil {
		return // never started
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Errorf("daemon.lock: %v", err)
		return
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Errorf("stop daemon: %v", err)
	}
}
