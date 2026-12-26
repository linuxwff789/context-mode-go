package core

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestReplaceThresholdLoweredAndDedupesIdenticalOutput(t *testing.T) {
	c, e := testEnv(t)

	small := strings.Repeat("ok\n", 100) // 300 B: stays inline
	if _, replaced := c.EncodeToolResult(e, "bash", map[string]any{"command": "echo ok"}, small, "call_small"); replaced {
		t.Fatal("300 B output should stay inline")
	}
	mid := strings.Repeat("2026-01-01 auth failure root from 203.0.113.42\n", 100) // ~4.2 KB
	res, replaced := c.EncodeToolResult(e, "bash", map[string]any{"command": "cat auth.log"}, mid, "call_1")
	if !replaced {
		t.Fatal("4.2 KB output should be indexed under the 4 KB trigger")
	}
	if !strings.Contains(res.Text, "Cut, ") {
		t.Fatalf("unexpected replace reply: %q", res.Text)
	}

	// Identical output again: pointer to the first source, no new source row.
	res2, replaced2 := c.EncodeToolResult(e, "bash", map[string]any{"command": "cat auth.log"}, mid, "call_2")
	if !replaced2 {
		t.Fatal("duplicate output was not replaced")
	}
	if !strings.Contains(res2.Text, "identical to earlier output") {
		t.Fatalf("duplicate reply missing note: %q", res2.Text)
	}
	if !strings.Contains(res.Text, "source:\"s") || !strings.Contains(res2.Text, "source:\"s") {
		t.Fatalf("missing source handle: %q / %q", res.Text, res2.Text)
	}
	handle1 := res.Text[strings.LastIndex(res.Text, "source:\"")+len("source:\""):]
	handle1 = handle1[:strings.Index(handle1, "\"")]
	handle2 := res2.Text[strings.LastIndex(res2.Text, "source:\"")+len("source:\""):]
	handle2 = handle2[:strings.Index(handle2, "\"")]
	if handle1 != handle2 {
		t.Fatalf("duplicate should reuse source handle: %q vs %q", handle1, handle2)
	}

	st, err := c.open(e)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var sources int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != 1 {
		t.Fatalf("duplicate output created %d sources, want 1", sources)
	}
	var storedSHA string
	if err := st.DB.QueryRow(`SELECT sha256 FROM sources LIMIT 1`).Scan(&storedSHA); err != nil {
		t.Fatal(err)
	}
	if storedSHA != textHash(mid) {
		t.Fatalf("sha256 column = %q, want %q", storedSHA, textHash(mid))
	}

	// Same text in another session must not reuse the first session's source.
	e2 := e
	e2.SessionID = "other-session"
	res3, ok := c.EncodeToolResult(e2, "bash", map[string]any{"command": "cat auth.log"}, mid, "call_3")
	if !ok || strings.Contains(res3.Text, "identical") {
		t.Fatalf("cross-session dedupe should not happen: %q", res3.Text)
	}
}

func TestLongIntentIsTruncatedInHandleLine(t *testing.T) {
	c, e := testEnv(t)
	big := strings.Repeat("x", 5000)
	longCmd := "cat " + strings.Repeat("a", 300)
	res, ok := c.EncodeToolResult(e, "bash", map[string]any{"command": longCmd}, big, "call_long")
	if !ok {
		t.Fatal("large output not replaced")
	}
	if len(res.Text) > 600 {
		t.Fatalf("pointer line too long (%d): %q", len(res.Text), res.Text)
	}
	if strings.Contains(res.Text, strings.Repeat("a", 150)) {
		t.Fatalf("long intent was echoed: %q", res.Text)
	}
}

func TestOwnToolsAreNotReplaced(t *testing.T) {
	c, e := testEnv(t)
	text := strings.Repeat("search result line\n", 500) // > ReplaceTriggerBytes
	if _, replaced := c.EncodeToolResult(e, "ctx_search", map[string]any{"queries": []any{"x"}}, text, "call_ctx"); replaced {
		t.Fatal("ctx_search output must not be cut again")
	}
	if _, replaced := c.EncodeToolResult(e, "ctx_execute", map[string]any{"language": "shell"}, text, "call_exec"); replaced {
		t.Fatal("ctx_execute output must not be cut again")
	}
	// Outputs under the restored 4 KB trigger stay inline.
	if _, replaced := c.EncodeToolResult(e, "bash", map[string]any{"command": "ls -la"}, strings.Repeat("x", 3000), "call_mid"); replaced {
		t.Fatal("3 KB output should stay inline")
	}
}

func TestOpenStoreMigratesOldSourcesTable(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "old.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	oldSchema := `CREATE TABLE sources (
	  id INTEGER PRIMARY KEY AUTOINCREMENT,
	  session_id TEXT NOT NULL, worktree TEXT NOT NULL, agent TEXT NOT NULL,
	  kind TEXT NOT NULL, label TEXT NOT NULL, bytes_total INTEGER NOT NULL,
	  chunk_count INTEGER NOT NULL, created_ts INTEGER NOT NULL,
	  created_at TEXT NOT NULL, accessed_ts INTEGER NOT NULL,
	  chunk_lo INTEGER, chunk_hi INTEGER)`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	db.Close()
	p := &Project{Root: dir, Worktree: dir, Hash: "test", DBPath: dbPath, Agent: "pig"}
	st, err := OpenStore(p)
	if err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	defer st.Close()
	if _, err := st.DB.Exec(`INSERT INTO sources(session_id,worktree,agent,kind,label,bytes_total,chunk_count,created_ts,created_at,accessed_ts,sha256) VALUES ('s','w','pig','content','l',1,1,1,'t',1,'deadbeef')`); err != nil {
		t.Fatalf("sha256 column missing after migration: %v", err)
	}
	// cleanup file handle
	_ = os.Remove(dbPath)
}

func TestDataRootDefaultsUnderPigStateAndMigratesLegacy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CONTEXT_MODE_GO_HOME", "")
	legacy := filepath.Join(home, ".context-mode-go", "projects", "x")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "marker"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := DataRoot()
	want := filepath.Join(home, ".pig", "state", "context-mode-go")
	if root != want {
		t.Fatalf("DataRoot = %q, want %q", root, want)
	}
	if data, err := os.ReadFile(filepath.Join(root, "projects", "x", "marker")); err != nil || string(data) != "old" {
		t.Fatalf("legacy data not migrated: %q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".context-mode-go")); !os.IsNotExist(err) {
		t.Fatalf("legacy directory should be gone after rename: %v", err)
	}
	// Override still wins and is not migrated.
	override := filepath.Join(home, "custom-root")
	t.Setenv("CONTEXT_MODE_GO_HOME", override)
	if got := DataRoot(); got != override {
		t.Fatalf("override DataRoot = %q, want %q", got, override)
	}
}
