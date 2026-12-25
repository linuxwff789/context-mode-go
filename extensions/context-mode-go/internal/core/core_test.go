package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func testEnv(t *testing.T) (*Core, Env) {
	t.Helper()
	dir := t.TempDir()
	proj := filepath.Join(dir, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	return &Core{Root: filepath.Join(dir, "data")}, Env{SessionID: "sess-1", Cwd: proj, Agent: "test"}
}

func TestChunkMarkdownSectionsAndCap(t *testing.T) {
	md := "# Top\n\nintro paragraph\n\n## Alpha\n\nalpha body\n\n### Deep\n\ndeep body\n\n## Beta\n\n```go\n" + strings.Repeat("fmt.Println(\"hello\")\n", 400) + "```\n"
	chunks := chunkText(md, "md", MaxChunkBytes)
	if len(chunks) == 0 {
		t.Fatal("no chunks")
	}
	for i, c := range chunks {
		if c.Bytes != len(c.Text) {
			t.Errorf("chunk %d byte count %d != %d", i, c.Bytes, len(c.Text))
		}
		if len(c.Text) > MaxChunkBytes {
			t.Errorf("chunk %d exceeds cap: %d", i, len(c.Text))
		}
	}
	var titles []string
	for _, c := range chunks {
		if !strings.Contains(strings.Join(titles, "|"), c.Title) {
			titles = append(titles, c.Title)
		}
	}
	joined := strings.Join(titles, "|")
	for _, want := range []string{"Top", "Top > Alpha", "Top > Alpha > Deep", "Top > Beta"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing heading title %q in %q", want, joined)
		}
	}
}

func TestChunkTextUTF8Cap(t *testing.T) {
	// 3-byte CJK runes: 2000 runes = 6000 bytes -> 2 chunks of <=4096 bytes.
	text := strings.Repeat("中", 2000)
	chunks := chunkText(text, "text", MaxChunkBytes)
	if len(chunks) != 2 {
		t.Fatalf("want 2 chunks, got %d", len(chunks))
	}
	total := 0
	for i, c := range chunks {
		if len(c.Text) > MaxChunkBytes {
			t.Errorf("chunk %d > cap: %d", i, len(c.Text))
		}
		if !utf8.ValidString(c.Text) {
			t.Errorf("chunk %d broke a rune", i)
		}
		total += len(c.Text)
	}
	if total != len(text) {
		t.Errorf("bytes lost: %d != %d", total, len(text))
	}
}

func TestChunkLogLineSizes(t *testing.T) {
	// A 100 KB single-line-free log must split into 4 KB chunks.
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		b.WriteString("Dec 01 10:00:00 host proc[123]: message number ")
		b.WriteString(strings.Repeat("x", 20))
		b.WriteByte('\n')
	}
	text := b.String()
	chunks := ChunkTextFor(text, "", MaxChunkBytes)
	if len(chunks) < 2 {
		t.Fatalf("want multiple chunks, got %d", len(chunks))
	}
	for _, c := range chunks[:len(chunks)-1] {
		if len(c.Text) != MaxChunkBytes {
			// only the last chunk may be shorter
			t.Fatalf("non-final chunk size %d != %d", len(c.Text), MaxChunkBytes)
		}
	}
}

func TestIndexSearchTrigramTypoAndScopes(t *testing.T) {
	c, e := testEnv(t)
	content := "# Compaction\n\nUse the useEffect hook to connect to the chat server and clean up.\n\n## Auth\n\nAuthentication middleware rejects invalid tokens.\n"
	res := c.Index(e, map[string]any{"content": content, "source": "doc.md"})
	if res.IsError {
		t.Fatalf("index failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "Indexed 1 source(s)") {
		t.Errorf("unexpected index reply: %s", res.Text)
	}
	// exact term
	r := c.Search(e, map[string]any{"queries": []any{"Compaction"}})
	if r.IsError || !strings.Contains(r.Text, "doc.md #") {
		t.Errorf("exact search missed: %s", r.Text)
	}
	// trigram substring
	r = c.Search(e, map[string]any{"queries": []any{"useEff"}})
	if r.IsError || !strings.Contains(r.Text, "doc.md #") {
		t.Errorf("trigram search missed: %s", r.Text)
	}
	// typo correction (missing word in vocab)
	r = c.Search(e, map[string]any{"queries": []any{"authentcation"}})
	if r.IsError || !strings.Contains(r.Text, "doc.md #") {
		t.Errorf("typo search missed: %s", r.Text)
	}
	// scopes: another session with session scope must not see s1's source
	other := e
	other.SessionID = "sess-2"
	r = c.Search(other, map[string]any{"queries": []any{"Compaction"}, "scope": "session"})
	if strings.Contains(r.Text, "doc.md #") {
		t.Errorf("session scope leaked another session: %s", r.Text)
	}
	r = c.Search(other, map[string]any{"queries": []any{"Compaction"}, "scope": "worktree"})
	if !strings.Contains(r.Text, "doc.md #") {
		t.Errorf("worktree scope missed: %s", r.Text)
	}
}

func TestExecuteShellFileIntentAndTimeout(t *testing.T) {
	c, e := testEnv(t)
	if err := os.WriteFile(filepath.Join(e.Cwd, "data.txt"), []byte("hello file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := c.Execute(e, map[string]any{"language": "shell", "code": "echo hi"})
	if r.IsError || r.Text != "hi\n" {
		t.Errorf("echo: %q err=%v", r.Text, r.IsError)
	}
	r = c.Execute(e, map[string]any{"language": "shell", "code": "cat \"$CTX_FILE\"", "file": "data.txt"})
	if r.IsError || r.Text != "hello file\n" {
		t.Errorf("CTX_FILE: %q err=%v", r.Text, r.IsError)
	}
	r = c.Execute(e, map[string]any{"language": "shell", "code": "echo out; echo err >&2; exit 2"})
	if !r.IsError || !strings.Contains(r.Text, "exit 2") || !strings.Contains(r.Text, "err") {
		t.Errorf("exit2: %q err=%v", r.Text, r.IsError)
	}
	big := c.Execute(e, map[string]any{"language": "shell", "code": "for i in $(seq 1 3000); do echo \"line $i alpha beta $i\"; done"})
	if big.IsError {
		t.Fatalf("big output errored: %s", big.Text)
	}
	if len(big.Text) > OutputCap {
		t.Errorf("big output not capped: %d", len(big.Text))
	}
	if !strings.Contains(big.Text, "ctx_search({queries:") {
		t.Errorf("big output lacks pointer line: %q", big.Text[:minInt(200, len(big.Text))])
	}
	if strings.Count(big.Text, "line ") >= 3000 {
		t.Errorf("full output leaked into context")
	}
	withIntent := c.Execute(e, map[string]any{"language": "shell", "code": "for i in $(seq 1 3000); do echo \"line $i alpha beta $i\"; done", "intent": "alpha beta"})
	if withIntent.IsError || len(withIntent.Text) > OutputCap+200 || !strings.Contains(withIntent.Text, "ctx_search({queries:") {
		t.Errorf("intent output not capped/pointed: len=%d err=%v", len(withIntent.Text), withIntent.IsError)
	}
	r = c.Execute(e, map[string]any{"language": "shell", "code": "sleep 5", "timeoutMs": 200})
	if !r.IsError || !strings.Contains(r.Text, "TIMEOUT") {
		t.Errorf("timeout: %q err=%v", r.Text, r.IsError)
	}
}

func TestPolicyReadAndShell(t *testing.T) {
	_, e := testEnv(t)
	big := filepath.Join(e.Cwd, "big.txt")
	if err := os.WriteFile(big, []byte(strings.Repeat("line\n", 5000)), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked, reason := DecideToolCall(e.Cwd, "read", map[string]any{"path": "big.txt"})
	if !blocked || !strings.Contains(reason, "over the one-read limit") {
		t.Errorf("read over cap not blocked: %v %q", blocked, reason)
	}
	blocked, _ = DecideToolCall(e.Cwd, "read", map[string]any{"path": "big.txt", "offset": 1, "limit": 10})
	if blocked {
		t.Errorf("ranged read should be allowed")
	}
	// Pi/PiG host (result replacement available): bash is allowed at
	// tool_call, like the official Pi adapter.
	if b, _ := DecideToolCall(e.Cwd, "bash", map[string]any{"command": "cat big.txt"}); b {
		t.Errorf("Pi host: cat big should be allowed at tool_call")
	}
	// External-hook host (no replacement): shell dumps are blocked.
	blocked, reason = DecideToolCallForHost(e.Cwd, "bash", map[string]any{"command": "cat big.txt"}, false)
	if !blocked || !strings.Contains(reason, "ctx_execute") {
		t.Errorf("cat big not blocked: %v %q", blocked, reason)
	}
	blocked, _ = DecideToolCallForHost(e.Cwd, "bash", map[string]any{"command": "cat big.txt > /dev/null"}, false)
	if blocked {
		t.Errorf("redirected cat should be allowed")
	}
	blocked, _ = DecideToolCallForHost(e.Cwd, "bash", map[string]any{"command": "head -c 100 big.txt"}, false)
	if blocked {
		t.Errorf("bounded head should be allowed")
	}
	blocked, reason = DecideToolCallForHost(e.Cwd, "bash", map[string]any{"command": "curl https://example.com"}, false)
	if !blocked || !strings.Contains(reason, "curl/wget") {
		t.Errorf("curl stdout not blocked: %v %q", blocked, reason)
	}
	blocked, _ = DecideToolCallForHost(e.Cwd, "bash", map[string]any{"command": "curl -o out https://example.com"}, false)
	if blocked {
		t.Errorf("curl -o should be allowed")
	}
	if b, _ := DecideToolCall(e.Cwd, "bash", map[string]any{"command": "curl https://example.com"}); b {
		t.Errorf("Pi host: curl should be allowed at tool_call")
	}
	if blocked, _ := DecideToolCall(e.Cwd, "webfetch", map[string]any{"url": "https://claude.ai/x"}); blocked {
		t.Errorf("never-deny host should be allowed")
	}
}

func TestEncodeToolResultAndPurgeResume(t *testing.T) {
	c, e := testEnv(t)
	big := strings.Repeat("2026-01-01 auth failure root from 203.0.113.42\n", 800)
	res, replaced := c.EncodeToolResult(e, "bash", map[string]any{"command": "cat auth.log"}, big, "call_1")
	if !replaced {
		t.Fatal("large tool result was not replaced")
	}
	if !strings.Contains(res.Text, "Cut, ") || !strings.Contains(res.Text, "ctx_search({queries:") {
		t.Errorf("unexpected replacement: %q", res.Text[:minInt(200, len(res.Text))])
	}
	if len(res.Text) > OutputCap {
		t.Errorf("replacement too large: %d", len(res.Text))
	}
	r := c.Search(e, map[string]any{"queries": []any{"auth failure root"}})
	if !strings.Contains(r.Text, "Bash:cat auth.log#call_1") {
		t.Errorf("indexed tool result not searchable: %.300s", r.Text)
	}
	if _, ok := c.EncodeToolResult(e, "bash", map[string]any{"command": "echo hi"}, "hi\n", "call_2"); ok {
		t.Errorf("small result should not be replaced")
	}
	// resume shows prompt + event
	c.HookInput(e, "please debug the auth failure")
	rv := c.Resume(e, map[string]any{})
	if !strings.Contains(rv.Text, "please debug the auth failure") {
		t.Errorf("resume missing prompt: %.300s", rv.Text)
	}
	if len(rv.Text) > StateBudget {
		t.Errorf("resume exceeds state budget: %d", len(rv.Text))
	}
	// purge source removes it
	pr := c.Purge(e, map[string]any{"source": "Bash:cat auth.log#call_1"})
	if pr.IsError || !strings.Contains(pr.Text, "deleted 1") {
		t.Errorf("purge source: %s", pr.Text)
	}
	r = c.Search(e, map[string]any{"queries": []any{"auth failure root"}})
	if strings.Contains(r.Text, "Bash:cat auth.log#call_1") {
		t.Errorf("purged source still searchable: %.200s", r.Text)
	}
}
