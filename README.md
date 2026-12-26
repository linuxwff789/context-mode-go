# context-mode-go

A Go port of [mksglu/context-mode](https://github.com/mksglu/context-mode)
(v2.2.24) built as a **PiG Go extension**. It keeps large tool output out of the
model's context window by indexing it in a local SQLite FTS5 database and
returning only the matching parts.

- Extension name: `context-mode-go` (`func Extension() *sdk.Extension`)
- Registers 9 tools: `ctx_execute`, `ctx_batch`, `ctx_index`, `ctx_search`,
  `ctx_resume`, `ctx_stats`, `ctx_doctor`, `ctx_upgrade`, `ctx_purge`
- Hooks: `before_agent_start`, `input`, `tool_call`, `tool_result`,
  `session_compact`, `agent_end`, `session_shutdown`
- Storage: `~/.context-mode-go/projects/<hash>/context.db`
  (default `~/.pig/state/context-mode-go`, so PiG backups include it; legacy `~/.context-mode-go` is migrated on first open; `CONTEXT_MODE_GO_HOME` overrides the root)
- No vector database and no embeddings: SQLite FTS5 `porter unicode61` +
  `trigram`, fused with reciprocal rank fusion (`k = 60`), like the original
- Pure Go SQLite via `modernc.org/sqlite` (FTS5 + trigram + `fts5vocab`
  compiled in; no CGO)

## Layout

```
package.json            PiG package manifest (`pi.extensions`)
extensions/context-mode-go/
  extension.go          PiG SDK wiring (tools + lifecycle hooks)
  internal/core/
    consts.go           limits, instructions, tool descriptions and schemas
    chunk.go            markdown-aware chunking (<= 4096 B, headings, fences)
    store.go            project resolution, SQLite schema, index/events/purge
    search.go           BM25 + trigram + RRF, typo fix, snippets, selection
    execute.go          sandboxed runtime launch, env scrub, timeout kill
    policy.go           tool_call policy + tool_result replacement encoder
    tools.go            all ctx_* tool handlers + resume/stats/doctor
    mcp.go              minimal MCP stdio server (for parity checks)
  core_test.go          Go unit tests
  go.mod / go.sum
verify/
  parity.mjs            official JS vs Go behavioral parity harness
  goctx/                nested module: standalone MCP binary for parity checks
```

## Install in PiG

```sh
pig install ~/dev/context-mode-go            # package: builds with Go and registers
pig install ~/dev/context-mode-go --validate-only --json
pig list
```

The repository is a PiG **package** (`package.json` with `pi.extensions`), so
it can also be installed from Git or through the in-app plugin market:
`pig install git:https://github.com/linuxwff789/context-mode-go.git`.

`--validate-only` output for this tree: `valid: true`, `registered: true`,
9 tools and 7 handlers registered. PiG resolves the SDK requirement
(`github.com/Pi-in-Go/PiG/extensions/sdk v0.0.0`) from its staged SDK.

Remove with `pig remove ~/dev/context-mode-go`.

## Tests

`go.mod` keeps the PiG scaffold's `sdk v0.0.0` requirement, so a plain
`go test` needs the staged SDK substituted. With the staged SDK at
`~/.pig/state/pigsdk/sdk-a9c64082c8132e48`:

```sh
cat > ~/tmp/go.work <<'EOF'
go 1.26
use /data/data/com.termux/files/home/dev/context-mode-go/extensions/context-mode-go
replace github.com/Pi-in-Go/PiG/extensions/sdk => /data/data/com.termux/files/home/.pig/state/pigsdk/sdk-a9c64082c8132e48
EOF
cd ~/dev/context-mode-go/extensions/context-mode-go
GOWORK=~/tmp/go.work go test ./internal/core -count=1
```

Unit tests cover chunking (markdown headings/fences, UTF-8 byte cap, log
4 KB chunks), index/search (porter, trigram substring, typo correction,
session/worktree scopes), execute (shell, `CTX_FILE`, exit codes, intent
filtering, timeout kill), policy (Read cap, shell dump, redirect bypass,
curl/write-file bypass, never-deny host), tool_result replacement, resume
and purge.

## Parity verification against the official JS server

Build the standalone MCP binary (nested module):

```sh
cd verify/goctx && go build -o ~/tmp/cm-perf/goctx .
```

Run the harness (same corpus through both MCP servers, isolated data roots):

```sh
GOCTX=~/tmp/cm-perf/goctx node verify/parity.mjs
```

Latest run (Termux Android arm64, 55 md files = 796 KB + 5.47 MB synthetic
syslog) — **18/18 checks PASS**:

| Check | Official JS | Go port |
|---|---|---|
| `ctx_index docs` | 55 sources, **693 chunks** | 55 sources, **693 chunks** |
| `ctx_index big/syslog.log` | **1,400 chunks** | **1,400 chunks** |
| index time (docs / 5.47 MB log) | 0.47–0.55 s / 1.2–1.4 s | 0.6–0.9 s / 1.1–1.5 s |
| single-query doc top-1 label#ord | — | **20/20 identical** |
| single-query log top-1 label#ord | — | **20/20 identical** |
| multi-query hit order (Go starts with official hits) | — | **20/20** docs, **20/20** log |
| multi-query reply size | 14.2 KB / 15.1 KB | 15.4 KB / 15.2 KB |
| `ctx_execute` 8 cases | — | **8/8 byte-identical** |
| storage for the corpus | 36.6 MB | 24.2 MB |

`ctx_execute` cases compared byte-for-byte: echo, shell exit 1 without stderr,
exit 2 with stderr, 5 KB output (direct), 40 KB output without intent (tail
preview + pointer), 40 KB output with intent (ranked selection), JavaScript,
and `CTX_FILE` input.

## Savings vs official JS (same synthetic scenarios)

`internal/core/savings_test.go` and `verify/official-hooks.mjs` run the same
scenarios through the Go core and the official JS extension (fake Pi API, same
generators). Bytes entering the model context:

| Scenario | raw | official JS | Go |
|---|---:|---:|---:|
| Read 60 KB md (no range) | 60,348 B | 199 B (blocked) | 201 B (blocked) |
| Bash `cat` 5.47 MB syslog | 5,362,000 B | 162 B (tool_call allowed, tool_result replaced) | 186 B (same) |
| tool_result 50 KB test output | 51,090 B | 144 B | 152 B |
| tool_result 5.47 MB log output | 5,362,000 B | 170 B | 208 B |
| `ctx_execute` 5.47 MB + intent | 5,362,000 B | 4,210 B | 4,211 B |
| `ctx_execute` 400 KB no intent | 400,000 B | 2,793 B | 2,794 B |
| `ctx_index` 60 KB doc (reply) | 60,348 B | 55 B | 55 B |
| `ctx_search` 20 queries over 60 KB doc | 60,348 B | 3,440 B | 1,854 B |
| before_agent_start payload | — | 589 B | 506 B (+119 B resume hint when events exist) |

Note: the Pi/PiG host does not deny `cat`/curl at tool_call (the official Pi
adapter skips those denies when the host replaces results); both plugins allow
them and cut the output at tool_result. `DecideToolCallForHost(..., false)`
implements the deny path for harnesses without a replacing tool_result hook.
The 20-query reply is smaller in Go because of the simpler snippet scorer (the
16 KB cap still bounds both).

## Known differences from the official 2.2.24

- **Snippet extraction** is block-scored (best paragraph / fenced block,
  line-aligned, <= 800 B) instead of the official full BM25 block+line
  scorer. Hit ordering is identical for single queries; multi-query replies
  differ in size (official: 14,228 B vs Go: 15,410 B on the 55-doc corpus;
  60 KB single doc 20 queries: 3,440 B vs 1,854 B) while all official hits
  appear in the same order.
- **Not implemented**: `sort:"timeline"` / `after` pagination, memory-file
  search (`AGENTS.md` / `CLAUDE.md`), `source:"decision"`, user deny/ask rule
  patterns and build-command blocking, the shape digest for oversized
  `ctx_execute` output, and the `contextMode.excludeTools` setting.
- `ctx_upgrade` reports that it is a PiG Go extension (no npm self-update).
- `ctx_index` URL fetch has basic SSRF checks (private/loopback/link-local
  blocked, 32 MB cap) and a simple HTML→text pass; no cache/TTL.
- `.gitignore` support in `ctx_index <dir>` is a subset (comments, `!`,
  directory-only, anchored, `*`, `?`, `**`).
- `ctx_resume` / `ctx_stats` / `ctx_doctor` are simplified equivalents over
  the `sources` / `events` tables; resume state is capped at 2 KB.
- `ctx_purge` works for session, source label and whole project.
- Hook wiring was validated by PiG's runtime registration (`--validate-only`
  lists all 7 handlers); a full live PiG agent turn with model output was not
  run in the verification pass. Tool-call policy and tool-result encoding are
  covered by unit tests.

## License

Elastic License 2.0 (ELv2), same as upstream — see `LICENSE`
(Copyright 2026 Mert Koseoglu). This repository is a Go port of
[mksglu/context-mode](https://github.com/mksglu/context-mode) v2.2.24.

## 0.2.0–0.2.2 context optimizations

- 0.2.2: restored the `tool_result` replacement threshold to **4 KB** (official
  context-mode value; the 1 KB trigger cut routine command output and made the
  model re-run many small Bash calls). Intent echo is 256 bytes (official
  `ECHO_MAX_BYTES`).
- 0.2.2: context-mode's own `ctx_*` tool results are never cut again. They are
  already capped/summarized; re-cutting a `ctx_search` reply looped the recovery
  hint and forced extra Bash calls.
- 0.2.0: SQLite `sources` rows carry a content `sha256` (auto-migrated on open). A
  repeated tool output in the same session is not re-indexed: the reply points
  at the existing source handle (`identical to earlier output`) and logs the
  saved bytes in `ctx_stats`.
- Tests: `internal/core/dedupe_test.go` covers the threshold, duplicate
  reuse, own-tool exemption, long-intent truncation and old-database migration.
