package index

import (
	"errors"

	"github.com/windviki/sessiondex/internal/model"
)

// Sentinel errors returned by Index methods.
var (
	ErrReadOnly         = errors.New("index opened read-only")
	ErrAmbiguousSession = errors.New("ambiguous session identifier")
)

// openConfig holds resolved options passed to Open.
type openConfig struct {
	readOnly             bool
	busyTimeoutMs        int
	textCap              int // 0 => model.EffectiveTextCap()
	reasoningCap         int // 0 => model.EffectiveReasoningCap()
	toolInputCap         int // 0 => model.EffectiveToolInputSummaryCap()
	toolOutputCap        int // -1 => model.EffectiveToolOutputIndexCap(); 0 => unlimited when explicitly set
	toolOutputCapSet     bool
	toolOutputPreviewCap int // 0 => model.EffectiveToolOutputPreviewCap()
	cacheMissThreshold   int // -1 => model.EffectiveLargeCacheMissTokens()
	cacheMissSet         bool
	storeExcerptCap      int // thin-index default text excerpt cap (0 => inherit)
	indexToolOutputCap   int // thin-index default tool output cap (0 => inherit)
}

func defaultOpenConfig() openConfig {
	return openConfig{
		busyTimeoutMs:      5000,
		toolOutputCap:      -1,
		cacheMissThreshold: -1,
	}
}

// Option configures Open behavior.
type Option func(*openConfig)

// WithReadOnly opens the SQLite index strictly read-only (no creation, no schema migration).
func WithReadOnly(ro bool) Option {
	return func(c *openConfig) { c.readOnly = ro }
}

// WithBusyTimeoutMs sets SQLite PRAGMA busy_timeout in milliseconds (default 5000).
func WithBusyTimeoutMs(ms int) Option {
	return func(c *openConfig) {
		if ms > 0 {
			c.busyTimeoutMs = ms
		}
	}
}

// WithTextCap overrides the default stored message text excerpt cap.
func WithTextCap(n int) Option {
	return func(c *openConfig) { c.textCap = n }
}

// WithStoreExcerptCap sets the thin-index message excerpt cap (0 inherits TextCap).
func WithStoreExcerptCap(n int) Option {
	return func(c *openConfig) { c.storeExcerptCap = n }
}

// WithReasoningCap overrides the default stored reasoning excerpt cap.
func WithReasoningCap(n int) Option {
	return func(c *openConfig) { c.reasoningCap = n }
}

// WithToolInputCap overrides the default tool input summary cap.
func WithToolInputCap(n int) Option {
	return func(c *openConfig) { c.toolInputCap = n }
}

// WithToolOutputCap overrides the default per-tool output index cap (0 = unlimited).
func WithToolOutputCap(n int) Option {
	return func(c *openConfig) {
		c.toolOutputCap = n
		c.toolOutputCapSet = true
	}
}

// WithIndexToolOutputCap sets the thin-index tool output cap (0 inherits ToolOutputCap).
func WithIndexToolOutputCap(n int) Option {
	return func(c *openConfig) { c.indexToolOutputCap = n }
}

// WithToolOutputPreviewCap overrides the stored per-tool output preview cap.
func WithToolOutputPreviewCap(n int) Option {
	return func(c *openConfig) { c.toolOutputPreviewCap = n }
}

// WithCacheMissThreshold overrides the default large cache miss token threshold (0 disables).
func WithCacheMissThreshold(n int) Option {
	return func(c *openConfig) {
		c.cacheMissThreshold = n
		c.cacheMissSet = true
	}
}

// UpsertMessageOptions controls per-call thin-index cap overrides on UpsertMessage.
type UpsertMessageOptions struct {
	TextCap       int // > 0 overrides index/default text cap (and bounds reasoning cap)
	ToolOutputCap int // > 0 overrides index/default tool output cap (and bounds preview cap)
}

// StoredTool is the compact per-tool JSON entry stored inside messages.tools.
type StoredTool struct {
	Name          string `json:"name"`
	InputSummary  string `json:"input_summary"`
	OutputPreview string `json:"output_preview"`
}

// SessionRow represents one row of the sessions table.
type SessionRow struct {
	ID                   int64    `json:"id"`
	Agent                string   `json:"agent"`
	SessionID            string   `json:"session_id"`
	Title                string   `json:"title"`
	Cwd                  string   `json:"cwd"`
	FilePath             string   `json:"file_path"`
	Sources              []string `json:"sources"`
	Subagent             bool     `json:"subagent"`
	ParentSessionID      string   `json:"parent_session_id,omitempty"`
	FirstTS              int64    `json:"first_ts"`
	LastTS               int64    `json:"last_ts"`
	MsgCount             int      `json:"msg_count"`
	Models               string   `json:"models"`
	InputTokens          int      `json:"input_tokens"`
	FreshInputTokens     int      `json:"fresh_input_tokens"`
	CacheReadTokens      int      `json:"cache_read_tokens"`
	CacheWriteTokens     int      `json:"cache_write_tokens"`
	OutputTokens         int      `json:"output_tokens"`
	ReasoningTokens      int      `json:"reasoning_tokens"`
	CostUSD              *float64 `json:"cost_usd"`
	LargeCacheMisses     int      `json:"large_cache_misses"`
	LargeCacheMissTokens int      `json:"large_cache_miss_tokens"`
	Storage              string   `json:"storage"`
	ArchiveMount         string   `json:"archive_mount,omitempty"`
	ArchiveRelpath       string   `json:"archive_relpath,omitempty"`
	ArchivedAt           int64    `json:"archived_at,omitempty"`
	SourceHost           string   `json:"source_host,omitempty"`
	RootSessionID        string   `json:"root_session_id,omitempty"`
	ContentSHA256        string   `json:"content_sha256,omitempty"`
}

// ToSessionMeta converts a SessionRow into a model.SessionMeta.
func (s SessionRow) ToSessionMeta() model.SessionMeta {
	srcs := make([]string, len(s.Sources))
	copy(srcs, s.Sources)
	storage := s.Storage
	if storage == "" {
		storage = "live"
	}
	return model.SessionMeta{
		Agent:           s.Agent,
		SessionID:       s.SessionID,
		Title:           s.Title,
		Cwd:             s.Cwd,
		FilePath:        s.FilePath,
		FirstTS:         s.FirstTS,
		LastTS:          s.LastTS,
		Subagent:        s.Subagent,
		ParentSessionID: s.ParentSessionID,
		Sources:         srcs,
		Storage:         storage,
		ArchiveMount:    s.ArchiveMount,
		ArchiveRelpath:  s.ArchiveRelpath,
		ArchivedAt:      s.ArchivedAt,
		SourceHost:      s.SourceHost,
		RootSessionID:   s.RootSessionID,
		ContentSHA256:   s.ContentSHA256,
	}
}

// UsageSummary builds the canonical UsageSummary rollup for this session row.
func (s SessionRow) UsageSummary() model.UsageSummary {
	return model.NewUsageSummary(
		s.InputTokens,
		s.FreshInputTokens,
		s.CacheReadTokens,
		s.CacheWriteTokens,
		s.OutputTokens,
		s.ReasoningTokens,
		s.CostUSD,
		s.LargeCacheMisses,
		s.LargeCacheMissTokens,
	)
}

// MessageRow represents one row of the messages table.
type MessageRow struct {
	ID               int64         `json:"id"`
	Agent            string        `json:"agent"`
	SessionRowID     int64         `json:"session_rowid"`
	Src              string        `json:"src"`
	MsgKey           string        `json:"msg_key"`
	Role             string        `json:"role"`
	TSMs             int64         `json:"ts_ms"`
	Subagent         bool          `json:"subagent"`
	SubagentID       string        `json:"subagent_id,omitempty"`
	Tools            []StoredTool  `json:"tools"`
	ToolsJSON        string        `json:"-"`
	Locator          model.Locator `json:"locator"`
	LocatorJSON      string        `json:"-"`
	Model            string        `json:"model"`
	InputTokens      int           `json:"input_tokens"`
	FreshInputTokens int           `json:"fresh_input_tokens"`
	CacheReadTokens  int           `json:"cache_read_tokens"`
	CacheWriteTokens int           `json:"cache_write_tokens"`
	OutputTokens     int           `json:"output_tokens"`
	ReasoningTokens  int           `json:"reasoning_tokens"`
	CostUSD          *float64      `json:"cost_usd"`
	Snippet          string        `json:"snippet"`
	Text             string        `json:"text"`
	Reasoning        string        `json:"reasoning"`
}

// SourceRow represents one row of the sources watermark table.
type SourceRow struct {
	Path       string         `json:"path"`
	Agent      string         `json:"agent"`
	SessionKey string         `json:"session_key"`
	Size       int64          `json:"size"`
	MtimeNS    int64          `json:"mtime_ns"`
	State      map[string]any `json:"state"`
	Storage    string         `json:"storage"`
	MountID    string         `json:"mount_id"`
}

// ArchiveMountRow represents a row from archive_mounts enriched with indexed session count.
type ArchiveMountRow struct {
	MountID    string `json:"mount_id"`
	Label      string `json:"label"`
	RootPath   string `json:"root_path"`
	Removable  bool   `json:"removable"`
	Online     bool   `json:"online"`
	LastSeenTS int64  `json:"last_seen_ts"`
	Sessions   int    `json:"sessions"`
}

// RebindParams supplies archive bundle metadata for RebindSessionToArchive.
type RebindParams struct {
	ArchiveMount   string
	ArchiveRelpath string
	ArchivedAt     int64
	SourceHost     string
	RootSessionID  string
	ContentSHA256  string
	SessionIdx     int
	// FrameEntries holds [[start_seq, count, ...], ...] from canonical frames.json.
	FrameEntries [][]int
	// SeqMap optionally supplies an explicit seq -> (frame, line_in_frame) map instead of FrameEntries.
	SeqMap map[int][2]int
}

// AgentStats holds per-agent aggregate counts and usage rollups.
type AgentStats struct {
	Agent        string              `json:"agent"`
	Sessions     int                 `json:"sessions"`
	Messages     int                 `json:"messages"`
	LastTS       int64               `json:"last_ts,omitempty"`
	LastActivity *string             `json:"last_activity,omitempty"`
	Usage        *model.UsageSummary `json:"usage,omitempty"`
}

// ToolCount holds one tool name and invocation count.
type ToolCount struct {
	Tool  string `json:"tool"`
	Count int    `json:"count"`
}

// ModelStatsOptions filters ModelStats queries.
type ModelStatsOptions struct {
	Agents             []string
	Cwd                string
	TSFrom             *int64
	TSTo               *int64
	Storage            string
	CacheMissThreshold *int
}

// ModelStat holds per-model aggregate metrics.
type ModelStat struct {
	Model    string             `json:"model"`
	Messages int                `json:"messages"`
	Sessions int                `json:"sessions"`
	FirstTS  *string            `json:"first_ts"`
	LastTS   *string            `json:"last_ts"`
	Usage    model.UsageSummary `json:"usage"`
}

// IndexStats is the canonical status/stats payload matching Python Index.stats().
type IndexStats struct {
	IndexPath        string             `json:"index_path"`
	IndexSizeBytes   int64              `json:"index_size_bytes"`
	Sessions         int                `json:"sessions"`
	LiveSessions     int                `json:"live_sessions"`
	ArchivedSessions int                `json:"archived_sessions"`
	Messages         int                `json:"messages"`
	ToolsIndexed     bool               `json:"tools_indexed"`
	Agents           []AgentStats       `json:"agents"`
	ArchiveMounts    []ArchiveMountRow  `json:"archive_mounts"`
	Usage            model.UsageSummary `json:"usage"`
	LastScan         int64              `json:"last_scan"`
}

// CacheMissEvent describes one large cache miss event in SessionUsageBreakdown.
type CacheMissEvent struct {
	MsgID               int64   `json:"msg_id"`
	TS                  *string `json:"ts"`
	TSMs                int64   `json:"ts_ms"`
	Model               string  `json:"model"`
	Subagent            bool    `json:"subagent"`
	SubagentID          string  `json:"subagent_id"`
	InputTokens         int     `json:"input_tokens"`
	FreshInputTokens    int     `json:"fresh_input_tokens"`
	CacheReadTokens     int     `json:"cache_read_tokens"`
	CacheWriteTokens    int     `json:"cache_write_tokens"`
	OutputTokens        int     `json:"output_tokens"`
	CacheHitRate        float64 `json:"cache_hit_rate"`
	PrevCacheReadTokens int     `json:"prev_cache_read_tokens"`
	Reason              string  `json:"reason"`
}

// SubagentBreakdown describes one inline or linked-child subagent rollup.
type SubagentBreakdown struct {
	Kind      string             `json:"kind"` // "inline" | "session"
	ID        string             `json:"id"`
	Agent     string             `json:"agent"`
	SessionID string             `json:"session_id"`
	Title     string             `json:"title"`
	MsgCount  int                `json:"msg_count"`
	Models    []string           `json:"models"`
	FirstTS   *string            `json:"first_ts"`
	LastTS    *string            `json:"last_ts"`
	Usage     model.UsageSummary `json:"usage"`
}

// ParentSessionInfo links a child subagent session back to its parent session.
type ParentSessionInfo struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Indexed   bool   `json:"indexed"`
}

// SessionUsageBreakdown mirrors Python Index.session_usage_breakdown().
type SessionUsageBreakdown struct {
	CacheMissThreshold int                 `json:"cache_miss_threshold"`
	Usage              model.UsageSummary  `json:"usage"`
	UsageWithChildren  model.UsageSummary  `json:"usage_with_children"`
	MainUsage          model.UsageSummary  `json:"main_usage"`
	SubagentUsage      model.UsageSummary  `json:"subagent_usage"`
	Subagents          []SubagentBreakdown `json:"subagents"`
	ParentSession      *ParentSessionInfo  `json:"parent_session"`
	CacheMissEvents    []CacheMissEvent    `json:"cache_miss_events"`
}
