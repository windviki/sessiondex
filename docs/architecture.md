# Architecture

```
                     ┌────────────────────────────────────────────┐
   agent storage     │                sessiondex                  │
 (read-only)         │                                            │
                     │  providers ──► scanner ──► index (SQLite)  │
 ~/.claude/...  ───► │    claude       │         sessions         │
 ~/.zcode/...   ───► │    zcode        │         messages         │
 ~/.kimi-code/… ───► │    kimi         │         messages_fts     │
 ~/.dsh/...     ───► │    dsh          │         sources          │
 ~/.qoder-cn/…  ───► │    qoder        │         archive_mounts   │
 ~/.local/...   ───► │    opencode     │                          │
 ~/.gemini/…    ───► │    antigravity  │                          │
 VS Code /      ───► │    copilot      │                          │
 ~/.copilot/…        │                 │                          │
 *.sdx mounts   ───► │    Archive      ▼                          │
 (hot / cold)        │    Provider  search ◄─── CLI / REST / MCP  │
                     │                 │                          │
                     │               reader ───► original / .sdx  │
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
database is never written. When an external SQLite `VACUUM` compacts an agent
database and renumbers rowids below the stored `msg_wm` / `part_wm`
watermarks, `SqliteProvider.scan_source()` detects `max_msg < msg_wm or
max_part < part_wm` and automatically self-heals by resetting both watermarks
to `0` so incremental scans never silently stall.

`ArchiveProvider` (`src/sessiondex/archive/provider.py`) implements the same
`Provider` contract over one or more `.sdx` archive mounts (configured under
`[archive]` / `[archive.mounts]`), addressing sources by mount-relative logical
URIs (`sdx://<mount_id>/<relpath>`). `provider_for_session()` and
`provider_for_locator()` in `provider/__init__.py` dispatch reads transparently
between live agent providers and `ArchiveProvider` based on `storage` /
`locator.kind == "sdx"`.

### 2. Scanner (`scanner.py`)

Per session: upsert session row, then per source file compare
`(size, mtime_ns)` (SQLite providers fold `-wal`/`-shm` into the
fingerprint):

- unchanged → skip
- grown & appendable → resume from stored byte offset (JSONL)
- else → delete that source's messages and reparse

Messages are upserted by stable `msg_key` (`<file>:<line>` for JSONL,
`<agent>:<message_id>` for SQLite, `sdx:<agent>:<session_id>:<seq>` for `.sdx`
archives), so re-emits replace rather than duplicate. Session stats (first/last
ts, count, fallback title from first user message) refresh after each touched
session.

Archive mounts are synced into `archive_mounts` on every scan (`scan(...,
archive_only=True)` scans archives without touching live stores). When live and
archived copies of the same `(agent, session_id)` coexist, live wins if it has
more messages or a newer `last_ts`, otherwise the archive copy wins so
subsequent source pruning produces zero index churn. Multiple `.sdx` copies of
the same session resolve deterministically by `(msg_count DESC, last_ts DESC,
archived_at DESC, bundle_bytes DESC)`.

Offline-safe pruning: `prune_missing_sources()` checks each archive mount's
identity sentinel (`.sessiondex-archive.json`) before pruning. Unmounted or
disconnected removable cold drives are marked `online = 0` in `archive_mounts`
and **never** pruned — their indexed rows remain searchable while offline.
Similarly, `scan --full --agent <name>` uses `delete_agent_online()` so
rebuilding an agent's online rows preserves offline cold archives.

### 3. Index (`index.py`)

SQLite schema (`SCHEMA_VERSION = 6`), adding an orthogonal `storage` dimension
(`live | archive`) so archived sessions keep their original `agent` identity
across all queries, stats, and exports:

- `sessions(agent, session_id UNIQUE, title, cwd, file_path, sources, subagent, parent_session_id, first_ts, last_ts, msg_count, models, input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd, large_cache_misses, large_cache_miss_tokens, storage, archive_mount, archive_relpath, archived_at, source_host, root_session_id, content_sha256)` — indexed on `(storage, last_ts)`, `(archive_mount)`, and `(agent, root_session_id)`.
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
- `sources(path PK, size, mtime_ns, state, storage, mount_id)` — scan
  watermarks (live filesystem paths or logical `sdx://<mount_id>/<relpath>`
  URIs).
- `archive_mounts(mount_id PK, label, root_path, removable, online, last_seen_ts)`
  — tracks configured primary and removable archive roots so drive-letter or
  path changes only update one mount row without invalidating message locators.
- Zero-orphan local rebind: `Index.rebind_session_to_archive()` updates an
  already-indexed live session and its `messages.{src, locator, msg_key}` in
  place when archived locally, keeping existing `messages.id` / FTS5 rowids
  intact with zero orphan postings.
- Optional thin-index caps for large cold archives (`[archive]
  index_tool_output_cap` / `store_excerpt_cap`) let a local PC index years of
  archived history compactly while relying on `<1 ms` `.sdx` frame reads for
  deep snippets.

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

Takes a locator (`{kind: jsonl|jsonl_zst|sqlite|copilot_chat|copilot_events|sdx,
path|line|db|message_id|request_index|mount_id|relpath|session_idx|frame|line_in_frame}`)
or a session id (exact, unambiguous prefix/suffix, or `agent=auto`) and reads
the **full original** records via `provider_for_session` /
`provider_for_locator` — preserving untruncated text, thinking, tool inputs,
and tool outputs for both live and archived sessions. For `kind="sdx"`,
`ArchiveProvider.read_context_text()` seeks straight to the target 1 MiB Zstd
frame via a 64 MiB LRU frame cache; if a cold mount is offline, snippet
regeneration degrades gracefully to `""`, while full reads raise
`ArchiveOfflineError` (mapped to HTTP `503` / actionable CLI & MCP hints).
When a session has been transferred and purged from a cloud host,
`reader.check_relocated_session()` inspects `ledger.jsonl` across configured
archive roots to surface the destination label and timestamp (HTTP `410`).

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

### 7. Lossless Archiving & Cloud-to-PC Lifecycle (`src/sessiondex/archive/`)

Built with zero extra third-party dependencies (`zipfile`, `tarfile`, `sqlite3`,
`hashlib`, plus existing `zstandard` and `orjson`), organized around immutable
per-root-session-tree **`.sdx` (`sdx/1`)** dual-layer bundles:

- **Outer container (`format.py`)**: uncompressed `ZIP_STORED` archive
  (`allowZip64=True`, UTF-8 flag, NFC POSIX paths, zero symlinks, Windows
  reserved-name protection) so `manifest.json` is readable in O(1), individual
  frames seek directly via `ZipFile.open()` + `seek()`, and already-compressed
  media avoid redundant CPU work.
- **Layer 1 — Canonical (`canonical/s/<idx>.jsonl.zst` + `<idx>.frames.json`)**:
  untruncated cross-agent message stream compressed in 1 MiB Zstd L6 frames
  with Zstd content checksums. All search, show, export, and Web UI reads touch
  only Layer 1.
- **Layer 2 — Raw preservation (`raw/manifest.json`, `transcripts.tar.zst`,
  `sidecars.tar.zst`, optional `native_db/*.db.zst`, zero-copy `media/*`)**:
  byte-exact original transcripts/SQLite row exports, sidecars (`steps/*/output.txt`,
  `artifacts/`, `exec/`, `file-history/`, `chatEditingSessions/`, `checkpoints/`),
  media, and per-entry SHA-256 checksums for auditing and on-demand native
  restoration (`archive restore`). Default opt-out flags exclude high-redundancy
  blobs (`include_antigravity_db = false`, `include_opencode_events = false`,
  `include_kimi_server_events = false`), while always excluding 100% redundant
  derivatives (`brain/.../logs/chunks/*`, `transcript.jsonl`).
- **Mounts & Audit Ledger (`mounts.py`)**: each archive root carries
  `.sessiondex-archive.json` (`sdx-mount/1`) and an append-only `ledger.jsonl`
  recording archive, purge, transfer, receive, and relocation events.
- **Collectors & Safe Source Purgers (`collectors/`)**: per-agent raw
  collectors and lock-guarded two-phase purgers (never touching source data
  until atomic `.sdx` write + independent SHA-256/frame verification succeeds,
  re-checking active locks/fingerprints before deletion, preserving ZCode
  `fork` sessions and shared caches, and running batched offline `VACUUM INTO`
  with integrity verification for SQLite agents). Non-session caches
  (`dsh/backups`, `dsh/cache/session-search`, `kimi/search-index`,
  `zcode/v2/repo-snapshot-quarantine`) are only surfaced in `archive plan` and
  reclaimed explicitly via `archive clean-caches`.
- **Cloud -> Local PC Receipt-Gated Lifecycle (`transfer.py`)**:
  1. `archive plan` / `archive run` atomically produces verified `.sdx` bundles
     (safe `--no-purge` default; optional two-phase `--purge-source` or
     deferred `archive purge-source` after `archive verify`).
  2. `archive pack-transfer` emits a SHA-256 batch manifest; `archive export-batch`
     optionally packs `.sdx` files into uncompressed ~2 GB `.tar` chunks for
     `rsync` / `rclone` / `filesctl` transfer.
  3. On the destination PC, `archive receive` verifies every bundle's SHA-256
     and inner manifest, installs bundles into the local archive root, indexes
     them locally, and emits a compact `*.receipt.json`.
  4. Back on the cloud host, `archive purge-cloud --receipt <path> --compact-index`
     re-verifies each bundle against the receipt before unlinking, appends a
     ~200 B relocation stub to `ledger.jsonl`, and runs `scan --full` to
     compact contentless FTS5 orphan space in `index.sqlite`.

### 8. Interfaces

- `config.py` — layered configuration (`CLI > SESSIONDEX_* env > config.toml > defaults`),
  typed key schema, source/origin tracking, and comment-preserving atomic TOML single-key
  read/write/unset (`[web] enabled`, `[service] autostart`, `[archive]` policy keys, and
  `[archive.mounts]` multi-mount entries).
- `service.py` — cross-platform user-level login autostart (`systemd --user` / XDG autostart
  on Linux, `launchd` LaunchAgent on macOS, `HKCU\...\Run` / Startup folder on Windows) and
  idempotent `ensure_service()` for agent on-demand startup when autostart is disabled.
- `web/index.html` — zero-build, zero-CDN embedded single-page Web UI served at
  `/` when enabled (proxy-safe relative `./api/` paths, dark/light themes, 8-agent
  workspace/recent browsing, `All` / `Live` / `Archived` storage filtering,
  `ARCHIVED` / `OFFLINE` badges, archive-safe CLI export/restore actions, graceful
  offline 503 & relocated 410 notices, archived artifacts/media preview drawer,
  combinable FTS search with jump-to-match, turn outline, edit diff rendering,
  insights heatmap & keyword cloud, Settings modal with live Archive Mounts table,
  and direct multi-format export).
- `daemon.py` — cross-platform background server lifecycle (`server.json` state,
  `/api/health` readiness probe, stale PID cleanup, `serve --detach`, `stop`, `web`).
- `cli.py` (typer) — `scan` (`--archive-only`) / `search` / `sessions` / `stats` /
  `show` / `export` / `models` / `status` / `agents` / `tools` (supporting `--storage
  all|live|archived`) / `archive` (`status`/`plan`/`run`/`verify`/`purge-source`/
  `pack-transfer`/`export-batch`/`receive`/`purge-cloud`/`dedup`/`restore`/`mounts`/
  `clean-caches`) / `serve` / `web` / `stop` / `service` / `config` / `mcp`.
- `api.py` (FastAPI) — REST + optional embedded Web UI + config/autostart management
  (`/api/config`, `/api/service/sync`) + archive inspection (`/api/archives`,
  `/api/sessions/{agent}/{id}/artifacts`, `/api/sessions/{agent}/{id}/artifacts/{key}`,
  `?storage=all|live|archived`, HTTP `503` offline & `410` relocated responses) +
  optional background scan thread (dedicated SQLite connection per scan/read in WAL mode)
  + MCP streamable-HTTP mounted at `/mcp`; optional bearer-token auth and
  same-origin/loopback CSRF checks.
- `mcp_server.py` — one `MCPServer` (mcp 2.x; FastMCP for 1.x) exposing eight
  tools (`ensure_service`, `search_sessions`, `list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`) with `storage` filtering and graceful offline/relocated hints in `read_session`; `get_session_messages`/`export_session` are hidden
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
- Deleted live source files are cleaned up on `sessiondex scan --prune` (or
  `POST /api/scan?prune=true` / `refresh_index(prune=true)`), while unmounted
  archive drives without their `.sessiondex-archive.json` sentinel are marked
  offline and never pruned; `scan --full --agent <name>` rebuilds only online
  rows for the targeted agent without wiping offline cold archives or other agents.
- Concurrent access: SQLite runs in WAL mode; `serve` isolates scans and
  long session reads onto dedicated connections so concurrent queries never
  block or share an active transaction.
