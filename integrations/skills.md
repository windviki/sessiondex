# Installing the search-sessions skill per agent

The same skill file (`integrations/skills/search-sessions/SKILL.md`) works
everywhere — it is a directory bundle with `name`/`description` frontmatter,
the convention all eight agents understand. Install it into each agent's
user-scope skill directory:

| agent | skill directory | note |
|---|---|---|
| zcode | `~/.zcode/skills/` | |
| claude (Claude Code) | `~/.claude/skills/` | |
| kimi (Kimi Code) | `~/.kimi-code/skills/` | auto-discovered user dir |
| opencode | `~/.config/opencode/skills/` | current OpenCode V2 path; `~/.agents/skills/` is also read |
| dsh (DeepSeek) | `~/.dsh/skills/` and `~/.agents/skills/` | both are scanned (ranks 400/500) |
| qoder | `~/.agents/skills/` | loads the home `.agents/skills` compatibility dir |
| Antigravity (`agy`) | `agy plugin install integrations/antigravity/plugin` (or `~/.gemini/config/skills/`) | native plugin bundles MCP + skill |
| copilot (CLI / VS Code Copilot Chat) | `~/.copilot/skills/` or `~/.agents/skills/` | workspace `.github/skills/` also works |

`~/.agents/skills/` is the cross-agent convention — zcode, OpenCode, dsh, qoder
and VS Code Copilot all read it, so one compatibility copy covers five agents.
Copilot CLI additionally has its own `~/.copilot/skills/` directory.

```bash
SRC=integrations/skills/search-sessions/SKILL.md
for d in ~/.zcode/skills ~/.claude/skills ~/.kimi-code/skills \
         ~/.config/opencode/skills ~/.dsh/skills ~/.copilot/skills ~/.agents/skills; do
  mkdir -p "$d/search-sessions" && cp "$SRC" "$d/search-sessions/SKILL.md"
done
```

On Windows PowerShell, this installs the shared compatibility copy plus the
agent-specific copies:

```powershell
$src = 'integrations\skills\search-sessions\SKILL.md'
$roots = @(
  "$HOME\.zcode\skills",
  "$HOME\.claude\skills",
  "$HOME\.kimi-code\skills",
  "$HOME\.config\opencode\skills",
  "$HOME\.dsh\skills",
  "$HOME\.copilot\skills",
  "$HOME\.agents\skills"
)
foreach ($root in $roots) {
  $target = Join-Path $root 'search-sessions'
  New-Item -ItemType Directory -Force -Path $target | Out-Null
  Copy-Item $src -Destination (Join-Path $target 'SKILL.md') -Force
}
```

**Make the CLI callable** (the skill shells out to `sessiondex …`):

```bash
ln -sf /path/to/sessiondex/.venv/bin/sessiondex ~/.local/bin/sessiondex
```

(~/.local/bin is on PATH on most systems; otherwise point the symlink at
any directory that is.)

On Windows, add the venv launcher directory in the PowerShell session used to
start the agent:

```powershell
$env:Path = "$PWD\.venv\Scripts;$env:Path"
sessiondex version
```

MCP configurations can instead use the absolute
`.venv\Scripts\sessiondex.exe` path shown in [mcp.md](mcp.md).

## What the skill gives each agent

- Trigger phrases in Chinese and English ("搜索 zcode 今天含有 ch011 的会话",
  "find the session where we fixed the login bug", "把那次对话导出成 markdown").
- A natural-language → parameter mapping table: agent aliases, date-range
  phrasing, role filtering vs `--prefer` boosting, field scoping (`--in`),
  tool-type & model filters, session/message scope, subagent include/exclude,
  cwd, ranking options.
- A standardized search → outline → export workflow:
  `sessiondex sessions … --json` → `sessiondex export <agent> <prefix> -f outline`
  → `sessiondex export <agent> <prefix> -P dialogue|compact|full [-o FILE]`
  (replacing ad-hoc dump scripts and giant `include_raw=true` payloads).
- Service pre-flight awareness: when OS login autostart is disabled
  (`service.autostart = false`) or the local service is not running yet, the
  skill instructs the agent to run `sessiondex service ensure --json` (or call
  MCP `ensure_service`) first before using HTTP/Web UI or relying on background
  indexing.
- MCP-registered agents (see [mcp.md](mcp.md)) get the same capabilities as
  structured tools (`ensure_service`, `export_session` with `output_path` writes
  directly to disk); the skill works with or without MCP registration.
