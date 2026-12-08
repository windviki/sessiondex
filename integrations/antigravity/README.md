# Antigravity (`agy`) integration

This directory packages a native Antigravity plugin bundle (`plugin/`):

- `plugin.json` — native Antigravity plugin manifest
- `mcp_config.json` — stdio MCP server exposing `sessiondex mcp` tools (`search_sessions`, `list_sessions`, `get_session_messages`, `list_agents`, `list_tools`, `refresh_index`)
- `skills/search-sessions/SKILL.md` — natural-language → parameter mapping skill

## Prerequisites

Make sure the `sessiondex` CLI is on `PATH` (for example via a symlink):

```bash
ln -sf /path/to/sessiondex/.venv/bin/sessiondex ~/.local/bin/sessiondex
```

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
