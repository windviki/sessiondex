// Package model defines the normalized data model, constants, caps, locators,
// mount metadata, and archive error types shared across all sessiondex packages.
package model

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Build metadata (overridable via -ldflags "-X github.com/windviki/sessiondex/internal/model.Version=...").
var (
	Version = "1.0.0-dev"
	Commit  = ""
	Date    = ""
)

// Agents lists all supported AI coding agents in canonical order.
var Agents = []string{
	"claude",
	"zcode",
	"kimi",
	"dsh",
	"qoder",
	"opencode",
	"antigravity",
	"copilot",
}

// IsValidAgent reports whether name is one of the supported agent identifiers.
func IsValidAgent(name string) bool {
	for _, a := range Agents {
		if a == name {
			return true
		}
	}
	return false
}

// Default cap values matching src/sessiondex/model.py.
const (
	DefaultTextCap              = 2048
	DefaultReasoningCap         = 1024
	DefaultToolInputSummaryCap  = 200
	DefaultToolInputCap         = DefaultToolInputSummaryCap
	DefaultToolOutputPreviewCap = 1000
	DefaultToolOutputIndexCap   = 65536
	DefaultToolOutputCap        = DefaultToolOutputIndexCap
	DefaultLargeCacheMissTokens = 20000
)

// Runtime cap variables initialized from SESSIONDEX_* environment variables.
// They remain mutable so tests can override them directly or via env + ReloadCapsFromEnv.
var (
	TextCap              = DefaultTextCap
	ReasoningCap         = DefaultReasoningCap
	ToolInputSummaryCap  = DefaultToolInputSummaryCap
	ToolOutputPreviewCap = DefaultToolOutputPreviewCap
	ToolOutputIndexCap   = DefaultToolOutputIndexCap
	LargeCacheMissTokens = DefaultLargeCacheMissTokens
)

func init() {
	ReloadCapsFromEnv()
}

// CapEnv parses an integer environment variable, returning defaultVal when unset
// or not a valid integer (matching Python model._cap_env).
func CapEnv(name string, defaultVal int) int {
	raw, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return defaultVal
	}
	return v
}

// ReloadCapsFromEnv refreshes all package-level cap variables from the current
// process environment.
func ReloadCapsFromEnv() {
	TextCap = CapEnv("SESSIONDEX_TEXT_CAP", DefaultTextCap)
	ReasoningCap = CapEnv("SESSIONDEX_REASONING_CAP", DefaultReasoningCap)
	ToolInputSummaryCap = CapEnv("SESSIONDEX_TOOL_INPUT_CAP", DefaultToolInputSummaryCap)
	ToolOutputPreviewCap = CapEnv("SESSIONDEX_TOOL_OUTPUT_PREVIEW_CAP", DefaultToolOutputPreviewCap)
	ToolOutputIndexCap = CapEnv("SESSIONDEX_TOOL_OUTPUT_CAP", DefaultToolOutputIndexCap)
	LargeCacheMissTokens = CapEnv("SESSIONDEX_CACHE_MISS_THRESHOLD", DefaultLargeCacheMissTokens)
}

// EffectiveTextCap returns the active text storage cap, honoring SESSIONDEX_TEXT_CAP if set.
func EffectiveTextCap() int {
	return CapEnv("SESSIONDEX_TEXT_CAP", TextCap)
}

// EffectiveReasoningCap returns the active reasoning storage cap, honoring SESSIONDEX_REASONING_CAP if set.
func EffectiveReasoningCap() int {
	return CapEnv("SESSIONDEX_REASONING_CAP", ReasoningCap)
}

// EffectiveToolInputSummaryCap returns the active tool input summary cap, honoring SESSIONDEX_TOOL_INPUT_CAP if set.
func EffectiveToolInputSummaryCap() int {
	return CapEnv("SESSIONDEX_TOOL_INPUT_CAP", ToolInputSummaryCap)
}

// EffectiveToolOutputPreviewCap returns the active tool output preview cap, honoring SESSIONDEX_TOOL_OUTPUT_PREVIEW_CAP if set.
func EffectiveToolOutputPreviewCap() int {
	return CapEnv("SESSIONDEX_TOOL_OUTPUT_PREVIEW_CAP", ToolOutputPreviewCap)
}

// EffectiveToolOutputIndexCap returns the active tool output index cap, honoring SESSIONDEX_TOOL_OUTPUT_CAP if set.
func EffectiveToolOutputIndexCap() int {
	return CapEnv("SESSIONDEX_TOOL_OUTPUT_CAP", ToolOutputIndexCap)
}

// EffectiveLargeCacheMissTokens returns the active large cache miss threshold,
// honoring SESSIONDEX_CACHE_MISS_THRESHOLD if set.
func EffectiveLargeCacheMissTokens() int {
	return CapEnv("SESSIONDEX_CACHE_MISS_THRESHOLD", LargeCacheMissTokens)
}

// RoundFloat rounds val to decimals fractional digits using round-half-to-even
// semantics (matching Python's built-in round()).
func RoundFloat(val float64, decimals int) float64 {
	if decimals <= 0 {
		return math.RoundToEven(val)
	}
	pow := math.Pow10(decimals)
	return math.RoundToEven(val*pow) / pow
}

// Truncate returns at most maxChars Unicode runes of s. When maxChars <= 0 or
// s is already within the limit, s is returned unchanged.
func Truncate(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i]
		}
		count++
	}
	return s
}

// Clip truncates s to maxChars Unicode runes and appends a truncation note
// matching Python exporter._clip when clipped.
func Clip(s string, maxChars int) (string, bool) {
	if s == "" || maxChars <= 0 {
		return s, false
	}
	total := utf8.RuneCountInString(s)
	if total <= maxChars {
		return s, false
	}
	head := Truncate(s, maxChars)
	return fmt.Sprintf("%s\n… [truncated %d chars]", head, total-maxChars), true
}

// EstimateTokens returns a lightweight deterministic token estimate for text
// (approximately 1 token per CJK rune and 1 token per 4 non-CJK runes).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	cjk := 0
	other := 0
	for _, r := range text {
		if r >= 0x2E80 && ((r <= 0x9FFF) || (r >= 0xAC00 && r <= 0xD7AF) || (r >= 0xF900 && r <= 0xFAFF) || (r >= 0xFF00 && r <= 0xFFEF) || (r >= 0x20000 && r <= 0x2EBE0)) {
			cjk++
		} else {
			other++
		}
	}
	est := cjk + (other+3)/4
	if est < 1 {
		return 1
	}
	return est
}

// UsageStats holds normalized per-message LLM token & native cost telemetry.
type UsageStats struct {
	InputTokens      int      `json:"input_tokens"`
	FreshInputTokens int      `json:"fresh_input_tokens"`
	CacheReadTokens  int      `json:"cache_read_tokens"`
	CacheWriteTokens int      `json:"cache_write_tokens"`
	OutputTokens     int      `json:"output_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

// TotalTokens returns input_tokens + output_tokens.
func (u UsageStats) TotalTokens() int {
	return u.InputTokens + u.OutputTokens
}

// CacheHitRate returns cache_read_tokens / input_tokens rounded to 4 decimals,
// or nil when input_tokens <= 0.
func (u UsageStats) CacheHitRate() *float64 {
	if u.InputTokens <= 0 {
		return nil
	}
	rate := RoundFloat(float64(u.CacheReadTokens)/float64(u.InputTokens), 4)
	return &rate
}

// HasData reports whether any token counter or positive cost is present.
func (u UsageStats) HasData() bool {
	return u.InputTokens != 0 ||
		u.FreshInputTokens != 0 ||
		u.CacheReadTokens != 0 ||
		u.CacheWriteTokens != 0 ||
		u.OutputTokens != 0 ||
		u.ReasoningTokens != 0 ||
		(u.CostUSD != nil && *u.CostUSD > 0)
}

// Add accumulates other into u in place (matching Python UsageStats.add).
func (u *UsageStats) Add(other *UsageStats) {
	if u == nil || other == nil {
		return
	}
	u.InputTokens += other.InputTokens
	u.FreshInputTokens += other.FreshInputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
	u.OutputTokens += other.OutputTokens
	u.ReasoningTokens += other.ReasoningTokens
	if other.CostUSD != nil && *other.CostUSD > 0 {
		base := 0.0
		if u.CostUSD != nil {
			base = *u.CostUSD
		}
		sum := RoundFloat(base+*other.CostUSD, 8)
		u.CostUSD = &sum
	}
}

// Clone returns a deep copy of u, or nil if u is nil.
func (u *UsageStats) Clone() *UsageStats {
	if u == nil {
		return nil
	}
	cp := *u
	if u.CostUSD != nil {
		v := *u.CostUSD
		cp.CostUSD = &v
	}
	return &cp
}

// ToMap converts UsageStats to the exact JSON map shape produced by Python UsageStats.to_dict().
func (u UsageStats) ToMap() map[string]any {
	out := map[string]any{
		"input_tokens":       u.InputTokens,
		"fresh_input_tokens": u.FreshInputTokens,
		"cache_read_tokens":  u.CacheReadTokens,
		"cache_write_tokens": u.CacheWriteTokens,
		"output_tokens":      u.OutputTokens,
		"total_tokens":       u.TotalTokens(),
	}
	if u.ReasoningTokens != 0 {
		out["reasoning_tokens"] = u.ReasoningTokens
	}
	if rate := u.CacheHitRate(); rate != nil {
		out["cache_hit_rate"] = *rate
	}
	if u.CostUSD != nil && *u.CostUSD > 0 {
		out["cost_usd"] = RoundFloat(*u.CostUSD, 6)
	}
	return out
}

type usageStatsJSON struct {
	InputTokens      int      `json:"input_tokens"`
	FreshInputTokens int      `json:"fresh_input_tokens"`
	CacheReadTokens  int      `json:"cache_read_tokens"`
	CacheWriteTokens int      `json:"cache_write_tokens"`
	OutputTokens     int      `json:"output_tokens"`
	TotalTokens      int      `json:"total_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens,omitempty"`
	CacheHitRate     *float64 `json:"cache_hit_rate,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

// MarshalJSON encodes UsageStats with computed total_tokens, optional
// cache_hit_rate, and 6-decimal rounded cost_usd matching Python to_dict().
func (u UsageStats) MarshalJSON() ([]byte, error) {
	wire := usageStatsJSON{
		InputTokens:      u.InputTokens,
		FreshInputTokens: u.FreshInputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		OutputTokens:     u.OutputTokens,
		TotalTokens:      u.TotalTokens(),
		ReasoningTokens:  u.ReasoningTokens,
		CacheHitRate:     u.CacheHitRate(),
	}
	if u.CostUSD != nil && *u.CostUSD > 0 {
		c := RoundFloat(*u.CostUSD, 6)
		wire.CostUSD = &c
	}
	return json.Marshal(wire)
}

// UsageInput describes raw provider counters passed to MakeUsage / NormalizeUsage.
type UsageInput struct {
	UncachedInput      int
	TotalInput         int
	CacheRead          int
	CacheWrite         int
	Output             int
	Reasoning          int
	CostUSD            *float64
	InputIncludesCache bool
}

// MakeUsage builds a canonical UsageStats from either Anthropic-style (disjoint
// uncached + cache_read + cache_write) or OpenAI-style (total prompt includes
// cache_read) counters. Returns nil if no usage data is present.
func MakeUsage(in UsageInput) *UsageStats {
	uncached := max(0, in.UncachedInput)
	totIn := max(0, in.TotalInput)
	cRead := max(0, in.CacheRead)
	cWrite := max(0, in.CacheWrite)
	outTok := max(0, in.Output)
	reasTok := max(0, in.Reasoning)

	var cost *float64
	if in.CostUSD != nil && !math.IsNaN(*in.CostUSD) && !math.IsInf(*in.CostUSD, 0) && *in.CostUSD > 0 {
		v := *in.CostUSD
		cost = &v
	}

	var fresh, effTotal int
	if in.InputIncludesCache {
		effTotal = max(totIn, cRead+cWrite)
		fresh = max(effTotal-cRead, cWrite)
		effTotal = fresh + cRead
	} else {
		baseUncached := uncached
		if baseUncached == 0 {
			baseUncached = totIn
		}
		fresh = baseUncached + cWrite
		effTotal = fresh + cRead
	}

	stats := &UsageStats{
		InputTokens:      effTotal,
		FreshInputTokens: fresh,
		CacheReadTokens:  cRead,
		CacheWriteTokens: cWrite,
		OutputTokens:     outTok,
		ReasoningTokens:  reasTok,
		CostUSD:          cost,
	}
	if !stats.HasData() {
		return nil
	}
	return stats
}

// NormalizeUsage is an alias for MakeUsage.
func NormalizeUsage(in UsageInput) *UsageStats {
	return MakeUsage(in)
}

// MergeUsage returns a new UsageStats combining a and b without mutating either.
// Returns nil if both inputs are nil or empty.
func MergeUsage(a, b *UsageStats) *UsageStats {
	if a == nil && b == nil {
		return nil
	}
	out := &UsageStats{}
	if a != nil {
		out.Add(a)
	}
	if b != nil {
		out.Add(b)
	}
	if !out.HasData() {
		return nil
	}
	return out
}

// IsLargeCacheMiss reports whether a single LLM call incurred a large cache miss
// (fresh_input_tokens >= threshold and cache_read_tokens / input_tokens < 0.5).
// Optional threshold overrides EffectiveLargeCacheMissTokens().
func IsLargeCacheMiss(inputTokens, freshInputTokens, cacheReadTokens int, threshold ...int) bool {
	thr := EffectiveLargeCacheMissTokens()
	if len(threshold) > 0 {
		thr = threshold[0]
	}
	if thr <= 0 || inputTokens <= 0 || freshInputTokens < thr {
		return false
	}
	return (float64(cacheReadTokens) / float64(inputTokens)) < 0.5
}

// UsageSummary is the canonical rollup JSON shape used for session, model,
// agent, and subagent usage aggregates (matching Python index.usage_summary_dict).
type UsageSummary struct {
	InputTokens          int      `json:"input_tokens"`
	FreshInputTokens     int      `json:"fresh_input_tokens"`
	CacheReadTokens      int      `json:"cache_read_tokens"`
	CacheWriteTokens     int      `json:"cache_write_tokens"`
	OutputTokens         int      `json:"output_tokens"`
	ReasoningTokens      int      `json:"reasoning_tokens"`
	TotalTokens          int      `json:"total_tokens"`
	CacheHitRate         *float64 `json:"cache_hit_rate"`
	LargeCacheMisses     int      `json:"large_cache_misses"`
	LargeCacheMissTokens int      `json:"large_cache_miss_tokens"`
	CostUSD              *float64 `json:"cost_usd"`
	HasUsage             bool     `json:"has_usage"`
}

// NewUsageSummary computes a canonical UsageSummary rollup.
func NewUsageSummary(
	inputTokens, freshInputTokens, cacheReadTokens, cacheWriteTokens,
	outputTokens, reasoningTokens int,
	costUSD *float64,
	largeCacheMisses, largeCacheMissTokens int,
) UsageSummary {
	total := inputTokens + outputTokens
	var hitRate *float64
	if inputTokens > 0 {
		r := RoundFloat(float64(cacheReadTokens)/float64(inputTokens), 4)
		hitRate = &r
	}
	var cost *float64
	if costUSD != nil && *costUSD > 0 {
		c := RoundFloat(*costUSD, 6)
		cost = &c
	}
	return UsageSummary{
		InputTokens:          inputTokens,
		FreshInputTokens:     freshInputTokens,
		CacheReadTokens:      cacheReadTokens,
		CacheWriteTokens:     cacheWriteTokens,
		OutputTokens:         outputTokens,
		ReasoningTokens:      reasoningTokens,
		TotalTokens:          total,
		CacheHitRate:         hitRate,
		LargeCacheMisses:     largeCacheMisses,
		LargeCacheMissTokens: largeCacheMissTokens,
		CostUSD:              cost,
		HasUsage:             total != 0 || cacheReadTokens != 0 || cacheWriteTokens != 0 || reasoningTokens != 0 || cost != nil,
	}
}

// ToolCall represents a single tool invocation on an assistant message.
// Output, Input, CallID, and IsError are reader/indexer-only fields and are
// intentionally omitted from default JSON serialization (matching Python model.py).
type ToolCall struct {
	Name          string `json:"name"`
	InputSummary  string `json:"input_summary"`
	ResultPreview string `json:"result_preview,omitempty"`
	Output        string `json:"-"`
	Input         any    `json:"-"`
	CallID        string `json:"-"`
	IsError       bool   `json:"-"`
}

// MessageRecord is one user or assistant message, normalized across agent formats.
type MessageRecord struct {
	Agent       string           `json:"agent"`
	SessionID   string           `json:"session_id"`
	TSMs        int64            `json:"ts_ms"`
	Role        string           `json:"role"`
	Text        string           `json:"text"`
	Reasoning   string           `json:"reasoning"`
	Tools       []ToolCall       `json:"tools"`
	ToolResults []map[string]any `json:"tool_results"`
	Locator     Locator          `json:"locator"`
	Subagent    bool             `json:"subagent"`
	SubagentID  string           `json:"subagent_id,omitempty"`
	Cwd         string           `json:"cwd"`
	Model       string           `json:"model"`
	Usage       *UsageStats      `json:"usage,omitempty"`
}

// MessageKey returns the unique per-message key used in the SQLite messages table
// (matching Python index.message_key).
func (m MessageRecord) MessageKey() string {
	switch m.Locator.Kind {
	case LocatorKindSDX:
		sid := m.Locator.SessionID
		if sid == "" {
			sid = m.SessionID
		}
		return fmt.Sprintf("sdx:%s:%s:%d", m.Agent, sid, m.Locator.Seq)
	case LocatorKindSQLite:
		return fmt.Sprintf("%s:%s", m.Agent, m.Locator.MessageID)
	default:
		return fmt.Sprintf("%s:%d", m.Locator.Path, m.Locator.Line)
	}
}

type messageRecordWire struct {
	Agent       string           `json:"agent"`
	SessionID   string           `json:"session_id"`
	TSMs        int64            `json:"ts_ms"`
	Role        string           `json:"role"`
	Text        string           `json:"text"`
	Reasoning   string           `json:"reasoning"`
	Tools       []ToolCall       `json:"tools"`
	ToolResults []map[string]any `json:"tool_results"`
	Locator     Locator          `json:"locator"`
	Subagent    bool             `json:"subagent"`
	SubagentID  string           `json:"subagent_id,omitempty"`
	Cwd         string           `json:"cwd"`
	Model       string           `json:"model"`
	Usage       *UsageStats      `json:"usage,omitempty"`
}

// MarshalJSON encodes MessageRecord with exact parity to Python MessageRecord.to_dict(),
// emitting empty slices as [] rather than null and omitting empty usage.
func (m MessageRecord) MarshalJSON() ([]byte, error) {
	tools := m.Tools
	if tools == nil {
		tools = []ToolCall{}
	}
	results := m.ToolResults
	if results == nil {
		results = []map[string]any{}
	}
	var usage *UsageStats
	if m.Usage != nil && m.Usage.HasData() {
		usage = m.Usage
	}
	return json.Marshal(messageRecordWire{
		Agent:       m.Agent,
		SessionID:   m.SessionID,
		TSMs:        m.TSMs,
		Role:        m.Role,
		Text:        m.Text,
		Reasoning:   m.Reasoning,
		Tools:       tools,
		ToolResults: results,
		Locator:     m.Locator,
		Subagent:    m.Subagent,
		SubagentID:  m.SubagentID,
		Cwd:         m.Cwd,
		Model:       m.Model,
		Usage:       usage,
	})
}

// ToMap converts MessageRecord into a map matching Python MessageRecord.to_dict().
func (m MessageRecord) ToMap() map[string]any {
	tools := make([]map[string]any, 0, len(m.Tools))
	for _, t := range m.Tools {
		entry := map[string]any{
			"name":          t.Name,
			"input_summary": t.InputSummary,
		}
		if t.ResultPreview != "" {
			entry["result_preview"] = t.ResultPreview
		}
		tools = append(tools, entry)
	}
	results := m.ToolResults
	if results == nil {
		results = []map[string]any{}
	}
	out := map[string]any{
		"agent":        m.Agent,
		"session_id":   m.SessionID,
		"ts_ms":        m.TSMs,
		"role":         m.Role,
		"text":         m.Text,
		"reasoning":    m.Reasoning,
		"tools":        tools,
		"tool_results": results,
		"locator":      m.Locator.ToMap(),
		"subagent":     m.Subagent,
		"cwd":          m.Cwd,
		"model":        m.Model,
	}
	if m.SubagentID != "" {
		out["subagent_id"] = m.SubagentID
	}
	if m.Usage != nil && m.Usage.HasData() {
		out["usage"] = m.Usage.ToMap()
	}
	return out
}

// SessionMeta represents a conversation session discovered on disk or in an archive.
type SessionMeta struct {
	Agent           string   `json:"agent"`
	SessionID       string   `json:"session_id"`
	Title           string   `json:"title"`
	Cwd             string   `json:"cwd"`
	FilePath        string   `json:"file_path"`
	FirstTS         int64    `json:"first_ts"`
	LastTS          int64    `json:"last_ts"`
	Subagent        bool     `json:"subagent"`
	ParentSessionID string   `json:"parent_session_id,omitempty"`
	Sources         []string `json:"sources"`
	Storage         string   `json:"storage,omitempty"`
	ArchiveMount    string   `json:"archive_mount,omitempty"`
	ArchiveRelpath  string   `json:"archive_relpath,omitempty"`
	ArchivedAt      int64    `json:"archived_at,omitempty"`
	SourceHost      string   `json:"source_host,omitempty"`
	RootSessionID   string   `json:"root_session_id,omitempty"`
	ContentSHA256   string   `json:"content_sha256,omitempty"`
}

// EffectiveStorage returns Storage, defaulting to "live" when empty.
func (s SessionMeta) EffectiveStorage() string {
	if s.Storage == "" {
		return "live"
	}
	return s.Storage
}

type sessionMetaWire struct {
	Agent           string   `json:"agent"`
	SessionID       string   `json:"session_id"`
	Title           string   `json:"title"`
	Cwd             string   `json:"cwd"`
	FilePath        string   `json:"file_path"`
	FirstTS         int64    `json:"first_ts"`
	LastTS          int64    `json:"last_ts"`
	Subagent        bool     `json:"subagent"`
	ParentSessionID string   `json:"parent_session_id,omitempty"`
	Sources         []string `json:"sources"`
	Storage         string   `json:"storage,omitempty"`
	ArchiveMount    string   `json:"archive_mount,omitempty"`
	ArchiveRelpath  string   `json:"archive_relpath,omitempty"`
	ArchivedAt      int64    `json:"archived_at,omitempty"`
	SourceHost      string   `json:"source_host,omitempty"`
	RootSessionID   string   `json:"root_session_id,omitempty"`
	ContentSHA256   string   `json:"content_sha256,omitempty"`
}

// MarshalJSON encodes SessionMeta with exact parity to Python SessionMeta.to_dict(),
// emitting empty Sources as [] and omitting Storage when it is "" or "live".
func (s SessionMeta) MarshalJSON() ([]byte, error) {
	sources := s.Sources
	if sources == nil {
		sources = []string{}
	}
	storage := s.Storage
	if storage == "live" {
		storage = ""
	}
	return json.Marshal(sessionMetaWire{
		Agent:           s.Agent,
		SessionID:       s.SessionID,
		Title:           s.Title,
		Cwd:             s.Cwd,
		FilePath:        s.FilePath,
		FirstTS:         s.FirstTS,
		LastTS:          s.LastTS,
		Subagent:        s.Subagent,
		ParentSessionID: s.ParentSessionID,
		Sources:         sources,
		Storage:         storage,
		ArchiveMount:    s.ArchiveMount,
		ArchiveRelpath:  s.ArchiveRelpath,
		ArchivedAt:      s.ArchivedAt,
		SourceHost:      s.SourceHost,
		RootSessionID:   s.RootSessionID,
		ContentSHA256:   s.ContentSHA256,
	})
}

// UnmarshalJSON decodes SessionMeta and defaults Storage to "live" when omitted.
func (s *SessionMeta) UnmarshalJSON(data []byte) error {
	var wire sessionMetaWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*s = SessionMeta{
		Agent:           wire.Agent,
		SessionID:       wire.SessionID,
		Title:           wire.Title,
		Cwd:             wire.Cwd,
		FilePath:        wire.FilePath,
		FirstTS:         wire.FirstTS,
		LastTS:          wire.LastTS,
		Subagent:        wire.Subagent,
		ParentSessionID: wire.ParentSessionID,
		Sources:         wire.Sources,
		Storage:         wire.Storage,
		ArchiveMount:    wire.ArchiveMount,
		ArchiveRelpath:  wire.ArchiveRelpath,
		ArchivedAt:      wire.ArchivedAt,
		SourceHost:      wire.SourceHost,
		RootSessionID:   wire.RootSessionID,
		ContentSHA256:   wire.ContentSHA256,
	}
	if s.Storage == "" {
		s.Storage = "live"
	}
	return nil
}

// ToMap converts SessionMeta into a map matching Python SessionMeta.to_dict().
func (s SessionMeta) ToMap() map[string]any {
	sources := s.Sources
	if sources == nil {
		sources = []string{}
	}
	out := map[string]any{
		"agent":      s.Agent,
		"session_id": s.SessionID,
		"title":      s.Title,
		"cwd":        s.Cwd,
		"file_path":  s.FilePath,
		"first_ts":   s.FirstTS,
		"last_ts":    s.LastTS,
		"subagent":   s.Subagent,
		"sources":    sources,
	}
	if s.ParentSessionID != "" {
		out["parent_session_id"] = s.ParentSessionID
	}
	if s.Storage != "" && s.Storage != "live" {
		out["storage"] = s.Storage
	}
	if s.ArchiveMount != "" {
		out["archive_mount"] = s.ArchiveMount
	}
	if s.ArchiveRelpath != "" {
		out["archive_relpath"] = s.ArchiveRelpath
	}
	if s.ArchivedAt != 0 {
		out["archived_at"] = s.ArchivedAt
	}
	if s.SourceHost != "" {
		out["source_host"] = s.SourceHost
	}
	if s.RootSessionID != "" {
		out["root_session_id"] = s.RootSessionID
	}
	if s.ContentSHA256 != "" {
		out["content_sha256"] = s.ContentSHA256
	}
	return out
}

// ArchiveMount describes a configured or probed .sdx archive root volume.
// Placed in internal/model so config, index, reader, and archive share it
// without circular imports.
type ArchiveMount struct {
	MountID    string `json:"mount_id"`
	Label      string `json:"label"`
	RootPath   string `json:"root_path"`
	Removable  bool   `json:"removable"`
	Online     bool   `json:"online"`
	Primary    bool   `json:"primary"`
	LastSeenTS int64  `json:"last_seen_ts,omitempty"`
}
