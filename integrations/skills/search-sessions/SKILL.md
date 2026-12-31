---
name: search-sessions
description: >-
  Search, inspect, and export past AI agent session histories (claude / zcode /
  kimi / dsh / qoder / opencode / antigravity / copilot) by keyword, agent kind,
  date range, role, tool type, model, or working directory via the local sessiondex
  index. Use whenever the user asks to find, locate, recall, inspect, or export
  a previous conversation or session — e.g. "搜索 zcode 今天含有 ch011 的会话",
  "find the session where we fixed the login bug", "上次关于部署的对话是哪次",
  "把那次对话导出成 markdown", or pastes a session id to continue or audit. Do
  NOT grep agent session directories or write ad-hoc dump scripts — always use
  sessiondex search/read first.
---

# Search & Read Agent Sessions (sessiondex)

`sessiondex` is a local full-text index & standardized reader over this
machine's agent session histories (user messages, agent replies, thinking,
tool calls AND tool outputs — all searchable). Use it instead of scanning
directories or writing one-off dump scripts.

**No pre-flight needed.** The search/read tools work on the index directly,
report its age with every result, and refresh it themselves when needed.
`ensure_service` / `sessiondex service ensure` is only for the Web UI, the
HTTP API, or background auto-scanning.

## The flow

1. **Locate**: `search_sessions` (messages) or `list_sessions` (conversations).
2. **Read**: `read_session` — whole, sliced, or written to a file. When the
   user hands you a session id, skip step 1 and pass it straight to
   `read_session` (omit `agent`; the id resolves across agents).
3. **Long session?** `read_session(format="outline")` first: a turn map with
   `[#start..#end]` ranges and per-turn `id:`. Then read only the turns you
   need: `start=`/`end=`, `around_message_id=` (+`context=N`), `tail=N`,
   `grep=`, `role=`, `tool=`.

```bash
sessiondex search "keywords" [filters] --json [--compact] [--relaxed] [--storage all|live|archived]
sessiondex sessions "keywords" [filters] --json [--compact] [--relaxed] [--storage all|live|archived]
sessiondex export <agent|auto> <id-or-prefix> -f outline                # turn-by-turn TOC
sessiondex export <agent|auto> <id-or-prefix> -P <parts> -f <fmt> [-o FILE] [--no-usage]
sessiondex show <agent|auto> <id-or-prefix> [--around <msg_id>] --json  # raw JSON records
sessiondex stats <agent|auto> <id-or-prefix> --json                     # token/cache/cost telemetry
sessiondex agents / sessiondex tools / sessiondex models [--storage …] [--json]
sessiondex scan [--prune] [--archive-only]                              # only if a result's hint says the index is stale
sessiondex archive plan|run|verify|pack-transfer|receive|purge-cloud|mounts|restore  # lossless .sdx cold archive
```

MCP tools: `search_sessions`, `list_sessions`, `read_session`, `list_agents`,
`list_tools`, `list_models`, `refresh_index`, `ensure_service` — same
parameters as the CLI flags below.

## Reading the diagnostics (don't reword blindly)

Every search result explains itself — read it before trying another query:

- `relaxed: "loose" | "any"` + `note` — no message matched every term; the
  result was loosened (CJK bigrams anywhere, then any-term, with `term_hits`
  on `"any"` so you see which term had `0`). Narrow the query or use the rows
  as leads. `strict=true` / plain CLI keeps exact AND.
- `term_hits: {term: n}` — per-term counts under the same filters; the term
  with `0` is the one that killed the strict AND. Drop it, or check its spelling.
- `injected_hits: n` — matches exist only in harness-injected user rows
  (excluded by default); pass `include_injected=true` / `--include-injected`
  if you specifically want those.
- `index.age_s` / `index.hint` — how old the index is; a hint appears when
  the `date_from` window starts after the last scan or the index is stale on
  a zero strict match. Then call `refresh_index` (returns within seconds) and retry.
- `session not found` — `read_session` (and CLI `show`/`export`/`stats`)
  already ran one incremental rescan; the error lists `index.age_s`, the
  `rescanned` agents and `suggestions` (e.g. wrong agent — omit `agent`). If
  a session was purged from Cloud after verified transfer to a local PC
  archive, `relocated` reports the destination label and date from
  `ledger.jsonl`.
- `archive_offline` — the session lives on a detached removable archive mount;
  search snippets still work offline, and the error gives the exact mount
  `label`, `mount_id`, and `root_path` to reconnect for full reads.
- Inline reads longer than `max_inline_chars` are cut at a message/turn
  boundary and end with `Continue with start=<n>`; follow that instead of
  guessing a smaller slice, or pass `output_path=` to write the full export.

## Natural language → parameters

Only include filters the user actually asked for; all filters AND together.

### Which agent (`--agent` / `agent=`)

| user says | value |
|---|---|
| "zcode 的会话", "z code" | `zcode` |
| "claude / claude code / CC 的对话" | `claude` |
| "kimi / 月之暗面 的" | `kimi` |
| "dsh / deepseek 的" | `dsh` |
| "qoder 的" | `qoder` |
| "opencode / open code 的" | `opencode` |
| "antigravity / agy 的" | `antigravity` |
| "copilot / vs code copilot / copilot chat 的" | `copilot` |
| "所有 agent 都搜" / not mentioned | omit the filter (searches all eight) |
| "claude 和 zcode 一起搜" | `--agent claude,zcode` (or repeatable `--agent`) |

### Date / time range (`--from` / `--to`, inclusive, local timezone)

| user says | filters |
|---|---|
| "今天" / today | `--from today` |
| "昨天" / yesterday | `--from yesterday --to yesterday` |
| "最近一小时 / 最近30分钟" | `--from -1h` / `--from -30m` |
| "最近三天 / 最近一周" | `--from -3d` / `--from -7d` |
| "上周" | `--from <last Monday> --to <last Sunday>` (compute dates) |
| "10月20日到22日 / 从10月20日以来" | `--from 2026-10-20 --to 2026-10-22` / `--from 2026-10-20` |
| "10月20日下午之后" | `--from 2026-10-20T12:00:00` |

Values accept `today`, `yesterday`, `-Nm`, `-Nh`, `-Nd`, `-Nw`, `YYYY-MM-DD`,
and ISO datetimes. `--from` starts at 00:00 of a date; `--to` ends at 23:59:59.

### Role: who said it (`--role` filters, `--prefer` boosts — different!)

| user says | parameter |
|---|---|
| "我说的 / 我提问的 / 用户消息 / 我当时让…" | `--role user` (assistant messages excluded) |
| "agent 回复的 / 助手说的 / 模型的回答" | `--role assistant` |
| "全部都搜，但我说的优先 / 排前面" | `--prefer user` (NOT a filter — everything is searched, user hits ranked first) |
| "都搜，agent 的回复靠前" | `--prefer assistant` |

**Rule of thumb: 「只要 / 仅」 → `--role`; 「优先 / 靠前 / 但也搜其他的」 → `--prefer`.**
Harness-injected "user" rows (environment blocks, skill catalogs, hook output)
are excluded by default so `role=user` means real prompts; `--include-injected`
/ `include_injected=true` adds them back.

### Field scope, tools, and models

| user says | parameter |
|---|---|
| "只在正文里搜 / 排除工具输出噪音" | `--in text` (or `fields="text"`; valid: `text`, `reasoning`/`thinking`, `tools`, `outputs`) |
| "只在命令输出/日志里搜" | `--in outputs` |
| "只在思考过程里搜" | `--in thinking` |
| "跑过命令的 / 执行了 shell / 跑了测试" | `--tool Bash` (dsh 用 `bash`；antigravity/agy 用 `run_command`；读写文件 `read_file`/`edit_file`/`write_file`) |
| "改过代码 / 编辑过文件的会话" | `--tool Edit,Write` (works on BOTH `search` and `sessions`) |
| "某个模型跑的会话" | `--model GLM-5.3` or glob `--model "GLM-5*"` (case-insensitive) |
| "不确定工具名" | run `sessiondex tools [--agent NAME]` first (millisecond-fast) |

### Scope: session vs message vs subagent

| user says | approach |
|---|---|
| "哪个会话 / 哪次对话 / 定位会话" | `sessiondex sessions "kw" …` (returns `best_message_id` & `best_snippet`) |
| "哪条消息 / 具体哪句" | `sessiondex search "kw" …` (message rows with `id`) |
| "按时间顺序看某个会话里的一段" | `search_sessions(session_id=…, order="ts", date_from=…, date_to=…)` |
| "包括主会话和子 agent" | omit the subagent flag (default includes BOTH) |
| "只要子 agent / 仅子代理" | `--subagent` (`subagent=true` — **excludes** main sessions) |
| "只要主会话 / 不算子 agent" | `--main-only` (`subagent=false`) |
| "在 xx 项目 / xx 仓库里的会话" | `--cwd "/path/to/project*"` (prefix or glob) |
| "只查归档会话 / 冷备会话" | `--storage archived` (`storage="archived"` — searches `.sdx` archives only) |
| "只查当前活跃/未归档会话" | `--storage live` (`storage="live"`; omit or `"all"` to search both seamlessly) |

## Reading a session (`read_session` / `sessiondex export`)

| need | call |
|---|---|
| orient in a long session | `read_session(session_id, format="outline")` |
| the conversation, no tool noise | `read_session(session_id, format="dialogue")` — text only |
| what happened incl. tool calls (default) | `read_session(session_id)` — markdown, `parts="compact"` |
| exact commands / diffs / outputs | `read_session(session_id, parts="full")` or `"tools_only"`, with `start`/`end` |
| around a search hit | `read_session(session_id, around_message_id=<id>, context=3)` |
| the last few turns | `read_session(session_id, tail=4)` |
| only prompts / only replies | `role="user"` / `role="assistant"` |
| write the transcript to a file | `read_session(session_id, output_path="/tmp/session.md")` → returns a small manifest |
| token / cache telemetry | `include_usage=True` (off by default), or `sessiondex stats <agent> <id>` |

`parts`: `dialogue` (text) · `compact` (text + tool-call summaries, default) ·
`standard` (+ thinking + 500-char output previews) · `full` / `tools_only`
(full inputs & outputs), or a comma list with +/- modifiers
(`"text,tool_outputs"`, `"standard,-thinking"`; add `raw` for raw records).
`format`: `auto` (markdown; by `output_path` extension when writing) · `text` ·
`json`/`jsonl` · `html` · `outline` — or a preset as shorthand
(`format="dialogue"`). `max_tool_output_chars` caps each tool output.
`strip_reminders` (on by default in MCP) drops injected environment /
skill-catalog / hook text.

## Worked examples

```bash
# "搜索 zcode 今天含有 ch011 的会话"
sessiondex sessions "ch011" --agent zcode --from today --json --compact

# "只搜正文里的 ECONNREFUSED，我说的排前面"
sessiondex search "ECONNREFUSED" --in text --prefer user --from -24h --json

# "昨天在 vBookmarks 项目里编辑过文件的会话"
sessiondex sessions --cwd "/home/*/vBookmarks*" --from yesterday --to yesterday --tool Edit,Write --json

# "先看某个大会话的目录，再把第 12..20 条连完整工具输出导出成 Markdown"
sessiondex export auto sess_ccbada56 -f outline
sessiondex export auto sess_ccbada56 --start 12 --end 20 -P full --max-tool-output 4000 -o /tmp/turn4.md

# "把某次对话的纯文本交流（去掉思考、工具和系统提醒）落盘为 txt"
sessiondex export auto 11111111 -P dialogue --strip-reminders -o /tmp/chat.txt
```

```python
# MCP: locate → read
search_sessions(q="socket hang up", date_from="-7d", order="ts", limit=10)
read_session(session_id="sess_cf0717b2…", around_message_id=202615, context=3, parts="standard")
read_session(session_id="sess_cf0717b2…", format="outline")        # first, for a long session
read_session(session_id="sess_cf0717b2…", format="dialogue", output_path="/tmp/handoff.md")
```
