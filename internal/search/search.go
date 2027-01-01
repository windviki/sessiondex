package search

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

const maxTermHits = 10

var relaxedNotes = map[string]string{
	"loose": "no message contains every CJK term as an exact substring; showing messages whose bigrams all appear (not necessarily adjacent)",
	"any":   "no message contains every term; showing the best matches for ANY term",
}

// SearchOptions configures SearchMessages and SearchSessions.
type SearchOptions struct {
	Query           string
	Fields          []string
	Agents          []string
	Roles           []string
	Prefer          []string
	DateFrom        string
	DateTo          string
	TSFrom          *int64
	TSTo            *int64
	Tools           []string
	Models          []string
	Cwd             string
	CwdExact        bool
	SessionID       string
	Subagent        *bool
	Storage         string
	Order           string // "bm25" | "ts" | "tokens" | "misses" | "cost"
	Limit           int    // default 50
	Offset          int
	Compact         bool
	Fallback        bool // enable automatic query relaxation ("loose" -> "any") on 0 strict hits
	Relaxed         bool // alias for Fallback
	ExcludeInjected bool // exclude harness-injected role="user" boilerplate
	// ContextText optionally supplies full source text for "[source] ..." snippets
	// when a hit falls outside stored excerpts.
	ContextText ContextTextFn
	// SnippetProvider is an optional interface alternative to ContextText.
	SnippetProvider SnippetProvider
}

func (o SearchOptions) contextFn() ContextTextFn {
	if o.ContextText != nil {
		return o.ContextText
	}
	if o.SnippetProvider != nil {
		return o.SnippetProvider.ContextText
	}
	return nil
}

func (o SearchOptions) resolveBounds() (*int64, *int64, error) {
	tsFrom := o.TSFrom
	tsTo := o.TSTo
	if tsFrom == nil && o.DateFrom != "" {
		v, err := ParseDate(o.DateFrom, false)
		if err != nil {
			return nil, nil, err
		}
		tsFrom = v
	}
	if tsTo == nil && o.DateTo != "" {
		v, err := ParseDate(o.DateTo, true)
		if err != nil {
			return nil, nil, err
		}
		tsTo = v
	}
	return tsFrom, tsTo, nil
}

// MessageSessionInfo is the session summary nested inside each MessageHit.
type MessageSessionInfo struct {
	SessionID     string `json:"session_id"`
	Title         string `json:"title"`
	Cwd           string `json:"cwd"`
	Subagent      bool   `json:"subagent"`
	Storage       string `json:"storage"`
	ArchivedAt    int64  `json:"archived_at"`
	SourceHost    string `json:"source_host"`
	ArchiveMount  string `json:"archive_mount"`
	ArchiveOnline bool   `json:"archive_online"`
}

// MessageHit is one full message-level search hit.
type MessageHit struct {
	ID         int64               `json:"id"`
	Agent      string              `json:"agent"`
	Role       string              `json:"role"`
	Model      string              `json:"model"`
	TS         *string             `json:"ts"`
	TSMs       int64               `json:"ts_ms"`
	Subagent   bool                `json:"subagent"`
	SubagentID string              `json:"subagent_id,omitempty"`
	Tools      []index.StoredTool  `json:"tools"`
	Locator    model.Locator       `json:"locator"`
	Text       string              `json:"text"`
	Reasoning  string              `json:"reasoning"`
	Snippet    string              `json:"snippet"`
	Score      *float64            `json:"score"`
	Session    MessageSessionInfo  `json:"session"`
	Usage      *model.UsageSummary `json:"usage,omitempty"`
}

// CompactMessageHit is the slim agent-facing representation of a MessageHit.
type CompactMessageHit struct {
	ID            int64   `json:"id"`
	Agent         string  `json:"agent"`
	SessionID     string  `json:"session_id,omitempty"`
	Title         string  `json:"title,omitempty"`
	Role          string  `json:"role"`
	TS            *string `json:"ts,omitempty"`
	Subagent      bool    `json:"subagent,omitempty"`
	Storage       string  `json:"storage,omitempty"`
	ArchiveOnline *bool   `json:"archive_online,omitempty"`
	Snippet       string  `json:"snippet"`
}

func toCompactMessageHit(full MessageHit) CompactMessageHit {
	out := CompactMessageHit{
		ID:        full.ID,
		Agent:     full.Agent,
		SessionID: full.Session.SessionID,
		Title:     full.Session.Title,
		Role:      full.Role,
		TS:        full.TS,
		Subagent:  full.Subagent || full.Session.Subagent,
		Snippet:   PlainSnippet(full.Snippet),
	}
	if full.Session.Storage == "archive" {
		out.Storage = "archive"
		if !full.Session.ArchiveOnline {
			f := false
			out.ArchiveOnline = &f
		}
	}
	return out
}

// MessageSearchResult is the return payload of SearchMessages.
type MessageSearchResult struct {
	Total        int                 `json:"total"`
	Relaxed      string              `json:"relaxed,omitempty"`
	StrictTotal  *int                `json:"strict_total,omitempty"`
	Note         string              `json:"note,omitempty"`
	TermHits     map[string]int      `json:"term_hits,omitempty"`
	InjectedHits int                 `json:"injected_hits,omitempty"`
	Items        []MessageHit        `json:"items"`
	CompactItems []CompactMessageHit `json:"-"`
	Compact      bool                `json:"-"`
}

// MarshalJSON serializes MessageSearchResult with "items" containing
// CompactItems when Compact is true, matching Python search_messages(compact=True).
func (r MessageSearchResult) MarshalJSON() ([]byte, error) {
	type wire struct {
		Total        int            `json:"total"`
		Relaxed      string         `json:"relaxed,omitempty"`
		StrictTotal  *int           `json:"strict_total,omitempty"`
		Note         string         `json:"note,omitempty"`
		TermHits     map[string]int `json:"term_hits,omitempty"`
		InjectedHits int            `json:"injected_hits,omitempty"`
		Items        any            `json:"items"`
	}
	var items any = r.Items
	if r.Compact {
		if r.CompactItems == nil {
			items = []CompactMessageHit{}
		} else {
			items = r.CompactItems
		}
	} else if r.Items == nil {
		items = []MessageHit{}
	}
	return json.Marshal(wire{
		Total:        r.Total,
		Relaxed:      r.Relaxed,
		StrictTotal:  r.StrictTotal,
		Note:         r.Note,
		TermHits:     r.TermHits,
		InjectedHits: r.InjectedHits,
		Items:        items,
	})
}

// SessionHit is one full session-level search hit.
type SessionHit struct {
	Agent           string             `json:"agent"`
	SessionID       string             `json:"session_id"`
	Title           string             `json:"title"`
	Cwd             string             `json:"cwd"`
	Subagent        bool               `json:"subagent"`
	ParentSessionID string             `json:"parent_session_id"`
	Storage         string             `json:"storage"`
	ArchivedAt      int64              `json:"archived_at"`
	SourceHost      string             `json:"source_host"`
	ArchiveMount    string             `json:"archive_mount"`
	ArchiveOnline   bool               `json:"archive_online"`
	FirstTS         *string            `json:"first_ts"`
	LastTS          *string            `json:"last_ts"`
	MsgCount        int                `json:"msg_count"`
	MatchedMessages int                `json:"matched_messages"`
	Models          []string           `json:"models"`
	BestMessageID   *int64             `json:"best_message_id"`
	BestSnippet     string             `json:"best_snippet,omitempty"`
	Usage           model.UsageSummary `json:"usage"`
}

// CompactSessionHit is the slim agent-facing representation of a SessionHit.
type CompactSessionHit struct {
	Agent           string              `json:"agent"`
	SessionID       string              `json:"session_id"`
	Title           string              `json:"title,omitempty"`
	Cwd             string              `json:"cwd,omitempty"`
	FirstTS         *string             `json:"first_ts,omitempty"`
	LastTS          *string             `json:"last_ts,omitempty"`
	MsgCount        int                 `json:"msg_count,omitempty"`
	MatchedMessages int                 `json:"matched_messages,omitempty"`
	Models          []string            `json:"models,omitempty"`
	BestMessageID   *int64              `json:"best_message_id,omitempty"`
	BestSnippet     string              `json:"best_snippet,omitempty"`
	Subagent        bool                `json:"subagent,omitempty"`
	ParentSessionID string              `json:"parent_session_id,omitempty"`
	Storage         string              `json:"storage,omitempty"`
	ArchiveOnline   *bool               `json:"archive_online,omitempty"`
	Usage           *model.UsageSummary `json:"usage,omitempty"`
}

func toCompactSessionHit(full SessionHit, includeUsage bool) CompactSessionHit {
	out := CompactSessionHit{
		Agent:           full.Agent,
		SessionID:       full.SessionID,
		Title:           full.Title,
		Cwd:             full.Cwd,
		FirstTS:         full.FirstTS,
		LastTS:          full.LastTS,
		MsgCount:        full.MsgCount,
		MatchedMessages: full.MatchedMessages,
		Models:          full.Models,
		BestMessageID:   full.BestMessageID,
		BestSnippet:     PlainSnippet(full.BestSnippet),
		Subagent:        full.Subagent,
		ParentSessionID: full.ParentSessionID,
	}
	if full.Storage == "archive" {
		out.Storage = "archive"
		if !full.ArchiveOnline {
			f := false
			out.ArchiveOnline = &f
		}
	}
	if includeUsage {
		u := full.Usage
		out.Usage = &u
	}
	return out
}

// SessionSearchResult is the return payload of SearchSessions.
type SessionSearchResult struct {
	Total        int                 `json:"total"`
	Relaxed      string              `json:"relaxed,omitempty"`
	StrictTotal  *int                `json:"strict_total,omitempty"`
	Note         string              `json:"note,omitempty"`
	TermHits     map[string]int      `json:"term_hits,omitempty"`
	InjectedHits int                 `json:"injected_hits,omitempty"`
	Items        []SessionHit        `json:"items"`
	CompactItems []CompactSessionHit `json:"-"`
	Compact      bool                `json:"-"`
}

// MarshalJSON serializes SessionSearchResult with "items" containing
// CompactItems when Compact is true.
func (r SessionSearchResult) MarshalJSON() ([]byte, error) {
	type wire struct {
		Total        int            `json:"total"`
		Relaxed      string         `json:"relaxed,omitempty"`
		StrictTotal  *int           `json:"strict_total,omitempty"`
		Note         string         `json:"note,omitempty"`
		TermHits     map[string]int `json:"term_hits,omitempty"`
		InjectedHits int            `json:"injected_hits,omitempty"`
		Items        any            `json:"items"`
	}
	var items any = r.Items
	if r.Compact {
		if r.CompactItems == nil {
			items = []CompactSessionHit{}
		} else {
			items = r.CompactItems
		}
	} else if r.Items == nil {
		items = []SessionHit{}
	}
	return json.Marshal(wire{
		Total:        r.Total,
		Relaxed:      r.Relaxed,
		StrictTotal:  r.StrictTotal,
		Note:         r.Note,
		TermHits:     r.TermHits,
		InjectedHits: r.InjectedHits,
		Items:        items,
	})
}

func resolveSessionFilter(idx *index.Index, agents []string, sessionID string) (string, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return "", nil
	}
	var normAgents []string
	for _, a := range agents {
		if v := strings.ToLower(strings.TrimSpace(a)); v != "" {
			normAgents = append(normAgents, v)
		}
	}
	agHint := ""
	if len(normAgents) == 1 {
		agHint = normAgents[0]
	}
	row, err := idx.ResolveSession(agHint, sid)
	if err != nil {
		return "", err
	}
	if row != nil {
		if len(normAgents) == 0 {
			return row.SessionID, nil
		}
		for _, a := range normAgents {
			if row.Agent == a {
				return row.SessionID, nil
			}
		}
	}
	return sid, nil
}

type relaxedCandidate struct {
	mode string
	expr string
}

func relaxedCandidates(q string, terms []tokenize.FTSTerm, normFields []string, match string) []relaxedCandidate {
	var out []relaxedCandidate
	tried := map[string]struct{}{match: {}}
	hasCJKPhrase := false
	for _, t := range terms {
		if t.Kind == tokenize.TermKindCJK && len(t.Tokens) > 1 {
			hasCJKPhrase = true
			break
		}
	}
	if hasCJKPhrase {
		if expr, err := tokenize.FTSQueryLoose(q, normFields...); err == nil && expr != "" {
			if _, ok := tried[expr]; !ok {
				out = append(out, relaxedCandidate{mode: "loose", expr: expr})
				tried[expr] = struct{}{}
			}
		}
	}
	if len(terms) > 1 {
		if expr, err := tokenize.FTSQueryAny(q, normFields...); err == nil && expr != "" {
			if _, ok := tried[expr]; !ok {
				out = append(out, relaxedCandidate{mode: "any", expr: expr})
				tried[expr] = struct{}{}
			}
		}
	}
	return out
}

func computeTermHits(idx *index.Index, terms []tokenize.FTSTerm, normFields []string, joinSQL, where string, params []any) (map[string]int, error) {
	out := make(map[string]int, min(len(terms), maxTermHits))
	for _, term := range terms {
		label := tokenize.FTSTermLabel(term)
		if _, exists := out[label]; exists {
			continue
		}
		if len(out) >= maxTermHits {
			break
		}
		expr, err := tokenize.FTSScope(tokenize.FTSTermExpr(term, false), normFields)
		if err != nil {
			return nil, err
		}
		args := make([]any, 0, len(params)+1)
		args = append(args, expr)
		args = append(args, params...)
		var n int
		if err := idx.ReadConn().QueryRow(
			fmt.Sprintf("SELECT COUNT(*) %s WHERE messages_fts MATCH ? AND %s", joinSQL, where),
			args...,
		).Scan(&n); err != nil {
			return nil, err
		}
		out[label] = n
	}
	return out, nil
}

func countInjectedHits(idx *index.Index, match string, f Filters, joinSessions string, distinctSessions bool) (int, error) {
	unfiltered := f
	unfiltered.ExcludeInjected = false
	whereAll, paramsAll := unfiltered.SQL("m", "s")
	var joinSQL, cond string
	var args []any
	if match != "" {
		joinSQL = "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid" + joinSessions
		cond = "messages_fts MATCH ? AND " + whereAll
		args = append(args, match)
	} else {
		joinSQL = "FROM messages m" + joinSessions
		cond = whereAll
	}
	args = append(args, paramsAll...)
	agg := "COUNT(*)"
	if distinctSessions {
		agg = "COUNT(DISTINCT s.id)"
	}
	var n int
	if err := idx.ReadConn().QueryRow(fmt.Sprintf("SELECT %s %s WHERE %s", agg, joinSQL, cond), args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

const msgHydrateColumns = `
	m.id, m.agent, m.role, m.model, m.ts_ms, m.subagent, m.subagent_id,
	m.tools, m.locator, m.text, m.reasoning,
	m.input_tokens, m.fresh_input_tokens, m.cache_read_tokens, m.cache_write_tokens,
	m.output_tokens, m.reasoning_tokens, m.cost_usd,
	s.session_id, s.title, s.cwd, s.subagent,
	s.storage, s.archived_at, s.source_host, s.archive_mount,
	CASE WHEN s.storage = 'archive' THEN COALESCE(am.online, 0) ELSE 1 END
`

type rawMsgScan struct {
	id, tsMs                                      int64
	agent, role, modelName, subID                 string
	toolsJSON, locatorJSON, text, reasoning       string
	subInt, inTok, freshTok, cRead, cWrite        int
	outTok, reasTok                               int
	cost                                          sql.NullFloat64
	sessID, sessTitle, sessCwd                    string
	sessSubInt                                    int
	sessStorage                                   string
	sessArchivedAt                                int64
	sessSourceHost, sessArchiveMount              string
	sessArchiveOnlineInt                          int
	score                                         sql.NullFloat64
}

func hydrateMessageHit(r rawMsgScan, query string, ctxFn ContextTextFn) MessageHit {
	var tools []index.StoredTool
	if r.toolsJSON != "" {
		_ = json.Unmarshal([]byte(r.toolsJSON), &tools)
	}
	if tools == nil {
		tools = []index.StoredTool{}
	}
	var loc model.Locator
	if r.locatorJSON != "" {
		_ = json.Unmarshal([]byte(r.locatorJSON), &loc)
	}

	snippet := MakeSnippet(r.text, query, 160)
	if query != "" && !strings.Contains(snippet, "<mark>") {
		if rSnip := MakeSnippet(r.reasoning, query, 160); rSnip != "" {
			snippet = "[thinking] " + rSnip
		}
	}
	if query != "" && !strings.Contains(snippet, "<mark>") {
		var pb strings.Builder
		for i, t := range tools {
			if i > 0 {
				pb.WriteByte(' ')
			}
			pb.WriteString(t.Name)
			pb.WriteByte(' ')
			pb.WriteString(t.InputSummary)
			pb.WriteByte(' ')
			pb.WriteString(t.OutputPreview)
		}
		if tSnip := MakeSnippet(pb.String(), query, 160); tSnip != "" && strings.Contains(tSnip, "<mark>") {
			snippet = "[tools] " + tSnip
		}
	}
	if query != "" && !strings.Contains(snippet, "<mark>") {
		if deep := deepSnippet(r.agent, loc, query, ctxFn); deep != "" {
			snippet = deep
		}
	}
	if snippet == "" {
		if len(tools) > 0 {
			var parts []string
			for i, t := range tools {
				if i >= 5 {
					break
				}
				if t.Name == "" {
					continue
				}
				item := strings.TrimSpace(t.Name + " " + t.InputSummary)
				if item != "" {
					parts = append(parts, item)
				}
			}
			if len(parts) > 0 {
				snippet = "[tools] " + MakeSnippet(strings.Join(parts, "; "), "", 160)
			}
		} else if r.reasoning != "" {
			snippet = "[thinking] " + MakeSnippet(r.reasoning, "", 160)
		}
	}

	storage := r.sessStorage
	if storage == "" {
		storage = "live"
	}
	archiveOnline := true
	if storage == "archive" {
		archiveOnline = r.sessArchiveOnlineInt != 0
	}

	var scorePtr *float64
	if r.score.Valid {
		v := model.RoundFloat(r.score.Float64, 3)
		scorePtr = &v
	}

	var usagePtr *model.UsageSummary
	var costPtr *float64
	if r.cost.Valid && r.cost.Float64 > 0 {
		v := r.cost.Float64
		costPtr = &v
	}
	hasUsage := r.inTok != 0 || r.outTok != 0 || r.cRead != 0 || r.cWrite != 0 || r.reasTok != 0 || costPtr != nil
	if hasUsage {
		isMiss := model.IsLargeCacheMiss(r.inTok, r.freshTok, r.cRead)
		misses, missToks := 0, 0
		if isMiss {
			misses = 1
			missToks = r.freshTok
		}
		u := model.NewUsageSummary(r.inTok, r.freshTok, r.cRead, r.cWrite, r.outTok, r.reasTok, costPtr, misses, missToks)
		usagePtr = &u
	}

	return MessageHit{
		ID:         r.id,
		Agent:      r.agent,
		Role:       r.role,
		Model:      r.modelName,
		TS:         FormatISO(r.tsMs),
		TSMs:       r.tsMs,
		Subagent:   r.subInt != 0,
		SubagentID: r.subID,
		Tools:      tools,
		Locator:    loc,
		Text:       r.text,
		Reasoning:  r.reasoning,
		Snippet:    snippet,
		Score:      scorePtr,
		Session: MessageSessionInfo{
			SessionID:     r.sessID,
			Title:         r.sessTitle,
			Cwd:           r.sessCwd,
			Subagent:      r.sessSubInt != 0,
			Storage:       storage,
			ArchivedAt:    r.sessArchivedAt,
			SourceHost:    r.sessSourceHost,
			ArchiveMount:  r.sessArchiveMount,
			ArchiveOnline: archiveOnline,
		},
		Usage: usagePtr,
	}
}

func snippetForMessage(idx *index.Index, msgID int64, query string, ctxFn ContextTextFn) string {
	var r rawMsgScan
	err := idx.ReadConn().QueryRow(`
		SELECT `+msgHydrateColumns+`
		FROM messages m
		JOIN sessions s ON s.id = m.session_rowid
		LEFT JOIN archive_mounts am ON am.mount_id = s.archive_mount
		WHERE m.id = ?`,
		msgID,
	).Scan(
		&r.id, &r.agent, &r.role, &r.modelName, &r.tsMs, &r.subInt, &r.subID,
		&r.toolsJSON, &r.locatorJSON, &r.text, &r.reasoning,
		&r.inTok, &r.freshTok, &r.cRead, &r.cWrite, &r.outTok, &r.reasTok, &r.cost,
		&r.sessID, &r.sessTitle, &r.sessCwd, &r.sessSubInt,
		&r.sessStorage, &r.sessArchivedAt, &r.sessSourceHost, &r.sessArchiveMount,
		&r.sessArchiveOnlineInt,
	)
	if err != nil {
		return ""
	}
	return hydrateMessageHit(r, query, ctxFn).Snippet
}

// SearchMessages executes message-level FTS5 + SQL filter search with full
// parity to Python search.search_messages().
func SearchMessages(idx *index.Index, opts SearchOptions) (*MessageSearchResult, error) {
	normFields, err := tokenize.NormalizeFields(opts.Fields)
	if err != nil {
		return nil, err
	}
	tsFrom, tsTo, err := opts.resolveBounds()
	if err != nil {
		return nil, err
	}
	resolvedSID, err := resolveSessionFilter(idx, opts.Agents, opts.SessionID)
	if err != nil {
		return nil, err
	}
	toolsIndexed, err := idx.ToolsIndexed()
	if err != nil {
		return nil, err
	}
	f, err := NewFilters(
		opts.Agents, opts.Roles, tsFrom, tsTo, opts.Tools,
		opts.Cwd, opts.CwdExact, resolvedSID, opts.Subagent, opts.Models,
		toolsIndexed, opts.ExcludeInjected, opts.Storage,
	)
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	order := strings.ToLower(strings.TrimSpace(opts.Order))
	if order == "" {
		order = "bm25"
	}

	where, params := f.SQL("m", "s")
	const joinSessions = " JOIN sessions s ON s.id = m.session_rowid"
	const joinMounts = " LEFT JOIN archive_mounts am ON am.mount_id = s.archive_mount"

	var terms []tokenize.FTSTerm
	var match string
	if strings.TrimSpace(opts.Query) != "" {
		terms = tokenize.FTSTerms(opts.Query)
		if len(terms) > 0 {
			match, err = tokenize.FTSQuery(opts.Query, normFields...)
			if err != nil {
				return nil, err
			}
		}
	}

	preferClause := ""
	var wantedPrefer []string
	for _, p := range opts.Prefer {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "user" || lp == "assistant" {
			wantedPrefer = append(wantedPrefer, lp)
		}
	}
	if len(wantedPrefer) > 0 {
		var cases []string
		for _, r := range wantedPrefer {
			cases = append(cases, fmt.Sprintf("WHEN m.role='%s' THEN 0", r))
		}
		preferClause = fmt.Sprintf("CASE %s ELSE 1 END ASC, ", strings.Join(cases, " "))
	}

	run := func(expr string) (int, []rawMsgScan, error) {
		var joinSQL, cond, rankExpr, scoreCol string
		var mparams []any
		if expr != "" {
			joinSQL = "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid" + joinSessions
			cond = "messages_fts MATCH ? AND " + where
			mparams = append(mparams, expr)
			rankExpr = "bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)"
			scoreCol = ", " + rankExpr + " AS score"
		} else {
			joinSQL = "FROM messages m" + joinSessions
			cond = where
			scoreCol = ", NULL AS score"
		}
		mparams = append(mparams, params...)

		orderSQL := preferClause + "m.ts_ms DESC"
		if expr != "" && order != "ts" {
			orderSQL = preferClause + rankExpr + " ASC"
		}

		var total int
		if err := idx.ReadConn().QueryRow(
			fmt.Sprintf("SELECT COUNT(*) %s WHERE %s", joinSQL, cond),
			mparams...,
		).Scan(&total); err != nil {
			return 0, nil, err
		}

		qArgs := append(append([]any{}, mparams...), limit, offset)
		rows, err := idx.ReadConn().Query(
			fmt.Sprintf("SELECT %s%s %s%s WHERE %s ORDER BY %s LIMIT ? OFFSET ?",
				msgHydrateColumns, scoreCol, joinSQL, joinMounts, cond, orderSQL),
			qArgs...,
		)
		if err != nil {
			return 0, nil, err
		}
		defer rows.Close()

		var out []rawMsgScan
		for rows.Next() {
			var r rawMsgScan
			if err := rows.Scan(
				&r.id, &r.agent, &r.role, &r.modelName, &r.tsMs, &r.subInt, &r.subID,
				&r.toolsJSON, &r.locatorJSON, &r.text, &r.reasoning,
				&r.inTok, &r.freshTok, &r.cRead, &r.cWrite, &r.outTok, &r.reasTok, &r.cost,
				&r.sessID, &r.sessTitle, &r.sessCwd, &r.sessSubInt,
				&r.sessStorage, &r.sessArchivedAt, &r.sessSourceHost, &r.sessArchiveMount,
				&r.sessArchiveOnlineInt, &r.score,
			); err != nil {
				return 0, nil, err
			}
			out = append(out, r)
		}
		return total, out, rows.Err()
	}

	total, rawRows, err := run(match)
	if err != nil {
		return nil, err
	}

	relaxedMode := ""
	ranLoose := false
	doFallback := opts.Fallback || opts.Relaxed
	if match != "" && doFallback && total == 0 {
		for _, cand := range relaxedCandidates(opts.Query, terms, normFields, match) {
			if cand.mode == "loose" {
				ranLoose = true
			}
			total, rawRows, err = run(cand.expr)
			if err != nil {
				return nil, err
			}
			if total > 0 {
				relaxedMode = cand.mode
				break
			}
		}
	}

	res := &MessageSearchResult{
		Total:   total,
		Compact: opts.Compact,
	}
	if relaxedMode != "" {
		zero := 0
		res.Relaxed = relaxedMode
		res.StrictTotal = &zero
		res.Note = relaxedNotes[relaxedMode]
	}

	if match != "" && (total == 0 || relaxedMode == "any") {
		if total == 0 && len(terms) == 1 && (ranLoose || !(terms[0].Kind == tokenize.TermKindCJK && len(terms[0].Tokens) > 1)) {
			res.TermHits = map[string]int{tokenize.FTSTermLabel(terms[0]): 0}
		} else {
			ftsJoin := "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid" + joinSessions
			th, err := computeTermHits(idx, terms, normFields, ftsJoin, where, params)
			if err != nil {
				return nil, err
			}
			res.TermHits = th
		}
	}

	if total == 0 && opts.ExcludeInjected {
		injHits, err := countInjectedHits(idx, match, f, joinSessions, false)
		if err != nil {
			return nil, err
		}
		if injHits > 0 {
			res.InjectedHits = injHits
			res.Note = fmt.Sprintf(
				"%d match(es) exist in harness-injected user rows (excluded by default); pass include_injected=true (CLI: --include-injected) to include them",
				injHits,
			)
		}
	}

	ctxFn := opts.contextFn()
	items := make([]MessageHit, 0, len(rawRows))
	for _, rr := range rawRows {
		items = append(items, hydrateMessageHit(rr, opts.Query, ctxFn))
	}
	res.Items = items
	if opts.Compact {
		compact := make([]CompactMessageHit, 0, len(items))
		for _, it := range items {
			compact = append(compact, toCompactMessageHit(it))
		}
		res.CompactItems = compact
	}
	return res, nil
}

// SearchSessions executes session-level search (SQL-only aggregation for
// filter-only queries; lightweight FTS hit aggregation up to 5000 messages
// with page-only snippet hydration when Query is set).
func SearchSessions(idx *index.Index, opts SearchOptions) (*SessionSearchResult, error) {
	normFields, err := tokenize.NormalizeFields(opts.Fields)
	if err != nil {
		return nil, err
	}
	tsFrom, tsTo, err := opts.resolveBounds()
	if err != nil {
		return nil, err
	}
	resolvedSID, err := resolveSessionFilter(idx, opts.Agents, opts.SessionID)
	if err != nil {
		return nil, err
	}
	toolsIndexed, err := idx.ToolsIndexed()
	if err != nil {
		return nil, err
	}
	f, err := NewFilters(
		opts.Agents, opts.Roles, tsFrom, tsTo, opts.Tools,
		opts.Cwd, opts.CwdExact, resolvedSID, opts.Subagent, opts.Models,
		toolsIndexed, opts.ExcludeInjected, opts.Storage,
	)
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	where, params := f.SQL("m", "s")
	const joinSessions = " JOIN sessions s ON s.id = m.session_rowid"

	var terms []tokenize.FTSTerm
	var match string
	if strings.TrimSpace(opts.Query) != "" {
		terms = tokenize.FTSTerms(opts.Query)
		if len(terms) > 0 {
			match, err = tokenize.FTSQuery(opts.Query, normFields...)
			if err != nil {
				return nil, err
			}
		}
	}

	orderLower := strings.ToLower(strings.TrimSpace(opts.Order))
	keepUsageInCompact := orderLower == "tokens" || orderLower == "misses" || orderLower == "cost"

	wantedPrefer := map[string]struct{}{}
	var preferSorted []string
	for _, p := range opts.Prefer {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "user" || lp == "assistant" {
			if _, ok := wantedPrefer[lp]; !ok {
				wantedPrefer[lp] = struct{}{}
				preferSorted = append(preferSorted, lp)
			}
		}
	}
	sort.Strings(preferSorted)

	// Filter-only path: exact SQL aggregation across entire index.
	if match == "" {
		prefExpr := "1"
		if len(preferSorted) > 0 {
			var cases []string
			for _, r := range preferSorted {
				cases = append(cases, fmt.Sprintf("WHEN m.role='%s' THEN 0", r))
			}
			prefExpr = fmt.Sprintf("MIN(CASE %s ELSE 1 END)", strings.Join(cases, " "))
		}

		var total int
		if err := idx.ReadConn().QueryRow(
			fmt.Sprintf("SELECT COUNT(DISTINCT s.id) FROM messages m JOIN sessions s ON s.id = m.session_rowid WHERE %s", where),
			params...,
		).Scan(&total); err != nil {
			return nil, err
		}

		effOrder := orderLower
		if effOrder == "" {
			effOrder = "ts"
		}
		var sessOrderSQL string
		switch effOrder {
		case "tokens":
			sessOrderSQL = "(s.input_tokens + s.output_tokens) DESC, latest_ts DESC"
		case "misses":
			sessOrderSQL = "s.large_cache_misses DESC, s.large_cache_miss_tokens DESC, latest_ts DESC"
		case "cost":
			sessOrderSQL = "COALESCE(s.cost_usd, -1) DESC, (s.input_tokens + s.output_tokens) DESC, latest_ts DESC"
		default:
			sessOrderSQL = "latest_ts DESC"
		}

		qArgs := append(append([]any{}, params...), limit, offset)
		rows, err := idx.ReadConn().Query(fmt.Sprintf(`
			SELECT s.id, s.agent, s.session_id, s.title, s.cwd,
			       s.subagent, s.parent_session_id, s.first_ts, s.last_ts,
			       s.msg_count, s.models,
			       s.storage, s.archived_at, s.source_host, s.archive_mount,
			       CASE WHEN s.storage = 'archive' THEN COALESCE(am.online, 0) ELSE 1 END AS archive_online,
			       s.input_tokens, s.fresh_input_tokens, s.cache_read_tokens,
			       s.cache_write_tokens, s.output_tokens, s.reasoning_tokens,
			       s.cost_usd, s.large_cache_misses, s.large_cache_miss_tokens,
			       COUNT(*) AS matched, MAX(m.ts_ms) AS latest_ts,
			       MAX(m.id) AS latest_msg_id,
			       %s AS pref_rank
			FROM messages m
			JOIN sessions s ON s.id = m.session_rowid
			LEFT JOIN archive_mounts am ON am.mount_id = s.archive_mount
			WHERE %s
			GROUP BY s.id
			ORDER BY pref_rank ASC, %s
			LIMIT ? OFFSET ?`, prefExpr, where, sessOrderSQL),
			qArgs...,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		items := []SessionHit{}
		for rows.Next() {
			var (
				srow, firstTS, lastTS, archivedAt, latestTS               int64
				latestMsgID                                               sql.NullInt64
				agent, sid, title, cwd, parentID, modelsStr               string
				storage, sourceHost, archiveMount                         string
				subInt, archiveOnlineInt, msgCount, matched, prefRank     int
				inTok, freshTok, cRead, cWrite, outTok, reasTok, mC, mTok int
				cost                                                      sql.NullFloat64
			)
			if err := rows.Scan(
				&srow, &agent, &sid, &title, &cwd,
				&subInt, &parentID, &firstTS, &lastTS,
				&msgCount, &modelsStr,
				&storage, &archivedAt, &sourceHost, &archiveMount, &archiveOnlineInt,
				&inTok, &freshTok, &cRead, &cWrite, &outTok, &reasTok,
				&cost, &mC, &mTok,
				&matched, &latestTS, &latestMsgID, &prefRank,
			); err != nil {
				return nil, err
			}
			if storage == "" {
				storage = "live"
			}
			online := true
			if storage == "archive" {
				online = archiveOnlineInt != 0
			}
			effLast := lastTS
			if effLast == 0 {
				effLast = latestTS
			}
			effMsgCount := msgCount
			if effMsgCount == 0 {
				effMsgCount = matched
			}
			var bestID *int64
			if latestMsgID.Valid && latestMsgID.Int64 > 0 {
				v := latestMsgID.Int64
				bestID = &v
			}
			var costPtr *float64
			if cost.Valid && cost.Float64 > 0 {
				v := cost.Float64
				costPtr = &v
			}
			items = append(items, SessionHit{
				Agent:           agent,
				SessionID:       sid,
				Title:           title,
				Cwd:             cwd,
				Subagent:        subInt != 0,
				ParentSessionID: parentID,
				Storage:         storage,
				ArchivedAt:      archivedAt,
				SourceHost:      sourceHost,
				ArchiveMount:    archiveMount,
				ArchiveOnline:   online,
				FirstTS:         FormatISO(firstTS),
				LastTS:          FormatISO(effLast),
				MsgCount:        effMsgCount,
				MatchedMessages: matched,
				Models:          splitModels(modelsStr),
				BestMessageID:   bestID,
				Usage:           model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, costPtr, mC, mTok),
			})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}

		res := &SessionSearchResult{
			Total:   total,
			Items:   items,
			Compact: opts.Compact,
		}
		if opts.Compact {
			compact := make([]CompactSessionHit, 0, len(items))
			for _, it := range items {
				compact = append(compact, toCompactSessionHit(it, keepUsageInCompact))
			}
			res.CompactItems = compact
		}
		if total == 0 && opts.ExcludeInjected {
			injHits, err := countInjectedHits(idx, "", f, joinSessions, true)
			if err != nil {
				return nil, err
			}
			if injHits > 0 {
				res.InjectedHits = injHits
				res.Note = fmt.Sprintf(
					"%d session(s) match only in harness-injected user rows (excluded by default); pass include_injected=true (CLI: --include-injected) to include them",
					injHits,
				)
			}
		}
		return res, nil
	}

	// Full-text session aggregation: lightweight hit scan (up to 5000 messages).
	const rankExpr = "bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)"
	effOrder := orderLower
	if effOrder == "" {
		effOrder = "bm25"
	}
	preferClause := ""
	if len(preferSorted) > 0 {
		var cases []string
		for _, r := range preferSorted {
			cases = append(cases, fmt.Sprintf("WHEN m.role='%s' THEN 0", r))
		}
		preferClause = fmt.Sprintf("CASE %s ELSE 1 END ASC, ", strings.Join(cases, " "))
	}
	orderSQL := preferClause + rankExpr + " ASC"
	if effOrder == "ts" {
		orderSQL = preferClause + "m.ts_ms DESC"
	}
	ftsJoin := "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid" + joinSessions

	type ftsHit struct {
		id         int64
		sessionRow int64
		agent      string
		role       string
		tsMs       int64
		score      float64
	}
	fetchHits := func(expr string) ([]ftsHit, error) {
		args := make([]any, 0, len(params)+1)
		args = append(args, expr)
		args = append(args, params...)
		rows, err := idx.ReadConn().Query(
			fmt.Sprintf("SELECT m.id, m.session_rowid, m.agent, m.role, m.ts_ms, %s AS score %s WHERE messages_fts MATCH ? AND %s ORDER BY %s LIMIT 5000",
				rankExpr, ftsJoin, where, orderSQL),
			args...,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []ftsHit
		for rows.Next() {
			var h ftsHit
			if err := rows.Scan(&h.id, &h.sessionRow, &h.agent, &h.role, &h.tsMs, &h.score); err != nil {
				return nil, err
			}
			out = append(out, h)
		}
		return out, rows.Err()
	}

	hitRows, err := fetchHits(match)
	if err != nil {
		return nil, err
	}
	relaxedMode := ""
	ranLoose := false
	doFallback := opts.Fallback || opts.Relaxed
	if doFallback && len(hitRows) == 0 {
		for _, cand := range relaxedCandidates(opts.Query, terms, normFields, match) {
			if cand.mode == "loose" {
				ranLoose = true
			}
			hitRows, err = fetchHits(cand.expr)
			if err != nil {
				return nil, err
			}
			if len(hitRows) > 0 {
				relaxedMode = cand.mode
				break
			}
		}
	}

	type sessGroup struct {
		srow      int64
		agent     string
		matched   int
		best      float64
		bestMsgID int64
		bestPref  bool
		latest    int64
		preferred bool
	}
	groups := make(map[int64]*sessGroup)
	groupOrder := make([]*sessGroup, 0)
	for _, h := range hitRows {
		_, isPref := wantedPrefer[h.role]
		g, ok := groups[h.sessionRow]
		if !ok {
			g = &sessGroup{
				srow:      h.sessionRow,
				agent:     h.agent,
				best:      h.score,
				bestMsgID: h.id,
				bestPref:  isPref,
				latest:    h.tsMs,
				preferred: isPref,
			}
			groups[h.sessionRow] = g
			groupOrder = append(groupOrder, g)
		}
		g.matched++
		if isPref {
			g.preferred = true
		}
		if (isPref && !g.bestPref) ||
			(isPref == g.bestPref &&
				((effOrder == "ts" && h.tsMs > g.latest) || (effOrder != "ts" && h.score < g.best))) {
			g.best = h.score
			g.bestMsgID = h.id
			g.bestPref = isPref
		}
		if h.tsMs > g.latest {
			g.latest = h.tsMs
		}
	}

	var rowCache map[int64]*index.SessionRow
	if effOrder == "tokens" || effOrder == "misses" || effOrder == "cost" {
		rowCache = make(map[int64]*index.SessionRow, len(groupOrder))
		for _, g := range groupOrder {
			sr, _ := idx.GetSessionRow(g.srow)
			rowCache[g.srow] = sr
		}
	}

	sort.SliceStable(groupOrder, func(i, j int) bool {
		a, b := groupOrder[i], groupOrder[j]
		if a.preferred != b.preferred {
			return a.preferred
		}
		switch effOrder {
		case "ts":
			return a.latest > b.latest
		case "tokens":
			ra, rb := rowCache[a.srow], rowCache[b.srow]
			ta, tb := 0, 0
			if ra != nil {
				ta = ra.InputTokens + ra.OutputTokens
			}
			if rb != nil {
				tb = rb.InputTokens + rb.OutputTokens
			}
			if ta != tb {
				return ta > tb
			}
			return a.latest > b.latest
		case "misses":
			ra, rb := rowCache[a.srow], rowCache[b.srow]
			ma, mb, mta, mtb := 0, 0, 0, 0
			if ra != nil {
				ma, mta = ra.LargeCacheMisses, ra.LargeCacheMissTokens
			}
			if rb != nil {
				mb, mtb = rb.LargeCacheMisses, rb.LargeCacheMissTokens
			}
			if ma != mb {
				return ma > mb
			}
			if mta != mtb {
				return mta > mtb
			}
			return a.latest > b.latest
		case "cost":
			ra, rb := rowCache[a.srow], rowCache[b.srow]
			ca, cb := -1.0, -1.0
			if ra != nil && ra.CostUSD != nil {
				ca = *ra.CostUSD
			}
			if rb != nil && rb.CostUSD != nil {
				cb = *rb.CostUSD
			}
			if ca != cb {
				return ca > cb
			}
			return a.latest > b.latest
		default:
			if a.best != b.best {
				return a.best < b.best
			}
			return a.latest > b.latest
		}
	})

	total := len(groupOrder)
	start := min(offset, total)
	end := min(start+limit, total)
	page := groupOrder[start:end]

	mounts, _ := idx.ListArchiveMounts()
	mountOnline := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		mountOnline[m.MountID] = m.Online
	}

	ctxFn := opts.contextFn()
	items := make([]SessionHit, 0, len(page))
	for _, g := range page {
		var sr *index.SessionRow
		if rowCache != nil {
			sr = rowCache[g.srow]
		} else {
			sr, _ = idx.GetSessionRow(g.srow)
		}
		hit := SessionHit{
			Agent:           g.agent,
			Storage:         "live",
			ArchiveOnline:   true,
			LastTS:          FormatISO(g.latest),
			MsgCount:        g.matched,
			MatchedMessages: g.matched,
			Models:          []string{},
			BestMessageID:   &g.bestMsgID,
			BestSnippet:     snippetForMessage(idx, g.bestMsgID, opts.Query, ctxFn),
		}
		if sr != nil {
			hit.Agent = sr.Agent
			hit.SessionID = sr.SessionID
			hit.Title = sr.Title
			hit.Cwd = sr.Cwd
			hit.Subagent = sr.Subagent
			hit.ParentSessionID = sr.ParentSessionID
			hit.Storage = sr.Storage
			if hit.Storage == "" {
				hit.Storage = "live"
			}
			hit.ArchivedAt = sr.ArchivedAt
			hit.SourceHost = sr.SourceHost
			hit.ArchiveMount = sr.ArchiveMount
			if hit.Storage == "archive" {
				hit.ArchiveOnline = mountOnline[sr.ArchiveMount]
			}
			hit.FirstTS = FormatISO(sr.FirstTS)
			if sr.LastTS > 0 {
				hit.LastTS = FormatISO(sr.LastTS)
			}
			if sr.MsgCount > 0 {
				hit.MsgCount = sr.MsgCount
			}
			hit.Models = splitModels(sr.Models)
			hit.Usage = sr.UsageSummary()
		}
		items = append(items, hit)
	}

	res := &SessionSearchResult{
		Total:   total,
		Items:   items,
		Compact: opts.Compact,
	}
	if relaxedMode != "" {
		zero := 0
		res.Relaxed = relaxedMode
		res.StrictTotal = &zero
		res.Note = relaxedNotes[relaxedMode]
	}
	if total == 0 || relaxedMode == "any" {
		if total == 0 && len(terms) == 1 && (ranLoose || !(terms[0].Kind == tokenize.TermKindCJK && len(terms[0].Tokens) > 1)) {
			res.TermHits = map[string]int{tokenize.FTSTermLabel(terms[0]): 0}
		} else {
			th, err := computeTermHits(idx, terms, normFields, ftsJoin, where, params)
			if err != nil {
				return nil, err
			}
			res.TermHits = th
		}
	}
	if total == 0 && opts.ExcludeInjected {
		injHits, err := countInjectedHits(idx, match, f, joinSessions, true)
		if err != nil {
			return nil, err
		}
		if injHits > 0 {
			res.InjectedHits = injHits
			res.Note = fmt.Sprintf(
				"%d session(s) match only in harness-injected user rows (excluded by default); pass include_injected=true (CLI: --include-injected) to include them",
				injHits,
			)
		}
	}
	if opts.Compact {
		compact := make([]CompactSessionHit, 0, len(items))
		for _, it := range items {
			compact = append(compact, toCompactSessionHit(it, keepUsageInCompact))
		}
		res.CompactItems = compact
	}
	return res, nil
}

func splitModels(s string) []string {
	if s == "" {
		return []string{}
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part != "" {
			out = append(out, part)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}
