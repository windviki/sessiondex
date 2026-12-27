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
- Date parameters accept `today`, `yesterday`, `-30m`, `-2h`, `-7d`, `-2w`, `YYYY-MM-DD`,
  or ISO datetimes, in local time. `date_from` is inclusive from 00:00,
  `date_to` inclusive to 23:59:59.999 of that day.
- `cwd` is a glob against the session working directory (`/src/proj*`);
  without wildcards it is treated as a prefix.
- `model` is matched case-insensitively and supports `*`/`?` globs (`GLM-5*`).
- `{agent}/{session_id}` endpoints accept unambiguous session-id prefixes
  (or suffixes ≥ 8 chars), and `agent=auto` resolves across all agents when unique.
- Invalid dates / formats / parts / ambiguous prefixes return `422` with a message.

---

## GET /api/health

Index stats: per-agent session/message counts, index path & size, `tools_indexed`
status, last scan time (epoch ms), whether a scan is running (`scanning`, plus
`last_scan_error` when the latest background scan failed), `web_enabled`,
`auth_required`, and `autostart_enabled`. Never auth-gated.

## GET /api/config

Resolved configuration (`config_path`, `config_exists`, nested sections `server` /
`web` / `service` / `stats` / `index` / `providers`, flat `entries[]` with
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

## POST /api/scan?full=false&prune=false&agent=&wait=true

Run an incremental scan (or full rebuild with `full=true`; `prune=true` removes
watermarks and messages for deleted source files; `agent=zcode,claude` limits
the scope) synchronously.
Returns per-agent `{sessions, sources_scanned, sources_skipped, messages,
errors}` and the total duration. `409` if a scan is already running.
With `wait=false` the scan runs on a background thread and the call returns
`{started, already_running, last_scan}` (`last_scan` in epoch ms) at once (MCP
`refresh_index` uses this so it never exceeds a client tool timeout); poll
`GET /api/health` for `scanning` / `last_scan` / `last_scan_error`.

## GET /api/agents

`[{agent, sessions, messages, last_activity}]`

## GET /api/tools?agent=

Aggregated tool names with counts: `[{tool, count}]` — backed by the indexed
`message_tools` lookup table. Use this to discover valid values for the `tool`
filter.

## GET /api/models?agent=&cwd=&date_from=&date_to=

Distinct models recorded in the index with message/session counts and time span:
`[{model, messages, sessions, first_ts, last_ts}]`.

## GET /api/workspaces?agent=&subagent=&date_from=&date_to=&limit=200

Sessions aggregated by normalized working directory (`cwd`), ordered by most
recent activity: `[{cwd, sessions, messages, agents, last_activity, last_ts_ms}]`.

## GET /api/insights?agent=&cwd=&days=90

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
`tool`, `model`, `fields`, `cwd`, `cwd_exact`, `session`, `subagent`, `order`,
`prefer`, `limit`, `offset`, plus opt-in `compact`, `relaxed`, `exclude_injected`), where `order` accepts `bm25`, `ts`, `tokens`,
`misses` (large cache misses), or `cost`. Response items include
`matched_messages`, `msg_count`, `first_ts`, `last_ts`, `title`, `cwd`,
`parent_session_id`, `models`, `usage` (input/fresh/cache_read/cache_write/output
tokens, `cache_hit_rate`, `large_cache_misses`, `large_cache_miss_tokens`,
native `cost_usd`), `best_message_id`, and (when `q` is set) `best_snippet`.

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
`X-Sessiondex-Total` / `X-Sessiondex-Returned` headers.

## POST /api/messages/read

Body: `{"agent": "zcode", "locator": {…}}` (from a search hit). Returns the
complete original record — the JSONL line, or `{"message": …, "parts": […]}`
for SQLite agents. `404` if the record can no longer be found.

## MCP endpoint

While `sessiondex serve` is running, `POST /mcp` speaks MCP
streamable-HTTP (any MCP client can point at it). Tools mirror the REST
surface: `ensure_service`, `search_sessions`, `list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`
(`get_session_messages` / `export_session` remain callable as hidden aliases of
`read_session`). Unlike the REST rows, the tools return compact agent-facing rows
(one per line), relax a zero-hit AND query automatically (`strict=true` to opt
out), exclude harness-injected user rows (`include_injected=true` to opt in) and
attach `index.age_s` with a staleness `hint`. `read_session` accepts `output_path`
to write directly to disk and return a compact manifest, cuts inline renders at a
message boundary with a `start=` continuation, and omits token/cache telemetry
unless `include_usage=true`; `refresh_index` delegates to `POST /api/scan?wait=false`
while the service runs; and `ensure_service` lets agents check or start the local
background service on demand when OS autostart is disabled.

## Examples

```bash
# the canonical example: zcode sessions from today mentioning ch011
curl 'http://127.0.0.1:8765/api/search?q=ch011&agent=zcode&date_from=today'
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
