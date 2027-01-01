# Antigravity (`agy`) integration

This directory packages a native Antigravity plugin bundle (`plugin/`), also
included inside every GitHub Releases archive:

- `plugin.json` — native Antigravity plugin manifest
- `mcp_config.json` — stdio MCP server exposing `sessiondex mcp` tools (`ensure_service`, `search_sessions`, `list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`)
- `skills/search-sessions/SKILL.md` — natural-language → parameter mapping skill

sessiondex also indexes Antigravity's own conversations
(`~/.gemini/antigravity-cli` and `~/.gemini/antigravity`), so the tools search
`agy` sessions as `agent=antigravity` alongside the other agents; conversations
spawned by `invoke_subagent` (judges) are indexed as subagent sessions.

## Prerequisites

Install the standalone `sessiondex` binary and ensure it is on `PATH`:

- **macOS / Linux**:
  ```bash
  curl -fsSL https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.sh | bash
  # or on macOS via Homebrew:
  # brew install --cask windviki/tap/sessiondex
  sessiondex version
  ```
  If `~/.local/bin` is not on your `PATH`, add `export PATH="$HOME/.local/bin:$PATH"`
  to your shell profile (`~/.zshrc` or `~/.bashrc`).

- **Windows (PowerShell)**:
  ```powershell
  irm https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.ps1 | iex
  # or via Scoop:
  # scoop bucket add windviki https://github.com/windviki/scoop-bucket
  # scoop install sessiondex
  sessiondex version
  ```
  The installer places `sessiondex.exe` in `%LOCALAPPDATA%\sessiondex\bin` and
  adds that directory to your User `PATH`.

For direct MCP configuration (especially in GUI apps like Antigravity Desktop
that may not inherit shell `PATH`), the absolute binary path
(`~/.local/bin/sessiondex`, `/opt/homebrew/bin/sessiondex`, or
`C:/Users/you/AppData/Local/sessiondex/bin/sessiondex.exe`) is recommended. See
[docs/macos.md](../../docs/macos.md), [docs/windows.md](../../docs/windows.md),
and [integrations/mcp.md](../mcp.md) for details.

## Validate & Install

```bash
agy plugin validate integrations/antigravity/plugin --strict
agy plugin install integrations/antigravity/plugin
agy plugin list
```

To remove it later:

```bash
agy plugin uninstall sessiondex
```
