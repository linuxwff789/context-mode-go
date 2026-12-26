// Package core is a Go port of the context-mode plugin (mksglu/context-mode,
// v2.2.24): it keeps large tool output out of the model's context window by
// indexing it in a local SQLite FTS5 database and returning only the matching
// parts.
//
// The port targets the Pi/PiG extension surface: the nine ctx_* tools and the
// lifecycle hooks before_agent_start, input, tool_call, tool_result,
// session_compact, agent_end and session_shutdown.
package core

// Limits and defaults mirrored from the official bundle (src/core/contracts/constants.ts).
const (
	OutputCap           = 16384  // max bytes returned by one tool result
	StateBudget         = 2048   // ctx_resume state block byte budget
	ResumeCap           = 2048   // ctx_resume(seq) byte cap
	ReplaceTriggerBytes = 4096   // tool_result over this size is indexed and cut
	MaxChunkBytes       = 4096   // max bytes per indexed chunk
	ReplaceChunkBytes   = 48     // chunk size hint when cutting a replace result
	ReplaceReturnBytes  = 96     // budget reserved for the pointer line
	ShapeReturnBytes    = 256    // shape digest budget
	SnippetMaxBytes     = 800    // max bytes per search snippet
	RRFK                = 60     // reciprocal rank fusion constant
	ExecTimeoutMS       = 600000 // default and max ctx_execute timeout
	ExecPreviewBytes    = 4096   // preview budget when output overflows
	DBTimeoutMS         = 5000
	IndexWriteChunk     = 1048576
	SourceLabelMaxChars = 80
	EchoMaxBytes        = 256
	TitleWeight         = 1.0
	Version             = "0.2.2-go"
)

// Instructions is the static guidance injected into the system prompt on
// before_agent_start (verbatim from the official plugin).
const Instructions = "context-mode keeps large output out of the conversation.\n\nWhen a step counts, sums, filters or finds something in over about 20 lines of data (logs, test or build output, big JSON or CSV, long files, web pages), use ctx_execute and print only the answer, not a raw Bash or Read result.\n\nA large tool result is indexed and cut to its best-matching parts; ctx_search finds the rest. A large file's Read is denied: read a line range, or ctx_execute with file set. Use normal tools for small output and edits.\n"

// ResumeText is appended when a session may have run before.
const ResumeText = "This session may have run before. Call ctx_resume for a summary of what happened. ctx_search finds earlier tool output."

// SectionName is the system-prompt section key used when the host exposes
// systemPromptOptions.sections.
const SectionName = "context_mode"

// Source kinds stored in sources.kind.
const (
	KindPath    = "path"
	KindContent = "content"
	KindURL     = "url"
)

// Tool names.
const (
	ToolExecute = "ctx_execute"
	ToolBatch   = "ctx_batch"
	ToolIndex   = "ctx_index"
	ToolSearch  = "ctx_search"
	ToolResume  = "ctx_resume"
	ToolStats   = "ctx_stats"
	ToolDoctor  = "ctx_doctor"
	ToolUpgrade = "ctx_upgrade"
	ToolPurge   = "ctx_purge"
)

// ToolOrder is the registration order used by the official plugin.
var ToolOrder = []string{
	ToolExecute, ToolBatch, ToolIndex, ToolSearch, ToolResume,
	ToolStats, ToolDoctor, ToolUpgrade, ToolPurge,
}

// ToolDescriptions matches the official tool descriptions.
var ToolDescriptions = map[string]string{
	ToolExecute: `Example: ` + "`ctx_execute({language:\"shell\",code:\"git log --oneline -5\"})`" + `. Required: language, code.
Write code that prints only the answer, not the raw data. Runs code on the host as the user, in the project directory (shell, powershell, javascript, typescript, python, or another runtime on PATH); only what the code prints comes back. For a large file, set ` + "`file`" + ` to its local path: the code gets it in the CTX_FILE environment variable. Set ` + "`intent`" + ` when output may be large: the matching sections come back and the full output is indexed for ctx_search. ` + "`timeoutMs`" + ` defaults to and caps at 600000; then the whole process tree is killed.`,
	ToolBatch: `Example: ` + "`ctx_batch({commands:[\"git log --oneline -5\"],queries:[\"recent changes\"]})`" + `. Required: commands, queries.
Runs several shell commands, then answers several search queries over their combined output, in one call. Use it to collect facts from more than one command at once, for example test results plus recent commits, when you need specific answers rather than the full text. Returns the matching sections and a one-line footer.`,
	ToolIndex: `Example: ` + "`ctx_index({path:\"docs/api.md\"})`" + `. Required: one of path, content, url.
Stores content so it can be searched later: a local file or folder (nested .gitignore files are respected), raw text, or a URL, which is fetched and converted to Markdown. Use it for documentation or large files you will query more than once, then use ctx_search instead of reading the content again. Returns the source label and how many chunks were stored.`,
	ToolSearch: `Example: ` + "`ctx_search({queries:[\"auth middleware\"]})`" + `. Required: queries.
Searches content stored with ctx_index and earlier sandbox output in this project. Memory files such as AGENTS.md are searched too. Pass several queries in one call. By default it searches the current worktree; set ` + "`scope`" + ` to ` + "`project`" + ` for all worktrees or ` + "`session`" + ` for this session only. Results from the current session rank first, then by relevance. Every hit names its source. Set ` + "`source`" + ` to a label or handle to narrow the search.`,
	ToolResume: `Example: ` + "`ctx_resume({})`" + `. Required: none.
Returns a summary of up to 2 KB for this session: the last task and user request, files changed, open errors, and search terms for ctx_search. A large row is shown as a pointer line instead of its full text; call ` + "`ctx_resume(seq: N)`" + ` with that line's number to read the full row. Call it with no ` + "`seq`" + ` to get the state block on demand. Use it after the conversation was compacted or resumed, before you repeat earlier work.`,
	ToolStats: `Example: ` + "`ctx_stats({})`" + `. Required: none.
Reports the bytes context-mode kept out of the chat: a text report (bars, per tool, per agent) and a Markdown table. Show the text block to the user unchanged, in a code block. Use it when the user asks what it saved.`,
	ToolDoctor: `Example: ` + "`ctx_doctor({})`" + `. Required: none.
Checks this context-mode install and reports a table with one row per check: version, runtime, SQLite/FTS5, host config, project and worktree, database health, index contents, and hook timing. Each failed row names its cause and the fix. Use it when the user asks whether context-mode works, or after a context-mode error.`,
	ToolUpgrade: `Example: ` + "`ctx_upgrade({})`" + `. Required: none.
Updates context-mode to the latest release for this agent and rewrites only context-mode's own entries in the host config. Returns a table of what changed and whether a restart is needed. Use it only when the user asks to update context-mode.`,
	ToolPurge: `Example: ` + "`ctx_purge({source:\"old-docs\"})`" + `. Required: one of session, source, project.
Deletes stored data: one session, one indexed source, or everything stored for this project. This cannot be undone. Use it only when the user asks to forget or reset data.`,
}

// ToolSchemas returns the JSON-schema-shaped parameter definition for a tool.
// It is shared by the PiG extension registration and the standalone MCP server.
func ToolSchemas() map[string]map[string]any {
	return map[string]map[string]any{
		ToolExecute: {
			"type": "object",
			"properties": map[string]any{
				"language":   map[string]any{"type": "string", "description": "shell, powershell, javascript, typescript, python, or a runtime name on PATH"},
				"code":       map[string]any{"type": "string", "minLength": 1},
				"file":       map[string]any{"type": "string"},
				"intent":     map[string]any{"type": "string"},
				"timeoutMs":  map[string]any{"type": "integer", "minimum": 1, "maximum": ExecTimeoutMS},
				"background": map[string]any{"type": "boolean"},
				"summary":    map[string]any{"type": "boolean"},
			},
			"required": []any{"language", "code"},
		},
		ToolBatch: {
			"type": "object",
			"properties": map[string]any{
				"commands": map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}, "minItems": 1},
				"queries":  map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}, "minItems": 1},
			},
			"required": []any{"commands", "queries"},
		},
		ToolIndex: {
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
				"url":     map[string]any{"type": "string"},
				"source":  map[string]any{"type": "string"},
			},
		},
		ToolSearch: {
			"type": "object",
			"properties": map[string]any{
				"queries": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"scope":   map[string]any{"type": "string", "enum": []any{"session", "worktree", "project"}},
				"source":  map[string]any{"type": "string"},
				"offset":  map[string]any{"type": "integer", "minimum": 0},
				"sort":    map[string]any{"type": "string", "enum": []any{"relevance", "timeline"}},
				"after":   map[string]any{"type": "integer", "minimum": 0},
			},
			"required": []any{"queries"},
		},
		ToolResume: {
			"type": "object",
			"properties": map[string]any{
				"session": map[string]any{"type": "string"},
				"seq":     map[string]any{"type": "integer", "minimum": 1},
			},
		},
		ToolStats:  {"type": "object", "properties": map[string]any{}},
		ToolDoctor: {"type": "object", "properties": map[string]any{}},
		ToolUpgrade: {"type": "object", "properties": map[string]any{
			"mode":          map[string]any{"type": "string"},
			"confirmDelete": map[string]any{"type": "boolean"},
		}},
		ToolPurge: {
			"type": "object",
			"properties": map[string]any{
				"session": map[string]any{"type": "string"},
				"source":  map[string]any{"type": "string"},
				"project": map[string]any{"type": "boolean"},
			},
		},
	}
}
