# sessiondex

[English](README.md)

**本地 AI 编程 Agent 会话历史的全文索引与检索服务** —— Claude Code、ZCode、
Kimi Code、dsh（DeepSeek）、Qoder、OpenCode、Antigravity（`agy`）七家会话，
一个索引统一检索。

```bash
# 「搜索 zcode 今天含有 ch011 的会话」
sessiondex search "ch011" --agent zcode --from today
sessiondex sessions "ch011" --agent zcode --from today   # 会话级结果
sessiondex sessions --model GLM-5.3 --cwd "/home/coder/writing/recabyss*"
sessiondex models --cwd "/home/coder/writing/recabyss*"  # 模型分布与时间跨度
sessiondex show zcode <session_id> --around <msg_id>     # 回读完整原文
```

## 解决什么问题

每个 CLI agent 都用自己的格式在本地落盘会话记录（JSONL、事件流、zstd 压缩
JSONL、SQLite……共七种）。想找「上周二那次对话」，只能手工 grep 几百 MB 的
文件，或在选择器里翻半天。sessiondex 在这些存储之上建一层**紧凑、增量、中文
友好的全文索引**，并通过 CLI、REST API 和 MCP 工具暴露出来 —— 任何 agent 都
能直接调用，而不必自己去扫目录。

## 设计原则：全文检索，但不存储你的数据

sessiondex 是**索引层，不是数据湖**：

- FTS5 索引采用 **contentless 模式**（`content=''`）：磁盘上只有倒排索引。
  检索覆盖 **100% 的消息正文、思考块和工具输出**，但不落任何可还原的
  文本副本。
- 存储行只保留截断摘录用于展示：正文 2 KB、思考 1 KB、工具名 + 200 字符
  输入摘要 + 1 KB 输出预览。命中落在摘录之外时，snippet 会按 locator
  **回读 agent 原始存储**动态重新生成。
- 工具输出**默认全量入索引**（`SESSIONDEX_TOOL_OUTPUT_CAP` 控制单次调用
  上限，默认 64 KB，`0` = 不限）。
- 实测：约 4.3 GB 历史（15.7 万条消息）索引后约 890 MB —— 约为源数据的
  20%，全文零副本。摘录上限可用 `SESSIONDEX_TEXT_CAP` /
  `SESSIONDEX_REASONING_CAP` 调整。
- Agent 存储一律**只读打开**（SQLite 用 `mode=ro`；WAL 异常时复制快照恢复，
  绝不写原库）。

## 支持的 agent 与格式

| agent | 存储位置 | 格式要点 |
|---|---|---|
| claude | `~/.claude/projects/**.jsonl` | 每会话一个 JSONL + 子 agent 转录 |
| zcode | `~/.zcode/cli/db/db.sqlite` | session/message/part 三表 SQLite（ZCode 3.15 与 3.16+ 用同一个库、同一套 schema，3.16 仍把会话写在这里） |
| kimi | `~/.kimi-code/sessions/**/wire.jsonl` | 事件流，每 agent 一条 wire |
| dsh | `~/.dsh/sessions/**/session.v4.jsonl.zstd` | zstd 压缩的信封记录 |
| qoder | `~/.qoder-cn/projects/**.jsonl` | Claude 风格 JSONL |
| opencode | `~/.local/share/opencode/opencode.db` | session/message/part 三表 SQLite |
| antigravity | `~/.gemini/antigravity-cli/brain/**/transcript_full.jsonl` | 每会话一个步骤 JSONL；`judge` 子 agent 是独立会话 |

所有路径可用环境变量覆盖（`SESSIONDEX_<AGENT>_DIR` 等）。七种格式的字段级
逆向结论见 [docs/data-formats.md](docs/data-formats.md)。

## 快速开始

```bash
git clone https://github.com/windviki/sessiondex && cd sessiondex
uv venv && uv pip install -e '.[dev]'   # 或 python -m venv .venv && .venv/bin/pip install -e '.[dev]'

sessiondex scan       # 增量索引所有已发现的 agent
sessiondex search "ch011" --agent zcode --from today
sessiondex serve      # 可选：REST + MCP 服务 http://127.0.0.1:8765
```

要求 Python ≥ 3.10，SQLite 需带 FTS5（3.11+ 标配）。

## 检索条件（可任意组合）

| 条件 | CLI | REST/MCP |
|---|---|---|
| 关键词（支持中文，多词 AND） | 位置参数 | `q` |
| agent 种类 | `--agent zcode` | `agent=zcode,claude` |
| 用户/agent 消息（过滤） | `--role user\|assistant` | `role=user` |
| 某类消息优先（不过滤，排前面） | `--prefer user` | `prefer=user` |
| 日期 | `--from today --to yesterday` | `date_from=today&date_to=-7d` |
| 工具调用类型 | `--tool Bash` | `tool=Bash,Read` |
| 模型 | `--model GLM-5.3`（可重复） | `model=GLM-5.3,deepseek-flash` |
| 会话工作目录 | `--cwd "/src/project*"` | `cwd=/src/project*` |
| 精确会话 | `--session <id>` | `session=<id>` |
| 仅子会话 / 仅主会话 | `--subagent / --main-only` | `subagent=true/false` |
| 排序 | `--order bm25\|ts` | `order=ts` |

日期支持 `today`、`yesterday`、`-7d`、`-2w`、`YYYY-MM-DD` 和 ISO 时间，
按本地时区解释。命中结果带 `<mark>` 高亮 snippet、session id 和回读原文用
的 locator。

## 三种调用方式

- **CLI** —— `scan` / `search` / `sessions` / `models` / `show` / `status` /
  `agents` / `tools` / `serve` / `mcp`（列表/检索命令都支持 `--json`）。
  模型从各 agent 原始记录解析：zcode/opencode 的 `modelId`、dsh 的
  `source.model`、kimi 的 `llm.request.modelAlias`、claude/qoder 的
  `message.model`、antigravity 的 `model`；索引新增 `messages.model` 与 `sessions.models`。
- **REST API** —— FastAPI，默认 `127.0.0.1:8765`（绑定地址与 token 可配），
  `/docs` 有交互式文档。端点见 [docs/api.md](docs/api.md)。
- **MCP server** —— stdio（`sessiondex mcp`，零常驻）或 streamable-HTTP
  （`serve` 时挂载在 `/mcp`）。七个 agent 的注册片段见
  [integrations/mcp.md](integrations/mcp.md)。
- **Agent skill 与插件** —— 自然语言→参数映射指南
  （[integrations/skills/search-sessions/SKILL.md](integrations/skills/search-sessions/SKILL.md)），
  可装进全部七个 agent 的 skill 目录（zcode / claude / kimi / opencode /
  dsh / qoder / antigravity，安装矩阵见 [integrations/skills.md](integrations/skills.md)），
  并提供原生 Antigravity（`agy`）插件包
  （[integrations/antigravity/plugin](integrations/antigravity/README.md)），
  装好后 agent 会主动调用而不是自己扫目录。

## 索引原理

- **分词** —— ASCII 词小写化为 token；CJK 连续段切成字符二元组（bigram），
  因此 `启动`、`ch011 模块` 这类查询等效于子串匹配。索引与查询用同一分词器
  （FTS5 `unicode61` 作用于预分词流）。
- **Contentless FTS** —— 倒排索引覆盖完整正文、思考与工具输出，不存文档
  文本；排序用带列权重的 bm25（正文 > 工具调用 > 思考 > 工具输出）。
- **增量扫描** —— JSONL 源按字节偏移水位续扫（size + mtime 判断变化）；zstd
  源变化时整文件重析（单文件很小）；SQLite 源按 `message`/`part` 的 rowid
  水位增量，按稳定 message id 去重 upsert。`--full` 全量重建（同时回收
  contentless 孤儿 posting 占用的空间）。
- **无常驻要求** —— 每个命令直接打开 SQLite 索引；`serve` 模式可选开启后台
  定时重扫线程。

更多细节见 [docs/architecture.md](docs/architecture.md)。

## 开发

```bash
uv pip install -e '.[dev]'
pytest               # 80+ 测试，七种格式全部用合成 fixture
```

测试为每种 agent 格式构造微型假会话库 —— 不需要也不会提交任何真实会话数据。

## 许可

MIT —— 见 [LICENSE](LICENSE)。
