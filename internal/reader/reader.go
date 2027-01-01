// Package reader provides on-demand full-content reading from original agent
// files/databases and immutable `.sdx` archive bundles, plus exporter glue.
package reader

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
	"github.com/windviki/sessiondex/internal/search"
)

// ProviderOptionsFromConfig maps *config.Config to provider.Options.
func ProviderOptionsFromConfig(cfg *config.Config) provider.Options {
	if cfg == nil {
		return provider.Options{}
	}
	return provider.Options{
		CacheDir:       cfg.CacheDir,
		ClaudeDir:      cfg.ProviderPath("claude"),
		ZCodeDB:        cfg.ProviderPath("zcode"),
		KimiDir:        cfg.ProviderPath("kimi"),
		DSHDir:         cfg.ProviderPath("dsh"),
		QoderDir:       cfg.ProviderPath("qoder"),
		OpenCodeDB:     cfg.ProviderPath("opencode"),
		AntigravityDir: cfg.ProviderPath("antigravity"),
		CopilotDir:     cfg.ProviderPath("copilot"),
	}
}

func archiveProviderFromConfig(cfg *config.Config) *archive.ArchiveProvider {
	var mounts []model.ArchiveMount
	if cfg != nil {
		mounts = cfg.ResolvedArchiveMounts()
	}
	return archive.NewArchiveProvider(mounts)
}

// ProviderForSession transparently dispatches between live provider.Provider
// and *archive.ArchiveProvider for meta.
func ProviderForSession(cfg *config.Config, meta model.SessionMeta) (provider.Provider, error) {
	if meta.EffectiveStorage() == "archive" ||
		meta.ArchiveMount != "" ||
		strings.HasPrefix(meta.FilePath, archive.SDXURIPrefix) {
		return archiveProviderFromConfig(cfg), nil
	}
	return provider.GetProvider(ProviderOptionsFromConfig(cfg), meta.Agent)
}

// ProviderForLocator transparently dispatches between live provider.Provider
// and *archive.ArchiveProvider for loc.
func ProviderForLocator(cfg *config.Config, agent string, loc model.Locator) (provider.Provider, error) {
	if loc.Kind == model.LocatorKindSDX {
		return archiveProviderFromConfig(cfg), nil
	}
	return provider.GetProvider(ProviderOptionsFromConfig(cfg), agent)
}

// CheckRelocatedSession checks all configured archive ledgers for a
// `moved_off_host` relocation stub matching (agent, sessionID).
func CheckRelocatedSession(cfg *config.Config, agent, sessionID string) *archive.RelocationStub {
	if cfg == nil {
		return nil
	}
	roots := cfg.AllArchiveRoots()
	if len(roots) == 0 {
		return nil
	}
	stub, err := archive.CheckRelocatedSession(roots, agent, sessionID)
	if err != nil {
		return nil
	}
	return stub
}

// RelocatedCheckFunc returns a search.RelocatedCheckFn wired to cfg for search.NotFoundPayload.
func RelocatedCheckFunc(cfg *config.Config) search.RelocatedCheckFn {
	return func(agent, sessionID string) map[string]any {
		stub := CheckRelocatedSession(cfg, agent, sessionID)
		if stub == nil {
			return nil
		}
		out := map[string]any{
			"agent":           stub.Agent,
			"session_id":      stub.SessionID,
			"root_session_id": stub.RootSessionID,
			"dest_label":      stub.DestLabel,
			"mount_id":        stub.MountID,
			"moved_at":        stub.MovedAt,
			"relpath":         stub.Relpath,
			"batch_id":        stub.BatchID,
			"message":         stub.ToError().Error(),
		}
		return out
	}
}

// ReadSessionOptions filters and transforms messages returned by ReadSessionMessages.
type ReadSessionOptions struct {
	Role               string
	Subagent           *bool
	Tools              []string
	TSFrom             *int64
	TSTo               *int64
	Grep               string
	AroundMessageID    *int64
	Context            int
	Start              *int
	End                *int
	Tail               *int
	Offset             int
	Limit              *int
	IncludeRaw         bool
	MaxTextChars       int
	MaxThinkingChars   int
	MaxToolOutputChars int
	StripReminders     bool
}

// ReadMessage is one hydrated message item returned by ReadSessionMessages.
type ReadMessage struct {
	Index  int                 `json:"index"`
	MsgID  *int64              `json:"msg_id"`
	TS     *string             `json:"ts"`
	Record model.MessageRecord `json:"record"`
	Raw    map[string]any      `json:"raw,omitempty"`
}

// ToMap converts ReadMessage to the exact flat JSON shape produced by Python reader.session_messages.
func (m ReadMessage) ToMap() map[string]any {
	out := m.Record.ToMap()
	out["index"] = m.Index
	out["msg_id"] = m.MsgID
	out["ts"] = m.TS
	if m.Raw != nil {
		out["raw"] = m.Raw
	}
	return out
}

// ReadSessionResult is returned by ReadSessionMessages.
type ReadSessionResult struct {
	Agent         string               `json:"agent"`
	SessionID     string               `json:"session_id"`
	Meta          model.SessionMeta    `json:"-"`
	SessionRow    *index.SessionRow    `json:"-"`
	ArchiveOnline bool                 `json:"archive_online"`
	Usage         model.UsageSummary   `json:"usage"`
	Total         int                  `json:"total"`
	Returned      int                  `json:"returned"`
	Messages      []ReadMessage        `json:"messages"`
	RawMessages   []model.MessageRecord `json:"-"`
	RawRecords    []map[string]any     `json:"-"`
}

// ToMap converts ReadSessionResult to the exact JSON payload returned by Python reader.session_messages.
func (r ReadSessionResult) ToMap() map[string]any {
	msgs := make([]map[string]any, 0, len(r.Messages))
	for _, m := range r.Messages {
		msgs = append(msgs, m.ToMap())
	}
	var msgCount any
	if r.SessionRow != nil {
		msgCount = r.SessionRow.MsgCount
	}
	return map[string]any{
		"agent":      r.Agent,
		"session_id": r.SessionID,
		"session": map[string]any{
			"title":             r.Meta.Title,
			"cwd":               r.Meta.Cwd,
			"subagent":          r.Meta.Subagent,
			"parent_session_id": r.Meta.ParentSessionID,
			"msg_count":         msgCount,
			"storage":           r.Meta.EffectiveStorage(),
			"archived_at":       r.Meta.ArchivedAt,
			"source_host":       r.Meta.SourceHost,
			"archive_mount":     r.Meta.ArchiveMount,
			"archive_online":    r.ArchiveOnline,
			"usage":             r.Usage,
		},
		"total":    r.Total,
		"returned": r.Returned,
		"messages": msgs,
	}
}

func formatLocalISO(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	s := time.UnixMilli(ms).In(time.Local).Format(time.RFC3339)
	return &s
}

func recordMatchesGrep(rec model.MessageRecord, rx *regexp.Regexp) bool {
	if rx.MatchString(rec.Text) || rx.MatchString(rec.Reasoning) {
		return true
	}
	for _, t := range rec.Tools {
		if rx.MatchString(t.Name) || rx.MatchString(t.InputSummary) || rx.MatchString(t.Output) || rx.MatchString(t.ResultPreview) {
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

// ReadSessionMessages resolves (agent, sessionID) in idx and reads full
// untruncated messages from the session's live or `.sdx` archive storage.
//
// Returns:
//   - (*ReadSessionResult, nil) on success
//   - (nil, *model.ArchiveRelocatedError) if unindexed but found in archive relocation ledger
//   - (nil, *model.ArchiveOfflineError) if archived on an offline/unmounted volume
//   - (nil, nil) if session does not exist
func ReadSessionMessages(
	idx *index.Index,
	cfg *config.Config,
	agent, sessionID string,
	opts ReadSessionOptions,
) (*ReadSessionResult, error) {
	row, err := idx.ResolveSession(agent, sessionID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		if stub := CheckRelocatedSession(cfg, agent, sessionID); stub != nil {
			return nil, stub.ToError()
		}
		return nil, nil
	}

	meta := row.ToSessionMeta()
	prov, err := ProviderForSession(cfg, meta)
	if err != nil {
		return nil, err
	}

	targetKey := ""
	if opts.AroundMessageID != nil {
		mrow, err := idx.GetMessage(*opts.AroundMessageID)
		if err != nil {
			return nil, err
		}
		if mrow == nil || mrow.Agent != row.Agent || mrow.SessionRowID != row.ID {
			return nil, fmt.Errorf("around_message_id does not belong to this session")
		}
		targetKey = mrow.MsgKey
	}

	msgIDs, err := idx.MessageIDsForSession(row.ID)
	if err != nil {
		return nil, err
	}

	loaded, err := prov.IterMessages(meta, opts.IncludeRaw)
	if err != nil {
		return nil, err
	}

	type entry struct {
		pos   int
		msgID *int64
		rec   model.MessageRecord
		raw   map[string]any
	}
	allEntries := make([]entry, 0, len(loaded))
	allRecs := make([]model.MessageRecord, 0, len(loaded))
	var allRaws []map[string]any
	if opts.IncludeRaw {
		allRaws = make([]map[string]any, 0, len(loaded))
	}

	for pos, item := range loaded {
		var midPtr *int64
		if mid, ok := msgIDs[item.Record.MessageKey()]; ok {
			v := mid
			midPtr = &v
		}
		allEntries = append(allEntries, entry{
			pos:   pos,
			msgID: midPtr,
			rec:   item.Record,
			raw:   item.Raw,
		})
		allRecs = append(allRecs, item.Record)
		if opts.IncludeRaw {
			allRaws = append(allRaws, item.Raw)
		}
	}

	totalAll := len(allEntries)
	candidates := allEntries
	offset := max(0, opts.Offset)
	limit := opts.Limit
	tail := opts.Tail

	if targetKey != "" {
		center := -1
		for i, c := range candidates {
			if c.rec.MessageKey() == targetKey {
				center = i
				break
			}
		}
		if center >= 0 {
			ctx := max(0, opts.Context)
			lo := max(0, center-ctx)
			hi := min(len(candidates), center+ctx+1)
			candidates = candidates[lo:hi]
			offset = 0
			limit = nil
			tail = nil
		}
	}

	if opts.Start != nil || opts.End != nil {
		sIdx := 0
		eIdx := totalAll
		if opts.Start != nil {
			sIdx = *opts.Start
			if sIdx < 0 {
				sIdx = max(0, totalAll+sIdx)
			}
		}
		if opts.End != nil {
			eIdx = *opts.End
			if eIdx < 0 {
				eIdx = max(0, totalAll+eIdx)
			}
		}
		filtered := make([]entry, 0, len(candidates))
		for _, c := range candidates {
			if c.pos >= sIdx && c.pos < eIdx {
				filtered = append(filtered, c)
			}
		}
		candidates = filtered
	}

	wantRole := strings.ToLower(strings.TrimSpace(opts.Role))
	wantTools := map[string]struct{}{}
	for _, t := range opts.Tools {
		if v := strings.ToLower(strings.TrimSpace(t)); v != "" {
			wantTools[v] = struct{}{}
		}
	}
	hasFilters := wantRole != "" || opts.Subagent != nil || len(wantTools) > 0 || opts.TSFrom != nil || opts.TSTo != nil || strings.TrimSpace(opts.Grep) != ""

	if wantRole != "" || opts.Subagent != nil || len(wantTools) > 0 || opts.TSFrom != nil || opts.TSTo != nil {
		filtered := make([]entry, 0, len(candidates))
		for _, c := range candidates {
			if wantRole != "" && c.rec.Role != wantRole {
				continue
			}
			if opts.Subagent != nil && c.rec.Subagent != *opts.Subagent {
				continue
			}
			if len(wantTools) > 0 {
				matchedTool := false
				for _, t := range c.rec.Tools {
					if _, ok := wantTools[strings.ToLower(t.Name)]; ok {
						matchedTool = true
						break
					}
				}
				if !matchedTool {
					continue
				}
			}
			if opts.TSFrom != nil && c.rec.TSMs < *opts.TSFrom {
				continue
			}
			if opts.TSTo != nil && c.rec.TSMs > *opts.TSTo {
				continue
			}
			filtered = append(filtered, c)
		}
		candidates = filtered
	}

	if grepPat := strings.TrimSpace(opts.Grep); grepPat != "" {
		rx, rxErr := regexp.Compile("(?i)" + grepPat)
		if rxErr != nil {
			rx = regexp.MustCompile("(?i)" + regexp.QuoteMeta(grepPat))
		}
		ctx := 0
		if opts.AroundMessageID == nil && opts.Context > 0 {
			ctx = opts.Context
		}
		keep := make(map[int]struct{})
		for i, c := range candidates {
			if recordMatchesGrep(c.rec, rx) {
				lo := max(0, i-ctx)
				hi := min(len(candidates), i+ctx+1)
				for k := lo; k < hi; k++ {
					keep[k] = struct{}{}
				}
			}
		}
		indices := make([]int, 0, len(keep))
		for k := range keep {
			indices = append(indices, k)
		}
		sort.Ints(indices)
		filtered := make([]entry, 0, len(indices))
		for _, i := range indices {
			filtered = append(filtered, candidates[i])
		}
		candidates = filtered
	}

	matchedCount := len(candidates)
	var outEntries []entry
	if tail != nil && *tail > 0 {
		start := max(0, len(candidates)-*tail)
		outEntries = candidates[start:]
	} else if limit != nil {
		lo := min(offset, len(candidates))
		hi := min(lo+max(0, *limit), len(candidates))
		outEntries = candidates[lo:hi]
	} else {
		lo := min(offset, len(candidates))
		outEntries = candidates[lo:]
	}

	messages := make([]ReadMessage, 0, len(outEntries))
	for _, c := range outEntries {
		rec := c.rec
		if opts.StripReminders && rec.Text != "" {
			rec.Text = exporter.StripSystemReminders(rec.Text)
		}
		if opts.MaxTextChars > 0 && rec.Text != "" {
			rec.Text, _ = model.Clip(rec.Text, opts.MaxTextChars)
		}
		if opts.MaxThinkingChars > 0 && rec.Reasoning != "" {
			rec.Reasoning, _ = model.Clip(rec.Reasoning, opts.MaxThinkingChars)
		}
		if opts.MaxToolOutputChars > 0 && len(rec.Tools) > 0 {
			toolsCopy := make([]model.ToolCall, len(rec.Tools))
			copy(toolsCopy, rec.Tools)
			for i := range toolsCopy {
				if toolsCopy[i].ResultPreview != "" {
					toolsCopy[i].ResultPreview, _ = model.Clip(toolsCopy[i].ResultPreview, opts.MaxToolOutputChars)
				}
			}
			rec.Tools = toolsCopy
		}
		messages = append(messages, ReadMessage{
			Index:  c.pos,
			MsgID:  c.msgID,
			TS:     formatLocalISO(rec.TSMs),
			Record: rec,
			Raw:    c.raw,
		})
	}

	totalOut := totalAll
	if hasFilters {
		totalOut = matchedCount
	}

	return &ReadSessionResult{
		Agent:         row.Agent,
		SessionID:     row.SessionID,
		Meta:          meta,
		SessionRow:    row,
		ArchiveOnline: true,
		Usage:         row.UsageSummary(),
		Total:         totalOut,
		Returned:      len(messages),
		Messages:      messages,
		RawMessages:   allRecs,
		RawRecords:    allRaws,
	}, nil
}

// ReadRaw reads the complete original source record addressed by loc.
func ReadRaw(cfg *config.Config, agent string, loc model.Locator) (map[string]any, error) {
	prov, err := ProviderForLocator(cfg, agent, loc)
	if err != nil {
		return nil, err
	}
	return prov.ReadRaw(loc)
}

var skipContextKeys = map[string]struct{}{
	"signature":   {},
	"uuid":        {},
	"parentUuid":  {},
	"sessionId":   {},
	"tool_use_id": {},
}

func walkStrings(obj any, out *[]string, budget *int) {
	if *budget <= 0 {
		return
	}
	switch v := obj.(type) {
	case string:
		if len(v) > 1 && !strings.HasPrefix(v, "data:") && !strings.HasPrefix(v, "base64:") {
			*out = append(*out, v)
			*budget -= utf8.RuneCountInString(v)
		}
	case map[string]any:
		// Deterministic traversal order
		keys := make([]string, 0, len(v))
		for k := range v {
			if _, skip := skipContextKeys[k]; !skip {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			walkStrings(v[k], out, budget)
			if *budget <= 0 {
				return
			}
		}
	case []any:
		for _, item := range v {
			walkStrings(item, out, budget)
			if *budget <= 0 {
				return
			}
		}
	case []map[string]any:
		for _, item := range v {
			walkStrings(item, out, budget)
			if *budget <= 0 {
				return
			}
		}
	case []string:
		for _, item := range v {
			walkStrings(item, out, budget)
			if *budget <= 0 {
				return
			}
		}
	}
}

func decompressZstdLines(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec, err := zstd.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	data, err := io.ReadAll(dec)
	if err != nil {
		return nil, err
	}
	return bytes.Split(data, []byte("\n")), nil
}

// ReadContextText fetches best-effort full searchable text from the original
// storage addressed by loc for snippet regeneration (matching reader.py:context_text).
func ReadContextText(cfg *config.Config, agent string, loc model.Locator, maxChars ...int) string {
	limit := 200_000
	if len(maxChars) > 0 && maxChars[0] > 0 {
		limit = maxChars[0]
	}

	if loc.Kind == model.LocatorKindSDX {
		return archiveProviderFromConfig(cfg).ReadContextText(loc, limit)
	}

	var out []string
	budget := limit

	switch loc.Kind {
	case model.LocatorKindJSONL, model.LocatorKindCopilotEvents:
		if loc.Path == "" {
			return ""
		}
		f, err := os.Open(loc.Path)
		if err != nil {
			return ""
		}
		defer f.Close()
		start := loc.Line
		br := bufio.NewReaderSize(f, 64*1024)
		for idxLine := 1; budget > 0; idxLine++ {
			line, readErr := br.ReadBytes('\n')
			if len(line) == 0 && readErr != nil {
				break
			}
			if idxLine >= start {
				if idxLine > start+80 {
					break
				}
				if idxLine == 1 {
					line = bytes.TrimPrefix(line, []byte{0xEF, 0xBB, 0xBF})
				}
				var obj any
				if json.Unmarshal(bytes.TrimSpace(line), &obj) == nil {
					walkStrings(obj, &out, &budget)
				}
			}
			if readErr != nil {
				break
			}
		}

	case model.LocatorKindJSONLZst:
		if loc.Path == "" {
			return ""
		}
		lines, err := decompressZstdLines(loc.Path)
		if err != nil {
			return ""
		}
		startIdx := max(0, loc.Line-1)
		endIdx := min(len(lines), startIdx+81)
		for i := startIdx; i < endIdx && budget > 0; i++ {
			var obj any
			if json.Unmarshal(bytes.TrimSpace(lines[i]), &obj) == nil {
				walkStrings(obj, &out, &budget)
			}
		}

	default:
		raw, err := ReadRaw(cfg, agent, loc)
		if err != nil {
			return ""
		}
		walkStrings(raw, &out, &budget)
	}

	return strings.Join(out, "\n")
}

// ContextTextFunc returns a search.ContextTextFn bound to cfg for use with
// search.SearchOptions.ContextText.
func ContextTextFunc(cfg *config.Config) search.ContextTextFn {
	return func(agent string, loc model.Locator) string {
		return ReadContextText(cfg, agent, loc)
	}
}

// ExportSession resolves a session in idx, loads full messages via reader,
// enriches usage/subagent/archive metadata from idx, and delegates rendering to
// exporter.Export. Returns (nil, *model.ArchiveRelocatedError) if relocated,
// (nil, *model.ArchiveOfflineError) if offline, or (nil, nil) if not found.
func ExportSession(
	idx *index.Index,
	cfg *config.Config,
	agent, sessionID string,
	opts exporter.Options,
) (*exporter.ExportResult, error) {
	row, err := idx.ResolveSession(agent, sessionID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		if stub := CheckRelocatedSession(cfg, agent, sessionID); stub != nil {
			return nil, stub.ToError()
		}
		return nil, nil
	}

	meta := row.ToSessionMeta()
	prov, err := ProviderForSession(cfg, meta)
	if err != nil {
		return nil, err
	}

	_, resolvedParts, err := exporter.ResolveFormatAndParts(opts.Format, opts.Parts, opts.PartsList, opts.OutputPath)
	if err != nil {
		return nil, err
	}
	includeRaw := false
	for _, p := range resolvedParts {
		if p == "raw" {
			includeRaw = true
			break
		}
	}

	loaded, err := prov.IterMessages(meta, includeRaw)
	if err != nil {
		return nil, err
	}
	recs := make([]model.MessageRecord, len(loaded))
	var raws []map[string]any
	if includeRaw {
		raws = make([]map[string]any, len(loaded))
	}
	for i, item := range loaded {
		recs[i] = item.Record
		if includeRaw {
			raws[i] = item.Raw
		}
	}

	msgIDs, err := idx.MessageIDsForSession(row.ID)
	if err != nil {
		return nil, err
	}

	if opts.MessageIDs == nil {
		opts.MessageIDs = msgIDs
	}
	if includeRaw && opts.RawRecords == nil {
		opts.RawRecords = raws
	}
	if len(opts.Models) == 0 && row.Models != "" {
		for _, m := range strings.Split(row.Models, ",") {
			if m != "" {
				opts.Models = append(opts.Models, m)
			}
		}
	}
	if opts.MsgCount == 0 {
		opts.MsgCount = row.MsgCount
	}
	if opts.ArchiveInfo == nil {
		online := true
		opts.ArchiveInfo = &exporter.ArchiveSessionInfo{
			Storage:        meta.EffectiveStorage(),
			ArchiveMount:   meta.ArchiveMount,
			ArchiveRelpath: meta.ArchiveRelpath,
			ArchiveOnline:  &online,
			ArchivedAt:     meta.ArchivedAt,
			SourceHost:     meta.SourceHost,
		}
	}
	if opts.Stats == nil {
		var thrArgs []int
		if cfg != nil {
			thrArgs = []int{cfg.CacheMissThreshold}
		}
		if bd, err := idx.SessionUsageBreakdown(row.ID, thrArgs...); err == nil && bd != nil {
			usage := bd.Usage
			mainUsage := bd.MainUsage
			subs := make([]exporter.SubagentStat, 0, len(bd.Subagents))
			for _, s := range bd.Subagents {
				su := s.Usage
				subs = append(subs, exporter.SubagentStat{
					ID:       s.ID,
					Kind:     s.Kind,
					MsgCount: s.MsgCount,
					Usage:    &su,
				})
			}
			misses := make([]exporter.CacheMissEvent, 0, len(bd.CacheMissEvents))
			for _, ev := range bd.CacheMissEvents {
				misses = append(misses, exporter.CacheMissEvent{
					MsgID:            ev.MsgID,
					Reason:           ev.Reason,
					FreshInputTokens: ev.FreshInputTokens,
					InputTokens:      ev.InputTokens,
					CacheHitRate:     ev.CacheHitRate,
				})
			}
			opts.Stats = &exporter.SessionStats{
				Usage:              &usage,
				MainUsage:          &mainUsage,
				Subagents:          subs,
				CacheMissEvents:    misses,
				CacheMissThreshold: bd.CacheMissThreshold,
			}
		}
	}

	return exporter.Export(meta, recs, opts)
}
