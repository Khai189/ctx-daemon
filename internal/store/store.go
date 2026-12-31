// Package store is the daemon's local SQLite index and claim table.
package store

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Khai189/ctx-daemon/internal/decision"
)

//go:embed schema.sql
var schema string

const searchLimit = 10

type Store struct{ db *sql.DB }

type Claim struct {
	Repo, Path, Session, Author, Editor, Branch, Summary string
	ExpiresAt                                            time.Time
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// The daemon is the only user of this file; one connection avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Find makes the index match decisions, the current contents of worktree, then
// returns those that apply to any of paths, followed by those that match query.
// A decision on a directory applies to everything beneath it.
func (s *Store) Find(worktree string, decisions []decision.Decision, paths []string, query string) ([]decision.Decision, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := reindex(tx, worktree, decisions); err != nil {
		return nil, fmt.Errorf("reindex: %w", err)
	}

	var found []decision.Decision
	seen := map[string]bool{}
	collect := func(q string, args ...any) error {
		rows, err := tx.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			var d decision.Decision
			if err := rows.Scan(&body); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(body), &d); err != nil {
				return err
			}
			if !seen[d.ID] {
				seen[d.ID] = true
				found = append(found, d)
			}
		}
		return rows.Err()
	}

	for _, p := range paths {
		if err := collect(`
			SELECT d.body FROM decisions d
			JOIN decision_files f ON f.worktree = d.worktree AND f.decision_id = d.id
			WHERE d.worktree = ?1
			  AND (f.path = ?2 OR f.path = '.' OR substr(?2, 1, length(f.path) + 1) = f.path || '/')
			ORDER BY d.id DESC`, worktree, p); err != nil {
			return nil, err
		}
	}
	if match := ftsQuery(query); match != "" {
		if err := collect(`
			SELECT d.body FROM decisions_fts x
			JOIN decisions d ON d.worktree = x.worktree AND d.id = x.id
			WHERE decisions_fts MATCH ? AND x.worktree = ?
			ORDER BY x.rank LIMIT ?`, match, worktree, searchLimit); err != nil {
			return nil, err
		}
	}
	return found, tx.Commit()
}

func reindex(tx *sql.Tx, worktree string, decisions []decision.Decision) error {
	for _, table := range []string{"decisions", "decision_files", "decisions_fts"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE worktree = ?", worktree); err != nil {
			return err
		}
	}
	for _, d := range decisions {
		body, err := json.Marshal(d)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO decisions VALUES (?, ?, ?)", worktree, d.ID, string(body)); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO decisions_fts VALUES (?, ?, ?, ?, ?)",
			worktree, d.ID, d.Title, d.Rationale, d.RejectedAlternatives); err != nil {
			return err
		}
		for _, f := range d.Files {
			if _, err := tx.Exec("INSERT OR IGNORE INTO decision_files VALUES (?, ?, ?)", worktree, d.ID, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// ftsQuery quotes each word, so user text is never parsed as FTS5 syntax.
func ftsQuery(text string) string {
	words := strings.Fields(text)
	for i, w := range words {
		words[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	}
	return strings.Join(words, " OR ")
}

// PutClaims adds claims, or renews those the same session already holds. With
// keepSummary, a renewed claim keeps the summary it had.
func (s *Store) PutClaims(claims []Claim, keepSummary bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range claims {
		if _, err := tx.Exec(`
			INSERT INTO claims VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
			ON CONFLICT DO UPDATE SET branch = ?6, expires_at = ?8,
				summary = CASE WHEN ?9 THEN summary ELSE ?7 END`,
			c.Repo, c.Path, c.Session, c.Author, c.Editor, c.Branch, c.Summary, c.ExpiresAt.Unix(), keepSummary); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// OtherClaims returns unexpired claims on paths held by sessions other than session.
func (s *Store) OtherClaims(repo, session string, paths []string, now time.Time) ([]Claim, error) {
	if _, err := s.db.Exec("DELETE FROM claims WHERE expires_at <= ?", now.Unix()); err != nil {
		return nil, err
	}
	pathsJSON, err := json.Marshal(paths)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`
		SELECT repo, path, session, author, editor, branch, summary, expires_at FROM claims
		WHERE repo = ? AND session <> ? AND path IN (SELECT value FROM json_each(?))
		ORDER BY path, expires_at DESC`, repo, session, string(pathsJSON))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var claims []Claim
	for rows.Next() {
		var c Claim
		var exp int64
		if err := rows.Scan(&c.Repo, &c.Path, &c.Session, &c.Author, &c.Editor, &c.Branch, &c.Summary, &exp); err != nil {
			return nil, err
		}
		c.ExpiresAt = time.Unix(exp, 0)
		claims = append(claims, c)
	}
	return claims, rows.Err()
}

func (s *Store) ReleaseSession(session string) error {
	_, err := s.db.Exec("DELETE FROM claims WHERE session = ?", session)
	return err
}
