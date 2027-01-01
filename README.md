# sessiondex

[中文文档](README.zh-CN.md)

**A local full-text index & search service over your AI coding-agent session
histories** — Claude Code, ZCode, Kimi Code, dsh (DeepSeek), Qoder,
OpenCode, Antigravity (`agy`) and VS Code Copilot, all in one queryable index,
distributed as a **single native Go binary** with zero runtime dependencies.

```bash
# "find my zcode sessions from today that mention ch011"
sessiondex search "ch011" --agent zcode --from today
sessiondex sessions "ch011" --agent zcode --from today        # session-level
sessiondex models --cwd "/home/coder/writing/recabyss*"       # model breakdown
sessiondex show zcode <session_id> --around <msg_id>          # full original messages
sessiondex export zcode <prefix> -f outline                   # turn-by-turn TOC
sessiondex export zcode <prefix> -P dialogue -o /tmp/chat.md  # clean Markdown export
```

## Why

Every CLI agent keeps its own session transcripts on disk, in eight different
formats (JSONL, patch streams, event streams, zstd-compressed JSONL, SQLite…). When you want
to find *that conversation from last Tuesday*, the only options are grepping
hundreds of megabytes by hand or scrolling a picker UI. sessiondex builds a
**compact, incremental, CJK-aware full-text index** over all of them and
exposes it through a CLI, an embedded Web UI, a REST API and MCP tools that any
agent can call.

## Design principle: full-text search without storing your data

sessiondex is an **index layer, not a data lake**:

- The FTS5 index is **contentless with `contentless_delete=1`** (schema v7,
  powered by bundled **SQLite 3.55.0**): it keeps only the inverted index.
  Search covers **100 % of message text, reasoning and tool outputs**, yet
  nothing reconstructable is written to disk — and deletions, updates, and
  reparses remove stale postings cleanly with **zero orphan postings**.
- Stored rows hold only capped excerpts for display: text 2 KB, reasoning
  1 KB, tool name + 200-char input summary + 1 KB output preview. When a
  hit falls outside the stored excerpt, its snippet is regenerated from the
  agent's original storage via per-message locators.
- Tool outputs are indexed by default (`SESSIONDEX_TOOL_OUTPUT_CAP` per
  call, default 64 KB, `0` = unlimited).
- Real-world footprint: a ~4.3 GB history (157k messages) indexes to
  ~890 MB — ~20 % of the source, zero full-text copies. Caps tunable via
  `SESSIONDEX_TEXT_CAP` / `SESSIONDEX_REASONING_CAP`.
- Agent storage is opened **read-only** (SQLite in `mode=ro`; a snapshot-copy
  fallback recovers stale WALs without touching the original).

## Supported agents & formats

| agent | storage | format notes |
|---|---|---|
| claude | `~/.claude/projects/**.jsonl` | per-session JSONL + flat & nested workflow subagent transcripts + `ai-title`/`custom-title` |
| zcode | `~/.zcode/cli/db/db.sqlite` | `session`/`message`/`part` SQLite (same DB and schema in ZCode 3.15 and 3.16+; 3.16 keeps writing sessions there) |
| kimi | `~/.kimi-code/sessions/**/wire.jsonl` | event stream, per-agent wires (`state.json` `cwd`/`workDir`) |
| dsh | `~/.dsh/sessions/**/session.v4.jsonl.zstd` | zstd-compressed envelopes |
| qoder | `~/.qoder-cn/projects/**.jsonl` | Claude-style JSONL |
| opencode | `~/.local/share/opencode/opencode.db` | `session`/`message`/`part` SQLite |
| antigravity | `~/.gemini/antigravity-cli/brain/**/transcript_full.jsonl` + `~/.gemini/antigravity/brain/**/transcript_full.jsonl` | per-conversation step JSONL; `judge` subagents are conversations of their own |
| copilot | VS Code `User/{workspaceStorage/*/chatSessions,globalStorage/emptyWindowChatSessions,profiles/*}/*.{jsonl,json}` + `~/.copilot/session-state/*/events.jsonl` | patch-stream JSONL and complete JSON snapshots (requests → user message + assistant response items/tools); agent-host event JSONL |

All locations are overridable (`SESSIONDEX_<AGENT>_DIR`, …) — see
[docs/data-formats.md](docs/data-formats.md) for the reverse-engineered
schemas. Native macOS and Windows paths, portable VS Code, `CLAUDE_CONFIG_DIR`,
`XDG_DATA_HOME`, `OPENCODE_DB`, and `COPILOT_HOME` are supported; the Windows
index defaults to `%LOCALAPPDATA%\sessiondex\index.sqlite`. See the
[macOS guide](docs/macos.md) and the
[Windows installation and integration guide](docs/windows.md).

## Install & quick start

sessiondex is a single compiled Go binary (`CGO_ENABLED=1`, `-tags sqlite_fts5`)
with SQLite 3.55.0 (FTS5 + `contentless_delete=1`) and the Web UI compiled in —
no Python, no virtualenv, and no host SQLite version constraints.

**npm / npx (macOS, Linux & Windows — prebuilt native binaries via platform `optionalDependencies`, zero postinstall scripts):**

```bash
npm install -g @aixyzstudio/sessiondex
# or run on demand without global install:
npx @aixyzstudio/sessiondex version
```

**macOS / Linux (one-liner, installs to `~/.local/bin/sessiondex`):**

```bash
curl -fsSL https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.sh | bash
```

**macOS (Homebrew Cask):**

```bash
brew install --cask windviki/tap/sessiondex
```

**Windows PowerShell (one-liner, installs to `%LOCALAPPDATA%\sessiondex\bin\sessiondex.exe` and adds to User `PATH`):**

```powershell
irm https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.ps1 | iex
```

**Windows (Scoop):**

```powershell
scoop bucket add windviki https://github.com/windviki/scoop-bucket
scoop install sessiondex
```

**GitHub Releases prebuilt archives:** download `linux`, `darwin`, or `windows`
(`amd64` / `arm64`) archives + `checksums.txt` from
[GitHub Releases](https://github.com/windviki/sessiondex/releases). Each archive
also bundles `integrations/skills/` and `integrations/antigravity/plugin/`.

**Build from source** (requires Go 1.24+ and a C compiler for CGO SQLite):

```bash
git clone https://github.com/windviki/sessiondex && cd sessiondex
make build   # equivalent to: CGO_ENABLED=1 go build -tags sqlite_fts5 -o bin/sessiondex ./cmd/sessiondex
```

**Run your first scan and search:**

```bash
sessiondex scan       # incremental index of all discovered agents
sessiondex search "ch011" --agent zcode --from today
sessiondex web        # local Web UI + REST API + MCP at http://127.0.0.1:8765/
sessiondex serve -d   # or run detached in the background (`sessiondex stop` to stop)
```

> Upgrading from an earlier pre-1.0 Python index (`schema_version < 7`)?
> sessiondex automatically detects the legacy schema on first open, compacts and
> upgrades `index.sqlite` to schema v7 (`contentless_delete=1`), and repopulates
> cleanly on `sessiondex scan`. Existing `.sdx` (`sdx/1`) archives are 100 %
> compatible bit-for-bit.

### Local Web UI, git-style `config`, and cross-platform autostart service

`sessiondex web` / `sessiondex serve` hosts a zero-build, offline-ready
single-page Web UI (`//go:embed`) at `http://127.0.0.1:8765/` (compatible
with code-server `/proxy/<port>/` and responsive across desktop and mobile
portrait viewports) for fast human search, workspace/project browsing,
turn-outline navigation (slide-over drawers on mobile), diff-highlighted tool
inspection, activity heatmaps, ranking bar charts, keyword clouds, in-app
Settings (`,`, bottom-sheet modals on mobile), and one-click session export
across all 8 agents.

Configuration lives in a TOML file
(`~/.config/sessiondex/config.toml` on macOS/Linux, `%APPDATA%\sessiondex\config.toml` on
Windows; override with `SESSIONDEX_CONFIG` or `-f/--file`). Print or read/write individual
settings in `git config` style (or edit them from the Web UI **Settings** dialog):

```bash
sessiondex config                           # print full resolved config table & sources
sessiondex config --list --show-origin      # flat key=value list with default/file/env origin
sessiondex config web.enabled               # read a single setting (also: --get <key>)
sessiondex config server.port 9000          # write a single setting to config.toml
sessiondex config service.autostart false   # turn off OS login autostart & uninstall service
sessiondex config --unset server.port       # revert a setting back to default
sessiondex config --init [--no-web] [--no-autostart]
```

**Cross-platform login autostart & agent on-demand start:**
- OS login autostart (`systemd --user` / XDG autostart on Linux, `launchd` LaunchAgent on
  macOS, Registry `HKCU\...\Run` / Startup folder on Windows — all invoking
  `sessiondex serve --log-to-file` directly) is **enabled by default**
  (`service.autostart = true`) and registered automatically by `sessiondex config --init`,
  `sessiondex service install/enable`, or `sessiondex serve -d` / `web -d`.
- Turn autostart off anytime via `sessiondex config service.autostart false`,
  `sessiondex service disable`, `SESSIONDEX_AUTOSTART=0`, or the Web UI Settings panel.
- When autostart is disabled or the service is not running yet, agents and scripts can
  idempotently start it on demand via **`sessiondex service ensure`** (or MCP tool
  **`ensure_service`**) without re-enabling OS login autostart (only needed for the Web UI,
  HTTP API, or background auto-scanning — search and read tools work directly on the index):

```bash
sessiondex service status                   # inspect running server + OS autostart registration
sessiondex service ensure                   # idempotent: start background service if stopped
sessiondex service install / uninstall      # register or remove OS login autostart
sessiondex service enable / disable         # toggle service.autostart in config.toml + sync OS
sessiondex service start / stop / restart
```

Precedence: CLI flags > `SESSIONDEX_*` environment variables > `config.toml` > defaults.

See [docs/macos.md](docs/macos.md) and [docs/windows.md](docs/windows.md) for
platform-specific paths, shell tips, MCP and skill registration, and
verification.

## Search filters (combinable)

| filter | CLI | REST/MCP |
|---|---|---|
| keywords (CJK ok, AND) | positional `q` | `q` |
| field scope | `--in text,outputs` | `fields=text,outputs` |
| agent kind | `--agent zcode` (repeatable or csv) | `agent=zcode,claude` |
| role (filters) | `--role user\|assistant` | `role=user` |
| role (boosts, no filtering) | `--prefer user` | `prefer=user` |
| date / time | `--from -2h` / `--from today --to yesterday` | `date_from=today&date_to=-7d` |
| tool type | `--tool Bash,Read` | `tool=Bash,Read` |
| model (case-insensitive / glob) | `--model "GLM-5*"` | `model=GLM-5*,deepseek-flash` |
| working dir | `--cwd "/src/project*"` | `cwd=/src/project*` |
| session id (exact or prefix) | `--session <id-or-prefix>` | `session=<id>` (REST) / `session_id=<id>` (MCP) |
| subagent only / main only | `--subagent / --main-only` | `subagent=true/false` |
| storage tier | `--storage all\|live\|archived` | `storage=all\|live\|archived` |
| order | `--order bm25\|ts\|tokens\|misses\|cost` | `order=bm25\|ts` (search) / `+\|tokens\|misses\|cost` (sessions) |
| agent-friendly output & diagnostics | `--compact`, `--relaxed`, `--include-injected` | MCP defaults on (`verbose`, `strict`, `include_injected`); REST opt-in |

Date values accept `today`, `yesterday`, `-30m`, `-2h`, `-7d`, `-2w`,
`YYYY-MM-DD` and ISO datetimes, interpreted in your local timezone. Search
hits return snippets with `<mark>` highlights, the session id, and a locator
for reading the full original record.

## Standardized session export

After finding a session, export all or part of it directly — no ad-hoc dump
scripts or huge `include_raw=true` payloads needed:

```bash
# 1. Inspect a large session's turn map first
sessiondex export zcode <id-or-prefix> -f outline

# 2. Export only a specific turn slice with full tool inputs & outputs
sessiondex export zcode <id-or-prefix> --start 12 --end 20 -P full -o /tmp/turn.md

# 3. Clean user/assistant dialogue only (strips thinking, tools, and system reminders)
sessiondex export auto <id-or-prefix> -P dialogue --strip-reminders -o /tmp/dialogue.txt

# 4. Last 10 messages matching a pattern (+ 2 messages of context), as JSONL or HTML
sessiondex export claude <id> --grep "backoff" -c 2 -f jsonl
sessiondex export claude <id> --tail 10 -P standard,-thinking -o /tmp/review.html
```

- **Formats (`--format` / `-f`)**: `markdown` (`md`), `text` (`txt`), `json`,
  `jsonl`, `html` (self-contained viewer), `outline` (turn TOC), or `auto`
  (inferred from `-o` extension).
- **Content parts (`--parts` / `-P`)**: presets `dialogue` (text only),
  `compact` (text + tool summaries, default), `standard` (text + thinking +
  tools + output previews), `full` (text + thinking + tools + full inputs &
  full outputs), `tools_only`, `all`; or any comma-separated combination with
  `+`/`-` modifiers (`text,tool_outputs`, `standard,-thinking`).
- **Selection**: `--role`, `--subagent`/`--main-only`, `--tool`, `--grep` +
  `-c`, `--from`/`--to`, `--around` + `-c`, `--start`/`--end`, `--tail`,
  `--offset`/`--limit`, plus `--max-text` / `--max-thinking` /
  `--max-tool-output`, `--strip-reminders`, and `--no-usage`.
- **MCP**: call `read_session(..., output_path="/tmp/out.md")` to write
  directly to disk and receive a tiny JSON manifest instead of flooding the
  model context window. Inline renders over `max_inline_chars` are cut at a
  message/turn boundary and end with the `start=` index to continue from.

## Lossless Session Archiving & Cloud-to-PC Cold Backup

Most agents treat native "archiving" as a UI hide flag (0 bytes reclaimed).
`sessiondex archive` packs completed session trees from all 8 agents into
immutable, self-contained **`.sdx` (`sdx/1`)** dual-layer bundles (uncompressed
`ZIP_STORED` outer container + 1 MiB framed Zstd L6 canonical stream for `<1 ms`
random reads + SHA-256-verified raw transcripts, sidecars, and media). Archived
sessions keep their original `agent` identity under an orthogonal
`storage = live | archive` dimension, remain seamlessly searchable/exportable
across CLI, REST, MCP, and Web UI (including offline external drives), and
reclaim ~83–89 % of raw disk usage.

```bash
# 1. Preview eligible old session trees, skipped active locks, and non-session cache advisories
sessiondex archive plan --older-than 30d

# 2. Archive safely (defaults to --no-purge) and verify SHA-256 + frames independently
sessiondex archive run --older-than 30d
sessiondex archive verify --all
# Optional: purge verified sources (with interactive confirmation or --yes; compacts SQLite DBs)
sessiondex archive purge-source --batch <run_id>

# 3. Cloud -> Local PC receipt-gated cold migration
sessiondex archive pack-transfer --dest-label local-pc --out transfers/batch.manifest.json
sessiondex archive export-batch --manifest transfers/batch.manifest.json --out-dir /tmp/sdx-batch --split-gb 2
# Transfer via rsync / rclone / filesctl, then verify & index on the local PC:
sessiondex archive receive --manifest batch.manifest.json --source ~/Downloads/sdx-batch/ --receipt-out batch.receipt.json
# Back on the cloud host: unlink receipt-verified .sdx files, leave ledger relocation stubs & compact index.sqlite
sessiondex archive purge-cloud --receipt batch.receipt.json --compact-index

# 4. Multi-mount cold drives, search, cache cleanup, ledger & on-demand native restore
sessiondex archive mounts add cold_hdd /Volumes/ColdDrive/sessiondex-archive --removable
sessiondex archive mounts list
sessiondex search "ch011" --storage archived
sessiondex archive restore zcode <session_id>
sessiondex archive ledger --limit 30             # inspect archive/purge/delete/restore audit trail
sessiondex archive clean-caches --apply          # explicit cleanup of non-session caches reported in `plan`

# 5. Permanent session deletion (irreversible; red warning + blast-radius preview)
sessiondex delete <id-or-prefix> --dry-run       # preview live + archive blast radius safely
sessiondex delete claude <id-or-prefix>          # interactive red confirmation prompt
sessiondex delete --agent claude --older-than 60d --scope live --yes
```

Safe defaults (`[archive]` in `config.toml`): `include_antigravity_db = false`,
`include_opencode_events = false`, `include_kimi_server_events = false` (each
opt-in via config or CLI flag). Non-session caches are never silently deleted
during archiving. See the full specification and benchmark study in
[docs/proposals/2026-12-31-lossless-archive-design.md](docs/proposals/2026-12-31-lossless-archive-design.md).

## Interfaces

- **Web UI** — zero-dependency SPA compiled into the binary (`//go:embed`) and
  hosted at `http://127.0.0.1:8765/` by `sessiondex web` or `sessiondex serve`
  (opt-out via `[web] enabled = false` in `config.toml`, `SESSIONDEX_WEB=0`, or
  `--no-web`). Supports all 8 agents, workspace grouping, `All`/`Live`/`Archived`
  storage filtering, `ARCHIVED` & `OFFLINE` badges, full session lifecycle
  controls (one-click **Archive** with tree preview & optional verified
  source-purge, prominent red **Delete** with irreversible warning, dual-resident
  scope choice & mandatory confirmation checkbox, interactive archived **Verify**
  & **Restore**, multi-select **Batch Archive / Delete**, and **Storage &
  Maintenance** center for SQLite index compaction, non-session cache cleanup,
  archive dedup & audit ledger), archived raw artifacts/media preview drawer,
  graceful offline (503) & relocated (410) notices, combinable filters,
  jump-to-match highlighting, turn outline, edit diffs, raw record inspection,
  insights heatmap/keyword cloud, Settings modal (`,`) with live Archive Mounts
  table, and direct export.
- **CLI (Cobra)** — `version` / `scan` (`--archive-only`) / `search` / `sessions` / `stats` /
  `models` / `show` / `export` / `delete` (`--dry-run`, `--scope all|live|archive`,
  `--older-than`, `--yes`, `--compact-index`, prominent red warning) /
  `status` / `agents` / `tools` (with `--storage`) /
  `archive` (`status`/`plan`/`run`/`verify`/`purge-source`/`pack-transfer`/
  `export-batch`/`receive`/`purge-cloud`/`dedup`/`restore`/`mounts`/`clean-caches`/`ledger`) /
  `serve` (`--detach`, `--web/--no-web`) / `web` / `stop` /
  `service` (`status`/`ensure`/`start`/`stop`/`restart`/`install`/`uninstall`/`enable`/`disable`/`sync`) /
  `config` (`--list`, `--show-origin`, `<key>`, `<key> <value>`, `--unset`, `--init`, `--raw`, `--path`, `--json`) / `mcp`
  (all list/search commands take `--json`; `show`/`export`/`stats`/`delete` accept unambiguous
  session-id prefixes and `auto` agent resolution; `sessions`/`models`/`stats`/`export`
  include token, fresh-input, cache-hit, large-cache-miss, subagent-breakdown, and native-cost telemetry).
- **REST API** — native Go `net/http` server on `127.0.0.1:8765` (bind/token
  configurable). Endpoints: `/api/search`, `/api/sessions`,
  `/api/archives`, `/api/sessions/{agent}/{id}/{stats,messages,outline,export,artifacts,archive-plan,archive,delete-plan,delete,verify,restore-plan,restore}`
  (plus `DELETE /api/sessions/{agent}/{id}`), `/api/sessions/batch/{archive-plan,archive,delete-plan,delete}`,
  `/api/maintenance/{caches,caches/clean,dedup,ledger,compact-index}`,
  `/api/workspaces`, `/api/insights`, `/api/agents`, `/api/tools`, `/api/models`,
  `/api/config` (`GET`/`PUT`), `/api/service/sync`, `/api/scan`, `/api/health`,
  `/api/messages/read` (with `?storage=all|live|archived` and HTTP `503` offline /
  `410` relocated responses). Details in [docs/api.md](docs/api.md).
- **MCP server** — built on the official Go MCP SDK (`modelcontextprotocol/go-sdk`),
  supporting stdio (`sessiondex mcp`) and Streamable HTTP (`/mcp` while
  serving). Tools: `ensure_service`, `search_sessions`, `list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`. Search returns compact rows (one per line)
  with per-term `term_hits`, automatic relaxation and the index age on a
  zero; `read_session` merges the former `get_session_messages`/`export_session`
  (both still callable), resolves ids without `agent`, rescans once on an
  unknown id, strips harness-injected text and omits telemetry unless asked;
  `refresh_index` delegates to the running service and returns within seconds.
  Registration snippets for all eight agents live in
  [integrations/mcp.md](integrations/mcp.md); the data behind this surface is in
  [docs/audits/2026-12-27-agent-usage-audit.md](docs/audits/2026-12-27-agent-usage-audit.md).
- **Agent skill & plugins** — a natural-language → parameter mapping guide
  ([integrations/skills/search-sessions/SKILL.md](integrations/skills/search-sessions/SKILL.md))
  installable into every agent's skill directory (zcode, claude, kimi,
  opencode, dsh, qoder, antigravity, copilot — matrix in
  [integrations/skills.md](integrations/skills.md)), plus a native Antigravity
  (`agy`) plugin bundle in
  [integrations/antigravity/plugin](integrations/antigravity/README.md).

## How the index works

- **Tokenizer** — ASCII words are lowercased and indexed as tokens; CJK runs
  are indexed as character bigrams, so queries like `启动` or `ch011 模块`
  behave like substring search. Index-time and query-time tokenization are
  identical (FTS5 `unicode61` over pre-tokenized NFC streams).
- **Contentless FTS with `contentless_delete=1`** — bundled SQLite 3.55.0
  indexes complete text, reasoning and tool outputs without storing document
  copies, while cleanly deleting postings on updates, reparses, deletes, and
  `--prune` (zero orphan postings). Ranking uses `bm25()` with column weights
  (text > tool calls > reasoning > tool outputs).
- **Concurrent incremental scanning** — multi-core parse workers feed a single
  serialized WAL writer (while a concurrent read-only WAL pool serves queries in
  parallel). JSONL sources resume from the last byte offset (size + mtime
  watermarks); zstd sources reparse whole (small) files on change; SQLite
  sources use rowid watermarks on `message`/`part` so new or edited messages are
  re-upserted by stable message id. `--full` rebuilds from scratch and compacts
  freed pages on disk via `VACUUM` + WAL checkpointing.
- **No daemon required** — every command opens the SQLite index directly; a
  background rescan goroutine is optional in `serve` mode.

More depth in [docs/architecture.md](docs/architecture.md).

## Development

Requires Go **1.24+** and a C compiler (`gcc` / `clang`) for CGO SQLite
(`github.com/mattn/go-sqlite3`). The `Makefile` automatically exports
`CGO_ENABLED=1` and `GOFLAGS=-tags=sqlite_fts5`:

```bash
make build       # compile bin/sessiondex
make test        # run full Go test suite (synthetic fixtures for all 8 formats)
make test-race   # run with -race detector
make vet
```

The test suite builds miniature synthetic session stores for every agent format
— no real session data is ever needed or committed.

## License

MIT — see [LICENSE](LICENSE).
