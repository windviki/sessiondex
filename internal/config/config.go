package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/windviki/sessiondex/internal/model"
)

const (
	// SentinelFilename is the archive root marker file (.sessiondex-archive.json).
	SentinelFilename = ".sessiondex-archive.json"
)

var (
	mountCleanRe        = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	safeIDDisallowedRe  = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	windowsReservedName = map[string]bool{
		"CON": true, "PRN": true, "AUX": true, "NUL": true,
		"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
		"COM6": true, "COM7": true, "COM8": true, "COM9": true,
		"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
		"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	}
)

// CLIOverrides supplies highest-precedence flag overrides on top of env and config.toml.
type CLIOverrides struct {
	Host                           *string
	Port                           *int
	Token                          *string
	ScanInterval                   *int
	WebEnabled                     *bool
	Autostart                      *bool
	CacheMissThreshold             *int
	CacheDir                       *string
	IndexPath                      *string
	ArchiveDir                     *string
	ArchiveCompressionLevel        *int
	ArchiveFrameTargetKB           *int
	ArchiveIncludeAntigravityDB    *bool
	ArchiveIncludeOpenCodeEvents   *bool
	ArchiveIncludeKimiServerEvents *bool
	ArchiveIndexToolOutputCap      *int
	ArchiveStoreExcerptCap         *int
	Providers                      map[string]string
}

// LoadOptions controls config loading with injectable platform, home, and CLI overrides.
type LoadOptions struct {
	ConfigPath string
	Platform   string // "", "linux", "darwin", "win32", "windows"
	Home       string // defaults to HomeDir()
	Overrides  *CLIOverrides
}

// DefaultConfigOptions configures starter config.toml generation.
type DefaultConfigOptions struct {
	WebEnabled   *bool
	Autostart    *bool
	Host         string
	Port         int
	ScanInterval *int
	Overwrite    bool
}

// Config holds the fully resolved runtime configuration for sessiondex.
type Config struct {
	IndexPath                      string            `json:"index_path"`
	CacheDir                       string            `json:"cache_dir"`
	Host                           string            `json:"host"`
	Port                           int               `json:"port"`
	Token                          string            `json:"token,omitempty"`
	ScanInterval                   int               `json:"scan_interval"`
	Providers                      map[string]string `json:"providers"`
	WebEnabled                     bool              `json:"web_enabled"`
	ConfigPath                     string            `json:"config_path,omitempty"`
	CacheMissThreshold             int               `json:"cache_miss_threshold"`
	Autostart                      bool              `json:"autostart"`
	ArchiveDir                     string            `json:"archive_dir,omitempty"`
	ArchiveMounts                  map[string]string `json:"archive_mounts"`
	ArchiveCompressionLevel        int               `json:"archive_compression_level"`
	ArchiveFrameTargetKB           int               `json:"archive_frame_target_kb"`
	ArchiveIncludeAntigravityDB    bool              `json:"archive_include_antigravity_db"`
	ArchiveIncludeOpenCodeEvents   bool              `json:"archive_include_opencode_events"`
	ArchiveIncludeKimiServerEvents bool              `json:"archive_include_kimi_server_events"`
	ArchiveIndexToolOutputCap      int               `json:"archive_index_tool_output_cap"`
	ArchiveStoreExcerptCap         int               `json:"archive_store_excerpt_cap"`

	// Convenience named copies of the 8 agent paths (kept synced by Load).
	ClaudeDir      string `json:"-"`
	ZCodeDB        string `json:"-"`
	KimiDir        string `json:"-"`
	DSHDir         string `json:"-"`
	QoderDir       string `json:"-"`
	OpenCodeDB     string `json:"-"`
	AntigravityDir string `json:"-"`
	CopilotDir     string `json:"-"`
}

// Clone returns a shallow copy of Config with cloned maps so callers can safely
// override fields (e.g. host/port/web) without mutating the original.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	if c.Providers != nil {
		cp.Providers = make(map[string]string, len(c.Providers))
		for k, v := range c.Providers {
			cp.Providers[k] = v
		}
	}
	if c.ArchiveMounts != nil {
		cp.ArchiveMounts = make(map[string]string, len(c.ArchiveMounts))
		for k, v := range c.ArchiveMounts {
			cp.ArchiveMounts[k] = v
		}
	}
	return &cp
}

func (c *Config) syncProviderFields() {
	if c.Providers == nil {
		c.Providers = make(map[string]string)
	}
	c.ClaudeDir = c.Providers["claude"]
	c.ZCodeDB = c.Providers["zcode"]
	c.KimiDir = c.Providers["kimi"]
	c.DSHDir = c.Providers["dsh"]
	c.QoderDir = c.Providers["qoder"]
	c.OpenCodeDB = c.Providers["opencode"]
	c.AntigravityDir = c.Providers["antigravity"]
	c.CopilotDir = c.Providers["copilot"]
}

// ProviderPath returns the configured storage path for agent, or "" if unknown.
func (c *Config) ProviderPath(agent string) string {
	if c == nil {
		return ""
	}
	if v, ok := c.Providers[agent]; ok && v != "" {
		return v
	}
	switch agent {
	case "claude":
		return c.ClaudeDir
	case "zcode":
		return c.ZCodeDB
	case "kimi":
		return c.KimiDir
	case "dsh":
		return c.DSHDir
	case "qoder":
		return c.QoderDir
	case "opencode":
		return c.OpenCodeDB
	case "antigravity":
		return c.AntigravityDir
	case "copilot":
		return c.CopilotDir
	default:
		return ""
	}
}

// IsRemoteBind reports whether Host binds beyond loopback addresses.
func (c *Config) IsRemoteBind() bool {
	if c == nil {
		return false
	}
	h := strings.TrimSpace(strings.ToLower(c.Host))
	switch h {
	case "", "127.0.0.1", "localhost", "::1", "[::1]":
		return false
	default:
		return true
	}
}

// EffectiveArchiveDir returns the primary archive root directory (explicit, env, or platform default).
func (c *Config) EffectiveArchiveDir() string {
	if c != nil && strings.TrimSpace(c.ArchiveDir) != "" {
		return ExpandPath(strings.TrimSpace(c.ArchiveDir))
	}
	if envDir := strings.TrimSpace(os.Getenv("SESSIONDEX_ARCHIVE_DIR")); envDir != "" {
		return ExpandPath(envDir)
	}
	return DefaultArchiveDir(HomeDir(), "")
}

// AllArchiveRoots returns all configured archive root paths, deduplicated by resolved path.
func (c *Config) AllArchiveRoots() []string {
	var candidates []string
	if c != nil && strings.TrimSpace(c.ArchiveDir) != "" {
		candidates = append(candidates, ExpandPath(strings.TrimSpace(c.ArchiveDir)))
	} else if envDir := strings.TrimSpace(os.Getenv("SESSIONDEX_ARCHIVE_DIR")); envDir != "" {
		candidates = append(candidates, ExpandPath(envDir))
	}
	if c != nil && len(c.ArchiveMounts) > 0 {
		names := make([]string, 0, len(c.ArchiveMounts))
		for k := range c.ArchiveMounts {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			if p := strings.TrimSpace(c.ArchiveMounts[k]); p != "" {
				candidates = append(candidates, ExpandPath(p))
			}
		}
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		norm := resolvePathLoose(p)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, p)
	}
	return out
}

// ResolvedArchiveMounts probes the primary archive directory and all configured
// extra mounts, deduplicating by resolved path and (for online mounts) by mount_id.
func (c *Config) ResolvedArchiveMounts() []model.ArchiveMount {
	seenPaths := make(map[string]bool)
	seenOnlineIDs := make(map[string]bool)
	out := make([]model.ArchiveMount, 0)

	primaryPath := ""
	if c != nil && strings.TrimSpace(c.ArchiveDir) != "" {
		primaryPath = ExpandPath(strings.TrimSpace(c.ArchiveDir))
	} else if envDir := strings.TrimSpace(os.Getenv("SESSIONDEX_ARCHIVE_DIR")); envDir != "" {
		primaryPath = ExpandPath(envDir)
	}

	if primaryPath != "" {
		normP := resolvePathLoose(primaryPath)
		seenPaths[normP] = true
		m := ProbeMount(primaryPath, "primary", "", false, true)
		if m.Online {
			seenOnlineIDs[m.MountID] = true
		}
		out = append(out, m)
	}

	if c != nil && len(c.ArchiveMounts) > 0 {
		names := make([]string, 0, len(c.ArchiveMounts))
		for k := range c.ArchiveMounts {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			rawPath := strings.TrimSpace(c.ArchiveMounts[name])
			if rawPath == "" {
				continue
			}
			mountPath := ExpandPath(rawPath)
			normP := resolvePathLoose(mountPath)
			if seenPaths[normP] {
				continue
			}
			m := ProbeMount(mountPath, name, "", true, false)
			if m.Online && seenOnlineIDs[m.MountID] {
				seenPaths[normP] = true
				continue
			}
			seenPaths[normP] = true
			if m.Online {
				seenOnlineIDs[m.MountID] = true
			}
			out = append(out, m)
		}
	}

	return out
}

// ProbeMount inspects rootPath without creating directories. If rootPath exists
// and contains a valid .sessiondex-archive.json sentinel with a mount_id, the
// returned ArchiveMount has Online=true; otherwise Online=false.
func ProbeMount(rootPath, fallbackID, label string, removable, primary bool) model.ArchiveMount {
	expanded := ExpandPath(rootPath)
	info, err := os.Stat(expanded)
	if err == nil && info.IsDir() {
		sentinelPath := filepath.Join(expanded, SentinelFilename)
		if raw, err := os.ReadFile(sentinelPath); err == nil {
			var doc struct {
				MountID   string `json:"mount_id"`
				Label     string `json:"label"`
				Removable bool   `json:"removable"`
			}
			if json.Unmarshal(raw, &doc) == nil && doc.MountID != "" {
				effLabel := label
				if effLabel == "" {
					effLabel = doc.Label
				}
				if effLabel == "" {
					effLabel = doc.MountID
				}
				return model.ArchiveMount{
					MountID:   doc.MountID,
					Label:     effLabel,
					RootPath:  expanded,
					Removable: removable || doc.Removable,
					Online:    true,
					Primary:   primary,
				}
			}
		}
	}

	baseName := pathBaseName(expanded)
	effID := fallbackID
	if effID == "" {
		seed := label
		if seed == "" {
			seed = baseName
		}
		if seed == "" {
			seed = "offline"
		}
		effID = sanitizeID(seed, 32)
	}
	effLabel := label
	if effLabel == "" {
		effLabel = fallbackID
	}
	if effLabel == "" {
		effLabel = baseName
	}
	if effLabel == "" {
		effLabel = effID
	}
	return model.ArchiveMount{
		MountID:   effID,
		Label:     effLabel,
		RootPath:  expanded,
		Removable: removable,
		Online:    false,
		Primary:   primary,
	}
}

func sanitizeID(rawID string, maxLen int) string {
	effMax := maxLen
	if effMax < 4 {
		effMax = 4
	}
	rawStr := norm.NFC.String(rawID)
	cleaned := safeIDDisallowedRe.ReplaceAllString(rawStr, "_")
	cleaned = strings.Trim(cleaned, "._")
	if cleaned == "" {
		if rawStr != "" {
			sum := sha256.Sum256([]byte(rawStr))
			cleaned = "s_" + hex.EncodeToString(sum[:])[:8]
		} else {
			cleaned = "session"
		}
	}
	if len(cleaned) > effMax {
		cleaned = strings.TrimRight(cleaned[:effMax], ".")
		if cleaned == "" {
			cleaned = "session"[:min(len("session"), effMax)]
		}
	}
	stem := cleaned
	if idx := strings.IndexByte(cleaned, '.'); idx >= 0 {
		stem = cleaned[:idx]
	}
	if windowsReservedName[strings.ToUpper(stem)] {
		cleaned = "s_" + cleaned
		if len(cleaned) > effMax {
			cleaned = strings.TrimRight(cleaned[:effMax], ".")
		}
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "session"[:min(len("session"), effMax)]
	}
	return cleaned
}

// resolvePathLoose approximates Python Path.resolve(strict=False):
// converts to absolute path and resolves symlinks for the deepest existing prefix.
func resolvePathLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return eval
	}
	// Walk upward until we find an existing ancestor to resolve symlinks on.
	var suffix []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{eval}, suffix...)
			return filepath.Join(parts...)
		}
	}
}

func isWindowsPlatform(platform string) bool {
	p := platform
	if p == "" {
		p = runtime.GOOS
	}
	return strings.HasPrefix(strings.ToLower(p), "win")
}

func isDarwinPlatform(platform string) bool {
	p := platform
	if p == "" {
		p = runtime.GOOS
	}
	return strings.ToLower(p) == "darwin"
}

func isIsolated() bool {
	return os.Getenv("SESSIONDEX_FAKE_HOME") != ""
}

// HomeDir returns SESSIONDEX_FAKE_HOME when set, otherwise the OS user home directory.
func HomeDir() string {
	if fake := os.Getenv("SESSIONDEX_FAKE_HOME"); fake != "" {
		return expandWithUserHome(fake)
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

func expandWithUserHome(raw string) string {
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		h, err := os.UserHomeDir()
		if err != nil {
			return raw
		}
		if len(raw) <= 2 {
			return h
		}
		return filepath.Join(h, raw[2:])
	}
	return raw
}

// ExpandPath expands leading "~", "~/", or "~\" against HomeDir().
func ExpandPath(raw string) string {
	return ExpandPathWithHome(raw, HomeDir())
}

// ExpandPathWithHome expands leading "~", "~/", or "~\" against home.
func ExpandPathWithHome(raw, home string) string {
	if raw == "~" {
		return home
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if len(raw) <= 2 {
			return home
		}
		return filepath.Join(home, raw[2:])
	}
	return raw
}

// DefaultConfigDir returns the platform default configuration directory.
// Injectable home and platform enable deterministic cross-platform testing.
func DefaultConfigDir(home, platform string) string {
	if home == "" {
		home = HomeDir()
	}
	isolated := isIsolated()
	var base string
	if isWindowsPlatform(platform) {
		if !isolated {
			if cfg := os.Getenv("APPDATA"); cfg != "" {
				base = ExpandPathWithHome(cfg, home)
			}
		}
		if base == "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
	} else {
		if !isolated {
			if cfg := os.Getenv("XDG_CONFIG_HOME"); cfg != "" {
				base = ExpandPathWithHome(cfg, home)
			}
		}
		if base == "" {
			base = filepath.Join(home, ".config")
		}
	}
	return filepath.Join(base, AppName)
}

// DefaultCacheDir returns the platform default cache directory.
func DefaultCacheDir(home, platform string) string {
	if home == "" {
		home = HomeDir()
	}
	isolated := isIsolated()
	var base string
	if isWindowsPlatform(platform) {
		if !isolated {
			if cfg := os.Getenv("LOCALAPPDATA"); cfg != "" {
				base = ExpandPathWithHome(cfg, home)
			}
		}
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
	} else {
		if !isolated {
			if cfg := os.Getenv("XDG_CACHE_HOME"); cfg != "" {
				base = ExpandPathWithHome(cfg, home)
			}
		}
		if base == "" {
			base = filepath.Join(home, ".cache")
		}
	}
	return filepath.Join(base, AppName)
}

// DefaultArchiveDir returns the platform default primary archive root directory.
func DefaultArchiveDir(home, platform string) string {
	if home == "" {
		home = HomeDir()
	}
	isolated := isIsolated()
	var base string
	if isWindowsPlatform(platform) {
		if !isolated {
			if cfg := os.Getenv("LOCALAPPDATA"); cfg != "" {
				base = ExpandPathWithHome(cfg, home)
			}
		}
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
	} else {
		if !isolated {
			if cfg := os.Getenv("XDG_DATA_HOME"); cfg != "" {
				base = ExpandPathWithHome(cfg, home)
			}
		}
		if base == "" {
			base = filepath.Join(home, ".local", "share")
		}
	}
	return filepath.Join(base, AppName, "archive")
}

// DefaultConfigPath returns the target config.toml path (honoring SESSIONDEX_CONFIG).
func DefaultConfigPath() string {
	return DefaultConfigPathFor(HomeDir(), "")
}

// DefaultConfigPathFor returns the target config.toml path for an injectable home & platform.
func DefaultConfigPathFor(home, platform string) string {
	if explicit := os.Getenv("SESSIONDEX_CONFIG"); explicit != "" {
		return ExpandPathWithHome(explicit, home)
	}
	return filepath.Join(DefaultConfigDir(home, platform), "config.toml")
}

// ResolveConfigPath returns configPath (expanded) if non-empty, or DefaultConfigPath().
func ResolveConfigPath(configPath string) string {
	return ResolveConfigPathFor(configPath, HomeDir(), "")
}

// ResolveConfigPathFor resolves configPath against injectable home & platform.
func ResolveConfigPathFor(configPath, home, platform string) string {
	if strings.TrimSpace(configPath) != "" {
		return ExpandPathWithHome(strings.TrimSpace(configPath), home)
	}
	return DefaultConfigPathFor(home, platform)
}

// VSCodeUserDirs returns candidate VS Code User configuration directories across
// Linux, macOS, Windows, and VSCODE_PORTABLE installations (respecting
// SESSIONDEX_FAKE_HOME isolation).
func VSCodeUserDirs(home string) []string {
	if home == "" {
		home = HomeDir()
	}
	isolated := isIsolated()
	editions := []string{"Code", "Code - Insiders", "Code - Exploration", "VSCodium", "Cursor"}
	var bases []string
	seen := make(map[string]bool)
	addDir := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			bases = append(bases, clean)
		}
	}

	if !isolated {
		if portable := os.Getenv("VSCODE_PORTABLE"); portable != "" {
			addDir(filepath.Join(ExpandPathWithHome(portable, home), "user-data", "User"))
		}
	}

	// Windows APPDATA or ~/AppData/Roaming
	var appdata string
	if !isolated {
		if v := os.Getenv("APPDATA"); v != "" {
			appdata = ExpandPathWithHome(v, home)
		}
	}
	if appdata == "" {
		appdata = filepath.Join(home, "AppData", "Roaming")
	}
	for _, ed := range editions {
		addDir(filepath.Join(appdata, ed, "User"))
	}

	// macOS ~/Library/Application Support
	macSupport := filepath.Join(home, "Library", "Application Support")
	for _, ed := range editions {
		addDir(filepath.Join(macSupport, ed, "User"))
	}

	// Linux XDG_CONFIG_HOME or ~/.config
	var xdgCfg string
	if !isolated {
		if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
			xdgCfg = ExpandPathWithHome(v, home)
		}
	}
	if xdgCfg == "" {
		xdgCfg = filepath.Join(home, ".config")
	}
	for _, ed := range editions {
		addDir(filepath.Join(xdgCfg, ed, "User"))
	}

	return bases
}

func baseProviderPaths(home string) map[string]string {
	if home == "" {
		home = HomeDir()
	}
	isolated := isIsolated()
	override := os.Getenv("SESSIONDEX_PROVIDERS_DIR")
	if override != "" {
		root := ExpandPathWithHome(override, home)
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
	var opencodeBase string
	if !isolated {
		if xdgData := os.Getenv("XDG_DATA_HOME"); xdgData != "" {
			opencodeBase = ExpandPathWithHome(xdgData, home)
		}
	}
	if opencodeBase == "" {
		opencodeBase = filepath.Join(home, ".local", "share")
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

// DefaultProviderPaths returns resolved session-storage locations for all 8 agents.
func DefaultProviderPaths(configProviders map[string]string) map[string]string {
	return DefaultProviderPathsFor(HomeDir(), configProviders)
}

// DefaultProviderPathsFor resolves provider storage paths for an injectable home directory.
func DefaultProviderPathsFor(home string, configProviders map[string]string) map[string]string {
	if home == "" {
		home = HomeDir()
	}
	isolated := isIsolated()
	override := os.Getenv("SESSIONDEX_PROVIDERS_DIR")
	base := baseProviderPaths(home)
	resolved := make(map[string]string, len(base))

	for _, agent := range model.Agents {
		if envVal := os.Getenv(ProviderEnvNames[agent]); envVal != "" {
			resolved[agent] = ExpandPathWithHome(envVal, home)
			continue
		}
		if configProviders != nil && override == "" {
			if cfgVal := strings.TrimSpace(configProviders[agent]); cfgVal != "" {
				resolved[agent] = ExpandPathWithHome(cfgVal, home)
				continue
			}
		}
		if natEnv, ok := ProviderNativeEnv[agent]; ok && override == "" && !isolated {
			if nat := os.Getenv(natEnv); nat != "" {
				resolved[agent] = ExpandPathWithHome(nat, home)
				continue
			}
		}
		resolved[agent] = base[agent]
	}
	return resolved
}

func envOrDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func readConfigFile(path string) (map[string]any, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, false, nil
		}
		return nil, false, fmt.Errorf("failed to stat config file %s: %w", path, err)
	}
	if info.IsDir() {
		return map[string]any{}, false, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read config file %s: %w", path, err)
	}
	// Strip UTF-8 BOM (matching Python utf-8-sig).
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		raw = raw[3:]
	}
	parsed := make(map[string]any)
	if err := toml.Unmarshal(raw, &parsed); err != nil {
		return nil, true, fmt.Errorf("failed to parse config file %s: %w", path, err)
	}
	return parsed, true, nil
}

func subMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	if sub, ok := m[key].(map[string]any); ok {
		return sub
	}
	return map[string]any{}
}

func asNonEmptyString(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func asStrictInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case int32:
		return int(n), true
	default:
		return 0, false
	}
}

func extractAutostartRaw(serviceSec, serverSec, fileCfg map[string]any) (any, bool) {
	if v, ok := serviceSec["autostart"]; ok {
		return v, true
	}
	if v, ok := serverSec["autostart"]; ok {
		return v, true
	}
	if autoSec := subMap(fileCfg, "autostart"); len(autoSec) > 0 {
		if v, ok := autoSec["enabled"]; ok {
			return v, true
		}
	}
	return nil, false
}

func pathBaseName(p string) string {
	// Handle both POSIX '/' and Windows '\' separators regardless of host OS.
	trimmed := strings.TrimRight(p, `/\`)
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	if idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func uniqueMountName(base string, existing map[string]string) string {
	cleaned := strings.Trim(mountCleanRe.ReplaceAllString(base, "_"), "_")
	if cleaned == "" {
		cleaned = "mount"
	}
	if _, exists := existing[cleaned]; !exists {
		return cleaned
	}
	for idx := 2; ; idx++ {
		cand := fmt.Sprintf("%s_%d", cleaned, idx)
		if _, exists := existing[cand]; !exists {
			return cand
		}
	}
}

// splitPOSIXColons splits chunk on ':' while preserving Windows drive prefixes
// (e.g. "C:/Backups" or "win=D:\Cold").
func splitPOSIXColons(chunk string) []string {
	var parts []string
	start := 0
	for idx := 0; idx < len(chunk); idx++ {
		if chunk[idx] != ':' {
			continue
		}
		rel := idx - start
		prev := byte(0)
		if idx > 0 {
			prev = chunk[idx-1]
		}
		isLetter := (prev >= 'A' && prev <= 'Z') || (prev >= 'a' && prev <= 'z')
		isDrive := rel >= 1 &&
			isLetter &&
			(rel == 1 || chunk[idx-2] == '=' || chunk[idx-2] == ' ' || chunk[idx-2] == '\t') &&
			idx+1 < len(chunk) &&
			(chunk[idx+1] == '/' || chunk[idx+1] == '\\')
		if isDrive {
			continue
		}
		parts = append(parts, chunk[start:idx])
		start = idx + 1
	}
	parts = append(parts, chunk[start:])
	return parts
}

// ParseArchiveMountsEnv parses SESSIONDEX_ARCHIVE_MOUNTS
// (os.PathListSeparator or comma-separated name=path or path entries).
func ParseArchiveMountsEnv(raw, home string) map[string]string {
	mounts := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return mounts
	}
	if home == "" {
		home = HomeDir()
	}
	var tokens []string
	for _, commaChunk := range strings.Split(raw, ",") {
		if os.PathListSeparator == ':' {
			tokens = append(tokens, splitPOSIXColons(commaChunk)...)
		} else {
			tokens = append(tokens, strings.Split(commaChunk, string(os.PathListSeparator))...)
		}
	}
	for _, tok := range tokens {
		item := strings.TrimSpace(tok)
		if item == "" {
			continue
		}
		if eqIdx := strings.IndexByte(item, '='); eqIdx >= 0 {
			name := strings.TrimSpace(item[:eqIdx])
			pathStr := strings.TrimSpace(item[eqIdx+1:])
			if pathStr == "" {
				continue
			}
			p := ExpandPathWithHome(pathStr, home)
			effName := name
			if effName == "" {
				base := pathBaseName(p)
				if base == "" {
					base = "mount"
				}
				effName = uniqueMountName(base, mounts)
			}
			mounts[effName] = p
		} else {
			p := ExpandPathWithHome(item, home)
			base := pathBaseName(p)
			if base == "" {
				base = "mount"
			}
			effName := uniqueMountName(base, mounts)
			mounts[effName] = p
		}
	}
	return mounts
}

func parseArchiveMountsFile(archiveSec map[string]any, home string) map[string]string {
	mounts := make(map[string]string)
	rawMounts, ok := archiveSec["mounts"]
	if !ok || rawMounts == nil {
		return mounts
	}
	switch v := rawMounts.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := asNonEmptyString(v[k]); ok {
				name := strings.TrimSpace(k)
				p := ExpandPathWithHome(s, home)
				if name == "" {
					base := pathBaseName(p)
					if base == "" {
						base = "mount"
					}
					name = uniqueMountName(base, mounts)
				}
				mounts[name] = p
			}
		}
	case []any:
		for _, entry := range v {
			s, ok := asNonEmptyString(entry)
			if !ok {
				continue
			}
			if eqIdx := strings.IndexByte(s, '='); eqIdx >= 0 && !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, `\`) && !strings.HasPrefix(s, "~") {
				namePart := strings.TrimSpace(s[:eqIdx])
				pathPart := strings.TrimSpace(s[eqIdx+1:])
				if pathPart == "" {
					continue
				}
				p := ExpandPathWithHome(pathPart, home)
				name := namePart
				if name == "" {
					base := pathBaseName(p)
					if base == "" {
						base = "mount"
					}
					name = uniqueMountName(base, mounts)
				}
				mounts[name] = p
			} else {
				p := ExpandPathWithHome(s, home)
				base := pathBaseName(p)
				if base == "" {
					base = "mount"
				}
				name := uniqueMountName(base, mounts)
				mounts[name] = p
			}
		}
	}
	return mounts
}

// RenderDefaultConfig returns a documented starter config.toml.
func RenderDefaultConfig(opts DefaultConfigOptions) string {
	webEnabled := true
	if opts.WebEnabled != nil {
		webEnabled = *opts.WebEnabled
	}
	autostart := true
	if opts.Autostart != nil {
		autostart = *opts.Autostart
	}
	host := opts.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := opts.Port
	if port == 0 {
		port = 8765
	}
	scanInterval := 300
	if opts.ScanInterval != nil {
		scanInterval = *opts.ScanInterval
	}
	webVal := "false"
	if webEnabled {
		webVal = "true"
	}
	autoVal := "false"
	if autostart {
		autoVal = "true"
	}
	return fmt.Sprintf(`# sessiondex configuration
# Precedence: CLI flags > SESSIONDEX_* environment variables > this file > defaults

[server]
host = %q
port = %d
scan_interval = %d  # seconds between background scans in `+"`serve`"+`; 0 disables
# token = ""  # optional bearer token for REST API, Web UI, and MCP

[web]
# Set enabled = false to disable hosting the local Web UI page at /
enabled = %s

[service]
# Automatically start the local background service on OS login (systemd / launchd / Windows)
autostart = %s

[stats]
# Fresh (uncached + cache-write) prompt tokens threshold to flag a large cache miss
large_cache_miss_tokens = 20000

[index]
# cache_dir = "~/.cache/sessiondex"
# path = "~/.cache/sessiondex/index.sqlite"

[providers]
# claude = "~/.claude"
# zcode = "~/.zcode/cli/db/db.sqlite"
# kimi = "~/.kimi-code"
# dsh = "~/.dsh"
# qoder = "~/.qoder-cn"
# opencode = "~/.local/share/opencode/opencode.db"
# antigravity = "~/.gemini/antigravity-cli"
# copilot = "~/.copilot"

[archive]
# dir = "~/.local/share/sessiondex/archive"
# compression_level = 6
# frame_target_kb = 1024
# include_antigravity_db = false
# include_opencode_events = false
# include_kimi_server_events = false
# index_tool_output_cap = 0  # 0 inherits TOOL_OUTPUT_CAP
# store_excerpt_cap = 0      # 0 inherits TEXT_CAP

[archive.mounts]
# Extra or removable cold archive mounts (identified by .sessiondex-archive.json)
# cold_hdd = "/Volumes/ColdDrive/sessiondex-archive"
`, host, port, scanInterval, webVal, autoVal)
}

// WriteDefaultConfig creates a starter config.toml at configPath (or platform default).
// Returns os.ErrExist if the file already exists and opts.Overwrite is false.
func WriteDefaultConfig(configPath string, opts DefaultConfigOptions) (string, error) {
	target := ResolveConfigPath(configPath)
	if !opts.Overwrite {
		if _, err := os.Stat(target); err == nil {
			return "", fmt.Errorf("config file already exists: %s: %w", target, os.ErrExist)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	content := RenderDefaultConfig(opts)
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		return "", err
	}
	return target, nil
}

// Load loads runtime configuration from optional configPath (or platform default).
func Load(configPath ...string) (*Config, error) {
	var p string
	if len(configPath) > 0 {
		p = configPath[0]
	}
	return LoadWithOptions(LoadOptions{ConfigPath: p})
}

// LoadWithOptions loads runtime configuration with injectable platform, home, and CLI overrides.
func LoadWithOptions(opts LoadOptions) (*Config, error) {
	home := opts.Home
	if home == "" {
		home = HomeDir()
	}
	cfgPath := ResolveConfigPathFor(opts.ConfigPath, home, opts.Platform)
	fileCfg, exists, err := readConfigFile(cfgPath)
	if err != nil {
		return nil, err
	}

	serverSec := subMap(fileCfg, "server")
	webSec := subMap(fileCfg, "web")
	serviceSec := subMap(fileCfg, "service")
	statsSec := subMap(fileCfg, "stats")
	indexSec := subMap(fileCfg, "index")
	providersSec := subMap(fileCfg, "providers")
	archiveSec := subMap(fileCfg, "archive")

	// cache_dir
	defaultCache := DefaultCacheDir(home, opts.Platform)
	if s, ok := asNonEmptyString(indexSec["cache_dir"]); ok {
		defaultCache = ExpandPathWithHome(s, home)
	}
	cacheDir := ExpandPathWithHome(envOrDefault("SESSIONDEX_CACHE_DIR", defaultCache), home)
	if opts.Overrides != nil && opts.Overrides.CacheDir != nil && strings.TrimSpace(*opts.Overrides.CacheDir) != "" {
		cacheDir = ExpandPathWithHome(strings.TrimSpace(*opts.Overrides.CacheDir), home)
	}

	// index_path
	defaultIndex := filepath.Join(cacheDir, "index.sqlite")
	if s, ok := asNonEmptyString(indexSec["path"]); ok {
		defaultIndex = ExpandPathWithHome(s, home)
	}
	indexPath := ExpandPathWithHome(envOrDefault("SESSIONDEX_INDEX", defaultIndex), home)
	if opts.Overrides != nil && opts.Overrides.IndexPath != nil && strings.TrimSpace(*opts.Overrides.IndexPath) != "" {
		indexPath = ExpandPathWithHome(strings.TrimSpace(*opts.Overrides.IndexPath), home)
	}

	// host
	defaultHost := "127.0.0.1"
	if s, ok := asNonEmptyString(serverSec["host"]); ok {
		defaultHost = s
	}
	host := envOrDefault("SESSIONDEX_HOST", defaultHost)
	if opts.Overrides != nil && opts.Overrides.Host != nil && strings.TrimSpace(*opts.Overrides.Host) != "" {
		host = strings.TrimSpace(*opts.Overrides.Host)
	}

	// port
	defaultPort := "8765"
	if n, ok := asStrictInt(serverSec["port"]); ok {
		defaultPort = strconv.Itoa(n)
	}
	port, err := strconv.Atoi(envOrDefault("SESSIONDEX_PORT", defaultPort))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_PORT: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.Port != nil {
		port = *opts.Overrides.Port
	}

	// token
	defaultToken := ""
	if s, ok := asNonEmptyString(serverSec["token"]); ok {
		defaultToken = s
	}
	token := envOrDefault("SESSIONDEX_TOKEN", defaultToken)
	if opts.Overrides != nil && opts.Overrides.Token != nil {
		token = strings.TrimSpace(*opts.Overrides.Token)
	}

	// scan_interval
	defaultInterval := "300"
	if n, ok := asStrictInt(serverSec["scan_interval"]); ok {
		defaultInterval = strconv.Itoa(n)
	}
	scanInterval, err := strconv.Atoi(envOrDefault("SESSIONDEX_SCAN_INTERVAL", defaultInterval))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_SCAN_INTERVAL: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.ScanInterval != nil {
		scanInterval = *opts.Overrides.ScanInterval
	}

	// web.enabled
	var rawWeb any
	if v, ok := webSec["enabled"]; ok {
		rawWeb = v
	} else if v, ok := serverSec["web"]; ok {
		rawWeb = v
	}
	webFromFile, err := parseBool(rawWeb, true)
	if err != nil {
		return nil, err
	}
	webEnabled := webFromFile
	if envWeb := os.Getenv("SESSIONDEX_WEB"); envWeb != "" {
		webEnabled, err = parseBool(envWeb, webFromFile)
		if err != nil {
			return nil, err
		}
	}
	if opts.Overrides != nil && opts.Overrides.WebEnabled != nil {
		webEnabled = *opts.Overrides.WebEnabled
	}

	// service.autostart
	rawAuto, _ := extractAutostartRaw(serviceSec, serverSec, fileCfg)
	autostartFromFile, err := parseBool(rawAuto, true)
	if err != nil {
		return nil, err
	}
	autostart := autostartFromFile
	if envAuto := os.Getenv("SESSIONDEX_AUTOSTART"); envAuto != "" {
		autostart, err = parseBool(envAuto, autostartFromFile)
		if err != nil {
			return nil, err
		}
	}
	if opts.Overrides != nil && opts.Overrides.Autostart != nil {
		autostart = *opts.Overrides.Autostart
	}

	// stats.large_cache_miss_tokens
	defaultCMThr := "20000"
	if n, ok := asStrictInt(statsSec["large_cache_miss_tokens"]); ok {
		defaultCMThr = strconv.Itoa(n)
	}
	cacheMissThreshold, err := strconv.Atoi(envOrDefault("SESSIONDEX_CACHE_MISS_THRESHOLD", defaultCMThr))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_CACHE_MISS_THRESHOLD: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.CacheMissThreshold != nil {
		cacheMissThreshold = *opts.Overrides.CacheMissThreshold
	}

	// providers
	cfgProviders := make(map[string]string, len(providersSec))
	for k, v := range providersSec {
		if s, ok := asNonEmptyString(v); ok {
			cfgProviders[k] = s
		}
	}
	providers := DefaultProviderPathsFor(home, cfgProviders)
	if opts.Overrides != nil && len(opts.Overrides.Providers) > 0 {
		for agent, p := range opts.Overrides.Providers {
			if strings.TrimSpace(p) != "" {
				providers[agent] = ExpandPathWithHome(strings.TrimSpace(p), home)
			}
		}
	}

	// [archive] settings
	defaultArchDir := DefaultArchiveDir(home, opts.Platform)
	if s, ok := asNonEmptyString(archiveSec["dir"]); ok {
		defaultArchDir = ExpandPathWithHome(s, home)
	}
	archiveDir := ExpandPathWithHome(envOrDefault("SESSIONDEX_ARCHIVE_DIR", defaultArchDir), home)
	if opts.Overrides != nil && opts.Overrides.ArchiveDir != nil && strings.TrimSpace(*opts.Overrides.ArchiveDir) != "" {
		archiveDir = ExpandPathWithHome(strings.TrimSpace(*opts.Overrides.ArchiveDir), home)
	}

	var archiveMounts map[string]string
	if envArchMounts := os.Getenv("SESSIONDEX_ARCHIVE_MOUNTS"); strings.TrimSpace(envArchMounts) != "" {
		archiveMounts = ParseArchiveMountsEnv(envArchMounts, home)
	} else {
		archiveMounts = parseArchiveMountsFile(archiveSec, home)
	}

	defaultComp := "6"
	if n, ok := asStrictInt(archiveSec["compression_level"]); ok {
		defaultComp = strconv.Itoa(n)
	}
	archiveComp, err := strconv.Atoi(envOrDefault("SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL", defaultComp))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveCompressionLevel != nil {
		archiveComp = *opts.Overrides.ArchiveCompressionLevel
	}

	defaultFrame := "1024"
	if n, ok := asStrictInt(archiveSec["frame_target_kb"]); ok {
		defaultFrame = strconv.Itoa(n)
	}
	archiveFrameKB, err := strconv.Atoi(envOrDefault("SESSIONDEX_ARCHIVE_FRAME_TARGET_KB", defaultFrame))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_ARCHIVE_FRAME_TARGET_KB: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveFrameTargetKB != nil {
		archiveFrameKB = *opts.Overrides.ArchiveFrameTargetKB
	}

	agDBFile, err := parseBool(archiveSec["include_antigravity_db"], false)
	if err != nil {
		return nil, err
	}
	archiveIncludeAGDB := agDBFile
	if envVal := os.Getenv("SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB"); envVal != "" {
		archiveIncludeAGDB, err = parseBool(envVal, agDBFile)
		if err != nil {
			return nil, err
		}
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveIncludeAntigravityDB != nil {
		archiveIncludeAGDB = *opts.Overrides.ArchiveIncludeAntigravityDB
	}

	ocEvFile, err := parseBool(archiveSec["include_opencode_events"], false)
	if err != nil {
		return nil, err
	}
	archiveIncludeOCEv := ocEvFile
	if envVal := os.Getenv("SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS"); envVal != "" {
		archiveIncludeOCEv, err = parseBool(envVal, ocEvFile)
		if err != nil {
			return nil, err
		}
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveIncludeOpenCodeEvents != nil {
		archiveIncludeOCEv = *opts.Overrides.ArchiveIncludeOpenCodeEvents
	}

	kimiEvFile, err := parseBool(archiveSec["include_kimi_server_events"], false)
	if err != nil {
		return nil, err
	}
	archiveIncludeKimiEv := kimiEvFile
	if envVal := os.Getenv("SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS"); envVal != "" {
		archiveIncludeKimiEv, err = parseBool(envVal, kimiEvFile)
		if err != nil {
			return nil, err
		}
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveIncludeKimiServerEvents != nil {
		archiveIncludeKimiEv = *opts.Overrides.ArchiveIncludeKimiServerEvents
	}

	defaultToolCap := "0"
	if n, ok := asStrictInt(archiveSec["index_tool_output_cap"]); ok {
		defaultToolCap = strconv.Itoa(n)
	}
	archiveToolCap, err := strconv.Atoi(envOrDefault("SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP", defaultToolCap))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveIndexToolOutputCap != nil {
		archiveToolCap = *opts.Overrides.ArchiveIndexToolOutputCap
	}
	if archiveToolCap < 0 {
		archiveToolCap = 0
	}

	defaultExcerptCap := "0"
	if n, ok := asStrictInt(archiveSec["store_excerpt_cap"]); ok {
		defaultExcerptCap = strconv.Itoa(n)
	}
	archiveExcerptCap, err := strconv.Atoi(envOrDefault("SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP", defaultExcerptCap))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP: %v", ErrInvalidValue, err)
	}
	if opts.Overrides != nil && opts.Overrides.ArchiveStoreExcerptCap != nil {
		archiveExcerptCap = *opts.Overrides.ArchiveStoreExcerptCap
	}
	if archiveExcerptCap < 0 {
		archiveExcerptCap = 0
	}

	resolvedCfgPath := ""
	if exists {
		resolvedCfgPath = cfgPath
	}

	cfg := &Config{
		IndexPath:                      indexPath,
		CacheDir:                       cacheDir,
		Host:                           host,
		Port:                           port,
		Token:                          token,
		ScanInterval:                   scanInterval,
		Providers:                      providers,
		WebEnabled:                     webEnabled,
		ConfigPath:                     resolvedCfgPath,
		CacheMissThreshold:             cacheMissThreshold,
		Autostart:                      autostart,
		ArchiveDir:                     archiveDir,
		ArchiveMounts:                  archiveMounts,
		ArchiveCompressionLevel:        archiveComp,
		ArchiveFrameTargetKB:           archiveFrameKB,
		ArchiveIncludeAntigravityDB:    archiveIncludeAGDB,
		ArchiveIncludeOpenCodeEvents:   archiveIncludeOCEv,
		ArchiveIncludeKimiServerEvents: archiveIncludeKimiEv,
		ArchiveIndexToolOutputCap:      archiveToolCap,
		ArchiveStoreExcerptCap:         archiveExcerptCap,
	}
	cfg.syncProviderFields()
	return cfg, nil
}
