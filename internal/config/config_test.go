package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var clearEnvVars = []string{
	"SESSIONDEX_FAKE_HOME",
	"SESSIONDEX_CONFIG",
	"SESSIONDEX_HOST",
	"SESSIONDEX_PORT",
	"SESSIONDEX_TOKEN",
	"SESSIONDEX_SCAN_INTERVAL",
	"SESSIONDEX_WEB",
	"SESSIONDEX_AUTOSTART",
	"SESSIONDEX_CACHE_MISS_THRESHOLD",
	"SESSIONDEX_CACHE_DIR",
	"SESSIONDEX_INDEX",
	"SESSIONDEX_PROVIDERS_DIR",
	"SESSIONDEX_CLAUDE_DIR",
	"SESSIONDEX_ZCODE_DB",
	"SESSIONDEX_KIMI_DIR",
	"SESSIONDEX_DSH_DIR",
	"SESSIONDEX_QODER_DIR",
	"SESSIONDEX_OPENCODE_DB",
	"SESSIONDEX_ANTIGRAVITY_DIR",
	"SESSIONDEX_COPILOT_DIR",
	"SESSIONDEX_ARCHIVE_DIR",
	"SESSIONDEX_ARCHIVE_MOUNTS",
	"SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL",
	"SESSIONDEX_ARCHIVE_FRAME_TARGET_KB",
	"SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB",
	"SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS",
	"SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS",
	"SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP",
	"SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP",
	"SESSIONDEX_NO_SERVICE_SYNC",
	"CLAUDE_CONFIG_DIR",
	"OPENCODE_DB",
	"COPILOT_HOME",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_CACHE_HOME",
	"LOCALAPPDATA",
	"APPDATA",
	"VSCODE_PORTABLE",
}

func setupIsolatedEnv(t *testing.T) (home string, cfgFile string) {
	t.Helper()
	for _, k := range clearEnvVars {
		t.Setenv(k, "")
	}
	tmp := t.TempDir()
	home = filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	cfgFile = filepath.Join(tmp, "config.toml")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	t.Setenv("SESSIONDEX_CONFIG", cfgFile)
	return home, cfgFile
}

func TestGitStyleConfigReadWriteUnsetPreservesComments(t *testing.T) {
	_, cfgFile := setupIsolatedEnv(t)

	written, err := WriteDefaultConfig(cfgFile, DefaultConfigOptions{})
	if err != nil {
		t.Fatalf("WriteDefaultConfig: %v", err)
	}
	if written != cfgFile {
		t.Fatalf("got %q, want %q", written, cfgFile)
	}

	// Second call without Overwrite fails with os.ErrExist
	if _, err := WriteDefaultConfig(cfgFile, DefaultConfigOptions{}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist, got %v", err)
	}

	// Add a custom header comment to ensure edits preserve it
	orig, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if err := os.WriteFile(cfgFile, append([]byte("# my personal header comment\n"), orig...), 0o644); err != nil {
		t.Fatalf("write comment: %v", err)
	}

	// Single-key write updates in-place and preserves inline comments
	res, err := SetConfigValue("server.port", "9123", cfgFile)
	if err != nil {
		t.Fatalf("SetConfigValue(server.port): %v", err)
	}
	if res.Value != 9123 || res.PreviousValue != 8765 || res.Source != "file:"+cfgFile {
		t.Fatalf("unexpected set result: %+v", res)
	}

	raw, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatalf("read updated config: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "# my personal header comment") {
		t.Fatalf("header comment lost:\n%s", text)
	}
	if !strings.Contains(text, "port = 9123") {
		t.Fatalf("updated port missing:\n%s", text)
	}
	if !strings.Contains(text, "seconds between background scans") {
		t.Fatalf("inline comment lost:\n%s", text)
	}

	// Windows backslash path round-trips cleanly through TOML escaping
	winPath := `C:\Users\Alice\.claude`
	if _, err := SetConfigValue("providers.claude", winPath, cfgFile); err != nil {
		t.Fatalf("SetConfigValue(providers.claude): %v", err)
	}
	entry, err := GetConfigEntry("providers.claude", cfgFile, true)
	if err != nil {
		t.Fatalf("GetConfigEntry: %v", err)
	}
	if entry.FileValue != winPath {
		t.Fatalf("got %q, want %q", entry.FileValue, winPath)
	}

	// Setting a value with '#' inside quotes does not corrupt TOML; masking works
	if _, err := SetConfigValue("server.token", "tok#with#hash", cfgFile); err != nil {
		t.Fatalf("SetConfigValue(server.token): %v", err)
	}
	tokReveal, err := GetConfigEntry("server.token", cfgFile, true)
	if err != nil {
		t.Fatalf("GetConfigEntry(reveal): %v", err)
	}
	if tokReveal.Value != "tok#with#hash" {
		t.Fatalf("got %v, want tok#with#hash", tokReveal.Value)
	}
	tokMasked, err := GetConfigEntry("server.token", cfgFile, false)
	if err != nil {
		t.Fatalf("GetConfigEntry(masked): %v", err)
	}
	if tokMasked.Value != "********" {
		t.Fatalf("got %v, want ********", tokMasked.Value)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(cfgFile)
		if err != nil {
			t.Fatalf("stat cfgFile: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 perms after writing secret, got %o", perm)
		}
	}

	// Unset removes the key and falls back to default
	uTok, err := UnsetConfigValue("server.token", cfgFile)
	if err != nil {
		t.Fatalf("UnsetConfigValue(server.token): %v", err)
	}
	if !uTok.Existed || uTok.Value != nil {
		t.Fatalf("unexpected unset token result: %+v", uTok)
	}
	cfgAfterTok, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfgAfterTok.Token != "" {
		t.Fatalf("expected empty token, got %q", cfgAfterTok.Token)
	}

	uPort, err := UnsetConfigValue("server.port", cfgFile)
	if err != nil {
		t.Fatalf("UnsetConfigValue(server.port): %v", err)
	}
	if !uPort.Existed || uPort.Value != 8765 || uPort.Source != "default" {
		t.Fatalf("unexpected unset port result: %+v", uPort)
	}

	// Environment variable override is reported accurately
	t.Setenv("SESSIONDEX_PORT", "9876")
	resOv, err := SetConfigValue("server.port", 9001, cfgFile)
	if err != nil {
		t.Fatalf("SetConfigValue with env override: %v", err)
	}
	if resOv.FileValue != 9001 || resOv.Value != 9876 || !resOv.EnvOverride || resOv.Source != "env:SESSIONDEX_PORT" {
		t.Fatalf("unexpected override result: %+v", resOv)
	}

	// Batch UpdateConfigValues: stats + service.autostart (both restart_required=false)
	upd, err := UpdateConfigValues(map[string]any{
		"stats.large_cache_miss_tokens": 12345,
		"service.autostart":             false,
	}, nil, cfgFile)
	if err != nil {
		t.Fatalf("UpdateConfigValues: %v", err)
	}
	if upd.RestartRequired {
		t.Fatalf("expected RestartRequired=false")
	}
	if !upd.AutostartTouched {
		t.Fatalf("expected AutostartTouched=true")
	}
	if upd.Config.Stats.LargeCacheMissTokens != 12345 || upd.Config.Service.Autostart {
		t.Fatalf("unexpected updated config: %+v", upd.Config)
	}
	if len(upd.Config.Entries) != len(SchemaMap) {
		t.Fatalf("entries len=%d, want %d", len(upd.Config.Entries), len(SchemaMap))
	}
}

func TestLegacyAliasesAndBOM(t *testing.T) {
	_, cfgFile := setupIsolatedEnv(t)

	// UTF-8 BOM + legacy [server] web and [autostart] enabled
	bom := "\xef\xbb\xbf[server]\nweb = false\n\n[autostart]\nenabled = false\n"
	if err := os.WriteFile(cfgFile, []byte(bom), 0o644); err != nil {
		t.Fatalf("write bom config: %v", err)
	}
	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load BOM config: %v", err)
	}
	if cfg.WebEnabled {
		t.Fatalf("expected WebEnabled=false from legacy [server] web")
	}
	if cfg.Autostart {
		t.Fatalf("expected Autostart=false from legacy [autostart] enabled")
	}

	// Unsetting web.enabled and service.autostart removes legacy aliases too
	uWeb, err := UnsetConfigValue("web.enabled", cfgFile)
	if err != nil || !uWeb.Existed || uWeb.Value != true {
		t.Fatalf("unset web.enabled failed: %+v err=%v", uWeb, err)
	}
	uAuto, err := UnsetConfigValue("service.autostart", cfgFile)
	if err != nil || !uAuto.Existed || uAuto.Value != true {
		t.Fatalf("unset service.autostart failed: %+v err=%v", uAuto, err)
	}
}

func TestLayeredPrecedenceCLIOverridesEnvFileDefaults(t *testing.T) {
	home, cfgFile := setupIsolatedEnv(t)
	if err := os.WriteFile(cfgFile, []byte("[server]\nhost = \"10.0.0.2\"\nport = 9100\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("SESSIONDEX_PORT", "9200")
	cliPort := 9300
	cliWeb := false
	opts := LoadOptions{
		ConfigPath: cfgFile,
		Home:       home,
		Overrides: &CLIOverrides{
			Port:       &cliPort,
			WebEnabled: &cliWeb,
			Providers:  map[string]string{"claude": "~/cli-claude"},
		},
	}
	cfg, err := LoadWithOptions(opts)
	if err != nil {
		t.Fatalf("LoadWithOptions: %v", err)
	}
	if cfg.Host != "10.0.0.2" {
		t.Fatalf("host=%q, want 10.0.0.2", cfg.Host)
	}
	if cfg.Port != 9300 {
		t.Fatalf("port=%d, want 9300 (CLI > env > file)", cfg.Port)
	}
	if cfg.WebEnabled {
		t.Fatalf("expected WebEnabled=false from CLI override")
	}
	if !cfg.IsRemoteBind() {
		t.Fatalf("expected 10.0.0.2 to be remote bind")
	}
	wantClaude := filepath.Join(home, "cli-claude")
	if cfg.ProviderPath("claude") != wantClaude || cfg.ClaudeDir != wantClaude {
		t.Fatalf("claude=%q, want %q", cfg.ProviderPath("claude"), wantClaude)
	}

	insp, err := InspectConfigWithOptions(opts, false)
	if err != nil {
		t.Fatalf("InspectConfigWithOptions: %v", err)
	}
	byKey := make(map[string]ConfigEntry, len(insp.Entries))
	for _, e := range insp.Entries {
		byKey[e.Key] = e
	}
	if byKey["server.port"].Source != "cli" {
		t.Fatalf("server.port source=%q, want cli", byKey["server.port"].Source)
	}
	if byKey["server.host"].Source != "file:"+cfgFile {
		t.Fatalf("server.host source=%q, want file:%s", byKey["server.host"].Source, cfgFile)
	}
	if byKey["server.scan_interval"].Source != "default" {
		t.Fatalf("server.scan_interval source=%q, want default", byKey["server.scan_interval"].Source)
	}
	if byKey["providers.claude"].Source != "cli" {
		t.Fatalf("providers.claude source=%q, want cli", byKey["providers.claude"].Source)
	}
}

func TestPlatformDefaultsLinuxMacOSWindows(t *testing.T) {
	for _, k := range clearEnvVars {
		t.Setenv(k, "")
	}
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")

	// macOS cache dir honors XDG_CACHE_HOME and empty falls back to ~/.cache
	if got, want := DefaultCacheDir(home, "darwin"), filepath.Join(home, ".cache", "sessiondex"); got != want {
		t.Fatalf("darwin default cache=%q, want %q", got, want)
	}
	customXDG := filepath.Join(tmp, "xdg-cache")
	t.Setenv("XDG_CACHE_HOME", customXDG)
	if got, want := DefaultCacheDir(home, "darwin"), filepath.Join(customXDG, "sessiondex"); got != want {
		t.Fatalf("darwin XDG cache=%q, want %q", got, want)
	}
	t.Setenv("XDG_CACHE_HOME", "")
	if got, want := DefaultCacheDir(home, "darwin"), filepath.Join(home, ".cache", "sessiondex"); got != want {
		t.Fatalf("darwin empty XDG cache=%q, want %q", got, want)
	}

	// Windows cache/config/archive dirs honor LOCALAPPDATA & APPDATA
	localAppData := filepath.Join(tmp, "Local App Data")
	roamingAppData := filepath.Join(tmp, "Roaming App Data")
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("APPDATA", roamingAppData)
	if got, want := DefaultCacheDir(home, "win32"), filepath.Join(localAppData, "sessiondex"); got != want {
		t.Fatalf("win32 cache=%q, want %q", got, want)
	}
	if got, want := DefaultConfigDir(home, "win32"), filepath.Join(roamingAppData, "sessiondex"); got != want {
		t.Fatalf("win32 config=%q, want %q", got, want)
	}
	if got, want := DefaultArchiveDir(home, "win32"), filepath.Join(localAppData, "sessiondex", "archive"); got != want {
		t.Fatalf("win32 archive=%q, want %q", got, want)
	}

	// Windows fallback when LOCALAPPDATA / APPDATA unset
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("APPDATA", "")
	if got, want := DefaultCacheDir(home, "win32"), filepath.Join(home, "AppData", "Local", "sessiondex"); got != want {
		t.Fatalf("win32 fallback cache=%q, want %q", got, want)
	}
	if got, want := DefaultConfigDir(home, "win32"), filepath.Join(home, "AppData", "Roaming", "sessiondex"); got != want {
		t.Fatalf("win32 fallback config=%q, want %q", got, want)
	}

	// Linux archive dir honors XDG_DATA_HOME
	xdgData := filepath.Join(tmp, "xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	if got, want := DefaultArchiveDir(home, "linux"), filepath.Join(xdgData, "sessiondex", "archive"); got != want {
		t.Fatalf("linux archive=%q, want %q", got, want)
	}

	// VSCodeUserDirs honors APPDATA and VSCODE_PORTABLE
	portable := filepath.Join(tmp, "VS Code Portable")
	t.Setenv("APPDATA", roamingAppData)
	t.Setenv("VSCODE_PORTABLE", portable)
	vsDirs := VSCodeUserDirs(home)
	hasDir := func(target string) bool {
		want := filepath.Clean(target)
		for _, d := range vsDirs {
			if d == want {
				return true
			}
		}
		return false
	}
	if !hasDir(filepath.Join(portable, "user-data", "User")) {
		t.Fatalf("expected VSCODE_PORTABLE dir in %v", vsDirs)
	}
	if !hasDir(filepath.Join(roamingAppData, "Code", "User")) {
		t.Fatalf("expected APPDATA Code dir in %v", vsDirs)
	}
	if !hasDir(filepath.Join(home, "Library", "Application Support", "Code - Exploration", "User")) {
		t.Fatalf("expected macOS Code - Exploration dir in %v", vsDirs)
	}

	// SESSIONDEX_FAKE_HOME isolates platform dirs & empty SESSIONDEX_* env vars fall back to defaults
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	if got, want := DefaultCacheDir(home, "win32"), filepath.Join(home, "AppData", "Local", "sessiondex"); got != want {
		t.Fatalf("isolated win32 cache=%q, want %q", got, want)
	}
	t.Setenv("SESSIONDEX_CACHE_DIR", "")
	t.Setenv("SESSIONDEX_INDEX", "")
	t.Setenv("SESSIONDEX_HOST", "")
	t.Setenv("SESSIONDEX_PORT", "")
	t.Setenv("SESSIONDEX_SCAN_INTERVAL", "")
	cfg, err := LoadWithOptions(LoadOptions{Platform: "darwin", Home: home})
	if err != nil {
		t.Fatalf("LoadWithOptions empty envs: %v", err)
	}
	if cfg.CacheDir != filepath.Join(home, ".cache", "sessiondex") ||
		cfg.IndexPath != filepath.Join(cfg.CacheDir, "index.sqlite") ||
		cfg.Host != "127.0.0.1" || cfg.Port != 8765 || cfg.ScanInterval != 300 {
		t.Fatalf("unexpected defaults on empty env vars: %+v", cfg)
	}
}

func TestNativeProviderEnvPrecedence(t *testing.T) {
	for _, k := range clearEnvVars {
		t.Setenv(k, "")
	}
	tmp := t.TempDir()
	claudeCfg := filepath.Join(tmp, "claude-work")
	xdgData := filepath.Join(tmp, "xdg-data")
	copilotHome := filepath.Join(tmp, "Copilot Home")
	t.Setenv("CLAUDE_CONFIG_DIR", claudeCfg)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("COPILOT_HOME", copilotHome)

	paths := DefaultProviderPaths(nil)
	if paths["claude"] != claudeCfg {
		t.Fatalf("claude=%q, want %q", paths["claude"], claudeCfg)
	}
	if paths["opencode"] != filepath.Join(xdgData, "opencode", "opencode.db") {
		t.Fatalf("opencode=%q", paths["opencode"])
	}
	if paths["copilot"] != copilotHome {
		t.Fatalf("copilot=%q, want %q", paths["copilot"], copilotHome)
	}

	// OPENCODE_DB overrides XDG_DATA_HOME
	nativeOC := filepath.Join(tmp, "native-opencode.db")
	t.Setenv("OPENCODE_DB", nativeOC)
	if got := DefaultProviderPaths(nil)["opencode"]; got != nativeOC {
		t.Fatalf("opencode=%q, want %q", got, nativeOC)
	}

	// SESSIONDEX_* overrides native env vars
	explicitClaude := filepath.Join(tmp, "explicit-claude")
	explicitOC := filepath.Join(tmp, "explicit-opencode.db")
	explicitCopilot := filepath.Join(tmp, "explicit-copilot")
	t.Setenv("SESSIONDEX_CLAUDE_DIR", explicitClaude)
	t.Setenv("SESSIONDEX_OPENCODE_DB", explicitOC)
	t.Setenv("SESSIONDEX_COPILOT_DIR", explicitCopilot)
	paths = DefaultProviderPaths(nil)
	if paths["claude"] != explicitClaude || paths["opencode"] != explicitOC || paths["copilot"] != explicitCopilot {
		t.Fatalf("SESSIONDEX_* did not override native envs: %+v", paths)
	}

	// SESSIONDEX_FAKE_HOME isolates from host native envs
	fakeHome := filepath.Join(tmp, "fake-home")
	t.Setenv("SESSIONDEX_CLAUDE_DIR", "")
	t.Setenv("SESSIONDEX_OPENCODE_DB", "")
	t.Setenv("SESSIONDEX_COPILOT_DIR", "")
	t.Setenv("SESSIONDEX_FAKE_HOME", fakeHome)
	iso := DefaultProviderPaths(nil)
	if iso["claude"] != filepath.Join(fakeHome, ".claude") ||
		iso["opencode"] != filepath.Join(fakeHome, ".local", "share", "opencode", "opencode.db") ||
		iso["copilot"] != filepath.Join(fakeHome, ".copilot") {
		t.Fatalf("SESSIONDEX_FAKE_HOME failed to isolate: %+v", iso)
	}
}

func TestArchiveConfigMountsAndResolvedMounts(t *testing.T) {
	home, cfgFile := setupIsolatedEnv(t)
	tmp := filepath.Dir(cfgFile)

	// Defaults
	cfg0, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg0.ArchiveIncludeAntigravityDB || cfg0.ArchiveIncludeOpenCodeEvents || cfg0.ArchiveIncludeKimiServerEvents {
		t.Fatalf("expected all archive include flags false by default")
	}
	if cfg0.ArchiveCompressionLevel != 6 || cfg0.ArchiveFrameTargetKB != 1024 ||
		cfg0.ArchiveIndexToolOutputCap != 0 || cfg0.ArchiveStoreExcerptCap != 0 {
		t.Fatalf("unexpected archive defaults: %+v", cfg0)
	}
	if got, want := cfg0.EffectiveArchiveDir(), filepath.Join(home, ".local", "share", "sessiondex", "archive"); got != want {
		t.Fatalf("effective archive dir=%q, want %q", got, want)
	}
	if len(cfg0.ArchiveMounts) != 0 {
		t.Fatalf("expected empty archive mounts, got %+v", cfg0.ArchiveMounts)
	}

	rendered := RenderDefaultConfig(DefaultConfigOptions{})
	for _, needle := range []string{
		"[archive]",
		"[archive.mounts]",
		"include_antigravity_db = false",
		"include_opencode_events = false",
		"include_kimi_server_events = false",
	} {
		if !strings.Contains(rendered, needle) {
			t.Fatalf("RenderDefaultConfig missing %q", needle)
		}
	}

	// [archive] & [archive.mounts] table parsing
	tomlText := `[archive]
dir = "~/my-archives"
compression_level = 9
frame_target_kb = 512
include_antigravity_db = true
include_opencode_events = false
include_kimi_server_events = true
index_tool_output_cap = 16384
store_excerpt_cap = 1024

[archive.mounts]
cold_hdd = "~/cold-hdd"
usb_bak = "/mnt/usb/archive"
`
	if err := os.WriteFile(cfgFile, []byte(tomlText), 0o644); err != nil {
		t.Fatalf("write archive toml: %v", err)
	}
	cfg1, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load archive toml: %v", err)
	}
	if cfg1.EffectiveArchiveDir() != filepath.Join(home, "my-archives") ||
		cfg1.ArchiveCompressionLevel != 9 || cfg1.ArchiveFrameTargetKB != 512 ||
		!cfg1.ArchiveIncludeAntigravityDB || cfg1.ArchiveIncludeOpenCodeEvents || !cfg1.ArchiveIncludeKimiServerEvents ||
		cfg1.ArchiveIndexToolOutputCap != 16384 || cfg1.ArchiveStoreExcerptCap != 1024 {
		t.Fatalf("unexpected parsed archive config: %+v", cfg1)
	}
	if cfg1.ArchiveMounts["cold_hdd"] != filepath.Join(home, "cold-hdd") ||
		cfg1.ArchiveMounts["usb_bak"] != "/mnt/usb/archive" {
		t.Fatalf("unexpected archive mounts: %+v", cfg1.ArchiveMounts)
	}

	// [archive] mounts = [...] string-array form
	arrFile := filepath.Join(tmp, "arr_config.toml")
	if err := os.WriteFile(arrFile, []byte("[archive]\nmounts = [\"~/cold-a\", \"/tmp/cold-b\"]\n"), 0o644); err != nil {
		t.Fatalf("write arr toml: %v", err)
	}
	cfgArr, err := Load(arrFile)
	if err != nil {
		t.Fatalf("Load arr toml: %v", err)
	}
	vals := make(map[string]bool)
	for _, v := range cfgArr.ArchiveMounts {
		vals[v] = true
	}
	if !vals[filepath.Join(home, "cold-a")] || !vals["/tmp/cold-b"] {
		t.Fatalf("unexpected array mounts: %+v", cfgArr.ArchiveMounts)
	}

	// Edit / validate / unset archive keys & mounts
	if _, err := SetConfigValue("archive.compression_level", "12", cfgFile); err != nil {
		t.Fatalf("set compression_level: %v", err)
	}
	if e, err := GetConfigEntry("archive.compression_level", cfgFile, true); err != nil || e.Value != 12 {
		t.Fatalf("got %+v err=%v", e, err)
	}
	if _, err := SetConfigValue("archive.compression_level", 99, cfgFile); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue for compression_level=99, got %v", err)
	}
	if _, err := SetConfigValue("archive.frame_target_kb", 16, cfgFile); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue for frame_target_kb=16, got %v", err)
	}
	uComp, err := UnsetConfigValue("archive.compression_level", cfgFile)
	if err != nil || !uComp.Existed || uComp.Value != 6 {
		t.Fatalf("unset compression_level: %+v err=%v", uComp, err)
	}

	if _, err := SetArchiveMount("nas_cold", "/srv/nas/sdx", cfgFile); err != nil {
		t.Fatalf("SetArchiveMount: %v", err)
	}
	if c, _ := Load(cfgFile); c.ArchiveMounts["nas_cold"] != "/srv/nas/sdx" {
		t.Fatalf("nas_cold not persisted: %+v", c.ArchiveMounts)
	}
	if _, err := SetArchiveMount("bad name!", "/srv/nas/sdx", cfgFile); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue for invalid mount name, got %v", err)
	}
	unM, err := UnsetArchiveMount("nas_cold", cfgFile)
	if err != nil || !unM.Existed {
		t.Fatalf("UnsetArchiveMount: %+v err=%v", unM, err)
	}
	if c, _ := Load(cfgFile); c.ArchiveMounts["nas_cold"] != "" {
		t.Fatalf("nas_cold still present: %+v", c.ArchiveMounts)
	}

	// Env var overrides with pathsep & commas + Windows drive-letter preservation
	winParsed := ParseArchiveMountsEnv(`win=C:/Backups/sdx,other=D:\Cold`, home)
	if winParsed["win"] != "C:/Backups/sdx" || winParsed["other"] != `D:\Cold` {
		t.Fatalf("drive-letter preservation failed: %+v", winParsed)
	}

	priDir := filepath.Join(tmp, "env_primary")
	mA := filepath.Join(tmp, "env_dira")
	mB := filepath.Join(tmp, "env_dirb_offline")
	writeSentinel := func(dir, id, label string, removable bool) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		doc, _ := json.Marshal(map[string]any{
			"schema":    "sdx-mount/1",
			"mount_id":  id,
			"label":     label,
			"removable": removable,
		})
		if err := os.WriteFile(filepath.Join(dir, SentinelFilename), doc, 0o644); err != nil {
			t.Fatalf("write sentinel: %v", err)
		}
	}
	writeSentinel(priDir, "primary-01", "Primary", false)
	writeSentinel(mA, "alpha-01", "Alpha Cold", true)

	t.Setenv("SESSIONDEX_ARCHIVE_DIR", priDir)
	t.Setenv("SESSIONDEX_ARCHIVE_MOUNTS", "alpha="+mA+string(os.PathListSeparator)+mB+",gamma="+mA)
	t.Setenv("SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS", "true")

	cfgEnv, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load env mounts: %v", err)
	}
	if !cfgEnv.ArchiveIncludeOpenCodeEvents {
		t.Fatalf("expected ArchiveIncludeOpenCodeEvents=true")
	}

	mounts := cfgEnv.ResolvedArchiveMounts()
	byID := make(map[string]bool)
	mACount := 0
	for _, m := range mounts {
		byID[m.MountID] = true
		if m.MountID == "primary-01" && (!m.Primary || !m.Online) {
			t.Fatalf("primary-01 should be primary & online: %+v", m)
		}
		if m.MountID == "alpha-01" && (!m.Removable || !m.Online || m.Primary) {
			t.Fatalf("alpha-01 should be removable & online: %+v", m)
		}
		if m.RootPath == mB && m.Online {
			t.Fatalf("offline mount should have Online=false: %+v", m)
		}
		if resolvePathLoose(m.RootPath) == resolvePathLoose(mA) {
			mACount++
		}
	}
	if !byID["primary-01"] || !byID["alpha-01"] {
		t.Fatalf("missing expected mounts: %+v", mounts)
	}
	if mACount != 1 {
		t.Fatalf("duplicate mount gamma pointing to mA should be deduplicated, got count=%d", mACount)
	}
	// Probing offline mount must NOT create the directory
	if _, err := os.Stat(mB); !os.IsNotExist(err) {
		t.Fatalf("ProbeMount created offline directory %s", mB)
	}
}

func TestValidationErrorsAndFormatScalar(t *testing.T) {
	_, cfgFile := setupIsolatedEnv(t)

	if _, err := GetKeySpec("unknown.key"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected ErrUnknownKey, got %v", err)
	}
	badCases := []struct {
		key string
		val any
	}{
		{"server.port", "0"},
		{"server.port", 70000},
		{"server.port", "notanint"},
		{"server.port", true},
		{"web.enabled", "maybe"},
		{"web.enabled", ""},
		{"server.host", ""},
	}
	for _, tc := range badCases {
		if _, err := SetConfigValue(tc.key, tc.val, cfgFile); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("SetConfigValue(%s, %v): expected ErrInvalidValue, got %v", tc.key, tc.val, err)
		}
	}

	if got := FormatScalar(true, "bool"); got != "true" {
		t.Fatalf("FormatScalar(true)=%q", got)
	}
	if got := FormatScalar(false, "bool"); got != "false" {
		t.Fatalf("FormatScalar(false)=%q", got)
	}
	if got := FormatScalar(nil, "str"); got != "" {
		t.Fatalf("FormatScalar(nil)=%q", got)
	}
	if got := FormatScalar(8765, "int"); got != "8765" {
		t.Fatalf("FormatScalar(8765)=%q", got)
	}
}
