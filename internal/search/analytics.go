package search

import (
	"database/sql"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
)

// ListAgents returns per-agent session/message counts, last activity, and usage rollups.
func ListAgents(idx *index.Index, storage string) ([]index.AgentStats, error) {
	return idx.AgentCounts(storage)
}

// ListTools returns the top 500 tool names and invocation counts.
func ListTools(idx *index.Index, agent, storage string) ([]index.ToolCount, error) {
	return idx.ToolCounts(agent, storage)
}

// ListModelsOptions configures ListModels.
type ListModelsOptions struct {
	Agents  []string
	Cwd     string
	TSFrom  *int64
	TSTo    *int64
	Storage string
}

// ListModels returns distinct models in the index with message, session, and
// usage rollups (using CWDSQL GLOB matching for exact parity with search.py).
func ListModels(idx *index.Index, opts ListModelsOptions) ([]index.ModelStat, error) {
	normStorage, err := NormalizeStorage(opts.Storage)
	if err != nil {
		return nil, err
	}
	where := []string{"m.model <> ''"}
	var filterArgs []any

	var cleanAgents []string
	for _, a := range opts.Agents {
		if v := strings.ToLower(strings.TrimSpace(a)); v != "" {
			cleanAgents = append(cleanAgents, v)
		}
	}
	if len(cleanAgents) > 0 {
		where = append(where, "m.agent IN ("+placeholders(len(cleanAgents))+")")
		for _, a := range cleanAgents {
			filterArgs = append(filterArgs, a)
		}
	}
	if strings.TrimSpace(opts.Cwd) != "" {
		clause, glob := CWDSQL(strings.TrimSpace(opts.Cwd), "s.cwd")
		where = append(where, clause)
		filterArgs = append(filterArgs, glob)
	}
	if opts.TSFrom != nil {
		where = append(where, "m.ts_ms >= ?")
		filterArgs = append(filterArgs, *opts.TSFrom)
	}
	if opts.TSTo != nil {
		where = append(where, "m.ts_ms <= ?")
		filterArgs = append(filterArgs, *opts.TSTo)
	}
	if normStorage != "" {
		where = append(where, "s.storage = ?")
		filterArgs = append(filterArgs, normStorage)
	}

	thr := model.EffectiveLargeCacheMissTokens()
	missCond := "0"
	var args []any
	if thr > 0 {
		missCond = "m.input_tokens > 0 AND m.fresh_input_tokens >= ? AND CAST(m.cache_read_tokens AS REAL) / m.input_tokens < 0.5"
		args = append(args, thr, thr)
	}
	args = append(args, filterArgs...)

	rows, err := idx.ReadConn().Query(`
		SELECT m.model AS model, COUNT(*) AS messages,
		       COUNT(DISTINCT m.session_rowid) AS sessions,
		       COALESCE(MIN(m.ts_ms), 0) AS first_ts,
		       COALESCE(MAX(m.ts_ms), 0) AS last_ts,
		       COALESCE(SUM(m.input_tokens), 0),
		       COALESCE(SUM(m.fresh_input_tokens), 0),
		       COALESCE(SUM(m.cache_read_tokens), 0),
		       COALESCE(SUM(m.cache_write_tokens), 0),
		       COALESCE(SUM(m.output_tokens), 0),
		       COALESCE(SUM(m.reasoning_tokens), 0),
		       SUM(m.cost_usd),
		       COALESCE(SUM(CASE WHEN `+missCond+` THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN `+missCond+` THEN m.fresh_input_tokens ELSE 0 END), 0)
		FROM messages m JOIN sessions s ON s.id = m.session_rowid
		WHERE `+strings.Join(where, " AND ")+`
		GROUP BY m.model ORDER BY messages DESC, model`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []index.ModelStat{}
	for rows.Next() {
		var (
			ms                                                                index.ModelStat
			firstTS, lastTS                                                   int64
			inTok, freshTok, cRead, cWrite, outTok, reasTok, misses, missToks int
			costSum                                                           sql.NullFloat64
		)
		if err := rows.Scan(
			&ms.Model, &ms.Messages, &ms.Sessions, &firstTS, &lastTS,
			&inTok, &freshTok, &cRead, &cWrite, &outTok, &reasTok,
			&costSum, &misses, &missToks,
		); err != nil {
			return nil, err
		}
		var costPtr *float64
		if costSum.Valid && costSum.Float64 > 0 {
			v := costSum.Float64
			costPtr = &v
		}
		ms.FirstTS = FormatISO(firstTS)
		ms.LastTS = FormatISO(lastTS)
		ms.Usage = model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, costPtr, misses, missToks)
		out = append(out, ms)
	}
	return out, rows.Err()
}

// WorkspaceOptions filters ListWorkspaces.
type WorkspaceOptions struct {
	Agents   []string
	Subagent *bool
	TSFrom   *int64
	TSTo     *int64
	Storage  string
	Limit    int // default 200, clamped [1, 1000]
}

// WorkspaceStat is one working-directory aggregate row from ListWorkspaces.
type WorkspaceStat struct {
	Cwd          string             `json:"cwd"`
	Sessions     int                `json:"sessions"`
	Messages     int                `json:"messages"`
	Agents       []string           `json:"agents"`
	LastActivity *string            `json:"last_activity"`
	LastTSMs     int64              `json:"last_ts_ms"`
	Usage        model.UsageSummary `json:"usage"`
}

// ListWorkspaces aggregates sessions by working directory (matching search.py:list_workspaces).
func ListWorkspaces(idx *index.Index, opts WorkspaceOptions) ([]WorkspaceStat, error) {
	normStorage, err := NormalizeStorage(opts.Storage)
	if err != nil {
		return nil, err
	}
	var where []string
	var params []any

	var cleanAgents []string
	for _, a := range opts.Agents {
		if v := strings.ToLower(strings.TrimSpace(a)); v != "" {
			cleanAgents = append(cleanAgents, v)
		}
	}
	if len(cleanAgents) > 0 {
		where = append(where, "s.agent IN ("+placeholders(len(cleanAgents))+")")
		for _, a := range cleanAgents {
			params = append(params, a)
		}
	}
	if opts.Subagent != nil {
		v := 0
		if *opts.Subagent {
			v = 1
		}
		where = append(where, "s.subagent = ?")
		params = append(params, v)
	}
	if opts.TSFrom != nil {
		where = append(where, "s.last_ts >= ?")
		params = append(params, *opts.TSFrom)
	}
	if opts.TSTo != nil {
		where = append(where, "s.first_ts <= ?")
		params = append(params, *opts.TSTo)
	}
	if normStorage != "" {
		where = append(where, "s.storage = ?")
		params = append(params, normStorage)
	}

	cond := "1=1"
	if len(where) > 0 {
		cond = strings.Join(where, " AND ")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	params = append(params, limit)

	rows, err := idx.ReadConn().Query(`
		SELECT s.cwd AS cwd,
		       COUNT(*) AS sessions,
		       COALESCE(SUM(s.msg_count), 0) AS messages,
		       COALESCE(GROUP_CONCAT(DISTINCT s.agent), '') AS agents,
		       COALESCE(MAX(s.last_ts), 0) AS last_ts,
		       COALESCE(SUM(s.input_tokens), 0),
		       COALESCE(SUM(s.fresh_input_tokens), 0),
		       COALESCE(SUM(s.cache_read_tokens), 0),
		       COALESCE(SUM(s.cache_write_tokens), 0),
		       COALESCE(SUM(s.output_tokens), 0),
		       COALESCE(SUM(s.reasoning_tokens), 0),
		       SUM(s.cost_usd),
		       COALESCE(SUM(s.large_cache_misses), 0),
		       COALESCE(SUM(s.large_cache_miss_tokens), 0)
		FROM sessions s
		WHERE `+cond+`
		GROUP BY s.cwd
		ORDER BY last_ts DESC, sessions DESC
		LIMIT ?`,
		params...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []WorkspaceStat{}
	for rows.Next() {
		var (
			ws                                                                WorkspaceStat
			agentsCSV                                                         string
			inTok, freshTok, cRead, cWrite, outTok, reasTok, misses, missToks int
			costSum                                                           sql.NullFloat64
		)
		if err := rows.Scan(
			&ws.Cwd, &ws.Sessions, &ws.Messages, &agentsCSV, &ws.LastTSMs,
			&inTok, &freshTok, &cRead, &cWrite, &outTok, &reasTok,
			&costSum, &misses, &missToks,
		); err != nil {
			return nil, err
		}
		var agList []string
		for _, a := range strings.Split(agentsCSV, ",") {
			if a != "" {
				agList = append(agList, a)
			}
		}
		sort.Strings(agList)
		if agList == nil {
			agList = []string{}
		}
		ws.Agents = agList
		ws.LastActivity = FormatISO(ws.LastTSMs)
		var costPtr *float64
		if costSum.Valid && costSum.Float64 > 0 {
			v := costSum.Float64
			costPtr = &v
		}
		ws.Usage = model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, costPtr, misses, missToks)
		out = append(out, ws)
	}
	return out, rows.Err()
}

// -- Insights & keyword cloud -------------------------------------------------

var enStopWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "that": {}, "this": {}, "with": {}, "from": {}, "have": {}, "has": {}, "had": {},
	"not": {}, "but": {}, "are": {}, "was": {}, "were": {}, "been": {}, "being": {}, "will": {}, "would": {}, "could": {},
	"should": {}, "can": {}, "may": {}, "might": {}, "you": {}, "your": {}, "our": {}, "their": {}, "they": {}, "them": {},
	"his": {}, "her": {}, "its": {}, "what": {}, "when": {}, "where": {}, "which": {}, "who": {}, "why": {}, "how": {},
	"all": {}, "each": {}, "some": {}, "any": {}, "only": {}, "also": {}, "just": {}, "more": {}, "most": {}, "very": {},
	"into": {}, "about": {}, "after": {}, "before": {}, "over": {}, "under": {}, "between": {}, "through": {},
	"out": {}, "off": {}, "then": {}, "than": {}, "here": {}, "there": {}, "now": {}, "still": {}, "already": {},
	"please": {}, "need": {}, "want": {}, "use": {}, "using": {}, "used": {}, "make": {}, "made": {}, "see": {},
	"look": {}, "check": {}, "help": {}, "like": {}, "know": {}, "think": {}, "file": {}, "files": {}, "code": {},
	"true": {}, "false": {}, "null": {}, "none": {}, "http": {}, "https": {}, "www": {}, "com": {}, "org": {},
	"user": {}, "assistant": {}, "system": {}, "message": {}, "session": {}, "error": {}, "warning": {},
}

var cnStopWords = map[string]struct{}{
	"一个": {}, "这个": {}, "那个": {}, "可以": {}, "还是": {}, "已经": {}, "因为": {}, "所以": {}, "但是": {}, "如果": {},
	"什么": {}, "怎么": {}, "为什么": {}, "然后": {}, "能够": {}, "应该": {}, "需要": {}, "进行": {}, "出来": {}, "起来": {},
	"过来": {}, "过去": {}, "就是": {}, "的话": {}, "没有": {}, "自己": {}, "我们": {}, "你们": {}, "他们": {}, "一下": {},
	"一些": {}, "现在": {}, "目前": {}, "这里": {}, "那里": {}, "问题": {}, "帮我": {}, "请问": {}, "看看": {}, "帮忙": {},
	"实现": {}, "使用": {}, "支持": {}, "添加": {}, "修改": {}, "更新": {}, "处理": {}, "检查": {}, "确认": {}, "是否": {},
}

var (
	cnSplitRe = regexp.MustCompile(`[的了在是我有和就不人都一上也很到说要去你会着没看把被让给用对从向跟与及或更最比等吗呢吧啊哦嗯这那它他她个们为以请帮再又只很挺太]`)
	cnRunRe   = regexp.MustCompile(`[\x{4e00}-\x{9fff}]+`)
	enWordRe  = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9_.-]{2,30}\b`)
	logLineRe = regexp.MustCompile(`^\d{4}[-/]\d{2}[-/]\d{2}|^\d{2}:\d{2}:\d{2}|\|\s*(?:INFO|DEBUG|WARN|ERROR|TRACE)\s*\|`)
)

// KeywordCount is one entry in the Insights keyword cloud.
type KeywordCount struct {
	Word  string `json:"word"`
	Count int    `json:"count"`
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

func extractKeywords(texts []string, topN int) []KeywordCount {
	if topN <= 0 {
		topN = 60
	}
	counts := make(map[string]int)
	display := make(map[string]map[string]int)

	for _, raw := range texts {
		if raw == "" {
			continue
		}
		for _, line := range strings.Split(raw, "\n") {
			s := strings.TrimSpace(line)
			if s == "" || logLineRe.MatchString(s) {
				continue
			}
			for _, tok := range enWordRe.FindAllString(s, -1) {
				tok = strings.Trim(tok, "._-")
				low := strings.ToLower(tok)
				if len(low) < 3 || isAllDigits(low) {
					continue
				}
				if _, stop := enStopWords[low]; stop {
					continue
				}
				if strings.HasPrefix(low, "http") || strings.HasPrefix(low, "0x") || strings.Count(low, ".") > 2 {
					continue
				}
				counts[low]++
				dm, ok := display[low]
				if !ok {
					dm = make(map[string]int)
					display[low] = dm
				}
				dm[tok]++
			}
			for _, run := range cnRunRe.FindAllString(s, -1) {
				for _, seg := range cnSplitRe.Split(run, -1) {
					rs := []rune(seg)
					n := len(rs)
					if n < 2 {
						continue
					}
					if n <= 6 {
						if _, stop := cnStopWords[seg]; !stop {
							counts[seg]++
						}
					} else {
						for i := 0; i < n-1; i++ {
							bg := string(rs[i : i+2])
							if _, stop := cnStopWords[bg]; !stop {
								counts[bg]++
							}
						}
					}
				}
			}
		}
	}

	type kv struct {
		key  string
		freq int
	}
	pairs := make([]kv, 0, len(counts))
	for k, f := range counts {
		pairs = append(pairs, kv{key: k, freq: f})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].freq != pairs[j].freq {
			return pairs[i].freq > pairs[j].freq
		}
		return pairs[i].key < pairs[j].key
	})

	out := make([]KeywordCount, 0, min(topN, len(pairs)))
	limitScan := min(len(pairs), topN*2)
	for i := 0; i < limitScan; i++ {
		p := pairs[i]
		if p.freq < 2 && len(counts) > topN {
			continue
		}
		label := p.key
		if dm, ok := display[p.key]; ok {
			bestForm, bestCnt := "", -1
			for form, cnt := range dm {
				if cnt > bestCnt || (cnt == bestCnt && form < bestForm) {
					bestForm = form
					bestCnt = cnt
				}
			}
			if bestForm != "" {
				label = bestForm
			}
		}
		out = append(out, KeywordCount{Word: label, Count: p.freq})
		if len(out) >= topN {
			break
		}
	}
	return out
}

// InsightsOptions configures BuildInsights / GetInsights.
type InsightsOptions struct {
	Agents  []string
	Cwd     string
	Days    int // default 90, clamped [7, 365]
	Storage string
}

// ActivityDay is one daily point on the Insights activity heatmap.
type ActivityDay struct {
	Date             string `json:"date"`
	Messages         int    `json:"messages"`
	Sessions         int    `json:"sessions"`
	Tokens           int    `json:"tokens"`
	FreshInputTokens int    `json:"fresh_input_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	LargeCacheMisses int    `json:"large_cache_misses"`
}

// CacheMissSessionSummary describes one entry in top_cache_miss_sessions.
type CacheMissSessionSummary struct {
	Agent     string             `json:"agent"`
	SessionID string             `json:"session_id"`
	Title     string             `json:"title"`
	Cwd       string             `json:"cwd"`
	LastTS    *string            `json:"last_ts"`
	Usage     model.UsageSummary `json:"usage"`
}

// InsightsResult is the analytics snapshot returned by BuildInsights / GetInsights.
type InsightsResult struct {
	Days                 int                       `json:"days"`
	CacheMissThreshold   int                       `json:"cache_miss_threshold"`
	Usage                model.UsageSummary        `json:"usage"`
	Activity             []ActivityDay             `json:"activity"`
	Agents               []index.AgentStats        `json:"agents"`
	Models               []index.ModelStat         `json:"models"`
	Tools                []index.ToolCount         `json:"tools"`
	Workspaces           []WorkspaceStat           `json:"workspaces"`
	TopCacheMissSessions []CacheMissSessionSummary `json:"top_cache_miss_sessions"`
	Keywords             []KeywordCount            `json:"keywords"`
}

// GetInsights is an alias for BuildInsights (matching Python search.get_insights).
func GetInsights(idx *index.Index, opts InsightsOptions) (*InsightsResult, error) {
	return BuildInsights(idx, opts)
}

// BuildInsights computes the Web UI Insights analytics snapshot (90-day daily
// activity heatmap, keyword cloud, agent/model/tool/workspace/token/cache breakdown).
func BuildInsights(idx *index.Index, opts InsightsOptions) (*InsightsResult, error) {
	normStorage, err := NormalizeStorage(opts.Storage)
	if err != nil {
		return nil, err
	}
	effDays := opts.Days
	if effDays <= 0 {
		effDays = 90
	}
	if effDays < 7 {
		effDays = 7
	}
	if effDays > 365 {
		effDays = 365
	}

	nowDT := time.Now().In(time.Local)
	startDT := nowDT.AddDate(0, 0, -(effDays - 1))
	startDay := time.Date(startDT.Year(), startDT.Month(), startDT.Day(), 0, 0, 0, 0, time.Local)
	startMs := startDay.UnixMilli()

	var normAgents []string
	for _, a := range opts.Agents {
		if v := strings.ToLower(strings.TrimSpace(a)); v != "" {
			normAgents = append(normAgents, v)
		}
	}
	trimCwd := strings.TrimSpace(opts.Cwd)

	where := []string{"m.ts_ms >= ?"}
	params := []any{startMs}
	if len(normAgents) > 0 {
		where = append(where, "m.agent IN ("+placeholders(len(normAgents))+")")
		for _, a := range normAgents {
			params = append(params, a)
		}
	}
	if trimCwd != "" {
		clause, glob := CWDSQL(trimCwd, "s.cwd")
		where = append(where, clause)
		params = append(params, glob)
	}
	if normStorage != "" {
		where = append(where, "s.storage = ?")
		params = append(params, normStorage)
	}

	rows, err := idx.ReadConn().Query(`
		SELECT m.ts_ms, m.session_rowid, m.input_tokens, m.fresh_input_tokens,
		       m.cache_read_tokens, m.output_tokens
		FROM messages m JOIN sessions s ON s.id = m.session_rowid
		WHERE `+strings.Join(where, " AND "),
		params...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgByDay := map[string]int{}
	sessByDay := map[string]map[int64]struct{}{}
	tokByDay := map[string]int{}
	freshByDay := map[string]int{}
	cacheByDay := map[string]int{}
	missByDay := map[string]int{}
	thr := model.EffectiveLargeCacheMissTokens()

	for rows.Next() {
		var tsMs, srow int64
		var inp, fresh, cRead, outTok int
		if err := rows.Scan(&tsMs, &srow, &inp, &fresh, &cRead, &outTok); err != nil {
			return nil, err
		}
		if tsMs <= 0 {
			continue
		}
		dayStr := time.UnixMilli(tsMs).In(time.Local).Format("2006-01-02")
		msgByDay[dayStr]++
		if sessByDay[dayStr] == nil {
			sessByDay[dayStr] = map[int64]struct{}{}
		}
		sessByDay[dayStr][srow] = struct{}{}
		tokByDay[dayStr] += inp + outTok
		freshByDay[dayStr] += fresh
		cacheByDay[dayStr] += cRead
		if model.IsLargeCacheMiss(inp, fresh, cRead, thr) {
			missByDay[dayStr]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	activity := make([]ActivityDay, 0, effDays)
	for offset := 0; offset < effDays; offset++ {
		d := startDay.AddDate(0, 0, offset).Format("2006-01-02")
		activity = append(activity, ActivityDay{
			Date:             d,
			Messages:         msgByDay[d],
			Sessions:         len(sessByDay[d]),
			Tokens:           tokByDay[d],
			FreshInputTokens: freshByDay[d],
			CacheReadTokens:  cacheByDay[d],
			LargeCacheMisses: missByDay[d],
		})
	}

	// Session-level filtered totals + top cache-miss sessions
	var sWhere []string
	var sParams []any
	if len(normAgents) > 0 {
		sWhere = append(sWhere, "s.agent IN ("+placeholders(len(normAgents))+")")
		for _, a := range normAgents {
			sParams = append(sParams, a)
		}
	}
	if trimCwd != "" {
		clause, glob := CWDSQL(trimCwd, "s.cwd")
		sWhere = append(sWhere, clause)
		sParams = append(sParams, glob)
	}
	if normStorage != "" {
		sWhere = append(sWhere, "s.storage = ?")
		sParams = append(sParams, normStorage)
	}
	sCond := "1=1"
	if len(sWhere) > 0 {
		sCond = strings.Join(sWhere, " AND ")
	}

	var (
		inTok, freshTok, cRead, cWrite, outTok, reasTok, misses, missToks int
		costSum                                                           sql.NullFloat64
	)
	if err := idx.ReadConn().QueryRow(`
		SELECT COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(fresh_input_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(reasoning_tokens), 0),
		       SUM(cost_usd),
		       COALESCE(SUM(large_cache_misses), 0),
		       COALESCE(SUM(large_cache_miss_tokens), 0)
		FROM sessions s WHERE `+sCond,
		sParams...,
	).Scan(&inTok, &freshTok, &cRead, &cWrite, &outTok, &reasTok, &costSum, &misses, &missToks); err != nil {
		return nil, err
	}
	var totalCostPtr *float64
	if costSum.Valid && costSum.Float64 > 0 {
		v := costSum.Float64
		totalCostPtr = &v
	}

	missRows, err := idx.ReadConn().Query(`
		SELECT agent, session_id, title, cwd, last_ts,
		       input_tokens, fresh_input_tokens, cache_read_tokens,
		       cache_write_tokens, output_tokens, reasoning_tokens,
		       cost_usd, large_cache_misses, large_cache_miss_tokens
		FROM sessions s
		WHERE `+sCond+` AND large_cache_misses > 0
		ORDER BY large_cache_miss_tokens DESC, large_cache_misses DESC
		LIMIT 8`,
		sParams...,
	)
	if err != nil {
		return nil, err
	}
	defer missRows.Close()

	topMiss := []CacheMissSessionSummary{}
	for missRows.Next() {
		var (
			ag, sid, title, cwd                            string
			lastTS                                         int64
			inT, frT, crT, cwT, outT, reT, lMiss, lMissTok int
			cCost                                          sql.NullFloat64
		)
		if err := missRows.Scan(
			&ag, &sid, &title, &cwd, &lastTS,
			&inT, &frT, &crT, &cwT, &outT, &reT, &cCost, &lMiss, &lMissTok,
		); err != nil {
			return nil, err
		}
		if title == "" {
			title = sid
		}
		var cp *float64
		if cCost.Valid && cCost.Float64 > 0 {
			v := cCost.Float64
			cp = &v
		}
		topMiss = append(topMiss, CacheMissSessionSummary{
			Agent:     ag,
			SessionID: sid,
			Title:     title,
			Cwd:       cwd,
			LastTS:    FormatISO(lastTS),
			Usage:     model.NewUsageSummary(inT, frT, crT, cwT, outT, reT, cp, lMiss, lMissTok),
		})
	}
	if err := missRows.Err(); err != nil {
		return nil, err
	}

	// Sample recent user snippets for fast keyword cloud.
	kwWhere := []string{"m.role = 'user'", "m.snippet <> ''"}
	var kwParams []any
	if len(normAgents) > 0 {
		kwWhere = append(kwWhere, "m.agent IN ("+placeholders(len(normAgents))+")")
		for _, a := range normAgents {
			kwParams = append(kwParams, a)
		}
	}
	if trimCwd != "" {
		clause, glob := CWDSQL(trimCwd, "s.cwd")
		kwWhere = append(kwWhere, clause)
		kwParams = append(kwParams, glob)
	}
	if normStorage != "" {
		kwWhere = append(kwWhere, "s.storage = ?")
		kwParams = append(kwParams, normStorage)
	}

	kwRows, err := idx.ReadConn().Query(`
		SELECT m.snippet
		FROM messages m JOIN sessions s ON s.id = m.session_rowid
		WHERE `+strings.Join(kwWhere, " AND ")+`
		ORDER BY m.ts_ms DESC
		LIMIT 3000`,
		kwParams...,
	)
	if err != nil {
		return nil, err
	}
	defer kwRows.Close()

	var snippets []string
	for kwRows.Next() {
		var s string
		if err := kwRows.Scan(&s); err != nil {
			return nil, err
		}
		snippets = append(snippets, s)
	}
	if err := kwRows.Err(); err != nil {
		return nil, err
	}
	keywords := extractKeywords(snippets, 60)

	agentsList, err := ListAgents(idx, normStorage)
	if err != nil {
		return nil, err
	}
	modelsList, err := ListModels(idx, ListModelsOptions{
		Agents:  normAgents,
		Cwd:     trimCwd,
		Storage: normStorage,
	})
	if err != nil {
		return nil, err
	}
	if len(modelsList) > 15 {
		modelsList = modelsList[:15]
	}

	singleAgent := ""
	if len(normAgents) == 1 {
		singleAgent = normAgents[0]
	}
	toolsList, err := ListTools(idx, singleAgent, normStorage)
	if err != nil {
		return nil, err
	}
	if len(toolsList) > 20 {
		toolsList = toolsList[:20]
	}

	workspacesList, err := ListWorkspaces(idx, WorkspaceOptions{
		Agents:  normAgents,
		Storage: normStorage,
		Limit:   15,
	})
	if err != nil {
		return nil, err
	}

	return &InsightsResult{
		Days:                 effDays,
		CacheMissThreshold:   thr,
		Usage:                model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, totalCostPtr, misses, missToks),
		Activity:             activity,
		Agents:               agentsList,
		Models:               modelsList,
		Tools:                toolsList,
		Workspaces:           workspacesList,
		TopCacheMissSessions: topMiss,
		Keywords:             keywords,
	}, nil
}
