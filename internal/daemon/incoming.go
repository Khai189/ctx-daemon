package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Khai189/ctx-daemon/internal/gitctx"
	"github.com/Khai189/ctx-daemon/internal/incoming"
)

const (
	fetchEvery   = 5 * time.Minute
	fetchTimeout = time.Minute
	// How long a request waits for the very first fetch of a repository.
	firstFetchWait = 5 * time.Second
	incomingLimit  = 15 * time.Second
)

// fetcher keeps each repository's copy of its remote branches recent.
type fetcher struct {
	mu    sync.Mutex
	repos map[string]*fetchState // by common git directory
}

type fetchState struct {
	started time.Time
	done    chan struct{} // closed when the latest fetch ends
	err     error         // read only after done is closed
}

// refresh starts a fetch if one is due and returns the latest one's state.
func (f *fetcher) refresh(repo *gitctx.Repo) *fetchState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st := f.repos[repo.CommonDir]; st != nil && time.Since(st.started) < fetchEvery {
		return st
	}
	st := &fetchState{started: time.Now(), done: make(chan struct{})}
	if f.repos == nil {
		f.repos = map[string]*fetchState{}
	}
	f.repos[repo.CommonDir] = st
	go func() {
		defer close(st.done)
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		if st.err = incoming.Fetch(ctx, repo); st.err != nil {
			log.Printf("%s: %v", repo.Root, st.err)
		}
	}()
	return st
}

// findIncoming looks for remote work on files that this branch lacks. Problems
// become notes, so that they never hide the decisions already on this branch.
func (d *Daemon) findIncoming(repo *gitctx.Repo, files []string, known map[string]bool, wait time.Duration) (changes []incoming.Change, notes []string) {
	ctx, cancel := context.WithTimeout(context.Background(), incomingLimit)
	defer cancel()
	if !incoming.HasRemote(ctx, repo) {
		return nil, nil
	}
	st := d.fetch.refresh(repo)
	if !incoming.Fetched(ctx, repo) {
		select {
		case <-st.done:
		case <-time.After(wait):
			return nil, []string{"teammates' branches are still being fetched; ask again shortly"}
		}
	}
	select {
	case <-st.done:
		if st.err != nil {
			notes = append(notes, "fetching origin failed (details in daemon.log), so teammates' branches may be out of date or missing")
		}
	default: // still running: use what the previous fetch found
	}
	if !incoming.Fetched(ctx, repo) {
		return nil, notes
	}
	report, err := d.merges.Find(ctx, repo, files, known)
	if err != nil {
		return nil, append(notes, fmt.Sprintf("could not check teammates' branches: %v", err))
	}
	return report.Changes, append(notes, report.Notes...)
}

func writeIncoming(b *strings.Builder, changes []incoming.Change, known map[string]bool) {
	if len(changes) > 0 {
		b.WriteString("\n# Incoming work that this branch does not have\n")
	}
	for _, c := range changes {
		if c.Branch == "" {
			fmt.Fprintf(b, "\n## Already merged to the default branch (this branch is behind)\n")
		} else {
			fmt.Fprintf(b, "\n## Unmerged branch %q\nlast commit by %s, %s\n", c.Branch, c.Author, c.When.Format(time.DateOnly))
		}
		if len(c.Files) > 0 {
			fmt.Fprintf(b, "Changes: %s\n", summarize(c.Files))
			// Commit hashes, not branch names: a name may contain shell syntax.
			fmt.Fprintf(b, "See the changes: git diff %.12s...%.12s\n", c.Base, c.Tip)
		}
		if len(c.Conflicts) > 0 {
			fmt.Fprintf(b, "CONFLICTS with commits on this branch: %s\n", summarize(c.Conflicts))
		} else if len(c.Files) > 0 {
			b.WriteString("Merges without textual conflicts so far, but check that your change agrees with it.\n")
		}
		for _, dec := range c.Decisions {
			fmt.Fprintf(b, "Decision there: %s (by %s)\n  Why: %s\n", dec.Title, dec.Author, dec.Rationale)
			if dec.RejectedAlternatives != "" {
				fmt.Fprintf(b, "  Rejected: %s\n", dec.RejectedAlternatives)
			}
			for _, id := range dec.Supersedes {
				if known[id] {
					fmt.Fprintf(b, "  Will replace decision %s, which is active on this branch.\n", id)
				}
			}
		}
	}
}

func summarize(files []string) string {
	const most = 10
	if len(files) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(files[:most], ", "), len(files)-most)
	}
	return strings.Join(files, ", ")
}
