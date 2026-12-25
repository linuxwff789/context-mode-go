package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Hit is one search result.
type Hit struct {
	SourceID int64
	Label    string
	Ord      int
	Snippet  string
	Score    float64
	Full     bool
}

var stopwords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "of": true, "to": true, "in": true, "on": true, "at": true,
	"by": true, "is": true, "be": true, "it": true, "as": true, "do": true, "i": true, "for": true, "are": true, "but": true,
	"not": true, "you": true, "all": true, "can": true, "had": true, "her": true, "was": true, "one": true, "our": true,
	"out": true, "has": true, "his": true, "how": true, "its": true, "may": true, "who": true, "did": true, "get": true,
	"got": true, "let": true, "she": true, "too": true, "will": true, "with": true, "this": true, "that": true, "from": true,
	"they": true, "been": true, "have": true, "some": true, "them": true, "than": true, "each": true, "into": true, "your": true,
	"could": true, "would": true, "about": true, "which": true, "their": true, "there": true, "other": true, "should": true,
	"also": true, "very": true, "when": true, "what": true, "then": true, "these": true, "those": true, "being": true,
	"does": true, "both": true, "while": true, "where": true, "here": true, "were": true, "much": true, "any": true,
	"my": true, "me": true, "we": true,
}

// blankTokens splits s on whitespace.
func blankTokens(s string) []string {
	return strings.Fields(s)
}

// toMatchWords turns a query into FTS5 prefix phrases: `"word"*` per word.
func toMatchWords(q string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range q {
		if unicode.IsSpace(r) || r == 0 {
			flush()
		} else {
			if r == '"' {
				cur.WriteString(`""`)
			} else {
				cur.WriteRune(r)
			}
		}
	}
	flush()
	out := make([]string, 0, len(words))
	for _, w := range words {
		out = append(out, `"`+w+`"*`)
	}
	return out
}

// searchTerms returns the prefix phrases with stopwords removed (when that
// still leaves at least one term).
func searchTerms(q string) []string {
	all := toMatchWords(q)
	if len(all) == 0 {
		return nil
	}
	var kept []string
	seen := map[string]bool{}
	for _, t := range all {
		if seen[t] {
			continue
		}
		seen[t] = true
		word := strings.TrimSuffix(strings.TrimPrefix(t, `"`), `"*`)
		if !stopwords[strings.ToLower(word)] {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return uniqueStrings(all)
	}
	return kept
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// trigramMatch builds the FTS5 trigram query for q.
func trigramMatch(q string) string {
	words := blankTokens(q)
	var kept []string
	for _, w := range words {
		if !stopwords[strings.ToLower(w)] {
			kept = append(kept, w)
		}
	}
	if len(kept) == 0 {
		kept = words
	}
	parts := map[string]bool{}
	for _, w := range kept {
		if utf8.RuneCountInString(w) >= 3 {
			parts[w] = true
		}
	}
	if len(words) > 1 {
		whole := strings.Join(words, " ")
		if utf8.RuneCountInString(whole) >= 3 {
			parts[whole] = true
		}
	}
	out := make([]string, 0, len(parts))
	for p := range parts {
		out = append(out, `"`+strings.ReplaceAll(p, `"`, `""`)+`"`)
	}
	sort.Strings(out)
	return strings.Join(out, " OR ")
}

// cjkShortTerms returns 1-2 character CJK query words (they cannot match a
// trigram index and rarely a porter token).
func cjkShortTerms(q string) []string {
	var out []string
	for _, w := range strings.Fields(q) {
		n := utf8.RuneCountInString(w)
		if n < 1 || n > 2 {
			continue
		}
		allCJK := true
		for _, r := range w {
			if !isCJKRune(r) {
				allCJK = false
				break
			}
		}
		if allCJK {
			out = append(out, w)
		}
	}
	return out
}

func isCJKRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x3040 && r <= 0x30FF) || (r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF)
}

type rankRow struct {
	rid       int64
	sourceID  int64
	sessionID string
	worktree  string
	ord       int
	full      int
	bm        float64
}

func queryPorter(s *Store, matchAny, matchAll, scope, sessionID, worktree, source string, limit int) ([]rankRow, error) {
	sqlText := `SELECT chunks.rowid, chunks.source_id, chunks.session_id, chunks.worktree, CAST(chunks.ord AS INTEGER),
	       bm25(chunks, 0, 0, 0, 0, 0, 1.0, 1.0) AS bm,
	       (chunks.rowid IN (SELECT rowid FROM chunks WHERE chunks MATCH ?)) AS full
	FROM chunks JOIN sources s ON s.id = chunks.source_id
	WHERE chunks MATCH ?
	  AND (? <> 'session' OR chunks.session_id = ?)
	  AND (? <> 'worktree' OR chunks.worktree = ?)
	  AND (? = '' OR s.label = ?)
	ORDER BY (chunks.session_id = ?) DESC, (chunks.worktree = ?) DESC, full DESC, bm ASC, chunks.source_id DESC, CAST(chunks.ord AS INTEGER) ASC
	LIMIT ?`
	rows, err := s.DB.Query(sqlText, matchAll, matchAny, scope, sessionID, scope, worktree, source, source, sessionID, worktree, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rankRow
	for rows.Next() {
		var r rankRow
		if err := rows.Scan(&r.rid, &r.sourceID, &r.sessionID, &r.worktree, &r.ord, &r.bm, &r.full); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryTrigram(s *Store, match, scope, sessionID, worktree, source string, limit int) ([]rankRow, error) {
	sqlText := `SELECT t.rowid, c.source_id, c.session_id, c.worktree, CAST(c.ord AS INTEGER)
	FROM chunks_tri t JOIN chunks c ON c.rowid = t.rowid JOIN sources s ON s.id = c.source_id
	WHERE chunks_tri MATCH ?
	  AND (? <> 'session' OR c.session_id = ?)
	  AND (? <> 'worktree' OR c.worktree = ?)
	  AND (? = '' OR s.label = ?)
	ORDER BY bm25(chunks_tri, 1.0, 1.0) ASC, c.source_id DESC, CAST(c.ord AS INTEGER) ASC
	LIMIT ?`
	rows, err := s.DB.Query(sqlText, match, scope, sessionID, scope, worktree, source, source, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rankRow
	for rows.Next() {
		var r rankRow
		if err := rows.Scan(&r.rid, &r.sourceID, &r.sessionID, &r.worktree, &r.ord); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryCJKScan(s *Store, words []string, scope, sessionID, worktree, source string, limit int) ([]rankRow, error) {
	var conds []string
	var args []any
	for _, w := range words {
		conds = append(conds, "instr(c.body, ?) > 0")
		args = append(args, w)
	}
	sqlText := `SELECT c.rowid, c.source_id, c.session_id, c.worktree, CAST(c.ord AS INTEGER)
	FROM chunks c JOIN sources s ON s.id = c.source_id
	WHERE (` + strings.Join(conds, " OR ") + `)
	  AND (? <> 'session' OR c.session_id = ?)
	  AND (? <> 'worktree' OR c.worktree = ?)
	  AND (? = '' OR s.label = ?)
	ORDER BY (c.session_id = ?) DESC, (c.worktree = ?) DESC, c.source_id DESC, CAST(c.ord AS INTEGER) ASC
	LIMIT ?`
	args = append(args, scope, sessionID, scope, worktree, source, source, sessionID, worktree, limit)
	rows, err := s.DB.Query(sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rankRow
	for rows.Next() {
		var r rankRow
		if err := rows.Scan(&r.rid, &r.sourceID, &r.sessionID, &r.worktree, &r.ord); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// stemsOf runs the porter tokenizer over q using an in-memory FTS5 table, the
// same way the official plugin derives query stems.
func stemsOf(q string) []string {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE VIRTUAL TABLE q USING fts5(body, tokenize = 'porter unicode61 remove_diacritics 2'); CREATE VIRTUAL TABLE v USING fts5vocab(q, 'row');`); err != nil {
		return nil
	}
	if _, err := db.Exec(`INSERT INTO q(body) VALUES (?)`, q); err != nil {
		return nil
	}
	rows, err := db.Query(`SELECT term FROM v`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			out = append(out, t)
		}
	}
	return out
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func editDistance(a, b string, max int) int {
	ar, br := []rune(a), []rune(b)
	if abs(len(ar)-len(br)) > max {
		return max + 1
	}
	prev := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur := make([]int, len(br)+1)
		cur[0] = i
		low := i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			v := min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			cur[j] = v
			if v < low {
				low = v
			}
		}
		if low > max {
			return max + 1
		}
		prev = cur
	}
	return prev[len(br)]
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func min3(a, b, c int) int {
	if a < b {
		if a < c {
			return a
		}
		return c
	}
	if b < c {
		return b
	}
	return c
}

// typoTerms tries to correct query words whose porter stems are not in the
// index vocabulary, using edit distance <= 2 over chunks_vocab.
func typoTerms(s *Store, words []string) []string {
	const typoMinLen = 5
	const typoMaxDist = 2
	stems := stemsOf(strings.Join(words, " "))
	if len(stems) == 0 {
		return nil
	}
	lens := make([]int, len(stems))
	miss := make([]bool, len(stems))
	anyMiss := false
	minMissLen, maxMissLen := 0, 0
	for i, st := range stems {
		lens[i] = runeLen(st)
		var one int
		err := s.DB.QueryRow(`SELECT 1 FROM chunks_vocab WHERE term = ?`, st).Scan(&one)
		if err != nil && lens[i] >= typoMinLen {
			miss[i] = true
			anyMiss = true
			if minMissLen == 0 || lens[i] < minMissLen {
				minMissLen = lens[i]
			}
			if lens[i] > maxMissLen {
				maxMissLen = lens[i]
			}
		}
	}
	if !anyMiss {
		return nil
	}
	type cand struct {
		term string
		n    int
		doc  int
	}
	var cands []cand
	rows, err := s.DB.Query(`SELECT term, doc, length(term) AS n FROM chunks_vocab WHERE length(term) BETWEEN ? AND ?`, minMissLen-typoMaxDist, maxMissLen+typoMaxDist)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var c cand
		if rows.Scan(&c.term, &c.doc, &c.n) == nil {
			cands = append(cands, c)
		}
	}
	rows.Close()
	changed := false
	out := make([]string, 0, len(stems))
	for i, st := range stems {
		if !miss[i] {
			out = append(out, `"`+strings.ReplaceAll(st, `"`, `""`)+`"*`)
			continue
		}
		bestTerm, bestD, bestDoc := "", typoMaxDist+1, -1
		for _, c := range cands {
			if c.n < lens[i]-typoMaxDist || c.n > lens[i]+typoMaxDist {
				continue
			}
			d := editDistance(st, c.term, typoMaxDist)
			if d > typoMaxDist {
				continue
			}
			if d < bestD || (d == bestD && (c.doc > bestDoc || (c.doc == bestDoc && c.term < bestTerm))) {
				bestTerm, bestD, bestDoc = c.term, d, c.doc
			}
		}
		if bestTerm != "" {
			out = append(out, `"`+strings.ReplaceAll(bestTerm, `"`, `""`)+`"*`)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return out
}

type fusedRow struct {
	rid       int64
	sourceID  int64
	sessionID string
	worktree  string
	ord       int
	full      int
	score     float64
	porterPos int
}

// SearchHits performs BM25 (porter) + trigram search and fuses the two ranked
// lists with reciprocal rank fusion.
func SearchHits(s *Store, q, scope, sessionID, worktree, source string, offset, limit int) ([]Hit, error) {
	if scope == "" {
		scope = "worktree"
	}
	if limit <= 0 {
		limit = 3
	}
	terms := searchTerms(q)
	if len(terms) == 0 {
		return nil, nil
	}
	all := strings.Join(terms, " ")
	anyMatch := strings.Join(terms, " OR ")
	fetchN := 400
	pList, err := queryPorter(s, anyMatch, all, scope, sessionID, worktree, source, fetchN)
	if err != nil {
		return nil, err
	}
	if len(pList) == 0 {
		words := make([]string, 0, len(terms))
		for _, t := range terms {
			words = append(words, strings.TrimSuffix(strings.TrimPrefix(t, `"`), `"*`))
		}
		if fixed := typoTerms(s, words); len(fixed) > 0 {
			pList, err = queryPorter(s, strings.Join(fixed, " OR "), strings.Join(fixed, " "), scope, sessionID, worktree, source, fetchN)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(pList) == 0 {
		if words := cjkShortTerms(q); len(words) > 0 {
			pList, err = queryCJKScan(s, words, scope, sessionID, worktree, source, fetchN)
			if err != nil {
				return nil, err
			}
		}
	}
	var tList []rankRow
	if tm := trigramMatch(q); tm != "" {
		tList, err = queryTrigram(s, tm, scope, sessionID, worktree, source, fetchN)
		if err != nil {
			return nil, err
		}
	}
	fused := map[int64]*fusedRow{}
	for i, r := range pList {
		fused[r.rid] = &fusedRow{rid: r.rid, sourceID: r.sourceID, sessionID: r.sessionID, worktree: r.worktree, ord: r.ord, full: r.full, score: 1.0 / float64(RRFK+i+1), porterPos: i}
	}
	for i, r := range tList {
		add := 1.0 / float64(RRFK+i+1)
		if e, ok := fused[r.rid]; ok {
			e.score += add
		} else {
			fused[r.rid] = &fusedRow{rid: r.rid, sourceID: r.sourceID, sessionID: r.sessionID, worktree: r.worktree, ord: r.ord, score: add, porterPos: 1 << 30}
		}
	}
	if len(fused) == 0 {
		return nil, nil
	}
	rows := make([]*fusedRow, 0, len(fused))
	for _, v := range fused {
		rows = append(rows, v)
	}
	tier := func(r *fusedRow) int {
		t := 0
		if sessionID != "" && r.sessionID == sessionID {
			t += 2
		}
		if r.worktree == worktree {
			t += 1
		}
		return t
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if ta, tb := tier(a), tier(b); ta != tb {
			return ta > tb
		}
		if a.full != b.full {
			return a.full > b.full
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if a.porterPos != b.porterPos {
			return a.porterPos < b.porterPos
		}
		if a.sourceID != b.sourceID {
			return a.sourceID > b.sourceID
		}
		return a.ord < b.ord
	})
	if offset >= len(rows) {
		return nil, nil
	}
	end := offset + limit
	if end > len(rows) {
		end = len(rows)
	}
	page := rows[offset:end]
	ph := make([]string, len(page))
	args := make([]any, len(page))
	for i, r := range page {
		ph[i] = "?"
		args[i] = r.rid
	}
	bodies := map[int64]string{}
	labels := map[int64]string{}
	qsql := `SELECT c.rowid, c.body, s.label FROM chunks c JOIN sources s ON s.id = c.source_id WHERE c.rowid IN (` + strings.Join(ph, ",") + `)`
	if rws, err := s.DB.Query(qsql, args...); err == nil {
		for rws.Next() {
			var rid, sid int64
			var body, label string
			if rws.Scan(&rid, &body, &label) == nil {
				bodies[rid] = body
				labels[sid] = label
			}
		}
		rws.Close()
	}
	hits := make([]Hit, 0, len(page))
	for _, r := range page {
		sid := r.sourceID
		body := bodies[r.rid]
		label := labels[sid]
		if label == "" {
			var l string
			if err := s.DB.QueryRow(`SELECT label FROM sources WHERE id = ?`, sid).Scan(&l); err == nil {
				label = l
			}
		}
		hits = append(hits, Hit{SourceID: sid, Label: label, Ord: r.ord, Snippet: buildSnippet(body, q, SnippetMaxBytes), Score: r.score, Full: r.full == 1})
	}
	return hits, nil
}

// buildSnippet returns at most maxBytes of body, preferring the paragraph or
// fenced block that best matches the query terms and starting at a block
// boundary (a close approximation of the official block-scored snippet).
func buildSnippet(body, q string, maxBytes int) string {
	if len(body) <= maxBytes {
		return body
	}
	terms := snippetTermsOf(q)
	// Split into blocks: fenced code blocks stay whole; other blocks are runs
	// of non-blank lines.
	type blockSpan struct {
		start, end int
		code       bool
	}
	var blocks []blockSpan
	lines := lineSpans(body)
	for i := 0; i < len(lines); i++ {
		ls, le := lines[i].start, lines[i].end
		line := body[ls:le]
		trimmed := strings.TrimLeft(line, " ")
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			f := trimmed[:3]
			j := i + 1
			for j < len(lines) && !strings.HasPrefix(strings.TrimLeft(body[lines[j].start:lines[j].end], " "), f) {
				j++
			}
			if j < len(lines) {
				blocks = append(blocks, blockSpan{lines[i].start, lines[j].end, true})
				i = j
				continue
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		j := i
		for j+1 < len(lines) {
			nx := body[lines[j+1].start:lines[j+1].end]
			if strings.TrimSpace(nx) == "" || strings.HasPrefix(strings.TrimLeft(nx, " "), "```") || strings.HasPrefix(strings.TrimLeft(nx, " "), "~~~") {
				break
			}
			j++
		}
		blocks = append(blocks, blockSpan{lines[i].start, lines[j].end, false})
		i = j
	}
	if len(blocks) == 0 {
		return clipSnippet(body, 0, maxBytes)
	}
	lower := strings.ToLower(body)
	scores := make([]float64, len(blocks))
	best := 0
	if len(terms) > 0 {
		for bi, b := range blocks {
			text := lower[b.start:b.end]
			sc := 0.0
			for _, t := range terms {
				c := strings.Count(text, t)
				if c > 0 {
					sc += float64(c)
				}
			}
			scores[bi] = sc
			if sc > scores[best] {
				best = bi
			}
		}
	}
	if len(terms) == 0 || scores[best] == 0 {
		return clipSnippet(body, 0, maxBytes)
	}
	b := blocks[best]
	if b.end-b.start <= maxBytes {
		out := body[b.start:b.end]
		return out
	}
	// Block is larger than the budget: take a window starting at the line that
	// holds the first matching term (leaving room before it).
	matchPos := -1
	seg := lower[b.start:b.end]
	for _, t := range terms {
		if p := strings.Index(seg, t); p >= 0 && (matchPos < 0 || p < matchPos) {
			matchPos = p
		}
	}
	start := b.start
	if matchPos > 0 {
		start = b.start + matchPos
	}
	// Walk back to a line boundary when the match is not too far into the block.
	if nl := strings.LastIndexByte(body[b.start:start], '\n'); nl >= 0 && start-b.start > 0 {
		lineStart := b.start + nl + 1
		if start-lineStart < maxBytes {
			start = lineStart
		}
	} else {
		start = b.start
	}
	return clipSnippet(body, start, minInt(maxBytes, b.end-start))
}

type lineSpan struct{ start, end int }

func lineSpans(s string) []lineSpan {
	var out []lineSpan
	for p := 0; p <= len(s); {
		i := strings.IndexByte(s[p:], '\n')
		if i < 0 {
			out = append(out, lineSpan{p, len(s)})
			break
		}
		out = append(out, lineSpan{p, p + i})
		p += i + 1
	}
	return out
}

func snippetTermsOf(q string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range blankTokens(q) {
		w = strings.TrimFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
		w = strings.ToLower(w)
		if w == "" || stopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// clipSnippet takes at most maxBytes from body[start:], aligning to UTF-8
// rune boundaries.
func clipSnippet(body string, start, maxBytes int) string {
	if start >= len(body) || maxBytes <= 0 {
		return ""
	}
	for start > 0 && start < len(body) && !utf8.RuneStart(body[start]) {
		start++
	}
	end := start + maxBytes
	if end >= len(body) {
		return body[start:]
	}
	for end > start && !utf8.RuneStart(body[end]) {
		end--
	}
	return body[start:end]
}

// rankTexts scores each text against q using an in-memory FTS5 table. anyMode
// ORs the query terms; otherwise they are ANDed.
func rankTexts(texts []string, q string, anyMode bool) []float64 {
	scores := make([]float64, len(texts))
	words := toMatchWords(q)
	if len(words) == 0 || len(texts) == 0 {
		return scores
	}
	match := strings.Join(words, " ")
	if anyMode {
		match = strings.Join(words, " OR ")
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return scores
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE VIRTUAL TABLE r USING fts5(body, tokenize = 'porter unicode61 remove_diacritics 2', content = '')`); err != nil {
		return scores
	}
	tx, err := db.Begin()
	if err != nil {
		return scores
	}
	ins, err := tx.Prepare(`INSERT INTO r(rowid, body) VALUES (?, ?)`)
	if err != nil {
		tx.Rollback()
		return scores
	}
	for i, t := range texts {
		if _, err := ins.Exec(i+1, t); err != nil {
			ins.Close()
			tx.Rollback()
			return scores
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		return scores
	}
	rows, err := db.Query(`SELECT rowid, bm25(r) AS bm FROM r WHERE r MATCH ?`, match)
	if err != nil {
		return scores
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var bm float64
		if rows.Scan(&id, &bm) == nil && id >= 1 && id <= len(scores) {
			scores[id-1] = -bm
		}
	}
	return scores
}

// moreLine mirrors the official "More:" / call hint for a source.
func moreLine(intent, label string) string {
	q := `""`
	if intent != "" && len(intent) <= EchoMaxBytes {
		q = jsonString(intent)
	}
	return fmt.Sprintf(`ctx_search({queries:[%s], source:%s})`, q, jsonString(label))
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// SelectChunks packs matching chunks into budget bytes. When rankQuerySet is
// true, chunks are scored against rankQuery in any-term mode (the official
// rankQuery path); otherwise against intent (all terms, with an any-term
// fallback when anyWord and every score is zero). topBudget, when positive,
// lets the first pick exceed budget up to that size. It returns the joined
// text and whether some matching chunk was skipped.
func SelectChunks(chunks []Chunk, intent, rankQuery string, rankQuerySet bool, budget int, anyWord bool, topBudget int) (string, bool) {
	if len(chunks) == 0 || budget <= 0 {
		return "", false
	}
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	var scores []float64
	if rankQuerySet {
		scores = rankTexts(texts, rankQuery, true)
	} else {
		scores = rankTexts(texts, intent, false)
		if anyWord {
			allZero := true
			for _, sc := range scores {
				if sc != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				scores = rankTexts(texts, intent, true)
			}
		}
	}
	order := make([]int, len(chunks))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		ia, ib := order[a], order[b]
		if scores[ia] != scores[ib] {
			return scores[ia] > scores[ib]
		}
		return chunks[ib].Ord > chunks[ia].Ord
	})
	picked := map[int]bool{}
	pickedCount := 0
	used := 0
	skipped := false
	for pos, i := range order {
		cost := chunks[i].Bytes
		if pickedCount > 0 {
			cost++
		}
		if pickedCount == 0 && pos == 0 && scores[i] > 0 && topBudget > 0 && cost > budget && cost <= topBudget {
			picked[i] = true
			pickedCount++
			used += cost
			continue
		}
		if used+cost > budget {
			skipped = true
			continue
		}
		picked[i] = true
		pickedCount++
		used += cost
	}
	if pickedCount == 0 {
		return "", skipped
	}
	var out []string
	for i, c := range chunks {
		if picked[i] {
			out = append(out, c.Text)
		}
	}
	return strings.Join(out, "\n"), skipped
}
