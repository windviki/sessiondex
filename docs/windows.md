# Windows installation and agent integration

sessiondex ships as a single native compiled Go binary for Windows (`amd64` and
`arm64`) with SQLite **3.55.0** and FTS5 (`contentless_delete=1`) compiled in —
zero Python runtime, zero virtualenvs, zero host SQLite 3.38 limitations, and
zero `pythonw.exe` workarounds.

## Install

### Option 1: npm / npx (cross-platform prebuilt native binary)

```powershell
npm install -g @aixyzstudio/sessiondex
```

Installs the matching `win32/x64` or `win32/arm64` native Go binary via
platform `optionalDependencies` (no `postinstall` script, works with npm
mirrors).

### Option 2: PowerShell one-liner

Detects `amd64` or `arm64`, downloads the release archive from GitHub Releases,
verifies its SHA-256 checksum, installs to
`%LOCALAPPDATA%\sessiondex\bin\sessiondex.exe`, and idempotently adds that
directory to your User `PATH`:

```powershell
irm https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.ps1 | iex
```

To pin a version, pick a custom directory, or skip modifying `PATH`, download
and run `scripts/install.ps1` with `-Version v1.0.0`, `-InstallDir <path>`, or
`-NoModifyPath` (or set `SESSIONDEX_VERSION`, `SESSIONDEX_INSTALL_DIR`,
`SESSIONDEX_NO_MODIFY_PATH=1`).

### Option 3: Scoop

```powershell
scoop bucket add windviki https://github.com/windviki/scoop-bucket
scoop install sessiondex
```

### Option 4: GitHub Releases archive or build from source

Prebuilt `sessiondex_<version>_windows_{amd64,arm64}.zip` archives (including
`integrations/skills/` and `integrations/antigravity/plugin/`) are available on
[GitHub Releases](https://github.com/windviki/sessiondex/releases).

To build from source (requires Go 1.24+ and a C compiler such as MinGW `gcc` or
`clang` for CGO SQLite):

```powershell
git clone https://github.com/windviki/sessiondex
cd sessiondex
$env:CGO_ENABLED = "1"
go build -tags sqlite_fts5 -o sessiondex.exe ./cmd/sessiondex
```

### First run

```powershell
sessiondex version
sessiondex scan
sessiondex status
sessiondex search "启动" --agent kimi --from today
```

In Git Bash, once `%LOCALAPPDATA%\sessiondex\bin` (or Scoop's shims directory)
is on `PATH`, run `sessiondex` directly — or invoke
`"$LOCALAPPDATA/sessiondex/bin/sessiondex.exe" scan`.

## Index & archive storage locations

The index defaults to `%LOCALAPPDATA%\sessiondex\index.sqlite` (or
`%USERPROFILE%\AppData\Local\sessiondex\index.sqlite` when `LOCALAPPDATA` is
unset). `SESSIONDEX_CACHE_DIR` and `SESSIONDEX_INDEX` override these locations.
With bundled SQLite 3.55.0 (`contentless_delete=1`, schema v7), updates,
deletes, and `--prune` cleanly remove FTS5 postings with zero orphan postings.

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
sessiondex config --init                 # creates config.toml & registers Windows login autostart
sessiondex config --list --show-origin   # print all resolved settings with origin
sessiondex config service.autostart false # disable & remove autostart entry
sessiondex service status                # inspect server + autostart status
sessiondex service ensure                # idempotent on-demand start (when autostart is off)
sessiondex web --open                    # hosts http://127.0.0.1:8765/ and opens browser
sessiondex stop                          # stop the background server
```

By default (`service.autostart = true`), Windows autostart registers a user-level
`HKCU\Software\Microsoft\Windows\CurrentVersion\Run` entry (`sessiondex`) that
invokes `sessiondex.exe serve --log-to-file` directly (falling back to
`%APPDATA%\Microsoft\Windows\Start Menu\Programs\Startup\sessiondex.cmd` if
registry access is restricted). Detached background starts (`sessiondex serve -d`
and `sessiondex service ensure`) use Win32 `CREATE_NO_WINDOW | DETACHED_PROCESS`
so no console window flashes. Disable autostart anytime with
`sessiondex config service.autostart false`, `sessiondex service disable`,
`$env:SESSIONDEX_AUTOSTART = "0"`, or the Web UI Settings panel.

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
sessiondex scan --agent zcode,copilot
```

Windows drive-letter and UNC `file://` workspace URIs are decoded into usable
paths. SQLite databases are opened read-only through quoted URIs, including
paths containing spaces, non-ASCII characters, `#`, or `%`. Exported files and
metadata are read and written as UTF-8. Redirected CLI output also uses UTF-8,
so JSON output and MCP stdio work when an agent launches `sessiondex.exe` under
a legacy Windows locale.

## Connect agents

Agents can invoke `sessiondex` directly when on `PATH`, or use the absolute
executable path in stdio MCP configurations so GUI apps do not depend on a
refreshed shell environment:

```powershell
$Sessiondex = (Get-Command sessiondex).Source
& $Sessiondex mcp
```

A JSON configuration can use forward slashes to avoid escaping backslashes:

```json
{
  "command": "C:/Users/you/AppData/Local/sessiondex/bin/sessiondex.exe",
  "args": ["mcp"]
}
```

(If installed via Scoop, use `C:/Users/you/scoop/shims/sessiondex.exe` or
`"sessiondex"`.)

Stop the foreground `& $Sessiondex mcp` smoke test with Ctrl+C after checking
that the process starts. Register it with each agent using the per-agent
snippets in [integrations/mcp.md](../integrations/mcp.md). That guide includes
the Windows VS Code MCP path and current OpenCode V2 and Copilot CLI formats.
For the natural-language skill and its PowerShell installation example, see
[integrations/skills.md](../integrations/skills.md).

## Verify an installation

```powershell
sessiondex version
sessiondex scan --full
sessiondex agents --json
sessiondex search "Windows" --json
```

If you built from source, run the synthetic Go test suite:

```powershell
$env:CGO_ENABLED = "1"
go test -tags sqlite_fts5 ./...
```

The tests build synthetic stores for all eight agent formats. They additionally
cover Windows drive and UNC paths, native agent directory overrides, portable
VS Code, Copilot JSON snapshots and JSONL patch streams, UTF-8 metadata, and
special-character SQLite paths.
