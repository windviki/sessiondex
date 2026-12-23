# Antigravity (`agy`) integration

This directory packages a native Antigravity plugin bundle (`plugin/`):

- `plugin.json` — native Antigravity plugin manifest
- `mcp_config.json` — stdio MCP server exposing `sessiondex mcp` tools (`ensure_service`, `search_sessions`, `list_sessions`, `get_session_messages`, `export_session`, `list_agents`, `list_tools`, `list_models`, `refresh_index`)
- `skills/search-sessions/SKILL.md` — natural-language → parameter mapping skill

From sessiondex 0.3.0 the index also covers Antigravity's own conversations
(`~/.gemini/antigravity-cli` and `~/.gemini/antigravity`), so the tools search
`agy` sessions as `agent=antigravity` alongside the other agents; conversations
spawned by `invoke_subagent` (judges) are indexed as subagent sessions.

## Prerequisites

Make sure the `sessiondex` CLI is on `PATH` (for example via a symlink):

```bash
ln -sf /path/to/sessiondex/.venv/bin/sessiondex ~/.local/bin/sessiondex
```

On Windows, start `agy` from a PowerShell session that contains the venv
launchers:

```powershell
$env:Path = "C:\path\to\sessiondex\.venv\Scripts;$env:Path"
sessiondex version
```

The absolute `.venv\Scripts\sessiondex.exe` path is recommended for direct MCP
configuration. See [docs/windows.md](../../docs/windows.md) for storage paths
and [integrations/mcp.md](../mcp.md) for the direct registration snippet.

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
