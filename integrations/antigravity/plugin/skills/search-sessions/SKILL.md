---
name: search-sessions
description: >-
  Search, inspect, and export past AI agent session histories (claude / zcode /
  kimi / dsh / qoder / opencode / antigravity / copilot) by keyword, agent kind,
  date range, role, tool type, model, or working directory via the local sessiondex
  index. Use whenever the user asks to find, locate, recall, inspect, or export
  a previous conversation or session — e.g. "搜索 zcode 今天含有 ch011 的会话",
  "find the session where we fixed the login bug", "上次关于部署的对话是哪次",
  "把那次对话导出成 markdown". Do NOT grep agent session directories or write
  ad-hoc dump scripts — always use sessiondex search/export first.
---

# Search & Export Agent Sessions (sessiondex)

`sessiondex` is a local full-text index & standardized exporter over this
machine's agent session histories (user messages, agent replies, thinking,
tool calls AND tool outputs — all fully searchable). Query and export via
`sessiondex` instead of scanning directories or writing one-off Python dump
scripts.

## Service Pre-flight (Autostart / On-Demand Start)

`sessiondex` ships a cross-platform login autostart service (`systemd` on Linux,
`launchd` on macOS, Registry Run / Startup on Windows), enabled by default
(`service.autostart = true`) and configurable via `sessiondex config service.autostart false|true`
or the Web UI Settings panel.

**Important when autostart is disabled or the service is stopped:**
Before relying on the local HTTP API, Web UI, or background auto-scanning — or if
`sessiondex status` / `sessiondex service status` reports `stopped`, HTTP requests
fail to connect, or the index is missing/stale — **start the service first**:

```bash
sessiondex service ensure --json   # idempotent: no-op if running; starts daemon if stopped
```

(Or call the MCP tool **`ensure_service`**.) `service ensure` respects
`service.autostart = false` — it starts the local daemon on demand for the current
session without re-enabling OS login autostart.

## Commands (CLI)

```bash
sessiondex service ensure [--json]                    # check & start local service if stopped (agent pre-flight)
sessiondex service status|start|stop|restart|install|uninstall|enable|disable [--json]
sessiondex search "keywords" [filters] --json         # message-level hits
sessiondex sessions "keywords" [filters] --json       # one row per conversation (with usage/cache/cost & best_snippet; --order bm25|ts|tokens|misses|cost)
sessiondex stats <agent|auto> <id-or-prefix> --json   # session & subagent token/cache/fresh/cache-miss/cost breakdown
sessiondex export <agent|auto> <id-or-prefix> -f outline                    # turn-by-turn TOC (1-3 KB)
sessiondex export <agent|auto> <id-or-prefix> -P <parts> -f <fmt> [-o FILE] # standardized extraction / file dump
sessiondex show <agent|auto> <id-or-prefix> [--around <msg_id>] --json      # full original messages
sessiondex scan [--prune]                             # incremental refresh if stale
sessiondex agents / sessiondex tools / sessiondex models [--json]           # discover values
sessiondex config [--list [--show-origin] | <key> [value] | --unset <key>]  # git-style config print / read / write
sessiondex web [--detach] [--open] / sessiondex stop                        # optional local Web UI
```

MCP tools (`ensure_service`, `search_sessions`, `list_sessions`,
`get_session_messages`, `export_session`, `list_agents`, `list_tools`,
`list_models`, `refresh_index`) take the same parameters if registered.

## Natural language → parameters

Translate the user's phrasing before calling. Multiple filters combine
freely (AND). Only include filters the user actually asked for.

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
| "最近一小时 / 最近两小时 / 最近30分钟" | `--from -1h` / `--from -2h` / `--from -30m` |
| "最近三天 / 最近一周 / -7d" | `--from -3d` / `--from -7d` |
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

### Field scope, tools, and models

| user says | parameter |
|---|---|
| "只在正文里搜 / 排除工具输出噪音" | `--in text` (or `fields="text"`; valid: `text`, `reasoning`/`thinking`, `tools`, `outputs`) |
| "只在命令输出/日志里搜" | `--in outputs` |
| "只在思考过程里搜" | `--in thinking` |
| "跑过命令的 / 执行了 shell / 跑了测试" | `--tool Bash` (dsh 用 `bash`；antigravity/agy 用 `run_command`；读写文件 `read_file`/`edit_file`/`write_file`) |
| "改过代码 / 编辑过文件的会话" | `--tool Edit,Write` (works on BOTH `search` and `sessions`!) |
| "某个模型跑的会话" | `--model GLM-5.3` or glob `--model "GLM-5*"` (case-insensitive; `sessiondex models --cwd …` lists values) |
| "不确定工具名" | run `sessiondex tools [--agent NAME]` first (indexed, millisecond-fast) |

### Scope: session vs message vs subagent

| user says | approach |
|---|---|
| "哪个会话 / 哪次对话 / 定位会话" | `sessiondex sessions "kw" …` (supports `--tool`, `--role`, `--model`, `--in`, returns `best_message_id` & `best_snippet`) |
| "哪条消息 / 具体哪句" | `sessiondex search "kw" …` (message-level with snippets and message `id`) |
| "包括主会话和子 agent" | omit subagent flag (default includes BOTH) |
| "只要子 agent / 仅子代理" | `--subagent` (`subagent=true` — **excludes** main sessions!) |
| "只要主会话 / 不算子 agent" | `--main-only` (`subagent=false`) |
| "agy 派出去的 judge / 评审子代理" | `--agent antigravity --subagent` |
| "在 xx 项目 / xx 仓库里的会话" | `--cwd "/path/to/project*"` (prefix or glob) |

## Standardized extraction & export (DO NOT write dump scripts or use `include_raw=true`)

Once you have a session id (full or unambiguous prefix; use `agent="auto"` if
unsure), use **`sessiondex export`** (CLI) or **`export_session`** (MCP) to
get **only the parts you need in the format you need**:

### Content parts (`--parts` / `-P` / `parts=`)

| preset / part | what it includes | when to use |
|---|---|---|
| `dialogue` | `text` only (skips empty tool-only steps) | Clean human–assistant conversation, handoffs, audits |
| `compact` *(default)* | `text` + tool call summaries (`name` + short input) | Concise overview of what happened without giant outputs |
| `standard` | `text` + `thinking` + `tools` + 500-char output previews | Detailed review without multi-MB outputs |
| `full` | `text` + `thinking` + `tools` + **full** tool inputs & **full** outputs | Need exact commands/file diffs/outputs without `include_raw=true` |
| `tools_only` | `tools` + full inputs + full outputs | Audit commands run or edits applied |
| Custom / modifiers | e.g. `text,tool_outputs`, `standard,-thinking`, `compact,+tool_outputs` | Combine any subset of `text,thinking,tools,tool_inputs,tool_outputs,tool_previews,raw` |

Add `--strip-reminders` (`strip_reminders=true`) to strip injected
`<system-reminder>`, `<SYSTEM_MESSAGE>`, and skill-catalog boilerplate.
Add `--max-tool-output 2000` (`max_tool_output_chars=2000`) to prevent a single
huge command output from dominating the export.

### Formats (`--format` / `-f` / `format=`)

- `outline` — compact turn-by-turn table of contents (`[#start..#end]` ranges + tool counts). **Always start here for large sessions (> 30 messages)!**
- `markdown` (`md`) — YAML frontmatter + headings + collapsible `<details>` (great for files, PRs, review packets)
- `text` (`txt`) — lightweight plain text (most token-efficient for LLM reading & grep)
- `json` / `jsonl` — structured machine-readable records with only requested parts
- `html` — self-contained single-file viewer
- `auto` — infers format from `-o` / `output_path` extension (defaults to `markdown`)

### Message selection within a session

- `--start N --end M` — 0-based canonical index slice (matches `[#start..#end]` in `outline`)
- `--tail N` (`tail=N`) — last N matching messages
- `--around <msg_id> -c 5` — context window around a search hit
- `--grep "pattern" -c 2` — only messages matching a pattern, plus ±2 surrounding messages
- `--role user` / `--main-only` / `--tool Bash,Edit` / `--from ... --to ...`

### Writing to a file (zero context bloat)

- **MCP**: `export_session(agent="zcode", session_id="sess_...", format="md", parts="dialogue", strip_reminders=True, output_path="/tmp/session.md")` — writes directly to disk and returns a tiny JSON manifest (`{path, bytes, lines, returned, total}`).
- **CLI**: `sessiondex export zcode <prefix> -P dialogue --strip-reminders -o /tmp/session.md --json`

## Recommended workflow

1. If the local service may not be running (e.g. `service.autostart = false`),
   run `sessiondex service ensure --json` (or call MCP `ensure_service`) first;
   if results look stale or the index is missing, run `sessiondex scan`
   (or `refresh_index`).
2. Locate via `sessions` (`list_sessions`) or `search` (`search_sessions`).
   Add `--in text` when tool outputs cause false positives.
3. For a small context window around a hit:
   `sessiondex export <agent> <prefix> --around <msg_id> -c 5 -P compact -f txt`
   (or `get_session_messages` with `parts="compact"` / `parts="text,tool_outputs"`).
4. For a large session you need to inspect or archive:
   - First: `export_session(..., format="outline")` → see turn map & `[#start..#end]` ranges.
   - Then: export the target turn slice (`start=`, `end=`, `parts="full"`) OR
     dump cleanly to a file (`output_path="/tmp/session.md"`, `parts="dialogue"` or `"compact"`).

## Worked examples

```bash
# "搜索 zcode 今天含有 ch011 的会话"
sessiondex sessions "ch011" --agent zcode --from today --json

# "只搜正文里的 ECONNREFUSED（不要被工具日志干扰），我说的排前面"
sessiondex search "ECONNREFUSED" --in text --prefer user --from -24h --json

# "昨天在 vBookmarks 项目里编辑过文件的会话"
sessiondex sessions --cwd "/home/*/vBookmarks*" --from yesterday --to yesterday --tool Edit,Write --json

# "先看某个大会话的目录，再把第 4 轮（#12..#19）连完整工具输出导出成 Markdown"
sessiondex export zcode sess_ccbada56 -f outline
sessiondex export zcode sess_ccbada56 --start 12 --end 20 -P full --max-tool-output 4000 -o /tmp/turn4.md

# "把某次对话的纯文本交流（去掉思考、工具和系统提醒）落盘为 txt"
sessiondex export auto 11111111 -P dialogue --strip-reminders -o /tmp/chat.txt

# "只看某次会话里最后 5 条消息里跑过的所有命令和结果"
sessiondex export claude 11111111 --tail 5 -P tools_only -f txt
```
