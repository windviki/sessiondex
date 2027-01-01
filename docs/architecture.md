# Architecture

sessiondex v1.0.0 is a **single native compiled Go binary** (`CGO_ENABLED=1`,
`-tags sqlite_fts5`) bundling **SQLite 3.55.0** (via `github.com/mattn/go-sqlite3`),
an embedded single-file Web UI (`//go:embed`), a standard-library `net/http`
REST server, the official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`),
and a Cobra CLI — with zero external runtime dependencies.

```
                     ┌──────────────────────────────────────────────────────┐
   agent storage     │                sessiondex (Go binary)                │
 (read-only)         │                                                      │
                     │  internal/provider ──► internal/scanner ──► internal/index
 ~/.claude/...  ───► │    claude              (multi-core parse     (SQLite 3.55 WAL:
 ~/.zcode/...   ───► │    zcode                workers -> single     sessions,
 ~/.kimi-code/… ───► │    kimi                 writer WAL pool)      messages,
 ~/.dsh/...     ───► │    dsh                       │                messages_fts v7,
 ~/.qoder-cn/…  ───► │    qoder                     │                message_tools,
 ~/.local/...   ───► │    opencode                  │                sources,
 ~/.gemini/…    ───► │    antigravity               │                archive_mounts)
 VS Code /      ───► │    copilot                   │                       │
 ~/.copilot/…        │                              ▼                       ▼
 *.sdx mounts   ───► │  internal/archive      internal/search ◄─── cmd/sessiondex
 (hot / cold)        │    ArchiveProvider           │               ├── internal/cli (Cobra)
                     │    collectors (8)            │               ├── internal/api (net/http)
                     │                              ▼               ├── internal/web (go:embed)
                     │                       internal/reader        └── internal/mcpserver
                     │                       internal/exporter          (stdio + /mcp HTTP)
                     │                              │
                     │                              └──► original storage / .sdx bundles
                     └──────────────────────────────────────────────────────┘
```

## Package Layout

```
cmd/sessiondex/            # Single-binary entrypoint wiring CLI, HTTP API & archive collectors
internal/
  model/                   # Domain structs (SessionMeta, MessageRecord, ToolCall, UsageStats, Locator, ArchiveMount), errors, caps, build version
  tokenize/                # Unicode NFC normalization, ASCII words, CJK bigrams, FTS5 query builders
  config/                  # Layered config (CLI > env > config.toml > defaults) & comment-preserving atomic TOML editor
  index/                   # SQLite 3.55.0 schema v7 (contentless_delete=1), WAL single-writer + concurrent read pool, analytics
  provider/                # 8 live read-only agent adapters + WAL snapshot recovery
  scanner/                 # Multi-core concurrent parse workers, incremental watermarks, archive mount sync & offline-safe pruning
  search/                  # FTS5 bm25() message/session search, SQL filters, snippet builder, workspaces & insights
  reader/                  # Transparent live + .sdx full-record reading, context_text snippet regeneration, offline/relocated checks
  exporter/                # Post-search selection, composable parts projection, reminder stripping, 6 renderers
  archive/                 # Bit-for-bit sdx/1 dual-layer container, ArchiveProvider (64 MiB LRU frame cache), mounts, ledger, transfer & dedup
    collectors/            # Pluggable 8-agent AgentArchiver registry, cross-platform lock/FD guards, VACUUM INTO compaction, lifecycle orchestration
  daemon/                  # Detached server process lifecycle, server.json state, proxy-free /api/health probes
  service/                 # Cross-platform login autostart (systemd/XDG, launchd, HKCU Run/Startup) & idempotent EnsureService
  mcpserver/               # Official modelcontextprotocol/go-sdk server (stdio + Streamable HTTP /mcp)
  api/                     # Stdlib Go net/http REST API, embedded Web UI hosting, periodic background scan goroutine, token/CSRF middleware
  web/                     # //go:embed index.html zero-build, zero-CDN single-page Web UI
  cli/                     # Cobra CLI command tree (scan, search, sessions, show, export, stats, delete, archive, serve, web, service, config, mcp, ...)
```

## Layers

### 1. Core Model & Tokenizer (`internal/model/`, `internal/tokenize/`)

`internal/model` defines the canonical cross-agent types (`SessionMeta`,
`MessageRecord`, `ToolCall`, `UsageStats`, `ArchiveMount`, kind-aware `Locator`s
for `jsonl`, `jsonl_zst`, `sqlite`, `copilot_chat`, `copilot_events`, and `sdx`,
and typed archive error sentinels) plus environment-configurable truncation caps
(`SESSIONDEX_TEXT_CAP`, `SESSIONDEX_REASONING_CAP`, `SESSIONDEX_TOOL_OUTPUT_CAP`,
etc.) and build metadata (`Version`, `Commit`, `Date`) injected via `-ldflags`.

`internal/tokenize` normalizes non-ASCII input to Unicode NFC first (so macOS
NFD filenames, Hangul Jamo, and decomposed kana match NFC queries). ASCII runs
become lowercase word tokens; CJK runs (Han, kana, hangul, fullwidth) emit all
consecutive bigrams (1-char runs stay single tokens). The exact same function
runs at index time (space-joined stream into FTS5) and query time (each run
becomes an FTS phrase, runs ANDed). Result: CJK substring semantics,
`ch011`-style ASCII tokens, and mixed queries all work with one
`tokenize='unicode61'` virtual table.

### 2. Providers (`internal/provider/`)

One adapter per agent implementing the `Provider` interface:

- `Discover()` — enumerate `SessionMeta` (session id, cwd, timestamps, and
  the list of *source files* feeding the session).
- `ScanSource(path, session, state, emit)` — (re)index one source file.
  `state` is the persisted watermark; JSONL providers resume from a byte
  offset, SQLite providers from rowid watermarks on `message` + `part`.
  Antigravity resumes from the last planner response whose tool outputs
  were still arriving.
- `IterMessages(session, includeRaw)` — replay the whole session in
  normalized form (used by the reader; optionally includes raw records).
- `ReadRaw(locator)` — read one full original record.

Every provider normalizes to `MessageRecord` with full tool outputs (up to the
per-call cap) attached back to the assistant message that issued the call —
Claude/Qoder buffer the file to match `tool_result` blocks to `tool_use`;
Kimi/dsh keep a `toolCallId → call` map over their buffered event streams;
SQLite parts carry `state.output` inline; Antigravity holds planner responses
until following `GENERIC` lines pair with their `tool_calls`; Kimi's step
protocol similarly waits for `step.end`.

Two shared bases avoid duplication: `claude_style.go` (Claude + Qoder) and
`sqlite_provider.go` (ZCode + OpenCode, sharing the `session`/`message`/`part`
schema). `kimi.go` handles both legacy message events and step-grouped assistant
messages; `dsh.go` streams multi-frame zstd via `github.com/klauspost/compress/zstd`
with a bounded LRU cache of decompressed lines; `copilot.go` replays VS Code
`chatSessions` patch streams / JSON snapshots alongside
`~/.copilot/session-state` event logs.

SQLite databases are opened `mode=ro` with a `sqlite_master` + `message` sanity
probe; on corruption/stale WAL errors, a snapshot of db + wal is copied into the
cache dir and recovered there so the original database is never written. When an
external SQLite `VACUUM` compacts an agent database and renumbers rowids below
stored `msg_wm` / `part_wm` watermarks, `SqliteProvider` detects
`max_msg < msg_wm || max_part < part_wm` and automatically self-heals by
resetting both watermarks to `0`.

`archive.ArchiveProvider` (`internal/archive/provider.go`) implements the same
`Provider` contract over one or more `.sdx` archive mounts (`[archive]` /
`[archive.mounts]`), addressing sources by logical mount-relative URIs
(`sdx://<mount_id>/<relpath>`). `reader.ProviderForSession()` and
`reader.ProviderForLocator()` dispatch reads transparently between live
providers and `ArchiveProvider` based on `storage` / `locator.Kind == "sdx"`.

### 3. Concurrent Scanner (`internal/scanner/`)

The scanner uses a **multi-core concurrent parse worker pool** (auto-sized up to
4 workers via `runtime.NumCPU()`, configurable via `ScanOptions.Concurrency`)
that parses agent sources in parallel and streams batches into the index's
single-writer WAL transaction pipeline:

- Per session: upsert session row, then per source file compare `(size, mtime_ns)`
  (SQLite providers fold `-wal`/`-shm` into the fingerprint):
  - unchanged → skip
  - grown & appendable → resume from stored byte offset (JSONL)
  - else → delete that source's messages (and FTS postings) and reparse
- Messages are upserted by stable `msg_key` (`<file>:<line>` for JSONL,
  `<agent>:<message_id>` for SQLite, `sdx:<agent>:<session_id>:<seq>` for `.sdx`
  archives), so re-emits replace cleanly without duplicates or orphan postings.
- Session stats (first/last ts, count, fallback title from first user message,
  token/cost rollups) refresh after each touched session.

Archive mounts are synced into `archive_mounts` on every scan (`ArchiveOnly:
true` / `scan --archive-only` scans archives without touching live stores). When
live and archived copies of the same `(agent, session_id)` coexist, live wins if
it has more messages or a newer `last_ts`; otherwise the archive copy wins so
subsequent source pruning produces zero index churn. Multiple `.sdx` copies
resolve deterministically by `(msg_count DESC, last_ts DESC, archived_at DESC,
bundle_bytes DESC)`.

Offline-safe pruning: `PruneMissingSources()` checks each archive mount's
identity sentinel (`.sessiondex-archive.json`) before pruning. Disconnected
removable cold drives are marked `online = 0` in `archive_mounts` and **never**
pruned — their indexed rows remain searchable while offline. Similarly,
`scan --full --agent <name>` uses `DeleteAgentOnline()` so rebuilding an agent's
online rows preserves offline cold archives.

### 4. Index (`internal/index/`)

Powered by bundled **SQLite 3.55.0** (`github.com/mattn/go-sqlite3`, CGO,
`-tags sqlite_fts5`) using **Schema v7** (`SchemaVersion = 7`):

- **Concurrency architecture**: WAL mode (`journal_mode=WAL`,
  `synchronous=NORMAL`, `busy_timeout=5000`, `temp_store=MEMORY`) with a
  **single serialized writer** (`writeDB`, `MaxOpenConns=1`) and a **concurrent
  read-only WAL pool** (`readDB`, `MaxOpenConns=4`, `query_only=1`), coordinated
  by `rwmu` + `wmu` so concurrent HTTP/MCP/search queries run in parallel while
  `Compact`, `Rebuild`, and `Close` drain cleanly with zero races.
- **Tables**:
  - `sessions(agent, session_id UNIQUE, title, cwd, file_path, sources, subagent, parent_session_id, first_ts, last_ts, msg_count, models, input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd, large_cache_misses, large_cache_miss_tokens, storage, archive_mount, archive_relpath, archived_at, source_host, root_session_id, content_sha256)` — indexed on `(storage, last_ts)`, `(archive_mount)`, and `(agent, root_session_id)`.
  - `messages(id AUTOINCREMENT, agent, session_rowid, src, msg_key UNIQUE, role, ts_ms, subagent, subagent_id, tools, locator, model, input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd, snippet, text, reasoning)`
  - `message_tools(message_id, agent, tool_name, tool_lower)` — auxiliary lookup
    table indexed on `(tool_lower, message_id)` and `(agent, tool_name)` so
    `tools` listing and `--tool` filters run in milliseconds.
  - `messages_fts` — **contentless FTS5 with `contentless_delete=1`**:
    ```sql
    CREATE VIRTUAL TABLE messages_fts USING fts5(
      text, reasoning, tools, outputs,
      content='',
      contentless_delete=1,
      tokenize='unicode61'
    );
    ```
    Contentless means only the inverted index is stored (100 % search coverage
    across text, reasoning, tool inputs, and tool outputs with zero
    reconstructable copies on disk). Enabling SQLite 3.55's
    **`contentless_delete=1`** means message replacements, source reparses,
    session deletions, agent deletions, and `--prune` cleanly execute
    `DELETE FROM messages_fts WHERE rowid ...` with **zero orphan postings**!
  - `sources(path PK, agent, session_key, size, mtime_ns, state, storage, mount_id)`
    — scan watermarks (live filesystem paths or logical `sdx://<mount_id>/<relpath>` URIs).
  - `archive_mounts(mount_id PK, label, root_path, removable, online, last_seen_ts)`
    — tracks configured primary and removable archive roots so drive-letter or
    mount-point changes update one row without invalidating message locators.
- **Zero-orphan local rebind**: `Index.RebindSessionToArchive()` updates an
  already-indexed live session and its `messages.{src, locator, msg_key}` in
  place when archived locally, keeping existing `messages.id` / `messages_fts`
  rowids intact without any FTS re-indexing.
- **Thin-index caps**: optional `[archive] index_tool_output_cap` and
  `store_excerpt_cap` let a local PC index years of cold archives compactly
  while relying on `<1 ms` `.sdx` frame reads for deep snippets.
- **Migration & compaction**: opening an older index (`schema_version < 7`,
  such as a legacy v6 index) automatically drops tables, runs `VACUUM` +
  `PRAGMA wal_checkpoint(TRUNCATE)`, recreates v7, and flags `RebuiltOnOpen() =
  true` so the next scan repopulates cleanly. `Compact()` / `scan --full`
  similarly reclaims freed SQLite pages back to the OS.

What is stored vs. indexed:

- Stored (capped excerpts, for display/snippets): `text` 2 KB, `reasoning` 1 KB,
  tool name + 200-char input summary + 1 KB output preview.
- Indexed (complete): message text, reasoning, tool inputs *and* tool outputs
  (`SESSIONDEX_TOOL_OUTPUT_CAP` per call, default 64 KB, `0` = unlimited).
- Snippets for hits outside the stored excerpts are regenerated from the
  original storage via locators.

### 5. Search (`internal/search/`)

Message-level queries execute `messages_fts MATCH ?` joined to `messages` +
`sessions` with SQL filters (`agent`, `role`, `ts` range, `tool` via
`message_tools`, `model` case-insensitive or glob, `cwd` GLOB, `session`,
`subagent`, `storage`, FTS column `fields`), ordered by
`bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)` (text > tool calls > reasoning > tool
outputs) or `ts_ms`. Session-level search aggregates directly in SQL for
filter-only queries (exact counts across the whole index), and aggregates
lightweight FTS hits (up to 5000 messages) when `q` is set — hydrating
`best_snippet` only for the returned page.

Snippets are built with `<mark>` highlights through a fallback chain: stored
text → stored reasoning (`[thinking] …`) → stored tool previews (`[tools] …`) →
**regenerated from the original storage** (`[source] …`) via
`reader.ContextText`, which walks the raw record (and following JSONL records
where tool outputs live) so hits deep inside long messages or tool outputs still
get a highlighted snippet.

### 6. Reader & Exporter (`internal/reader/`, `internal/exporter/`)

`internal/reader` takes a locator or a session id (exact, unambiguous
prefix/suffix ≥ 8 chars, or `agent=auto`) and reads the **full original** records
via `ProviderForSession` / `ProviderForLocator` — preserving untruncated text,
thinking, tool inputs, and tool outputs for both live and archived sessions. For
`kind="sdx"`, `ArchiveProvider` seeks straight to the target 1 MiB Zstd frame via
a 64 MiB LRU frame cache; if a cold mount is offline, snippet regeneration
degrades gracefully to `""`, while full reads return `model.ErrArchiveOffline`
(mapped to HTTP `503` / actionable CLI & MCP hints). When a session was
transferred and purged from a cloud host, `CheckRelocatedSession()` inspects
`ledger.jsonl` across configured archive roots to surface the destination label
and timestamp (HTTP `410`).

`internal/exporter` standardizes post-search extraction across CLI, REST, and
MCP:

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

### 7. Lossless Archiving & Cloud-to-PC Lifecycle (`internal/archive/`, `internal/archive/collectors/`)

Implemented with Go stdlib (`archive/zip`, `archive/tar`, `crypto/sha256`,
`database/sql`) plus `github.com/klauspost/compress/zstd`, maintaining
**bit-for-bit protocol compatibility with the `sdx/1` bundle format** so bundles
created by any sessiondex host or version remain freely portable:

- **Outer container (`internal/archive/format.go`)**: uncompressed `ZIP_STORED`
  archive (Zip64, UTF-8 flag, NFC POSIX paths, zero symlinks, Windows
  reserved-name protection) so `manifest.json` is readable in O(1), individual
  frames seek directly, and already-compressed media avoid redundant CPU work.
- **Layer 1 — Canonical (`canonical/s/<idx>.jsonl.zst` + `<idx>.frames.json`)**:
  untruncated cross-agent message stream compressed in 1 MiB Zstd L6 frames with
  Zstd content checksums. All search, show, export, and Web UI reads touch only
  Layer 1.
- **Layer 2 — Raw preservation (`raw/manifest.json`, `transcripts.tar.zst`,
  `sidecars.tar.zst`, optional `native_db/*.db.zst`, zero-copy `media/*`)**:
  byte-exact original transcripts/SQLite row exports, sidecars, media, and
  per-entry SHA-256 checksums for auditing and on-demand native restoration
  (`archive restore`). Default opt-out flags exclude high-redundancy blobs
  (`include_antigravity_db = false`, `include_opencode_events = false`,
  `include_kimi_server_events = false`), while always excluding 100% redundant
  derivatives (`brain/.../logs/chunks/*`, `transcript.jsonl`).
- **Mounts & Audit Ledger (`internal/archive/mounts.go`)**: each archive root
  carries `.sessiondex-archive.json` (`sdx-mount/1`) and an append-only
  `ledger.jsonl` recording archive, purge, delete, transfer, receive, restore,
  and relocation events.
- **Collectors & Safe Source Purgers (`internal/archive/collectors/`)**:
  pluggable `AgentArchiver` registry covering all 8 agents (`jsonl_agents.go`
  for Claude/Qoder/Kimi/dsh, `sqlite_agents.go` for ZCode/OpenCode,
  `ide_agents.go` for Antigravity/Copilot), cross-platform lock/open-FD guards
  (`locks_unix.go`, `locks_windows.go`), batched offline `VACUUM INTO` +
  `integrity_check` compaction (`sqlite_helpers.go`), and unified lifecycle
  orchestration (`lifecycle.go` for archive, purge, delete, restore, and
  explicit non-session cache cleanup).
- **Cloud → Local PC Receipt-Gated Lifecycle (`internal/archive/transfer.go`,
  `bundle_transfer.go`)**:
  1. `archive plan` / `archive run` atomically produces verified `.sdx` bundles
     (safe `--no-purge` default; optional two-phase `--purge-source` or deferred
     `archive purge-source` after `archive verify`).
  2. `archive pack-transfer` emits a SHA-256 batch manifest; `archive export-batch`
     optionally packs `.sdx` files into uncompressed ~2 GB `.tar` chunks for
     `rsync` / `rclone` / `filesctl` transfer.
  3. On the destination PC, `archive receive` verifies every bundle's SHA-256
     and inner manifest, installs bundles into the local archive root, indexes
     them locally, and emits a compact `*.receipt.json`.
  4. Back on the cloud host, `archive purge-cloud --receipt <path> --compact-index`
     re-verifies each bundle against the receipt before unlinking, appends a
     ~200 B relocation stub to `ledger.jsonl`, and compacts `index.sqlite` on
     disk.

### 8. Interfaces

- **`internal/config/`** — layered configuration (`CLI > SESSIONDEX_* env >
  config.toml > defaults`), typed key schema, source/origin tracking, and
  comment-preserving atomic TOML single-key read/write/unset (parsed via
  `github.com/pelletier/go-toml/v2`).
- **`internal/service/`** — cross-platform user-level login autostart
  (`systemd --user` / XDG autostart on Linux, `launchd` LaunchAgent on macOS,
  `HKCU\...\Run` / Startup folder on Windows) invoking the compiled binary
  directly (`<exe> serve --log-to-file`), plus idempotent `EnsureService` for
  on-demand startup when autostart is disabled.
- **`internal/daemon/`** — cross-platform background server lifecycle
  (`server.json` state, proxy-bypassing `/api/health` readiness probe, stale PID
  cleanup, Unix `Setsid` and Windows `CREATE_NO_WINDOW | DETACHED_PROCESS`
  detachment).
- **`internal/web/`** — zero-build, zero-CDN single-page Web UI
  (`internal/web/index.html`) compiled directly into the binary via
  `//go:embed` and served at `/` when enabled (proxy-safe relative `./api/`
  paths, dark/light themes, 8-agent workspace/recent browsing, `All` / `Live` /
  `Archived` filtering, `ARCHIVED` / `OFFLINE` badges, archive/delete/verify/
  restore/batch lifecycle modals, Storage & Maintenance center, archived
  artifacts/media preview drawer, graceful offline 503 & relocated 410 notices,
  combinable FTS search with jump-to-match, turn outline, edit diff rendering,
  insights heatmap & keyword cloud, Settings modal with live Archive Mounts
  table, and direct multi-format export).
- **`internal/cli/`** — Cobra (`github.com/spf13/cobra`) CLI exposing `version`,
  `scan`, `search`, `sessions`, `stats`, `show`, `export`, `delete`, `models`,
  `status`, `agents`, `tools`, `archive` (14 subcommands), `serve`, `web`,
  `stop`, `service` (10 subcommands), `config`, and `mcp`.
- **`internal/api/`** — Go 1.22+ standard-library `net/http` (`ServeMux`
  method + wildcard routing) with zero third-party web framework: hosts REST
  endpoints under `/api/*`, optional embedded Web UI at `/`, periodic background
  scan goroutine, mounted Streamable HTTP MCP at `/mcp`, optional constant-time
  bearer-token auth, and same-origin/loopback CSRF checks on mutating routes.
- **`internal/mcpserver/`** — official Go MCP SDK
  (`github.com/modelcontextprotocol/go-sdk/mcp`) exposing eight tools
  (`ensure_service`, `search_sessions`, `list_sessions`, `read_session`,
  `list_agents`, `list_tools`, `list_models`, `refresh_index`) plus receiving
  middleware routing hidden legacy aliases (`get_session_messages`,
  `export_session`) to `read_session` without advertising them in `tools/list`.
  Supports both stdio (`StdioTransport` via `sessiondex mcp`) and Streamable
  HTTP (`StreamableHTTPHandler` at `/mcp`). Agent-facing output is compact (one
  row per line) and self-explaining (per-term hits, automatic relaxation, index
  age) — see [audits/2026-12-27-agent-usage-audit.md](audits/2026-12-27-agent-usage-audit.md).
- **`cmd/sessiondex/`** — minimal binary entrypoint wiring `cli.DefaultServeFunc`
  to `api.ListenAndServe` and registering all 8 archive collectors.

## Failure modes & guarantees

- Partially written trailing JSONL lines (no `\n` yet) are skipped and
  picked up on the next scan — offsets only advance past complete lines.
- A provider error (corrupt file, unexpected schema) is contained: that
  source is skipped, the scan continues, errors are counted per agent.
- Deleted live source files are cleaned up on `sessiondex scan --prune` (or
  `POST /api/scan?prune=true` / `refresh_index(prune=true)`), removing both
  `messages` rows and their FTS5 postings cleanly (`contentless_delete=1`),
  while unmounted archive drives without `.sessiondex-archive.json` are marked
  offline and never pruned; `scan --full --agent <name>` rebuilds only online
  rows for the targeted agent without wiping offline cold archives or other
  agents.
- Concurrent access: SQLite runs in WAL mode with a single serialized writer
  (`MaxOpenConns=1`) and a concurrent read-only WAL pool (`MaxOpenConns=4`,
  `query_only=1`), so HTTP/MCP/CLI reads run concurrently without blocking or
  sharing a write transaction.
