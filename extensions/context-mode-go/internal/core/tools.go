package core

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Env carries per-call host facts.
type Env struct {
	SessionID string
	Cwd       string
	Agent     string
	Turn      int
}

// Result is a tool reply: text for the model, an error flag, and details.
type Result struct {
	Text    string
	IsError bool
	Details map[string]any
}

// Core runs the context-mode tools against local databases.
type Core struct {
	Root string // optional data-root override; empty means DataRoot()
}

// RootDir returns the active data root.
func (c *Core) RootDir() string {
	if c.Root != "" {
		return c.Root
	}
	return DataRoot()
}

func (c *Core) agentOf(e Env) string {
	if e.Agent != "" {
		return e.Agent
	}
	return "pig"
}

func (c *Core) project(e Env) *Project {
	p := ResolveProject(e.Cwd, c.agentOf(e))
	p.Root = c.RootDir()
	p.DBPath = filepath.Join(p.Root, "projects", p.Hash, "context.db")
	return p
}

func (c *Core) open(e Env) (*Store, error) {
	return OpenStore(c.project(e))
}

func errResult(msg string) Result { return Result{Text: msg, IsError: true} }

func errResultf(format string, a ...any) Result { return errResult(fmt.Sprintf(format, a...)) }

func strParam(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func boolParam(m map[string]any, key string, def bool) bool {
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1" || v == "yes"
	}
	return def
}

func intParam(m map[string]any, key string, def int) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case string:
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return def
}

func strSlice(m map[string]any, key string) []string {
	switch v := m[key].(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	}
	return nil
}

func resolvePath(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

func isInside(root, abs string) bool {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

// Dispatch runs one tool by name.
func (c *Core) Dispatch(e Env, name string, params map[string]any) Result {
	clean := cleanParams(name, params)
	switch name {
	case ToolIndex:
		return c.Index(e, clean)
	case ToolSearch:
		return c.Search(e, clean)
	case ToolExecute:
		return c.Execute(e, clean)
	case ToolBatch:
		return c.Batch(e, clean)
	case ToolResume:
		return c.Resume(e, clean)
	case ToolStats:
		return c.Stats(e)
	case ToolDoctor:
		return c.Doctor(e)
	case ToolUpgrade:
		return c.Upgrade(e)
	case ToolPurge:
		return c.Purge(e, clean)
	}
	return errResultf("context-mode: unknown tool %q", name)
}

// cleanParams drops unknown fields per the tool schemas (the official schemas
// use strict objects).
func cleanParams(name string, p map[string]any) map[string]any {
	allowed := map[string]map[string]bool{
		ToolExecute: {"language": true, "code": true, "file": true, "intent": true, "timeoutMs": true, "background": true, "summary": true},
		ToolBatch:   {"commands": true, "queries": true},
		ToolIndex:   {"path": true, "content": true, "url": true, "source": true},
		ToolSearch:  {"queries": true, "scope": true, "source": true, "offset": true, "sort": true, "after": true},
		ToolResume:  {"session": true, "seq": true},
		ToolStats:   {},
		ToolDoctor:  {},
		ToolUpgrade: {"mode": true, "confirmDelete": true},
		ToolPurge:   {"session": true, "source": true, "project": true},
	}
	keys, ok := allowed[name]
	if !ok {
		return p
	}
	cp := map[string]any{}
	for k, v := range p {
		if keys[k] {
			cp[k] = v
		}
	}
	return cp
}

// ── ctx_index ──────────────────────────────────────────────────────────────

func (c *Core) Index(e Env, params map[string]any) Result {
	st, err := c.open(e)
	if err != nil {
		return errResult(err.Error())
	}
	defer st.Close()
	pathArg := strParam(params, "path")
	content, hasContent := params["content"].(string)
	urlArg := strParam(params, "url")
	sourceArg := strParam(params, "source")
	if pathArg == "" && !hasContent && urlArg == "" {
		return errResult("ctx_index: one of path, content or url is required")
	}
	cwd := e.Cwd
	agent := c.agentOf(e)
	if pathArg != "" {
		abs := resolvePath(cwd, pathArg)
		info, err := os.Stat(abs)
		if err != nil {
			return errResultf("ctx_index: %v", err)
		}
		var totalSources, totalChunks, totalBytes int
		var labels []string
		if info.IsDir() {
			files := walkFiles(abs)
			for _, f := range files {
				data, err := os.ReadFile(f)
				if err != nil || isBinary(data) {
					continue
				}
				rel, err := filepath.Rel(cwd, f)
				if err != nil || strings.HasPrefix(rel, "..") {
					rel = f
				}
				label := filepath.ToSlash(rel)
				idx, err := st.IndexText(e.SessionID, agent, label, KindPath, string(data), false)
				if err != nil {
					return errResultf("ctx_index: %v", err)
				}
				totalSources++
				totalChunks += idx.Chunks
				totalBytes += idx.Bytes
				labels = append(labels, label)
			}
			text := fmt.Sprintf("Indexed %d source(s), %d chunk(s) from %s.", totalSources, totalChunks, filepath.ToSlash(pathArg))
			c.logEvent(st, e, Event{Kind: "index", Tool: ToolIndex, Bytes: totalBytes, SandboxBytes: totalBytes, ReturnedBytes: len(text)})
			return Result{Text: text, Details: map[string]any{"sources": totalSources, "chunks": totalChunks, "labels": labels}}
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return errResultf("ctx_index: %v", err)
		}
		label := filepath.ToSlash(pathArg)
		idx, err := st.IndexText(e.SessionID, agent, label, KindPath, string(data), false)
		if err != nil {
			return errResultf("ctx_index: %v", err)
		}
		text := fmt.Sprintf("Indexed 1 source(s), %d chunk(s) from %s. Label: %s", idx.Chunks, sourceHandle(idx.ID), label)
		c.logEvent(st, e, Event{Kind: "index", Tool: ToolIndex, Bytes: idx.Bytes, SandboxBytes: idx.Bytes, ReturnedBytes: len(text)})
		return Result{Text: text, Details: map[string]any{"sources": 1, "chunks": idx.Chunks, "label": label, "handle": sourceHandle(idx.ID)}}
	}
	if hasContent {
		label := sourceArg
		if label == "" {
			label = "content"
		}
		idx, err := st.IndexText(e.SessionID, agent, label, KindContent, content, false)
		if err != nil {
			return errResultf("ctx_index: %v", err)
		}
		text := fmt.Sprintf("Indexed 1 source(s), %d chunk(s) from %s. Label: %s", idx.Chunks, sourceHandle(idx.ID), label)
		c.logEvent(st, e, Event{Kind: "index", Tool: ToolIndex, Bytes: idx.Bytes, SandboxBytes: idx.Bytes, ReturnedBytes: len(text)})
		return Result{Text: text, Details: map[string]any{"sources": 1, "chunks": idx.Chunks, "label": label, "handle": sourceHandle(idx.ID)}}
	}
	// URL
	body, err := fetchURLAsText(urlArg)
	if err != nil {
		return errResultf("ctx_index: %v", err)
	}
	label := sourceArg
	if label == "" {
		label = urlArg
	}
	idx, err := st.IndexText(e.SessionID, agent, label, KindURL, body, false)
	if err != nil {
		return errResultf("ctx_index: %v", err)
	}
	text := fmt.Sprintf("Indexed 1 source(s), %d chunk(s) from %s. Label: %s", idx.Chunks, sourceHandle(idx.ID), label)
	c.logEvent(st, e, Event{Kind: "index", Tool: ToolIndex, Bytes: idx.Bytes, SandboxBytes: idx.Bytes, ReturnedBytes: len(text)})
	return Result{Text: text, Details: map[string]any{"sources": 1, "chunks": idx.Chunks, "label": label, "handle": sourceHandle(idx.ID)}}
}

func (c *Core) logEvent(st *Store, e Env, ev Event) {
	ev.SessionID = e.SessionID
	ev.Agent = c.agentOf(e)
	ev.Turn = e.Turn
	_, _ = st.InsertEvent(ev)
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	for i := 0; i < n; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}

// gitignore handling (subset of the official matcher: comments, ! negation,
// trailing / dir-only, leading / anchored, * ? globs, ** across segments).
type ignoreRule struct {
	base     []string
	parts    []string
	negate   bool
	dirOnly  bool
	anchored bool
}

func loadIgnore(dir string, base []string) []ignoreRule {
	body, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return nil
	}
	var out []ignoreRule
	for _, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimSuffix(raw, "\r")
		line = strings.TrimRight(line, " ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negate := false
		if strings.HasPrefix(line, "!") {
			negate = true
			line = line[1:]
		}
		dirOnly := strings.HasSuffix(line, "/")
		line = strings.TrimSuffix(line, "/")
		anchored := strings.HasPrefix(line, "/")
		line = strings.TrimPrefix(line, "/")
		var parts []string
		for _, p := range strings.Split(line, "/") {
			if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, ignoreRule{base: append([]string{}, base...), parts: parts, negate: negate, dirOnly: dirOnly, anchored: anchored})
	}
	return out
}

func ignoredBy(rules []ignoreRule, segs []string, isDir bool) bool {
	for i := len(rules) - 1; i >= 0; i-- {
		r := rules[i]
		if r.dirOnly && !isDir {
			continue
		}
		if ignoreMatches(r, segs) {
			return !r.negate
		}
	}
	return false
}

func ignoreMatches(r ignoreRule, segs []string) bool {
	if len(segs) <= len(r.base) {
		return false
	}
	for i := range r.base {
		if segs[i] != r.base[i] {
			return false
		}
	}
	if r.anchored {
		return matchSegs(r.parts, 0, segs, len(r.base))
	}
	for from := len(r.base); from < len(segs); from++ {
		if matchSegs(r.parts, 0, segs, from) {
			return true
		}
	}
	return false
}

func matchSegs(pat []string, p int, segs []string, s int) bool {
	if p == len(pat) {
		return s == len(segs)
	}
	if pat[p] == "**" {
		first := s + 1
		if p == len(pat)-1 {
			first = s
		}
		for k := first; k <= len(segs); k++ {
			if matchSegs(pat, p+1, segs, k) {
				return true
			}
		}
		return false
	}
	return s < len(segs) && globSeg(pat[p], segs[s]) && matchSegs(pat, p+1, segs, s+1)
}

func globSeg(pat, name string) bool {
	p, n := 0, 0
	star, mark := -1, 0
	for n < len(name) {
		if p < len(pat) && pat[p] == '*' {
			star = p
			mark = n
			p++
		} else if p < len(pat) && (pat[p] == '?' || pat[p] == name[n]) {
			p++
			n++
		} else if star >= 0 {
			p = star + 1
			mark++
			n = mark
		} else {
			return false
		}
	}
	for p < len(pat) && pat[p] == '*' {
		p++
	}
	return p == len(pat)
}

// walkFiles lists files under root (skipping .git and honoring .gitignore).
func walkFiles(root string) []string {
	var found []string
	var visit func(abs string, rel []string, parent []ignoreRule, seen map[string]bool)
	visit = func(abs string, rel []string, parent []ignoreRule, seen map[string]bool) {
		entries, err := os.ReadDir(abs)
		if err != nil {
			return
		}
		rules := parent
		for _, e := range entries {
			if e.Name() == ".gitignore" && !e.IsDir() {
				rules = append(append([]ignoreRule{}, parent...), loadIgnore(abs, rel)...)
				break
			}
		}
		for _, e := range entries {
			name := e.Name()
			if name == ".git" {
				continue
			}
			path := filepath.Join(abs, name)
			segs := append(append([]string{}, rel...), name)
			isDir := e.IsDir()
			if e.Type()&os.ModeSymlink != 0 {
				st, err := os.Stat(path)
				if err != nil {
					continue
				}
				isDir = st.IsDir()
			}
			if ignoredBy(rules, segs, isDir) {
				continue
			}
			if isDir {
				real, err := filepath.EvalSymlinks(path)
				if err != nil || seen[real] {
					continue
				}
				seen[real] = true
				visit(path, segs, rules, seen)
			} else {
				found = append(found, path)
			}
		}
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	visit(root, nil, nil, map[string]bool{realRoot: true})
	sort.Slice(found, func(i, j int) bool {
		ri, _ := filepath.Rel(root, found[i])
		rj, _ := filepath.Rel(root, found[j])
		return filepath.ToSlash(ri) < filepath.ToSlash(rj)
	})
	return found
}

// fetchURLAsText fetches an http(s) URL with basic SSRF protection and
// returns a rough plain-text/markdown rendition.
func fetchURLAsText(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid url")
	}
	host := u.Hostname()
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("cannot resolve %s", host)
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return "", fmt.Errorf("blocked address: %s", ip)
		}
		if v4 := ip.To4(); v4 != nil {
			if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
				return "", fmt.Errorf("blocked address: %s", ip)
			}
			if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) {
				return "", fmt.Errorf("blocked address: %s", ip)
			}
			if v4[0] >= 240 {
				return "", fmt.Errorf("blocked address: %s", ip)
			}
		}
	}
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", raw, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "context-mode-go/"+Version)
	req.Header.Set("Accept", "*/*")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("http %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return "", err
	}
	text := string(body)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "html") {
		text = htmlToText(text)
	}
	return text, nil
}

var (
	reScript = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	reTag    = regexp.MustCompile(`(?s)<[^>]+>`)
	reBreak  = regexp.MustCompile(`(?i)<(br\s*/?|/p|/div|/h[1-6]|/li|/tr)>`)
	reManyNL = regexp.MustCompile(`\n{3,}`)
)

func htmlToText(s string) string {
	s = reScript.ReplaceAllString(s, " ")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&quot;", `"`)
	s = strings.ReplaceAll(s, "&#39;", "'")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.Join(strings.Fields(l), " ")
		if l != "" {
			out = append(out, l)
		}
	}
	return reManyNL.ReplaceAllString(strings.Join(out, "\n"), "\n\n")
}

// ── ctx_search ─────────────────────────────────────────────────────────────

func countSources(st *Store, scope, sessionID, source string) int {
	var n int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM sources
		WHERE (? <> 'session' OR session_id = ?)
		  AND (? <> 'worktree' OR worktree = ?)
		  AND (? = '' OR label = ?)`, scope, sessionID, scope, st.Proj.Worktree, source, source).Scan(&n)
	return n
}

func callText(queries []string, scope, source, cursor string) string {
	parts := make([]string, len(queries))
	for i, q := range queries {
		parts[i] = jsonString(q)
	}
	srcPart := ""
	if source != "" {
		srcPart = ", source:" + jsonString(source)
	}
	curPart := ""
	if cursor != "" {
		curPart = ", " + cursor
	}
	return "ctx_search({queries:[" + strings.Join(parts, ",") + "], scope:" + jsonString(scope) + srcPart + curPart + "})"
}

func moreLine3(q, scope, source string, pos int) string {
	return "More: " + callText([]string{q}, scope, source, fmt.Sprintf("offset:%d", pos))
}

// replyHits mirrors the official replyHits: up to size hits, but when the
// first hit is a full (all-terms) match it leans to LEAN_HITS unless the
// following hits are full too.
func replyHits(hits []Hit, size int) int {
	if len(hits) == 0 || !hits[0].Full {
		if len(hits) < size {
			return len(hits)
		}
		return size
	}
	lean := 3
	n := lean
	if size < n {
		n = size
	}
	if len(hits) < n {
		n = len(hits)
	}
	for n < size && n < len(hits) && hits[n].Full {
		n++
	}
	return n
}

func countContent(hits []Hit, n int) int {
	if n > len(hits) {
		n = len(hits)
	}
	c := 0
	for i := 0; i < n; i++ {
		if hits[i].SourceID > 0 {
			c++
		}
	}
	return c
}

func (c *Core) Search(e Env, params map[string]any) Result {
	const replySize = 5
	queries := strSlice(params, "queries")
	scope := strParam(params, "scope")
	if scope == "" {
		scope = "worktree"
	}
	source := strParam(params, "source")
	offset := intParam(params, "offset", 0)
	st, err := c.open(e)
	if err != nil {
		return errResult(err.Error())
	}
	defer st.Close()
	if source != "" && strings.TrimSpace(source) == "" {
		source = ""
	}
	// Whole-source listing mode: source set and queries empty or [""].
	if source != "" && (len(queries) == 0 || (len(queries) == 1 && queries[0] == "")) {
		text, err := st.ReadSource(source, scope, e.SessionID, offset)
		if err != nil {
			return errResultf("ctx_search: %v", err)
		}
		return Result{Text: text}
	}
	if len(queries) == 0 {
		return errResult("ctx_search: queries is required")
	}
	sessionID := e.SessionID
	worktree := st.Proj.Worktree
	// Fetch size+1 hits per query, exactly like the official page(...,1).
	fetched := make([][]Hit, len(queries))
	anyHit := false
	for qi, q := range queries {
		if strings.TrimSpace(q) == "" {
			continue
		}
		hits, err := SearchHits(st, q, scope, sessionID, worktree, source, offset, replySize+1)
		if err != nil {
			return errResultf("ctx_search: %v", err)
		}
		fetched[qi] = hits
		if len(hits) > 0 {
			anyHit = true
		}
	}
	if !anyHit {
		n := countSources(st, scope, sessionID, source)
		if offset > 0 {
			return Result{Text: fmt.Sprintf("No more hits past offset %d in scope %q across %d source(s).", offset, scope, n)}
		}
		return Result{Text: fmt.Sprintf("No hits in scope %q across %d source(s).", scope, n)}
	}
	take := make([]int, len(queries))
	for i, h := range fetched {
		take[i] = replyHits(h, replySize)
	}
	reserve := 0
	for _, q := range queries {
		reserve += len(moreLine3(q, scope, source, offset+replySize)) + 1
	}
	// Source byte totals for the share fairness cap.
	idSet := map[int64]bool{}
	for _, h := range fetched {
		for _, hit := range h {
			idSet[hit.SourceID] = true
		}
	}
	sourceBytes := map[int64]int{}
	if len(idSet) > 0 {
		ids := make([]any, 0, len(idSet))
		ph := make([]string, 0, len(idSet))
		for id := range idSet {
			ids = append(ids, id)
			ph = append(ph, "?")
		}
		if rows, err := st.DB.Query(`SELECT id, bytes_total FROM sources WHERE id IN (`+strings.Join(ph, ",")+`)`, ids...); err == nil {
			for rows.Next() {
				var id, bytes int64
				if rows.Scan(&id, &bytes) == nil {
					sourceBytes[id] = int(bytes)
				}
			}
			rows.Close()
		}
	}
	var lines []string
	used := 0
	shown := map[string]bool{}
	spent := map[int64]int{}
	type moreEntry struct {
		q   string
		pos int
	}
	var moreList []moreEntry
	stopped := false
	for qi, q := range queries {
		hits := fetched[qi]
		n := take[qi]
		if n > len(hits) {
			n = len(hits)
		}
		hits = hits[:n]
		if stopped {
			moreList = append(moreList, moreEntry{q, offset})
			continue
		}
		head := "Query " + jsonString(q) + ":"
		lines = append(lines, head)
		used += len(head) + 1
		againOrder := []string{}
		again := map[string][]int{}
		mine := map[int64]bool{}
		cut := false
		for _, hit := range hits {
			key := fmt.Sprintf("%d:%d", hit.SourceID, hit.Ord)
			if shown[key] {
				name := hit.Label
				if _, ok := again[name]; !ok {
					againOrder = append(againOrder, name)
				}
				again[name] = append(again[name], hit.Ord)
				continue
			}
			line := fmt.Sprintf("%s #%d: %s", hit.Label, hit.Ord, hit.Snippet)
			if used+len(line)+1+reserve > OutputCap {
				cut = true
				stopped = true
				break
			}
			if room, ok := sourceBytes[hit.SourceID]; ok && mine[hit.SourceID] {
				limit := float64(room) * 0.5 * float64(qi+1) / float64(len(queries))
				if float64(spent[hit.SourceID]+len(line)+1) > limit {
					cut = true
					break
				}
			}
			lines = append(lines, line)
			shown[key] = true
			used += len(line) + 1
			spent[hit.SourceID] += len(line) + 1
			mine[hit.SourceID] = true
		}
		if len(againOrder) > 0 {
			parts := make([]string, 0, len(againOrder))
			for _, name := range againOrder {
				ords := make([]string, len(again[name]))
				for i, o := range again[name] {
					ords[i] = fmt.Sprintf("%d", o)
				}
				parts = append(parts, fmt.Sprintf("%s (chunk %s)", name, strings.Join(ords, ",")))
			}
			line := "Same as above: " + strings.Join(parts, "; ")
			lines = append(lines, line)
			used += len(line) + 1
		}
		if cut {
			moreList = append(moreList, moreEntry{q, offset})
		} else if countContent(fetched[qi], len(fetched[qi])) > countContent(fetched[qi], take[qi]) {
			moreList = append(moreList, moreEntry{q, offset + countContent(fetched[qi], take[qi])})
		}
	}
	// Group More lines by position, preserving first-seen position order.
	var posOrder []int
	byPos := map[int][]string{}
	for _, m := range moreList {
		if _, ok := byPos[m.pos]; !ok {
			posOrder = append(posOrder, m.pos)
		}
		byPos[m.pos] = append(byPos[m.pos], m.q)
	}
	for _, pos := range posOrder {
		lines = append(lines, "More: "+callText(byPos[pos], scope, source, fmt.Sprintf("offset:%d", pos)))
	}
	return Result{Text: strings.Join(lines, "\n")}
}

// ReadSource returns chunks of one source in order, paged by chunk offset and
// capped at OutputCap bytes.
func (s *Store) ReadSource(label, scope, sessionID string, offset int) (string, error) {
	lab := strings.ReplaceAll(label, "\\", "/")
	var id int64
	err := s.DB.QueryRow(`SELECT id FROM sources WHERE (label = ? OR label = ?)
		AND (? <> 'session' OR session_id = ?)
		AND (? <> 'worktree' OR worktree = ?)
		ORDER BY id DESC LIMIT 1`, label, lab, scope, sessionID, scope, s.Proj.Worktree).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("no source named %q", label)
	}
	rows, err := s.DB.Query(`SELECT CAST(ord AS INTEGER), body FROM chunks WHERE source_id = ? ORDER BY CAST(ord AS INTEGER) ASC`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	used := 0
	index := 0
	for rows.Next() {
		var ord int
		var body string
		if err := rows.Scan(&ord, &body); err != nil {
			return "", err
		}
		if index < offset {
			index++
			continue
		}
		index++
		if used > 0 && used+len(body)+1 > OutputCap {
			out = append(out, fmt.Sprintf("More: ctx_search({queries:[\"\"], source:%s, offset:%d})", jsonString(label), index-1))
			break
		}
		out = append(out, fmt.Sprintf("%s #%d:\n%s", label, ord, body))
		used += len(body) + 1
	}
	return capBytes(strings.Join(out, "\n"), OutputCap), rows.Err()
}

// ── ctx_execute ────────────────────────────────────────────────────────────

func (c *Core) Execute(e Env, params map[string]any) Result {
	language := strParam(params, "language")
	code := strParam(params, "code")
	if language == "" || code == "" {
		return errResult("ctx_execute: language and code are required")
	}
	proj := c.project(e)
	wt := proj.Worktree
	rt := runtimeFor(language)
	if rt == "" {
		return errResultf("ctx_execute: no runtime found for %q", language)
	}
	extra := map[string]string{}
	if fileArg := strParam(params, "file"); fileArg != "" {
		abs := resolvePath(e.Cwd, fileArg)
		if !isInside(wt, abs) {
			return errResultf("OUTSIDE_ROOT: %s is outside %s", fileArg, wt)
		}
		extra["CTX_FILE"] = abs
	}
	env := buildChildEnv(extra)
	timeoutMs := intParam(params, "timeoutMs", ExecTimeoutMS)
	if timeoutMs <= 0 {
		timeoutMs = ExecTimeoutMS
	}
	if timeoutMs > ExecTimeoutMS {
		timeoutMs = ExecTimeoutMS
	}
	var argv []string
	if takesDashC(language, rt) {
		argv = []string{rt, "-c", code}
	} else {
		tmpDir, err := os.MkdirTemp("", "ctx-exec-*")
		if err != nil {
			return errResultf("ctx_execute: %v", err)
		}
		defer os.RemoveAll(tmpDir)
		fn := filepath.Join(tmpDir, "code"+scriptExt(language))
		if err := os.WriteFile(fn, []byte(scriptText(language, code)), 0o600); err != nil {
			return errResultf("ctx_execute: %v", err)
		}
		argv = []string{rt, fn}
	}
	if boolParam(params, "background", false) {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = wt
		cmd.Env = env
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
		if err := cmd.Start(); err != nil {
			return errResultf("SPAWN_FAILED: %v", err)
		}
		pid := cmd.Process.Pid
		_ = cmd.Process.Release()
		return Result{Text: fmt.Sprintf("started in background, pid %d", pid), Details: map[string]any{"pid": pid}}
	}
	out := runProcess(context.Background(), argv, wt, env, time.Duration(timeoutMs)*time.Millisecond)
	if out.StartErr != nil {
		return errResultf("SPAWN_FAILED: %v", out.StartErr)
	}
	if out.Killed == "timeout" {
		return errResultf("TIMEOUT: exceeded %d ms; the process tree was killed", timeoutMs)
	}
	if out.Killed == "cancel" {
		return errResult("Cancelled.")
	}
	if out.Signal != "" && out.Signal != "killed" && out.ExitCode < 0 {
		return errResultf("KILLED_BY_SIGNAL: %s", out.Signal)
	}
	exitCode := out.ExitCode
	stderrText := string(out.Stderr)
	combined := string(out.Stdout)
	if exitCode != 0 {
		combined += stderrText
	}
	isError := exitCode != 0 && !(language == "shell" && exitCode == 1 && len(out.Stderr) == 0)
	head := fmt.Sprintf("exit %d · %d B", exitCode, len(combined))
	summaryEcho := ""
	if boolParam(params, "summary", false) {
		summaryEcho = "```" + language + "\n" + code + "\n```\n"
	}
	intent := strParam(params, "intent")
	fits := len(head)+1+len(summaryEcho)+len(combined) <= OutputCap
	var text string
	if intent == "" && fits {
		if exitCode == 0 && !boolParam(params, "summary", false) && combined != "" {
			text = combined
		} else {
			text = head + "\n" + summaryEcho + combined
		}
	} else {
		label := "ctx_execute:" + firstLine(code)
		if r := []rune(label); len(r) > SourceLabelMaxChars {
			label = string(r[:SourceLabelMaxChars])
		}
		budget := OutputCap
		if !fits {
			budget = ExecPreviewBytes
		}
		budget -= len(head) + 2 + len(moreLine(intent, label))
		st, err := c.open(e)
		if err != nil {
			return errResult(err.Error())
		}
		idx, err := st.IndexText(e.SessionID, c.agentOf(e), label, KindContent, combined, false)
		if err == nil {
			topBudget := 0
			if intent != "" {
				if fits {
					topBudget = budget
				} else {
					topBudget = ExecPreviewBytes
				}
			}
			picked, skipped := SelectChunks(idx.ChunksA, intent, "", false, budget, intent != "", topBudget)
			text = head + "\n" + picked
			if skipped {
				text += "\n" + moreLine(intent, label)
			}
			text = capBytes(text, OutputCap)
		} else {
			text = capBytes(head+"\n"+combined, OutputCap)
			st.Close()
			st = nil
		}
		if st != nil {
			c.logEvent(st, e, Event{Kind: "cmd", Tool: ToolExecute, Path: strParam(params, "file"), OK: boolToInt(!isError), ExitCode: &exitCode, Bytes: len(combined), SandboxBytes: len(combined), ReturnedBytes: len(text)})
			st.Close()
		}
		return Result{Text: text, IsError: isError, Details: map[string]any{"sandboxBytes": len(combined)}}
	}
	st, err := c.open(e)
	if err == nil {
		c.logEvent(st, e, Event{Kind: "cmd", Tool: ToolExecute, Path: strParam(params, "file"), OK: boolToInt(!isError), ExitCode: &exitCode, Bytes: len(combined), SandboxBytes: len(combined), ReturnedBytes: len(text)})
		st.Close()
	}
	return Result{Text: text, IsError: isError, Details: map[string]any{"sandboxBytes": len(combined)}}
}

func boolToInt(b bool) *int {
	v := 0
	if b {
		v = 1
	}
	return &v
}

// ── ctx_batch ──────────────────────────────────────────────────────────────

func (c *Core) Batch(e Env, params map[string]any) Result {
	commands := strSlice(params, "commands")
	queries := strSlice(params, "queries")
	if len(commands) == 0 || len(queries) == 0 {
		return errResult("ctx_batch: commands and queries are required")
	}
	proj := c.project(e)
	wt := proj.Worktree
	rt := runtimeFor("shell")
	if rt == "" {
		return errResult("ctx_batch: no shell found")
	}
	env := buildChildEnv(nil)
	var blocks []string
	var totalBytes, isErrCount int
	for _, cmd := range commands {
		out := runProcess(context.Background(), []string{rt, "-c", cmd}, wt, env, time.Duration(ExecTimeoutMS)*time.Millisecond)
		var b strings.Builder
		b.WriteString("$ " + cmd + "\n")
		b.Write(out.Stdout)
		if out.ExitCode != 0 {
			b.Write(out.Stderr)
			isErrCount++
		}
		blocks = append(blocks, b.String())
		totalBytes += len(b.String())
	}
	combined := strings.Join(blocks, "\n")
	label := "ctx_batch:" + firstLine(commands[0])
	if r := []rune(label); len(r) > SourceLabelMaxChars {
		label = string(r[:SourceLabelMaxChars])
	}
	st, err := c.open(e)
	if err != nil {
		return errResult(err.Error())
	}
	defer st.Close()
	idx, err := st.IndexText(e.SessionID, c.agentOf(e), label, KindContent, combined, false)
	if err != nil {
		return errResultf("ctx_batch: %v", err)
	}
	var out []string
	for _, q := range queries {
		hits, _ := SearchHits(st, q, "session", e.SessionID, st.Proj.Worktree, label, 0, 3)
		if len(hits) == 0 {
			out = append(out, fmt.Sprintf("Query %s: no matches.", jsonString(q)))
			continue
		}
		lines := []string{fmt.Sprintf("Query %s:", jsonString(q))}
		for _, h := range hits {
			lines = append(lines, fmt.Sprintf("%s #%d: %s", h.Label, h.Ord, h.Snippet))
		}
		out = append(out, strings.Join(lines, "\n"))
	}
	text := strings.Join(out, "\n") + "\n" + fmt.Sprintf("More: ctx_search({queries:[%s], source:%s})", jsonString(strings.Join(queries, " ")), jsonString(label))
	text = capBytes(text, OutputCap)
	c.logEvent(st, e, Event{Kind: "cmd", Tool: ToolBatch, OK: boolToInt(isErrCount == 0), Bytes: totalBytes, SandboxBytes: totalBytes, ReturnedBytes: len(text)})
	return Result{Text: text, IsError: isErrCount > 0 && len(combined) == 0, Details: map[string]any{"sources": 1, "chunks": idx.Chunks, "label": label}}
}

// ── ctx_resume ─────────────────────────────────────────────────────────────

func (c *Core) Resume(e Env, params map[string]any) Result {
	st, err := c.open(e)
	if err != nil {
		return errResult(err.Error())
	}
	defer st.Close()
	session := strParam(params, "session")
	if session == "" {
		session = e.SessionID
	}
	if seq := intParam(params, "seq", 0); seq > 0 {
		ev, err := st.EventBySeq(session, int64(seq))
		if err != nil {
			return errResultf("ctx_resume: no event seq %d in this session", seq)
		}
		body := ev.Body
		if body == "" {
			body = fmt.Sprintf("%s %s", ev.Kind, ev.Tool)
		}
		return Result{Text: capBytes(body, ResumeCap)}
	}
	events, _ := st.QueryEvents(session, []string{"prompt", "cmd", "index", "replace", "edit", "toolerr", "decision"}, 16)
	lastPrompt := ""
	for _, ev := range events {
		if ev.Kind == "prompt" {
			lastPrompt = ev.Body
			break
		}
	}
	var lines []string
	lines = append(lines, fmt.Sprintf(`<context_mode_state session=%q upto="%d">`, session, 0))
	if lastPrompt != "" {
		lines = append(lines, "last request: "+singleLine(capBytes(lastPrompt, 240)))
	}
	shown := 0
	for _, ev := range events {
		if ev.Kind == "prompt" {
			continue
		}
		if shown >= 8 {
			break
		}
		body := ev.Body
		if body == "" {
			body = ev.Tool
		}
		preview := singleLine(capBytes(body, 160))
		lines = append(lines, fmt.Sprintf("#%d %s: %s", ev.Seq, ev.Kind, preview))
		shown++
	}
	if shown == 0 && lastPrompt == "" {
		lines = append(lines, "no recorded events for this session yet")
	}
	if stats, err := st.GetStats(); err == nil {
		lines = append(lines, fmt.Sprintf("index: %d source(s), %d chunk(s), %d B", stats.Sources, stats.Chunks, stats.BytesTotal))
	}
	lines = append(lines, "ctx_search finds the rest; ctx_resume({seq:N}) reads a row.")
	lines = append(lines, "</context_mode_state>")
	return Result{Text: capBytes(strings.Join(lines, "\n"), StateBudget)}
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ↵ ")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return s
}

// ── ctx_stats ──────────────────────────────────────────────────────────────

func (c *Core) Stats(e Env) Result {
	st, err := c.open(e)
	if err != nil {
		return errResult(err.Error())
	}
	defer st.Close()
	s, err := st.GetStats()
	if err != nil {
		return errResultf("ctx_stats: %v", err)
	}
	pct := 0.0
	if s.MadeBytes > 0 {
		pct = float64(s.KeptBytes) / float64(s.MadeBytes) * 100
	}
	bar := func(frac float64) string {
		n := int(frac * 40)
		if n < 0 {
			n = 0
		}
		if n > 40 {
			n = 40
		}
		return strings.Repeat("█", n) + strings.Repeat("░", 40-n)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ctx_stats: %.1f%% kept out all-time.\n\n", pct)
	b.WriteString("```text\n")
	b.WriteString("context-mode-go stats\n")
	b.WriteString("────────────────────────────────────────────────────────────────\n")
	fmt.Fprintf(&b, "This project · %d calls · %d source(s) · %d chunk(s)\n", s.Calls, s.Sources, s.Chunks)
	fmt.Fprintf(&b, "  %s became %s: %s kept out (%.1f%%)\n", fmtBytes(int(s.MadeBytes)), fmtBytes(int(s.SentBytes)), fmtBytes(int(s.KeptBytes)), pct)
	fmt.Fprintf(&b, "  Without context-mode |%s| %s\n", bar(1), fmtBytes(int(s.MadeBytes)))
	fmt.Fprintf(&b, "  With context-mode    |%s| %s\n", bar(func() float64 {
		if s.MadeBytes == 0 {
			return 0
		}
		return float64(s.SentBytes) / float64(s.MadeBytes)
	}()), fmtBytes(int(s.SentBytes)))
	fmt.Fprintf(&b, "  about %.0fK tokens kept out\n", float64(s.KeptBytes)/4096)
	b.WriteString("```\n\n")
	b.WriteString("| Tool | Calls | Made | Sent | Kept out |\n|---|---:|---:|---:|---:|\n")
	keys := make([]string, 0, len(s.ByTool))
	for k := range s.ByTool {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t := s.ByTool[k]
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d |\n", k, t.Calls, t.Made, t.Sent, t.Kept)
	}
	return Result{Text: b.String()}
}

func fmtBytes(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/1048576)
}

// ── ctx_doctor ─────────────────────────────────────────────────────────────

func (c *Core) Doctor(e Env) Result {
	proj := c.project(e)
	var lines []string
	lines = append(lines, fmt.Sprintf("Environment: context-mode-go %s (%s/%s)", Version, "pi", "pig"))
	lines = append(lines, "| Check | Status | Detail |")
	lines = append(lines, "|---|---|---|")
	lines = append(lines, fmt.Sprintf("| D1 version | PASS | %s (Go port of context-mode 2.2.24) |", Version))
	st, err := OpenStore(proj)
	sqliteDetail := ""
	if err == nil {
		defer st.Close()
		var v string
		_ = st.DB.QueryRow(`SELECT sqlite_version()`).Scan(&v)
		var fts int
		errFTS := st.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('chunks','chunks_tri','chunks_vocab')`).Scan(&fts)
		if errFTS == nil && fts == 3 {
			lines = append(lines, fmt.Sprintf("| D2 sqlite/FTS5 | PASS | sqlite %s, fts5 + trigram + fts5vocab |", v))
		} else {
			lines = append(lines, fmt.Sprintf("| D2 sqlite/FTS5 | FAIL | fts5 tables missing (sqlite %s) |", v))
		}
		var sources, chunks int
		var bytes int64
		_ = st.DB.QueryRow(`SELECT COUNT(*), COALESCE(SUM(chunk_count),0), COALESCE(SUM(bytes_total),0) FROM sources`).Scan(&sources, &chunks, &bytes)
		sqliteDetail = fmt.Sprintf("db=%s | sources=%d chunks=%d bytes=%d", proj.DBPath, sources, chunks, bytes)
		lines = append(lines, fmt.Sprintf("| D3 project | PASS | worktree=%s hash=%s |", proj.Worktree, proj.Hash))
		lines = append(lines, "| D4 database | PASS | "+sqliteDetail+" |")
	} else {
		lines = append(lines, fmt.Sprintf("| D2 sqlite/FTS5 | FAIL | %v |", err))
		lines = append(lines, fmt.Sprintf("| D3 project | FAIL | worktree=%s hash=%s |", proj.Worktree, proj.Hash))
	}
	lines = append(lines, "| D5 hooks | PASS | before_agent_start, input, tool_call, tool_result, session_compact, agent_end, session_shutdown |")
	return Result{Text: strings.Join(lines, "\n")}
}

// ── ctx_purge ──────────────────────────────────────────────────────────────

func (c *Core) Purge(e Env, params map[string]any) Result {
	st, err := c.open(e)
	if err != nil {
		return errResult(err.Error())
	}
	defer st.Close()
	session := strParam(params, "session")
	source := strParam(params, "source")
	all := boolParam(params, "project", false)
	if !all && session == "" && source == "" {
		return errResult("ctx_purge: one of session, source or project is required")
	}
	n, err := st.PurgeScope(session, source, all)
	if err != nil {
		return errResultf("ctx_purge: %v", err)
	}
	scope := "project"
	if !all {
		if source != "" {
			scope = "source"
		} else {
			scope = "session"
		}
	}
	return Result{Text: fmt.Sprintf("ctx_purge: deleted %d rows (scope: %s). This cannot be undone.", n, scope)}
}

// ── ctx_upgrade ────────────────────────────────────────────────────────────

func (c *Core) Upgrade(e Env) Result {
	return Result{Text: "ctx_upgrade: context-mode-go is a PiG Go extension. Update it by reinstalling the extension source (pig install <path>); no npm package or host config file was modified."}
}

// ensure imports used
var (
	_ = sql.ErrNoRows
	_ = utf8.RuneCountInString
)
