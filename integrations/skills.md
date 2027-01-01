# Installing the search-sessions skill per agent

The same skill file (`integrations/skills/search-sessions/SKILL.md`, also
bundled inside every GitHub Releases archive) works everywhere — it is a
directory bundle with `name`/`description` frontmatter, the convention all eight
agents understand. Install it into each agent's user-scope skill directory:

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

- **macOS / Linux**: The one-liner installer places the standalone binary at
  `~/.local/bin/sessiondex` (Homebrew installs to your Homebrew `bin` directory).
  If `~/.local/bin` is not on your `PATH`, add it to `~/.zshrc` or `~/.bashrc`:
  ```bash
  export PATH="$HOME/.local/bin:$PATH"
  sessiondex version
  ```
- **Windows**: The PowerShell installer (`scripts/install.ps1`) places
  `sessiondex.exe` at `%LOCALAPPDATA%\sessiondex\bin\sessiondex.exe` and adds
  that directory to your User `PATH` automatically (Scoop installs a `sessiondex`
  shim onto `PATH`). Open a new shell if needed and verify:
  ```powershell
  sessiondex version
  ```

MCP configurations can use `sessiondex` when on `PATH` or the absolute binary
path (`~/.local/bin/sessiondex` or `%LOCALAPPDATA%/sessiondex/bin/sessiondex.exe`)
as shown in [mcp.md](mcp.md). See [docs/macos.md](../docs/macos.md) and
[docs/windows.md](../docs/windows.md) for full installation options.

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
- No pre-flight: the search/read commands work on the index directly and
  say when it is stale (index age + hint on a zero result), so the skill only
  reaches for `sessiondex service ensure` / MCP `ensure_service` for the Web UI,
  the HTTP API, or background indexing.
- MCP-registered agents (see [mcp.md](mcp.md)) get the same capabilities as
  structured tools (`search_sessions` → `read_session`, which also accepts
  `output_path` to write directly to disk); the skill works with or without MCP
  registration.
