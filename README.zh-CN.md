# sessiondex

[English](README.md)

**本地 AI 编程 Agent 会话历史的全文索引与检索服务** —— Claude Code、ZCode、
Kimi Code、dsh（DeepSeek）、Qoder、OpenCode、Antigravity（`agy`）、
VS Code Copilot 八家会话，一个索引统一检索。

```bash
# 「搜索 zcode 今天含有 ch011 的会话」
sessiondex search "ch011" --agent zcode --from today
sessiondex sessions "ch011" --agent zcode --from today           # 会话级结果
sessiondex sessions --model "GLM-5*" --cwd "/home/coder/writing/recabyss*"
sessiondex models --cwd "/home/coder/writing/recabyss*"          # 模型分布与时间跨度
sessiondex show zcode <session_id> --around <msg_id>             # 回读完整原文
sessiondex export zcode <前缀或完整ID> -f outline                 # 先看大纲目录
sessiondex export zcode <前缀或完整ID> -P dialogue -o /tmp/chat.md # 标准化导出纯对话
```

## 解决什么问题

每个 CLI agent 都用自己的格式在本地落盘会话记录（JSONL、补丁流、事件流、zstd
压缩 JSONL、SQLite……共八种）。想找「上周二那次对话」，只能手工 grep 几百 MB 的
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
| claude | `~/.claude/projects/**.jsonl` | 每会话一个 JSONL + 扁平与嵌套 workflow 子 agent 转录 + `ai-title`/`custom-title` |
| zcode | `~/.zcode/cli/db/db.sqlite` | session/message/part 三表 SQLite（ZCode 3.15 与 3.16+ 用同一个库、同一套 schema，3.16 仍把会话写在这里） |
| kimi | `~/.kimi-code/sessions/**/wire.jsonl` | 事件流，每 agent 一条 wire（兼容 `state.json` 的 `cwd`/`workDir`） |
| dsh | `~/.dsh/sessions/**/session.v4.jsonl.zstd` | zstd 压缩的信封记录 |
| qoder | `~/.qoder-cn/projects/**.jsonl` | Claude 风格 JSONL |
| opencode | `~/.local/share/opencode/opencode.db` | session/message/part 三表 SQLite |
| antigravity | `~/.gemini/antigravity-cli/brain/**/transcript_full.jsonl` + `~/.gemini/antigravity/brain/**/transcript_full.jsonl` | 每会话一个步骤 JSONL；`judge` 子 agent 是独立会话 |
| copilot | VS Code `User/{workspaceStorage/*/chatSessions,globalStorage/emptyWindowChatSessions,profiles/*}/*.{jsonl,json}` + `~/.copilot/session-state/*/events.jsonl` | 补丁流 JSONL 与完整 JSON 快照（requests → 用户消息 + 助手响应项/工具）；agent-host 事件 JSONL |

所有路径可用环境变量覆盖（`SESSIONDEX_<AGENT>_DIR` 等）。八种格式的字段级
逆向结论见 [docs/data-formats.md](docs/data-formats.md)。现已适配原生 macOS 与
Windows 路径、便携版 VS Code、`CLAUDE_CONFIG_DIR`、`XDG_DATA_HOME`、
`OPENCODE_DB` 和 `COPILOT_HOME`；Windows 索引默认位于
`%LOCALAPPDATA%\sessiondex\index.sqlite`。详见
[macOS 安装与集成指南](docs/macos.md)与
[Windows 安装与集成指南](docs/windows.md)。

## 快速开始

```bash
git clone https://github.com/windviki/sessiondex && cd sessiondex
uv venv && uv pip install -e '.[dev]'   # 或 python -m venv .venv && .venv/bin/pip install -e '.[dev]'

sessiondex scan       # 增量索引所有已发现的 agent
sessiondex search "ch011" --agent zcode --from today
sessiondex web        # 本地 Web 检索页 + REST API + MCP：http://127.0.0.1:8765/
sessiondex serve -d   # 或后台常驻运行（用 `sessiondex stop` 停止）
```

### 本地 Web 检索页、类 git 配置读写与跨平台自启动服务

`sessiondex web` / `sessiondex serve` 内置一个零外部依赖、可离线运行的单文件 Web 页面
（默认监听 `http://127.0.0.1:8765/`，兼容 code-server `/proxy/<port>/` 相对路径），用于快速
人工检索与浏览全部 8 个 agent 的会话：支持按项目目录分组、多维度组合检索、命中消息精准跳转
高亮、右侧轮次大纲导航、Edit 工具红绿 Diff 渲染、原文 Raw JSON 查看、90 天活跃热力图与高频词云、
**右上角设置入口（快捷键 `,`）**以及一键导出多种格式。

配置文件默认为 `~/.config/sessiondex/config.toml`（macOS/Linux）或 `%APPDATA%\sessiondex\config.toml`
（Windows），支持 `SESSIONDEX_CONFIG` / `-f` 覆盖，提供完整打印与**类 `git config` 的单项读写接口**（也可直接在 Web 页面设置中修改）：

```bash
sessiondex config                           # 打印完整配置表与生效来源
sessiondex config --list --show-origin      # 扁平 key=value 列表（附 default/file/env 来源）
sessiondex config web.enabled               # 读取单项配置（等价于 --get <key>）
sessiondex config server.port 9000          # 写入单项配置到 config.toml
sessiondex config service.autostart false   # 关闭各平台自启动并自动卸载自启动项
sessiondex config --unset server.port       # 删除该项恢复默认
sessiondex config --init [--no-web] [--no-autostart]
```

**跨平台开机自启动与未自启动时的 Agent 按需启动：**
- 各平台登录自启动服务**默认开启**（`service.autostart = true`）：Linux 使用 `systemd --user`（无 systemd 时回退 XDG autostart），macOS 使用 `launchd` LaunchAgent，Windows 使用注册表 `HKCU\...\Run`（优先 `pythonw.exe` 无黑框，回退 Startup 目录）。执行 `sessiondex config --init`、`sessiondex service install/enable` 或 `sessiondex serve -d` / `web -d` 时自动注册。
- 可随时通过 `sessiondex config service.autostart false`、`sessiondex service disable`、`SESSIONDEX_AUTOSTART=0` 或 Web 页面设置关闭自启动。
- 当未开启自启动或服务尚未启动时，Agent 和脚本可在需要 Web 页面、HTTP API 或后台自动扫描时调用 **`sessiondex service ensure`**（或 MCP 工具 **`ensure_service`**）幂等拉起本地后台服务，且不会重新开启系统自启动（检索与读会话工具直读索引，无需预先调用）：

```bash
sessiondex service status                   # 查看运行状态与系统自启动注册状态
sessiondex service ensure                   # 幂等确保服务已启动（仅 Web/HTTP/后台扫描需要）
sessiondex service install / uninstall      # 注册或移除当前平台自启动服务
sessiondex service enable / disable         # 修改 service.autostart 并同步系统自启动
sessiondex service start / stop / restart
```

配置优先级：CLI 参数 > `SESSIONDEX_*` 环境变量 > `config.toml` > 默认值。

要求 Python ≥ 3.10，SQLite 需带 FTS5（Python 3.11 通常默认启用）。兼容仅支持
旧版 FTS5 的 SQLite 3.38，不依赖 `contentless_delete`。

原生 Windows PowerShell 可直接安装运行，无需激活虚拟环境：

```powershell
python -m venv .venv
& .\.venv\Scripts\python.exe -m pip install -e '.[dev]'
& .\.venv\Scripts\sessiondex.exe scan
```

[Windows 指南](docs/windows.md)包含 Git Bash 命令、各 agent 路径、MCP/skill
注册和验证步骤。

## 检索条件（可任意组合）

| 条件 | CLI | REST/MCP |
|---|---|---|
| 关键词（支持中文，多词 AND） | 位置参数 | `q` |
| 字段限定（只搜正文/思考/工具/输出） | `--in text,outputs` | `fields=text,outputs` |
| agent 种类 | `--agent zcode`（可重复或逗号分隔） | `agent=zcode,claude` |
| 用户/agent 消息（过滤） | `--role user\|assistant` | `role=user` |
| 某类消息优先（不过滤，排前面） | `--prefer user` | `prefer=user` |
| 日期 / 时间 | `--from -2h` / `--from today --to yesterday` | `date_from=today&date_to=-7d` |
| 工具调用类型 | `--tool Bash,Read` | `tool=Bash,Read` |
| 模型（不区分大小写，支持通配符） | `--model "GLM-5*"` | `model=GLM-5*,deepseek-flash` |
| 会话工作目录 | `--cwd "/src/project*"` | `cwd=/src/project*` |
| 指定会话（完整 ID 或前缀） | `--session <id或前缀>` | `session=<id>`（REST）/ `session_id=<id>`（MCP） |
| 仅子会话 / 仅主会话 | `--subagent / --main-only` | `subagent=true/false` |
| 存储层级（实时 / 归档） | `--storage all\|live\|archived` | `storage=all\|live\|archived` |
| 排序 | `--order bm25\|ts\|tokens\|misses\|cost` | `order=bm25\|ts`（消息）/ `+\|tokens\|misses\|cost`（会话） |
| 紧凑行 / 自动放宽 / 注入消息 | `--compact`、`--relaxed`、`--include-injected` | MCP 默认开启（`verbose`/`strict`/`include_injected`）；REST 按需开启 |

日期支持 `today`、`yesterday`、`-30m`、`-2h`、`-7d`、`-2w`、`YYYY-MM-DD` 和 ISO
时间，按本地时区解释。命中结果带 `<mark>` 高亮 snippet、session id 和回读原文用
的 locator。

## 标准化会话导出（不再手写 dump 脚本）

检索定位会话后，可直接按**所需内容片段**和**目标格式**标准化提取或落盘，不再需要
各 agent 自己写脚本 dump 文本文件或传 `include_raw=true` 撑爆上下文：

```bash
# 1. 大会话先看大纲目录（含每轮的 [#start..#end] 索引范围与工具统计）
sessiondex export zcode <id或前缀> -f outline

# 2. 按轮次范围定向导出完整内容（含未截断的工具参数与输出）
sessiondex export zcode <id或前缀> --start 12 --end 20 -P full -o /tmp/turn.md

# 3. 只导出干净的用户/助手对话（去掉思考、工具噪音和系统注入提示词）
sessiondex export auto <id或前缀> -P dialogue --strip-reminders -o /tmp/chat.txt

# 4. 会话内按关键词过滤（附带前后 2 条上下文）导出 JSONL，或最后 10 条导出自包含 HTML
sessiondex export claude <id> --grep "backoff" -c 2 -f jsonl
sessiondex export claude <id> --tail 10 -P standard,-thinking -o /tmp/review.html
```

- **格式（`--format` / `-f`）**：`markdown`（`md`）、`text`（`txt`）、`json`、
  `jsonl`、`html`（单文件自包含浏览页）、`outline`（轮次目录），或 `auto`（按
  `-o` 扩展名自动识别）。
- **内容部分（`--parts` / `-P`）**：预设 `dialogue`（纯对话正文）、`compact`（正文+
  工具摘要，默认）、`standard`（正文+思考+工具+输出预览）、`full`（含完整未截断
  工具输入与输出）、`tools_only`、`all`；也支持逗号自由组合与 `+`/`-` 修饰符（如
  `text,tool_outputs`、`standard,-thinking`）。
- **切片与筛选**：`--role`、`--subagent`/`--main-only`、`--tool`、`--grep` + `-c`、
  `--from`/`--to`、`--around` + `-c`、`--start`/`--end`、`--tail`、`--offset`/`--limit`，
  以及 `--max-text` / `--max-thinking` / `--max-tool-output` 长度上限、
  `--strip-reminders` 与 `--no-usage`。
- **MCP 落盘**：`read_session(..., output_path="/tmp/out.md")` 直接写文件并仅
  返回轻量 JSON 清单（字节数/行数/消息数），避免超大回传撑爆上下文；内联渲染超过
  `max_inline_chars` 时在消息/轮次边界截断并给出可续读的 `start=`。

## 无损会话归档与云端→本地冷备迁移

绝大多数 Agent 的原生“归档”仅是 UI 隐藏标记（释放 0 字节）。`sessiondex archive`
将全部 8 个 Agent 的历史会话树无损打包为不可变、自包含的 **`.sdx`（`sdx/1`）**
双层归档包（外层 `ZIP_STORED` + 内层 1 MiB 分帧 Zstd L6 规范流支持 `<1 ms` 随机定位
+ 全量 SHA-256 校验的原始转写、附属产物与媒体），通常可缩减 **83%–89%** 磁盘占用。
归档会话通过正交的 `storage = live | archive` 维度保留原 `agent` 身份，在 CLI /
REST / MCP / Web 页面中统一检索与导出，并支持外接冷盘离线安全检索。

```bash
# 1. 预览待归档老会话树、活跃锁跳过原因及非会话大缓存提示
sessiondex archive plan --older-than 30d

# 2. 安全归档（默认 --no-purge 不删源）并独立回读校验 SHA-256 与分帧
sessiondex archive run --older-than 30d
sessiondex archive verify --all
# 可选：确认后安全剥离已验签源数据（含活跃锁复检与 SQLite 离线 VACUUM INTO 压实）
sessiondex archive purge-source --batch <run_id>

# 3. 云端 -> 本地 PC 回执门控无损搬迁
sessiondex archive pack-transfer --dest-label local-pc --out transfers/batch.manifest.json
sessiondex archive export-batch --manifest transfers/batch.manifest.json --out-dir /tmp/sdx-batch --split-gb 2
# 通过 rsync / rclone / filesctl 传至本地 PC 后验签入库并生成回执：
sessiondex archive receive --manifest batch.manifest.json --source ~/Downloads/sdx-batch/ --receipt-out batch.receipt.json
# 回执传回云端后安全释放空间：核对回执 -> 删 .sdx -> 保留 ledger 搬迁存根 -> 压实 index.sqlite
sessiondex archive purge-cloud --receipt batch.receipt.json --compact-index

# 4. 多挂载点冷盘管理、归档检索、审计台账、独立缓存清理与按需原生还原
sessiondex archive mounts add cold_hdd /Volumes/ColdDrive/sessiondex-archive --removable
sessiondex archive mounts list
sessiondex search "ch011" --storage archived
sessiondex archive restore zcode <session_id>
sessiondex archive ledger --limit 30             # 查看归档/删源/删除/还原审计台账
sessiondex archive clean-caches --apply          # 显式清理 `plan` 提示的非会话大缓存

# 5. 永久删除会话（不可逆；醒目红色风险警告 + 影响范围预览）
sessiondex delete <id或前缀> --dry-run            # 先只读预览影响范围（活会话树 + .sdx 归档）
sessiondex delete claude <id或前缀>               # 显式红色高危确认提示
sessiondex delete --agent claude --older-than 60d --scope live --yes
```

安全默认策略（`config.toml` `[archive]` 段）：`include_antigravity_db = false`、
`include_opencode_events = false`、`include_kimi_server_events = false`（需要原生
恢复或完整流式事件时均可按需开启）；非会话大缓存仅提示、绝不在归档时静默删除。完整
设计与实测基准见
[docs/proposals/2026-12-31-lossless-archive-design.md](docs/proposals/2026-12-31-lossless-archive-design.md)。

## 调用方式

- **Web 检索页** —— `sessiondex web` / `sessiondex serve` 在 `http://127.0.0.1:8765/`
  托管内置单页应用（可在 `config.toml` 设置 `[web] enabled = false`、环境变量
  `SESSIONDEX_WEB=0` 或 `--no-web` 关闭）。覆盖全部 8 个 agent，支持项目分组、
  `All`/`Live`/`Archived` 存储层级筛选、`ARCHIVED`/`OFFLINE` 徽标、完整会话生命周期管理
  （一键 **Archive** 快捷归档与可选验签删源、醒目红色 **Delete** 永久删除弹窗含影响范围/
  双副本范围选择/强制勾选确认与“改为归档”防误删入口、归档会话一键 **Verify** 验签与
  **Restore** 还原、搜索列表与侧栏多选 **Batch 批量归档/删除**，以及顶栏 **Storage** 存储维护中心
  用于 FTS5 索引压实、非会话缓存清理、归档去重与审计台账查看）、
  归档产物与媒体预览抽屉、离线挂载（503）与搬迁存根（410）友好提示、多条件检索、
  命中跳转高亮、轮次大纲、Edit Diff、会话/子 agent 级 Token/缓存命中/Fresh/大额缓存失效/
  原生费用统计、活跃热力图与高频词云、可视化设置弹窗（`,`，含实时 Archive Mounts 在线状态表）、一键导出。
- **CLI** —— `scan`（支持 `--prune`、`--archive-only` 与单 agent `--full --agent X`）/ `search` /
  `sessions`（支持 `--storage` 与 `--order tokens|misses|cost`）/ `stats`（会话级与子 agent 级 Token/缓存/失效/费用明细）/
  `models` / `show` / `export`（Markdown/Text/Outline/HTML/JSON 均含元信息统计）/
  `delete`（醒目红色高危确认、`--dry-run`、`--scope all|live|archive`、`--older-than`、`--yes`、`--compact-index`）/
  `status` / `agents` / `tools` /
  `archive`（`status`/`plan`/`run`/`verify`/`purge-source`/`pack-transfer`/`export-batch`/`receive`/`purge-cloud`/`dedup`/`restore`/`mounts`/`clean-caches`/`ledger`）/
  `serve`（支持 `--detach`、`--web/--no-web`）/ `web` / `stop` /
  `service`（`status`/`ensure`/`start`/`stop`/`restart`/`install`/`uninstall`/`enable`/`disable`/`sync`）/
  `config`（`--list`、`--show-origin`、`<key>`、`<key> <value>`、`--unset`、`--init`、`--raw`、`--path`、`--json`）/ `mcp`
  （列表/检索命令均支持 `--json`；`show`/`export`/`stats`/`delete` 支持会话 ID 前缀自动解析与 `auto` 跨 agent 解析）。
- **REST API** —— FastAPI，默认 `127.0.0.1:8765`（绑定地址与 token 可配），
  `/docs` 有交互式文档。端点含 `/api/archives`、`/api/workspaces`、`/api/insights`、
  `/api/config`（`GET`/`PUT`）、`/api/service/sync`、
  `/api/sessions/{agent}/{id}/{stats,outline,export,artifacts,archive-plan,archive,delete-plan,delete,verify,restore-plan,restore}`
  （及 `DELETE /api/sessions/{agent}/{id}`）、`/api/sessions/batch/{archive-plan,archive,delete-plan,delete}`、
  `/api/maintenance/{caches,caches/clean,dedup,ledger,compact-index}` 等
  （支持 `?storage=all|live|archived` 与 HTTP `503`/`410` 归档状态响应），详见 [docs/api.md](docs/api.md)。
- **MCP server** —— stdio（`sessiondex mcp`，零常驻）或 streamable-HTTP
  （`serve` 时挂载在 `/mcp`）。8 个工具：`ensure_service`、`search_sessions`、`list_sessions`、
  `read_session`、`list_agents`、`list_tools`、`list_models`、`refresh_index`。
  检索默认返回逐行紧凑行，0 结果时给出分词命中数、自动放宽匹配与索引新鲜度；
  `read_session` 合并了原 `get_session_messages`/`export_session`（旧名仍可调用），
  省略 `agent` 按 id 解析、未知 id 自动补扫一次、默认剥离 harness 注入文本且不输出
  用量遥测；`refresh_index` 委托后台服务执行、秒级返回。八个 agent 的注册片段见
  [integrations/mcp.md](integrations/mcp.md)；改版依据见
  [docs/audits/2026-12-27-agent-usage-audit.md](docs/audits/2026-12-27-agent-usage-audit.md)。
- **Agent skill 与插件** —— 自然语言→参数映射与导出工作流指南
  （[integrations/skills/search-sessions/SKILL.md](integrations/skills/search-sessions/SKILL.md)），
  可装进全部八个 agent 的 skill 目录（安装矩阵见 [integrations/skills.md](integrations/skills.md)），
  并提供原生 Antigravity（`agy`）插件包
  （[integrations/antigravity/plugin](integrations/antigravity/README.md)）。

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
pytest               # 100+ 测试，八种格式全部用合成 fixture
```

测试为每种 agent 格式构造微型假会话库 —— 不需要也不会提交任何真实会话数据。

## 许可

MIT —— 见 [LICENSE](LICENSE)。
