// Package decision reads and writes decision files, the source of truth for shared context.
//
// Each decision is one immutable file in the working tree. Git therefore decides
// which decisions a branch can see, and two branches never edit the same file.
package decision

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Dir is relative to the repository root.
const Dir = ".ctx/decisions"

// format is the version of the file format. Teammates run different releases on
// the same files, so: adding optional fields does not change it, because readers
// ignore fields they do not know; changing the meaning of a field does.
const format = 1

type Decision struct {
	Format               int       `json:"format,omitempty"` // absent means 1
	ID                   string    `json:"id"`
	Title                string    `json:"title"`
	Rationale            string    `json:"rationale"`
	RejectedAlternatives string    `json:"rejected_alternatives,omitempty"`
	Files                []string  `json:"files"`
	Supersedes           []string  `json:"supersedes,omitempty"`
	Author               string    `json:"author"`
	Branch               string    `json:"branch,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
}

// Path returns the decision's file path relative to the repository root.
func Path(id string) string { return Dir + "/" + id + ".json" }

// Save assigns an ID, and a timestamp unless d has one, and writes d under root.
func Save(root string, d *Decision) error {
	id, err := uuid.NewV7() // time-ordered, so directory listings are chronological
	if err != nil {
		return err
	}
	d.Format, d.ID = format, id.String()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	d.CreatedAt = d.CreatedAt.UTC().Truncate(time.Second)
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, Dir), 0o755); err != nil {
		return err
	}
	// Write then rename, so a concurrent Load never sees half a file.
	dst := filepath.Join(root, Path(d.ID))
	if err := os.WriteFile(dst+".tmp", append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(dst+".tmp", dst)
}

// Parse decodes the contents of a decision file called name.
func Parse(name string, data []byte) (Decision, error) {
	var d Decision
	if err := json.Unmarshal(data, &d); err != nil {
		return d, err
	}
	if d.Format > format {
		return d, fmt.Errorf("written by a newer version of ctx-daemon; update to read it")
	}
	if d.ID+".json" != name {
		return d, fmt.Errorf("id %q does not match the file name", d.ID)
	}
	return d, nil
}

// AppliesTo reports whether d covers path: the file itself or a directory above it.
func (d Decision) AppliesTo(path string) bool {
	return slices.ContainsFunc(d.Files, func(f string) bool { return covers(f, path) })
}

// Overlaps reports whether some file could fall under both decisions.
func (d Decision) Overlaps(other Decision) bool {
	return slices.ContainsFunc(d.Files, other.AppliesTo) || slices.ContainsFunc(other.Files, d.AppliesTo)
}

func covers(dir, path string) bool {
	return dir == "." || dir == path || strings.HasPrefix(path, dir+"/")
}

// Load reads every decision present in the working tree. Files that cannot be
// used are described in warnings, so one bad file does not hide the others.
func Load(root string) (decisions []Decision, warnings []string, err error) {
	entries, err := os.ReadDir(filepath.Join(root, Dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		var d Decision
		data, err := os.ReadFile(filepath.Join(root, Dir, e.Name()))
		if err == nil {
			d, err = Parse(e.Name(), data)
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped %s/%s: %v", Dir, e.Name(), err))
			continue
		}
		decisions = append(decisions, d)
	}
	return decisions, warnings, nil
}
