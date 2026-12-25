package core

import (
	"strings"
	"unicode/utf8"
)

// Chunk is one indexed unit of text.
type Chunk struct {
	Ord   int
	Text  string
	Bytes int
	Title string
}

type headingInfo struct {
	Level int
	Text  string
}

type fenceMark struct {
	Fence      string
	OpenEnd    int
	CloseStart int
}

type block struct {
	start, end int
	heading    *headingInfo
	fence      *fenceMark
	title      string
}

func normalizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimPrefix(s, "\uFEFF")
	return s
}

// hasMdStructure reports whether the text contains a markdown heading or fence.
func hasMdStructure(text string) bool {
	pos := 0
	for pos <= len(text) {
		eol := len(text)
		if i := strings.IndexByte(text[pos:], '\n'); i >= 0 {
			eol = pos + i
		}
		line := strings.TrimSuffix(text[pos:eol], "\r")
		if fenceOf(line) != "" || headingOf(line) != nil {
			return true
		}
		pos = eol + 1
	}
	return false
}

func headingOf(line string) *headingInfo {
	i := 0
	for i < len(line) && i < 4 && line[i] == ' ' {
		i++
	}
	if i > 3 {
		return nil
	}
	level := 0
	for i+level < len(line) && line[i+level] == '#' {
		level++
	}
	if level < 1 || level > 6 {
		return nil
	}
	if i+level < len(line) {
		after := line[i+level]
		if after != ' ' && after != '\t' {
			return nil
		}
	}
	text := []rune(strings.TrimSpace(line[i+level:]))
	k := len(text)
	for k > 0 && text[k-1] == '#' {
		k--
	}
	var out string
	if k == 0 {
		out = ""
	} else if k < len(text) && (text[k-1] == ' ' || text[k-1] == '\t') {
		out = strings.TrimSpace(string(text[:k]))
	} else {
		out = strings.TrimSpace(string(text))
	}
	return &headingInfo{Level: level, Text: out}
}

func fenceOf(line string) string {
	t := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(t, "```") && !strings.HasPrefix(t, "~~~") {
		return ""
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	return t[:n]
}

func closesFence(line, fence string) bool {
	t := strings.TrimSpace(line)
	if len(t) < len(fence) {
		return false
	}
	for i := 0; i < len(t); i++ {
		if t[i] != fence[0] {
			return false
		}
	}
	return true
}

func lineBlocks(src string, md bool) []block {
	var out []block
	start, end := -1, -1
	inTable := false
	fence := ""
	var heading *headingInfo
	var fenceInfo *fenceMark
	closeBlock := func() {
		if start >= 0 {
			b := block{start: start, end: end, heading: heading, fence: fenceInfo}
			out = append(out, b)
		}
		start, end = -1, -1
		heading = nil
		fenceInfo = nil
	}
	add := func(from, to int, table bool) {
		if start < 0 {
			start = from
		}
		end = to
		inTable = table
	}
	pos := 0
	for pos <= len(src) {
		nl := strings.IndexByte(src[pos:], '\n')
		eol := len(src)
		if nl >= 0 {
			eol = pos + nl
		}
		line := src[pos:eol]
		if fence != "" {
			add(pos, eol, false)
			if closesFence(line, fence) {
				fence = ""
				if md && fenceInfo != nil {
					fenceInfo.CloseStart = pos
					closeBlock()
				}
			}
		} else if len(line) == 0 {
			closeBlock()
		} else {
			opener := ""
			if md {
				opener = fenceOf(line)
			}
			var head *headingInfo
			if md && opener == "" {
				head = headingOf(line)
			}
			table := md && opener == "" && head == nil && strings.Contains(line, "|")
			if md && start >= 0 && (table != inTable || opener != "" || head != nil) {
				closeBlock()
			}
			add(pos, eol, table)
			fence = opener
			if opener != "" {
				fenceInfo = &fenceMark{Fence: opener, OpenEnd: eol, CloseStart: -1}
			}
			if head != nil {
				heading = head
				closeBlock()
			}
		}
		pos = eol + 1
	}
	closeBlock()
	return out
}

// cutPoint returns the end index and byte count of the longest rune-aligned
// prefix of src[start:end] that fits in cap bytes.
func cutPoint(src string, start, end, cap int) (int, int) {
	if cap <= 0 {
		return start, 0
	}
	i, written := start, 0
	for i < end {
		_, sz := utf8.DecodeRuneInString(src[i:end])
		if sz == 0 {
			break
		}
		if written+sz > cap {
			break
		}
		written += sz
		i += sz
	}
	return i, written
}

// mergeRanges merges and cuts blocks into byte ranges no larger than cap.
// When join is false each block is emitted alone; when lineCut is true an
// overlong block is cut at newline boundaries where possible.
func mergeRanges(src string, blocks []block, join bool, cap int, lineCut bool) []block {
	var out []block
	var cur *block
	curBytes := 0
	emit := func(start, end int) {
		out = append(out, block{start: start, end: end})
	}
	emitTitled := func(start, end int, title string) {
		out = append(out, block{start: start, end: end, title: title})
	}
	for _, b := range blocks {
		if cur != nil && !join {
			emit(cur.start, cur.end)
			cur = nil
		}
		if cur != nil {
			add := len(src[cur.end:b.end])
			if curBytes+add <= cap {
				cur.end = b.end
				curBytes += add
				continue
			}
			emit(cur.start, cur.end)
			cur = nil
		}
		start := b.start
		for len(src[start:b.end]) > cap {
			cutEnd, _ := cutPoint(src, start, b.end, cap)
			if cutEnd <= start {
				_, sz := utf8.DecodeRuneInString(src[start:b.end])
				if sz == 0 {
					break
				}
				cutEnd = start + sz
			}
			if lineCut {
				if nl := strings.LastIndexByte(src[start:cutEnd], '\n'); nl > 0 {
					emit(start, start+nl+1)
					start += nl + 1
					continue
				}
				lineEnd := b.end
				if eol := strings.IndexByte(src[start:b.end], '\n'); eol >= 0 {
					lineEnd = start + eol + 1
				}
				if len(src[start:lineEnd]) <= MaxChunkBytes {
					emit(start, lineEnd)
					start = lineEnd
					continue
				}
				cEnd, _ := cutPoint(src, start, lineEnd, cap)
				if cEnd <= start {
					cEnd = lineEnd
				}
				emitTitled(start, cEnd, tokenAcross(src, cEnd, start, lineEnd))
				start = cEnd
				continue
			}
			emitTitled(start, cutEnd, tokenAcross(src, cutEnd, start, b.end))
			start = cutEnd
		}
		if start >= b.end {
			continue
		}
		cur = &block{start: start, end: b.end}
		curBytes = len(src[start:b.end])
	}
	if cur != nil {
		emit(cur.start, cur.end)
	}
	return out
}

func wordChar(c byte) bool {
	if c >= 128 {
		return true
	}
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_'
}

// tokenAcross returns the word that a cut at index at splits in two (at most
// 128 bytes on either side), or "" when the cut is not inside a word.
func tokenAcross(src string, at, lo, hi int) string {
	if at <= lo || at >= hi || !wordChar(src[at-1]) || !wordChar(src[at]) {
		return ""
	}
	a := at
	for a > lo && at-a < 128 && wordChar(src[a-1]) {
		a--
	}
	b := at
	for b < hi && b-at < 128 && wordChar(src[b]) {
		b++
	}
	return src[a:b]
}

func fencePieces(src string, b block, cap int) ([]string, bool) {
	f := b.fence
	if f == nil {
		return nil, false
	}
	opener := src[b.start:f.OpenEnd]
	closer := f.Fence
	innerEnd := b.end
	if f.CloseStart >= 0 {
		closer = src[f.CloseStart:b.end]
		if f.OpenEnd+1 > f.CloseStart-1 {
			innerEnd = f.OpenEnd + 1
		} else {
			innerEnd = f.CloseStart - 1
		}
	}
	innerStart := f.OpenEnd + 1
	if innerStart > innerEnd {
		innerStart = innerEnd
	}
	inner := src[innerStart:innerEnd]
	room := cap - len(opener) - len(closer) - 2
	if room < 16 || len(inner) == 0 {
		return nil, false
	}
	pieces := []string{}
	for _, r := range mergeRanges(inner, lineBlocks(inner, false), true, room, true) {
		p := opener + "\n" + inner[r.start:r.end] + "\n" + closer
		if len(p) > 0 {
			pieces = append(pieces, p)
		}
	}
	return pieces, true
}

func mdChunks(src string, cap int) []Chunk {
	var out []Chunk
	var stack []headingInfo
	title := ""
	var run []block
	flush := func() {
		if len(run) == 0 {
			return
		}
		for _, r := range mergeRanges(src, run, true, cap, cap < MaxChunkBytes) {
			text := src[r.start:r.end]
			out = append(out, Chunk{Ord: len(out), Text: text, Bytes: len(text), Title: title})
		}
		run = nil
	}
	for _, b := range lineBlocks(src, true) {
		if b.heading != nil {
			flush()
			for len(stack) > 0 && stack[len(stack)-1].Level >= b.heading.Level {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, *b.heading)
			parts := make([]string, len(stack))
			for i, h := range stack {
				parts[i] = h.Text
			}
			title = strings.Join(parts, " > ")
		}
		if b.fence != nil && len(src[b.start:b.end]) > cap {
			if pieces, ok := fencePieces(src, b, cap); ok {
				flush()
				for _, p := range pieces {
					out = append(out, Chunk{Ord: len(out), Text: p, Bytes: len(p), Title: title})
				}
				continue
			}
		}
		run = append(run, b)
	}
	flush()
	return out
}

// chunkText splits text into chunks no larger than maxBytes. kind may be
// "md" for markdown-aware chunking or anything else for line/byte chunking.
func chunkText(text, kind string, maxBytes int) []Chunk {
	src := normalizeText(text)
	if len(src) == 0 {
		return nil
	}
	capBytes := maxBytes
	if capBytes < 4 {
		capBytes = 4
	}
	if capBytes > MaxChunkBytes {
		capBytes = MaxChunkBytes
	}
	if kind == "md" {
		return mdChunks(src, capBytes)
	}
	blocks := lineBlocks(src, false)
	ranges := mergeRanges(src, blocks, false, capBytes, capBytes < MaxChunkBytes)
	out := make([]Chunk, 0, len(ranges))
	for _, r := range ranges {
		if r.end <= r.start {
			continue
		}
		text := src[r.start:r.end]
		out = append(out, Chunk{Ord: len(out), Text: text, Bytes: len(text), Title: r.title})
	}
	return out
}

// ChunkTextFor auto-detects markdown structure when kind is empty.
func ChunkTextFor(text, kind string, maxBytes int) []Chunk {
	if kind == "" || kind == KindContent || kind == KindPath || kind == KindURL {
		src := normalizeText(text)
		if hasMdStructure(src) {
			return chunkText(text, "md", maxBytes)
		}
		return chunkText(text, "text", maxBytes)
	}
	return chunkText(text, kind, maxBytes)
}
