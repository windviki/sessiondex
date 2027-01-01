# REST API reference

Base URL: `http://127.0.0.1:8765` (override via `config.toml`, `SESSIONDEX_HOST` /
`SESSIONDEX_PORT`, or `sessiondex serve --host/--port`). Live OpenAPI docs at
`/docs` and `/redoc`. When `[web] enabled = true` (default), the embedded
single-page Web UI is served at `/`; disable with `[web] enabled = false` in
`config.toml`, `SESSIONDEX_WEB=0`, or `sessiondex serve --no-web`.

If `SESSIONDEX_TOKEN` (or `[server] token`) is set, every API/MCP endpoint
except `/api/health` requires `Authorization: Bearer <token>` (also accepts
`X-Sessiondex-Token` or `?token=`). Mutating `POST` endpoints also enforce
same-origin / loopback `Origin` checks against browser CSRF.

Common parameter conventions:

- `agent` / `tool` / `model` / `fields` accept comma-separated lists (`agent=zcode,claude`, `tool=Edit,Write`).
- `storage` filters by storage tier: `all` (default — live + archived), `live`
  (active agent stores only), or `archived` (also accepts `archive` — `.sdx`
  archive bundles only). Supported across `/api/search`, `/api/sessions`,
  `/api/workspaces`, `/api/models`, `/api/agents`, `/api/tools`, and
  `/api/insights`.
- Date parameters accept `today`, `yesterday`, `-30m`, `-2h`, `-7d`, `-2w`, `YYYY-MM-DD`,
  or ISO datetimes, in local time. `date_from` is inclusive from 00:00,
  `date_to` inclusive to 23:59:59.999 of that day.
- `cwd` is a glob against the session working directory (`/src/proj*`);
  without wildcards it is treated as a prefix.
- `model` is matched case-insensitively and supports `*`/`?` globs (`GLM-5*`).
- `{agent}/{session_id}` endpoints accept unambiguous session-id prefixes
  (or suffixes ≥ 8 chars), and `agent=auto` resolves across all agents when unique.
- Session objects returned by `/api/sessions`, `/api/search`, and
  `/api/sessions/{agent}/{session_id}/messages` include archive metadata:
  `storage` (`"live"` | `"archive"`), `archived_at` (epoch ms int, `0` when
  live), `source_host` (string), `archive_mount` (mount ID string), and
  `archive_online` (bool, `true` for live sessions and online archive mounts).
- Invalid dates / formats / parts / storage values / ambiguous prefixes return `422` with a message.

### Offline & Relocated Archive Errors

On session-reading endpoints (`/api/sessions/{agent}/{session_id}/messages`,
`/export`, `/outline`, `/artifacts`, `/artifacts/{artifact_key}`, and
`POST /api/messages/read`):

- **HTTP `503 Service Unavailable` (`archive_offline`)** — the session is
  indexed from a `.sdx` archive mount whose drive/directory is currently
  disconnected or missing `.sessiondex-archive.json`:
  ```json
  {
    "detail": "Archive mount 'Cold HDD' (cold-hdd-01) is offline...",
    "error": "archive_offline",
    "mount_id": "cold-hdd-01",
    "label": "Cold HDD",
    "root_path": "/Volumes/ColdDrive/sessiondex-archive",
    "relpath": "zcode/2026/10/20261028__sess_abc__deadbeef.sdx"
  }
  ```
- **HTTP `410 Gone` (`session_relocated`)** — the session is no longer in this
  host's index, but a relocation stub was found in `ledger.jsonl` indicating it
  was verified and migrated to another host (e.g. cloud → local PC):
  ```json
  {
    "detail": "Session zcode/sess_abc was relocated to 'local-pc' on 2026-12-31...",
    "error": "session_relocated",
    "relocated": {
      "dest_label": "local-pc",
      "moved_at": 1798689600000,
      "mount_id": "pc-archive-01",
      "message": "Session zcode/sess_abc was relocated to 'local-pc' on 2026-12-31..."
    }
  }
  ```
  Genuinely unknown sessions continue to return **HTTP `404`**.

---

## GET /api/health

Index stats: per-agent session/message counts, `live_sessions`,
`archived_sessions`, `archive_mounts`, index path & size, `tools_indexed`
status, last scan time (epoch ms), whether a scan is running (`scanning`, plus
`last_scan_error` when the latest background scan failed), `web_enabled`,
`auth_required`, and `autostart_enabled`. Never auth-gated.

## GET /api/config

Resolved configuration (`config_path`, `config_exists`, nested sections `server` /
`web` / `service` / `stats` / `index` / `archive` / `providers`, flat `entries[]` with
`default`, `file_value`, `source`, `env`, `description`, `restart_required`), plus
`service_status` (platform login autostart registration state) and `runtime`.
Secrets such as `server.token` are masked (`token_set` indicates presence).

## PUT /api/config

Atomically update and/or unset keys in `config.toml` (enforces same-origin / loopback
CSRF checks and validates all keys/types before writing; returns `422` on invalid input).
Accepts either single-key form (`{"key": "service.autostart", "value": false}` or
`{"key": "server.port", "unset": true}`) or batch form
(`{"updates": {"server.port": 9000, "service.autostart": false}, "unset": ["..."]}`).
When `service.autostart` is modified, automatically syncs OS login autostart registration
without stopping the running server.

## POST /api/service/sync

Reconciles OS login autostart registration with `config.toml` (optional body
`{"autostart": true|false}` updates `service.autostart` first). Protected by same-origin
CSRF checks.

## POST /api/scan?full=false&prune=false&archive_only=false&agent=&wait=true

Run an incremental scan (or full rebuild with `full=true`; `prune=true` removes
watermarks and messages for deleted live sources and verified online archives
while leaving offline cold mounts untouched; `archive_only=true` scans `.sdx`
archive mounts only; `agent=zcode,claude` limits the scope) synchronously.
Returns per-agent `{sessions, sources_scanned, sources_skipped, messages,
errors}` and the total duration. `409` if a scan is already running.
With `wait=false` the scan runs on a background thread and the call returns
`{started, already_running, last_scan}` (`last_scan` in epoch ms) at once (MCP
`refresh_index` uses this so it never exceeds a client tool timeout); poll
`GET /api/health` for `scanning` / `last_scan` / `last_scan_error`.

## GET /api/archives

Inspect configured archive storage, live vs. archived session counts, active
archive policy flags, and live Online/Offline mount status:

```json
{
  "archive_dir": "/home/coder/.local/share/sessiondex/archive",
  "mounts": [
    {
      "mount_id": "archive-a1b2c3d4",
      "label": "archive",
      "root_path": "/home/coder/.local/share/sessiondex/archive",
      "removable": false,
      "online": true,
      "sessions": 124
    }
  ],
  "archived_sessions": 124,
  "live_sessions": 85,
  "config": {
    "include_antigravity_db": false,
    "include_opencode_events": false,
    "include_kimi_server_events": false,
    "compression_level": 6,
    "frame_target_kb": 1024
  }
}
```

## GET /api/agents?storage=

`[{agent, sessions, messages, last_activity}]` (filtered by optional `storage=all|live|archived`).

## GET /api/tools?agent=&storage=

Aggregated tool names with counts: `[{tool, count}]` — backed by the indexed
`message_tools` lookup table. Use this to discover valid values for the `tool`
filter.

## GET /api/models?agent=&cwd=&date_from=&date_to=&storage=

Distinct models recorded in the index with message/session counts and time span:
`[{model, messages, sessions, first_ts, last_ts}]`.

## GET /api/workspaces?agent=&subagent=&date_from=&date_to=&storage=&limit=200

Sessions aggregated by normalized working directory (`cwd`), ordered by most
recent activity: `[{cwd, sessions, messages, agents, last_activity, last_ts_ms}]`.

## GET /api/insights?agent=&cwd=&storage=&days=90

Lightweight analytics snapshot for the Web UI: daily activity heatmap (`days`
7–365), agent/model/tool/workspace breakdowns, and top user-prompt keywords.

## GET /api/search

Message-level search.

| param | type | notes |
|---|---|---|
| `q` | string | keywords, CJK ok, ANDed; omit for pure filtering |
| `agent` | csv | claude, zcode, kimi, dsh, qoder, opencode, antigravity, copilot |
| `role` | enum | `user` \| `assistant` — **filters out** the other role |
| `date_from` / `date_to` | date | see conventions |
| `tool` | csv | tool names, e.g. `Bash,Read` |
| `model` | csv | model ids or globs, case-insensitive, e.g. `GLM-5*,deepseek-flash` |
| `fields` | csv | scope `q` to FTS columns: `text`, `reasoning` (`thinking`), `tools`, `outputs` |
| `cwd` | glob | session working directory |
| `session` | string | exact session id or unambiguous prefix/suffix |
| `subagent` | bool | `true` = subagent only, `false` = main only, omit = both |
| `storage` | enum | `all` (default) \| `live` \| `archived` (`archive`) |
| `order` | enum | `bm25` (default with `q`) \| `ts` (newest first) |
| `prefer` | csv | `user` / `assistant` — **no filtering**; ranks the preferred role's hits first ("search everything, but these first") |
| `limit` / `offset` | int | limit ≤ 500 |
| `compact` / `relaxed` / `exclude_injected` | bool | optional opt-in agent-facing behaviors (all `false` by default for Web UI compatibility) |

Response:

```json
{
  "total": 285,
  "items": [
    {
      "id": 77366,
      "agent": "zcode",
      "role": "assistant",
      "ts": "2026-10-28T14:55:01+08:00",
      "ts_ms": 1793199301000,
      "subagent": false,
      "tools": [{"name": "Bash", "input_summary": "grep -r ch011 src"}],
      "text": "...truncated stored text...",
      "reasoning": "...",
      "snippet": "...<mark>ch011</mark>...",
      "locator": {"kind": "sqlite", "agent": "zcode", "db": "…", "message_id": "msg_…"},
      "session": {"session_id": "sess_…", "title": "…", "cwd": "/src/proj", "subagent": false},
      "score": -3.412
    }
  ]
}
```

## GET /api/sessions

Session-level search (one row per conversation with ≥1 matching message).
Supports all `/api/search` filters (`q`, `agent`, `role`, `date_from`/`date_to`,
`tool`, `model`, `fields`, `cwd`, `cwd_exact`, `session`, `subagent`, `storage`,
`order`, `prefer`, `limit`, `offset`, plus opt-in `compact`, `relaxed`,
`exclude_injected`), where `order` accepts `bm25`, `ts`, `tokens`,
`misses` (large cache misses), or `cost`. Response items include
`matched_messages`, `msg_count`, `first_ts`, `last_ts`, `title`, `cwd`,
`parent_session_id`, `models`, `storage` (`"live"` | `"archive"`),
`archived_at`, `source_host`, `archive_mount`, `archive_online`, `usage`
(input/fresh/cache_read/cache_write/output tokens, `cache_hit_rate`,
`large_cache_misses`, `large_cache_miss_tokens`, native `cost_usd`),
`best_message_id`, and (when `q` is set) `best_snippet`.

## GET /api/sessions/{agent}/{session_id}

Session metadata row plus full `stats` telemetry breakdown (or `404`). Supports prefix matching and `agent=auto`.

## GET /api/sessions/{agent}/{session_id}/stats?threshold=

Detailed session-level & subagent-level telemetry: `usage`, `usage_with_children`,
`main_usage`, `subagent_usage`, `subagents[]` (both inline subagent transcripts
and linked child sessions), `parent_session`, and `cache_miss_events[]`
(`invalidation` vs `cold_start`, configurable via `threshold`, `SESSIONDEX_CACHE_MISS_THRESHOLD`,
or `[stats] large_cache_miss_tokens` in `config.toml`, default `20000`).

## GET /api/sessions/{agent}/{session_id}/outline?strip_reminders=true&preview_chars=160&include_usage=true

Structured turn-by-turn outline JSON (`turns[]` with `start_index`/`end_index`,
`user_preview`, per-turn tool counts, plus `role_counts` and `tool_counts`).

## GET /api/sessions/{agent}/{session_id}/messages

Read the **full original messages** from the agent storage (not the
truncated index copies).

| param | notes |
|---|---|
| `role` | filter `user` / `assistant` |
| `subagent` | `true` = subagent messages only, `false` = main only |
| `tool` | csv tool names (messages calling any of these tools) |
| `grep` | regex/substring filter within the session |
| `date_from` / `date_to` | time range within the session |
| `around` | message id from a search hit; centers a context window |
| `context` | messages around `around` or `grep` hits (default 3, ≤ 100) |
| `start` / `end` | 0-based canonical message index slice `[start:end]` |
| `tail` | last N matching messages (≤ 1000) |
| `limit` / `offset` | pagination without `around` or `tail` |
| `parts` | project to preset (`dialogue`, `compact`, `standard`, `full`, `tools_only`, `all`) or csv parts (`text,thinking,tools,tool_inputs,tool_outputs,tool_previews,raw`, supports `+`/`-` modifiers) |
| `max_text_chars` / `max_thinking_chars` / `max_tool_output_chars` | optional per-field character caps |
| `strip_reminders` | strip injected `<system-reminder>`, `<SYSTEM_MESSAGE>`, and skill catalogs |
| `raw` | include the raw underlying record per message |

Response: `{agent, session_id, session{…}, total, returned, messages[]}`
where each message carries `index`, `msg_id`, `role`, `ts`, `model`, and either
the default normalized fields or the requested `parts`.

## GET /api/sessions/{agent}/{session_id}/export

Extract and render all or part of a session in a standardized format.

| param | notes |
|---|---|
| `format` | `markdown` (`md`, default) \| `text` (`txt`) \| `json` \| `jsonl` \| `html` \| `outline` (or preset shorthand `dialogue` / `compact` / `standard` / `full` / `tools_only`) |
| `parts` | preset (`dialogue`, `compact` default, `standard`, `full`, `tools_only`, `all`) or composable csv parts with `+`/`-` modifiers |
| `include_usage` | `true` (default) includes token/cache telemetry; `false` omits usage tables, markers, and `stats` |
| `download` | `true` adds `Content-Disposition: attachment` header |
| selectors & caps | same as `/messages` (`role`, `subagent`, `tool`, `grep`, `date_from`, `date_to`, `around`, `context`, `start`, `end`, `tail`, `offset`, `limit`, `max_text_chars`, `max_thinking_chars`, `max_tool_output_chars`, `strip_reminders`, `keep_empty`) |

Returns the rendered document with the matching `Content-Type` (`text/markdown`,
`text/plain`, `application/json`, `application/x-ndjson`, `text/html`) plus
`X-Sessiondex-Total` / `X-Sessiondex-Returned` headers. Returns `503`
(`archive_offline`) when the backing cold mount is offline or `410`
(`session_relocated`) when a relocation ledger stub exists.

## GET /api/sessions/{agent}/{session_id}/artifacts

List archived raw artifacts, media, and sidecars stored in the session's `.sdx`
bundle (`raw/manifest.json`). For live sessions, returns an empty `artifacts`
list (`storage: "live"`). Returns `503` (`archive_offline`) if the mount is
offline, `410` (`session_relocated`) if relocated, or `404` if unknown.

```json
{
  "agent": "antigravity",
  "session_id": "00918bca-...",
  "storage": "archive",
  "artifacts": [
    {
      "key": "brain/00918bca/media/diagram.png",
      "relpath": "brain/00918bca/media/diagram.png",
      "category": "media",
      "size": 48210,
      "mime": "image/png",
      "sha256": "9a8b7c..."
    }
  ]
}
```

## GET /api/sessions/{agent}/{session_id}/artifacts/{artifact_key}?download=false

Stream raw artifact bytes directly from the session's `.sdx` bundle (supports
nested slash-separated `artifact_key` paths). Always sets
`X-Content-Type-Options: nosniff`; serves safe preview types (non-SVG
`image/*`, `text/*`, `application/json`, `text/markdown`, `application/pdf`)
with `Content-Disposition: inline` (unless `download=true` is passed) and
HTML, SVG, or binary payloads as `attachment` to prevent script execution.
Returns `503` (`archive_offline`), `410` (`session_relocated`), or `404` when
the session or artifact key is missing.

## GET /api/sessions/{agent}/{session_id}/archive-plan

Read-only preview for archiving a single live session (and its owned subagent
tree). Accepts exact IDs or unambiguous prefixes, plus optional query overrides
`include_antigravity_db`, `include_opencode_events`,
`include_kimi_server_events`, and `active_grace` (default `300` s).

Returns `{agent, session_id, already_archived, eligible, active_reason, item{root_session_id, session_ids, tree_count, is_child_lookup, title, cwd, estimated_bytes, …}, archive_dir, defaults, is_sqlite_agent, sqlite_note}`.

## POST /api/sessions/{agent}/{session_id}/archive

Archive a single live session tree into `.sdx` (and optionally purge verified
live sources). Protected by same-origin/loopback CSRF checks (`403` on
cross-origin) and optional `Authorization: Bearer` token.

Body (JSON, all fields optional):

```json
{
  "purge_source": false,
  "include_antigravity_db": false,
  "include_opencode_events": false,
  "include_kimi_server_events": false,
  "force_online_sqlite": false,
  "active_grace": 300
}
```

Executes atomic `.sdx` write → independent deep SHA-256 verification →
(when `purge_source: true`) active-lock re-check and source removal → immediate
index refresh. Returns `{ok, agent, session_id, root_session_id, tree_count, batch_id, archive_id, relpath, source_bytes, bundle_bytes, saved_bytes, saved_pct, purge_source, purged_count, purge_skipped, storage: "archive"}`.
Returns `409` with `error: "session_active"` if active/locked, `409` with
`error: "already_archived"` if already archived, or `409` if a scan/archive job
is already in flight.

## GET /api/sessions/{agent}/{session_id}/delete-plan

Read-only blast-radius preview before permanently deleting a session tree across
live agent storage and `.sdx` archive mounts. Accepts query `scope=all|live|archive`
(default `all`) and `active_grace` (default `300` s).

Returns `{agent, session_id, scope, eligible, active_reason, archive_offline, offline_mount, stale_index_only, has_live, live_bytes, has_archive, archive_bytes, total_bytes, is_sqlite_agent, sqlite_note, item{root_session_id, session_ids, tree_count, is_child_lookup, archive_bundles[], …}}`.

## DELETE /api/sessions/{agent}/{session_id} (and POST .../delete)

Permanently delete a single session tree (irreversible). Protected by
same-origin/loopback CSRF checks (`403`) and optional Bearer auth. Accepts
optional JSON body (or query params on `DELETE`):

```json
{
  "scope": "all",
  "force_online_sqlite": false,
  "active_grace": 300,
  "compact_index": false
}
```

- `scope: "all"` deletes both live native files/SQLite rows and `.sdx` archive
  bundle(s) (and prunes stale index entries).
- `scope: "live"` deletes only the live source copy (leaving a verified `.sdx`
  archive intact for dual-resident sessions).
- `scope: "archive"` deletes only `.sdx` bundle(s) and re-indexes any surviving
  live copy back to `storage: "live"`.

Refuses active/locked sessions with `409` (`error: "session_active"`) and
offline archive mounts with `503` (`error: "archive_offline"`). Records
`session_deleted` / `bundle_deleted` / `source_purged` audit entries in
`ledger.jsonl` and immediately updates `index.sqlite`.

## POST /api/sessions/{agent}/{session_id}/verify

Run SHA-256 and optional deep Zstd frame verification (`{"deep": true}`) on an
archived session's `.sdx` bundle. Returns `{ok, archive_id, mount_id, relpath,
bundle_sha256, bundle_bytes, session_count, member_count, restorable}`, `409`
if live, `422` (`archive_corrupt`) if verification fails, or `503` if offline.

## GET /api/sessions/{agent}/{session_id}/restore-plan & POST .../restore

- `GET .../restore-plan`: read-only preview of restoring an archived `.sdx`
  bundle to native agent storage (`restorable`, `include_native_db`, `has_live`,
  `default_target_root`, `warnings[]`).
- `POST .../restore`: CSRF/Bearer protected. Body `{"force": false, "target_root": null}`.
  Deep-verifies the bundle, restores native files/DB rows, logs a `restored`
  event in `ledger.jsonl`, and refreshes the index. Returns `409`
  (`target_exists`) if a live copy already exists and `force` is false, or `503`
  if offline.

## POST /api/sessions/batch/{archive-plan,archive,delete-plan,delete}

Batched session lifecycle operations over `sessions: [{agent, session_id}, ...]`
(up to 500 entries per request). Deduplicates overlapping root/subagent trees
and batches per-agent operations so SQLite agents (`zcode`, `opencode`) perform
a single `VACUUM INTO` compaction instead of one per session. All mutating batch
routes enforce same-origin CSRF, optional Bearer auth, and scan-lock coordination.

## Storage & Maintenance Endpoints (`/api/maintenance/*`)

- `GET /api/maintenance/caches?agent=` — inspect reclaimable non-session agent
  caches and upgrade backups (`items[]` with `safe_now` / `unsafe_reason`,
  `total_bytes`, `safe_bytes`).
- `POST /api/maintenance/caches/clean` — explicitly delete selected non-session
  caches (`{"ids": [...], "agents": [...], "dry_run": false}`).
- `GET /api/maintenance/dedup` & `POST /api/maintenance/dedup` — dry-run preview
  or apply deduplication of exact duplicate & strict-prefix superseded `.sdx`
  bundles across online mounts (with automatic index prune).
- `GET /api/maintenance/ledger?limit=100&event=&agent=` — read append-only
  session lifecycle audit events (`archived`, `source_purged`, `session_deleted`,
  `bundle_deleted`, `restored`, `moved_off_host`, `dedup_removed`) newest first.
- `POST /api/maintenance/compact-index` — rebuild and `VACUUM` `index.sqlite`
  under scan lock to reclaim orphan contentless FTS5 postings after deletions;
  returns `{ok, size_before, size_after, reclaimed_bytes, duration_s}`.

## GET /api/messages/{msg_id}/raw

Read the complete original record for an indexed message id directly from its
live store or `.sdx` bundle. Returns `503` (`archive_offline`) when the cold
archive mount is offline, `410` (`session_relocated`) when relocated, or `404`
when the message id does not exist.

## POST /api/messages/read

Body: `{"agent": "zcode", "locator": {…}}` (from a search hit). Returns the
complete original record — the JSONL line, `{"message": …, "parts": […]}`
for SQLite agents, or the canonical message record from `.sdx` archives
(`kind: "sdx"`). Returns `503` if the archive mount is offline or `404` if the
record can no longer be found.

## MCP endpoint

While `sessiondex serve` is running, `POST /mcp` speaks MCP
streamable-HTTP (any MCP client can point at it). Tools mirror the REST
surface: `ensure_service`, `search_sessions`, `list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`
(`get_session_messages` / `export_session` remain callable as hidden aliases of
`read_session`). `search_sessions`, `list_sessions`, `list_agents`, `list_tools`, and
`list_models` accept `storage` (`"all"` | `"live"` | `"archived"`) to scope
queries across live and `.sdx` archived sessions. Unlike the REST rows, the tools return compact agent-facing rows
(one per line), relax a zero-hit AND query automatically (`strict=true` to opt
out), exclude harness-injected user rows (`include_injected=true` to opt in) and
attach `index.age_s` with a staleness `hint`. `read_session` accepts `output_path`
to write directly to disk and return a compact manifest, cuts inline renders at a
message boundary with a `start=` continuation, omits token/cache telemetry
unless `include_usage=true`, and surfaces clear, actionable notices when a
cold archive mount is offline or a session was relocated to another host;
`refresh_index` delegates to `POST /api/scan?wait=false` while the service runs;
and `ensure_service` lets agents check or start the local background service on
demand when OS autostart is disabled.

## Examples

```bash
# the canonical example: zcode sessions from today mentioning ch011
curl 'http://127.0.0.1:8765/api/search?q=ch011&agent=zcode&date_from=today'
# → search only archived sessions across all mounts
curl 'http://127.0.0.1:8765/api/sessions?storage=archived&limit=50'
# → inspect archive directory, live vs archived counts, and online/offline mounts
curl 'http://127.0.0.1:8765/api/archives'
# → list and fetch archived raw artifacts / screenshots from a .sdx bundle
curl 'http://127.0.0.1:8765/api/sessions/antigravity/00918bca/artifacts'
# → export just the clean dialogue (no thinking/tool dumps) as Markdown
curl 'http://127.0.0.1:8765/api/sessions/zcode/sess_…/export?format=markdown&parts=dialogue'
# → inspect a large session's turn map first, then pull one turn with full tool outputs
curl 'http://127.0.0.1:8765/api/sessions/zcode/sess_…/export?format=outline'
curl 'http://127.0.0.1:8765/api/sessions/zcode/sess_…/export?format=text&parts=full&start=10&end=18'

# search only message text (exclude tool output noise)
curl 'http://127.0.0.1:8765/api/search?q=ECONNREFUSED&fields=text&date_from=-24h'

# all Bash-tool sessions under a project in the last week
curl 'http://127.0.0.1:8765/api/sessions?tool=Bash&cwd=/src/proj*&date_from=-7d&limit=100'
```
