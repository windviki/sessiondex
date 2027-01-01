# macOS installation and agent integration

sessiondex ships as a single native compiled Go binary for Apple Silicon
(`arm64`) and Intel (`x86_64`) Macs, with SQLite **3.55.0** and FTS5
(`contentless_delete=1`) compiled in — zero Python runtime, zero virtualenvs,
and no system SQLite compatibility workarounds.

## Install

### Option 1: npm / npx (cross-platform prebuilt native binary)

```bash
npm install -g @aixyzstudio/sessiondex
```

Installs the matching `darwin/arm64` or `darwin/x64` native Go binary via
platform `optionalDependencies` (no `postinstall` script, works offline and
with npm mirrors).

### Option 2: One-liner installer

Downloads the matching `darwin/arm64` or `darwin/amd64` archive from GitHub
Releases (automatically detecting Apple Silicon even under Rosetta), verifies
its SHA-256 checksum, installs to `~/.local/bin/sessiondex`, and strips the
macOS `com.apple.quarantine` attribute:

```bash
curl -fsSL https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.sh | bash
```

If `~/.local/bin` is not already on your `PATH`, add it to `~/.zshrc`:

```zsh
export PATH="$HOME/.local/bin:$PATH"
```

### Option 3: Homebrew Cask

```bash
brew install --cask windviki/tap/sessiondex
```

The cask installs `sessiondex` onto your Homebrew `PATH` and automatically
clears `com.apple.quarantine`.

### Option 4: GitHub Releases archive or build from source

Prebuilt `sessiondex_<version>_darwin_{arm64,amd64}.tar.gz` archives (which
also bundle `integrations/skills/` and `integrations/antigravity/plugin/`) are
available on [GitHub Releases](https://github.com/windviki/sessiondex/releases).

To build from source (requires Go 1.24+ and Xcode Command Line Tools `clang`
for CGO SQLite):

```bash
git clone https://github.com/windviki/sessiondex && cd sessiondex
make build
install -m 0755 bin/sessiondex ~/.local/bin/sessiondex
```

### First run

```bash
sessiondex version
sessiondex scan
sessiondex status
```

## Index & archive storage locations

The index defaults to `~/.cache/sessiondex/index.sqlite` (or
`$XDG_CACHE_HOME/sessiondex/index.sqlite` when `XDG_CACHE_HOME` is set).
`SESSIONDEX_CACHE_DIR` and `SESSIONDEX_INDEX` override these locations.
Because sessiondex bundles SQLite 3.55.0 with FTS5 `contentless_delete=1`
(schema v7), message updates, deletes, and `--prune` cleanly remove inverted
index postings with zero orphan postings; running `sessiondex scan --full`
rebuilds the index and runs `VACUUM` + WAL checkpointing to reclaim freed pages
on disk.

Lossless `.sdx` archives default to `~/.local/share/sessiondex/archive` (or
`$XDG_DATA_HOME/sessiondex/archive`; override via `SESSIONDEX_ARCHIVE_DIR` or
`[archive] dir` in `config.toml`). External drives such as
`/Volumes/ColdDrive/sessiondex-archive` can be added under `[archive.mounts]`
(`sessiondex archive mounts add cold_hdd /Volumes/ColdDrive/sessiondex-archive`);
unmounting the drive is offline-safe (`scan --prune` never drops its indexed
rows, and re-mounting at a new path works without rebuilding `index.sqlite`).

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
to the `sessiondex` binary (`~/.local/bin/sessiondex`, or
`/opt/homebrew/bin/sessiondex` / `/usr/local/bin/sessiondex` for Homebrew) in
MCP configs:

```json
{
  "command": "/Users/you/.local/bin/sessiondex",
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
that invokes the `sessiondex` binary directly (`sessiondex serve --log-to-file`,
with `RunAtLoad = true` and crash restart via `KeepAlive.SuccessfulExit = false`).

```bash
sessiondex service install              # install & load LaunchAgent
sessiondex service status               # inspect runtime + launchd status
sessiondex service disable              # set service.autostart = false & remove plist
sessiondex service ensure               # idempotent on-demand start (used by agents when autostart is off)
```

## Verify an installation

```bash
sessiondex version
sessiondex scan --full
sessiondex status
sessiondex agents --json
```

If you built from source, you can also run the synthetic Go test suite:

```bash
make test
```
