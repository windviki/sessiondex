# Registering sessiondex as a tool in your agents

sessiondex ships a native MCP server (`ensure_service`, `search_sessions`,
`list_sessions`, `read_session`, `list_agents`, `list_tools`, `list_models`,
`refresh_index`; `get_session_messages` and `export_session` remain callable as
hidden aliases of `read_session`) built on the official Go MCP SDK with two
transports:

- **stdio** (zero-daemon, recommended): `<SESSIONDEX> mcp`
- **Streamable HTTP** (needs `sessiondex serve`): `http://127.0.0.1:8765/mcp`

Replace `<SESSIONDEX>` below with `sessiondex` (when on `PATH`) or, better yet,
the absolute path to your `sessiondex` binary:

- **macOS**: `/Users/you/.local/bin/sessiondex` (installer default),
  `/opt/homebrew/bin/sessiondex` (Homebrew on Apple Silicon), or via npm
  (`npm install -g @aixyzstudio/sessiondex`, or `"command": "npx", "args": ["-y", "@aixyzstudio/sessiondex", "mcp"]`)
- **Linux**: `/home/you/.local/bin/sessiondex` (or global `npm install -g @aixyzstudio/sessiondex`)
- **Windows**: `C:/Users/you/AppData/Local/sessiondex/bin/sessiondex.exe`
  (`%LOCALAPPDATA%/sessiondex/bin/sessiondex.exe`,
  `C:/Users/you/scoop/shims/sessiondex.exe` for Scoop, or global `npm install -g @aixyzstudio/sessiondex`)

Using the absolute path guarantees GUI apps on macOS (which do not inherit
`~/.zshrc` `PATH`) and Windows agents can spawn `sessiondex mcp` directly;
forward slashes avoid JSON backslash escaping on Windows. See
[docs/macos.md](../docs/macos.md) and [docs/windows.md](../docs/windows.md) for
platform installation and discovery paths.

The generic skill at `integrations/skills/search-sessions/SKILL.md` works for
any agent that can run shell commands — install it if MCP is unavailable.

---

## Claude Code

```bash
claude mcp add sessiondex -- <SESSIONDEX> mcp
```

or in a project `.mcp.json` / `~/.claude.json`:

```json
{
  "mcpServers": {
    "sessiondex": {
      "type": "stdio",
      "command": "<SESSIONDEX>",
      "args": ["mcp"]
    }
  }
}
```

## ZCode

`~/.zcode/cli/config.json`:

```json
{
  "mcp": {
    "servers": {
      "sessiondex": {
        "type": "stdio",
        "command": "<SESSIONDEX>",
        "args": ["mcp"]
      }
    }
  }
}
```

## OpenCode

OpenCode V2 uses `~/.config/opencode/opencode.jsonc` on Windows, macOS and
Linux, with server names under `mcp.servers`:

```jsonc
{
  "mcp": {
    "servers": {
      "sessiondex": {
        "type": "local",
        "command": ["<SESSIONDEX>", "mcp"]
      }
    }
  }
}
```

Or run `opencode mcp add sessiondex --global -- <SESSIONDEX> mcp`.

## Qoder

```bash
qoder mcp add sessiondex -- <SESSIONDEX> mcp
```

(or the same `.mcp.json` snippet as Claude Code in the project root)

## Kimi Code

`~/.kimi-code/mcp.json` (v2 engine; the legacy `[mcp_servers]` table in
`config.toml` is ignored):

```json
{
  "mcpServers": {
    "sessiondex": {
      "command": "<SESSIONDEX>",
      "args": ["mcp"]
    }
  }
}
```

Validate afterwards with `kimi doctor`.

## dsh (DeepSeek CLI)

dsh has no MCP-server config today — use the skill integration instead:
install `integrations/skills/search-sessions/SKILL.md` into
`~/.dsh/skills/` and/or `~/.agents/skills/` (both are scanned). See
[skills.md](skills.md) for the full per-agent install matrix.

## VS Code Copilot

VS Code's user-level MCP config is `%APPDATA%\Code\User\mcp.json` on Windows,
`~/Library/Application Support/Code/User/mcp.json` on macOS, and
`~/.config/Code/User/mcp.json` on Linux, under the top-level `"servers"` key:

```json
{
  "servers": {
    "sessiondex": {
      "type": "stdio",
      "command": "<SESSIONDEX>",
      "args": ["mcp"]
    }
  },
  "inputs": []
}
```

The Copilot agent host / CLI reads `~/.copilot/mcp-config.json` on Windows,
macOS and Linux (top-level `"mcpServers"`; `COPILOT_HOME` changes the root):

```json
{
  "mcpServers": {
    "sessiondex": {
      "type": "local",
      "command": "<SESSIONDEX>",
      "args": ["mcp"],
      "tools": ["*"]
    }
  }
}
```

Or run `copilot mcp add sessiondex -- <SESSIONDEX> mcp`.

Copilot loads agent skills from `~/.copilot/skills/`, `~/.agents/skills/` (and
workspace `.github/skills/`); install
`integrations/skills/search-sessions/SKILL.md` there for natural-language
search/export without MCP. sessiondex indexes
VS Code Copilot Chat sessions (`workspaceStorage/*/chatSessions/*.jsonl` patch
streams and `*.json` snapshots) and Copilot session-state event logs under
`agent=copilot`.

## Antigravity (`agy`)

Antigravity supports native plugins that bundle both the stdio MCP server and
the `search-sessions` skill (see [antigravity/README.md](antigravity/README.md)).
sessiondex also indexes Antigravity's own conversations, so the tools cover
`agy` sessions too (`agent=antigravity`; its `judge` subagents come up under
`subagent=true`):

```bash
agy plugin install integrations/antigravity/plugin
```

Or add the stdio server directly to `~/.gemini/config/mcp_config.json`:

```json
{
  "mcpServers": {
    "sessiondex": {
      "command": "<SESSIONDEX>",
      "args": ["mcp"]
    }
  }
}
```

## HTTP mode, autostart & local Web UI (optional, all agents)

```bash
sessiondex service ensure   # idempotent: start background service if stopped (useful when autostart is off)
sessiondex web              # 127.0.0.1:8765: Web UI + REST API + /mcp endpoint
sessiondex serve --detach   # run in the background (`sessiondex stop` to stop)
sessiondex serve --no-web   # REST + /mcp only (or `sessiondex config web.enabled false` / SESSIONDEX_WEB=0)
curl "http://127.0.0.1:8765/api/search?q=ch011&agent=zcode&date_from=today"
```

Login autostart is enabled by default (`service.autostart = true`) and can be turned off
via `sessiondex config service.autostart false` or `sessiondex service disable`. When
autostart is off, agents can call the MCP `ensure_service` tool or run
`sessiondex service ensure` before relying on HTTP endpoints, the Web UI, or periodic
background indexing. The search/read tools do not need the service: they read the
index directly, report its age with every result, and rescan it themselves
(`refresh_index`, or automatically for an unknown session id).

Set `SESSIONDEX_TOKEN` (or `[server] token` in `config.toml`) to require
`Authorization: Bearer <token>`.
