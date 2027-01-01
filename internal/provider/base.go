// Package provider implements storage adapters for all 8 supported AI coding
// agents: claude, zcode, kimi, dsh, qoder, opencode, antigravity, and copilot.
//
// All external agent storage is accessed strictly read-only.
package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/windviki/sessiondex/internal/model"
)

// ErrNotFound is returned by ReadRaw when a locator's line, request index, or
// record does not exist.
var ErrNotFound = errors.New("record not found")

// MessageWithRaw pairs a normalized MessageRecord with its optional raw
// parsed JSON payload (populated when IterMessages is called with includeRaw=true).
type MessageWithRaw struct {
	Record model.MessageRecord
	Raw    map[string]any
}

// Provider is the common interface implemented by every agent storage adapter.
type Provider interface {
	// Name returns the canonical agent name ("claude", "zcode", ...).
	Name() string
	// Kind returns the storage format family ("jsonl", "jsonl_zst", or "sqlite").
	Kind() string
	// SupportsAppend reports whether incremental appends can resume from a watermark.
	SupportsAppend() bool
	// HasStorage reports whether any storage root for this provider exists on disk.
	HasStorage() bool
	// Discover locates all sessions stored for this agent.
	Discover() ([]model.SessionMeta, error)
	// ScanSource (re)indexes one source file, emitting normalized messages via emit
	// and returning the updated watermark state to persist. ScanSource may enrich
	// fields on session (e.g., Title, Cwd, FirstTS, LastTS, ParentSessionID).
	ScanSource(
		path string,
		session *model.SessionMeta,
		state map[string]any,
		emit func(model.MessageRecord) error,
	) (map[string]any, error)
	// IterMessages reads every message of session in chronological order without
	// applying index truncation caps. When includeRaw is true, Raw carries the
	// underlying parsed JSON record.
	IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error)
	// ReadRaw reads the full original record addressed by loc.
	ReadRaw(loc model.Locator) (map[string]any, error)
	// SourceFingerprint returns (size, mtimeNS) used to detect file changes;
	// SQLite providers fold -wal and -shm sidecar files into this fingerprint.
	SourceFingerprint(path string) (size int64, mtimeNS int64, err error)
}

// CollectMessages is a convenience helper returning just the MessageRecord slice
// from Provider.IterMessages(session, false).
func CollectMessages(p Provider, session model.SessionMeta) ([]model.MessageRecord, error) {
	items, err := p.IterMessages(session, false)
	if err != nil {
		return nil, err
	}
	out := make([]model.MessageRecord, len(items))
	for i, it := range items {
		out[i] = it.Record
	}
	return out, nil
}

// DefaultSourceFingerprint returns the file size and modification timestamp (ns).
func DefaultSourceFingerprint(path string) (int64, int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	return st.Size(), st.ModTime().UnixNano(), nil
}

// StripUTF8BOM removes a leading UTF-8 BOM if present.
func StripUTF8BOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

func boolPtr(v bool) *bool {
	return &v
}

func floatPtr(v float64) *float64 {
	return &v
}

func asPosInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		if x > 0 {
			return x, true
		}
	case int64:
		if x > 0 {
			return int(x), true
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x > 0 {
			return int(x), true
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
			return int(f), true
		}
	}
	return 0, false
}

func asPosFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		if x > 0 {
			return float64(x), true
		}
	case int64:
		if x > 0 {
			return float64(x), true
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x > 0 {
			return x, true
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
			return f, true
		}
	}
	return 0, false
}

func intVal(obj map[string]any, keys ...string) int {
	if obj == nil {
		return 0
	}
	for _, k := range keys {
		if n, ok := asPosInt(obj[k]); ok {
			return n
		}
	}
	return 0
}

func floatVal(obj map[string]any, keys ...string) *float64 {
	if obj == nil {
		return nil
	}
	for _, k := range keys {
		if f, ok := asPosFloat(obj[k]); ok {
			return floatPtr(f)
		}
	}
	return nil
}

func mapField(obj map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		if v, ok := obj[k]; ok && v != nil {
			if m, ok := v.(map[string]any); ok && len(m) > 0 {
				return m
			}
		}
	}
	return nil
}

func hasAnyKey(obj map[string]any, keys ...string) bool {
	for _, k := range keys {
		if _, ok := obj[k]; ok {
			return true
		}
	}
	return false
}

// ParseUsageDict normalizes diverse LLM usage objects (Anthropic, OpenAI,
// DeepSeek, OpenCode, Kimi, Copilot, Gemini) into a canonical UsageStats,
// matching src/sessiondex/provider/base.py:parse_usage_dict.
func ParseUsageDict(usage any, costUSD *float64, inputIncludesCache *bool) *model.UsageStats {
	m, ok := usage.(map[string]any)
	if !ok || m == nil {
		if costUSD != nil && !math.IsNaN(*costUSD) && !math.IsInf(*costUSD, 0) && *costUSD > 0 {
			return model.MakeUsage(model.UsageInput{CostUSD: costUSD})
		}
		return nil
	}

	promptDetails := mapField(m, "prompt_tokens_details", "input_tokens_details", "inputTokensDetails")
	compDetails := mapField(m, "completion_tokens_details", "output_tokens_details", "outputTokensDetails")
	cacheObj, _ := m["cache"].(map[string]any)

	dsHit := intVal(m, "prompt_cache_hit_tokens")
	dsMiss := intVal(m, "prompt_cache_miss_tokens")

	cacheRead := dsHit
	if cacheRead == 0 {
		cacheRead = intVal(
			m,
			"cache_read_input_tokens",
			"cache_read_tokens",
			"cacheReadTokens",
			"inputCacheRead",
			"cached_tokens",
			"cachedTokens",
			"cached_input_tokens",
		)
	}
	if cacheRead == 0 {
		cacheRead = intVal(cacheObj, "read")
	}
	if cacheRead == 0 {
		cacheRead = intVal(promptDetails, "cached_tokens", "cachedTokens", "cache_read_tokens")
	}

	cacheWrite := intVal(
		m,
		"cache_creation_input_tokens",
		"cache_write_input_tokens",
		"cache_write_tokens",
		"cacheWriteTokens",
		"inputCacheCreation",
	)
	if cacheWrite == 0 {
		cacheWrite = intVal(cacheObj, "write")
	}

	reasoning := intVal(m, "reasoning_tokens", "reasoningTokens", "thinking_tokens", "thinkingTokens", "reasoning")
	if reasoning == 0 {
		reasoning = intVal(compDetails, "reasoning_tokens", "reasoningTokens", "thinking_tokens", "thinkingTokens")
	}

	output := intVal(m, "output_tokens", "outputTokens", "completion_tokens", "completionTokens", "output")
	reportedTotal := intVal(m, "total", "total_tokens", "totalTokens")
	rawIn := intVal(m, "input_tokens", "inputTokens", "prompt_tokens", "promptTokens", "inputOther", "input")

	effCost := costUSD
	if effCost == nil {
		effCost = floatVal(m, "cost_usd", "costUSD", "cost", "costUsd")
	}

	if dsHit > 0 || dsMiss > 0 {
		return model.MakeUsage(model.UsageInput{
			UncachedInput:      dsMiss,
			CacheRead:          dsHit,
			CacheWrite:         cacheWrite,
			Output:             output,
			Reasoning:          reasoning,
			CostUSD:            effCost,
			InputIncludesCache: false,
		})
	}

	// OpenCode step-finish keeps reasoning disjoint from output:
	// total == input + cache_read + cache_write + output + reasoning.
	if len(cacheObj) > 0 && reportedTotal > 0 && reasoning > 0 &&
		rawIn+cacheRead+cacheWrite+output+reasoning == reportedTotal {
		output += reasoning
	}

	var includesCache bool
	if inputIncludesCache != nil {
		includesCache = *inputIncludesCache
	} else if hasAnyKey(
		m,
		"cache_read_input_tokens",
		"cache_creation_input_tokens",
		"inputOther",
		"inputCacheRead",
		"inputCacheCreation",
	) || len(cacheObj) > 0 {
		includesCache = false
	} else if hasAnyKey(
		m,
		"prompt_tokens",
		"promptTokens",
		"prompt_tokens_details",
		"input_tokens_details",
	) {
		includesCache = true
	} else {
		ptype := strings.ToLower(asString(m["providerType"]))
		includesCache = ptype == "openai"
	}

	in := model.UsageInput{
		CacheRead:          cacheRead,
		CacheWrite:         cacheWrite,
		Output:             output,
		Reasoning:          reasoning,
		CostUSD:            effCost,
		InputIncludesCache: includesCache,
	}
	if includesCache {
		in.TotalInput = rawIn
	} else {
		in.UncachedInput = rawIn
	}
	return model.MakeUsage(in)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func unquotePercent(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	if decoded, err := url.PathUnescape(s); err == nil {
		return decoded
	}
	// Permissive byte-by-byte fallback matching Python urllib.parse.unquote.
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if hi, ok1 := fromHex(s[i+1]); ok1 {
				if lo, ok2 := fromHex(s[i+2]); ok2 {
					out = append(out, (hi<<4)|lo)
					i += 2
					continue
				}
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

func fromHex(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// FileURIPath converts a file:// URI into a usable POSIX, Windows-drive, or UNC
// path with Unicode NFC normalization for non-ASCII characters (matching
// src/sessiondex/provider/base.py:file_uri_path).
func FileURIPath(value any) string {
	raw, ok := value.(string)
	if !ok || len(raw) < 7 || !strings.EqualFold(raw[:7], "file://") {
		return ""
	}
	// Parse manually after "file://" to match Python urlsplit semantics even
	// for Windows drive-letter authorities like file://C:/Users/Alice/Proj.
	rest := raw[7:]
	// Strip fragment (#...) and query (?...) first.
	if idx := strings.IndexAny(rest, "?#"); idx >= 0 {
		rest = rest[:idx]
	}
	var netloc, path string
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		netloc = rest[:idx]
		path = rest[idx:]
	} else {
		netloc = rest
		path = ""
	}
	path = unquotePercent(path)
	if path != "" && !isASCII(path) {
		path = norm.NFC.String(path)
	}
	if netloc != "" && !strings.EqualFold(netloc, "localhost") {
		nl := unquotePercent(netloc)
		if nl != "" && !isASCII(nl) {
			nl = norm.NFC.String(nl)
		}
		if len(nl) == 2 && isASCIILetter(nl[0]) && nl[1] == ':' {
			return nl + path
		}
		return "//" + nl + path
	}
	if len(path) >= 3 && path[0] == '/' && isASCIILetter(path[1]) && path[2] == ':' {
		path = path[1:]
	}
	return path
}

// ParseISOMS parses an ISO-8601 timestamp string or epoch-millisecond number
// into epoch milliseconds, returning 0 on invalid or empty input.
func ParseISOMS(value any) int64 {
	if value == nil {
		return 0
	}
	switch x := value.(type) {
	case bool:
		return 0
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return int64(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
		return 0
	}
	s := strings.TrimSpace(fmt.Sprint(value))
	if s == "" {
		return 0
	}
	if isAllDigits(s) {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	}
	if strings.HasSuffix(s, "Z") || strings.HasSuffix(s, "z") {
		s = s[:len(s)-1] + "+00:00"
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC().UnixMilli()
		}
	}
	return 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

var inputPriorityKeys = []string{
	"command",
	"cmd",
	"file_path",
	"filePath",
	"path",
	"pattern",
	"url",
	"query",
	"prompt",
	"name",
	"description",
}

func isTruthy(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func marshalCompactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// SummarizeInput returns a short whitespace-collapsed summary of a tool call
// input, matching src/sessiondex/provider/base.py:summarize_input.
func SummarizeInput(raw any, capOverride ...int) string {
	if raw == nil {
		return ""
	}
	capVal := model.EffectiveToolInputSummaryCap()
	if len(capOverride) > 0 {
		capVal = capOverride[0]
	}

	var text string
	switch x := raw.(type) {
	case string:
		text = x
	case map[string]any:
		found := false
		for _, key := range inputPriorityKeys {
			if val, ok := x[key]; ok && isTruthy(val) {
				text = formatScalar(val)
				found = true
				break
			}
		}
		if !found {
			text = marshalCompactJSON(x)
		}
	default:
		text = marshalCompactJSON(x)
	}
	text = collapseWhitespace(text)
	if capVal > 0 {
		return model.Truncate(text, capVal)
	}
	return text
}

func collapseWhitespace(s string) string {
	fields := strings.FieldsFunc(s, unicode.IsSpace)
	return strings.Join(fields, " ")
}

func formatScalar(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) && !math.IsNaN(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

// ExtractText concatenates text blocks from a content array or passes through
// a plain string (matching src/sessiondex/provider/base.py:first_text).
func ExtractText(blocks any, textKey ...string) string {
	key := "text"
	if len(textKey) > 0 && textKey[0] != "" {
		key = textKey[0]
	}
	switch x := blocks.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, block := range x {
			switch b := block.(type) {
			case string:
				if b != "" {
					parts = append(parts, b)
				}
			case map[string]any:
				if s, ok := b[key].(string); ok && s != "" {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// FirstText is an alias for ExtractText matching Python's base.first_text name.
func FirstText(blocks any, textKey ...string) string {
	return ExtractText(blocks, textKey...)
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return formatScalar(v)
}

func asBool(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	default:
		return true
	}
}

func stateInt64(state map[string]any, key string) int64 {
	if state == nil {
		return 0
	}
	v, ok := state[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	default:
		return 0
	}
}

func stateInt(state map[string]any, key string) int {
	return int(stateInt64(state, key))
}

func stateString(state map[string]any, key string) string {
	if state == nil {
		return ""
	}
	v, ok := state[key]
	if !ok || v == nil {
		return ""
	}
	return asString(v)
}

func stateBool(state map[string]any, key string) bool {
	if state == nil {
		return false
	}
	return asBool(state[key])
}

func capToolOutput(output string, forIndex bool) string {
	if !forIndex {
		return output
	}
	if capVal := model.EffectiveToolOutputIndexCap(); capVal > 0 {
		return model.Truncate(output, capVal)
	}
	return output
}

func pathExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func isDir(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func isFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// toolRef points to a ToolCall stored inside a heap-allocated MessageRecord's
// Tools slice without taking a direct element pointer that could dangle if the
// slice is appended to later.
type toolRef struct {
	rec *model.MessageRecord
	idx int
}

func (r toolRef) get() *model.ToolCall {
	if r.rec == nil || r.idx < 0 || r.idx >= len(r.rec.Tools) {
		return nil
	}
	return &r.rec.Tools[r.idx]
}
