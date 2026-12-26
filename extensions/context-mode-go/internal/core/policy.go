package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// readDenyMessage mirrors the official one-read-limit message.
func readDenyMessage(abs string, size int64) string {
	return fmt.Sprintf(`context-mode: %d B file, over the one-read limit. Call ctx_execute({language:"shell",code:"cat \"$CTX_FILE\"",file:%s})`, size, jsonString(abs))
}

func canonicalTool(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read", "read_file":
		return "Read"
	case "bash", "shell":
		return "Bash"
	case "webfetch", "web_fetch", "fetch", "fetch_url":
		return "WebFetch"
	}
	return name
}

func hasRangeInput(input map[string]any) bool {
	for _, k := range []string{"offset", "limit", "view_range", "start_line", "end_line"} {
		if v, ok := input[k]; ok && v != nil {
			return true
		}
	}
	return false
}

func readPaths(input map[string]any) []string {
	var out []string
	for _, k := range []string{"file_path", "absolute_path", "path", "filePath"} {
		if s, ok := input[k].(string); ok && s != "" {
			out = append(out, s)
			break
		}
	}
	if list, ok := input["filePaths"].([]any); ok {
		for _, it := range list {
			if s, ok := it.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func isMediaFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico", ".avif", ".tiff", ".tif", ".heic", ".svg":
		return true
	}
	return false
}

var neverDenyHosts = map[string]bool{"claude.ai": true, "claude.site": true, "claudeusercontent.com": true}

func neverDenyURL(raw string) bool {
	u, err := parseURLHost(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u)
	if neverDenyHosts[host] {
		return true
	}
	for h := range neverDenyHosts {
		if strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func denyMessage(kind, match string) string {
	what := map[string]string{
		"curl":     "This curl/wget call",
		"http":     "This inline HTTP call",
		"build":    "This build command",
		"webfetch": "WebFetch",
	}[kind]
	tool := "ctx_execute"
	if kind == "webfetch" {
		tool = "ctx_index, ctx_search"
	}
	var call string
	if kind == "webfetch" {
		call = fmt.Sprintf(`{"url":%s}`, jsonString(match))
	} else {
		call = fmt.Sprintf(`{"language":"shell","code":%s,"intent":"state what you need"}`, jsonString(match))
	}
	return "context-mode: " + what + " sends its body into the conversation.\n" +
		"Run it here instead; the full output is indexed and only the part that matches your intent comes back.\n" +
		"Tool: " + tool + "\n" + call
}

// DecideToolCall inspects a tool call before it runs and decides whether to
// block it (and why), for a host whose tool_result hook replaces oversized
// results (Pi/PiG). On such a host the official plugin allows large shell
// dumps and curl/wget at tool_call time and cuts them at tool_result instead.
func DecideToolCall(cwd, name string, input map[string]any) (blocked bool, reason string) {
	return DecideToolCallForHost(cwd, name, input, true)
}

// DecideToolCallForHost is DecideToolCall with an explicit host capability
// flag. hostReplaces=false models harnesses without a replacing tool_result
// hook (external hook agents), where Bash dumps, curl/wget and inline HTTP
// calls are denied at tool_call time exactly like the official plugin does.
func DecideToolCallForHost(cwd, name string, input map[string]any, hostReplaces bool) (blocked bool, reason string) {
	canon := canonicalTool(name)
	switch canon {
	case "Read":
		if hasRangeInput(input) {
			return false, ""
		}
		for _, p := range readPaths(input) {
			abs := resolvePath(cwd, p)
			st, err := os.Stat(abs)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			if st.Size() <= OutputCap || isMediaFile(abs) {
				continue
			}
			return true, readDenyMessage(abs, st.Size())
		}
	case "Bash":
		if hostReplaces {
			// The official Pi adapter skips the shell-dump and curl/inline-HTTP
			// denies when the host replaces large tool results; the Read rule
			// above still applies.
			return false, ""
		}
		cmd, _ := input["command"].(string)
		return checkBash(cwd, cmd)
	case "WebFetch":
		u, _ := input["url"].(string)
		if u != "" && !neverDenyURL(u) {
			return true, denyMessage("webfetch", u)
		}
	}
	return false, ""
}

// shellSegments splits a shell command on unquoted ; && || | and newlines.
// It returns the segments and whether each segment pipes into the next.
func shellSegments(cmd string) (segs []string, pipesOut []bool, redirects []bool) {
	var cur strings.Builder
	var quote byte
	escaped := false
	inRedirect := false
	currentRedirect := false
	flush := func(pipe bool) {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if s != "" {
			segs = append(segs, s)
			pipesOut = append(pipesOut, pipe)
			redirects = append(redirects, currentRedirect)
		}
		currentRedirect = false
		_ = inRedirect
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
			cur.WriteByte(c)
		case '\'', '"':
			quote = c
			cur.WriteByte(c)
		case '>':
			// file redirect (not >& fd duplication)
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				cur.WriteString(">&")
				i++
			} else {
				currentRedirect = true
				cur.WriteByte(c)
			}
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				flush(false)
				i++
			} else {
				flush(true)
			}
		case ';':
			flush(false)
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				flush(false)
				i++
			} else {
				cur.WriteByte(c)
			}
		case '\n':
			flush(false)
		default:
			cur.WriteByte(c)
		}
	}
	flush(false)
	return
}

// shellFields splits one simple command into words, respecting quotes.
func shellFields(seg string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	has := false
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			has = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' {
				escaped = true
			} else {
				cur.WriteByte(c)
			}
			has = true
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '\'', '"':
			quote = c
			has = true
		case ' ', '\t':
			if has {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteByte(c)
			has = true
		}
	}
	if has {
		out = append(out, cur.String())
	}
	return out
}

var (
	reInlineHTTP = []*regexp.Regexp{
		regexp.MustCompile(`\brequests\.(get|post|put)\(`),
		regexp.MustCompile(`\burllib\.request`),
		regexp.MustCompile(`\bhttp\.(get|request)\(`),
		regexp.MustCompile(`\bfetch\(\s*["'\x60]https?://`),
		regexp.MustCompile(`\bInvoke-WebRequest\b`),
	}
	reSedQuiet = regexp.MustCompile(`^[\d$,;pnsq!]+$`)
)

func checkBash(cwd, cmd string) (bool, string) {
	if strings.TrimSpace(cmd) == "" {
		return false, ""
	}
	segs, pipes, redirects := shellSegments(cmd)
	dir := cwd
	for i, seg := range segs {
		fields := shellFields(seg)
		if len(fields) == 0 {
			continue
		}
		name := strings.ToLower(filepath.Base(fields[0]))
		if name == "cd" && len(fields) == 2 {
			dir = resolvePath(dir, fields[1])
			continue
		}
		// inline HTTP calls in any command text
		for _, re := range reInlineHTTP {
			if re.MatchString(seg) && !redirects[i] {
				return true, denyMessage("http", cmd)
			}
		}
		if name == "curl" || name == "wget" {
			if !redirects[i] && !pipes[i] && !curlWritesFile(name, fields[1:]) {
				return true, denyMessage("curl", cmd)
			}
			continue
		}
		if name == "cat" || name == "head" || name == "tail" || name == "sed" || name == "jq" || name == "less" || name == "more" || name == "bat" {
			// Output redirected to a file or piped to another command does not
			// enter the conversation.
			if redirects[i] || pipes[i] {
				continue
			}
			if name == "head" || name == "tail" {
				if boundedCount(fields[1:]) {
					continue
				}
			}
			if name == "sed" {
				if sedBounded(fields[1:]) {
					continue
				}
			}
			target := dumpTarget(name, fields[1:])
			if target == "" {
				continue
			}
			abs := resolvePath(dir, target)
			st, err := os.Stat(abs)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			if st.Size() > OutputCap {
				return true, readDenyMessage(abs, st.Size())
			}
		}
	}
	return false, ""
}

func curlWritesFile(name string, args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if name == "curl" {
			if a == "-o" || a == "--output" || a == "-O" || a == "--remote-name" || a == "--remote-name-all" {
				return true
			}
			if strings.HasPrefix(a, "--output=") || strings.HasPrefix(a, "-o") && len(a) > 2 {
				return true
			}
		} else {
			if a == "-O" || a == "--output-document" || strings.HasPrefix(a, "--output-document=") || strings.HasPrefix(a, "-O") && len(a) > 2 {
				return true
			}
		}
	}
	return false
}

// boundedCount reports whether head/tail flags bound the output to <= cap.
func boundedCount(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := ""
		if a == "-n" || a == "--lines" || a == "-c" || a == "--bytes" {
			if i+1 < len(args) {
				val = args[i+1]
			}
		} else if strings.HasPrefix(a, "--lines=") || strings.HasPrefix(a, "--bytes=") {
			val = a[strings.IndexByte(a, '=')+1:]
		} else if len(a) > 2 && (strings.HasPrefix(a, "-n") || strings.HasPrefix(a, "-c")) {
			val = a[2:]
		} else if len(a) > 1 && a[0] == '-' && isAllDigits(a[1:]) {
			val = a[1:]
		}
		if val != "" {
			val = strings.TrimSpace(val)
			if isAllDigits(val) {
				n := 0
				_ = json.Unmarshal([]byte(val), &n)
				if n <= OutputCap {
					return true
				}
			}
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func sedBounded(args []string) bool {
	quiet := false
	script := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-n" || a == "--quiet" || a == "--silent" {
			quiet = true
			continue
		}
		if a == "-e" && i+1 < len(args) {
			script = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if script == "" {
			script = a
		}
	}
	return quiet && script != "" && reSedQuiet.MatchString(script)
}

// dumpTarget returns the input file a dump command reads, or "".
func dumpTarget(name string, args []string) string {
	// strip a leading filter argument for jq/sed
	var positional []string
	skipNext := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if skipNext {
			skipNext = false
			continue
		}
		if a == "--" {
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			if name == "head" || name == "tail" {
				if a == "-n" || a == "--lines" || a == "-c" || a == "--bytes" || a == "-e" {
					skipNext = true
				}
			} else if name == "sed" && a == "-e" {
				skipNext = true
			} else if name == "jq" {
				// jq flags taking a value
				if a == "--arg" || a == "--argjson" || a == "--slurpfile" || a == "--rawfile" || a == "-f" || a == "--from-file" || a == "-L" || a == "--indent" {
					skipNext = true
				}
			}
			continue
		}
		positional = append(positional, a)
	}
	switch name {
	case "jq":
		if len(positional) < 2 {
			return ""
		}
		return positional[len(positional)-1]
	case "sed":
		if len(positional) < 2 {
			return ""
		}
		return positional[len(positional)-1]
	default:
		if len(positional) == 0 {
			return ""
		}
		return positional[len(positional)-1]
	}
}

func parseURLHost(raw string) (string, error) {
	i := strings.Index(raw, "://")
	if i < 0 {
		return "", fmt.Errorf("no scheme")
	}
	rest := raw[i+3:]
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		rest = rest[:j]
	}
	if j := strings.LastIndex(rest, "@"); j >= 0 {
		rest = rest[j+1:]
	}
	if j := strings.LastIndex(rest, ":"); j >= 0 && !strings.HasPrefix(rest, "[") {
		rest = rest[:j]
	}
	if rest == "" {
		return "", fmt.Errorf("no host")
	}
	return rest, nil
}

// ── tool_result encoding ───────────────────────────────────────────────────

func mainLabel(canon string, input map[string]any, callID string, turn int) string {
	cmd, _ := input["command"].(string)
	if cmd == "" {
		cmd, _ = input["file_path"].(string)
	}
	if cmd == "" {
		cmd, _ = input["path"].(string)
	}
	first := firstLine(cmd)
	if first == "" {
		first = canon
	}
	label := canon + ":" + first
	if r := []rune(label); len(r) > SourceLabelMaxChars {
		label = string(r[:SourceLabelMaxChars])
	}
	id := callID
	if id == "" {
		id = fmt.Sprintf("%d", turn)
	}
	return label + "#" + id
}

func toolIntent(canon string, input map[string]any) string {
	for _, k := range []string{"description", "command", "file_path", "path", "pattern", "url", "i"} {
		if s, ok := input[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return canon
}

func toolPrimaryPath(canon string, input map[string]any) string {
	for _, k := range []string{"file_path", "path", "filePath"} {
		if s, ok := input[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func replaceHandleLine(intent, handle string, bytes int) string {
	var queries []string
	if intent != "" && len(intent) <= EchoMaxBytes {
		queries = append(queries, jsonString(intent))
	}
	queries = append(queries, `""`)
	suffix := ` ([""] in order)`
	return fmt.Sprintf("Cut, %d B. Call ctx_search({queries:[%s], source:%s})%s", bytes, strings.Join(queries, ","), jsonString(handle), suffix)
}

func duplicateHandleLine(intent, handle string, bytes int) string {
	var queries []string
	if intent != "" && len(intent) <= EchoMaxBytes {
		queries = append(queries, jsonString(intent))
	}
	queries = append(queries, `""`)
	suffix := ` ([""] in order)`
	return fmt.Sprintf("Cut, %d B (identical to earlier output). Call ctx_search({queries:[%s], source:%s})%s", bytes, strings.Join(queries, ","), jsonString(handle), suffix)
}

// EncodeToolResult indexes a large tool result and returns the cut reply.
// It returns (result, true) when the result was replaced.
func (c *Core) EncodeToolResult(e Env, name string, input map[string]any, text, callID string) (Result, bool) {
	canon := canonicalTool(name)
	// context-mode's own tools already cap and summarize their output. Cutting
	// a ctx_search reply again turns the recovery hint into a loop and forces
	// the model to re-read everything through extra Bash calls.
	if strings.HasPrefix(canon, "ctx_") {
		return Result{}, false
	}
	if len(text) <= ReplaceTriggerBytes {
		return Result{}, false
	}
	label := mainLabel(canon, input, callID, e.Turn)
	intent := toolIntent(canon, input)
	st, err := c.open(e)
	if err != nil {
		return Result{}, false
	}
	defer st.Close()
	if dup, dupErr := st.FindReusableSource(e.SessionID, textHash(text)); dupErr == nil && dup != nil {
		out := duplicateHandleLine(intent, sourceHandle(dup.ID), len(text)) + "\n"
		c.logEvent(st, e, Event{Kind: "replace", Tool: canon, Path: toolPrimaryPath(canon, input), Bytes: len(text), SandboxBytes: len(text), ReturnedBytes: len(out)})
		return Result{Text: out}, true
	}
	idx, err := st.IndexText(e.SessionID, c.agentOf(e), label, KindContent, text, false)
	if err != nil {
		return Result{}, false
	}
	lastPrompt := ""
	if evs, err := st.QueryEvents(e.SessionID, []string{"prompt"}, 1); err == nil && len(evs) > 0 {
		lastPrompt = evs[0].Body
	}
	rankQuery := ""
	rankQuerySet := false
	if strings.TrimSpace(lastPrompt) != "" {
		rankQuery = intent + " " + lastPrompt
		rankQuerySet = true
	}
	handle := sourceHandle(idx.ID)
	handleLine := replaceHandleLine(intent, handle, len(text))
	more := moreLine(intent, label)
	budget := ReplaceReturnBytes + len("\n"+more) - 1 - len(handleLine)
	if budget < 0 {
		budget = 0
	}
	picked, skipped := SelectChunks(idx.ChunksA, intent, rankQuery, rankQuerySet, budget, false, 0)
	out := picked
	if skipped {
		out = strings.TrimRight(out, "\n") + "\n" + more
	}
	if out != "" {
		out += "\n"
	}
	out += handleLine
	c.logEvent(st, e, Event{Kind: "replace", Tool: canon, Path: toolPrimaryPath(canon, input), Bytes: len(text), SandboxBytes: len(text), ReturnedBytes: len(out)})
	return Result{Text: out}, true
}

// HookInput records a user prompt in the journal.
func (c *Core) HookInput(e Env, text string) {
	st, err := c.open(e)
	if err != nil {
		return
	}
	defer st.Close()
	c.logEvent(st, e, Event{Kind: "prompt", Body: capBytes(text, 8192), Bytes: len(text), ReturnedBytes: 0})
}

// HookCompact records a compaction and returns a short state summary.
func (c *Core) HookCompact(e Env) string {
	st, err := c.open(e)
	if err != nil {
		return ""
	}
	defer st.Close()
	c.logEvent(st, e, Event{Kind: "compact"})
	res := c.Resume(e, map[string]any{})
	return res.Text
}

// BeforeAgentStartPayload returns the system-prompt payload to inject.
func (c *Core) BeforeAgentStartPayload(e Env) string {
	payload := Instructions
	st, err := c.open(e)
	if err != nil {
		return payload
	}
	defer st.Close()
	var n int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? OR worktree = ?`, e.SessionID, st.Proj.Worktree).Scan(&n); err == nil && n > 0 {
		payload += "\n" + ResumeText
	}
	return payload
}
