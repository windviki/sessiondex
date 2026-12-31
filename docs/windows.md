# Windows installation and agent integration

sessiondex supports native Windows Python and native Windows agent storage. Python
3.10+ with SQLite FTS5 is sufficient; the test suite also covers Python 3.11
installations bundled with SQLite 3.38.

## Install from PowerShell

Run these commands in the repository checkout:

```powershell
python -m venv .venv
& .\.venv\Scripts\python.exe -m pip install -e '.[dev]'
& .\.venv\Scripts\sessiondex.exe version
& .\.venv\Scripts\sessiondex.exe scan
& .\.venv\Scripts\sessiondex.exe status
```

Activation is optional. To use the shorter `sessiondex` command in the current
PowerShell session:

```powershell
$env:Path = "$PWD\.venv\Scripts;$env:Path"
sessiondex search "启动" --agent kimi --from today
```

For Git Bash, use the Windows virtual-environment paths explicitly:

```bash
python -m venv .venv
.venv/Scripts/python.exe -m pip install -e ".[dev]"
.venv/Scripts/sessiondex.exe scan
```

The index defaults to `%LOCALAPPDATA%\sessiondex\index.sqlite` (or
`%USERPROFILE%\AppData\Local\sessiondex\index.sqlite` when `LOCALAPPDATA` is
unset). `SESSIONDEX_CACHE_DIR` and `SESSIONDEX_INDEX` override these locations.
Lossless `.sdx` archives default to `%LOCALAPPDATA%\sessiondex\archive`
(override via `SESSIONDEX_ARCHIVE_DIR` or `[archive] dir` in `config.toml`).
External drives can be registered under `[archive.mounts]` (e.g.
`cold_hdd = "E:/Backups/sessiondex-archive"`) — if Windows changes the drive
letter later (`E:` → `F:`), run `sessiondex archive mounts add cold_hdd F:/Backups/sessiondex-archive`
and existing index entries keep working immediately without rebuilding
`index.sqlite`. Unplugging a removable archive drive is offline-safe:
`sessiondex scan --prune` never deletes indexed rows for an offline mount.

## Local Web UI, git-style `config`, and Windows login autostart

The optional TOML config file defaults to `%APPDATA%\sessiondex\config.toml`
(override with `SESSIONDEX_CONFIG` or `-f`):

```powershell
& .\.venv\Scripts\sessiondex.exe config --init                 # creates config.toml & registers Windows login autostart
& .\.venv\Scripts\sessiondex.exe config --list --show-origin   # print all resolved settings with origin
& .\.venv\Scripts\sessiondex.exe config service.autostart false # disable & remove autostart entry
& .\.venv\Scripts\sessiondex.exe service status                # inspect server + autostart status
& .\.venv\Scripts\sessiondex.exe service ensure                # idempotent on-demand start (when autostart is off)
& .\.venv\Scripts\sessiondex.exe web --open                    # hosts http://127.0.0.1:8765/ and opens browser
& .\.venv\Scripts\sessiondex.exe stop                          # stop the background server
```

By default (`service.autostart = true`), Windows autostart registers a user-level
`HKCU\Software\Microsoft\Windows\CurrentVersion\Run` entry (`sessiondex`) using
`pythonw.exe` when present so no console window flashes on login (falling back to
`%APPDATA%\Microsoft\Windows\Start Menu\Programs\Startup\sessiondex.cmd` if registry
access is restricted). Disable anytime with `sessiondex config service.autostart false`,
`sessiondex service disable`, `$env:SESSIONDEX_AUTOSTART = "0"`, or the Web UI Settings panel.

Set `[web] enabled = false` (or run `sessiondex config web.enabled false`,
`config --init --no-web`, set `$env:SESSIONDEX_WEB = "0"`, or pass `--no-web`)
to disable hosting the Web UI while keeping the REST API and MCP endpoint active.

## Agent storage discovered on Windows

| agent | Default Windows storage | Override |
|---|---|---|
| Claude Code | `%USERPROFILE%\.claude\projects` | `SESSIONDEX_CLAUDE_DIR` points to `.claude` |
| ZCode | `%USERPROFILE%\.zcode\cli\db\db.sqlite` | `SESSIONDEX_ZCODE_DB` |
| Kimi Code | `%USERPROFILE%\.kimi-code\sessions` | `SESSIONDEX_KIMI_DIR` points to `.kimi-code` |
| dsh (DeepSeek) | `%USERPROFILE%\.dsh\sessions` (`v4`, `v3`, and `v0` + `parentSession` subagents) | `SESSIONDEX_DSH_DIR` points to `.dsh` |
| Qoder | `%USERPROFILE%\.qoder-cn\projects` (main + cross-worktree subagents) | `SESSIONDEX_QODER_DIR` points to `.qoder-cn` |
| OpenCode | `%USERPROFILE%\.local\share\opencode\opencode.db` | `SESSIONDEX_OPENCODE_DB`; OpenCode's own `OPENCODE_DB` is also honored |
| Antigravity (`agy`) | `%USERPROFILE%\.gemini\antigravity-cli` and `%USERPROFILE%\.gemini\antigravity` | `SESSIONDEX_ANTIGRAVITY_DIR` |
| Copilot CLI | `%USERPROFILE%\.copilot\session-state` | `SESSIONDEX_COPILOT_DIR`; Copilot's own `COPILOT_HOME` is also honored |
| VS Code Copilot Chat | `%APPDATA%\Code\User\workspaceStorage` | automatic discovery; see below |

VS Code Insiders and VSCodium are discovered under their corresponding
`%APPDATA%` directories. Portable VS Code is supported through its own
`VSCODE_PORTABLE` variable at
`%VSCODE_PORTABLE%\user-data\User\workspaceStorage`.

`SESSIONDEX_COPILOT_DIR` selects a single Copilot root and disables automatic VS
Code storage discovery. Point it either at the Copilot CLI home (`.copilot`) or
at a custom VS Code `User` directory containing `workspaceStorage`. Leave it
unset to discover both Copilot CLI and the standard VS Code locations.

Environment overrides take precedence in this order: `SESSIONDEX_*`, the agent's
native variable (`OPENCODE_DB` or `COPILOT_HOME`), then the default path. For
example, in PowerShell:

```powershell
$env:SESSIONDEX_ZCODE_DB = 'D:\AgentData\zcode\db.sqlite'
$env:COPILOT_HOME = 'D:\AgentData\copilot'
& .\.venv\Scripts\sessiondex.exe scan --agent zcode,copilot
```

Windows drive-letter and UNC `file://` workspace URIs are decoded into usable
paths. SQLite databases are opened read-only through quoted URIs, including
paths containing spaces, non-ASCII characters, `#`, or `%`. Exported files and
metadata are read and written as UTF-8. Redirected CLI output also uses UTF-8,
so JSON output and MCP stdio work when an agent launches `sessiondex.exe` under
a legacy Windows locale.

## Connect agents

Use the absolute Windows executable in stdio MCP configurations so agents do not
depend on an activated shell:

```powershell
$Sessiondex = (Resolve-Path .\.venv\Scripts\sessiondex.exe).Path
& $Sessiondex mcp
```

A JSON configuration can use forward slashes to avoid escaping backslashes:

```json
{
  "command": "C:/work/dev/code/sessiondex/.venv/Scripts/sessiondex.exe",
  "args": ["mcp"]
}
```

Stop this foreground MCP example with Ctrl+C after checking that the process
starts. Register it with each agent using the per-agent snippets in
[integrations/mcp.md](../integrations/mcp.md). That guide includes the Windows
VS Code MCP path and current OpenCode V2 and Copilot CLI formats. For the
natural-language skill and its PowerShell installation example, see
[integrations/skills.md](../integrations/skills.md).

## Verify an installation

```powershell
& .\.venv\Scripts\python.exe -m pytest
& .\.venv\Scripts\sessiondex.exe scan --full
& .\.venv\Scripts\sessiondex.exe agents --json
& .\.venv\Scripts\sessiondex.exe search "Windows" --json
```

The tests build synthetic stores for all eight agent formats. They additionally
cover Windows drive and UNC paths, native agent directory overrides, portable
VS Code, Copilot JSON snapshots and JSONL patch streams, UTF-8 metadata,
special-character SQLite paths, and older FTS5 builds.
