# 2026-12 Agent-Usage Audit — MCP / CLI surface

**Date:** 2026-12-27 · **Release:** v0.8.0 · **Status:** findings landed

How agents actually used sessiondex's search / read / export tools over two
months, what that cost them, and what changed as a result. The audit was
data-driven: every number below comes from the recorded tool calls in the
index itself, not from reading the tool descriptions and guessing.

## 1. Scope and method

- **Corpus:** 372 sessiondex calls in 54 sessions, 2026-10-28 → 12-27.
  MCP 193 (kimi 118, zcode 75) · CLI via shell 179 (dsh 88, kimi 55,
  zcode 36). The CLI channel is as heavily used as MCP, so both were read.
- **Extraction:** every call's full input and output was re-read from the
  original storage through the exporter (`parts="tools,tool_inputs,tool_outputs"`),
  then classified: empty result, error, client-side truncation, payload
  size, parameter values, position in a "rewording chain" (same session,
  search calls ≤ 5 min apart).
- **Trigger:** session `sess_17b01716…` ("read these two sessions and port
  the unfinished work"), whose five `export_session` calls showed the
  pattern in miniature (see §2).

## 2. The trigger session, call by call

| # | call | outcome |
|---|---|---|
| 1 | `ensure_service(start=true)` | no-op — service already running (`started:false`) |
| 2–3 | `export_session(format="outline")` ×2 | correct: orient first |
| 4 | `export_session(format="dialogue")` | **error** `invalid format 'dialogue'` — a *parts* preset passed as the *format* |
| 5–6 | `export_session(format="markdown", parts="dialogue", max_inline_chars=200000/250000)` | worked; `max_inline_chars` raised by hand "just in case" |

One wasted pre-flight, one wasted round trip, and two guesses at a cap the
caller cannot know in advance. Every one of these recurred across the corpus.

## 3. Findings

| # | Observation | Numbers |
|---|---|---|
| F1 | `search_sessions` returns **zero results** | 47 / 101 calls (47 %); `list_sessions` 10 / 47 (21 %) |
| F2 | Search calls sit in **rewording chains** (≥ 4 calls) | 107 / 148 (72 %); longest chain 13 calls |
| F3 | Zero result followed by a manual `refresh_index`/`scan` within 15 min | 15 / 57 — the agent *guessed* staleness |
| F4 | **False negatives from a stale index** | `耳蜗 宇宙深处 蜂鸣` returned 0 on 11-09; the same query returns 18 today |
| F5 | MCP `search_sessions` payload per call | p50 4.4 KB · p90 33 KB · max 49 KB · **897 KB total**; 3.5–7 KB *per hit* |
| F6 | CLI `search` payload per call (same index) | p50 1.5 KB — agents trim CLI JSON themselves (zcode: 32 / 36 calls piped through a python one-liner) |
| F7 | Kimi's client **truncates long lines at ~2 KB**; MCP JSON was one line | 28 / 118 kimi MCP calls cut; **59 follow-up `Read`/`Grep` calls** to page the spilled file (16 in one session) |
| F8 | Payload **duplicated** as `structuredContent={"result": …}` | kimi 116 / 118, older zcode 21 / 75 — every result paid twice |
| F9 | `refresh_index` exceeded the 30 s MCP tool timeout | 3 / 13 |
| F10 | `get_session_messages` used `include_raw=true` (docstring said not to) | 8 / 16; `parts` used in **0 / 16** |
| F11 | `export_session` overrode `max_inline_chars` by hand | 9 / 13 (30 k … 250 k) |
| F12 | Reading went through `show`/`get_session_messages`, not `export` | 54 vs 18 — the "export" name reads as "write a file" |
| F13 | `role=user` results are **harness-injected** rows (zcode) | 14 495 / 19 813 user rows (73 %); one `role=user limit=6` call returned 44 KB of which 5 messages were injected boilerplate |
| F14 | Telemetry noise in "clean" renders | one 222-line dialogue export carried a 12-row subagent usage table + 14 `LARGE CACHE MISS` markers; outlines list cache-miss events |
| F15 | `session not found` with no cause | 4 errors: 2 stale index (resolved after a manual `scan`), 2 wrong agent / prefix-less id |
| F16 | `ensure_service` as a mandatory pre-flight | 2 / 2 calls were no-ops; the search/read tools never needed the service |
| F17 | CLI `--help` lookups | 11 calls (6 after `sessions --order` did not exist yet) |
| F18 | Hard errors | 15 / 372 (4 %): F9 ×3, `--order` ×6, F15 ×4, format ×1, one search timeout (not reproduced; probably lock contention with a concurrent scan) |

### Root causes in the code

- **Heavy rows.** `search._msg_row` returned full `text` (≤ 2 048 chars),
  `reasoning`, every tool's 1 000-char `output_preview`, `locator` and a
  12-field `usage` dict per hit; the agent needs the 160-char snippet.
- **Strict CJK AND.** `tokenize.fts_query` turns each CJK run into a bigram
  *phrase* and ANDs the terms; a miss returned `{"total":0,"items":[]}` with
  no hint about which term failed or how old the index was
  (`meta.last_scan` existed but was never surfaced).
- **Single-line JSON + structured duplicate.** `json.dumps(result)` on one
  line; the SDK publishes `str` returns as structured content too.
- **Synchronous scan inside a tool call** (`refresh_index`), and nothing
  rescan-backed a not-found id.
- **Two overlapping read tools** (`get_session_messages` ≈ `export_session`,
  CLI `show` ≈ `export`) with 45 parameters between them, free-string enums,
  a required `agent`, and a legacy `include_raw` path.
- **Noise by default.** `strip_reminders=False`, injected "user" rows
  searchable, telemetry always rendered.

## 4. Changes in v0.8.0

| Finding | Change | Where |
|---|---|---|
| F5, F6 | Compact rows by default (`id, agent, session_id, title, role, ts, snippet`; HTML `<mark>` → `**`); `verbose=true` keeps the web-UI row. CLI `--compact`. | `search.py` (`_compact_msg_row`, `_compact_session_row`), `mcp_server.py`, `cli.py` |
| F7 | Large payloads are emitted **one row per line** (still one valid JSON document); small ones stay inline. | `mcp_server._dumps` |
| F8 | `structured_output=False` on every tool (incl. aliases) — no second copy. | `mcp_server._tool`, `_register_hidden_aliases` |
| F1, F2 | Zero-hit AND queries are retried **loosely** (bigrams anywhere) then **any-term**, tagged `relaxed` + `note`; `strict=true` restores plain AND. | `tokenize.fts_query_loose/any`, `search._RELAXED_VARIANTS` |
| F1 | A true zero reports **`term_hits`** (per-term counts under the same filters). | `search._term_hits` |
| F3, F4 | Every search result carries **`index.age_s`/`last_scan`** and a `hint` when the window starts after the last scan or the index is > 15 min old on a zero. | `search.index_envelope` |
| F9 | `refresh_index` delegates to the running service via `POST /api/scan?wait=false` and waits ≤ `wait_seconds` (default 10), reporting `done`/`still_running`; in-process only without a service. | `api.trigger_scan`, `mcp_server._refresh_via_service` |
| F15 | `session not found` runs **one automatic incremental rescan** (scoped to the hinted agent, ≤ 0.6 s; all agents ≈ 3 s), then reports index age, what was rescanned, and ids that look like what was meant (incl. "exists under another agent"). CLI `show`/`export` print the same. | `scanner.resolve_or_refresh`, `search.not_found_payload` |
| F10, F12 | One tool: **`read_session`** (agent optional, resolved by id). `export_session` / `get_session_messages` stay callable as **hidden aliases** (not in `tools/list`). CLI unchanged. | `mcp_server.read_session`, `_HIDDEN_ALIASES` |
| F11 | Inline renders are cut at a **message boundary** and end with `Continue with start=<n>` (jsonl: line boundary). | `exporter.truncate_inline` |
| F13 | Harness-injected user rows are **excluded from search** by default (`include_injected=true` to include; CLI `--include-injected`) and stripped on read by default (`strip_reminders=True` in MCP). Kimi's `<hook_result>` wrapper added to the strip patterns. | `search._injected_predicate`, `exporter._REMINDER_PATTERNS` |
| F14 | Telemetry is **opt-in** for MCP reads (`include_usage=true`); CLI exports keep it (`--no-usage`). Outlines keep the subagent roster without usage lines. | `exporter` (`include_usage`), renderers |
| F16 | Server instructions no longer ask for `ensure_service` first; the tool is documented as Web-UI/HTTP/background-scan only. | `mcp_server._INSTRUCTIONS`, skill |
| F4 (trigger) | `format`, `order`, `role`, `prefer` are `Literal` enums (schema shows the allowed values); a parts preset is accepted as the format (`format="dialogue"` = markdown + dialogue). | `mcp_server` type hints, `exporter.export_session` |
| F17 | Skill rewritten around `search_sessions → read_session`, with the zero-hit / staleness diagnostics and no pre-flight step. | `integrations/skills/search-sessions/SKILL.md` |

### Measured effect (same queries, real index)

| Query | before | after |
|---|---|---|
| `search_sessions q="socket hang up" limit=5` | ~26 KB single line (+ 26 KB structured copy) | 1.9 KB, one row per line, one copy |
| `search_sessions q="行为树 状态机 完全没有"` | `{"total":0,"items":[]}` | `relaxed:"any"` + `term_hits` + note, top matches, no retry needed |
| unknown session id | `{"error":"session not found: …"}` | rescan + `index.age_s` + `suggestions` + `hint` |
| `read_session(format="outline")` of a 141-msg session | usage line, 12-row subagent table, 10 cache-miss rows | header + 5 subagent ids + turn map (1.4 KB) |

### Post-audit review & hardening (v0.8.0)

A follow-up code and live-index review caught and closed several edge cases before release:

- **Kimi & dsh injected user rows (13 749+ rows previously missed):** the initial SQL filter only mirrored ZCode/Claude plain-text prefixes, missing pure `<system-reminder>` blocks (10 264 rows across Kimi/dsh/ZCode, including > 2 KB truncated excerpts), `<task-notification>` (1 538), Kimi `Skill tool loaded instructions for this request.` (770), dsh `Current runtime context. This snapshot supersedes ` (566) and `Time sampled while preparing turn ` (607), Copilot `[Terminal … notification:`, single-line `hook additional context:` (where `instr(..., '\n') = 0`), and leading whitespace. Excluded injected user-row shares on the live 395 k index rose to ZCode 81.1 %, Kimi 68.7 %, and dsh 47.1 %. Mixed `<system-reminder>…</system-reminder>\nPrompt` rows stay searchable, and zero-hit searches report `injected_hits` + a note whenever matches exist only in excluded injected rows (no silent false negatives).
- **Inline truncation & preset shorthands:** `truncate_inline` now skips `## [#n]` headers inside Markdown code fences, enforces strictly monotonic indices, cuts `outline` renders at turn boundaries, and avoids the single-oversized-message infinite loop (shows the head of the oversized message with `oversized_index` and points past it via `next_start` instead of emitting 0 messages and `start=<same>`). Hard cuts are labeled accurately instead of claiming a message boundary, and `format="dialogue"` with `output_path="….txt"` infers `text` from the file extension rather than forcing `markdown`.
- **Search relaxation, diagnostics & schema parity:** removed wasted duplicate FTS queries (`fts_query_loose` when no ≥ 3-char CJK phrase exists; `fts_query_any` on single-term queries), attached `term_hits` on `relaxed="any"` hits as well as true zeroes, kept stale-index hints active when `strict_total == 0` even after relaxed fallback returns rows, fixed `plain_snippet` so escaped `&lt;mark&gt;` stays `<mark>`, resolved session-id prefixes in `search_sessions`/`list_sessions`, added `[tools]`/`[thinking]` snippets for filter-only reads, kept `usage` in compact `list_sessions` when ordered by `tokens`/`misses`/`cost`, and narrowed `search_sessions.order` schema to `Literal["bm25", "ts"]`.
- **Async scan, not-found & CLI/REST hardening:** fixed the `POST /api/scan?wait=false` race window by setting `scanning=True` under lock before spawning the background thread, aligned `last_scan` to ms, surfaced `last_scan_error` on `/api/health`, handled HTTP 409 / `ReadTimeout` cleanly in MCP `_refresh_via_service`, prevented unknown-agent scans from updating `last_scan` or falsely reporting "index locked" (now lists valid agents, hints `antigravity` for `agy`, and strips trailing `…` for suggestions), capped miss-rescan SQLite lock wait at 2 s, preferred `"items"` in `_dumps`, caught `sqlite3.Error` across MCP tools, fixed CLI double-rescan on `show`/`export` misses (and extended auto-rescan to `stats`), fixed CLI `--compact` table crashes without `--json`, added `--no-usage` to `show`, and added opt-in `compact`/`relaxed`/`exclude_injected`/`include_usage` query parameters on REST `/api/search`, `/api/sessions`, `/outline`, and `/export`.

## 5. Compatibility notes

- **Tool names.** `tools/list` now shows 8 tools. Agents that still call
  `export_session` / `get_session_messages` get `read_session` behaviour
  (markdown by default, reminders stripped, telemetry off); extra legacy
  arguments such as `include_raw` are ignored. The aliases rely on the SDK's
  tool-manager `add_tool`/`list_tools`; if a future SDK changes those, the
  aliases disappear (callers get the standard unknown-tool error) and the
  test `test_mcp_hidden_aliases_still_callable` flags it.
- **Search semantics.** Strict AND is unchanged for the CLI (`--relaxed`
  opts in) and the HTTP API; MCP tools relax by default (`strict=true` to
  opt out). The excluded injected rows are still indexed and searchable on
  request.
- **HTTP API.** `POST /api/scan` gains `agent` and `wait` query parameters;
  the default (`wait=true`) is unchanged for the Web UI.
- **Telemetry.** Nothing is removed from the index or the `stats` endpoints;
  only the default rendering of MCP reads changed.

## 6. Follow-ups (not done here)

- An indexed `injected` column would make the exclusion free for filter-only
  queries (today ≈ 0.3 s on 126 k rows; FTS-narrowed queries add ~12 ms).
- `search_sessions` per-term counts for non-zero results (to explain *why*
  a result ranked first) — not needed by any observed call.
- A `read_session` continuation cursor that also carries filters, so a
  truncated slice can be resumed verbatim without re-stating them.
- The one search timeout in the corpus (30 s, 12-22) was not reproduced;
  the index is WAL-mode so a concurrent scan should not block reads — worth
  a `busy_timeout` and a timing log if it recurs.
