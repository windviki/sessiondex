# Architecture

```
                     ┌────────────────────────────────────────────┐
   agent storage     │                sessiondex                  │
 (read-only)         │                                            │
                     │  providers ──► scanner ──► index (SQLite)  │
 ~/.claude/...  ───► │    claude       │         sessions          │
 ~/.zcode/...   ───► │    zcode        │         messages          │
 ~/.kimi-code/… ───► │    kimi         │         messages_fts      │
 ~/.dsh/...     ───► │    dsh          │         sources           │
 ~/.qoder-cn/…  ───► │    qoder        │                            │
 ~/.local/...   ───► │    opencode     │                            │
 ~/.gemini/…    ───► │    antigravity  │                            │
 VS Code /      ───► │    copilot      ▼                            │
 ~/.copilot/…        │              search ◄─── CLI / REST / MCP   │
                     │                 │                           │
                     │               reader ───► original records  │
                     └────────────────────────────────────────────┘
```

## Layers

### 1. Providers (`src/sessiondex/provider/`)

One adapter per agent. Contract:

- `discover()` — enumerate `SessionMeta` (session id, cwd, timestamps, and
  the list of *source files* feeding the session).
- `scan_source(path, session, state, emit)` — (re)index one source file.
  `state` is the persisted watermark; JSONL providers resume from a byte
  offset, SQLite providers from rowid watermarks on `message` + `part`.
  Antigravity resumes from the last planner response whose tool outputs
  were still arriving.
- `iter_messages(session, include_raw)` — replay the whole session in
  normalized form (used by the reader; also returns the raw record).
- `read_raw(locator)` — read one full original record.

Every provider normalizes to `MessageRecord(agent, session_id, ts_ms, role,
text, reasoning, tools[name, input_summary, output], locator, subagent,
cwd)`. Tool outputs are captured in full (per-call cap) and attached back to
the assistant message that issued the call — Claude/Qoder buffer the file
to match `tool_result` blocks to their `tool_use`; Kimi/dsh keep a
`toolCallId → call` map over their buffered event streams; SQLite parts
already carry `state.output` inline. Antigravity holds a planner
response back until the `GENERIC` lines after it have been paired with its
`tool_calls` in order; Kimi's step protocol similarly waits for `step.end`.
A scan that ends in the middle of such a run records where it starts and
replays it on the next pass.

Two shared bases avoid duplication: `claude_style.py` (claude + qoder) and
`sqlite_provider.py` (zcode + opencode, which share the
session/message/part schema). Kimi needs its own buffered parser to support
both legacy message events and step-grouped assistant messages; dsh needs
zstd stream decompression (multi-frame aware, with a
bounded LRU cache of decompressed lines); Copilot replays VS Code
`chatSessions` patch streams / JSON snapshots alongside `~/.copilot/session-state`
event logs.

SQLite databases are opened `mode=ro` with a `sqlite_master` + `message`
sanity probe; on `DatabaseError` (stale WAL needing recovery) a snapshot of
db + wal is copied into the cache dir and recovered there. The original
database is never written.

### 2. Scanner (`scanner.py`)

Per session: upsert session row, then per source file compare
`(size, mtime_ns)` (SQLite providers fold `-wal`/`-shm` into the
fingerprint):

- unchanged → skip
- grown & appendable → resume from stored byte offset (JSONL)
- else → delete that source's messages and reparse

Messages are upserted by stable `msg_key` (`<file>:<line>` for JSONL,
`<agent>:<message_id>` for SQLite), so re-emits replace rather than
duplicate. Session stats (first/last ts, count, fallback title from first
user message) refresh after each touched session.

### 3. Index (`index.py`)

SQLite schema (`SCHEMA_VERSION = 5`):

- `sessions(agent, session_id UNIQUE, title, cwd, file_path, sources, subagent, parent_session_id, first_ts, last_ts, msg_count, models, input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd, large_cache_misses, large_cache_miss_tokens)`
- `messages(id AUTOINCREMENT, agent, session_rowid, src, msg_key UNIQUE, role, ts_ms, subagent, subagent_id, tools, locator, model, input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd, snippet, text, reasoning)`
- `message_tools(message_id, agent, tool_name, tool_lower)` — auxiliary lookup
  table indexed on `(tool_lower, message_id)` and `(agent, tool_name)` so
  `tools` listing and `--tool` filters run in milliseconds instead of scanning
  wide JSON blobs. Backfilled in-place on `scan` when missing.
- `messages_fts` — **contentless** FTS5 table (`content=''`, `unicode61`)
  with four columns (`text`, `reasoning`,
  `tools`, `outputs`) fed *full* pre-tokenized streams. Contentless means only
  the inverted index is stored: search covers 100 % of message text,
  reasoning and tool outputs, yet no reconstructable document text is kept
  on disk. Queries can scope matching to specific columns via `--in` / `fields`
  (FTS5 column filters).
- `sources(path PK, size, mtime_ns, state)` — scan watermarks.

What is stored vs. indexed:

- Stored (capped excerpts, for display/snippets): `text` 2 KB, `reasoning`
  1 KB, tool name + 200-char input summary + 1 KB output preview.
- Indexed (complete): message text, reasoning, tool inputs *and* tool
  outputs (`SESSIONDEX_TOOL_OUTPUT_CAP` per call, default 64 KB, 0 =
  unlimited).
- Snippets for hits outside the stored excerpts are regenerated from the
  original storage via locators (see reader).

Deletion semantics: contentless FTS rows cannot be deleted without their
original text, so re-parsed or removed messages leave orphan postings.
Every query INNER JOINs `messages` on the FTS rowid, so orphans never
surface; their space is reclaimed by `--full` rebuilds (which drop tables and
run `VACUUM` + `PRAGMA wal_checkpoint(TRUNCATE)` so freed pages shrink on disk).
`messages.id` is AUTOINCREMENT so rowids are never reused (a reused rowid would
attach stale postings to a new message). Schema changes bump
`meta.schema_version`; opening an older index wipes and compacts it (it is
fully rebuildable) and the next scan repopulates.

### 4. Tokenizer (`tokenize.py`)

Non-ASCII input is normalized to Unicode NFC first (so macOS NFD filenames,
Hangul Jamo, and decomposed kana match NFC queries). ASCII runs → lowercase
word tokens. CJK runs (Han, kana, hangul, fullwidth)
→ all consecutive bigrams (1-char runs stay single tokens). The same
function runs at index time (space-joined stream into FTS) and query time
(each run becomes an FTS phrase, runs ANDed). Result: CJK substring
semantics, `ch011`-style ASCII tokens, and mixed queries all work with one
tokenize='unicode61' table.

### 5. Search (`search.py`)

Message-level: `messages_fts MATCH ?` joined to `messages` + `sessions`
with SQL filters (`agent`/`role`/`ts` range/`tool` via `message_tools`/`model`
case-insensitive or glob/`cwd` GLOB/`session`/`subagent`/FTS `fields`),
ordered by `bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)` (text > tool calls >
reasoning > tool outputs) or `ts_ms`. Session-level aggregates directly in SQL
for filter-only queries (exact counts across the whole index), and aggregates
lightweight FTS hits (up to 5000 messages) when `q` is set — hydrating
`best_snippet` only for the returned page.

Snippets are built in Python with `<mark>` highlights through a fallback
chain: stored text → stored reasoning (`[thinking] …`) → stored tool
previews (`[tools] …`) → **regenerated from the original storage**
(`[source] …`) via `reader.context_text`, which walks the raw record — and
for JSONL agents the records right after it, where tool outputs live — so
hits deep inside long messages or tool outputs still get a highlighted
snippet.

### 6. Reader & Exporter (`reader.py`, `exporter.py`)

Takes a locator (`{kind: jsonl|jsonl_zst|sqlite|copilot_chat|copilot_events,
path|line|db|message_id|request_index}`)
or a session id (exact, unambiguous prefix/suffix, or `agent=auto`) and reads
the **full original** records via the provider — preserving untruncated text,
thinking, tool inputs, and tool outputs when reading on demand.

`exporter.py` standardizes post-search extraction across CLI, REST, and MCP:

- **Selection**: `role`, `subagent`, `tools`, `ts_from`/`ts_to`, `grep` (with
  `±context` window merging), `around_message_id` (`±context`), canonical
  0-based `start`/`end` slice, `tail` (last N), `offset`/`limit`.
- **Projection (`parts`)**: presets (`dialogue`, `compact`, `standard`, `full`,
  `tools_only`, `all`) or composable part lists (`text`, `thinking`, `tools`,
  `tool_inputs`, `tool_outputs`, `tool_previews`, `raw`) with `+`/`-`
  modifiers, per-field caps, and optional reminder/boilerplate stripping.
- **Renderers**: `markdown` (YAML frontmatter + safe dynamic code fences +
  collapsible `<details>`), `text`, `json`, `jsonl`, `html` (self-contained
  single-file viewer), and `outline` (turn-indexed table of contents).

### 7. Interfaces

- `config.py` — layered configuration (`CLI > SESSIONDEX_* env > config.toml > defaults`),
  typed key schema, source/origin tracking, and comment-preserving atomic TOML single-key
  read/write/unset (`[web] enabled`, `[service] autostart`, etc.).
- `service.py` — cross-platform user-level login autostart (`systemd --user` / XDG autostart
  on Linux, `launchd` LaunchAgent on macOS, `HKCU\...\Run` / Startup folder on Windows) and
  idempotent `ensure_service()` for agent on-demand startup when autostart is disabled.
- `web/index.html` — zero-build, zero-CDN embedded single-page Web UI served at
  `/` when enabled (proxy-safe relative `./api/` paths, dark/light themes, 8-agent
  workspace/recent browsing, combinable FTS search with jump-to-match, turn outline,
  edit diff rendering, insights heatmap & keyword cloud, Settings modal, and direct multi-format export).
- `daemon.py` — cross-platform background server lifecycle (`server.json` state,
  `/api/health` readiness probe, stale PID cleanup, `serve --detach`, `stop`, `web`).
- `cli.py` (typer) — `scan` / `search` / `sessions` / `stats` / `show` / `export` /
  `models` / `status` / `agents` / `tools` / `serve` / `web` / `stop` / `service` / `config` / `mcp`.
- `api.py` (FastAPI) — REST + optional embedded Web UI + config/autostart management
  (`/api/config`, `/api/service/sync`) + optional background scan thread (dedicated SQLite
  connection per scan/read in WAL mode) + MCP streamable-HTTP mounted at `/mcp`; optional
  bearer-token auth and same-origin/loopback CSRF checks.
- `mcp_server.py` — one `MCPServer` (mcp 2.x; FastMCP for 1.x) exposing eight
  tools (`ensure_service`, `search_sessions`, `list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`); `get_session_messages`/`export_session` are hidden
  aliases of `read_session`. Agent-facing output is compact (one row per line,
  no structured-content duplicate) and self-explaining (per-term hits,
  automatic relaxation, index age) — see
  [audits/2026-12-27-agent-usage-audit.md](audits/2026-12-27-agent-usage-audit.md);
  stdio via `sessiondex mcp`.

## Failure modes & guarantees

- Partially written trailing JSONL lines (no `\n` yet) are skipped and
  picked up on the next scan — offsets only advance past complete lines.
- A provider error (corrupt file, unexpected schema) is contained: that
  source is skipped, the scan continues, errors are counted per agent.
- Deleted source files are cleaned up on `sessiondex scan --prune` (or
  `POST /api/scan?prune=true` / `refresh_index(prune=true)`); `scan --full
  --agent <name>` rebuilds only the targeted agent without wiping others.
- Concurrent access: SQLite runs in WAL mode; `serve` isolates scans and
  long session reads onto dedicated connections so concurrent queries never
  block or share an active transaction.
