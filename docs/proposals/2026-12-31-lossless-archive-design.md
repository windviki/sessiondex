# Sessiondex 全 Agent 无损会话归档尽调报告与架构设计方案

- **日期**：2026-12-31
- **状态**：已落地（`v0.9.0`，默认值：`include_antigravity_db = false`、`include_opencode_events = false`、`include_kimi_server_events = false`，非会话大缓存采用 `plan` 提示 + 独立 `clean-caches`，云端保留 `ledger.jsonl` 搬迁存根；归档面向人工确认的老会话，默认不考虑还原，但在用户有意配置/触发时仍完整支持原生还原）
- **适用版本**：`sessiondex` v0.8.0 → v0.9.x+（Python `>=3.10`，SQLite FTS5）
- **调研范围**：`sessiondex` 当前管理的全部 **8 个 Agent（9 类存储源）** —— `antigravity`（Desktop/App + `agy` CLI）、`zcode`、`kimi`、`dsh`、`claude`、`qoder`、`opencode`、`copilot`（VS Code Copilot Chat + Copilot CLI）
- **调研方式**：全量只读代码审计（`src/sessiondex/`）+ 本机真实数据盘实测与 `dbstat`/压缩基准测试 + 已安装 Agent 二进制/源码（Claude Code、Qoder v1.1.22、Kimi Code、dsh v0.4.0-rc.1、ZCode 4.2.1、OpenCode 1.18.2、Antigravity `agy` 1.5.25、VS Code `code-server`）只读逆向核验 + 官方文档交叉印证

---

## 核心结论速览（Executive Summary）

### 1. 直接回答核心问题：各 Agent 原生“归档”后与原始数据有何差别？

**结论：8 个 Agent 中有 7 个的原生“归档”本质上只是 UI 侧边栏隐藏标志（Metadata-only），与原始数据格式完全相同，释放空间为 0 字节；其余无本地归档的 Agent 仅提供有损导出或有泄露缺陷的删除/留存清理。**

- **完全不改数据格式、0 字节释放（纯元数据打标）**：
  - **Antigravity**：仅向 `annotations/<uuid>.pbtxt` 写入 177 B（`archived: true`）并在 `conversation_summaries.db` 的 `conversations_fts` 置 `archived=1`；动辄数十 MB 的 `conversations/<uuid>.db` 和 `brain/<uuid>/` 原封不动。
  - **ZCode**：甚至**从未写入** `db.sqlite` 中继承自 OpenCode 的 `session.time_archived` 字段（本机实测 `0/2,208` 行）；原生归档仅在第二库 `~/.zcode/v2/tasks-index.sqlite` 中置 `tasks.archived = 1`，2.68 GiB 主库与 1.48 GiB 附属目录纹丝不动。就连普通删除也只是软删除（`time_deleted`）。
  - **Kimi Code**：仅在 `state.json` 写 `"archived": true` 并在 `session-index-v5.sqlite` 置 `archived=1`；`wire.jsonl` 与 4.5 万个零碎附属文件 0 字节变动。
  - **OpenCode**：仅置 `session.time_archived = <epoch_ms>`（还会往 `event` 表再追加一条更新事件，体积反增不减）。
  - **VS Code Copilot Chat**：仅在 `state.vscdb`（`chat.ChatSessionStore.index`）或 `agent-host.db` 中翻 `isArchived`/`archived` 标志位；`.jsonl` 补丁流与 `chatEditingSessions/` 全部保留。
  - **dsh 默认模式**：官方 UI（`workspace.json`）与社区归档插件（`archive-ledger.json`）同样仅记录 ID 列表，0 字节变动。
- **唯一真正的格式转换归档例外**：`dsh` 新版**可选且非默认**的 SQLite 持久化后端（`dsh-session-persistence-sqlite/src/cold.ts`，`coldAfterDays=30`），会将热表事件无损转存为单帧 Zstd-12 带校验和的 `<uuid>.jsonl.zst` + SHA-256（~7× 压缩率）。
- **原生导出（Export）普遍有损**：Claude `/export` 输出纯文本 `.txt`；Copilot CLI `/share` 输出 Markdown；VS Code `Chat: Export Chat...` 丢失 `chatEditingSessions/` 文件快照与编辑时间线；`opencode export` 丢失子代理、待办、`tool-output/` 大输出文件与 `snapshot/`；`kimi export` 显式排除 `file-history/` 且漏掉全局上传 `files/`。

### 2. 本机真实生产环境基线（为何迫切需要归档与云端清理）

截至 2026-12-31，本机 8 个 Agent 原始目录总占用 **~31.6 GB**，叠加 `sessiondex` 自身 `index.sqlite` **3.6 GB**，合计 **35.2 GB**（8,047 个会话 / 437,562 条消息，其中 **~74% 为子代理/Swarm 会话**）：

| 存储源 | 已索引会话数 | 消息数 | 原始目录实测占用 (`du -sh`) | 核心组成与实测特点 |
|---|---:|---:|---:|---|
| `antigravity` (`~/.gemini/antigravity` + `-cli`) | 4,861 | 122,928 | **20.54 GB** (`20G` + `540M`) | 4,867 个 `.db` (11.95 GB) + `brain/` 202K 文件 (6.88 GB，其中 `logs/chunks/` 2.22 GB 为 **100% 字节级冗余**！)；60 个 `.db` 在双目录重复 |
| `zcode` (`~/.zcode`) | 2,218 | 142,462 | **5.6 GB** | `db.sqlite` 2.68 GiB（`part` 表占 86.1%）+ 附属目录 1.48 GiB（`artifacts/` 973M、`agents/` 403M、`exec/` 125M）+ 运行时 1.24 GiB |
| `kimi` (`~/.kimi-code`) | 311 | 111,075 | **3.4 GB** | `sessions/` 2.53 GB（45,521 个文件，`wire.jsonl` 1.62 GB）+ `server/events/` 484 MB + `search-index/` 157 MB |
| `dsh` (`~/.dsh`) | 626 | 58,191 | **1.8 GB** | `sessions/` 574 MB（多帧 `.zstd` 仅 2.8–3.3×）+ `backups/upgrade-*` 571 MB + `cache/session-search/` 305 MB + `attachments/v1/` 27.8 MB |
| `qoder` (`~/.qoder-cn`) | 7 | 708 | **175 MB** | `bin/` 129 MB + `logs/` 32 MB + `projects/` 11.92 MB（含 10 个漏扫子代理 3.28 MB）+ `file-history/` 3.02 MB |
| `claude` (`~/.claude`) | 20 | 1,871 | **25 MB** | `projects/` 13.75 MB（其中 96.2% / 13.22 MB 是 Claude 自动清理 Bug 遗留的孤儿 `subagents/`！） |
| `opencode` (`~/.local/share/opencode`) | 3 | 325 | **21 MB** | `opencode.db` 12.04 MiB + `-wal` 3.98 MiB（`event` 表占 66.8%！）+ `tool-output/` 4.3 MiB |
| `copilot` (`~/.copilot` + `code-server`) | 1 *(+32 漏扫)* | 2 | **136 KB** *(+1.3 MB `code-server`)* | CLI 1 会话 + 本机 `code-server` 32 个聊天会话 (493 KB) 与 35 个 `chatEditingSessions/` (736 KB) 未被发现 |
| `sessiondex` 索引 (`~/.cache/sessiondex`) | — | — | **3.6 GB** (`3,795.4 MB`) | `messages_fts_data` 2,206 MB (58.1%) + `messages` 1,255 MB (33.1%)，无内容 FTS5 删除后留孤儿倒排 |

### 3. 归档方案选型结论：自研开放 `.sdx` (`sdx/1`) 双层无损不可变包

- **核心格式**：标准 **ZIP（`ZIP_STORED` 无外层压缩）容器 + 内置 1 MiB 分帧 Zstd L6 规范层 + 原样压缩原始层**，**零新增第三方依赖**（仅复用 Python 3.10+ 标准库 `zipfile`/`tarfile`/`sqlite3`/`hashlib` 与项目已有的 `zstandard>=0.22`、`orjson>=3.10`）。
- **原子单位**：**1 个连通的根会话树 = 1 个不可变 `.sdx` 文件**（本机 8,047 会话合并为约 **~2,100 个 `.sdx` 文件**，杜绝 25 万个零碎文件拖垮 `rsync`/NTFS）。
- **双层无损（Dual-Layer Lossless）**：
  1. **Layer 1 规范层（`manifest.json` + `canonical/s/<n>.jsonl.zst` + `frames.json`）**：跨 Agent 统一的无截断消息流（含完整文本、思考、工具入参/全量输出、修复后的 Token/Cost、子代理拓扑），支持 `<1 ms` O(1) 随机定位（`reader.context_text` 比所有 8 个原生格式都快！）。`sessiondex` 检索、查看、导出全程只读 Layer 1，永不触碰大体积原始层。
  2. **Layer 2 原样保留层（`raw/manifest.json` + `transcripts.tar.zst` + `sidecars.tar.zst` + 可选 `native_db/*.db.zst` + 零拷贝 `media/*`）**：逐字节保留原始文件、SQLite 关联全表导出、产物/截图/代码编辑快照/撤销历史，附全量 SHA-256 清单，支持审计取证与按需还原回原 Agent。
- **架构融合与云端→本地 PC 闭环**：
  - 在 `sessiondex` 引入正交的 `storage` 维度（`live | archive`），归档会话保留原 `agent` 身份，全部 CLI / Web UI / REST / MCP 功能无缝复用；使用 `mount_id + relpath` 相对定位，支持本地热盘 + 外接冷盘（拔盘不误删索引，离线仍可 FTS 搜索并提示挂载）。
  - 6 阶段零丢失闭环：`archive plan` → 原子写 `.sdx` + 独立回读校验 → 两阶段安全剥离源 Agent（含 SQLite `VACUUM INTO`）→ `rsync`/`rclone`/`filesctl` 传输 → 本地 PC 验签生成 `receipt.json` → **回执门控**云端删除 `.sdx` + 索引压实（`scan --full`）。
- **空间收益**：全量归档本机 31.6 GB 会话数据后，归档包总计仅 **~5.5 GB**（含 Antigravity `.db`，降幅 **83%**）或 **~3.4 GB**（不含 `.db` 但保留 100% 可读转写/大输出/产物/媒体，降幅 **89%**）；云端迁移验证并压实索引后可释放 **~31–34 GB** 云端空间。

---

## 第一部分：8 大 Agent 存储格式与原生归档尽调报告

### 1.1 全景对比总表

| Agent | 原始主格式 | 附属/全局耦合数据 | 原生“归档”机制 | **原生归档 vs 原始数据格式差异** | 原生导出机制 | 原生清理/删除缺陷 | 实测 Zstd 压缩比 |
|---|---|---|---|---|---|---|---|
| **Antigravity** (`antigravity`) | `conversations/<id>.db`（SQLite+Protobuf）+ `brain/<id>/` | `conversation_summaries.db`、`annotations/<id>.pbtxt`、`agyhub_summaries_proto.pb`、`presence/*.lock`、`worktrees/` | `UpdateConversation` 设 `archived:true` | **0 差异 / 0 字节释放**：仅写 177 B 到 `.pbtxt` 并更新 `conversations_fts.archived=1` | 无本地无损导出 | `agy conversations clean` **泄露全部 `brain/<id>/`**（占 37%），且仅针对 `antigravity-cli` | `.db`: **5.77×** (L3) / **6.81×** (L9)<br>`transcript_full`: **4.66×** / **5.61×** |
| **ZCode** (`zcode`) | `~/.zcode/cli/db/db.sqlite`（26 表，WAL，48 触发器） | `~/.zcode/v2/tasks-index.sqlite`（17 表）、`cli/{artifacts,agents,exec,rollout,debug,image-cache}/`（1.48 GiB） | Desktop UI 归档 | **0 差异 / 0 字节释放**：`db.sqlite` 的 `time_archived` **0/2,208 从未写入**，仅改 `tasks-index.sqlite` 的 `tasks.archived=1` | **无** CLI 导出 | 普通删除为软删；永久删除遗漏 `image-cache/` 且**永不 `VACUUM`**（磁盘 0 回收） | `part.data` 流式 zlib **4.22×**（Zstd 约 **4.8–6×**） |
| **Kimi Code** (`kimi`) | `sessions/<wd>/session_<id>/{state.json, agents/*/wire.jsonl}` | `tasks/`、`file-history/`、`tool-results/`、`media/`、`blobs/`、`server/events/` (484M)、`session-index-v5.sqlite`、`search-index/` | `POST /sessions/{id}:archive` | **0 差异 / 0 字节释放**：仅改 `state.json` `archived:true` + SQLite `archived=1` | `kimi export` ZIP（排除 `file-history/` 与全局 `files/`）；`/export-md` | 原生删除**泄露 484 MB `server/events/*.jsonl`** 与共享 `files/` | `wire.jsonl`: **5.33×** (L3) |
| **dsh** (`dsh`) | `sessions/<cwd>/<dir>/session[.v3\|.v4].jsonl.zstd`（多帧 Zstd）+ 可选 SQLite 后端 | `attachments/v1/`（全局内容寻址）、`session_projcache/`、`workspace.json`、`cache/session-search/`、`backups/` | 三层：(1) UI `workspace.json`；(2) 插件 `archive-ledger.json`；(3) SQLite 后端 `cold.ts` | (1)(2) **0 差异 / 0 释放**；<br>(3) **唯一真格式转换**：热表 → **单帧 Zstd-12 + SHA-256 `.jsonl.zst`**（100% 无损，~7×） | `dsh-session-log-export` ZIP（DEFLATE L6，含子代理+解析后附件，相对完整） | 升级备份 `backups/` 占 571 MB；搜索缓存占 305 MB | 多帧原盘 **2.78–3.33×** → 重压单帧 **5.87×** (L3) / **7.16×** (L12) |
| **Claude Code** (`claude`) | `projects/<slug>/<id>.jsonl` + `<id>/subagents/**/*.jsonl` | `history.jsonl`、`file-history/`、`tool-results/`、`session-memory/`、`image-cache/`、`paste-cache/`、`tasks/`、`sessions/<pid>.json` | **无本地归档**（仅云端 Ultraplan API） | N/A（`/compact` 仅追加 `compact_boundary`，0 字节缩减） | `/export` 输出**有损纯文本 `.txt`** | `cleanupPeriodDays`（默认 30 天）**漏删 `subagents/`**，本机 96.2% 空间被孤儿子代理占据 | **5.78×** (L3) |
| **Qoder** (`qoder`) | `projects/<slug>/<id>.jsonl` + `<id>/{state.json, compression-v2/, subagents/}` | `file-history/`、`tasks/`、`tmp/<slug>/`、`session-env/` | **无本地归档**（仅云端 API） | N/A | **无本地导出** | `--delete-session` 与留存清理**泄露 6 处**（`state.json`、`compression-v2/`、跨 worktree `subagents/`、`file-history/`、`tasks/`、`session-env/`） | **8.27×** (L3) |
| **OpenCode** (`opencode`) | `~/.local/share/opencode/opencode.db`（20 表，WAL） | `tool-output/tool_*`、`snapshot/<proj>/<hash>/`（共享 shadow git）、`plans/` | `Session.setArchived` | **0 差异 / 0 字节释放**：仅置 `session.time_archived=<ms>` 并向 `event` 追加记录 | `opencode export` JSON（丢子代理、`todo`、`tool-output/`、`snapshot/`、`event`） | `session delete` 不删 `tool-output/`、不 `VACUUM`；**`event` 表无外键指向 `session`**（易漏删 67% 数据） | 约 **4.5–6×**（同 ZCode JSON 结构） |
| **VS Code Copilot Chat** (`copilot`) | `workspaceStorage/<hash>/chatSessions/<id>.{jsonl,json}`（补丁流/v3 快照） | `chatEditingSessions/<id>/`（1.5× 聊天体积）、`state.vscdb`（`chat.ChatSessionStore.index`）、`agent-host.db`、`workspace.json`/`meta.json` | Chat / Agent Sessions 归档 | **0 差异 / 0 字节释放**：仅在 `state.vscdb` 或 `agent-host.db` 置 `isArchived`/`archived=1` | `Chat: Export Chat...` 编译为静态 v3 `.json`（丢 `chatEditingSessions/` 与补丁历史） | 崩溃或改名常留孤儿 `chatEditingSessions/`；在线改 `state.vscdb` 会被内存缓存覆盖成幽灵会话 | `.jsonl`: **5.28×** (L3) |
| **Copilot CLI** (`copilot`) | `~/.copilot/session-state/<id>/{workspace.yaml, events.jsonl}` | `checkpoints/`、`files/`、`rewind-file-snapshots/`、`research/`、`session-store.db`（FTS5 目录库） | **无原生归档** | N/A（`/compact` 写 `checkpoints/*.md`，保留原 `events.jsonl`） | `/share` 有损 Markdown / Gist | 本地删不影响 GitHub 云端同步会话 | `events.jsonl`: **7.68×** (L3) |

---

### 1.2 各 Agent 深度尽调拆解（数据结构、丢失缺口与安全剥离要点）

#### 1. Antigravity（`antigravity` / `agy` CLI + Desktop，本机 20.54 GB）

- **真实存储拓扑**：
  - 双根目录并存：`~/.gemini/antigravity/`（**18.83 GB** 有效字节 / `du` 20 GB，4,867 会话）与 `~/.gemini/antigravity-cli/`（**509 MB** / `du` 540 MB，60 会话）。
  - **跨目录重叠实测**：`antigravity-cli/conversations/` 中全部 **60 个 `.db`（322.9 MB）** 在 `antigravity/conversations/` 中都有大小完全一致的独立副本（非硬链接）；其中 **49 个会话出现分裂**——`.db` 在 `antigravity/`，而 `brain/<id>/` 留在 `antigravity-cli/`。
  - **高度树化**：4,867 个会话中有 **3,731 个（76.7%）** 为子代理/Swarm/Judge 子会话（`nesting_depth = 1`）。
  - **`.db` 内部结构**（4,867 个 WAL SQLite 库，共 **11.95 GB**，中位数 1.34 MB，最大 39.19 MB，磁盘上 **0 个旧版 `.pb` 文件**）：核心表为 `steps`（`step_payload` 占 59.6%，`metadata` 占 6.8%）、`gen_metadata`（9.2%，含完整系统提示词与工具 Schema）、`executor_metadata`（3.3%）、`trajectory_metadata_blob`（git 仓库/分支信息）；比 `transcript_full.jsonl` 大 5–6×，因为 Protobuf 步骤内嵌完整写文件 Diff 与每轮生成上下文。
  - **`brain/<id>/` 实测拆解（4,821 目录 / 202,492 文件 = 6,880.7 MB）**：
    - `.system_generated/logs/chunks/{transcript,transcript_full}/*.jsonl`：**2,218.18 MB（32.2%）** —— 实测 15/15 样本证明与 `transcript_full.jsonl` + `transcript.jsonl` **100% 逐字节完全重复**！
    - `.system_generated/logs/transcript_full.jsonl`：**1,570.96 MB（22.8%）** —— `sessiondex` 当前唯一读取源。
    - `.system_generated/steps/<n>/output.txt`：**1,013.86 MB（14.7%，133,304 文件）** —— `transcript_full.jsonl` 会将大工具输出截断在 ~10 KB 并写入指向这里的 `file://` 指针！
    - `.system_generated/logs/transcript.jsonl`：**647.23 MB（9.4%）** —— 截断衍生副本，完全冗余。
    - `.system_generated/tasks/*.log`（**638.14 MB**）、`scratch/`（**541.54 MB**）、`logs/media/`（85.01 MB）、`messages/`（71.90 MB）、`media/images`（61.75 MB）、`swarm/`（16.90 MB）、用户产物 `*.md/*.pdf`（14.51 MB）、`.user_uploaded/`（13.91 MB）。
- **当前 `sessiondex` 丢失缺口**：丢失全部溢出的 `steps/*/output.txt`（1.01 GB）、后台任务日志 `tasks/*.log`（638 MB）、`scratch/`、产物与截图、`CHECKPOINT`/`ERROR_MESSAGE`/根会话 `SYSTEM_MESSAGE` 步骤、`annotations/*.pbtxt` 标签/归档态，以及 `.db` 原生 Protobuf（缺失 `.db` 将无法执行原生 `agy -r` 恢复）。
- **安全剥离红线**：
  1. **活锁检查**：不能仅看 `presence/<id>.lock` 文件存在（本机有 364 个遗留 0 字节文件），必须检查活跃 FD/`flock` + `conversation_summaries.db` 中 `status == 'CASCADE_RUN_STATUS_IDLE' AND not_fully_idle = 0` + `mtime` 宽限期。
  2. **在线与离线双路径**：Language Server（`$ANTIGRAVITY_LS_ADDRESS`）在线时，**严禁直删 `conversation_summaries.db`**（否则触发 WAL 冲突并被 `agyhub_summaries_proto.pb` 内存缓存复活），应先归档验签，再调用 LS API `ConversationService/DeleteConversation` 删除整棵父子树，最后清扫可能残留的 `brain/<id>/` 与另一根目录副本；离线时须同步清理双根目录 + `conversation_summaries` / `conversations_fts` / `conversation_parents` 三表，并注意处理 `brain/` 下只读文件权限与 `worktrees/<id>/`（勿误删未提交 git worktree）。
  3. **`.db` 采集 WAL 陷阱**：本机存在 261 个 `-wal` 文件，归档 `.db` 时**绝不能直接 `cp` 裸 `.db` 文件**，必须通过只读/快照恢复后的 SQLite `Connection.backup()` 输出已合并 WAL 的干净独立 `.db` 再进行 Zstd 压缩！

#### 2. ZCode（`zcode`，本机 5.6 GiB）

- **真实存储拓扑**：
  - 主库 `~/.zcode/cli/db/db.sqlite`（**2.68 GiB**，26 表，48 触发器，`journal_mode=wal`，`auto_vacuum=0`，`freelist_count=0`）：`part` 表 + 5 索引独占 **2.25 GiB（86.1%）**，其中 `type="tool"` 占 1.42 GiB、`reasoning` 占 305 MiB、`text` 占 54 MiB；`message` 220 MiB；`model_usage`/`tool_usage`/`session_entry` 合计 144 MiB。
  - 二级索引库 `~/.zcode/v2/tasks-index.sqlite`（**14 MiB**，17 表）：唯一记录 UI 归档态（`tasks.archived=1`，本机 41 条）、软删态（`deleted=1, cli_deleted=1`，本机 22 条）、置顶与分组的地方。
  - **1.48 GiB 附属目录**（`sessiondex` 完全未追踪）：`cli/artifacts/<sid>/`（**973 MiB**，1,790 目录，`zcode-artifact://` 引用的文件 Diff 与大图）、`cli/agents/<sid>/`（**403 MiB**，122 目录）、`cli/exec/<sid>/`（**125 MiB**，单 stdout 日志高达 42.6 MiB）、`cli/rollout/`（8.3 MiB）、`cli/debug/`（2.1 MiB，12 个全属软删会话）、`cli/image-cache/`（1.4 MiB，连 ZCode 自身永久删除器都漏删！）。
  - 另含 `v2/repo-snapshot-quarantine-*`（177 MiB 加密快照）与运行时/沙箱/插件（1.24 GiB）。超过 30 天的会话（405/453 根会话，2,062/2,208 行）可回收原始数据约 **~3.67 GiB**。
- **当前 `sessiondex` 丢失缺口与 Bug**：
  - 全部 1.48 GiB 附属目录与 `session_entry`（22,362 条工作区检查点 + 完整系统提示词 `prompt_snapshot`）、`model_usage`/`tool_usage`/`todo`/`tasks-index.sqlite` 均未采集。
  - 现有 `ZcodeProvider` 未过滤 `time_deleted IS NULL`（仍在索引 23 条软删会话），且按 `rowid` 而非 `sequence, time_created, id` 排 `part`。
- **安全剥离与空间回收红线**：
  1. **会话树边界**：BFS 仅包含 `task_type IN ('subagent_child', 'selection_side_chat', 'workflow_child', 'nested_workflow_child')` 与 `session_task_link`，**必须严格排除 `task_type = 'fork'`**（Fork 是独立用户会话，绝不可连带删除！）。
  2. **跨会话引用检查**：删除 `cli/artifacts/<sid>/` 前，须扫描剩余活跃会话的 13 张表，保留仍被他会话通过 `zcode-artifact://<sid>/` 引用的文件。
  3. **多表非 FK 清理与防死锁触发器**：`db.sqlite` 中 `input_history`、`dwf_run`、`workflow_run`、`session_runtime_presence` 无 CASCADE 外键，需显式 `DELETE`；同时同步清理 `tasks-index.sqlite` 的 5 张任务表。**若计划未来支持还原，切勿写入 `session_purge`/`task_purge` 的 `'deleted'` 墓碑行**（46+2 个 `BEFORE INSERT` 触发器会永久禁止该 ID 重新入库）。
  4. **空间真正回收（核心痛点）**：所有 SQLite 库均为 `auto_vacuum = 0`，`DELETE` 释放 **0 字节** 磁盘！必须先确认 `zcode-host`/`zcode-cli` 已停止（无打开 FD），分批 `DELETE` 后执行 **`VACUUM INTO '<tmp>'` → `integrity_check` + `foreign_key_check` → 删旧 `-wal`/`-shm` → 原子 `os.replace()` → 重新开启 `WAL`**（峰值仅需 `1×` 剩余活库空间，比 WAL 原地 `VACUUM` 的 `2×` 省一半磁盘且崩溃安全）。
  5. **`sessiondex` 水位线灾难预警**：`VACUUM` 会重排 SQLite `rowid`，导致 `SqliteProvider` 保存在 `sources.state` 中的 `msg_wm`/`part_wm` 大于新库最大 `rowid`，此后新增消息将被永久静默漏扫！必须在 `SqliteProvider` 中加入自愈重置逻辑。

#### 3. Kimi Code（`kimi`，本机 3.4 GB）

- **真实存储拓扑**：
  - `sessions/<wd_or_wm_key>/session_<uuid>/`（**2.53 GB**，311 会话，**45,521 个文件**）：`state.json` + `agents/<main|agent-N>/wire.jsonl`（1,624 MB，单文件最大 36 MB）+ `tasks/`（325.7 MB，16,393 文件）+ `file-history/`（183.4 MB，5,829 文件）+ `tool-results/`（159.1 MB）+ `media/` & `media-originals/`（54.9 MB）+ `blobs/`（42.4 MB）+ `logs/`（20.7 MB）。
  - 外部耦合数据：`server/events/session_<uuid>.jsonl`（**484 MB** SSE 重放日志，原生删除会泄露！）、`search-index/`（157 MB 自研分代索引）、`files/f_<uuid>`（15.7 MB 全局上传文件 + `file/index.json`）、`database/session-index-v5.sqlite`（4.1 MB）、`session_index.jsonl`（追加索引+墓碑）、`locks/sessions/*.lock`。
- **重大实证 Bug**：实测磁盘 970/970 条 `usage.record` 使用 `inputOther`、`inputCacheRead`、`inputCacheCreation`，而 `sessiondex/provider/base.py:parse_usage_dict` 均未识别，导致 **`sessiondex` 丢失了 100% 的 Kimi 输入与缓存 Token**（`sessiondex agents` 显示 `input_tokens: 0`）。此外还忽略了 30+ 种 `wire.jsonl` 事件类型及约 905 MB 附属目录。
- **安全剥离要点**：检查 `locks/sessions/<id>.lock`（PID/hostname）与 `search-index/db.lock`。Kimi 服务在线时调用 `POST /sessions/{id}:delete` 并补删 `server/events/<id>.jsonl`；离线时删会话目录 + 向 `session_index.jsonl` 追加 `{"sessionId": id, "deleted": true}` 墓碑 + 删 `session-index-v5.sqlite` 行 + 清理 `file-history/<wd>` 引用 + 删 `server/events/<id>.jsonl`。注意 `state.json` 内含 OS 绝对路径，跨平台还原需重写路径；同时避免 Windows 260 字符 `MAX_PATH` 溢出。

#### 4. dsh / DeepSeek Harness（`dsh` v0.4.0-rc.1，本机 1.8 GB）

- **真实存储拓扑**：
  - `sessions/<encoded-cwd>/<session-dir>/`（**574 MB**，728 目录 = 183 主会话 + 545 子代理）：包含 `session.v4.jsonl.zstd`（575 文件 / 392 MB）、**`session.v3.jsonl.zstd`（109 文件 / 66.3 MB）**、`session.jsonl.zstd`（v0 旧版，52 文件 / 110 MB）及 684 个 `session.lock`。
  - 外部目录：`backups/upgrade-*/sessions.tar`（**571 MB** 未压缩升级备份）、`cache/session-search/*.sqlite`（**305 MB**）、`attachments/v1/`（27.8 MB 全局 SHA-256 内容寻址图片/文件）、`storages/{session_projcache, workspace.json}`、`dsh-session-archive/archive-ledger.json`。
  - **多帧 Zstd 低效实测**：`dsh` 每次刷盘写入一个新 Zstd 帧（单文件 2–1,346 帧），导致原盘压缩比仅 **2.78–3.33×**；实测 10 个最大 `v4` 文件（134.16 MB 原文，原盘 40.32 MB），解包重压单帧 Zstd L3 仅 **22.86 MB（5.87×，比原盘再小 1.76×）**，L12 仅 **18.75 MB（7.16×，比原盘再小 2.15×）**！
- **重大实证 Bug**：`dsh.py` (1) 漏扫全部 **109 个 `v3` 会话（66.3 MB）**；(2) 查找 `parentId`/`parentSessionId` 而真实字段是 **`parentSession`**，导致 **550/550 子代理全部断链**；(3) 漏掉全部 v0 `tool-result` 嵌套输出；(4) 未读 `session/title` 与新版 SQLite 后端（`.segments/sessions.sqlite`）。
- **安全剥离要点**：若存在 `.segments/sessions.sqlite` 则拒绝直接删目录；对连通家族（跨所有 `sessions/*/` 匹配 `parentSession`）统一获取非阻塞独占 `flock(LOCK_EX|LOCK_NB)`（Win32 独占句柄），任一被占用即整族中止；遵循官方两步原子删（持锁 `rename` 为 `~deleting-<12hex>` → 放锁 → `rm -rf`）；清理 `session_projcache/` 及离线清理 `workspace.json`/`archive-ledger.json`；**绝不盲删共享 `attachments/v1/`**（先按引用打入归档包，再独立标记清除 GC）。

#### 5. Claude Code（`claude`，本机 25 MB）与 Qoder（`qoder`，本机 175 MB）

- **Claude Code**：现代版本已废除 `sessions-index.json`，直接通过 `stat` + 头尾字节读扫描 `.jsonl`。本机 `projects/` 13.75 MB 中有 **13.22 MB（96.2%）** 来自 2 个主 `.jsonl` 已被 30 天自动清理删掉、却因官方 `cleanup.ts` Bug 遗留的孤儿 `subagents/` 目录。缺失字段包括 `uuid`/`parentUuid` 分支图、`toolUseResult` 结构化补丁（830 条）、`compact_boundary`、`file-history/`、`tool-results/`、`session-memory/`、`image-cache/`、`tasks/`。
  - **剥离红线**：检查 `~/.claude/sessions/<pid>.json` 活 PID；跨所有 `projects/*/` 扫描 worktree 分裂；**绝对禁止删除项目级记忆 `projects/<proj>/memory/*.md` 与 `.session-aliases`**；共享 `paste-cache/` 需引用计数。
- **Qoder（`qoderclicn` 1.1.22）**：**重大 Bug** —— `qoder.py` 仅扫描 `*/*.jsonl`，漏掉全部 **10 个子代理（3.28 MB，占 JSONL 总量 28%）**，且主会话与子代理会因 `--worktree` 分裂在不同项目目录下！此外还丢失 `credits`/`billable`/`context_usage_ratio` 计费字段、`active-leaf`（754 条）、`file-history/`（3.02 MB）、`tasks/` 以及含加密片段 `items.s0` 的 `state.json`（注意：加密 `items.s0` 绑定本机凭证，归档原样保留但跨机还原无法解密）。
  - **剥离要点**：检查 `tmp/telemetry/active-runs/` 与 `tasks/<id>/.lock`；跨所有 `projects/*/` 彻底清理主文件、子代理、`state.json`、`compression-v2/`、`file-history/`、`tasks/`、`session-env/`、`tmp/<proj>/*`（补齐官方 `--delete-session` 的 6 处泄露）。

#### 6. OpenCode（`opencode` 1.18.2，本机 21 MB）

- **隐藏空间炸弹**：`opencode.db`（12.04 MiB + 3.98 MiB 未 checkpoint `-wal`）中，`event` 事件溯源表（4,903 行）+ 3 索引独占 **8.04 MiB（66.8%）**，是 `part` 表（3.60 MiB）的 **2 倍以上**！且 **`event` 外键仅指向 `event_sequence(aggregate_id)`，不指向 `session(id)`** —— 直接 `DELETE FROM session` 会永久泄露 67% 数据库空间！
- **附属目录**：`tool-output/tool_<ulid>`（4.3 MiB，>2000 行或 >50 KiB 的溢出输出，本机已有 1 个孤儿文件）；Git 仓库项目还会生成跨会话共享的 `snapshot/<project_id>/<worktree_hash>/` 裸仓库。
- **安全剥离要点**：离线事务内先 `DELETE FROM event_sequence` 与 `DELETE FROM event`，再 `DELETE FROM session`（级联 `message`/`part`/`todo` 等）；清理无他会话引用的 `tool-output/tool_*`；**绝不按单会话删除共享 `snapshot/`**；最后 `VACUUM INTO` 压实并重置 `sessiondex` 水位线。严禁触碰 `auth.json`。

#### 7. VS Code Copilot Chat & Copilot CLI（`copilot`）

- **VS Code Copilot Chat（本机 `code-server` 实测）**：
  - **重大实证 Bug**：(1) `copilot.py` **完全未发现 `code-server`**（`~/.local/share/code-server/User/`，本机 32 个活跃会话 + 35 个 `chatEditingSessions/` = 736 KB）与 `~/.vscode-server/data/User/`，且不支持 `meta.json`；(2) 对真实会话运行 `CopilotProvider` 后证实，**几乎所有非终端工具（`copilot_readFile`/`listDirectory`/`createFile`）的输出均为 0 字节**，因为 VS Code 将其存放在 `request.result.metadata.toolCallResults`（单行可达 281 KB），而 `copilot.py` 既跳过了 >100 KB 的 `kind:1` 行又未解析 `toolCallResults`；(3) 跳过行正则漏掉 `completionTokens` 且未从 `result.details` 解析 `copilot/auto` 的真实模型。
  - **噪音与耦合**：`chatSessions/*.jsonl` 中 **54% 的行是 `inputState` 敲键草稿噪音**，读取任意消息都必须从第 1 行重放补丁流；`chatEditingSessions/<id>/` 体积是聊天日志的 1.5×。
  - **剥离红线**：**严禁在 VS Code/`code-server` 持有 `vscode.lock` 在线时修改 `state.vscdb`**（会被内存缓存覆写产生幽灵空会话）。离线状态下删除 `chatSessions/<id>.{jsonl,json}` + `chatEditingSessions/<id>/` + `transcripts/<id>.jsonl`，并原子更新 `state.vscdb` 的 `chat.ChatSessionStore.index`（及 `agent-host.db` 若存在），**绝不删除 `workspace.json`/`meta.json`**。
- **Copilot CLI**：`~/.copilot/session-state/<id>/` 是 8 个 Agent 中最整洁的自包含目录设计（`workspace.yaml` + `events.jsonl` + `checkpoints/` + `files/` + `rewind-file-snapshots/` + `research/`），辅以纯派生索引 `session-store.db`（schema v3）。删除时先检查 `ide/*.lock` 与 git worktree，再删目录并按外键子→父顺序清理 `session-store.db`（`search_index`/`turns`/`checkpoints`/`session_files`/`session_refs` → `sessions`）。

### 1.3 需同步修复的 `sessiondex` 现有采集层 5 大 Bug

为了保证归档进入规范层的数据本身无损，实施归档前（Phase 1）应一并修复以下 5 个已实证的现有 Provider 缺陷：
1. **`base.py` / `kimi.py`**：`parse_usage_dict()` 增加识别 `inputOther`、`inputCacheRead`、`inputCacheCreation`（挽回 100% Kimi 输入/缓存 Token）。
2. **`copilot.py`**：解析 `request.result.metadata.toolCallResults`、`completionTokens`、`result.details` 真实模型，并新增 `code-server` / `vscode-server` + `meta.json` 发现。
3. **`dsh.py`**：补扫 `session.v3.jsonl.zstd`（挽回 109 会话）、修复 `parentSession` 父链（挽回 550 子代理）、修复 v0 嵌套 `tool-result` 输出、解析 `session/title`。
4. **`qoder.py`**：新增 `*/*/subagents/**/*.jsonl` 扫描与跨 git worktree 会话聚合（挽回 100% Qoder 子代理）。
5. **`sqlite_provider.py`**：增加 `VACUUM` 后 `rowid` 倒退自愈重置（`if max_msg < msg_wm or max_part < part_wm: reset to 0`），并过滤 ZCode `time_deleted IS NULL`、按 `sequence, time_created, id` 排序。

---

## 第二部分：统一归档格式选型与深度论证

### 2.1 为什么不能“择一沿用”任意单个 Agent 的原生格式？

8 个 Agent 的原生格式在设计之初都只服务于自身单产品，**没有任何一种原生格式能无损承载另外 7 个 Agent 的语义与附属物**：
- **Claude/Qoder JSONL**：无法无损表达 Kimi 的 38 种 Wire 事件、ZCode/OpenCode 关系表、Antigravity Protobuf/产物树、VS Code 编辑快照；且附属文件散落 5+ 目录，未压缩、无校验和。
- **Kimi 目录 + `wire.jsonl`**：45,521 个未压缩碎文件在云同步与 Windows NTFS 上性能灾难，且嵌入绝对路径、易触发 Windows `MAX_PATH`。
- **dsh 多帧 `.v4.jsonl.zstd`**：多帧导致压缩率折半（3.3× vs 7.2×），Schema 高度绑定 dsh，且不支持随机定位。
- **ZCode/OpenCode 3 表 SQLite**：连同源的 ZCode 与 OpenCode 自己都已严重分叉（`session` 各自多出 8–9 个独有列），且连自家 1.48 GiB 附属目录和 20+ 扩展表都装不下。
- **Antigravity `.db`（Protobuf-in-SQLite）**：私有二进制无公开 `.proto`，膨胀 5–6×，脱离 Antigravity 二进制不可读。
- **VS Code JSONL 补丁流**：54% 敲键噪音、内嵌压缩后 JS AST，读最后一条消息必须从第 1 行全量重放。
- **Copilot CLI 目录**：结构最清爽，但未压缩、无校验清单、缺少异构原始数据保留层。

> **值得吸收的 3 项原生优秀工程实践**：
> 1. `dsh` `cold.ts` 的 **Zstd + 内置帧校验和 + 外部 SHA-256 + 原子发布** 思想；
> 2. `dsh-session-log-export` 与 `kimi` 的 **根会话 + 全子代理 + 解析后附件打成单一内聚包** 思想；
> 3. `copilot` CLI 的 **扁平元数据 + 干净事件流 + 独立派生索引** 思想。

### 2.2 为什么不选“单一归档 SQLite”或“按月分库 SQLite”？

虽然题目允许使用轻量级数据库，但针对用户明确的**“云端归档 → 方便无损搬到本地 PC 备份 → 云端定期删除省空间”**场景，把会话本体塞进 SQLite（哪怕按月分库）存在 5 个结构性致命伤：

| 场景痛点 | 单一归档 SQLite | 按月分库 SQLite | 不可变单会话树 `.sdx` 包 |
|---|---|---|---|
| **云端 → 本地 PC 增量传输** | 追加 10 MB 会修改 6 GB 文件的 B-tree 页，`filesctl`/rclone/对象存储被迫整库重传 6 GB | 当月 500 MB–1 GB 库每次同步仍须整库重传 | **100% 文件级增量**：只传新生成的不可变 `.sdx` |
| **云端删旧省空间** | `DELETE` 释放 0 字节；`VACUUM` 需要额外 **~2× 活库空闲磁盘**，在云盘告急时直接失败 | 部分清理仍需逐库 `VACUUM` | **直接 `rm` 秒级释放，0 字节额外磁盘需求** |
| **多机备份合并（云端 + Mac + Win）** | 无法直接 `rsync`，必须写复杂 SQL 行级合并与主键/外键冲突解决 | 同月跨机数据仍冲突，需 SQL 合并 | **直接目录合并 (`rsync`)**，内容哈希后缀零覆盖冲突 |
| **压缩率与二进制大附件** | SQLite 文本无压缩，行级压缩比流式差 20–30% 且仍有 ~20% B-tree 膨胀；大 BLOB 引发 2× WAL 写放大 | 同左 | 跨轮流式 Zstd（**5–8×**）+ 媒体零拷贝直存 |
| **损坏爆炸半径** | 单页损坏波及多年全量归档 | 波及整月归档 | 隔离到单个会话树，逐包 SHA-256 独立校验 |

**架构定位**：SQLite 应当**严格保留为 `sessiondex` 的本地可重建检索索引层（`index.sqlite`）**，而归档本体采用**不可变、自包含、跨平台的单会话树压缩包（`.sdx`）**。

### 2.3 12 种候选方案综合评分矩阵（满分 5 分）

| # | 候选方案 | 无损全覆盖 (8 Agent) | 压缩与省空间 | 跨平台 (Lin/Mac/Win) | 轻量/零重型依赖 | 统一检索与 O(1) 随机读 | 云→本地迁移与云端回收 | 多机合并去重 | 结论 |
|---|---|---:|---:|---:|---:|---:|---:|---:|---|
| 1 | Claude / Qoder 原生 JSONL | 2 | 1 | 2 | 5 | 3 | 2 | 2 | 否决 |
| 2 | Kimi 原生目录 + `wire.jsonl` | 2 | 1 | 1 | 5 | 2 | 1 | 2 | 否决 |
| 3 | dsh 多帧 `.v4.jsonl.zstd` | 2 | 3 | 4 | 5 | 2 | 3 | 3 | 否决 *(吸收 `cold.ts`)* |
| 4 | ZCode / OpenCode 3 表 SQLite | 1 | 1 | 3 | 5 | 4 | 1 | 1 | 否决 |
| 5 | Antigravity `.db` + `brain/` | 1 | 1 | 1 | 1 | 1 | 1 | 1 | 否决 |
| 6 | VS Code JSONL 补丁流 | 1 | 1 | 2 | 5 | 1 | 2 | 1 | 否决 |
| 7 | Copilot CLI 目录结构 | 2 | 1 | 4 | 5 | 3 | 2 | 3 | 仅吸收规范层结构 |
| 8 | 自研单库归档 SQLite | 4 | 3 | 3 | 5 | 4 | **1** | **1** | 否决 |
| 9 | 自研按月分库 SQLite | 4 | 3 | 3 | 5 | 4 | **2** | **2** | 否决 |
| 10 | 自研单流 `.tar.zst`（双层） | 5 | **5** (~4.85 GB) | 5 | 5 | **2** (无 O(1) 随机读) | 5 | 5 | 备选（次优） |
| 11 | 自研 `.zip` (DEFLATE) | 5 | 3 | 5 | 5 | 4 | 5 | 5 | 被 #12 全面超越 |
| 12 | **自研 `.sdx`：ZIP (`ZIP_STORED`) + 1 MiB 分帧 Zstd（双层）** | **5** | **4.8** (~5.48 GB / ~3.4 GB) | **5** | **5** *(0 新增依赖)* | **5** *(0.15ms 清单 / <1ms 随机定位)* | **5** | **5** | **推荐方案（最优）** |

### 2.4 实测基准：为什么 `.sdx` 胜过单流 `.tar.zst`？

基于本机真实会话（Python 3.11.14，`zstandard 0.25.0`，`orjson`）实测：

| 真实会话样本 | 原始大小 | 纯原始 `.tar.zst` L6 | 双层单流 `.tar.zst` L6 | **双层 `.sdx` (ZIP_STORED + 1 MiB Zstd L6)** | 75% 位置随机读延迟 | 全量顺序读延迟 |
|---|---:|---:|---:|---:|---:|---:|
| **Claude** `169dea0b` (56 消息) | 111.4 KB | 20.2 KB (5.53×) | 22.3 KB (5.01×) | **35.4 KB** (3.14×；1 帧，`canon=14.8 KB`) | **0.23 ms** | **0.16 ms** |
| **Kimi** `session_4cca99f3` (115 消息) | 2,207.7 KB | 433.3 KB (5.09×) | 478.6 KB (4.61×) | **806.4 KB** (2.74×；2 帧，`canon=372.5 KB`) | **0.28 ms** | **4.40 ms** |
| **Antigravity** `00918bca` (`transcript_full`+`.db`) | 3,660.8 KB | 552.7 KB (6.62×) | 625.4 KB (5.85×) | **772.3 KB** (4.74×；1 帧，`canon=219.1 KB`) | **0.56 ms** | **4.07 ms** |
| **dsh** 10 个最大 `v4` 文件 | 134.16 MB *(原盘 40.32 MB)* | 22.86 MB (L3) / 18.75 MB (L12) | ~25 MB (L6) | **~28–31 MB**（仍比 dsh 原盘再小 1.3–1.4×！） | **<1.0 ms** | **~5 ms** |

**核心权衡结论**：
1. 在全机 31.6 GB 数据规模下，`.sdx` 比单流 `.tar.zst` 仅多占约 **~600 MB（~5.48 GB vs ~4.85 GB，总缩减率 83% vs 85%）**，因为体积大头在独立二进制/附属文件（Antigravity `.db`、ZCode 附属物、Kimi 任务/媒体），与规范层重合度低。
2. 换取的运行期体验是指数级优势：
   - **0.15 ms** 直接读取 `manifest.json`（ZIP 中央目录 O(1) 定位）；
   - **<1 ms** 完成 `reader.context_text` 深层命中片段重建（直接定位到目标 1 MiB Zstd 帧，单流 `.tar.zst` 需顺序解压前方 5–40 MB）；
   - 读取单个归档截图或 Web UI 预览某个产物时，**零解压规范层与 40 MB `.db.zst`**；
   - 已压缩媒体（PNG/JPG/MP4/PDF/EPUB）以 `ZIP_STORED` 直存，**0% 无效 CPU 消耗**；
   - **100% 通用工具可读**：任何操作系统均可用 `unzip` + `zstd -d` 脱离 `sessiondex` 直接解压取数（极高长期抗腐化能力）。
3. **为何选 1 MiB 分帧目标（而非 256 KB）**：实测 256 KB 小帧会损失 ~33% 压缩率；1 MiB 帧使约 90% 的常规会话保持单帧（0% 压缩损失），同时把超大长会话的随机读延迟锁死在 1–2 ms 内，且全量读取直接走 `zstd.stream_reader(..., read_across_frames=True)` 无缝顺序流式解压。

---

## 第三部分：`.sdx` (`sdx/1`) 双层无损归档格式详细规范

### 3.1 归档原子单位：连通根会话树

- **1 个 `.sdx` 文件 = 1 棵连通的根会话树（根会话 + 全部归属子代理/子任务会话）**。
- 本机 8,047 个会话（其中 Antigravity 76.7%、ZCode 79.4%、dsh 74.9% 为子代理）归档后自动收敛为 **~2,100 个 `.sdx` 文件**。
- **特殊边界规则**：
  - **ZCode `task_type = 'fork'`**：视为独立根会话，**绝不并入**父会话树；仅在 `manifest.json` 的 `forked_from_session_id` 中记录血缘。
  - **孤儿子代理**（如 Claude 自动清理遗留的无主 `subagents/`）：作为独立根打包并标记 `"orphan_subagent": true`，保证不漏一根数据。
  - **Antigravity 双根聚合**：同一 UUID 在 `~/.gemini/antigravity` 与 `~/.gemini/antigravity-cli` 中的 `.db` 与 `brain/` 合并打入同一个 `.sdx`，即时消除 60 份重复 `.db`（323 MB）。

### 3.2 跨平台目录拓扑与安全命名规范

```text
<archive_root>/
├── .sessiondex-archive.json              # 挂载点身份哨兵（mount_id, label, removable, schema）
├── ledger.jsonl                          # 追加式 NDJSON 审计台账（归档/清理/外迁/校验记录）
├── transfers/
│   ├── <batch_id>.manifest.json          # 云端 -> 本地 PC 批次清单（逐包 SHA-256）
│   └── <batch_id>.receipt.json           # 本地 PC -> 云端 验签回执
└── <agent>/                              # claude | zcode | kimi | dsh | qoder | opencode | antigravity | copilot
    └── <YYYY>/                           # 根会话 first_ts 的 UTC 年份（缺失则取 archived_at）
        └── <MM>/                         # 两位 UTC 月份 (01..12)
            └── <YYYYMMDD>__<safe_root_id>__<hash8>.sdx
```

**跨平台硬约束（Linux / macOS / Windows）**：
- `<safe_root_id>`：仅保留 ASCII `[A-Za-z0-9._-]`，最长 48 字符；若命中 Windows 保留设备名（`CON`/`PRN`/`AUX`/`NUL`/`COM1`–`COM9`/`LPT1`–`LPT9`，忽略大小写），自动加前缀 `s_`。
- `<hash8>`：`canonical_tree_sha256` 前 8 位小写十六进制 —— 同一会话在两台机器产出完全相同内容时文件名一致（`rsync` 自动去重），若被续写分叉则产出不同文件名，绝不静默覆盖。
- 相对路径最长 ~85 字符，彻底规避 Windows 260 字符 `MAX_PATH` 限制。
- 包内所有路径强制 POSIX `/`、UTF-8 **NFC** 规范化（规避 macOS NFD 分解字符失配）、**严禁符号链接**（源目录中的符号链接如 Claude `debug/latest` 仅作为元数据记录在 `raw/manifest.json`，杜绝 Zip-Slip 与 Windows 符号链接权限报错）。

### 3.3 `.sdx` 容器内部结构

外层为标准 ZIP（`compression=ZIP_STORED`、UTF-8 标志 `0x800`、`allowZip64=True`，Python 3.10–3.13 全原生支持）：

```text
<bundle>.sdx  (ZIP_STORED 容器)
├── manifest.json                         # 明文 UTF-8 JSON (~2-8 KB)：O(1) 会话树目录 + 全成员 SHA-256
├── canonical/
│   └── s/
│       ├── 0.jsonl.zst                   # 根会话规范消息流（1 MiB 分帧 Zstd L6，开启 Zstd 内容校验和）
│       ├── 0.frames.json                 # 帧定位索引：[[start_seq, count, byte_offset, comp_size], ...]
│       ├── 1.jsonl.zst                   # 子代理 #1 规范消息流（按会话拆成员，读主会话无需解压 50 个子代理！）
│       ├── 1.frames.json
│       └── ...
└── raw/
    ├── manifest.json                     # 原样层清单：源根路径、文件/表名、大小、mtime、SHA-256、还原配方
    ├── transcripts.tar.zst               # 主转写原文 / SQLite 全关联表 JSONL 导出 + DDL（单帧 Zstd L6）
    ├── sidecars.tar.zst                  # 文本/JSON 附属物（steps/*/output.txt, artifacts/, exec/, file-history/, scratch/, chatEditingSessions/, checkpoints/）
    ├── native_db/                        # 隔离存放的大型原生二进制库（懒加载，读对话永不触碰）
    │   └── <safe_id>.db.zst              # 如 Antigravity 经 SQLite backup() 合并 WAL 后的干净 .db（~6× 压缩）
    └── media/                            # 已压缩媒体（PNG/JPG/WEBP/MP4/PDF/EPUB）直存（ZIP_STORED，0% 重复压缩）
        └── <sha256[:16]>__<safe_name>
```

> **ZIP64 O(1) 帧定位实现红线（避坑要点）**：ZIP 规范中中央目录（Central Directory）里的 `ZipInfo.extra` 长度与本地文件头（Local File Header, LFH）里的 `extra_len` 在 ZIP64 / 扩展时间戳场景下**可能不一致**！因此实现随机帧 Seek 时，**不可**用 `zinfo.header_offset + 30 + len(zinfo.filename) + len(zinfo.extra)` 估算数据起点，必须：
> 1. 直接使用 Python 标准库 `zf.open(zinfo)` 返回的 `ZipExtFile`（对 `ZIP_STORED` 成员原生支持 O(1) `seek()`）；或
> 2. 自行 `seek(zinfo.header_offset)` 读取 30 字节 LFH 校验 `PK\x03\x04` 并取 LFH 自身的 `lfh_fname_len + lfh_extra_len` 计算精确 `data_start`。

### 3.4 核心 JSON Schema 定义

#### A. 根目录 `manifest.json`
```json
{
  "schema": "sdx/1",
  "archive_id": "0194b8c0-7a10-7c00-8000-123456789abc",
  "archived_at": 1798689600000,
  "archived_by": "sessiondex/0.9.0",
  "source_host": "cloud-dev-01",
  "source_os": "linux",
  "agent": "antigravity",
  "root_session_id": "00918bca-4bd7-4391-aa8b-712a34c910f2",
  "orphan_subagent": false,
  "native_archived": true,
  "canonical_tree_sha256": "a3f91c2b...",
  "sessions": [
    {
      "idx": 0,
      "session_id": "00918bca-4bd7-4391-aa8b-712a34c910f2",
      "parent_session_id": "",
      "forked_from_session_id": "",
      "subagent": false,
      "subagent_kind": "",
      "title": "Design lossless archive architecture",
      "cwd": "/home/coder/sessiondex",
      "first_ts": 1798680000000,
      "last_ts": 1798685000000,
      "msg_count": 42,
      "models": ["gemini-4-neon-xhigh"],
      "usage": {
        "input_tokens": 1205000,
        "fresh_input_tokens": 85000,
        "cache_read_tokens": 1120000,
        "cache_write_tokens": 0,
        "output_tokens": 18400,
        "reasoning_tokens": 0,
        "cost_usd": null
      },
      "canonical_member": "canonical/s/0.jsonl.zst",
      "frames_member": "canonical/s/0.frames.json",
      "canonical_sha256": "d1e2f3...",
      "canonical_raw_bytes": 677478
    }
  ],
  "raw_summary": {
    "manifest_member": "raw/manifest.json",
    "file_count": 184,
    "raw_uncompressed_bytes": 14203910,
    "excluded_redundant": ["brain/.../logs/chunks/*", "brain/.../logs/transcript.jsonl"],
    "include_native_db": true,
    "restorable": true
  },
  "members": {
    "canonical/s/0.jsonl.zst": {"sha256": "...", "bytes": 219100},
    "canonical/s/0.frames.json": {"sha256": "...", "bytes": 128},
    "raw/manifest.json": {"sha256": "...", "bytes": 9412},
    "raw/transcripts.tar.zst": {"sha256": "...", "bytes": 142000},
    "raw/sidecars.tar.zst": {"sha256": "...", "bytes": 310400},
    "raw/native_db/00918bca.db.zst": {"sha256": "...", "bytes": 410700}
  }
}
```

#### B. 规范消息行（`canonical/s/<idx>.jsonl.zst`，无截断 UTF-8 JSONL）
```json
{
  "seq": 0,
  "role": "assistant",
  "ts_ms": 1798680123000,
  "model": "claude-opus-4-6",
  "cwd": "/home/coder/sessiondex",
  "subagent": false,
  "subagent_id": "",
  "text": "完整未截断正文...",
  "reasoning": "完整未截断思考过程...",
  "tools": [
    {
      "name": "Bash",
      "call_id": "toolu_01...",
      "input_summary": "pytest -q",
      "input": {"command": "pytest -q"},
      "output": "完整未截断工具输出（已自动回填 Antigravity steps/*/output.txt、VS Code toolCallResults、OpenCode tool-output/）...",
      "is_error": false
    }
  ],
  "usage": {
    "input_tokens": 45000,
    "fresh_input_tokens": 2000,
    "cache_read_tokens": 43000,
    "cache_write_tokens": 0,
    "output_tokens": 850,
    "reasoning_tokens": 300,
    "cost_usd": 0.0124
  },
  "raw_ref": {
    "member": "raw/transcripts.tar.zst",
    "entry": "projects/-home-coder-sessiondex/uuid.jsonl",
    "line": 42
  },
  "extra": {
    "native_msg_id": "msg_...",
    "parent_msg_id": "msg_...",
    "finish_reason": "end_turn",
    "synthetic": false,
    "attachments": [{"name": "screenshot.png", "raw_member": "raw/media/9a8b7c6d__screenshot.png"}]
  }
}
```

#### C. 挂载相对定位器（`messages.locator` in `index.sqlite`）
```json
{
  "kind": "sdx",
  "mount_id": "pc-cold-hdd-01",
  "relpath": "antigravity/2026/12/20261230__00918bca__a3f91c2b.sdx",
  "session_idx": 0,
  "session_id": "00918bca-4bd7-4391-aa8b-712a34c910f2",
  "seq": 42,
  "frame": 0,
  "line_in_frame": 42
}
```
> **跨平台盘符免疫设计**：`locator` 与 `sources.path`（采用逻辑 URI `sdx://<mount_id>/<relpath>`）**绝不硬编码云端或外接硬盘的绝对路径**！当 Windows 外接移动硬盘盘符从 `E:\` 变成 `F:\`，或 macOS/Linux 调整归档目录路径时，仅需更新 `archive_mounts.root_path` 一行记录即可，50 万条索引消息 0 失效、无需重建索引。

### 3.5 各 Agent 原样保留层（`raw/`）采集清单与合法去重边界

| Agent | `raw/transcripts.tar.zst` | `raw/sidecars.tar.zst` | `raw/native_db/` & `raw/media/` | 合法零损排除项（写入 `manifest.json` 留痕） |
|---|---|---|---|---|
| **Antigravity** | `transcript_full.jsonl` + `conversation_summaries` 行（含 `raw_summary` blob）+ `annotations/<id>.pbtxt` | `steps/*/output.txt`、`tasks/*.log`、`scratch/`、`messages/`、`swarm/`、`subagents/`、用户产物 `*.md/*.json/*.metadata.json` | `native_db/<id>.db.zst`（**经 SQLite `backup()` 合并 WAL 后压入**，由 `include_antigravity_db` 控制）；`media/` 存 `logs/media/`、`media/`、`.user_uploaded/` | `logs/chunks/*`（2.22 GB，100% 字节重复）+ `transcript.jsonl`（647 MB，截断衍生品）→ **零损省 2.87 GB** |
| **ZCode** | 全部 14+ 关联表 JSONL 行导出（`session`、`message`、`part`、`session_entry`、`session_input`、`session_target`、`todo`、`model_usage`、`tool_usage`、`turn_usage`、`input_history`、`session_task_link`、`workflow_*`、`dwf_*`）+ `tasks-index.sqlite` 关联行 + Schema DDL | `cli/artifacts/<id>/`、`cli/agents/<id>/`、`cli/exec/<id>/`、`cli/debug/model-io-<id>.jsonl`、`cli/rollout/model-io-<id>.jsonl` | `media/` 存 `cli/image-cache/<id>/*` 及二进制产物图片 | 排除全局 `log/`、`plugins/`、`server-*/`、`sandbox-*/` |
| **OpenCode** | `session`、`message`、`part`、`todo`、`project`、`session_share`、`session_input`、`session_message`、`session_context_epoch` + DDL（`event`/`event_sequence` 由 `include_opencode_events` 控制） | 引用的 `tool-output/tool_*`、`plans/<ts>-<slug>.md`、可选 `snapshot/` git diff | 若有图片附件入 `media/` | 默认排除 `event`/`event_sequence`（66.8% 中间流式重放冗余，100% 保留终态；可配置开启）；严禁采集 `auth.json` |
| **Kimi Code** | `state.json`、`agents/*/wire.jsonl`、`session_index.jsonl` 切片、`session-index-v5.sqlite` 行（`server/events/<id>.jsonl` 可选） | `agents/*/{tasks,file-history,tool-results,blobs,plans,plan}/`、`logs/kimi-code.log`、`notify/`、`attachments/` | `media/` 存 `media/*`、`media-originals/*`、引用的全局 `files/f_<uuid>` + `file/index.json` 元数据 | 排除 `presence/`、`image-fit-cache/`（派生缩略图） |
| **dsh** | **解包后**的最高版本（或全部并存版本）`session*.jsonl`（记录 `codec_unwrapped: "zstd"` 与原文 SHA-256，消除双压缩并再省 1.76–2.15×）+ `session_projcache/<id>.json` + `workspace.json`/`archive-ledger.json` 条目 | 若有 `vision_toolkit_evidence.json` 切片 | `media/` 存引用的 `attachments/v1/{objects,file-objects,files}/` | v0 流式增量碎片在 `raw/` 原样保留，在 `canonical/` 自动折叠 |
| **Claude Code** | `<id>.jsonl`、`<id>/subagents/**/*.{jsonl,meta.json}`、`history.jsonl` 切片 | `<id>/{tool-results,session-memory}/`、`<id>.cast`、`file-history/<id>/`、`tasks/<id>/`、`session-env/<id>/`、`debug/<id>.txt`、引用的 `paste-cache/` | `media/` 存 `image-cache/<id>/*` | 排除项目级 `memory/*.md`、`.session-aliases` |
| **Qoder** | 跨 worktree 合并后的 `<id>.jsonl`、`subagents/**/*.{jsonl,meta.json}`、`task-*.json`、`state.json`（含加密 `items.s0` 原文）、`compression-v2/state.json`、`tmp/<proj>/logs.json` 切片 | `file-history/<id>/`、`tasks/<id>/`、`session-env/<id>/`、`tmp/<proj>/{logs,tool-outputs,<id>}/` | 若有图片入 `media/` | 排除 `bin/`、`logs/runs/`、`~/.qoder-cli/ai-stats/` |
| **VS Code Copilot Chat & CLI** | VS Code：`chatSessions/<id>.{jsonl,json}`、`workspace.json`/`meta.json`、`state.vscdb` 条目与 `agent-host.db` 行、`transcripts/<id>.jsonl`；<br>CLI：`workspace.yaml`、`events.jsonl`、`session-store.db` 关联行 | VS Code：`chatEditingSessions/<id>/{state.json, contents/*}`；<br>CLI：`checkpoints/`、`files/`、`rewind-file-snapshots/`、`research/` | 若有 `copilot-cli-images/` 引用图片入 `media/` | 排除全局 26 MB `commandEmbeddings.json` / `settingEmbeddings.json` |

---

## 第四部分：`sessiondex` 系统集成架构

### 4.1 核心原则：正交 `storage` 维度 + 统一接口

**绝不把 `archive` 做成第 9 个 `agent`**。归档后的 ZCode 会话仍是 `agent = "zcode"`，仅其 `storage` 属性从 `"live"` 变为 `"archive"`：
- 现有全部按 Agent 过滤（`--agent zcode`）、统计（`stats`/`models`/`insights`）、全文搜索（`search`）、阅读导出（`show`/`export`/`read_session`）**默认统一覆盖 `live + archive`**。
- 新增可选过滤参数 `storage = all | live | archived`（CLI `--storage`、REST `?storage=`、MCP `storage`、Web UI 筛选胶囊），满足按需隔离查询。

### 4.2 `index.sqlite` Schema v6 升级设计

`index.sqlite` 本身完全可重建，升级 `SCHEMA_VERSION = 6`：

```sql
-- sessions 表新增列：
ALTER TABLE sessions ADD COLUMN storage TEXT NOT NULL DEFAULT 'live';      -- 'live' | 'archive'
ALTER TABLE sessions ADD COLUMN archive_mount TEXT NOT NULL DEFAULT '';    -- archive_mounts.mount_id
ALTER TABLE sessions ADD COLUMN archive_relpath TEXT NOT NULL DEFAULT '';  -- 相对路径 (<agent>/<YYYY>/<MM>/...sdx)
ALTER TABLE sessions ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0;    -- 归档时间戳 (ms)
ALTER TABLE sessions ADD COLUMN source_host TEXT NOT NULL DEFAULT '';      -- 来源主机名
ALTER TABLE sessions ADD COLUMN root_session_id TEXT NOT NULL DEFAULT '';  -- 所属会话树根 ID
ALTER TABLE sessions ADD COLUMN content_sha256 TEXT NOT NULL DEFAULT '';   -- 规范层内容摘要（用于跨机去重）

CREATE INDEX IF NOT EXISTS idx_sessions_storage ON sessions(storage, last_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_mount   ON sessions(archive_mount);
CREATE INDEX IF NOT EXISTS idx_sessions_root    ON sessions(agent, root_session_id);

-- sources 表新增列（归档源 path 使用逻辑键 "sdx://<mount_id>/<relpath>"）：
ALTER TABLE sources ADD COLUMN storage TEXT NOT NULL DEFAULT 'live';
ALTER TABLE sources ADD COLUMN mount_id TEXT NOT NULL DEFAULT '';

-- 新增归档挂载点表（支持本地热盘 + 外接可拔插冷盘）：
CREATE TABLE IF NOT EXISTS archive_mounts(
  mount_id TEXT PRIMARY KEY,
  label TEXT NOT NULL DEFAULT '',
  root_path TEXT NOT NULL,
  removable INTEGER NOT NULL DEFAULT 0,
  online INTEGER NOT NULL DEFAULT 1,
  last_seen_ts INTEGER NOT NULL DEFAULT 0
);
```

#### `(agent, session_id)` 冲突优先级与零孤儿原位重绑
维持 `UNIQUE(agent, session_id)` 唯一约束，确保搜索无重复、Token 统计不翻倍：
1. **Live 与 Archive 同时存在**（如归档尚未删源，或归档后又恢复续聊）：若 `live.last_ts > archive.last_ts` 或 `live.msg_count > archive.msg_count`，**Live 胜出**（标记 `archive_stale`）；否则 **Archive 胜出**，后续删源时索引 0 抖动。
2. **多份 `.sdx` 冲突**（跨机重复归档）：`content_sha256` 相同则优先保留本地在线挂载点；不同则按 `(msg_count DESC, last_ts DESC, archived_at DESC, bundle_bytes DESC)` 确定性胜出，其余由 `sessiondex archive dedup` 报告清理。
3. **本机归档原位重绑**：当 `archive run --purge-source` 在本机执行且规范消息无新增补全时，可直接原位 `UPDATE sessions` 与 `messages.{src, locator, msg_key}`，复用既有 `messages.id`（即 `messages_fts.rowid`），实现 **0 个 FTS5 孤儿倒排、<10 ms 切换**。

### 4.3 3.6 GB `index.sqlite` 的空间治理与云端/本地差异化策略

实测本机 `index.sqlite`（3,795.4 MB）的 `dbstat` 构成：
- `messages_fts_data`（无内容 FTS5 倒排）：**2,206.0 MB（58.1%）**
- `messages`（437,562 行截断预览 + 工具摘要）：**1,255.1 MB（33.1%）**
- 辅助索引（`msg_key`、`message_tools` 等）：**144.3 MB（3.8%）**
- `sessions` + `sources`：**5.8 MB（0.15%）**

**三条关键设计策略**：
1. **云端回收必须强制压实索引**：由于 `messages_fts` 是 `content=''` 无内容表，`scan --prune` 删除会话行后会在 `messages_fts_data` 留下大量孤儿倒排，3.6 GB 文件**不会缩小**。因此 `sessiondex archive purge-cloud` 必须默认触发 `scan --full`（重建 FTS5 + `VACUUM` + `wal_checkpoint(TRUNCATE)`），可将云端 `index.sqlite` 从 3.6 GB 立即压实到 **~200–400 MB**（释放 **~3.2 GB**）。
2. **绝不跨机器同步 `index.sqlite`**：索引文件属于纯派生缓存，云端与本地 PC 各自本地重建（云端只索引热会话，本地 PC 统一索引本地热会话 + 全部历史归档）。
3. **本地 PC 多年归档的可选薄索引旋钮**：面对百万级历史消息，在 `config.toml` 的 `[archive]` 中提供可选参数 `index_tool_output_cap`（如 16 KB，默认沿用 64 KB）与 `store_excerpt_cap`（如 1 KB），借助 `.sdx` `<1 ms` 随机重建片段的能力，可把本地 PC 多年归档索引缩小 **45%–60%** 且丝毫不影响对话与思考检索精度。

### 4.4 代码模块改动边界总览

| 模块 | 核心改造点 |
|---|---|
| `src/sessiondex/archive/` *(新增包)* | `format.py`（`.sdx` 写入/校验/O(1) 帧读取）、`provider.py`（`ArchiveProvider`，`kind="sdx"`）、`mounts.py`（哨兵校验/离线状态机）、`collectors/`（8 个 Agent 原始层采集器 + 安全剥离器）、`transfer.py`（清单/分片/回执校验） |
| `src/sessiondex/provider/__init__.py` | 新增 `provider_for_session(row, cfg)` 与 `provider_for_locator(agent, locator, cfg)` 统一分发器 |
| `src/sessiondex/reader.py` & `exporter.py` | 切换至 `provider_for_session`；`reader.context_text()` 与 `read_raw()` 新增 `kind="sdx"` 分支（64 MiB LRU 帧缓存，<1 ms 定位）；各导出渲染器（md/html/json/jsonl/text/outline）**0 改动自动兼容** |
| `src/sessiondex/scanner.py` | 扫描阶段并入全部在线 `ArchiveProvider` 挂载点；`prune_missing_sources()` 先验 `.sessiondex-archive.json` 哨兵——**外接冷盘拔出时标为 `online=0` 且绝不误删索引行** |
| `src/sessiondex/config.py` | 新增 `[archive]` 配置段；为兼容 Python 3.10 简易 TOML 解析器（`_parse_toml_fallback` 不支持数组），多挂载点优先采用平铺子表 **`[archive.mounts]`**（`local_ssd = "..."`、`cold_hdd = "..."`）同时补强数组解析 |
| `src/sessiondex/search.py` / `api.py` / `mcp_server.py` / `cli.py` | 增加 `storage` 过滤；捕获 `ArchiveOfflineError` 返回结构化提示（HTTP `503` / CLI / MCP 告知挂载点名称与路径，并可选返回索引缓存摘要）；新增 `sessiondex archive ...` 命令组与 `/api/archives`、`/api/sessions/{agent}/{sid}/artifacts` 接口 |
| `src/sessiondex/web/index.html` | 卡片增加 `ARCHIVED` / `OFFLINE` 徽标与 `Storage` 筛选；归档会话将 `claude --resume` 按钮替换为 `sessiondex export` / `archive restore`；Settings 弹窗展示归档挂载点在线状态 |

---

## 第五部分：安全剥离与云端 → 本地 PC 迁移全生命周期

### 5.1 六阶段零丢失闭环架构

```mermaid
flowchart LR
    A["1. 云端活跃源数据\n(8 Agent: 31.6 GB)"] -->|"archive plan / run\n(原子落盘 + SHA-256 独立回读验签)"| B["2. 云端暂存归档区\n(~2,100 个 .sdx: 3.4-5.5 GB)"]
    B -->|"两阶段核验后剥离源\n(锁守卫 + SQLite VACUUM INTO)"| C["3. 云端源目录瘦身\n(释放 ~85% 源空间;\n索引原位重绑至 .sdx)"]
    B -->|"rsync / rclone /\nfilesctl 2GB 分片包"| D["4. 本地 PC 接收校验\n(archive receive:\n全量 SHA-256 验签 + 本地建索引)"]
    D -->|"生成加密校验回执\nbatch.receipt.json (~50 KB)"| E["5. 回执门控云端清理\n(archive purge-cloud:\n比对回执 -> rm .sdx -> scan --full)"]
    D -->|"本地热 SSD +\n外接冷盘 HDD"| F["6. 本地 PC 统一检索\n(热会话 + 热归档 + 离线安全冷归档)"]
```

### 5.2 两阶段提交与崩溃恢复保证（源数据零丢失底线）

```bash
# 推荐两步最稳妥流（也可加 --purge-source 合并执行，内置同样严格的两阶段门控）
sessiondex archive plan --older-than 30d --agent antigravity,zcode,kimi,dsh
sessiondex archive run  --older-than 30d --no-purge
sessiondex archive verify --all
sessiondex archive purge-source --batch <run_id>
```

**强不变量（在校验通过前，绝不触碰源 Agent 任何 1 字节）**：
1. **原子落盘**：先写入 `<archive_dir>/.staging/<name>.tmp.<pid>`，流式计算所有内部成员 SHA-256，最后写 `manifest.json` → `fsync()` → 原子 `os.replace()` 至正式目录 → `fsync()` 父目录。
2. **独立回读验证**：用新打开的只读句柄重读 `.sdx`：验证 ZIP 结构、逐成员核对 SHA-256、逐帧解压验证 `canonical` 消息数与 `frames.json` 行对齐、核对 `raw/manifest.json` 文件数与校验和。
3. **记入 `ledger.jsonl`** 后，执行剥离前**二次复检活跃锁与文件指纹**（若打包期间用户恰好恢复了该会话导致 `mtime`/大小变化，自动中止该会话树的删源，原样保留活数据！）。
4. **SQLite 批量单次压实**：`zcode` / `opencode` 整批删完后只做**一次**离线 `VACUUM INTO` + 完整性校验 + 原子替换 + 重置水位线，绝不逐会话 `VACUUM`。

**崩溃恢复矩阵**：
- *阶段 1 写 `.tmp` 时崩溃*：源数据 100% 完好；下次运行自动清理 `.staging/*.tmp.*`。
- *阶段 2 落盘完成、删源前崩溃*：双份完好；续跑通过 `ledger.jsonl` 识别已验签 `.sdx`，跳过重压缩，直接续做删源。
- *SQLite `VACUUM INTO` 中途崩溃*：原 `db.sqlite` 在最终 `os.replace()` 前零改动；重试清理 `.compact.tmp` 即可。

### 5.3 云端 → 本地 PC 无损迁移与回执门控清理

1. **云端生成传输清单**：
   ```bash
   sessiondex archive pack-transfer --dest-label local-pc --out transfers/batch-20261231.manifest.json
   ```
2. **三种原生传输通道（无缝适配各类网络环境）**：
   - **通道 A（推荐，`rsync` / `rclone`）**：`rsync -av --partial --progress cloud:~/.local/share/sessiondex/archive/ ~/sessiondex-archive/` —— 不可变文件名天然支持断点续传与零重复传输。
   - **通道 B（内置 `filesctl` 个人文件站）**：
     ```bash
     # 将已压缩的 .sdx 按 2 GB 无压缩 .tar 分片（0% 重复压缩开销）
     sessiondex archive export-batch --manifest transfers/batch-20261231.manifest.json --out-dir /tmp/sdx-batch --split-gb 2
     filesctl put /tmp/sdx-batch/ exports/sessiondex/batch-20261231/
     ```
     用户从受 Authentik 保护的 `https://files.aixyz.cloud/exports/sessiondex/batch-20261231/` 下载到本地 PC 即可。
   - **通道 C（手动 SCP / 移动硬盘拷贝）**：直接拷贝 `<agent>/<YYYY>/<MM>/*.sdx` 与 `manifest.json`。
3. **本地 PC 验签入库并签发回执**：
   ```bash
   sessiondex archive receive --manifest batch-20261231.manifest.json \
                              --source ~/Downloads/sdx-batch/ \
                              --receipt-out batch-20261231.receipt.json
   ```
   本地 PC 逐包核验全文件 SHA-256 + 包内 `manifest.json` 完整性 → 原子归入本地归档库 → 写入本地 `index.sqlite` → 输出约 ~50 KB 的 `batch-20261231.receipt.json`（凡有校验不通过或缺失的包标为 `mismatch`/`missing`）。
4. **云端凭回执安全删除并压实索引**：
   ```bash
   # 将回执传回云端后执行（无匹配回执拒绝删除！）
   sessiondex archive purge-cloud --receipt batch-20261231.receipt.json --compact-index
   ```
   云端逐一复算本地 `.sdx` SHA-256 确认与回执一致 → `unlink` 秒级释放空间 → 在云端 `ledger.jsonl` 写入约 200 B 的搬迁存根（保留*“已迁至 `local-pc`”*可追溯记录）→ 自动执行 `scan --full` 压实 3.6 GB `index.sqlite`。

### 5.4 本地 PC 多挂载点配置示例与跨机去重/还原

```toml
# 本地 PC: ~/.config/sessiondex/config.toml 或 %APPDATA%\sessiondex\config.toml
[archive]
dir = "~/sessiondex-archive"          # 主归档目录（常驻 SSD）
compression_level = 6
frame_target_kb = 1024
include_antigravity_db = false        # 默认 false（保留全部转写/大输出/产物/媒体，总包 ~3.4 GB）；有意原生还原时可设为 true（~5.5 GB）
include_opencode_events = false       # 过滤 67% 流式重放冗余，保留 100% 终态
include_kimi_server_events = false    # 过滤 484 MB 服务端 SSE 重放日志

[archive.mounts]
# 兼容 Python 3.10 简易 TOML 解析器；每个根目录下存有 .sessiondex-archive.json 哨兵
cold_hdd = "/Volumes/ColdDrive/sessiondex-archive"    # macOS 外接盘示例
# cold_win = "E:/Backups/sessiondex-archive"          # Windows 外接盘示例（盘符变 F: 改此行即可，无需重建索引）
```

- **离线冷盘体验**：拔掉 `cold_hdd` 后运行 `sessiondex scan --prune`，不会删除任何冷盘索引行；`search` / `sessions` / `stats` 及缓存摘要继续 100% 可用；尝试全文读取/导出时优雅报错并提示挂载标签与路径。
- **跨机去重（`sessiondex archive dedup`）**：相同 `content_sha256` 自动识别重复；同会话不同时期快照（前缀超集）提示清理旧版；分叉快照默认双保留。
- **按需原生还原（`sessiondex archive restore <agent> <session_id>`）**：依据 `raw/manifest.json` 反向恢复到目标 Agent 目录或 SQLite 库（自动重压 `dsh` `.v4.jsonl.zstd`、重写 Kimi/Claude 跨机路径、按拓扑序回插 ZCode/OpenCode 事务）。

### 5.5 本机实测空间回收收益估算

假设对本机全部历史会话执行归档并外迁至本地 PC（云端仅留近期活跃会话）：

| 存储项 | 归档前占用 | `.sdx` 全量归档体积 (`include_antigravity_db=true`) | `.sdx` 轻量无损体积 (`include_antigravity_db=false`) | 迁至本地 PC 并清理云端后可释放空间 |
|---|---:|---:|---:|---:|
| Antigravity (`.db` + `brain/`) | 20.54 GB | ~3.45 GB *(去重双根 + 去 `chunks/` + Zstd)* | ~1.35 GB *(保留全部转写/大输出/产物/媒体)* | **~18.5–20.0 GB** |
| ZCode (`db.sqlite` + 1.48 GiB 附属物) | 4.16 GB *(会话部分)* | ~0.85 GB | ~0.85 GB | **~3.5–4.0 GB** *(需离线 `VACUUM INTO`)* |
| Kimi Code (`sessions/` + `server/events/`) | 3.01 GB *(会话部分)* | ~0.55–0.65 GB | ~0.55–0.65 GB | **~2.6–2.9 GB** |
| dsh (`sessions/` + 引用附件) | 0.60 GB *(会话部分)* | ~0.30 GB | ~0.30 GB | **~0.50 GB** *(另含 876 MB 可选清理备份/缓存)* |
| Claude + Qoder + OpenCode + Copilot | 0.05 GB *(会话部分)* | ~0.01 GB | ~0.01 GB | **~0.04 GB** |
| `sessiondex` `index.sqlite` | 3.60 GB | *(不传输，各端本地重建)* | *(不传输，各端本地重建)* | **~3.20 GB** *(`scan --full` 压实后余 ~0.3–0.4 GB)* |
| **合计** | **~31.96 GB** *(纯会话+索引)* | **~5.2–5.5 GB（降幅 ~83%）** | **~3.1–3.4 GB（降幅 ~89%）** | **~28.3–30.6 GB** *(含可选缓存清理可达 **~32 GB+**)* |

---

## 第六部分：分期实施路线图与待拍板策略项

### 6.1 分期实施建议

- **Phase 1 — 无损基座与只读归档集成（零破坏风险）**
  1. 修复 1.3 节列出的 5 个现有 Provider 数据丢失 Bug（Kimi Token、Copilot `toolCallResults` & `code-server`、dsh `v3`/`parentSession`/v0、Qoder 子代理、SQLite `VACUUM` 水位线自愈）。
  2. 实现 `src/sessiondex/archive/` 的 `.sdx` 写入/校验/O(1) 帧读取器、`ArchiveProvider` 与挂载点哨兵管理。
  3. 升级 `index.sqlite` 至 `SCHEMA_VERSION = 6`，打通 `reader` / `exporter` / `search` / `scanner`（离线冷盘保护）/ `config` / REST / MCP / CLI `--storage` / Web UI `ARCHIVED` 与 `OFFLINE` 视图。
  4. 上线只读与无破坏命令：`archive plan`、`archive run --no-purge`、`archive verify`、`archive mounts`。
- **Phase 2 — 安全剥离源 Agent 与云端→本地 PC 闭环**
  1. 按风险由低到高分批上线 8 个 Agent 的 Raw 采集器与带活跃锁守卫的源剥离器（第 1 梯队：`claude`/`qoder`/`dsh`/`kimi`；第 2 梯队：`opencode`/`zcode` 含批量 `VACUUM INTO`；第 3 梯队：`antigravity` LS API + `copilot` 离线 `state.vscdb`）。
  2. 上线 `purge-source`、`pack-transfer`、`export-batch`（`filesctl` 友好分片）、`receive`、`purge-cloud --receipt --compact-index`、`dedup`。
- **Phase 3 — 原生还原与体验增强**
  1. 实现 `archive restore`（支持按需恢复单会话回原 Agent）。
  2. Web UI 新增归档产物/截图直览（`/api/sessions/{agent}/{sid}/artifacts`，直接从 `.sdx` 的 `raw/media/` 与 `raw/sidecars.tar.zst` 按需提取展示）。
  3. 可选：当单归档区超过 5 万个 `.sdx` 文件时，支持年度合包 `.sdxpack`。

### 6.2 已拍板的 5 项默认策略决策

以下 5 项策略默认值已由用户确认，并在 `[archive]` 配置与 CLI 参数中保留完整可覆盖能力：

| # | 配置项 | 已确认默认值 | 权衡与支持说明 |
|---|---|---|---|
| 1 | `archive.include_antigravity_db` | **`false`** | 默认不打包 Antigravity 原生二进制 `.db`（可再省 **~2.1 GB**，本机总包仅 ~3.4 GB，仍 100% 保留可读转写 + `steps/*/output.txt` + `tasks/` + `scratch/` + 产物/截图）；若用户有意需要原生 `agy -r` 还原，设为 `true`（或传 `--include-antigravity-db`）即可经 SQLite `backup()` 合并 WAL 后完整压入 `.db.zst`。 |
| 2 | `archive.include_opencode_events` | **`false`** | OpenCode `event` 表占库 66.8% 且纯属中间流式状态重放；默认保留 100% 最终消息/零件/工具输出/待办，设为 `true` 可连中间流式轨迹一并留存。 |
| 3 | `archive.include_kimi_server_events` | **`false`** | Kimi `server/events/*.jsonl`（484 MB 原文 / ~75 MB Zstd）是服务端 SSE 重放日志，`wire.jsonl` 已含完整会话数据；设为 `true` 可连服务端事件一并打包。 |
| 4 | 非会话大缓存清理（`dsh/backups` 571M、`dsh/cache` 305M、`kimi/search-index` 157M、`zcode/repo-snapshot-quarantine` 177M） | **仅提示 + 独立 `clean-caches` 命令** | 绝不在会话归档时静默删除非会话缓存/升级备份，仅在 `archive plan` 中列出可回收体量，由用户显式执行 `sessiondex archive clean-caches` 清理。 |
| 5 | 云端 `purge-cloud` 后是否保留搬迁存根 | **保留 `ledger.jsonl` 轻量存根（~200 B/会话）** | 云端 `index.sqlite` 彻底移除并压实（释放 3.2 GB），同时保留仅 ~1.6 MB 的 `ledger.jsonl`，当在云端查询旧会话 ID 时可明确提示*“已于 YYYY-MM-DD 无损迁移至本地归档 `local-pc`”*。 |
