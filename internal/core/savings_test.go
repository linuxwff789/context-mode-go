package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeMarkdown(size int) string {
	var b strings.Builder
	sec := 0
	for b.Len() < size {
		sec++
		fmt.Fprintf(&b, "\n## Section %d: compaction and session continuity\n\n", sec)
		fmt.Fprintf(&b, "The session snapshot stores the last task, files changed and error summaries so a new turn can resume. ")
		fmt.Fprintf(&b, "Each chunk is indexed with SQLite FTS5 and searched by intent before the model reads raw tool output. ")
		fmt.Fprintf(&b, "Decision records keep the user's choice for later steps of the same task. Token budget stays small.\n\n")
		for i := 0; i < 6; i++ {
			fmt.Fprintf(&b, "- detail %d: rate limit backoff, retry budget, cache warm, sandbox timeout and permission check for tool calls.\n", i)
		}
	}
	return b.String()
}

func makeSyslog(lines int) string {
	var b strings.Builder
	hosts := []string{"web-01", "web-02", "db-01", "cache-01", "api-03"}
	msgs := []string{
		"Accepted publickey for deploy from 10.0.3.14 port 51234 ssh2",
		"Failed password for root from 203.0.113.42 port 44510 ssh2",
		"authentication failure; rhost=198.51.100.7 user=alice",
		"pam_unix(sudo:session): session opened for user root by admin(uid=1000)",
		"Invalid user bob from 192.168.1.20 port 53422",
		"session closed for user www-data",
	}
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, "Dec %02d %02d:%02d:%02d %s proc[%d]: %s\n", i%28+1, i%24, i%60, (i*7)%60, hosts[i%len(hosts)], 1000+i%5000, msgs[i%len(msgs)])
	}
	return b.String()
}

func makeTestOutput(size int) string {
	var b strings.Builder
	pass, fail := 0, 0
	for b.Len() < size {
		for i := 0; i < 20; i++ {
			pass++
			fmt.Fprintf(&b, "PASS  src/core/feature-%d.test.ts > handles case %d correctly (%d ms)\n", pass%97, i, pass%40)
		}
		fail++
		fmt.Fprintf(&b, "FAIL  src/core/feature-%d.test.ts > rejects invalid token\n", fail)
		fmt.Fprintf(&b, "Error: expected 401 but received 500 at auth middleware check\n")
	}
	return b.String()
}

func TestSavingsReport(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Core{Root: filepath.Join(dir, "data")}
	e := Env{SessionID: "s1", Cwd: proj, Agent: "test"}
	row := func(name string, raw, sent int, note string) {
		pct := 0.0
		if raw > 0 {
			pct = 100 * (1 - float64(sent)/float64(raw))
		}
		t.Logf("%-42s raw=%9d B  context=%7d B  kept=%5.1f%%  %s", name, raw, sent, pct, note)
	}

	// Read large markdown file -> tool_call denial message only
	doc := makeMarkdown(60000)
	if err := os.WriteFile(filepath.Join(proj, "doc.md"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked, reason := DecideToolCall(proj, "read", map[string]any{"path": "doc.md"})
	row("Read 60 KB markdown (no range)", len(doc), len(reason), fmt.Sprintf("blocked=%v", blocked))

	// Bash cat of a 5.47 MB log -> tool_call denial message only
	syslog := makeSyslog(60000)
	if err := os.MkdirAll(filepath.Join(proj, "big"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "big/syslog.log"), []byte(syslog), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked, reason = DecideToolCall(proj, "bash", map[string]any{"command": "cat big/syslog.log"})
	_ = blocked
	_ = reason
	// Pi/PiG host: tool_call allows cat; tool_result replacement cuts the output.
	catRes, catOK := c.EncodeToolResult(e, "bash", map[string]any{"command": "cat big/syslog.log"}, syslog, "call_cat")
	row("Bash cat 5.47 MB syslog", len(syslog), len(catRes.Text), fmt.Sprintf("tool_call blocked=%v tool_result replaced=%v", blocked, catOK))
	// External-hook host: blocked at tool_call with a deny message.
	blocked, reason = DecideToolCallForHost(proj, "bash", map[string]any{"command": "cat big/syslog.log"}, false)
	row("Bash cat 5.47 MB (external hook)", len(syslog), len(reason), fmt.Sprintf("blocked=%v", blocked))

	// ctx_execute cat the log with an intent -> matched sections
	r := c.Execute(e, map[string]any{"language": "shell", "code": "cat big/syslog.log", "intent": "authentication failure root"})
	row("ctx_execute 5.47 MB + intent", len(syslog), len(r.Text), fmt.Sprintf("isError=%v", r.IsError))

	// ctx_execute 400 KB raw output, no intent -> tail preview + pointer
	r = c.Execute(e, map[string]any{"language": "shell", "code": "head -c 400000 /dev/zero | tr '\\0' x"})
	row("ctx_execute 400 KB no intent", 400000, len(r.Text), fmt.Sprintf("isError=%v", r.IsError))

	// tool_result path: an allowed command returning 50 KB test output is cut
	testOut := makeTestOutput(50000)
	res, ok := c.EncodeToolResult(e, "bash", map[string]any{"command": "npm test"}, testOut, "call_1")
	row("tool_result 50 KB test output", len(testOut), len(res.Text), fmt.Sprintf("replaced=%v", ok))

	// tool_result path: an allowed bash command dumping the 5.47 MB log is cut
	res, ok = c.EncodeToolResult(e, "bash", map[string]any{"command": "grep failed big/syslog.log"}, syslog, "call_2")
	row("tool_result 5.47 MB log output", len(syslog), len(res.Text), fmt.Sprintf("replaced=%v", ok))

	// index reply + 20 search queries over the 60 KB doc
	ir := c.Index(e, map[string]any{"path": "doc.md"})
	row("ctx_index 60 KB doc (reply only)", len(doc), len(ir.Text), "")
	qs := make([]any, 0, 20)
	for _, q := range []string{"compaction", "session continuity", "snapshot", "files changed", "error summaries", "resume", "SQLite FTS5", "intent search", "token budget", "decision records", "session snapshot", "new turn", "raw tool output", "chunk index", "model reads", "later steps", "same task", "retry budget", "cache warm", "permission check"} {
		qs = append(qs, q)
	}
	sr := c.Search(e, map[string]any{"queries": qs})
	row("ctx_search 20 queries over 60 KB doc", len(doc), len(sr.Text), "")

	t.Logf("before_agent_start payload (Go): %d B", len(c.BeforeAgentStartPayload(e)))

	// contextual note: what passes through unchanged
	small, _ := DecideToolCall(proj, "read", map[string]any{"path": "doc.md", "offset": 1, "limit": 20})
	t.Logf("small/ranged reads always allowed: blocked=%v", small)
}
