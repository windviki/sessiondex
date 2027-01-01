// Package config implements layered runtime configuration discovery, TOML
// parsing, multi-mount archive resolution, and git-style comment-preserving
// configuration editing for sessiondex.
//
// Precedence: CLI overrides > SESSIONDEX_* environment variables > config.toml > platform defaults.
package config

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// AppName is the canonical application directory name used in platform paths.
const AppName = "sessiondex"

// Sentinel errors returned by config key lookup and value validation.
var (
	ErrUnknownKey   = errors.New("unknown config key")
	ErrInvalidValue = errors.New("invalid config value")
)

var (
	falseStrings = map[string]bool{
		"0": true, "false": true, "no": true, "off": true, "disable": true, "disabled": true,
	}
	trueStrings = map[string]bool{
		"1": true, "true": true, "yes": true, "on": true, "enable": true, "enabled": true,
	}
	intStringRe = regexp.MustCompile(`^[+-]?\d+$`)
)

// ProviderEnvNames maps canonical agent names to their explicit SESSIONDEX_* env vars.
var ProviderEnvNames = map[string]string{
	"claude":      "SESSIONDEX_CLAUDE_DIR",
	"zcode":       "SESSIONDEX_ZCODE_DB",
	"kimi":        "SESSIONDEX_KIMI_DIR",
	"dsh":         "SESSIONDEX_DSH_DIR",
	"qoder":       "SESSIONDEX_QODER_DIR",
	"opencode":    "SESSIONDEX_OPENCODE_DB",
	"antigravity": "SESSIONDEX_ANTIGRAVITY_DIR",
	"copilot":     "SESSIONDEX_COPILOT_DIR",
}

// ProviderNativeEnv maps agents that support upstream native env vars.
var ProviderNativeEnv = map[string]string{
	"claude":   "CLAUDE_CONFIG_DIR",
	"opencode": "OPENCODE_DB",
	"copilot":  "COPILOT_HOME",
}

// ConfigKeySpec describes schema metadata for one dotted configuration key (section.field).
type ConfigKeySpec struct {
	Key             string  `json:"key"`
	Section         string  `json:"section"`
	Field           string  `json:"field"`
	Kind            string  `json:"type"` // "str" | "int" | "bool" | "path"
	Env             string  `json:"env"`
	NativeEnv       *string `json:"native_env"`
	Description     string  `json:"description"`
	Sensitive       bool    `json:"sensitive"`
	Nullable        bool    `json:"nullable"`
	MinValue        *int    `json:"min_value"`
	MaxValue        *int    `json:"max_value"`
	RestartRequired bool    `json:"restart_required"`
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

// Schema is the ordered list of all supported configuration keys (matching Python CONFIG_SCHEMA).
var Schema = []ConfigKeySpec{
	{
		Key:             "server.host",
		Section:         "server",
		Field:           "host",
		Kind:            "str",
		Env:             "SESSIONDEX_HOST",
		Description:     "Bind host for the local HTTP/Web/MCP server",
		RestartRequired: true,
	},
	{
		Key:             "server.port",
		Section:         "server",
		Field:           "port",
		Kind:            "int",
		Env:             "SESSIONDEX_PORT",
		Description:     "Bind port for the local HTTP/Web/MCP server (1-65535)",
		MinValue:        intPtr(1),
		MaxValue:        intPtr(65535),
		RestartRequired: true,
	},
	{
		Key:             "server.scan_interval",
		Section:         "server",
		Field:           "scan_interval",
		Kind:            "int",
		Env:             "SESSIONDEX_SCAN_INTERVAL",
		Description:     "Seconds between background index scans in `serve` (0 disables)",
		MinValue:        intPtr(0),
		RestartRequired: true,
	},
	{
		Key:             "server.token",
		Section:         "server",
		Field:           "token",
		Kind:            "str",
		Env:             "SESSIONDEX_TOKEN",
		Description:     "Optional bearer token protecting REST API, Web UI APIs, and MCP",
		Sensitive:       true,
		Nullable:        true,
		RestartRequired: true,
	},
	{
		Key:             "web.enabled",
		Section:         "web",
		Field:           "enabled",
		Kind:            "bool",
		Env:             "SESSIONDEX_WEB",
		Description:     "Host the embedded local Web UI at /",
		RestartRequired: true,
	},
	{
		Key:             "service.autostart",
		Section:         "service",
		Field:           "autostart",
		Kind:            "bool",
		Env:             "SESSIONDEX_AUTOSTART",
		Description:     "Register platform login autostart service (systemd / launchd / Windows)",
		RestartRequired: false,
	},
	{
		Key:             "stats.large_cache_miss_tokens",
		Section:         "stats",
		Field:           "large_cache_miss_tokens",
		Kind:            "int",
		Env:             "SESSIONDEX_CACHE_MISS_THRESHOLD",
		Description:     "Fresh prompt token threshold to flag a large cache miss event",
		MinValue:        intPtr(0),
		RestartRequired: false,
	},
	{
		Key:             "index.cache_dir",
		Section:         "index",
		Field:           "cache_dir",
		Kind:            "path",
		Env:             "SESSIONDEX_CACHE_DIR",
		Description:     "Cache directory holding index, server state, and logs",
		RestartRequired: true,
	},
	{
		Key:             "index.path",
		Section:         "index",
		Field:           "path",
		Kind:            "path",
		Env:             "SESSIONDEX_INDEX",
		Description:     "Path to the SQLite FTS5 index file",
		RestartRequired: true,
	},
	{
		Key:             "providers.claude",
		Section:         "providers",
		Field:           "claude",
		Kind:            "path",
		Env:             "SESSIONDEX_CLAUDE_DIR",
		NativeEnv:       strPtr("CLAUDE_CONFIG_DIR"),
		Description:     "Claude Code storage directory (~/.claude)",
		RestartRequired: true,
	},
	{
		Key:             "providers.zcode",
		Section:         "providers",
		Field:           "zcode",
		Kind:            "path",
		Env:             "SESSIONDEX_ZCODE_DB",
		Description:     "ZCode SQLite database path (~/.zcode/cli/db/db.sqlite)",
		RestartRequired: true,
	},
	{
		Key:             "providers.kimi",
		Section:         "providers",
		Field:           "kimi",
		Kind:            "path",
		Env:             "SESSIONDEX_KIMI_DIR",
		Description:     "Kimi Code storage directory (~/.kimi-code)",
		RestartRequired: true,
	},
	{
		Key:             "providers.dsh",
		Section:         "providers",
		Field:           "dsh",
		Kind:            "path",
		Env:             "SESSIONDEX_DSH_DIR",
		Description:     "dsh (DeepSeek CLI) storage directory (~/.dsh)",
		RestartRequired: true,
	},
	{
		Key:             "providers.qoder",
		Section:         "providers",
		Field:           "qoder",
		Kind:            "path",
		Env:             "SESSIONDEX_QODER_DIR",
		Description:     "Qoder storage directory (~/.qoder-cn)",
		RestartRequired: true,
	},
	{
		Key:             "providers.opencode",
		Section:         "providers",
		Field:           "opencode",
		Kind:            "path",
		Env:             "SESSIONDEX_OPENCODE_DB",
		NativeEnv:       strPtr("OPENCODE_DB"),
		Description:     "OpenCode SQLite database path",
		RestartRequired: true,
	},
	{
		Key:             "providers.antigravity",
		Section:         "providers",
		Field:           "antigravity",
		Kind:            "path",
		Env:             "SESSIONDEX_ANTIGRAVITY_DIR",
		Description:     "Antigravity (agy) storage directory (~/.gemini/antigravity-cli)",
		RestartRequired: true,
	},
	{
		Key:             "providers.copilot",
		Section:         "providers",
		Field:           "copilot",
		Kind:            "path",
		Env:             "SESSIONDEX_COPILOT_DIR",
		NativeEnv:       strPtr("COPILOT_HOME"),
		Description:     "Copilot CLI / VS Code Copilot storage root (~/.copilot)",
		RestartRequired: true,
	},
	{
		Key:             "archive.dir",
		Section:         "archive",
		Field:           "dir",
		Kind:            "path",
		Env:             "SESSIONDEX_ARCHIVE_DIR",
		Description:     "Primary directory for lossless .sdx session archives",
		RestartRequired: true,
	},
	{
		Key:             "archive.compression_level",
		Section:         "archive",
		Field:           "compression_level",
		Kind:            "int",
		Env:             "SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL",
		Description:     "Zstd compression level for .sdx archive bundles (1-22)",
		MinValue:        intPtr(1),
		MaxValue:        intPtr(22),
		RestartRequired: false,
	},
	{
		Key:             "archive.frame_target_kb",
		Section:         "archive",
		Field:           "frame_target_kb",
		Kind:            "int",
		Env:             "SESSIONDEX_ARCHIVE_FRAME_TARGET_KB",
		Description:     "Target uncompressed Zstd frame size in KiB for O(1) random reads (64-16384)",
		MinValue:        intPtr(64),
		MaxValue:        intPtr(16384),
		RestartRequired: false,
	},
	{
		Key:             "archive.include_antigravity_db",
		Section:         "archive",
		Field:           "include_antigravity_db",
		Kind:            "bool",
		Env:             "SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB",
		Description:     "Include Antigravity native SQLite .db files in .sdx archives (needed only for native agy -r restore)",
		RestartRequired: false,
	},
	{
		Key:             "archive.include_opencode_events",
		Section:         "archive",
		Field:           "include_opencode_events",
		Kind:            "bool",
		Env:             "SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS",
		Description:     "Include OpenCode streaming replay event/event_sequence tables in .sdx archives",
		RestartRequired: false,
	},
	{
		Key:             "archive.include_kimi_server_events",
		Section:         "archive",
		Field:           "include_kimi_server_events",
		Kind:            "bool",
		Env:             "SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS",
		Description:     "Include Kimi server/events SSE replay logs in .sdx archives",
		RestartRequired: false,
	},
	{
		Key:             "archive.index_tool_output_cap",
		Section:         "archive",
		Field:           "index_tool_output_cap",
		Kind:            "int",
		Env:             "SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP",
		Description:     "Max chars of archived tool output indexed into FTS5 (0 inherits TOOL_OUTPUT_CAP)",
		MinValue:        intPtr(0),
		RestartRequired: false,
	},
	{
		Key:             "archive.store_excerpt_cap",
		Section:         "archive",
		Field:           "store_excerpt_cap",
		Kind:            "int",
		Env:             "SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP",
		Description:     "Max chars of archived message text stored as index excerpt (0 inherits TEXT_CAP)",
		MinValue:        intPtr(0),
		RestartRequired: false,
	},
}

// SchemaMap indexes Schema by dotted key name.
var SchemaMap map[string]ConfigKeySpec

func init() {
	SchemaMap = make(map[string]ConfigKeySpec, len(Schema))
	for _, spec := range Schema {
		SchemaMap[spec.Key] = spec
	}
}

// GetKeySpec resolves a dotted config key to its schema spec or returns an error
// wrapping ErrUnknownKey.
func GetKeySpec(key string) (ConfigKeySpec, error) {
	norm := strings.TrimSpace(key)
	spec, ok := SchemaMap[norm]
	if !ok {
		valid := make([]string, len(Schema))
		for i, s := range Schema {
			valid[i] = s.Key
		}
		return ConfigKeySpec{}, fmt.Errorf("%w %q. Valid keys: %s", ErrUnknownKey, key, strings.Join(valid, ", "))
	}
	return spec, nil
}

func parseBool(value any, defaultVal bool) (bool, error) {
	if value == nil {
		return defaultVal, nil
	}
	switch v := value.(type) {
	case bool:
		return v, nil
	case int:
		return v != 0, nil
	case int64:
		return v != 0, nil
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		if s == "" {
			return defaultVal, nil
		}
		if falseStrings[s] {
			return false, nil
		}
		if trueStrings[s] {
			return true, nil
		}
		return false, fmt.Errorf("%w: invalid boolean value %q", ErrInvalidValue, v)
	default:
		s := strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
		if s == "" {
			return defaultVal, nil
		}
		if falseStrings[s] {
			return false, nil
		}
		if trueStrings[s] {
			return true, nil
		}
		return false, fmt.Errorf("%w: invalid boolean value %v", ErrInvalidValue, value)
	}
}

// CoerceConfigValue validates and coerces raw to the typed value for key.
// Returns (nil, nil) for nullable keys (e.g. server.token) when given nil or an
// empty string so callers can cleanly unset them.
func CoerceConfigValue(key string, raw any) (any, error) {
	spec, err := GetKeySpec(key)
	if err != nil {
		return nil, err
	}
	switch spec.Kind {
	case "bool":
		if s, ok := raw.(string); ok && strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("%w: %s requires a boolean value (true/false)", ErrInvalidValue, spec.Key)
		}
		if raw == nil {
			return nil, fmt.Errorf("%w: %s requires a boolean value (true/false)", ErrInvalidValue, spec.Key)
		}
		return parseBool(raw, true)
	case "int":
		if _, isBool := raw.(bool); isBool {
			return nil, fmt.Errorf("%w: %s requires an integer, got boolean %v", ErrInvalidValue, spec.Key, raw)
		}
		var val int
		switch v := raw.(type) {
		case int:
			val = v
		case int64:
			val = int(v)
		case int32:
			val = int(v)
		case float64:
			// JSON numbers decode to float64 when unmarshaled into map[string]any.
			if v != float64(int(v)) {
				return nil, fmt.Errorf("%w: %s requires an integer value, got %v", ErrInvalidValue, spec.Key, raw)
			}
			val = int(v)
		case string:
			s := strings.TrimSpace(v)
			if !intStringRe.MatchString(s) {
				return nil, fmt.Errorf("%w: %s requires an integer value, got %q", ErrInvalidValue, spec.Key, v)
			}
			parsed, err := strconv.Atoi(s)
			if err != nil {
				return nil, fmt.Errorf("%w: %s requires an integer value, got %q", ErrInvalidValue, spec.Key, v)
			}
			val = parsed
		default:
			if raw == nil {
				return nil, fmt.Errorf("%w: %s requires an integer value, got nil", ErrInvalidValue, spec.Key)
			}
			s := strings.TrimSpace(fmt.Sprint(raw))
			if !intStringRe.MatchString(s) {
				return nil, fmt.Errorf("%w: %s requires an integer value, got %v", ErrInvalidValue, spec.Key, raw)
			}
			parsed, err := strconv.Atoi(s)
			if err != nil {
				return nil, fmt.Errorf("%w: %s requires an integer value, got %v", ErrInvalidValue, spec.Key, raw)
			}
			val = parsed
		}
		if spec.MinValue != nil && val < *spec.MinValue {
			return nil, fmt.Errorf("%w: %s must be >= %d, got %d", ErrInvalidValue, spec.Key, *spec.MinValue, val)
		}
		if spec.MaxValue != nil && val > *spec.MaxValue {
			return nil, fmt.Errorf("%w: %s must be <= %d, got %d", ErrInvalidValue, spec.Key, *spec.MaxValue, val)
		}
		return val, nil
	case "str", "path":
		if raw == nil {
			if spec.Nullable {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: %s cannot be empty", ErrInvalidValue, spec.Key)
		}
		s := strings.TrimSpace(fmt.Sprint(raw))
		if s == "" {
			if spec.Nullable {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: %s cannot be empty", ErrInvalidValue, spec.Key)
		}
		return s, nil
	default:
		return nil, fmt.Errorf("%w: unsupported config kind %q", ErrInvalidValue, spec.Kind)
	}
}

// FormatScalar formats a resolved config value as a git-config style scalar string.
func FormatScalar(value any, kind string) string {
	if value == nil {
		return ""
	}
	if b, ok := value.(bool); ok {
		if b {
			return "true"
		}
		return "false"
	}
	if kind == "bool" {
		if b, err := parseBool(value, false); err == nil {
			if b {
				return "true"
			}
			return "false"
		}
	}
	return fmt.Sprint(value)
}
