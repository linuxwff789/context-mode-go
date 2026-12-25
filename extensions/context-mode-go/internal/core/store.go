package core

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Project identifies the local database for one worktree.
type Project struct {
	Root     string // data root (~/.pig/state/context-mode-go by default)
	Worktree string // resolved worktree / project root
	Hash     string // 16 hex characters derived from Worktree
	DBPath   string
	Agent    string
}

// DataRoot returns the directory holding all context-mode-go databases.
// Default lives under ~/.pig/state so PiG's backup includes it.
// CONTEXT_MODE_GO_HOME overrides the default.
func DataRoot() string {
	if v := strings.TrimSpace(os.Getenv("CONTEXT_MODE_GO_HOME")); v != "" {
		if strings.HasPrefix(v, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				v = filepath.Join(home, v[2:])
			}
		}
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".context-mode-go"
	}
	root := filepath.Join(home, ".pig", "state", "context-mode-go")
	legacy := filepath.Join(home, ".context-mode-go")
	// One-time migration from the old location so existing indexes and stats
	// survive the upgrade.
	if _, statErr := os.Stat(root); os.IsNotExist(statErr) {
		if info, oldErr := os.Stat(legacy); oldErr == nil && info.IsDir() {
			_ = os.MkdirAll(filepath.Dir(root), 0o755)
			_ = os.Rename(legacy, root)
		}
	}
	return root
}

// ResolveWorktree returns the real path of the nearest directory with a .git
// entry at or above cwd, or cwd itself when no repository is found.
func ResolveWorktree(cwd string) string {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = cwd
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	dir := abs
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return abs
}

// ResolveProject builds the project descriptor for cwd and agent.
func ResolveProject(cwd, agent string) *Project {
	wt := ResolveWorktree(cwd)
	sum := sha256.Sum256([]byte(wt))
	hash := hex.EncodeToString(sum[:8])
	root := DataRoot()
	return &Project{
		Root:     root,
		Worktree: wt,
		Hash:     hash,
		DBPath:   filepath.Join(root, "projects", hash, "context.db"),
		Agent:    agent,
	}
}

var schemaStatements = []string{
	`PRAGMA busy_timeout = 5000`,
	`PRAGMA journal_mode = WAL`,
	`CREATE TABLE IF NOT EXISTS events (
	  seq            INTEGER PRIMARY KEY AUTOINCREMENT,
	  session_id     TEXT NOT NULL,
	  worktree       TEXT NOT NULL,
	  agent          TEXT NOT NULL,
	  kind           TEXT NOT NULL,
	  tool           TEXT,
	  key            TEXT,
	  path           TEXT,
	  ok             INTEGER,
	  exit_code      INTEGER,
	  bytes          INTEGER,
	  body           TEXT,
	  turn           INTEGER NOT NULL DEFAULT 0,
	  sandbox_bytes  INTEGER NOT NULL DEFAULT 0,
	  returned_bytes INTEGER NOT NULL DEFAULT 0,
	  created_at     INTEGER NOT NULL,
	  accessed_at    INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_events_session_kind_seq ON events(session_id, kind, seq)`,
	`CREATE INDEX IF NOT EXISTS idx_events_worktree_seq ON events(worktree, seq, session_id, kind)`,
	`CREATE TABLE IF NOT EXISTS sources (
	  id          INTEGER PRIMARY KEY AUTOINCREMENT,
	  session_id  TEXT NOT NULL,
	  worktree    TEXT NOT NULL,
	  agent       TEXT NOT NULL,
	  kind        TEXT NOT NULL,
	  label       TEXT NOT NULL,
	  bytes_total INTEGER NOT NULL,
	  chunk_count INTEGER NOT NULL,
	  created_ts  INTEGER NOT NULL,
	  created_at  TEXT NOT NULL,
	  accessed_ts INTEGER NOT NULL,
	  chunk_lo    INTEGER,
	  chunk_hi    INTEGER,
	  sha256      TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sources_accessed ON sources(accessed_ts)`,
	`CREATE INDEX IF NOT EXISTS idx_sources_session ON sources(session_id, id)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS chunks USING fts5(
	  source_id UNINDEXED,
	  session_id UNINDEXED,
	  worktree UNINDEXED,
	  agent UNINDEXED,
	  ord UNINDEXED,
	  body,
	  title,
	  tokenize = 'porter unicode61 remove_diacritics 2'
	)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_tri USING fts5(
	  body,
	  title,
	  tokenize = 'trigram',
	  content = ''
	)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_vocab USING fts5vocab(chunks, 'row')`,
	`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
}

// Store is an open project database.
type Store struct {
	DB   *sql.DB
	Path string
	Proj *Project
	mu   sync.Mutex
}

// OpenStore opens (and creates if needed) the project database.
func OpenStore(p *Project) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(p.DBPath), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", p.DBPath)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range schemaStatements {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	if err := ensureSourcesSHA(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema migration: %w", err)
	}
	return &Store{DB: db, Path: p.DBPath, Proj: p}, nil
}

// ensureSourcesSHA adds the content-hash column to databases created before
// deduplication existed, then builds the lookup index.
func ensureSourcesSHA(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(sources)`)
	if err != nil {
		return err
	}
	hasSHA := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "sha256" {
			hasSHA = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !hasSHA {
		if _, err := db.Exec(`ALTER TABLE sources ADD COLUMN sha256 TEXT`); err != nil {
			return err
		}
	}
	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS idx_sources_sha ON sources(session_id, sha256, id)`)
	return err
}

func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// FindReusableSource returns an earlier source in this session with identical
// content, so a repeated tool output only needs a pointer instead of a new
// index entry and inline preview.
func (s *Store) FindReusableSource(sessionID, sha string) (*IndexedSource, error) {
	if sha == "" {
		return nil, nil
	}
	var out IndexedSource
	err := s.DB.QueryRow(`SELECT id, label, kind, chunk_count, bytes_total FROM sources
		WHERE session_id = ? AND sha256 = ? ORDER BY id DESC LIMIT 1`, sessionID, sha).
		Scan(&out.ID, &out.Label, &out.Kind, &out.Chunks, &out.Bytes)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.DB == nil {
		return nil
	}
	return s.DB.Close()
}

// IndexedSource describes the result of indexing one piece of text.
type IndexedSource struct {
	ID      int64
	Label   string
	Kind    string
	Chunks  int
	Bytes   int
	ChunksA []Chunk
}

// IndexText chunks text and inserts a source plus its chunks into both FTS
// tables. kind is the source kind (path/content/url); markdown detection is
// applied automatically unless forceMD is true.
func (s *Store) IndexText(sessionID, agent, label, kind, text string, forceMD bool) (*IndexedSource, error) {
	var chunks []Chunk
	if forceMD {
		chunks = chunkText(text, "md", MaxChunkBytes)
	} else {
		chunks = ChunkTextFor(text, "", MaxChunkBytes)
	}
	total := 0
	for _, c := range chunks {
		total += c.Bytes
	}
	now := time.Now().UnixMilli()
	sha := textHash(text)
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO sources(session_id, worktree, agent, kind, label, bytes_total, chunk_count, created_ts, created_at, accessed_ts, sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, s.Proj.Worktree, agent, kind, label, total, len(chunks), now, time.UnixMilli(now).UTC().Format(time.RFC3339Nano), now, sha)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	insertChunk, err := tx.Prepare(`INSERT INTO chunks(source_id, session_id, worktree, agent, ord, body, title) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer insertChunk.Close()
	insertTri, err := tx.Prepare(`INSERT INTO chunks_tri(rowid, body, title) VALUES (?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer insertTri.Close()
	lo, hi := int64(0), int64(0)
	for _, c := range chunks {
		r, err := insertChunk.Exec(id, sessionID, s.Proj.Worktree, agent, c.Ord, c.Text, c.Title)
		if err != nil {
			return nil, err
		}
		rid, err := r.LastInsertId()
		if err != nil {
			return nil, err
		}
		if _, err := insertTri.Exec(rid, c.Text, c.Title); err != nil {
			return nil, err
		}
		if lo == 0 || rid < lo {
			lo = rid
		}
		if rid > hi {
			hi = rid
		}
	}
	if len(chunks) > 0 {
		if _, err := tx.Exec(`UPDATE sources SET chunk_lo = ?, chunk_hi = ? WHERE id = ?`, lo, hi, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &IndexedSource{ID: id, Label: label, Kind: kind, Chunks: len(chunks), Bytes: total, ChunksA: chunks}, nil
}

// sourceHandle returns the short base36 handle "s1k" for a source id.
func sourceHandle(id int64) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	if id <= 0 {
		return "s0"
	}
	out := ""
	for id > 0 {
		out = string(digits[id%36]) + out
		id /= 36
	}
	return "s" + out
}

// InsertEvent appends a journal row.
func (s *Store) InsertEvent(e Event) (int64, error) {
	now := time.Now().UnixMilli()
	if e.CreatedAt == 0 {
		e.CreatedAt = now
	}
	res, err := s.DB.Exec(`INSERT INTO events(session_id, worktree, agent, kind, tool, key, path, ok, exit_code, bytes, body, turn, sandbox_bytes, returned_bytes, created_at, accessed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.SessionID, s.Proj.Worktree, e.Agent, e.Kind, nullStr(e.Tool), nullStr(e.Key), nullStr(e.Path), e.OK, e.ExitCode, e.Bytes, e.Body, e.Turn, e.SandboxBytes, e.ReturnedBytes, e.CreatedAt, e.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Event is one journal row.
type Event struct {
	Seq           int64
	SessionID     string
	Agent         string
	Kind          string
	Tool          string
	Key           string
	Path          string
	OK            *int
	ExitCode      *int
	Bytes         int
	Body          string
	Turn          int
	SandboxBytes  int
	ReturnedBytes int
	CreatedAt     int64
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// QueryEvents returns events for a session filtered by kind list (empty means all).
func (s *Store) QueryEvents(sessionID string, kinds []string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT seq, session_id, agent, kind, coalesce(tool,''), coalesce(key,''), coalesce(path,''), ok, exit_code, coalesce(bytes,0), coalesce(body,''), turn, sandbox_bytes, returned_bytes, created_at FROM events WHERE session_id = ?`
	args := []any{sessionID}
	if len(kinds) > 0 {
		ph := make([]string, len(kinds))
		for i, k := range kinds {
			ph[i] = "?"
			args = append(args, k)
		}
		q += " AND kind IN (" + strings.Join(ph, ",") + ")"
	}
	q += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var tool, key, path, body string
		var ok, exit sql.NullInt64
		if err := rows.Scan(&e.Seq, &e.SessionID, &e.Agent, &e.Kind, &tool, &key, &path, &ok, &exit, &e.Bytes, &body, &e.Turn, &e.SandboxBytes, &e.ReturnedBytes, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Tool, e.Key, e.Path, e.Body = tool, key, path, body
		if ok.Valid {
			v := int(ok.Int64)
			e.OK = &v
		}
		if exit.Valid {
			v := int(exit.Int64)
			e.ExitCode = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EventBySeq returns one event of a session.
func (s *Store) EventBySeq(sessionID string, seq int64) (*Event, error) {
	rows, err := s.DB.Query(`SELECT seq, session_id, agent, kind, coalesce(tool,''), coalesce(key,''), coalesce(path,''), ok, exit_code, coalesce(bytes,0), coalesce(body,''), turn, sandbox_bytes, returned_bytes, created_at FROM events WHERE session_id = ? AND seq = ?`, sessionID, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, sql.ErrNoRows
	}
	var e Event
	var tool, key, path, body string
	var ok, exit sql.NullInt64
	if err := rows.Scan(&e.Seq, &e.SessionID, &e.Agent, &e.Kind, &tool, &key, &path, &ok, &exit, &e.Bytes, &body, &e.Turn, &e.SandboxBytes, &e.ReturnedBytes, &e.CreatedAt); err != nil {
		return nil, err
	}
	e.Tool, e.Key, e.Path, e.Body = tool, key, path, body
	return &e, nil
}

// PurgeScope removes stored data and returns the number of deleted source rows.
func (s *Store) PurgeScope(sessionID string, source string, all bool) (int64, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	switch {
	case all:
		if _, err := tx.Exec(`INSERT INTO chunks_tri(chunks_tri) VALUES ('delete-all')`); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM chunks`); err != nil {
			return 0, err
		}
		r, err := tx.Exec(`DELETE FROM sources`)
		if err != nil {
			return 0, err
		}
		n, _ = r.RowsAffected()
		if _, err := tx.Exec(`DELETE FROM events WHERE worktree = ?`, s.Proj.Worktree); err != nil {
			return 0, err
		}
	case sessionID != "":
		// contentless FTS5 needs the old values on delete
		if _, err := tx.Exec(`INSERT INTO chunks_tri(chunks_tri, rowid, body, title) SELECT 'delete', rowid, body, title FROM chunks WHERE session_id = ?`, sessionID); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM chunks WHERE session_id = ?`, sessionID); err != nil {
			return 0, err
		}
		r, err := tx.Exec(`DELETE FROM sources WHERE session_id = ?`, sessionID)
		if err != nil {
			return 0, err
		}
		n, _ = r.RowsAffected()
		if _, err := tx.Exec(`DELETE FROM events WHERE session_id = ?`, sessionID); err != nil {
			return 0, err
		}
	case source != "":
		ids, err := s.sourceIDsForLabel(tx, source)
		if err != nil {
			return 0, err
		}
		for _, id := range ids {
			if _, err := tx.Exec(`INSERT INTO chunks_tri(chunks_tri, rowid, body, title) SELECT 'delete', rowid, body, title FROM chunks WHERE source_id = ?`, id); err != nil {
				return 0, err
			}
			if _, err := tx.Exec(`DELETE FROM chunks WHERE source_id = ?`, id); err != nil {
				return 0, err
			}
			if _, err := tx.Exec(`DELETE FROM sources WHERE id = ?`, id); err != nil {
				return 0, err
			}
			n++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) sourceIDsForLabel(tx *sql.Tx, label string) ([]int64, error) {
	rows, err := tx.Query(`SELECT id FROM sources WHERE label = ? OR label = ?`, label, strings.ReplaceAll(label, "\\", "/"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Stats summarizes the stored data for this project.
type Stats struct {
	Sources     int64
	Chunks      int64
	BytesTotal  int64
	Calls       int64
	MadeBytes   int64
	SentBytes   int64
	KeptBytes   int64
	ByTool      map[string]ToolStat
	RecentDaily map[string]int64
}

// ToolStat is per-tool savings.
type ToolStat struct {
	Calls int64
	Made  int64
	Sent  int64
	Kept  int64
}

// GetStats computes ctx_stats aggregates from sources and events.
func (s *Store) GetStats() (*Stats, error) {
	st := &Stats{ByTool: map[string]ToolStat{}, RecentDaily: map[string]int64{}}
	if err := s.DB.QueryRow(`SELECT COUNT(*), COALESCE(SUM(chunk_count),0), COALESCE(SUM(bytes_total),0) FROM sources`).Scan(&st.Sources, &st.Chunks, &st.BytesTotal); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT COALESCE(tool,'?'), COUNT(*), COALESCE(SUM(sandbox_bytes),0), COALESCE(SUM(returned_bytes),0) FROM events WHERE kind IN ('index','cmd','replace') GROUP BY COALESCE(tool,'?')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tool string
		var calls, made, sent int64
		if err := rows.Scan(&tool, &calls, &made, &sent); err != nil {
			return nil, err
		}
		kept := made - sent
		if kept < 0 {
			kept = 0
		}
		st.Calls += calls
		st.MadeBytes += made
		st.SentBytes += sent
		st.KeptBytes += kept
		st.ByTool[tool] = ToolStat{Calls: calls, Made: made, Sent: sent, Kept: kept}
	}
	return st, rows.Err()
}
