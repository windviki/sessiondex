# Agent session data formats

Field-level notes from reverse-engineering each agent's local storage (as of
2026-10). sessiondex normalizes all of them into one `MessageRecord` shape.

Normalization target:

```
MessageRecord(agent, session_id, ts_ms(epoch ms), role(user|assistant),
              text, reasoning, tools[{name, input_summary, output}],
              locator{kind,path|db,line|message_id}, subagent, cwd)
```

Tool outputs (the `output` field, capped by `SESSIONDEX_TOOL_OUTPUT_CAP`,
default 64 KB per call) are attached back to the assistant message that
issued the call and enter the full-text index; only a short preview is
stored for display.

## Claude Code — `~/.claude/projects/<sanitized-cwd>/<uuid>.jsonl`

- One JSONL file per session; file name = session UUID; subagent
  transcripts at `<proj>/<uuid>/subagents/agent-*.jsonl` and nested workflow
  runs at `<proj>/<uuid>/subagents/<nested...>/agent-*.jsonl`
  (`isSidechain: true`). Honors `CLAUDE_CONFIG_DIR` as well as
  `SESSIONDEX_CLAUDE_DIR`.
- Record: `type` ∈ `user|assistant|system|summary|ai-title|custom-title|…`;
  `custom-title` (`customTitle`) and `ai-title` (`aiTitle`) populate the
  session title (custom titles take precedence). Timestamps are ISO
  8601 strings; `cwd` on every record; `message.content` is a string or a
  block array (`text`, `thinking`, `tool_use`, `tool_result`).
- `tool_use` blocks carry the tool name; `tool_result` blocks arrive inside
  the *next* `user` record together with a top-level `toolUseResult`.

## Qoder — `~/.qoder-cn/projects/<sanitized-cwd>/<uuid>.jsonl`

Claude-Code-compatible JSONL. Same block model; `sessionId` on every
record; first lines carry `workspace-directories` / `runtime-config`. Human
input is usually a plain string content.

## Kimi Code — `~/.kimi-code/sessions/wd_<name>_<hash>/session_<uuid>/`

- `state.json`: `{id, title, cwd|workDir, createdAt, updatedAt, agents{main, agent-N}}` —
  timestamps are epoch ms **or** ISO strings depending on version. Both `cwd`
  and newer `workDir` are read; `title` is used when present.
- Per agent stream `agents/<agentId>/wire.jsonl` (event protocol ~1.5):
  - `agent.message.appended` → `message.message.{role, content[]}` (text
    blocks `{"type":"text"}`, thinking blocks use the key **`think`**);
    outer `time` is epoch ms, inner `createdAt` ISO.
  - `context.append_loop_event` wrapping `event.type` `tool.call`
    (name in `event.name`, args in `event.args`) / `tool.result`
    (`event.result.output`).
  - Newer streams use `context.append_message` with a direct `{role, content}`
    payload for user messages. Assistant work is grouped by `turnId` and
    `step`: `step.begin`, `content.part` (`part.text` / `part.think`), tool
    events, then `step.end` (model may appear on `profile.bind`, `llm.request`,
    `usage.record`, or `step.end`). Tool-only steps are indexed too.
- Legacy tool calls attach to the most recent assistant message. Step-based
  calls attach to their own step; incremental scans retain a rewind marker
  until `step.end` so results appended later are not lost.

## dsh (DeepSeek) — `~/.dsh/sessions/<sanitized-cwd>/<session-dir>/`

- Session dir `session-<uuid>` (main) or bare `<uuid>` (subagent, header
  `origin: "subagent"`); payload `session.v4.jsonl.zstd` — **zstd-compressed
  JSONL, possibly multiple concatenated frames**.
- First record: `{"type":"session","version":4,"id","createdAt","cwd","origin"}`.
- Envelope `{"type","seq","time"(epoch ms),"data"}` with types:
  - `user/message` → `data.content[]` text blocks
  - `assistant/message` → `data.message.content[]` (`reasoning`, `text`,
    `tool-call` blocks whose `arguments` is a **JSON-encoded string**)
  - `tool/call`, `tool/result` → `data.message.content[]` with
    `toolCallId` correlation
- Legacy `session.jsonl.zstd` (version 0) is parsed with the same envelope
  rules where possible.

## ZCode — `~/.zcode/cli/db/db.sqlite` (WAL)

- Tables `session` / `message` / `part` with JSON `data` columns.
- `session`: `id` (`sess_<uuid>`, subagents `sess_subagent_agent_<uuid>`),
  `directory` (= cwd), `title`, `task_type` ∈ `interactive|subagent_child|fork`,
  `time_created`/`time_updated` epoch ms.
- `message.data`: `role`, `time.created` (ms), optional `path.cwd` /
  `contextSnapshot.envInfo.cwd`.
- `part.data` types: `text`, `reasoning`, `tool`
  (`{callID, tool, state{status, input, output}}`), `step-start`,
  `step-finish`, `timeline`.

## OpenCode — `~/.local/share/opencode/opencode.db` (WAL)

Same three-table shape as ZCode: `session.id` `ses_…`,
`directory` = cwd, `title`, `parent_id` (non-null ⇒ subagent),
epoch-ms `time_created`/`time_updated`; `message.data.role`; `part.data`
with `text` / `reasoning` / `tool` (`data.tool` is the tool name,
`state.input/output` the payload). The path is the same on native Windows.
sessiondex honors `SESSIONDEX_OPENCODE_DB`, OpenCode's `OPENCODE_DB`, and
`XDG_DATA_HOME` (`$XDG_DATA_HOME/opencode/opencode.db`).

## Antigravity (`agy`) — `~/.gemini/antigravity-cli/` and `~/.gemini/antigravity/`

Both the CLI directory (`~/.gemini/antigravity-cli`) and the Desktop/App
directory (`~/.gemini/antigravity`) share the same layout and are discovered
by default when `SESSIONDEX_ANTIGRAVITY_DIR` / `SESSIONDEX_PROVIDERS_DIR` are
not set (deduplicated by conversation id).

- One directory per conversation under `brain/<conversation-uuid>/`, so
  every `invoke_subagent` child (e.g. a `judge`) is a session of its own.
  `conversation_summaries.db` (table `conversation_summaries`) maps each id
  to its `title`, `workspace_uris` (JSON list of `file://` URIs) and
  `parent_conversation_id` (non-empty ⇒ subagent); `annotations/<uuid>.pbtxt`
  holds a `title:"…"` fallback.
- `brain/<uuid>/.system_generated/logs/transcript_full.jsonl` — one JSON
  step per line, told apart by `source` / `type`; timestamps are ISO 8601:
  - `USER_EXPLICIT` / `USER_INPUT` → `content` wraps the prompt in
    `<USER_REQUEST>…</USER_REQUEST>` and appends CLI metadata (current
    time, skill bodies, setting changes), which is not indexed.
  - `MODEL` / `PLANNER_RESPONSE` → `model`, `thinking`, `tool_calls[]`
    (`name`; `args` is a JSON object **or** a JSON-encoded string) and
    `content` on a final answer.
  - `MODEL` / `GENERIC` → one tool output per line (`content`, or `error`
    on a failed step), in the order of the `tool_calls` right before it.
  - `SYSTEM` / `SYSTEM_MESSAGE` → messages passed between agents; in a
    subagent conversation the `[Message] … sender=<parent> … content=…` one
    is the delegated task and is indexed as that conversation's user turn.
- `transcript.jsonl` is the same stream with long fields clipped and `args`
  flattened to strings; it only stands in when the full file is missing.
- `conversations/<uuid>.db` (protobuf step payloads) and the byte-chunked
  copies under `logs/chunks/` are not read. The database is still what tells
  a live conversation from a deleted one: `agy conversations clean` removes
  it and the summaries row but leaves `brain/<uuid>/` (transcript included)
  on disk, so a transcript without a database is skipped whenever the
  summaries database is readable and does not list it.

## VS Code Copilot Chat — `User/{workspaceStorage/<hash>/chatSessions,globalStorage/emptyWindowChatSessions,profiles/*}/*.{jsonl,json}`

- Depending on the VS Code version, a conversation is either a JSONL **patch
  stream** or a complete version-3 JSON **snapshot**. Both contain `sessionId`,
  `creationDate`, optional `customTitle`, and `requests[]`; snapshots are read
  directly, including pretty-printed JSON, while patch streams are replayed.
  Sessions opened in an empty window live under
  `User/globalStorage/emptyWindowChatSessions/` (and per-profile equivalents
  under `User/profiles/<id>/`) with no workspace folder.
- The workspace folder comes from
  the sibling `workspaceStorage/<hash>/workspace.json` (`folder` / `workspace`
  `file://` URI, percent-decoded and NFC-normalized; `vscode-remote://` URIs
  also decode to their remote path). On Windows the user root is
  `%APPDATA%\Code\User` (with corresponding Insiders/Exploration/VSCodium
  editions), on macOS `~/Library/Application Support/Code/User`, and on Linux
  `~/.config/Code/User`. Portable VS Code is discovered via
  `%VSCODE_PORTABLE%\user-data\User`. Drive-letter and UNC file URIs are
  converted to native-usable paths.
- In JSONL files, each line is an op: `{"kind":0,"v":{…}}` is the initial state (`sessionId`,
  `creationDate`, optional `customTitle`, `requests[]`); `{"kind":1,"k":[…],"v":…}`
  sets a path (e.g. `customTitle`); `{"kind":2,"k":[…],"v":[…],"i":n}`
  truncates an array at optional index `i` before appending `v` — `["requests"]`
  adds or rewrites conversation turns, `["requests", i, "response"]` updates
  response items for turn `i`; `{"kind":3,"k":[…]}` deletes a property.
- A request has `timestamp` (epoch ms), optional `responseTimestamp`, `modelId`,
  `message` (`text`, `parts`) and a `response` item list: `thinking` (`value`
  as a string or string array, `id`; an empty continuation
  repeats the same id), streamed text as `{"value": "…"}` chunks (interleaved
  with `inlineReference`), and `toolInvocationSerialized` entries (`toolId`,
  `toolCallId`, `invocationMessage`/`pastTenseMessage`,
  `toolSpecificData{kind: terminal|subagent|todoList|input}` carrying the
  command, terminal output and exit code; `resultDetails` stores URI arrays or
  an `{input, output, isError}` object).
  A retried response can re-append items, so tool calls are merged by
  `toolCallId` and thinking blocks deduped by `id`.
- Unexpected large `kind:1` lines (request `result` metadata, token counters,
  `outputBuffer`) are skipped without parsing.

## Copilot agent host / CLI — `~/.copilot/session-state/<uuid>/`

The home directory is the same on Windows. sessiondex honors Copilot CLI's
`COPILOT_HOME` override as well as `SESSIONDEX_COPILOT_DIR`.

- `workspace.yaml` (`id`, `cwd`, `name`, `created_at`, `updated_at`) plus an
  append-only `events.jsonl` whose records are
  `{"type", "data", "id", "timestamp", "parentId"}`:
  - `session.start` / `session.resume` → `context.cwd`, `selectedModel`.
  - `session.model_change` → `newModel`.
  - `user.message` → `content` (the real prompt; `transformedContent` carries
    harness reminders and is not indexed).
  - `assistant.message` → `content`, `reasoningText` (or `reasoningBlocks`),
    `model`, and `toolRequests[]` (`toolCallId`, `name`, `arguments`).
  - `tool.execution_complete` → `toolCallId`, `success`, `result.content` /
    `error.message`, attached back to the issuing tool call.
- Empty autopilot continuation `user.message` records are skipped.

## Read-only access notes for SQLite agents

ZCode / OpenCode databases are opened with a quoted `file:…?mode=ro` URI, which
handles Windows drive letters, UNC paths, spaces and URI-special characters. A read-only open can fail
when the WAL needs recovery and no writer is alive; sessiondex then copies
db + `-wal` into its cache dir and recovers the snapshot there. The agent's
own database is never written to. Antigravity's summaries database is
only consulted for titles, workspaces and parent links: it is opened
`mode=ro` with the same snapshot-copy fallback when a stale WAL needs recovery,
and an unreadable file leaves the transcripts indexable without that metadata.
