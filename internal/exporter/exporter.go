package exporter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/windviki/sessiondex/internal/model"
)

// SessionStats carries optional precomputed usage & subagent telemetry supplied
// by callers (e.g. from internal/index) without coupling exporter to index.
type SessionStats struct {
	Usage              *model.UsageSummary `json:"usage,omitempty"`
	MainUsage          *model.UsageSummary `json:"main_usage,omitempty"`
	Subagents          []SubagentStat      `json:"subagents,omitempty"`
	CacheMissEvents    []CacheMissEvent    `json:"cache_miss_events,omitempty"`
	CacheMissThreshold int                 `json:"cache_miss_threshold,omitempty"`
}

// SubagentStat summarizes one subagent or child session inside a session tree.
type SubagentStat struct {
	ID       string              `json:"id"`
	Kind     string              `json:"kind"`
	MsgCount int                 `json:"msg_count"`
	Usage    *model.UsageSummary `json:"usage,omitempty"`
}

// CacheMissEvent describes one large cache miss event for outline annotations.
type CacheMissEvent struct {
	MsgID            int64   `json:"msg_id"`
	Reason           string  `json:"reason"`
	FreshInputTokens int     `json:"fresh_input_tokens"`
	InputTokens      int     `json:"input_tokens"`
	CacheHitRate     float64 `json:"cache_hit_rate"`
}

// ArchiveSessionInfo carries optional archive storage metadata for exported headers.
type ArchiveSessionInfo struct {
	Storage        string `json:"storage,omitempty"`
	ArchiveMount   string `json:"archive_mount,omitempty"`
	ArchiveRelpath string `json:"archive_relpath,omitempty"`
	ArchiveOnline  *bool  `json:"archive_online,omitempty"`
	ArchivedAt     int64  `json:"archived_at,omitempty"`
	SourceHost     string `json:"source_host,omitempty"`
}

// Options configures selection, projection, content transforms, rendering, and output.
type Options struct {
	// Format & parts
	Format     string   // "auto", "markdown"/"md", "text"/"txt", "json", "jsonl", "html", "outline", or preset shorthand
	Parts      string   // preset or comma-separated parts with +/- modifiers (empty -> "compact")
	PartsList  []string // optional slice alternative to Parts
	OutputPath string   // when non-empty, Export writes rendered content to disk

	// Message selection & filtering
	Role             string
	Subagent         *bool
	Tools            []string
	TSFrom           *int64
	TSTo             *int64
	Grep             string
	AroundMessageID  *int64 // resolved via MessageIDs map
	AroundMessageKey string // direct MessageKey alternative to AroundMessageID
	Context          int
	Start            *int // canonical 0-based inclusive start (negative counts from end)
	End              *int // canonical 0-based exclusive end (negative counts from end)
	Tail             *int // last N matched messages
	Offset           int
	Limit            *int

	// Content transforms
	MaxText            int
	MaxThinking        int
	MaxToolOutput      int
	StripReminders     bool
	SkipEmpty          *bool // nil -> true unless "raw" part is selected
	IncludeUsage       *bool // nil -> true (set false for --no-usage)
	CacheMissThreshold *int  // overrides model.EffectiveLargeCacheMissTokens()
	PreviewChars       int   // outline preview char cap (default 160)
	MaxInlineChars     int   // optional inline truncation cap (applied when OutputPath == "")

	// Optional caller-supplied metadata (keeps exporter decoupled from index/reader)
	MessageIDs  map[string]int64
	RawRecords  []map[string]any
	Models      []string
	MsgCount    int
	Stats       *SessionStats
	ArchiveInfo *ArchiveSessionInfo
}

func (o Options) includeUsage() bool {
	if o.IncludeUsage == nil {
		return true
	}
	return *o.IncludeUsage
}

func (o Options) cacheMissThreshold() int {
	if o.CacheMissThreshold != nil {
		return *o.CacheMissThreshold
	}
	return model.EffectiveLargeCacheMissTokens()
}

// SelectedMessage pairs a message with its canonical 0-based session position,
// optional SQLite message ID, and optional raw source record.
type SelectedMessage struct {
	Index  int
	MsgID  *int64
	Record model.MessageRecord
	Raw    map[string]any
}

// ProjectedUsage mirrors per-message usage JSON with optional large_cache_miss flag.
type ProjectedUsage struct {
	InputTokens      int      `json:"input_tokens"`
	FreshInputTokens int      `json:"fresh_input_tokens"`
	CacheReadTokens  int      `json:"cache_read_tokens"`
	CacheWriteTokens int      `json:"cache_write_tokens"`
	OutputTokens     int      `json:"output_tokens"`
	TotalTokens      int      `json:"total_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens,omitempty"`
	CacheHitRate     *float64 `json:"cache_hit_rate,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	LargeCacheMiss   bool     `json:"large_cache_miss,omitempty"`
}

// ProjectedTool represents a single projected tool call on a message.
type ProjectedTool struct {
	Name            string `json:"name"`
	InputSummary    string `json:"input_summary"`
	CallID          string `json:"call_id,omitempty"`
	IsError         bool   `json:"is_error,omitempty"`
	Input           any    `json:"input,omitempty"`
	Output          string `json:"output,omitempty"`
	OutputTruncated bool   `json:"output_truncated,omitempty"`
	ResultPreview   string `json:"result_preview,omitempty"`
	HasOutput       bool   `json:"-"`
}

// ProjectedMessage represents one projected message containing only requested parts.
type ProjectedMessage struct {
	Index       int              `json:"index"`
	MsgID       *int64           `json:"msg_id"`
	Role        string           `json:"role"`
	TS          *string          `json:"ts"`
	TSMs        int64            `json:"ts_ms"`
	Model       string           `json:"model"`
	Subagent    bool             `json:"subagent"`
	SubagentID  string           `json:"subagent_id,omitempty"`
	Locator     model.Locator    `json:"locator"`
	Usage       *ProjectedUsage  `json:"usage,omitempty"`
	Text        *string          `json:"text,omitempty"`
	Thinking    *string          `json:"thinking,omitempty"`
	Tools       *[]ProjectedTool `json:"tools,omitempty"`
	ToolResults []map[string]any `json:"tool_results,omitempty"`
	Raw         map[string]any   `json:"raw,omitempty"`
	HasRaw      bool             `json:"-"`
}

// MarshalJSON ensures that when HasRaw is true, `"raw": {}` is emitted even for an empty map.
func (m ProjectedMessage) MarshalJSON() ([]byte, error) {
	type wire ProjectedMessage
	w := wire(m)
	if !m.HasRaw {
		w.Raw = nil
		return json.Marshal(w)
	}
	if w.Raw == nil {
		w.Raw = map[string]any{}
	}
	// Marshal base fields and force "raw" key presence even when empty.
	rawBytes, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &obj); err != nil {
		return nil, err
	}
	if _, ok := obj["raw"]; !ok {
		obj["raw"] = json.RawMessage("{}")
	}
	return json.Marshal(obj)
}

// SessionHeader holds session metadata embedded in ExtractedSession and SessionOutline.
type SessionHeader struct {
	Title           string              `json:"title"`
	Cwd             string              `json:"cwd"`
	Subagent        bool                `json:"subagent"`
	ParentSessionID string              `json:"parent_session_id"`
	FirstTS         *string             `json:"first_ts"`
	LastTS          *string             `json:"last_ts"`
	MsgCount        int                 `json:"msg_count,omitempty"`
	Models          []string            `json:"models"`
	Storage         string              `json:"storage,omitempty"`
	ArchiveMount    string              `json:"archive_mount,omitempty"`
	ArchiveRelpath  string              `json:"archive_relpath,omitempty"`
	ArchiveOnline   *bool               `json:"archive_online,omitempty"`
	ArchivedAt      int64               `json:"archived_at,omitempty"`
	SourceHost      string              `json:"source_host,omitempty"`
	Usage           *model.UsageSummary `json:"usage,omitempty"`
	Stats           *SessionStats       `json:"stats,omitempty"`
}

// ExtractedSession is the structured result of Extract (matching Python extract_session()).
type ExtractedSession struct {
	Agent     string             `json:"agent"`
	SessionID string             `json:"session_id"`
	Session   SessionHeader      `json:"session"`
	Parts     []string           `json:"parts"`
	Total     int                `json:"total"`
	Matched   int                `json:"matched"`
	Returned  int                `json:"returned"`
	Offset    int                `json:"offset"`
	Messages  []ProjectedMessage `json:"messages"`
}

// OutlineSubagent is the lightweight structural subagent entry kept even with --no-usage.
type OutlineSubagent struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	MsgCount int    `json:"msg_count"`
}

// OutlineTurn represents one user turn + following assistant steps in a SessionOutline.
type OutlineTurn struct {
	Turn           int                 `json:"turn"`
	StartIndex     int                 `json:"start_index"`
	EndIndex       int                 `json:"end_index"`
	MsgID          *int64              `json:"msg_id"`
	TS             *string             `json:"ts"`
	Subagent       bool                `json:"subagent"`
	UserPreview    string              `json:"user_preview"`
	AssistantSteps int                 `json:"assistant_steps"`
	Tools          map[string]int      `json:"tools"`
	ReplyPreview   string              `json:"reply_preview"`
	Usage          *model.UsageSummary `json:"usage"`
}

// SessionOutline is the structured table of contents produced by BuildOutline.
type SessionOutline struct {
	Agent            string              `json:"agent"`
	SessionID        string              `json:"session_id"`
	Session          SessionHeader       `json:"session"`
	TotalMessages    int                 `json:"total_messages"`
	RoleCounts       map[string]int      `json:"role_counts"`
	SubagentMessages int                 `json:"subagent_messages"`
	ToolCounts       map[string]int      `json:"tool_counts"`
	Subagents        []OutlineSubagent   `json:"subagents"`
	Usage            *model.UsageSummary `json:"usage"`
	Stats            *SessionStats       `json:"stats"`
	Turns            []OutlineTurn       `json:"turns"`
}

// FileManifest summarizes a file written by WriteToFile.
type FileManifest struct {
	Path     string `json:"path"`
	Bytes    int    `json:"bytes"`
	Lines    int    `json:"lines"`
	Messages int    `json:"messages"`
}

// ExportResult is the complete output returned by Export.
type ExportResult struct {
	Agent      string                `json:"agent"`
	SessionID  string                `json:"session_id"`
	Title      string                `json:"title"`
	Format     Format                `json:"format"`
	MIMEType   string                `json:"mime_type"`
	Parts      []string              `json:"parts"`
	Total      int                   `json:"total"`
	Matched    int                   `json:"matched"`
	Returned   int                   `json:"returned"`
	Offset     int                   `json:"offset,omitempty"`
	Turns      int                   `json:"turns,omitempty"`
	Bytes      int                   `json:"bytes"`
	Lines      int                   `json:"lines"`
	Path       string                `json:"path,omitempty"`
	Content    string                `json:"content"`
	Truncation *InlineTruncationInfo `json:"truncation,omitempty"`
	Data       *ExtractedSession     `json:"data,omitempty"`
	Outline    *SessionOutline       `json:"outline,omitempty"`
}

func formatISO(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	s := time.UnixMilli(ms).In(time.Local).Format(time.RFC3339)
	return &s
}

func compileGrep(pattern string) *regexp.Regexp {
	rx, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return regexp.MustCompile("(?i)" + regexp.QuoteMeta(pattern))
	}
	return rx
}

func recordMatchesGrep(rec model.MessageRecord, rx *regexp.Regexp) bool {
	if rec.Text != "" && rx.MatchString(rec.Text) {
		return true
	}
	if rec.Reasoning != "" && rx.MatchString(rec.Reasoning) {
		return true
	}
	for _, t := range rec.Tools {
		if t.Name != "" && rx.MatchString(t.Name) {
			return true
		}
		if t.InputSummary != "" && rx.MatchString(t.InputSummary) {
			return true
		}
		if t.Output != "" && rx.MatchString(t.Output) {
			return true
		}
		if t.Input != nil {
			var rawIn string
			if s, ok := t.Input.(string); ok {
				rawIn = s
			} else if b, err := json.Marshal(t.Input); err == nil {
				rawIn = string(b)
			} else {
				rawIn = fmt.Sprint(t.Input)
			}
			if rx.MatchString(rawIn) {
				return true
			}
		}
	}
	return false
}

// SelectMessages filters and slices messages according to Options in the exact
// canonical order used by Python exporter.extract_session:
//
//  1. AroundMessageID / AroundMessageKey + Context window
//  2. Canonical 0-based Start / End slice (supports negative indices)
//  3. Attribute filters (Role, Subagent, Tools, TSFrom, TSTo)
//  4. In-session Grep + Context window merging
func SelectMessages(messages []model.MessageRecord, opts Options) ([]SelectedMessage, error) {
	all := make([]SelectedMessage, len(messages))
	for i, rec := range messages {
		var mid *int64
		if opts.MessageIDs != nil {
			if id, ok := opts.MessageIDs[rec.MessageKey()]; ok {
				v := id
				mid = &v
			}
		}
		var raw map[string]any
		if i < len(opts.RawRecords) {
			raw = opts.RawRecords[i]
		}
		all[i] = SelectedMessage{
			Index:  i,
			MsgID:  mid,
			Record: rec,
			Raw:    raw,
		}
	}

	totalAll := len(all)
	candidates := all

	// 1. Context window around a matched message ID or MessageKey
	targetKey := strings.TrimSpace(opts.AroundMessageKey)
	hasAround := targetKey != "" || opts.AroundMessageID != nil
	if opts.AroundMessageID != nil && targetKey == "" {
		wantID := *opts.AroundMessageID
		found := false
		for k, id := range opts.MessageIDs {
			if id == wantID {
				targetKey = k
				found = true
				break
			}
		}
		if !found {
			return nil, ErrAroundMessageNotFound
		}
	}
	if targetKey != "" {
		center := -1
		for i, c := range candidates {
			if c.Record.MessageKey() == targetKey {
				center = i
				break
			}
		}
		if center >= 0 {
			ctx := opts.Context
			if ctx < 0 {
				ctx = 0
			}
			lo := center - ctx
			if lo < 0 {
				lo = 0
			}
			hi := center + ctx + 1
			if hi > len(candidates) {
				hi = len(candidates)
			}
			candidates = candidates[lo:hi]
		}
	}

	// 2. Canonical 0-based [Start:End] slice
	if opts.Start != nil || opts.End != nil {
		sIdx := 0
		if opts.Start != nil {
			sIdx = *opts.Start
			if sIdx < 0 {
				sIdx = totalAll + sIdx
				if sIdx < 0 {
					sIdx = 0
				}
			}
		}
		eIdx := totalAll
		if opts.End != nil {
			eIdx = *opts.End
			if eIdx < 0 {
				eIdx = totalAll + eIdx
				if eIdx < 0 {
					eIdx = 0
				}
			}
		}
		var sliced []SelectedMessage
		for _, c := range candidates {
			if c.Index >= sIdx && c.Index < eIdx {
				sliced = append(sliced, c)
			}
		}
		candidates = sliced
	}

	// 3. Attribute filters (role, subagent, tool names, timestamps)
	wantRole := strings.ToLower(strings.TrimSpace(opts.Role))
	wantTools := make(map[string]bool)
	for _, t := range opts.Tools {
		if nt := strings.ToLower(strings.TrimSpace(t)); nt != "" {
			wantTools[nt] = true
		}
	}
	if wantRole != "" || opts.Subagent != nil || len(wantTools) > 0 || opts.TSFrom != nil || opts.TSTo != nil {
		var filtered []SelectedMessage
		for _, c := range candidates {
			if wantRole != "" && strings.ToLower(c.Record.Role) != wantRole {
				continue
			}
			if opts.Subagent != nil && c.Record.Subagent != *opts.Subagent {
				continue
			}
			if len(wantTools) > 0 {
				matchedTool := false
				for _, t := range c.Record.Tools {
					if wantTools[strings.ToLower(t.Name)] {
						matchedTool = true
						break
					}
				}
				if !matchedTool {
					continue
				}
			}
			if opts.TSFrom != nil && c.Record.TSMs < *opts.TSFrom {
				continue
			}
			if opts.TSTo != nil && c.Record.TSMs > *opts.TSTo {
				continue
			}
			filtered = append(filtered, c)
		}
		candidates = filtered
	}

	// 4. In-session grep (with optional +-context window merging)
	if grepPat := strings.TrimSpace(opts.Grep); grepPat != "" {
		rx := compileGrep(grepPat)
		ctx := 0
		if !hasAround && opts.Context > 0 {
			ctx = opts.Context
		}
		keep := make(map[int]bool)
		for i, c := range candidates {
			if recordMatchesGrep(c.Record, rx) {
				lo := i - ctx
				if lo < 0 {
					lo = 0
				}
				hi := i + ctx + 1
				if hi > len(candidates) {
					hi = len(candidates)
				}
				for k := lo; k < hi; k++ {
					keep[k] = true
				}
			}
		}
		var kept []SelectedMessage
		for i, c := range candidates {
			if keep[i] {
				kept = append(kept, c)
			}
		}
		candidates = kept
	}

	return candidates, nil
}

func projectMessage(sel SelectedMessage, parts []string, opts Options) (ProjectedMessage, bool) {
	pset := make(map[string]bool, len(parts))
	for _, p := range parts {
		pset[p] = true
	}

	rec := sel.Record
	item := ProjectedMessage{
		Index:      sel.Index,
		MsgID:      sel.MsgID,
		Role:       rec.Role,
		TS:         formatISO(rec.TSMs),
		TSMs:       rec.TSMs,
		Model:      rec.Model,
		Subagent:   rec.Subagent,
		SubagentID: rec.SubagentID,
		Locator:    rec.Locator,
	}

	if opts.includeUsage() && rec.Usage != nil && rec.Usage.HasData() {
		u := rec.Usage
		var cost *float64
		if u.CostUSD != nil && *u.CostUSD > 0 {
			c := model.RoundFloat(*u.CostUSD, 6)
			cost = &c
		}
		pu := &ProjectedUsage{
			InputTokens:      u.InputTokens,
			FreshInputTokens: u.FreshInputTokens,
			CacheReadTokens:  u.CacheReadTokens,
			CacheWriteTokens: u.CacheWriteTokens,
			OutputTokens:     u.OutputTokens,
			TotalTokens:      u.TotalTokens(),
			ReasoningTokens:  u.ReasoningTokens,
			CacheHitRate:     u.CacheHitRate(),
			CostUSD:          cost,
			LargeCacheMiss: model.IsLargeCacheMiss(
				u.InputTokens, u.FreshInputTokens, u.CacheReadTokens, opts.cacheMissThreshold(),
			),
		}
		item.Usage = pu
	}

	hasContent := false

	if pset["text"] {
		txt := rec.Text
		if opts.StripReminders {
			txt = StripSystemReminders(txt)
		}
		txt, _ = ClipText(txt, opts.MaxText)
		item.Text = &txt
		if strings.TrimSpace(txt) != "" {
			hasContent = true
		}
	}

	if pset["thinking"] {
		thk, _ := ClipText(rec.Reasoning, opts.MaxThinking)
		item.Thinking = &thk
		if strings.TrimSpace(thk) != "" {
			hasContent = true
		}
	}

	if pset["tools"] {
		projectedTools := make([]ProjectedTool, 0, len(rec.Tools))
		for _, t := range rec.Tools {
			pt := ProjectedTool{
				Name:         t.Name,
				InputSummary: t.InputSummary,
				CallID:       t.CallID,
				IsError:      t.IsError,
			}
			if pset["tool_inputs"] && t.Input != nil {
				pt.Input = t.Input
			}
			if pset["tool_outputs"] {
				outText := t.Output
				if outText == "" {
					outText = t.ResultPreview
				}
				outText, trunc := ClipText(outText, opts.MaxToolOutput)
				if outText != "" {
					pt.Output = outText
					pt.HasOutput = true
				}
				if trunc {
					pt.OutputTruncated = true
				}
			} else if pset["tool_previews"] && t.ResultPreview != "" {
				prev, _ := ClipText(t.ResultPreview, opts.MaxToolOutput)
				pt.ResultPreview = prev
			}
			projectedTools = append(projectedTools, pt)
		}
		item.Tools = &projectedTools
		if len(projectedTools) > 0 {
			hasContent = true
		}
		if len(rec.ToolResults) > 0 && (pset["tool_outputs"] || pset["tool_previews"]) {
			item.ToolResults = rec.ToolResults
			hasContent = true
		}
	}

	if pset["raw"] {
		item.HasRaw = true
		if sel.Raw != nil {
			item.Raw = sel.Raw
		} else {
			item.Raw = map[string]any{}
		}
		hasContent = true
	}

	return item, hasContent
}

func collectModels(messages []model.MessageRecord, fallback []string) []string {
	if len(fallback) > 0 {
		out := make([]string, 0, len(fallback))
		for _, m := range fallback {
			if m != "" {
				out = append(out, m)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	seen := make(map[string]bool)
	var models []string
	for _, rec := range messages {
		if rec.Model != "" && !seen[rec.Model] {
			seen[rec.Model] = true
			models = append(models, rec.Model)
		}
	}
	if models == nil {
		return []string{}
	}
	return models
}

func buildSessionHeader(meta model.SessionMeta, messages []model.MessageRecord, opts Options, totalAll int, includeMsgCount bool) SessionHeader {
	models := collectModels(messages, opts.Models)
	firstTS := meta.FirstTS
	lastTS := meta.LastTS
	if (firstTS == 0 || lastTS == 0) && len(messages) > 0 {
		for _, m := range messages {
			if m.TSMs > 0 {
				if firstTS == 0 || m.TSMs < firstTS {
					firstTS = m.TSMs
				}
				if m.TSMs > lastTS {
					lastTS = m.TSMs
				}
			}
		}
	}
	hdr := SessionHeader{
		Title:           meta.Title,
		Cwd:             meta.Cwd,
		Subagent:        meta.Subagent,
		ParentSessionID: meta.ParentSessionID,
		FirstTS:         formatISO(firstTS),
		LastTS:          formatISO(lastTS),
		Models:          models,
	}
	if includeMsgCount {
		if opts.MsgCount > 0 {
			hdr.MsgCount = opts.MsgCount
		} else {
			hdr.MsgCount = totalAll
		}
	}
	if opts.ArchiveInfo != nil {
		hdr.Storage = opts.ArchiveInfo.Storage
		hdr.ArchiveMount = opts.ArchiveInfo.ArchiveMount
		hdr.ArchiveRelpath = opts.ArchiveInfo.ArchiveRelpath
		hdr.ArchiveOnline = opts.ArchiveInfo.ArchiveOnline
		hdr.ArchivedAt = opts.ArchiveInfo.ArchivedAt
		hdr.SourceHost = opts.ArchiveInfo.SourceHost
	} else if meta.Storage != "" && meta.Storage != "live" {
		hdr.Storage = meta.Storage
		hdr.ArchiveMount = meta.ArchiveMount
		hdr.ArchiveRelpath = meta.ArchiveRelpath
		hdr.ArchivedAt = meta.ArchivedAt
		hdr.SourceHost = meta.SourceHost
	}
	if opts.includeUsage() && opts.Stats != nil {
		hdr.Usage = opts.Stats.Usage
		hdr.Stats = opts.Stats
	}
	return hdr
}

// Extract selects, projects, and paginates messages from a session.
func Extract(meta model.SessionMeta, messages []model.MessageRecord, opts Options) (*ExtractedSession, error) {
	var resolvedParts []string
	var err error
	if len(opts.PartsList) > 0 {
		resolvedParts, err = ParsePartsSlice(opts.PartsList, "compact")
	} else {
		resolvedParts, err = ParseParts(opts.Parts, "compact")
	}
	if err != nil {
		return nil, err
	}

	needRaw := false
	for _, p := range resolvedParts {
		if p == "raw" {
			needRaw = true
			break
		}
	}

	candidates, err := SelectMessages(messages, opts)
	if err != nil {
		return nil, err
	}

	effSkipEmpty := !needRaw
	if opts.SkipEmpty != nil {
		effSkipEmpty = *opts.SkipEmpty
	}

	projected := make([]ProjectedMessage, 0, len(candidates))
	for _, sel := range candidates {
		item, hasContent := projectMessage(sel, resolvedParts, opts)
		if effSkipEmpty && !hasContent {
			continue
		}
		projected = append(projected, item)
	}

	matchedCount := len(projected)
	hasAround := opts.AroundMessageID != nil
	if !hasAround {
		if targetKey := strings.TrimSpace(opts.AroundMessageKey); targetKey != "" {
			for _, m := range messages {
				if m.MessageKey() == targetKey {
					hasAround = true
					break
				}
			}
		}
	}

	var sliced []ProjectedMessage
	effectiveOffset := 0
	if !hasAround && opts.Tail != nil && *opts.Tail > 0 {
		n := *opts.Tail
		if n > matchedCount {
			n = matchedCount
		}
		effectiveOffset = matchedCount - n
		sliced = projected[effectiveOffset:]
	} else if !hasAround {
		effectiveOffset = opts.Offset
		if effectiveOffset < 0 {
			effectiveOffset = 0
		}
		if effectiveOffset > matchedCount {
			effectiveOffset = matchedCount
		}
		if opts.Limit != nil {
			lim := *opts.Limit
			if lim < 0 {
				lim = 0
			}
			end := effectiveOffset + lim
			if end > matchedCount {
				end = matchedCount
			}
			sliced = projected[effectiveOffset:end]
		} else {
			sliced = projected[effectiveOffset:]
		}
	} else {
		sliced = projected
	}
	if sliced == nil {
		sliced = []ProjectedMessage{}
	}

	return &ExtractedSession{
		Agent:     meta.Agent,
		SessionID: meta.SessionID,
		Session:   buildSessionHeader(meta, messages, opts, len(messages), true),
		Parts:     resolvedParts,
		Total:     len(messages),
		Matched:   matchedCount,
		Returned:  len(sliced),
		Offset:    effectiveOffset,
		Messages:  sliced,
	}, nil
}

// BuildOutline constructs a compact turn-indexed structural table of contents.
func BuildOutline(meta model.SessionMeta, messages []model.MessageRecord, opts Options) *SessionOutline {
	previewChars := opts.PreviewChars
	if previewChars <= 0 {
		previewChars = 160
	}
	includeUsage := opts.includeUsage()
	thr := opts.cacheMissThreshold()

	roleCounts := make(map[string]int)
	toolCounts := make(map[string]int)
	seenModels := make(map[string]bool)
	var modelsSeen []string
	subagentMsgs := 0

	type turnUsageAcc struct {
		inputTokens          int
		freshInputTokens     int
		cacheReadTokens      int
		cacheWriteTokens     int
		outputTokens         int
		reasoningTokens      int
		costUSD              float64
		hasCost              bool
		largeCacheMisses     int
		largeCacheMissTokens int
	}
	type turnBuilder struct {
		turn  OutlineTurn
		usage turnUsageAcc
	}

	addTurnUsage := func(acc *turnUsageAcc, rec model.MessageRecord) {
		u := rec.Usage
		if u == nil || !u.HasData() {
			return
		}
		acc.inputTokens += u.InputTokens
		acc.freshInputTokens += u.FreshInputTokens
		acc.cacheReadTokens += u.CacheReadTokens
		acc.cacheWriteTokens += u.CacheWriteTokens
		acc.outputTokens += u.OutputTokens
		acc.reasoningTokens += u.ReasoningTokens
		if u.CostUSD != nil && *u.CostUSD > 0 {
			acc.costUSD += *u.CostUSD
			acc.hasCost = true
		}
		if model.IsLargeCacheMiss(u.InputTokens, u.FreshInputTokens, u.CacheReadTokens, thr) {
			acc.largeCacheMisses++
			acc.largeCacheMissTokens += u.FreshInputTokens
		}
	}

	oneLine := func(s string) string {
		if opts.StripReminders {
			s = StripSystemReminders(s)
		}
		s = strings.Join(strings.Fields(s), " ")
		if utf8.RuneCountInString(s) > previewChars {
			return model.Truncate(s, previewChars) + "…"
		}
		return s
	}

	var builders []*turnBuilder
	var cur *turnBuilder

	for pos, rec := range messages {
		roleCounts[rec.Role]++
		if rec.Subagent {
			subagentMsgs++
		}
		if rec.Model != "" && !seenModels[rec.Model] {
			seenModels[rec.Model] = true
			modelsSeen = append(modelsSeen, rec.Model)
		}
		for _, t := range rec.Tools {
			if t.Name != "" {
				toolCounts[t.Name]++
			}
		}

		var mid *int64
		if opts.MessageIDs != nil {
			if id, ok := opts.MessageIDs[rec.MessageKey()]; ok {
				v := id
				mid = &v
			}
		}
		cleanText := rec.Text
		if opts.StripReminders {
			cleanText = StripSystemReminders(cleanText)
		}
		isUserPrompt := rec.Role == "user" && strings.TrimSpace(cleanText) != ""

		switch {
		case isUserPrompt:
			cur = &turnBuilder{
				turn: OutlineTurn{
					Turn:        len(builders) + 1,
					StartIndex:  pos,
					EndIndex:    pos,
					MsgID:       mid,
					TS:          formatISO(rec.TSMs),
					Subagent:    rec.Subagent,
					UserPreview: oneLine(rec.Text),
					Tools:       make(map[string]int),
				},
			}
			builders = append(builders, cur)
		case rec.Role == "user":
			if cur != nil {
				cur.turn.EndIndex = pos
			}
		default:
			if cur == nil {
				cur = &turnBuilder{
					turn: OutlineTurn{
						Turn:        len(builders) + 1,
						StartIndex:  pos,
						EndIndex:    pos,
						MsgID:       mid,
						TS:          formatISO(rec.TSMs),
						Subagent:    rec.Subagent,
						UserPreview: "(no preceding user prompt)",
						Tools:       make(map[string]int),
					},
				}
				builders = append(builders, cur)
			}
			cur.turn.EndIndex = pos
			if rec.Role == "assistant" {
				cur.turn.AssistantSteps++
				if includeUsage {
					addTurnUsage(&cur.usage, rec)
				}
				for _, t := range rec.Tools {
					if t.Name != "" {
						cur.turn.Tools[t.Name]++
					}
				}
				if strings.TrimSpace(cleanText) != "" {
					cur.turn.ReplyPreview = oneLine(rec.Text)
				}
			}
		}
	}

	turns := make([]OutlineTurn, len(builders))
	for i, b := range builders {
		t := b.turn
		if includeUsage {
			var cost *float64
			if b.usage.hasCost {
				c := b.usage.costUSD
				cost = &c
			}
			u := model.NewUsageSummary(
				b.usage.inputTokens,
				b.usage.freshInputTokens,
				b.usage.cacheReadTokens,
				b.usage.cacheWriteTokens,
				b.usage.outputTokens,
				b.usage.reasoningTokens,
				cost,
				b.usage.largeCacheMisses,
				b.usage.largeCacheMissTokens,
			)
			t.Usage = &u
		}
		turns[i] = t
	}

	// Keep top 30 tools matching Python tool_counts.most_common(30).
	topTools := topCountsMap(toolCounts, 30)

	// Structural subagent roster stays available even when includeUsage == false.
	subagents := make([]OutlineSubagent, 0)
	if opts.Stats != nil {
		for _, sa := range opts.Stats.Subagents {
			subagents = append(subagents, OutlineSubagent{
				ID:       sa.ID,
				Kind:     sa.Kind,
				MsgCount: sa.MsgCount,
			})
		}
	}

	hdrOpts := opts
	if len(modelsSeen) > 0 {
		hdrOpts.Models = modelsSeen
	}
	// Outline SessionHeader omits usage/stats (they sit at top-level on SessionOutline).
	noUsage := false
	hdrOpts.IncludeUsage = &noUsage
	hdr := buildSessionHeader(meta, messages, hdrOpts, len(messages), false)

	var topUsage *model.UsageSummary
	var topStats *SessionStats
	if includeUsage && opts.Stats != nil {
		topUsage = opts.Stats.Usage
		topStats = opts.Stats
	}

	return &SessionOutline{
		Agent:            meta.Agent,
		SessionID:        meta.SessionID,
		Session:          hdr,
		TotalMessages:    len(messages),
		RoleCounts:       roleCounts,
		SubagentMessages: subagentMsgs,
		ToolCounts:       topTools,
		Subagents:        subagents,
		Usage:            topUsage,
		Stats:            topStats,
		Turns:            turns,
	}
}

type countPair struct {
	name  string
	count int
}

func sortedCounts(m map[string]int, limit int) []countPair {
	pairs := make([]countPair, 0, len(m))
	for k, v := range m {
		pairs = append(pairs, countPair{name: k, count: v})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].count != pairs[j].count {
			return pairs[i].count > pairs[j].count
		}
		return pairs[i].name < pairs[j].name
	})
	if limit > 0 && len(pairs) > limit {
		pairs = pairs[:limit]
	}
	return pairs
}

func topCountsMap(m map[string]int, limit int) map[string]int {
	pairs := sortedCounts(m, limit)
	out := make(map[string]int, len(pairs))
	for _, p := range pairs {
		out[p.name] = p.count
	}
	return out
}

// WriteToFile writes rendered export content to outputPath (creating parent
// directories and expanding leading "~") and returns a compact FileManifest.
func WriteToFile(outputPath, content string, returnedMessages int) (*FileManifest, error) {
	dest := strings.TrimSpace(outputPath)
	if dest == "" {
		return nil, fmt.Errorf("output path cannot be empty")
	}
	if dest == "~" || strings.HasPrefix(dest, "~/") || strings.HasPrefix(dest, `~\`) {
		home := strings.TrimSpace(os.Getenv("SESSIONDEX_FAKE_HOME"))
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			if len(dest) <= 2 {
				dest = home
			} else {
				dest = filepath.Join(home, dest[2:])
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, err
	}
	encoded := []byte(content)
	if err := os.WriteFile(dest, encoded, 0o644); err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(dest)
	if err != nil {
		absPath = dest
	} else if eval, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = eval
	}
	return &FileManifest{
		Path:     absPath,
		Bytes:    len(encoded),
		Lines:    strings.Count(content, "\n"),
		Messages: returnedMessages,
	}, nil
}

// Export extracts, formats, optionally truncates inline (or writes to disk),
// and returns an ExportResult with full parity to Python exporter.export_session.
func Export(meta model.SessionMeta, messages []model.MessageRecord, opts Options) (*ExportResult, error) {
	resolvedFmt, resolvedParts, err := ResolveFormatAndParts(opts.Format, opts.Parts, opts.PartsList, opts.OutputPath)
	if err != nil {
		return nil, err
	}

	var result *ExportResult
	if resolvedFmt == FormatOutline {
		olOpts := opts
		olOpts.StripReminders = true
		outline := BuildOutline(meta, messages, olOpts)
		content := RenderOutline(outline)
		result = &ExportResult{
			Agent:     outline.Agent,
			SessionID: outline.SessionID,
			Title:     outline.Session.Title,
			Format:    FormatOutline,
			MIMEType:  FormatMIME[FormatOutline],
			Parts:     []string{"outline"},
			Total:     outline.TotalMessages,
			Matched:   outline.TotalMessages,
			Returned:  len(outline.Turns),
			Turns:     len(outline.Turns),
			Content:   content,
			Outline:   outline,
		}
	} else {
		extOpts := opts
		extOpts.Parts = ""
		extOpts.PartsList = resolvedParts
		data, err := Extract(meta, messages, extOpts)
		if err != nil {
			return nil, err
		}
		var content string
		switch resolvedFmt {
		case FormatMarkdown:
			content = RenderMarkdown(data)
		case FormatText:
			content = RenderText(data)
		case FormatJSON:
			content, err = RenderJSON(data)
		case FormatJSONL:
			content, err = RenderJSONL(data)
		case FormatHTML:
			content = RenderHTML(data)
		default:
			return nil, fmt.Errorf("%w: %s", ErrInvalidFormat, resolvedFmt)
		}
		if err != nil {
			return nil, err
		}
		result = &ExportResult{
			Agent:     data.Agent,
			SessionID: data.SessionID,
			Title:     data.Session.Title,
			Format:    resolvedFmt,
			MIMEType:  FormatMIME[resolvedFmt],
			Parts:     data.Parts,
			Total:     data.Total,
			Matched:   data.Matched,
			Returned:  data.Returned,
			Offset:    data.Offset,
			Content:   content,
			Data:      data,
		}
	}

	if strings.TrimSpace(opts.OutputPath) != "" {
		manifest, err := WriteToFile(opts.OutputPath, result.Content, result.Returned)
		if err != nil {
			return nil, err
		}
		result.Path = manifest.Path
		result.Bytes = manifest.Bytes
		result.Lines = manifest.Lines
		return result, nil
	}

	if opts.MaxInlineChars > 0 {
		trimmed, info := TruncateInline(result.Content, resolvedFmt, opts.MaxInlineChars)
		if info != nil {
			result.Content = trimmed
			result.Truncation = info
		}
	}

	result.Bytes = len([]byte(result.Content))
	result.Lines = strings.Count(result.Content, "\n")
	return result, nil
}
