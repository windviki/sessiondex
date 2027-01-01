package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/config"
)

func clearAllConfigEnv(t *testing.T) {
	t.Helper()
	vars := []string{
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
		"CLAUDE_CONFIG_DIR",
		"OPENCODE_DB",
		"COPILOT_HOME",
		"XDG_CONFIG_HOME",
		"XDG_CACHE_HOME",
		"XDG_DATA_HOME",
		"APPDATA",
		"LOCALAPPDATA",
		"VSCODE_PORTABLE",
	}
	for _, v := range vars {
		t.Setenv(v, "")
	}
}

// Covers test_macos.py::test_macos_cache_dir_and_empty_env_vars,
// test_macos.py::test_claude_config_dir_and_xdg_data_home_precedence,
// test_windows.py::test_windows_cache_dir_*, test_fake_home_isolates_platform_cache,
// test_opencode_native_db_override, test_copilot_native_home_override,
// test_vscode_dirs_honor_appdata_and_portable_mode, test_vscode_dirs_ignore_empty_env_vars.
func TestCrossPlatformDirsEmptyEnvsAndVSCodeParity(t *testing.T) {
	clearAllConfigEnv(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")

	// 1. macOS cache dir default & XDG_CACHE_HOME & empty env fallback
	if got := config.DefaultCacheDir(home, "darwin"); got != filepath.Join(home, ".cache", "sessiondex") {
		t.Fatalf("darwin default cache dir = %q", got)
	}
	customXDG := filepath.Join(tmp, "xdg-cache")
	t.Setenv("XDG_CACHE_HOME", customXDG)
	if got := config.DefaultCacheDir(home, "darwin"); got != filepath.Join(customXDG, "sessiondex") {
		t.Fatalf("darwin XDG_CACHE_HOME = %q", got)
	}
	t.Setenv("XDG_CACHE_HOME", "")
	if got := config.DefaultCacheDir(home, "darwin"); got != filepath.Join(home, ".cache", "sessiondex") {
		t.Fatalf("darwin empty XDG_CACHE_HOME = %q", got)
	}

	// 2. Windows cache dir LOCALAPPDATA / fallback / FAKE_HOME isolation
	localApp := filepath.Join(tmp, "LocalCustom")
	t.Setenv("LOCALAPPDATA", localApp)
	if got := config.DefaultCacheDir(home, "win32"); got != filepath.Join(localApp, "sessiondex") {
		t.Fatalf("win32 LOCALAPPDATA = %q", got)
	}
	t.Setenv("LOCALAPPDATA", "")
	if got := config.DefaultCacheDir(home, "win32"); got != filepath.Join(home, "AppData", "Local", "sessiondex") {
		t.Fatalf("win32 fallback = %q", got)
	}
	t.Setenv("APPDATA", filepath.Join(tmp, "RoamingCustom"))
	if got := config.DefaultConfigDir(home, "win32"); got != filepath.Join(tmp, "RoamingCustom", "sessiondex") {
		t.Fatalf("win32 APPDATA config dir = %q", got)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg-cfg"))
	if got := config.DefaultConfigDir(home, "darwin"); got != filepath.Join(tmp, "xdg-cfg", "sessiondex") {
		t.Fatalf("darwin XDG_CONFIG_HOME = %q", got)
	}

	// 3. VSCodeUserDirs: APPDATA, VSCODE_PORTABLE, empty env vars ignored
	portable := filepath.Join(tmp, "VSCodePortable")
	t.Setenv("VSCODE_PORTABLE", portable)
	dirs := config.VSCodeUserDirs(home)
	wantPortable := filepath.Join(portable, "user-data", "User")
	wantRoaming := filepath.Join(tmp, "RoamingCustom", "Code", "User")
	foundP, foundR := false, false
	for _, d := range dirs {
		if d == wantPortable {
			foundP = true
		}
		if d == wantRoaming {
			foundR = true
		}
	}
	if !foundP || !foundR {
		t.Fatalf("VSCodeUserDirs missing portable/roaming: %v", dirs)
	}
	t.Setenv("APPDATA", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("VSCODE_PORTABLE", "")
	dirs2 := config.VSCodeUserDirs(home)
	hasHomeRoaming, hasHomeConfig := false, false
	for _, d := range dirs2 {
		if d == filepath.Join(home, "AppData", "Roaming", "Code", "User") {
			hasHomeRoaming = true
		}
		if d == filepath.Join(home, ".config", "Code", "User") {
			hasHomeConfig = true
		}
		if d == filepath.Join("Code", "User") {
			t.Fatalf("empty env var leaked relative path: %v", dirs2)
		}
	}
	if !hasHomeRoaming || !hasHomeConfig {
		t.Fatalf("VSCodeUserDirs fallback missing expected dirs: %v", dirs2)
	}

	// 4. Native provider env overrides: CLAUDE_CONFIG_DIR, XDG_DATA_HOME, OPENCODE_DB, COPILOT_HOME
	claudeWork := filepath.Join(tmp, "claude-work")
	xdgData := filepath.Join(tmp, "xdg-data")
	t.Setenv("CLAUDE_CONFIG_DIR", claudeWork)
	t.Setenv("XDG_DATA_HOME", xdgData)
	p0 := config.DefaultProviderPathsFor(home, nil)
	if p0["claude"] != claudeWork {
		t.Fatalf("CLAUDE_CONFIG_DIR not honored: %q", p0["claude"])
	}
	if p0["opencode"] != filepath.Join(xdgData, "opencode", "opencode.db") {
		t.Fatalf("XDG_DATA_HOME opencode = %q", p0["opencode"])
	}
	nativeOC := filepath.Join(tmp, "custom opencode", "custom.db")
	t.Setenv("OPENCODE_DB", nativeOC)
	if got := config.DefaultProviderPathsFor(home, nil)["opencode"]; got != nativeOC {
		t.Fatalf("OPENCODE_DB = %q", got)
	}
	copilotHome := filepath.Join(tmp, "Copilot Home")
	t.Setenv("COPILOT_HOME", copilotHome)
	if got := config.DefaultProviderPathsFor(home, nil)["copilot"]; got != copilotHome {
		t.Fatalf("COPILOT_HOME = %q", got)
	}

	// Explicit SESSIONDEX_* overrides native vars
	expOC := filepath.Join(tmp, "explicit.db")
	expCop := filepath.Join(tmp, "Explicit Copilot")
	t.Setenv("SESSIONDEX_OPENCODE_DB", expOC)
	t.Setenv("SESSIONDEX_COPILOT_DIR", expCop)
	p1 := config.DefaultProviderPathsFor(home, nil)
	if p1["opencode"] != expOC || p1["copilot"] != expCop {
		t.Fatalf("explicit SESSIONDEX_* failed: %v", p1)
	}

	// 5. SESSIONDEX_FAKE_HOME isolates host LOCALAPPDATA/APPDATA/XDG and empty env vars fall back cleanly
	t.Setenv("SESSIONDEX_OPENCODE_DB", "")
	t.Setenv("SESSIONDEX_COPILOT_DIR", "")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(tmp, "real-local"))
	if got := config.DefaultCacheDir(home, "win32"); got != filepath.Join(home, "AppData", "Local", "sessiondex") {
		t.Fatalf("fake home did not isolate win32 cache: %q", got)
	}
	if got := config.DefaultArchiveDir(home, "win32"); got != filepath.Join(home, "AppData", "Local", "sessiondex", "archive") {
		t.Fatalf("fake home did not isolate win32 archive dir: %q", got)
	}
	t.Setenv("SESSIONDEX_CACHE_DIR", "")
	t.Setenv("SESSIONDEX_INDEX", "")
	t.Setenv("SESSIONDEX_HOST", "")
	t.Setenv("SESSIONDEX_PORT", "")
	t.Setenv("SESSIONDEX_SCAN_INTERVAL", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load with empty env vars failed: %v", err)
	}
	if cfg.CacheDir != filepath.Join(home, ".cache", "sessiondex") &&
		!strings.HasSuffix(cfg.CacheDir, "sessiondex") {
		t.Fatalf("unexpected cache dir: %q", cfg.CacheDir)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 8765 || cfg.ScanInterval != 300 {
		t.Fatalf("empty env vars broke defaults: %+v", cfg)
	}
}

func TestConfigMethodsCloneMountsAndEdgeCases(t *testing.T) {
	clearAllConfigEnv(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)

	// Nil receiver safety
	var nilCfg *config.Config
	if nilCfg.Clone() != nil {
		t.Fatal("nil Clone must return nil")
	}
	if nilCfg.ProviderPath("claude") != "" {
		t.Fatal("nil ProviderPath must be empty")
	}
	if nilCfg.IsRemoteBind() {
		t.Fatal("nil IsRemoteBind must be false")
	}

	// Empty ResolvedArchiveMounts returns non-nil [] (JSON "[]", never "null")
	emptyCfg := &config.Config{}
	if got := emptyCfg.ResolvedArchiveMounts(); got == nil || len(got) != 0 {
		t.Fatalf("expected non-nil empty ResolvedArchiveMounts, got %#v", got)
	}
	if got := emptyCfg.EffectiveArchiveDir(); !strings.HasSuffix(got, filepath.Join("sessiondex", "archive")) {
		t.Fatalf("unexpected EffectiveArchiveDir: %q", got)
	}

	// Clone deep-copies Providers and ArchiveMounts
	orig := &config.Config{
		Host:           "0.0.0.0",
		Port:           8765,
		ArchiveDir:     filepath.Join(tmp, "pri"),
		ArchiveMounts:  map[string]string{"cold": filepath.Join(tmp, "cold"), "dup": filepath.Join(tmp, "pri")},
		Providers:      map[string]string{"claude": filepath.Join(tmp, "c")},
		ClaudeDir:      filepath.Join(tmp, "c"),
		ZCodeDB:        filepath.Join(tmp, "z"),
		KimiDir:        filepath.Join(tmp, "k"),
		DSHDir:         filepath.Join(tmp, "d"),
		QoderDir:       filepath.Join(tmp, "q"),
		OpenCodeDB:     filepath.Join(tmp, "o"),
		AntigravityDir: filepath.Join(tmp, "a"),
		CopilotDir:     filepath.Join(tmp, "p"),
	}
	cp := orig.Clone()
	cp.Providers["claude"] = "/mutated"
	cp.ArchiveMounts["cold"] = "/mutated"
	if orig.Providers["claude"] == "/mutated" || orig.ArchiveMounts["cold"] == "/mutated" {
		t.Fatal("Clone mutated original maps")
	}
	if !orig.IsRemoteBind() {
		t.Fatal("0.0.0.0 should be remote bind")
	}
	for _, h := range []string{"", "127.0.0.1", "localhost", "::1", "[::1]"} {
		c := &config.Config{Host: h}
		if c.IsRemoteBind() {
			t.Fatalf("%q should not be remote bind", h)
		}
	}

	// ProviderPath fallback to struct fields
	fallbackCfg := &config.Config{
		ClaudeDir: "/c", ZCodeDB: "/z", KimiDir: "/k", DSHDir: "/d",
		QoderDir: "/q", OpenCodeDB: "/o", AntigravityDir: "/a", CopilotDir: "/p",
	}
	for ag, want := range map[string]string{
		"claude": "/c", "zcode": "/z", "kimi": "/k", "dsh": "/d",
		"qoder": "/q", "opencode": "/o", "antigravity": "/a", "copilot": "/p", "unknown": "",
	} {
		if got := fallbackCfg.ProviderPath(ag); got != want {
			t.Fatalf("ProviderPath(%q) = %q, want %q", ag, got, want)
		}
	}

	// AllArchiveRoots deduplicates primary + mounts
	roots := orig.AllArchiveRoots()
	if len(roots) != 2 {
		t.Fatalf("expected 2 deduplicated archive roots, got %v", roots)
	}

	// ProbeMount offline fallback exercises sanitizeID (Windows reserved names & special chars)
	mCon := config.ProbeMount(filepath.Join(tmp, "CON"), "", "", true, false)
	if mCon.Online || !strings.HasPrefix(mCon.MountID, "s_") {
		t.Fatalf("expected Windows reserved CON sanitized with s_ prefix, got %+v", mCon)
	}
	mDots := config.ProbeMount(filepath.Join(tmp, "..."), "", "!!!", true, false)
	if mDots.Online || !strings.HasPrefix(mDots.MountID, "s_") {
		t.Fatalf("expected non-alnum label hashed with s_ prefix, got %+v", mDots)
	}

	// ParseArchiveMountsEnv with Windows drive letters, duplicate basenames, and unnamed entries
	parsed := config.ParseArchiveMountsEnv(`C:/Backups/arc,D:\Cold\arc,win=E:\Vault`, home)
	if len(parsed) != 3 || parsed["win"] != `E:\Vault` {
		t.Fatalf("ParseArchiveMountsEnv failed: %#v", parsed)
	}

	// DefaultConfigPath / ResolveConfigPath
	cfgFile := filepath.Join(tmp, "explicit.toml")
	t.Setenv("SESSIONDEX_CONFIG", cfgFile)
	if got := config.DefaultConfigPath(); got != cfgFile {
		t.Fatalf("DefaultConfigPath = %q, want %q", got, cfgFile)
	}
	// WriteDefaultConfig refuses overwrite without Overwrite=true
	if _, err := config.WriteDefaultConfig(cfgFile, config.DefaultConfigOptions{}); err != nil {
		t.Fatalf("WriteDefaultConfig: %v", err)
	}
	if _, err := config.WriteDefaultConfig(cfgFile, config.DefaultConfigOptions{}); err == nil {
		t.Fatal("expected error writing existing config without Overwrite")
	}
	webFalse := false
	if _, err := config.WriteDefaultConfig(cfgFile, config.DefaultConfigOptions{WebEnabled: &webFalse, Overwrite: true}); err != nil {
		t.Fatalf("WriteDefaultConfig overwrite: %v", err)
	}
}

func TestConfigEditorCoercionAndLegacyUnset(t *testing.T) {
	clearAllConfigEnv(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	cfgFile := filepath.Join(tmp, "config.toml")
	t.Setenv("SESSIONDEX_CONFIG", cfgFile)

	// CoerceConfigValue edge cases: float64 whole vs fractional, bool rejected for int, empty string for nullable token
	v, err := config.CoerceConfigValue("server.port", float64(9000))
	if err != nil || !reflect.DeepEqual(v, 9000) {
		t.Fatalf("float64 int coercion failed: %v, %v", v, err)
	}
	if _, err := config.CoerceConfigValue("server.port", 9000.5); err == nil {
		t.Fatal("fractional float should fail int coercion")
	}
	if _, err := config.CoerceConfigValue("server.port", true); err == nil {
		t.Fatal("bool should fail int coercion")
	}
	if _, err := config.CoerceConfigValue("web.enabled", ""); err == nil {
		t.Fatal("empty string should fail bool coercion")
	}
	if _, err := config.CoerceConfigValue("web.enabled", nil); err == nil {
		t.Fatal("nil should fail bool coercion")
	}
	tokNil, err := config.CoerceConfigValue("server.token", "")
	if err != nil || tokNil != nil {
		t.Fatalf("nullable server.token empty string = %v, %v", tokNil, err)
	}
	if _, err := config.CoerceConfigValue("server.host", ""); err == nil {
		t.Fatal("non-nullable server.host empty string must fail")
	}

	// Legacy aliases in TOML get cleaned up when unsetting web.enabled and service.autostart
	legacyTOML := strings.Join([]string{
		"[server]",
		`host = "127.0.0.1" # keep inline`,
		"web = false",
		"autostart = false",
		"",
		"[autostart]",
		"enabled = false",
		"",
		"[archive]",
		`mounts = ["cold=/tmp/a", "/tmp/b"]`,
		"",
	}, "\n")
	if err := os.WriteFile(cfgFile, []byte(legacyTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgLoaded, err := config.Load(cfgFile)
	if err != nil {
		t.Fatalf("Load legacy TOML: %v", err)
	}
	if cfgLoaded.WebEnabled || cfgLoaded.Autostart {
		t.Fatalf("legacy web/autostart not honored: %+v", cfgLoaded)
	}
	if len(cfgLoaded.ArchiveMounts) != 2 {
		t.Fatalf("array archive.mounts not parsed: %#v", cfgLoaded.ArchiveMounts)
	}

	// Unsetting web.enabled and service.autostart removes legacy aliases too
	res, err := config.UpdateConfigValues(
		map[string]any{"server.token": ""},
		[]string{"web.enabled", "service.autostart"},
		cfgFile,
	)
	if err != nil {
		t.Fatalf("UpdateConfigValues: %v", err)
	}
	if !res.Existed["web.enabled"] || !res.Existed["service.autostart"] || !res.AutostartTouched || !res.RestartRequired {
		t.Fatalf("unexpected UpdateResult: %+v", res)
	}
	cfgAfter, err := config.Load(cfgFile)
	if err != nil {
		t.Fatalf("Load after unset: %v", err)
	}
	if !cfgAfter.WebEnabled || !cfgAfter.Autostart {
		t.Fatalf("expected defaults restored after unset: %+v", cfgAfter)
	}

	// Invalid env vars return clear errors on Load
	t.Setenv("SESSIONDEX_PORT", "notaport")
	if _, err := config.Load(cfgFile); err == nil {
		t.Fatal("invalid SESSIONDEX_PORT should fail")
	}
	t.Setenv("SESSIONDEX_PORT", "")
	t.Setenv("SESSIONDEX_SCAN_INTERVAL", "bad")
	if _, err := config.Load(cfgFile); err == nil {
		t.Fatal("invalid SESSIONDEX_SCAN_INTERVAL should fail")
	}
	t.Setenv("SESSIONDEX_SCAN_INTERVAL", "")
	t.Setenv("SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL", "bad")
	if _, err := config.Load(cfgFile); err == nil {
		t.Fatal("invalid SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL should fail")
	}
}
