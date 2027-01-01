package provider

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const appName = "sessiondex"

var providerEnvNames = map[string]string{
	"claude":      "SESSIONDEX_CLAUDE_DIR",
	"zcode":       "SESSIONDEX_ZCODE_DB",
	"kimi":        "SESSIONDEX_KIMI_DIR",
	"dsh":         "SESSIONDEX_DSH_DIR",
	"qoder":       "SESSIONDEX_QODER_DIR",
	"opencode":    "SESSIONDEX_OPENCODE_DB",
	"antigravity": "SESSIONDEX_ANTIGRAVITY_DIR",
	"copilot":     "SESSIONDEX_COPILOT_DIR",
}

var providerNativeEnv = map[string]string{
	"claude":   "CLAUDE_CONFIG_DIR",
	"opencode": "OPENCODE_DB",
	"copilot":  "COPILOT_HOME",
}

// Options decouples internal/provider from internal/config and internal/index.
// Callers (such as Wave 3 config/scanner/reader or tests) populate explicit
// overrides or rely on platform-aware defaults matching Python config.py.
type Options struct {
	HomeDir   string
	CacheDir  string
	Platform  string                      // "linux", "darwin", "windows"/"win32"; defaults to runtime.GOOS
	EnvLookup func(string) (string, bool) // defaults to os.LookupEnv

	// Optional per-agent root/database path overrides.
	ClaudeDir      string
	ZCodeDB        string
	KimiDir        string
	DSHDir         string
	QoderDir       string
	OpenCodeDB     string
	AntigravityDir string
	CopilotDir     string
}

func (o Options) lookupEnv(key string) (string, bool) {
	if o.EnvLookup != nil {
		return o.EnvLookup(key)
	}
	return os.LookupEnv(key)
}

func (o Options) envString(key string) string {
	v, ok := o.lookupEnv(key)
	if !ok {
		return ""
	}
	return v
}

func (o Options) isIsolated() bool {
	return o.envString("SESSIONDEX_FAKE_HOME") != ""
}

func (o Options) effectivePlatform() string {
	if o.Platform != "" {
		return strings.ToLower(o.Platform)
	}
	return runtime.GOOS
}

func (o Options) isWindows() bool {
	p := o.effectivePlatform()
	return p == "windows" || strings.HasPrefix(p, "win")
}

// EffectiveHome resolves the home directory, honoring Options.HomeDir,
// SESSIONDEX_FAKE_HOME, and os.UserHomeDir in that order.
func (o Options) EffectiveHome() string {
	if o.HomeDir != "" {
		return expandTilde(o.HomeDir, "")
	}
	if fake := o.envString("SESSIONDEX_FAKE_HOME"); fake != "" {
		return expandTilde(fake, "")
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func (o Options) expandPath(raw string) string {
	return expandTilde(raw, o.EffectiveHome())
}

func expandTilde(raw, home string) string {
	if raw == "" {
		return ""
	}
	if raw == "~" {
		if home != "" {
			return home
		}
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return raw
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if home == "" {
			if h, err := os.UserHomeDir(); err == nil {
				home = h
			}
		}
		if home != "" {
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}

func (o Options) explicitOverride(agent string) string {
	switch agent {
	case "claude":
		return o.ClaudeDir
	case "zcode":
		return o.ZCodeDB
	case "kimi":
		return o.KimiDir
	case "dsh":
		return o.DSHDir
	case "qoder":
		return o.QoderDir
	case "opencode":
		return o.OpenCodeDB
	case "antigravity":
		return o.AntigravityDir
	case "copilot":
		return o.CopilotDir
	default:
		return ""
	}
}

// DefaultCacheDir resolves the platform-appropriate sessiondex cache directory,
// matching src/sessiondex/config.py:_default_cache_dir.
func DefaultCacheDir(opts Options) string {
	if opts.CacheDir != "" {
		return opts.expandPath(opts.CacheDir)
	}
	home := opts.EffectiveHome()
	isolated := opts.isIsolated()
	var base string
	if opts.isWindows() {
		if !isolated {
			if v := opts.envString("LOCALAPPDATA"); v != "" {
				base = opts.expandPath(v)
			}
		}
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
	} else {
		if !isolated {
			if v := opts.envString("XDG_CACHE_HOME"); v != "" {
				base = opts.expandPath(v)
			}
		}
		if base == "" {
			base = filepath.Join(home, ".cache")
		}
	}
	return filepath.Join(base, appName)
}

func baseProviderPaths(opts Options) map[string]string {
	home := opts.EffectiveHome()
	isolated := opts.isIsolated()
	override := opts.envString("SESSIONDEX_PROVIDERS_DIR")

	if override != "" {
		root := opts.expandPath(override)
		return map[string]string{
			"claude":      filepath.Join(root, "claude"),
			"zcode":       filepath.Join(root, "zcode", "db.sqlite"),
			"kimi":        filepath.Join(root, "kimi"),
			"dsh":         filepath.Join(root, "dsh"),
			"qoder":       filepath.Join(root, "qoder"),
			"opencode":    filepath.Join(root, "opencode", "opencode.db"),
			"antigravity": filepath.Join(root, "antigravity"),
			"copilot":     filepath.Join(root, "copilot"),
		}
	}

	var xdgData string
	if !isolated {
		xdgData = opts.envString("XDG_DATA_HOME")
	}
	opencodeBase := filepath.Join(home, ".local", "share")
	if xdgData != "" {
		opencodeBase = opts.expandPath(xdgData)
	}

	return map[string]string{
		"claude":      filepath.Join(home, ".claude"),
		"zcode":       filepath.Join(home, ".zcode", "cli", "db", "db.sqlite"),
		"kimi":        filepath.Join(home, ".kimi-code"),
		"dsh":         filepath.Join(home, ".dsh"),
		"qoder":       filepath.Join(home, ".qoder-cn"),
		"opencode":    filepath.Join(opencodeBase, "opencode", "opencode.db"),
		"antigravity": filepath.Join(home, ".gemini", "antigravity-cli"),
		"copilot":     filepath.Join(home, ".copilot"),
	}
}

// envDefaultProviderPaths computes default provider paths ignoring struct-level
// explicit overrides (used to detect whether an agent is running on its default
// root for secondary store discovery such as VS Code or Antigravity Desktop).
func envDefaultProviderPaths(opts Options) map[string]string {
	isolated := opts.isIsolated()
	override := opts.envString("SESSIONDEX_PROVIDERS_DIR")
	paths := baseProviderPaths(opts)
	resolved := make(map[string]string, len(paths))
	for agent, p := range paths {
		if envKey, ok := providerEnvNames[agent]; ok {
			if envVal := opts.envString(envKey); envVal != "" {
				resolved[agent] = opts.expandPath(envVal)
				continue
			}
		}
		if natKey, ok := providerNativeEnv[agent]; ok && override == "" && !isolated {
			if natVal := opts.envString(natKey); natVal != "" {
				resolved[agent] = opts.expandPath(natVal)
				continue
			}
		}
		resolved[agent] = p
	}
	return resolved
}

// DefaultProviderPaths resolves the storage path for every supported agent,
// matching src/sessiondex/config.py:default_provider_paths plus explicit
// overrides supplied on Options.
func DefaultProviderPaths(opts Options) map[string]string {
	resolved := envDefaultProviderPaths(opts)
	for agent := range resolved {
		if ov := strings.TrimSpace(opts.explicitOverride(agent)); ov != "" {
			resolved[agent] = opts.expandPath(ov)
		}
	}
	return resolved
}

func resolveBestEffort(p string) string {
	c := filepath.Clean(p)
	if abs, err := filepath.Abs(c); err == nil {
		c = abs
	}
	if eval, err := filepath.EvalSymlinks(c); err == nil {
		return eval
	}
	// Resolve symlinks on the nearest existing ancestor (handles macOS /var -> /private/var
	// even when the leaf directory like ~/.copilot does not yet exist).
	var tail []string
	cur := c
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, eval)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
	return c
}

func sameResolvedPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return resolveBestEffort(a) == resolveBestEffort(b)
}
