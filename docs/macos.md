# macOS installation and agent integration

sessiondex runs natively on Apple Silicon (`arm64`) and Intel (`x86_64`) Macs.
Python 3.10+ with SQLite FTS5 is required. Avoid the system `/usr/bin/python3`
stub (3.9 on older Xcode Command Line Tools) and use Homebrew Python 3.11+ or
`uv` instead.

## Install

```bash
git clone https://github.com/windviki/sessiondex && cd sessiondex
uv venv && uv pip install -e '.[dev]'
# or with Homebrew Python:
# /opt/homebrew/bin/python3 -m venv .venv && .venv/bin/pip install -e '.[dev]'

.venv/bin/sessiondex version
.venv/bin/sessiondex scan
.venv/bin/sessiondex status
```

To make `sessiondex` available from any shell and agent skill:

```bash
mkdir -p ~/.local/bin
ln -sf "$PWD/.venv/bin/sessiondex" ~/.local/bin/sessiondex
```

If `~/.local/bin` is not already on your `PATH`, add it to `~/.zshrc`:

```zsh
export PATH="$HOME/.local/bin:$PATH"
```

The index defaults to `~/.cache/sessiondex/index.sqlite` (or
`$XDG_CACHE_HOME/sessiondex/index.sqlite` when `XDG_CACHE_HOME` is set).
`SESSIONDEX_CACHE_DIR` and `SESSIONDEX_INDEX` override these locations.
Lossless `.sdx` archives default to `~/.local/share/sessiondex/archive` (or
`$XDG_DATA_HOME/sessiondex/archive`; override via `SESSIONDEX_ARCHIVE_DIR` or
`[archive] dir` in `config.toml`). External drives such as
`/Volumes/ColdDrive/sessiondex-archive` can be added under `[archive.mounts]`
(`sessiondex archive mounts add cold_hdd /Volumes/ColdDrive/sessiondex-archive`);
unmounting the drive is offline-safe (`scan --prune` never drops its indexed
rows, and re-mounting at a new path works without rebuilding `index.sqlite`).
Running `sessiondex scan --full` rebuilds the index and runs `VACUUM` + WAL
checkpointing so freed pages are reclaimed on disk.

## Local Web UI, git-style `config`, and login autostart (`launchd`)

Start the embedded local Web UI or manage configuration and macOS login autostart:

```bash
sessiondex config --init                 # writes ~/.config/sessiondex/config.toml & registers LaunchAgent
sessiondex config --list --show-origin   # print all resolved settings with source
sessiondex config service.autostart false # disable & remove ~/Library/LaunchAgents/com.sessiondex.server.plist
sessiondex web --open                    # launches http://127.0.0.1:8765/ and opens your browser
sessiondex service status                # inspect running server and launchd registration
sessiondex service ensure                # start on demand when autostart is disabled
sessiondex stop                          # stop the background server
```

To keep REST/MCP only and disable hosting the Web UI page, run `sessiondex config web.enabled false`
(or initialize with `sessiondex config --init --no-web`, set `SESSIONDEX_WEB=0`, or pass
`sessiondex serve --no-web`). Precedence is:
CLI flags > `SESSIONDEX_*` environment variables > `config.toml` > defaults.

## Agent storage discovered on macOS

| agent | Default macOS storage | Override |
|---|---|---|
| Claude Code | `~/.claude/projects` (main, flat subagents, and nested workflow subagents) | `SESSIONDEX_CLAUDE_DIR`; Claude's own `CLAUDE_CONFIG_DIR` is also honored |
| ZCode | `~/.zcode/cli/db/db.sqlite` | `SESSIONDEX_ZCODE_DB` |
| Kimi Code | `~/.kimi-code/sessions` (`state.json` `cwd` or `workDir` + `wire.jsonl`) | `SESSIONDEX_KIMI_DIR` points to `.kimi-code` |
| dsh (DeepSeek) | `~/.dsh/sessions` (`v4`, `v3`, and `v0` + `parentSession` subagents) | `SESSIONDEX_DSH_DIR` points to `.dsh` |
| Qoder | `~/.qoder-cn/projects` (main + cross-worktree subagents) | `SESSIONDEX_QODER_DIR` points to `.qoder-cn` |
| OpenCode | `~/.local/share/opencode/opencode.db` | `SESSIONDEX_OPENCODE_DB`; `OPENCODE_DB` and `XDG_DATA_HOME` are also honored |
| Antigravity (`agy` / Desktop) | `~/.gemini/antigravity-cli` and `~/.gemini/antigravity` | `SESSIONDEX_ANTIGRAVITY_DIR` |
| Copilot CLI | `~/.copilot/session-state` | `SESSIONDEX_COPILOT_DIR`; Copilot's own `COPILOT_HOME` is also honored |
| VS Code Copilot Chat | `~/Library/Application Support/Code/User/{workspaceStorage/*/chatSessions,globalStorage/emptyWindowChatSessions,profiles/*}` | automatic discovery; see below |

VS Code Insiders (`Code - Insiders`), `Code - Exploration`, and `VSCodium` are
also discovered under `~/Library/Application Support/`. Portable VS Code is
supported via `VSCODE_PORTABLE` (`$VSCODE_PORTABLE/user-data/User`).

`SESSIONDEX_COPILOT_DIR` selects a single Copilot root and disables automatic VS
Code storage discovery. Point it at `~/.copilot`, a custom VS Code `User`
directory, or a specific `chatSessions` / `emptyWindowChatSessions` directory.
Leave it unset to discover both Copilot CLI and standard VS Code locations.

Environment overrides take precedence in this order: `SESSIONDEX_*`, the agent's
native variable (`CLAUDE_CONFIG_DIR`, `OPENCODE_DB`, `COPILOT_HOME`), XDG base
dirs (`XDG_DATA_HOME` for OpenCode, `XDG_CACHE_HOME` for the index), then the
built-in default path.

## macOS-specific behaviors

- **Unicode NFD/NFC normalization**: macOS filesystem paths and percent-encoded
  `file://` URIs can carry decomposed Unicode (NFD, e.g. Hangul Jamo, Japanese
  dakuten, or accented Latin). `tokenize` and `file://` URI decoding normalize
  non-ASCII text to NFC so queries typed on a macOS keyboard match NFD records.
- **zsh `--cwd` convenience**: Leading `~` (`--cwd "~/Documents/proj*"`) is
  expanded and trailing slashes from zsh tab-completion (`--cwd /Users/me/proj/`)
  are normalized while preserving explicit globs (`--cwd /Users/me/proj/*`) and
  POSIX case sensitivity.
- **Read-only SQLite + WAL snapshots**: ZCode, OpenCode, and Antigravity's
  `conversation_summaries.db` are opened read-only (`mode=ro`). If a database
  has a stale WAL left by an app exit, sessiondex recovers a snapshot copy in
  its cache directory without modifying the original database.

## Connect agents

GUI apps launched from Finder/Spotlight on macOS (such as VS Code and
Antigravity Desktop) do not inherit `~/.zshrc` `PATH`. Use the **absolute path**
to `.venv/bin/sessiondex` (or `~/.local/bin/sessiondex`) in MCP configs:

```json
{
  "command": "/Users/you/path/to/sessiondex/.venv/bin/sessiondex",
  "args": ["mcp"]
}
```

Per-agent registration snippets (including macOS VS Code's
`~/Library/Application Support/Code/User/mcp.json` and Antigravity's
`~/.gemini/config/mcp_config.json`) live in [integrations/mcp.md](../integrations/mcp.md).
Skill installation instructions live in [integrations/skills.md](../integrations/skills.md).

## Login autostart service (`launchd`)

By default (`service.autostart = true`), `sessiondex service install`,
`sessiondex config --init`, or `sessiondex serve --detach` registers a user-level
`launchd` LaunchAgent at `~/Library/LaunchAgents/com.sessiondex.server.plist`
(running `sessiondex serve --log-to-file` with `RunAtLoad = true` and crash restart
via `KeepAlive.SuccessfulExit = false`).

```bash
sessiondex service install              # install & load LaunchAgent
sessiondex service status               # inspect runtime + launchd status
sessiondex service disable              # set service.autostart = false & remove plist
sessiondex service ensure               # idempotent on-demand start (used by agents when autostart is off)
```

## Verify an installation

```bash
.venv/bin/pytest
.venv/bin/sessiondex scan --full
.venv/bin/sessiondex status
.venv/bin/sessiondex agents --json
```
