package daemon

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Khai189/ctx-daemon/internal/api"
	"github.com/Khai189/ctx-daemon/internal/decision"
	"github.com/Khai189/ctx-daemon/internal/gitctx"
)

// Claude Code stops passing hook text through in full at 10,000 characters.
const maxHookText = 9000

// How long opening a file may wait for the very first fetch of a repository.
const hookFetchWait = 3 * time.Second

// noOutput tells Claude Code that the hook has nothing to say.
const noOutput = "{}"

// hook answers a Claude Code hook. It never blocks a tool, and logs its problems
// instead of returning them, because an error would be shown on every file access.
//
// Claude receives hook text together with the tool's result. Text that arrives
// with an edit is therefore too late for that edit, which is why the plugin also
// runs this for Read: Claude Code has the model read a file before editing it.
func (d *Daemon) hook(req api.Request, a api.HookArgs) string {
	if a.Event != "PreToolUse" {
		// The conversation was cleared or compacted: what it was told is gone.
		d.shown.forget(req.Session)
		return noOutput
	}
	text, err := d.hookText(req, a)
	if err != nil {
		log.Printf("hook for %s: %v", a.File, err)
	}
	if text == "" {
		return noOutput
	}
	out, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": a.Event, "additionalContext": text}})
	if err != nil {
		log.Printf("hook for %s: %v", a.File, err)
		return noOutput
	}
	return string(out)
}

func (d *Daemon) hookText(req api.Request, a api.HookArgs) (string, error) {
	if !filepath.IsAbs(a.File) {
		return "", fmt.Errorf("not an absolute path")
	}
	// Use the file's own repository: it may be another worktree than the session's.
	dir := filepath.Dir(a.File)
	for {
		if _, err := os.Stat(dir); err == nil || dir == filepath.Dir(dir) {
			break
		}
		dir = filepath.Dir(dir) // the tool may be about to create it
	}
	repo, err := gitctx.Inspect(dir)
	if err != nil {
		return "", nil // not in a repository
	}
	files, err := relPaths(repo, []string{a.File})
	if err != nil {
		return "", nil // for example inside .git
	}
	if a.Tool != "Read" {
		if err := d.Store.PutClaims(newClaims(repo, req, files, "editing", time.Now()), true); err != nil {
			return "", err
		}
	}
	f, err := d.gather(repo, req.Session, files, "", hookFetchWait)
	if err != nil {
		return "", err
	}
	if len(f.claims)+len(f.decisions)+len(f.incoming) == 0 {
		return "", nil
	}
	if !d.shown.isNew(req.Session, a.Agent+"\x00"+a.File, f.fingerprint()) {
		return "", nil
	}
	text := fmt.Sprintf("Shared project context for %s (from ctx-daemon):\n%s", files[0], f.render())
	if len(text) > maxHookText {
		text = strings.ToValidUTF8(text[:maxHookText], "") + "\n[Shortened. The get_file_context tool returns all of it.]"
	}
	return text, nil
}

// fingerprint changes when there is something new to say. Expiry times are left
// out, as they change constantly.
func (f *findings) fingerprint() string {
	var b strings.Builder
	for _, c := range f.claims {
		fmt.Fprintln(&b, "claim", c.Session, c.Path, c.Summary)
	}
	for _, dec := range f.decisions {
		fmt.Fprintln(&b, "decision", dec.ID, f.uncommitted[decision.Path(dec.ID)])
	}
	for _, c := range f.incoming {
		fmt.Fprintln(&b, "incoming", c.Branch, c.Tip, len(c.Conflicts))
	}
	return b.String()
}

// shown remembers what each session was told, so that it is not told twice.
type shown struct {
	mu       sync.Mutex
	sessions map[string]map[string]string
}

func (s *shown) isNew(session, subject, fingerprint string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[session][subject] == fingerprint {
		return false
	}
	if s.sessions == nil {
		s.sessions = map[string]map[string]string{}
	}
	if s.sessions[session] == nil {
		s.sessions[session] = map[string]string{}
	}
	s.sessions[session][subject] = fingerprint
	return true
}

func (s *shown) forget(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, session)
}
