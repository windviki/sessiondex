package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/pelletier/go-toml/v2"

	"github.com/windviki/sessiondex/internal/model"
)

var (
	sectionHeaderRe = regexp.MustCompile(`^\s*\[([^\[\]]+)\]\s*(?:#.*)?$`)
	keyAssignRe     = regexp.MustCompile(`^(\s*)(?:"([^"]+)"|'([^']+)'|([A-Za-z0-9_-]+))(\s*=\s*)(.*)$`)
	mountNameRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	tmpFileSeq      atomic.Uint64
)

// ConfigEntry represents one resolved schema entry with default, file value, and origin.
type ConfigEntry struct {
	Key             string  `json:"key"`
	Section         string  `json:"section"`
	Field           string  `json:"field"`
	Type            string  `json:"type"`
	Value           any     `json:"value"`
	Default         any     `json:"default"`
	FileValue       any     `json:"file_value"`
	Source          string  `json:"source"`
	Env             string  `json:"env"`
	NativeEnv       *string `json:"native_env"`
	Description     string  `json:"description"`
	Sensitive       bool    `json:"sensitive"`
	Nullable        bool    `json:"nullable"`
	MinValue        *int    `json:"min_value"`
	MaxValue        *int    `json:"max_value"`
	RestartRequired bool    `json:"restart_required"`
}

// InspectServerSection mirrors the server object in Python inspect_config().
type InspectServerSection struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	ScanInterval int    `json:"scan_interval"`
	TokenSet     bool   `json:"token_set"`
}

// InspectWebSection mirrors the web object in Python inspect_config().
type InspectWebSection struct {
	Enabled bool `json:"enabled"`
}

// InspectServiceSection mirrors the service object in Python inspect_config().
type InspectServiceSection struct {
	Autostart bool `json:"autostart"`
}

// InspectStatsSection mirrors the stats object in Python inspect_config().
type InspectStatsSection struct {
	LargeCacheMissTokens int `json:"large_cache_miss_tokens"`
}

// InspectIndexSection mirrors the index object in Python inspect_config().
type InspectIndexSection struct {
	CacheDir string `json:"cache_dir"`
	Path     string `json:"path"`
}

// InspectArchiveSection mirrors the archive object in Python inspect_config().
type InspectArchiveSection struct {
	Dir                     string            `json:"dir"`
	Mounts                  map[string]string `json:"mounts"`
	CompressionLevel        int               `json:"compression_level"`
	FrameTargetKB           int               `json:"frame_target_kb"`
	IncludeAntigravityDB    bool              `json:"include_antigravity_db"`
	IncludeOpenCodeEvents   bool              `json:"include_opencode_events"`
	IncludeKimiServerEvents bool              `json:"include_kimi_server_events"`
	IndexToolOutputCap      int               `json:"index_tool_output_cap"`
	StoreExcerptCap         int               `json:"store_excerpt_cap"`
}

// InspectResult matches the full payload returned by Python inspect_config().
type InspectResult struct {
	ConfigPath   string                `json:"config_path"`
	ConfigExists bool                  `json:"config_exists"`
	Server       InspectServerSection  `json:"server"`
	Web          InspectWebSection     `json:"web"`
	Service      InspectServiceSection `json:"service"`
	Stats        InspectStatsSection   `json:"stats"`
	Index        InspectIndexSection   `json:"index"`
	Providers    map[string]string     `json:"providers"`
	Archive      InspectArchiveSection `json:"archive"`
	Entries      []ConfigEntry         `json:"entries"`
}

// UpdateResult is returned by UpdateConfigValues.
type UpdateResult struct {
	ConfigPath       string          `json:"config_path"`
	Updated          []string        `json:"updated"`
	Unset            []string        `json:"unset"`
	Existed          map[string]bool `json:"existed"`
	RestartRequired  bool            `json:"restart_required"`
	AutostartTouched bool            `json:"autostart_touched"`
	Config           *InspectResult  `json:"config"`
}

// SetResult is returned by SetConfigValue.
type SetResult struct {
	Key              string `json:"key"`
	PreviousValue    any    `json:"previous_value"`
	Value            any    `json:"value"`
	FileValue        any    `json:"file_value"`
	Source           string `json:"source"`
	EnvOverride      bool   `json:"env_override"`
	ConfigPath       string `json:"config_path"`
	RestartRequired  bool   `json:"restart_required"`
	AutostartTouched bool   `json:"autostart_touched"`
}

// UnsetResult is returned by UnsetConfigValue.
type UnsetResult struct {
	Key              string `json:"key"`
	Existed          bool   `json:"existed"`
	PreviousValue    any    `json:"previous_value"`
	Value            any    `json:"value"`
	Source           string `json:"source"`
	ConfigPath       string `json:"config_path"`
	RestartRequired  bool   `json:"restart_required"`
	AutostartTouched bool   `json:"autostart_touched"`
}

// ArchiveMountResult is returned by SetArchiveMount.
type ArchiveMountResult struct {
	Name       string            `json:"name"`
	Path       string            `json:"path"`
	ConfigPath string            `json:"config_path"`
	Mounts     map[string]string `json:"mounts"`
}

// ArchiveMountUnsetResult is returned by UnsetArchiveMount.
type ArchiveMountUnsetResult struct {
	Name       string            `json:"name"`
	Existed    bool              `json:"existed"`
	ConfigPath string            `json:"config_path"`
	Mounts     map[string]string `json:"mounts"`
}

func formatTOMLValue(value any, kind string) (string, error) {
	switch kind {
	case "bool":
		b, err := parseBool(value, false)
		if err != nil {
			return "", err
		}
		if b {
			return "true", nil
		}
		return "false", nil
	case "int":
		switch n := value.(type) {
		case int:
			return strconv.Itoa(n), nil
		case int64:
			return strconv.FormatInt(n, 10), nil
		default:
			return fmt.Sprint(value), nil
		}
	default:
		// JSON string escaping is valid TOML basic string escaping (safely escapes backslashes).
		b, err := json.Marshal(fmt.Sprint(value))
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func splitInlineComment(rhs string) (string, string) {
	var inQuote byte
	escaped := false
	for idx := 0; idx < len(rhs); idx++ {
		ch := rhs[idx]
		if inQuote != 0 {
			if escaped {
				escaped = false
			} else if ch == '\\' && inQuote == '"' {
				escaped = true
			} else if ch == inQuote {
				inQuote = 0
			}
		} else {
			if ch == '"' || ch == '\'' {
				inQuote = ch
			} else if ch == '#' {
				wsStart := idx
				for wsStart > 0 && (rhs[wsStart-1] == ' ' || rhs[wsStart-1] == '\t') {
					wsStart--
				}
				return rhs[:wsStart], rhs[wsStart:]
			}
		}
	}
	return strings.TrimRight(rhs, " \t"), ""
}

func parseSectionName(line string) (string, bool) {
	m := sectionHeaderRe.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	rawParts := strings.Split(m[1], ".")
	parts := make([]string, len(rawParts))
	for i, p := range rawParts {
		parts[i] = strings.Trim(strings.Trim(strings.TrimSpace(p), `"`), `'`)
	}
	return strings.Join(parts, "."), true
}

func matchKeyLine(line, field string) []string {
	m := keyAssignRe.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	found := m[2]
	if found == "" {
		found = m[3]
	}
	if found == "" {
		found = m[4]
	}
	if found != field {
		return nil
	}
	return m
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" {
		return []string{""}
	}
	return strings.Split(norm, "\n")
}

// editTOMLKey sets (when formattedVal != nil) or removes (when formattedVal == nil)
// [section] field in TOML text while preserving unrelated sections, ordering, and comments.
func editTOMLKey(text, section, field string, formattedVal *string) (string, bool) {
	lines := splitLines(text)
	secStart := -1
	secEnd := len(lines)
	currentSec := ""

	for idx, line := range lines {
		if parsedSec, ok := parseSectionName(line); ok {
			if currentSec == section {
				secEnd = idx
				break
			}
			currentSec = parsedSec
			if parsedSec == section {
				secStart = idx
			}
		}
	}

	if formattedVal == nil {
		if secStart < 0 {
			return text, false
		}
		removed := false
		newLines := make([]string, 0, len(lines))
		for idx, line := range lines {
			if idx > secStart && idx < secEnd && matchKeyLine(line, field) != nil {
				removed = true
				continue
			}
			newLines = append(newLines, line)
		}
		if !removed {
			return text, false
		}
		out := strings.Join(newLines, "\n")
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		return out, true
	}

	if secStart >= 0 {
		for idx := secStart + 1; idx < secEnd; idx++ {
			if m := matchKeyLine(lines[idx], field); m != nil {
				indent := m[1]
				_, comment := splitInlineComment(m[6])
				lines[idx] = fmt.Sprintf("%s%s = %s%s", indent, field, *formattedVal, comment)
				return strings.Join(lines, "\n") + "\n", true
			}
		}
		insertAt := secEnd
		for insertAt > secStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
			insertAt--
		}
		newLine := fmt.Sprintf("%s = %s", field, *formattedVal)
		lines = append(lines, "")
		copy(lines[insertAt+1:], lines[insertAt:])
		lines[insertAt] = newLine
		return strings.Join(lines, "\n") + "\n", true
	}

	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	lines = append(lines, fmt.Sprintf("[%s]", section))
	lines = append(lines, fmt.Sprintf("%s = %s", field, *formattedVal))
	return strings.Join(lines, "\n") + "\n", true
}

func writeTOMLAtomic(path, text string, restrictPerms bool) error {
	// Validate round-trip before touching disk.
	var check map[string]any
	if err := toml.Unmarshal([]byte(text), &check); err != nil {
		return fmt.Errorf("generated invalid TOML for %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpName := fmt.Sprintf(".%s.tmp.%d.%d", filepath.Base(path), os.Getpid(), tmpFileSeq.Add(1))
	tmpPath := filepath.Join(dir, tmpName)

	mode := os.FileMode(0o644)
	if restrictPerms && runtime.GOOS != "windows" {
		mode = 0o600
	}
	if err := os.WriteFile(tmpPath, []byte(text), mode); err != nil {
		return err
	}
	if restrictPerms && runtime.GOOS != "windows" {
		_ = os.Chmod(tmpPath, 0o600)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// InspectConfig returns the full resolved config with per-key defaults, file
// values, and origin sources ("default", "file:<path>", "env:<VAR>", or "cli").
func InspectConfig(configPath string, includeSecrets bool) (*InspectResult, error) {
	return InspectConfigWithOptions(LoadOptions{ConfigPath: configPath}, includeSecrets)
}

// InspectConfigWithOptions inspects config with injectable platform, home, and CLI overrides.
func InspectConfigWithOptions(opts LoadOptions, includeSecrets bool) (*InspectResult, error) {
	home := opts.Home
	if home == "" {
		home = HomeDir()
	}
	cfgPath := ResolveConfigPathFor(opts.ConfigPath, home, opts.Platform)
	fileCfg, exists, err := readConfigFile(cfgPath)
	if err != nil {
		return nil, err
	}
	cfg, err := LoadWithOptions(opts)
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

	fileOrigin := "file:" + cfgPath
	defaultCache := DefaultCacheDir(home, opts.Platform)
	defaultIndex := filepath.Join(cfg.CacheDir, "index.sqlite")
	defaultArchive := DefaultArchiveDir(home, opts.Platform)
	baseProviders := baseProviderPaths(home)
	overrideDir := os.Getenv("SESSIONDEX_PROVIDERS_DIR")
	isolated := isIsolated()
	ov := opts.Overrides

	makeEntry := func(key string, value, defVal, fileVal any, source string) ConfigEntry {
		spec := SchemaMap[key]
		displayVal := value
		displayFile := fileVal
		if spec.Sensitive && !includeSecrets {
			if s, ok := value.(string); ok && s != "" {
				displayVal = "********"
			} else if value != nil {
				displayVal = "********"
			} else {
				displayVal = nil
			}
			if s, ok := fileVal.(string); ok && s != "" {
				displayFile = "********"
			} else if fileVal != nil {
				displayFile = "********"
			} else {
				displayFile = nil
			}
		}
		return ConfigEntry{
			Key:             spec.Key,
			Section:         spec.Section,
			Field:           spec.Field,
			Type:            spec.Kind,
			Value:           displayVal,
			Default:         defVal,
			FileValue:       displayFile,
			Source:          source,
			Env:             spec.Env,
			NativeEnv:       spec.NativeEnv,
			Description:     spec.Description,
			Sensitive:       spec.Sensitive,
			Nullable:        spec.Nullable,
			MinValue:        spec.MinValue,
			MaxValue:        spec.MaxValue,
			RestartRequired: spec.RestartRequired,
		}
	}

	pickSource := func(cliSet bool, envName string, hasFile bool) string {
		if cliSet {
			return "cli"
		}
		if os.Getenv(envName) != "" {
			return "env:" + envName
		}
		if hasFile {
			return fileOrigin
		}
		return "default"
	}

	entries := make([]ConfigEntry, 0, len(Schema))

	// server.host
	var fHost any
	if s, ok := asNonEmptyString(serverSec["host"]); ok {
		fHost = s
	}
	entries = append(entries, makeEntry(
		"server.host", cfg.Host, "127.0.0.1", fHost,
		pickSource(ov != nil && ov.Host != nil && strings.TrimSpace(*ov.Host) != "", "SESSIONDEX_HOST", fHost != nil),
	))

	// server.port
	var fPort any
	if n, ok := asStrictInt(serverSec["port"]); ok {
		fPort = n
	}
	entries = append(entries, makeEntry(
		"server.port", cfg.Port, 8765, fPort,
		pickSource(ov != nil && ov.Port != nil, "SESSIONDEX_PORT", fPort != nil),
	))

	// server.scan_interval
	var fIV any
	if n, ok := asStrictInt(serverSec["scan_interval"]); ok {
		fIV = n
	}
	entries = append(entries, makeEntry(
		"server.scan_interval", cfg.ScanInterval, 300, fIV,
		pickSource(ov != nil && ov.ScanInterval != nil, "SESSIONDEX_SCAN_INTERVAL", fIV != nil),
	))

	// server.token (nullable: nil when empty)
	var fTok any
	if s, ok := asNonEmptyString(serverSec["token"]); ok {
		fTok = s
	}
	var valTok any
	if cfg.Token != "" {
		valTok = cfg.Token
	}
	entries = append(entries, makeEntry(
		"server.token", valTok, nil, fTok,
		pickSource(ov != nil && ov.Token != nil, "SESSIONDEX_TOKEN", fTok != nil),
	))

	// web.enabled
	_, hasWebEnabled := webSec["enabled"]
	_, hasServerWeb := serverSec["web"]
	hasFWeb := hasWebEnabled || hasServerWeb
	var fWeb any
	if hasFWeb {
		rawW := webSec["enabled"]
		if !hasWebEnabled {
			rawW = serverSec["web"]
		}
		if b, err := parseBool(rawW, true); err == nil {
			fWeb = b
		}
	}
	entries = append(entries, makeEntry(
		"web.enabled", cfg.WebEnabled, true, fWeb,
		pickSource(ov != nil && ov.WebEnabled != nil, "SESSIONDEX_WEB", hasFWeb),
	))

	// service.autostart
	rawAuto, hasFAuto := extractAutostartRaw(serviceSec, serverSec, fileCfg)
	var fAuto any
	if hasFAuto {
		if b, err := parseBool(rawAuto, true); err == nil {
			fAuto = b
		}
	}
	entries = append(entries, makeEntry(
		"service.autostart", cfg.Autostart, true, fAuto,
		pickSource(ov != nil && ov.Autostart != nil, "SESSIONDEX_AUTOSTART", hasFAuto),
	))

	// stats.large_cache_miss_tokens
	var fCM any
	if n, ok := asStrictInt(statsSec["large_cache_miss_tokens"]); ok {
		fCM = n
	}
	entries = append(entries, makeEntry(
		"stats.large_cache_miss_tokens", cfg.CacheMissThreshold, 20000, fCM,
		pickSource(ov != nil && ov.CacheMissThreshold != nil, "SESSIONDEX_CACHE_MISS_THRESHOLD", fCM != nil),
	))

	// index.cache_dir
	var fCD any
	if s, ok := asNonEmptyString(indexSec["cache_dir"]); ok {
		fCD = s
	}
	entries = append(entries, makeEntry(
		"index.cache_dir", cfg.CacheDir, defaultCache, fCD,
		pickSource(ov != nil && ov.CacheDir != nil && strings.TrimSpace(*ov.CacheDir) != "", "SESSIONDEX_CACHE_DIR", fCD != nil),
	))

	// index.path
	var fIP any
	if s, ok := asNonEmptyString(indexSec["path"]); ok {
		fIP = s
	}
	entries = append(entries, makeEntry(
		"index.path", cfg.IndexPath, defaultIndex, fIP,
		pickSource(ov != nil && ov.IndexPath != nil && strings.TrimSpace(*ov.IndexPath) != "", "SESSIONDEX_INDEX", fIP != nil),
	))

	// providers.* (in canonical agent order matching Schema)
	for _, agent := range model.Agents {
		key := "providers." + agent
		envName := ProviderEnvNames[agent]
		var fP any
		if s, ok := asNonEmptyString(providersSec[agent]); ok {
			fP = s
		}
		natEnv := ProviderNativeEnv[agent]
		cliSet := ov != nil && ov.Providers != nil && strings.TrimSpace(ov.Providers[agent]) != ""
		var src string
		switch {
		case cliSet:
			src = "cli"
		case os.Getenv(envName) != "":
			src = "env:" + envName
		case overrideDir != "":
			src = "env:SESSIONDEX_PROVIDERS_DIR"
		case fP != nil:
			src = fileOrigin
		case natEnv != "" && !isolated && os.Getenv(natEnv) != "":
			src = "env:" + natEnv
		default:
			src = "default"
		}
		entries = append(entries, makeEntry(key, cfg.Providers[agent], baseProviders[agent], fP, src))
	}

	// archive.dir
	var fADir any
	if s, ok := asNonEmptyString(archiveSec["dir"]); ok {
		fADir = s
	}
	entries = append(entries, makeEntry(
		"archive.dir", cfg.EffectiveArchiveDir(), defaultArchive, fADir,
		pickSource(ov != nil && ov.ArchiveDir != nil && strings.TrimSpace(*ov.ArchiveDir) != "", "SESSIONDEX_ARCHIVE_DIR", fADir != nil),
	))

	// archive.compression_level
	var fComp any
	if n, ok := asStrictInt(archiveSec["compression_level"]); ok {
		fComp = n
	}
	entries = append(entries, makeEntry(
		"archive.compression_level", cfg.ArchiveCompressionLevel, 6, fComp,
		pickSource(ov != nil && ov.ArchiveCompressionLevel != nil, "SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL", fComp != nil),
	))

	// archive.frame_target_kb
	var fFrame any
	if n, ok := asStrictInt(archiveSec["frame_target_kb"]); ok {
		fFrame = n
	}
	entries = append(entries, makeEntry(
		"archive.frame_target_kb", cfg.ArchiveFrameTargetKB, 1024, fFrame,
		pickSource(ov != nil && ov.ArchiveFrameTargetKB != nil, "SESSIONDEX_ARCHIVE_FRAME_TARGET_KB", fFrame != nil),
	))

	// archive.include_antigravity_db
	_, hasFAGDB := archiveSec["include_antigravity_db"]
	var fAGDB any
	if hasFAGDB {
		if b, err := parseBool(archiveSec["include_antigravity_db"], false); err == nil {
			fAGDB = b
		}
	}
	entries = append(entries, makeEntry(
		"archive.include_antigravity_db", cfg.ArchiveIncludeAntigravityDB, false, fAGDB,
		pickSource(ov != nil && ov.ArchiveIncludeAntigravityDB != nil, "SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB", hasFAGDB),
	))

	// archive.include_opencode_events
	_, hasFOCEv := archiveSec["include_opencode_events"]
	var fOCEv any
	if hasFOCEv {
		if b, err := parseBool(archiveSec["include_opencode_events"], false); err == nil {
			fOCEv = b
		}
	}
	entries = append(entries, makeEntry(
		"archive.include_opencode_events", cfg.ArchiveIncludeOpenCodeEvents, false, fOCEv,
		pickSource(ov != nil && ov.ArchiveIncludeOpenCodeEvents != nil, "SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS", hasFOCEv),
	))

	// archive.include_kimi_server_events
	_, hasFKimiEv := archiveSec["include_kimi_server_events"]
	var fKimiEv any
	if hasFKimiEv {
		if b, err := parseBool(archiveSec["include_kimi_server_events"], false); err == nil {
			fKimiEv = b
		}
	}
	entries = append(entries, makeEntry(
		"archive.include_kimi_server_events", cfg.ArchiveIncludeKimiServerEvents, false, fKimiEv,
		pickSource(ov != nil && ov.ArchiveIncludeKimiServerEvents != nil, "SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS", hasFKimiEv),
	))

	// archive.index_tool_output_cap
	var fTCap any
	if n, ok := asStrictInt(archiveSec["index_tool_output_cap"]); ok {
		fTCap = n
	}
	entries = append(entries, makeEntry(
		"archive.index_tool_output_cap", cfg.ArchiveIndexToolOutputCap, 0, fTCap,
		pickSource(ov != nil && ov.ArchiveIndexToolOutputCap != nil, "SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP", fTCap != nil),
	))

	// archive.store_excerpt_cap
	var fECap any
	if n, ok := asStrictInt(archiveSec["store_excerpt_cap"]); ok {
		fECap = n
	}
	entries = append(entries, makeEntry(
		"archive.store_excerpt_cap", cfg.ArchiveStoreExcerptCap, 0, fECap,
		pickSource(ov != nil && ov.ArchiveStoreExcerptCap != nil, "SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP", fECap != nil),
	))

	providersCopy := make(map[string]string, len(cfg.Providers))
	for k, v := range cfg.Providers {
		providersCopy[k] = v
	}
	mountsCopy := make(map[string]string, len(cfg.ArchiveMounts))
	for k, v := range cfg.ArchiveMounts {
		mountsCopy[k] = v
	}

	return &InspectResult{
		ConfigPath:   cfgPath,
		ConfigExists: exists,
		Server: InspectServerSection{
			Host:         cfg.Host,
			Port:         cfg.Port,
			ScanInterval: cfg.ScanInterval,
			TokenSet:     cfg.Token != "",
		},
		Web:     InspectWebSection{Enabled: cfg.WebEnabled},
		Service: InspectServiceSection{Autostart: cfg.Autostart},
		Stats:   InspectStatsSection{LargeCacheMissTokens: cfg.CacheMissThreshold},
		Index: InspectIndexSection{
			CacheDir: cfg.CacheDir,
			Path:     cfg.IndexPath,
		},
		Providers: providersCopy,
		Archive: InspectArchiveSection{
			Dir:                     cfg.EffectiveArchiveDir(),
			Mounts:                  mountsCopy,
			CompressionLevel:        cfg.ArchiveCompressionLevel,
			FrameTargetKB:           cfg.ArchiveFrameTargetKB,
			IncludeAntigravityDB:    cfg.ArchiveIncludeAntigravityDB,
			IncludeOpenCodeEvents:   cfg.ArchiveIncludeOpenCodeEvents,
			IncludeKimiServerEvents: cfg.ArchiveIncludeKimiServerEvents,
			IndexToolOutputCap:      cfg.ArchiveIndexToolOutputCap,
			StoreExcerptCap:         cfg.ArchiveStoreExcerptCap,
		},
		Entries: entries,
	}, nil
}

// GetConfigEntry returns metadata, resolved value, and source for a single config key.
func GetConfigEntry(key, configPath string, includeSecrets bool) (*ConfigEntry, error) {
	spec, err := GetKeySpec(key)
	if err != nil {
		return nil, err
	}
	info, err := InspectConfig(configPath, includeSecrets)
	if err != nil {
		return nil, err
	}
	for i := range info.Entries {
		if info.Entries[i].Key == spec.Key {
			entry := info.Entries[i]
			return &entry, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknownKey, spec.Key)
}

// UpdateConfigValues atomically sets and/or unsets one or more keys in config.toml.
// All keys and values are validated before touching the file on disk.
func UpdateConfigValues(updates map[string]any, unset []string, configPath string) (*UpdateResult, error) {
	type validatedSet struct {
		spec    ConfigKeySpec
		coerced any
	}

	var validatedSets []validatedSet
	var validatedUnsets []ConfigKeySpec

	for _, rawK := range unset {
		spec, err := GetKeySpec(rawK)
		if err != nil {
			return nil, err
		}
		validatedUnsets = append(validatedUnsets, spec)
	}

	// Sort update keys for deterministic editing order.
	updateKeys := make([]string, 0, len(updates))
	for k := range updates {
		updateKeys = append(updateKeys, k)
	}
	sort.Strings(updateKeys)

	for _, rawK := range updateKeys {
		spec, err := GetKeySpec(rawK)
		if err != nil {
			return nil, err
		}
		coerced, err := CoerceConfigValue(spec.Key, updates[rawK])
		if err != nil {
			return nil, err
		}
		if coerced == nil && spec.Nullable {
			validatedUnsets = append(validatedUnsets, spec)
		} else {
			validatedSets = append(validatedSets, validatedSet{spec: spec, coerced: coerced})
		}
	}

	target := ResolveConfigPath(configPath)
	var text string
	fileExisted := false
	if _, existed, err := readConfigFile(target); err != nil {
		return nil, err
	} else if existed {
		fileExisted = true
		raw, err := os.ReadFile(target)
		if err != nil {
			return nil, err
		}
		if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
			raw = raw[3:]
		}
		text = string(raw)
	}

	updatedKeys := make([]string, 0, len(validatedSets))
	unsetKeys := make([]string, 0, len(validatedUnsets))
	existedMap := make(map[string]bool)
	seenUnset := make(map[string]bool)

	for _, spec := range validatedUnsets {
		var existed bool
		text, existed = editTOMLKey(text, spec.Section, spec.Field, nil)
		existedMap[spec.Key] = existed
		// Also remove legacy aliases if unsetting web.enabled / service.autostart.
		if spec.Key == "web.enabled" {
			var ex2 bool
			text, ex2 = editTOMLKey(text, "server", "web", nil)
			existedMap[spec.Key] = existed || ex2
		} else if spec.Key == "service.autostart" {
			var ex2, ex3 bool
			text, ex2 = editTOMLKey(text, "server", "autostart", nil)
			text, ex3 = editTOMLKey(text, "autostart", "enabled", nil)
			existedMap[spec.Key] = existed || ex2 || ex3
		}
		if !seenUnset[spec.Key] {
			seenUnset[spec.Key] = true
			unsetKeys = append(unsetKeys, spec.Key)
		}
	}

	hasSecretWrite := false
	for _, item := range validatedSets {
		fmtVal, err := formatTOMLValue(item.coerced, item.spec.Kind)
		if err != nil {
			return nil, err
		}
		text, _ = editTOMLKey(text, item.spec.Section, item.spec.Field, &fmtVal)
		if item.spec.Key == "server.token" {
			hasSecretWrite = true
		}
		updatedKeys = append(updatedKeys, item.spec.Key)
	}

	anyExisted := false
	for _, ex := range existedMap {
		if ex {
			anyExisted = true
			break
		}
	}
	shouldWrite := len(validatedSets) > 0 || (fileExisted && anyExisted)
	if shouldWrite {
		if err := writeTOMLAtomic(target, text, hasSecretWrite); err != nil {
			return nil, err
		}
	}

	fresh, err := InspectConfig(target, false)
	if err != nil {
		return nil, err
	}
	restartRequired := false
	autostartTouched := false
	for _, item := range validatedSets {
		if item.spec.RestartRequired {
			restartRequired = true
		}
		if item.spec.Key == "service.autostart" {
			autostartTouched = true
		}
	}
	for _, spec := range validatedUnsets {
		if spec.RestartRequired {
			restartRequired = true
		}
		if spec.Key == "service.autostart" {
			autostartTouched = true
		}
	}

	return &UpdateResult{
		ConfigPath:       target,
		Updated:          updatedKeys,
		Unset:            unsetKeys,
		Existed:          existedMap,
		RestartRequired:  restartRequired,
		AutostartTouched: autostartTouched,
		Config:           fresh,
	}, nil
}

// SetConfigValue sets a single dotted config key in config.toml (git-config style).
func SetConfigValue(key string, rawValue any, configPath string) (*SetResult, error) {
	spec, err := GetKeySpec(key)
	if err != nil {
		return nil, err
	}
	before, err := GetConfigEntry(spec.Key, configPath, false)
	if err != nil {
		return nil, err
	}
	res, err := UpdateConfigValues(map[string]any{spec.Key: rawValue}, nil, configPath)
	if err != nil {
		return nil, err
	}
	after, err := GetConfigEntry(spec.Key, configPath, false)
	if err != nil {
		return nil, err
	}
	return &SetResult{
		Key:              spec.Key,
		PreviousValue:    before.Value,
		Value:            after.Value,
		FileValue:        after.FileValue,
		Source:           after.Source,
		EnvOverride:      strings.HasPrefix(after.Source, "env:"),
		ConfigPath:       res.ConfigPath,
		RestartRequired:  spec.RestartRequired,
		AutostartTouched: spec.Key == "service.autostart",
	}, nil
}

// UnsetConfigValue removes a single dotted config key from config.toml.
func UnsetConfigValue(key, configPath string) (*UnsetResult, error) {
	spec, err := GetKeySpec(key)
	if err != nil {
		return nil, err
	}
	before, err := GetConfigEntry(spec.Key, configPath, false)
	if err != nil {
		return nil, err
	}
	res, err := UpdateConfigValues(nil, []string{spec.Key}, configPath)
	if err != nil {
		return nil, err
	}
	after, err := GetConfigEntry(spec.Key, configPath, false)
	if err != nil {
		return nil, err
	}
	return &UnsetResult{
		Key:              spec.Key,
		Existed:          res.Existed[spec.Key],
		PreviousValue:    before.Value,
		Value:            after.Value,
		Source:           after.Source,
		ConfigPath:       res.ConfigPath,
		RestartRequired:  spec.RestartRequired,
		AutostartTouched: spec.Key == "service.autostart",
	}, nil
}

// SetArchiveMount adds or updates an entry under [archive.mounts] in config.toml.
func SetArchiveMount(name, mountPath, configPath string) (*ArchiveMountResult, error) {
	mountName := strings.TrimSpace(name)
	if !mountNameRe.MatchString(mountName) {
		return nil, fmt.Errorf("%w: invalid archive mount name %q; expected [A-Za-z0-9][A-Za-z0-9_-]{0,63}", ErrInvalidValue, name)
	}
	rawPath := strings.TrimSpace(mountPath)
	if rawPath == "" {
		return nil, fmt.Errorf("%w: archive mount path cannot be empty", ErrInvalidValue)
	}
	target := ResolveConfigPath(configPath)
	var text string
	if _, existed, err := readConfigFile(target); err != nil {
		return nil, err
	} else if existed {
		raw, err := os.ReadFile(target)
		if err != nil {
			return nil, err
		}
		if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
			raw = raw[3:]
		}
		text = string(raw)
	}
	fmtVal, err := formatTOMLValue(rawPath, "path")
	if err != nil {
		return nil, err
	}
	newText, _ := editTOMLKey(text, "archive.mounts", mountName, &fmtVal)
	if err := writeTOMLAtomic(target, newText, false); err != nil {
		return nil, err
	}
	cfg, err := Load(target)
	if err != nil {
		return nil, err
	}
	resolvedPath := cfg.ArchiveMounts[mountName]
	if resolvedPath == "" {
		resolvedPath = ExpandPath(rawPath)
	}
	mounts := make(map[string]string, len(cfg.ArchiveMounts))
	for k, v := range cfg.ArchiveMounts {
		mounts[k] = v
	}
	return &ArchiveMountResult{
		Name:       mountName,
		Path:       resolvedPath,
		ConfigPath: target,
		Mounts:     mounts,
	}, nil
}

// UnsetArchiveMount removes an entry from [archive.mounts] in config.toml.
func UnsetArchiveMount(name, configPath string) (*ArchiveMountUnsetResult, error) {
	mountName := strings.TrimSpace(name)
	if mountName == "" {
		return nil, fmt.Errorf("%w: archive mount name cannot be empty", ErrInvalidValue)
	}
	target := ResolveConfigPath(configPath)
	existed := false
	if _, fileExisted, err := readConfigFile(target); err != nil {
		return nil, err
	} else if fileExisted {
		raw, err := os.ReadFile(target)
		if err != nil {
			return nil, err
		}
		if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
			raw = raw[3:]
		}
		var newText string
		newText, existed = editTOMLKey(string(raw), "archive.mounts", mountName, nil)
		if existed {
			if err := writeTOMLAtomic(target, newText, false); err != nil {
				return nil, err
			}
		}
	}
	cfg, err := Load(target)
	if err != nil {
		return nil, err
	}
	mounts := make(map[string]string, len(cfg.ArchiveMounts))
	for k, v := range cfg.ArchiveMounts {
		mounts[k] = v
	}
	return &ArchiveMountUnsetResult{
		Name:       mountName,
		Existed:    existed,
		ConfigPath: target,
		Mounts:     mounts,
	}, nil
}
