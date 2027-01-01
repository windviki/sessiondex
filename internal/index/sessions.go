package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

const sessionSelectColumns = `
	id, agent, session_id, title, cwd, file_path, sources, subagent,
	parent_session_id, first_ts, last_ts, msg_count, models,
	input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens,
	output_tokens, reasoning_tokens, cost_usd,
	large_cache_misses, large_cache_miss_tokens,
	storage, archive_mount, archive_relpath, archived_at,
	source_host, root_session_id, content_sha256
`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSessionRow(s rowScanner) (SessionRow, error) {
	var r SessionRow
	var sourcesJSON string
	var subInt int
	var cost sql.NullFloat64
	err := s.Scan(
		&r.ID, &r.Agent, &r.SessionID, &r.Title, &r.Cwd, &r.FilePath, &sourcesJSON, &subInt,
		&r.ParentSessionID, &r.FirstTS, &r.LastTS, &r.MsgCount, &r.Models,
		&r.InputTokens, &r.FreshInputTokens, &r.CacheReadTokens, &r.CacheWriteTokens,
		&r.OutputTokens, &r.ReasoningTokens, &cost,
		&r.LargeCacheMisses, &r.LargeCacheMissTokens,
		&r.Storage, &r.ArchiveMount, &r.ArchiveRelpath, &r.ArchivedAt,
		&r.SourceHost, &r.RootSessionID, &r.ContentSHA256,
	)
	if err != nil {
		return r, err
	}
	r.Subagent = subInt != 0
	if cost.Valid {
		v := cost.Float64
		r.CostUSD = &v
	}
	if r.Storage == "" {
		r.Storage = "live"
	}
	if sourcesJSON != "" {
		_ = json.Unmarshal([]byte(sourcesJSON), &r.Sources)
	}
	if r.Sources == nil {
		r.Sources = []string{}
	}
	return r, nil
}

func (idx *Index) upsertSessionExec(exec dbExecutor, meta model.SessionMeta, replaceStorage bool) (int64, error) {
	cwd := tokenize.NormalizeText(meta.Cwd)
	storage := meta.EffectiveStorage()
	sources := meta.Sources
	if sources == nil {
		sources = []string{}
	}
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		return 0, fmt.Errorf("marshal session sources: %w", err)
	}
	subInt := 0
	if meta.Subagent {
		subInt = 1
	}

	var updateClause string
	if replaceStorage {
		updateClause = `
			title=CASE WHEN excluded.title <> '' THEN excluded.title ELSE sessions.title END,
			cwd=CASE WHEN excluded.cwd <> '' THEN excluded.cwd ELSE sessions.cwd END,
			file_path=excluded.file_path,
			sources=excluded.sources,
			subagent=CASE WHEN excluded.subagent <> 0 THEN excluded.subagent ELSE sessions.subagent END,
			parent_session_id=CASE WHEN excluded.parent_session_id <> '' THEN excluded.parent_session_id ELSE sessions.parent_session_id END,
			first_ts=CASE WHEN excluded.first_ts <> 0 THEN excluded.first_ts ELSE sessions.first_ts END,
			last_ts=CASE WHEN excluded.last_ts <> 0 THEN excluded.last_ts ELSE sessions.last_ts END,
			storage=excluded.storage,
			archive_mount=excluded.archive_mount,
			archive_relpath=excluded.archive_relpath,
			archived_at=excluded.archived_at,
			source_host=excluded.source_host,
			root_session_id=excluded.root_session_id,
			content_sha256=excluded.content_sha256
		`
	} else {
		updateClause = `
			title=CASE WHEN excluded.title <> '' THEN excluded.title ELSE sessions.title END,
			cwd=CASE WHEN excluded.cwd <> '' THEN excluded.cwd ELSE sessions.cwd END,
			file_path=CASE WHEN excluded.file_path <> '' THEN excluded.file_path ELSE sessions.file_path END,
			sources=CASE WHEN excluded.sources <> '[]' THEN excluded.sources ELSE sessions.sources END,
			subagent=CASE WHEN excluded.subagent <> 0 THEN excluded.subagent ELSE sessions.subagent END,
			parent_session_id=CASE WHEN excluded.parent_session_id <> '' THEN excluded.parent_session_id ELSE sessions.parent_session_id END,
			first_ts=CASE WHEN excluded.first_ts <> 0 THEN excluded.first_ts ELSE sessions.first_ts END,
			last_ts=CASE WHEN excluded.last_ts <> 0 THEN excluded.last_ts ELSE sessions.last_ts END,
			storage=CASE WHEN excluded.storage <> 'live' THEN excluded.storage ELSE sessions.storage END,
			archive_mount=CASE WHEN excluded.archive_mount <> '' THEN excluded.archive_mount ELSE sessions.archive_mount END,
			archive_relpath=CASE WHEN excluded.archive_relpath <> '' THEN excluded.archive_relpath ELSE sessions.archive_relpath END,
			archived_at=CASE WHEN excluded.archived_at <> 0 THEN excluded.archived_at ELSE sessions.archived_at END,
			source_host=CASE WHEN excluded.source_host <> '' THEN excluded.source_host ELSE sessions.source_host END,
			root_session_id=CASE WHEN excluded.root_session_id <> '' THEN excluded.root_session_id ELSE sessions.root_session_id END,
			content_sha256=CASE WHEN excluded.content_sha256 <> '' THEN excluded.content_sha256 ELSE sessions.content_sha256 END
		`
	}

	_, err = exec.Exec(`
		INSERT INTO sessions(agent, session_id, title, cwd, file_path, sources,
		                     subagent, parent_session_id, first_ts, last_ts,
		                     storage, archive_mount, archive_relpath, archived_at,
		                     source_host, root_session_id, content_sha256)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(agent, session_id) DO UPDATE SET `+updateClause,
		meta.Agent, meta.SessionID, meta.Title, cwd, meta.FilePath, string(sourcesJSON),
		subInt, meta.ParentSessionID, meta.FirstTS, meta.LastTS,
		storage, meta.ArchiveMount, meta.ArchiveRelpath, meta.ArchivedAt,
		meta.SourceHost, meta.RootSessionID, meta.ContentSHA256,
	)
	if err != nil {
		return 0, fmt.Errorf("upsert session %s/%s: %w", meta.Agent, meta.SessionID, err)
	}
	var id int64
	if err := exec.QueryRow(
		"SELECT id FROM sessions WHERE agent=? AND session_id=?",
		meta.Agent, meta.SessionID,
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("fetch session rowid %s/%s: %w", meta.Agent, meta.SessionID, err)
	}
	idx.setCachedSessionRow(meta.Agent, meta.SessionID, id)
	return id, nil
}

// UpsertSession inserts or updates a session row and returns its integer rowid.
func (idx *Index) UpsertSession(meta model.SessionMeta, replaceStorage bool) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return idx.upsertSessionExec(idx.writeDB, meta, replaceStorage)
}

// UpsertSession inserts or updates a session row within the transaction.
func (t *Tx) UpsertSession(meta model.SessionMeta, replaceStorage bool) (int64, error) {
	return t.idx.upsertSessionExec(t.tx, meta, replaceStorage)
}

// GetSession returns the session matching (agent, sessionID), or (nil, nil) if not found.
func (idx *Index) GetSession(agent, sessionID string) (*SessionRow, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	return getSessionExec(idx.readDB, agent, sessionID)
}

func getSessionExec(exec dbExecutor, agent, sessionID string) (*SessionRow, error) {
	row, err := scanSessionRow(exec.QueryRow(
		"SELECT "+sessionSelectColumns+" FROM sessions WHERE agent=? AND session_id=?",
		agent, sessionID,
	))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetSessionRow returns a session by numeric rowid, or (nil, nil) if not found.
func (idx *Index) GetSessionRow(rowID int64) (*SessionRow, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	return getSessionRowExec(idx.readDB, rowID)
}

// GetSessionRow returns a session by numeric rowid within the transaction.
func (t *Tx) GetSessionRow(rowID int64) (*SessionRow, error) {
	return getSessionRowExec(t.tx, rowID)
}

func getSessionRowExec(exec dbExecutor, rowID int64) (*SessionRow, error) {
	row, err := scanSessionRow(exec.QueryRow(
		"SELECT "+sessionSelectColumns+" FROM sessions WHERE id=?",
		rowID,
	))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ResolveSession looks up a session by exact ID, unambiguous prefix, or
// unambiguous suffix (len >= 8). Pass agent as "", "auto", or "*" to resolve
// across all agents. Returns wrapped ErrAmbiguousSession if multiple sessions match.
func (idx *Index) ResolveSession(agent, sessionID string) (*SessionRow, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil
	}
	ag := strings.ToLower(strings.TrimSpace(agent))
	anyAgent := ag == "" || ag == "auto" || ag == "*"

	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	queryMany := func(q string, args ...any) ([]SessionRow, error) {
		rows, err := idx.readDB.Query(q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []SessionRow
		for rows.Next() {
			r, err := scanSessionRow(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}

	check := func(rows []SessionRow, mode string) (*SessionRow, error) {
		if len(rows) == 1 {
			r := rows[0]
			return &r, nil
		}
		if len(rows) > 1 {
			n := min(5, len(rows))
			choices := make([]string, n)
			for i := 0; i < n; i++ {
				choices[i] = rows[i].Agent + "/" + rows[i].SessionID
			}
			more := ""
			if len(rows) > 5 {
				more = fmt.Sprintf(" (+%d more)", len(rows)-5)
			}
			return nil, fmt.Errorf(
				"%w: ambiguous session %s %q: matches %s%s",
				ErrAmbiguousSession, mode, sid, strings.Join(choices, ", "), more,
			)
		}
		return nil, nil
	}

	// 1. Exact match
	var exact []SessionRow
	var err error
	if anyAgent {
		exact, err = queryMany("SELECT "+sessionSelectColumns+" FROM sessions WHERE session_id=?", sid)
	} else {
		exact, err = queryMany("SELECT "+sessionSelectColumns+" FROM sessions WHERE agent=? AND session_id=?", ag, sid)
	}
	if err != nil {
		return nil, err
	}
	if hit, err := check(exact, "id"); hit != nil || err != nil {
		return hit, err
	}

	// 2. Prefix match
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(sid)
	var pref []SessionRow
	if anyAgent {
		pref, err = queryMany(
			`SELECT `+sessionSelectColumns+` FROM sessions WHERE session_id LIKE ? ESCAPE '\' LIMIT 6`,
			escaped+"%",
		)
	} else {
		pref, err = queryMany(
			`SELECT `+sessionSelectColumns+` FROM sessions WHERE agent=? AND session_id LIKE ? ESCAPE '\' LIMIT 6`,
			ag, escaped+"%",
		)
	}
	if err != nil {
		return nil, err
	}
	if hit, err := check(pref, "prefix"); hit != nil || err != nil {
		return hit, err
	}

	// 3. Suffix match (useful for CLI-truncated IDs)
	if len(sid) >= 8 {
		var suff []SessionRow
		if anyAgent {
			suff, err = queryMany(
				`SELECT `+sessionSelectColumns+` FROM sessions WHERE session_id LIKE ? ESCAPE '\' LIMIT 6`,
				"%"+escaped,
			)
		} else {
			suff, err = queryMany(
				`SELECT `+sessionSelectColumns+` FROM sessions WHERE agent=? AND session_id LIKE ? ESCAPE '\' LIMIT 6`,
				ag, "%"+escaped,
			)
		}
		if err != nil {
			return nil, err
		}
		if hit, err := check(suff, "suffix"); hit != nil || err != nil {
			return hit, err
		}
	}

	return nil, nil
}

// MessageIDsForSession returns {msg_key: message.id} for all indexed messages in sessionRowID.
func (idx *Index) MessageIDsForSession(sessionRowID int64) (map[string]int64, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	rows, err := idx.readDB.Query("SELECT msg_key, id FROM messages WHERE session_rowid=?", sessionRowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int64)
	for rows.Next() {
		var k string
		var id int64
		if err := rows.Scan(&k, &id); err != nil {
			return nil, err
		}
		out[k] = id
	}
	return out, rows.Err()
}

func (idx *Index) ensureSessionRowExec(exec dbExecutor, agent, sessionID string, fallback int64) (int64, error) {
	if sessionID == "" {
		return fallback, nil
	}
	if cached, ok := idx.cachedSessionRow(agent, sessionID); ok {
		return cached, nil
	}
	var id int64
	err := exec.QueryRow(
		"SELECT id FROM sessions WHERE agent=? AND session_id=?",
		agent, sessionID,
	).Scan(&id)
	if err == nil {
		idx.setCachedSessionRow(agent, sessionID, id)
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	if _, err := exec.Exec(
		"INSERT INTO sessions(agent, session_id) VALUES(?,?) ON CONFLICT(agent, session_id) DO NOTHING",
		agent, sessionID,
	); err != nil {
		return 0, err
	}
	err = exec.QueryRow(
		"SELECT id FROM sessions WHERE agent=? AND session_id=?",
		agent, sessionID,
	).Scan(&id)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	if err != nil {
		return 0, err
	}
	idx.setCachedSessionRow(agent, sessionID, id)
	return id, nil
}

// EnsureSessionRow returns the rowid for (agent, sessionID), creating a
// placeholder row if it does not yet exist (used by single-pass SQLite providers).
func (idx *Index) EnsureSessionRow(agent, sessionID string, fallback int64) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return idx.ensureSessionRowExec(idx.writeDB, agent, sessionID, fallback)
}

// EnsureSessionRow creates/returns the session rowid within the transaction.
func (t *Tx) EnsureSessionRow(agent, sessionID string, fallback int64) (int64, error) {
	return t.idx.ensureSessionRowExec(t.tx, agent, sessionID, fallback)
}

func (idx *Index) refreshSessionStatsExec(exec dbExecutor, sessionRowID int64, cacheMissThreshold ...int) error {
	thr := idx.effectiveCacheMissThreshold(cacheMissThreshold...)
	var missCond string
	var args []any
	if thr > 0 {
		missCond = "input_tokens > 0 AND fresh_input_tokens >= ? AND CAST(cache_read_tokens AS REAL) / input_tokens < 0.5"
		args = []any{thr, thr, sessionRowID}
	} else {
		missCond = "0"
		args = []any{sessionRowID}
	}

	var (
		n, inTok, freshTok, cRead, cWrite, outTok, reasTok int
		largeMisses, largeMissToks                         int
		firstTS, lastTS                                    int64
		modelsStr                                          string
		costSum                                            sql.NullFloat64
	)
	err := exec.QueryRow(`
		SELECT COUNT(*) AS n,
		       COALESCE(MIN(ts_ms),0) AS first_ts,
		       COALESCE(MAX(ts_ms),0) AS last_ts,
		       COALESCE(GROUP_CONCAT(DISTINCT NULLIF(model,'')), '') AS models,
		       COALESCE(SUM(input_tokens), 0) AS input_tokens,
		       COALESCE(SUM(fresh_input_tokens), 0) AS fresh_input_tokens,
		       COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
		       COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens,
		       COALESCE(SUM(output_tokens), 0) AS output_tokens,
		       COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
		       SUM(cost_usd) AS cost_usd,
		       COALESCE(SUM(CASE WHEN `+missCond+` THEN 1 ELSE 0 END), 0) AS large_cache_misses,
		       COALESCE(SUM(CASE WHEN `+missCond+` THEN fresh_input_tokens ELSE 0 END), 0) AS large_cache_miss_tokens
		FROM messages WHERE session_rowid=?`,
		args...,
	).Scan(
		&n, &firstTS, &lastTS, &modelsStr,
		&inTok, &freshTok, &cRead, &cWrite, &outTok, &reasTok,
		&costSum, &largeMisses, &largeMissToks,
	)
	if err != nil {
		return fmt.Errorf("aggregate session %d stats: %w", sessionRowID, err)
	}

	if n > 0 {
		var costVal any
		if costSum.Valid && costSum.Float64 > 0 {
			costVal = model.RoundFloat(costSum.Float64, 6)
		}
		_, err = exec.Exec(`
			UPDATE sessions SET
			  msg_count=?, first_ts=?, last_ts=?, models=?,
			  input_tokens=?, fresh_input_tokens=?, cache_read_tokens=?,
			  cache_write_tokens=?, output_tokens=?, reasoning_tokens=?,
			  cost_usd=?, large_cache_misses=?, large_cache_miss_tokens=?
			WHERE id=?`,
			n, firstTS, lastTS, modelsStr,
			inTok, freshTok, cRead, cWrite, outTok, reasTok,
			costVal, largeMisses, largeMissToks, sessionRowID,
		)
		return err
	}

	// No indexable messages: preserve discovered first_ts / last_ts.
	_, err = exec.Exec(`
		UPDATE sessions SET
		  msg_count=0, input_tokens=0, fresh_input_tokens=0,
		  cache_read_tokens=0, cache_write_tokens=0, output_tokens=0,
		  reasoning_tokens=0, cost_usd=NULL, large_cache_misses=0,
		  large_cache_miss_tokens=0
		WHERE id=?`,
		sessionRowID,
	)
	return err
}

// RefreshSessionStats recomputes msg_count, timestamps, models, and token/cost/cache
// telemetry on sessions from its messages rows.
func (idx *Index) RefreshSessionStats(sessionRowID int64, cacheMissThreshold ...int) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return idx.refreshSessionStatsExec(idx.writeDB, sessionRowID, cacheMissThreshold...)
}

// RefreshSessionStats recomputes session stats within the transaction.
func (t *Tx) RefreshSessionStats(sessionRowID int64, cacheMissThreshold ...int) error {
	return t.idx.refreshSessionStatsExec(t.tx, sessionRowID, cacheMissThreshold...)
}

func fillSessionTitleExec(exec dbExecutor, sessionRowID int64) error {
	var title string
	err := exec.QueryRow("SELECT title FROM sessions WHERE id=?", sessionRowID).Scan(&title)
	if err == sql.ErrNoRows || (err == nil && title != "") {
		return nil
	}
	if err != nil {
		return err
	}
	var snippet string
	err = exec.QueryRow(
		"SELECT snippet FROM messages WHERE session_rowid=? AND role='user' ORDER BY ts_ms LIMIT 1",
		sessionRowID,
	).Scan(&snippet)
	if err == sql.ErrNoRows || snippet == "" {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = exec.Exec("UPDATE sessions SET title=? WHERE id=?", model.Truncate(snippet, 120), sessionRowID)
	return err
}

// FillSessionTitle sets a session's title from its first user message snippet if untitled.
func (idx *Index) FillSessionTitle(sessionRowID int64) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return fillSessionTitleExec(idx.writeDB, sessionRowID)
}

// FillSessionTitle sets an untitled session's title within the transaction.
func (t *Tx) FillSessionTitle(sessionRowID int64) error {
	return fillSessionTitleExec(t.tx, sessionRowID)
}

type usageAcc struct {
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

func (a *usageAcc) add(inTok, freshTok, cRead, cWrite, outTok, reasTok int, cost *float64, isMiss bool) {
	a.inputTokens += inTok
	a.freshInputTokens += freshTok
	a.cacheReadTokens += cRead
	a.cacheWriteTokens += cWrite
	a.outputTokens += outTok
	a.reasoningTokens += reasTok
	if cost != nil && *cost > 0 {
		a.costUSD += *cost
		a.hasCost = true
	}
	if isMiss {
		a.largeCacheMisses++
		a.largeCacheMissTokens += freshTok
	}
}

func (a usageAcc) summary() model.UsageSummary {
	var costPtr *float64
	if a.hasCost {
		v := a.costUSD
		costPtr = &v
	}
	return model.NewUsageSummary(
		a.inputTokens,
		a.freshInputTokens,
		a.cacheReadTokens,
		a.cacheWriteTokens,
		a.outputTokens,
		a.reasoningTokens,
		costPtr,
		a.largeCacheMisses,
		a.largeCacheMissTokens,
	)
}

func formatISOMs(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	s := time.UnixMilli(ms).In(time.Local).Format(time.RFC3339)
	return &s
}

// SessionUsageBreakdown computes detailed session telemetry: total, main vs
// subagent breakdown, linked child sessions, parent link, and large cache miss events.
func (idx *Index) SessionUsageBreakdown(sessionRowID int64, cacheMissThreshold ...int) (*SessionUsageBreakdown, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	sess, err := getSessionRowExec(idx.readDB, sessionRowID)
	if err != nil || sess == nil {
		return nil, err
	}
	thr := idx.effectiveCacheMissThreshold(cacheMissThreshold...)

	rows, err := idx.readDB.Query(`
		SELECT id, role, ts_ms, subagent, subagent_id, model,
		       input_tokens, fresh_input_tokens, cache_read_tokens,
		       cache_write_tokens, output_tokens, reasoning_tokens, cost_usd
		FROM messages
		WHERE session_rowid=?
		ORDER BY ts_ms ASC, id ASC`,
		sessionRowID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type inlineEntry struct {
		id       string
		msgCount int
		models   []string
		modelSet map[string]struct{}
		firstTS  int64
		lastTS   int64
		acc      usageAcc
	}

	var totalAcc, mainAcc, subAcc usageAcc
	inlineOrder := []string{}
	inlineSubs := map[string]*inlineEntry{}
	prevStream := map[string][2]int{}
	missEvents := []CacheMissEvent{}

	for rows.Next() {
		var (
			id, tsMs                                      int64
			role, subID, modelName                        string
			subInt, inp, fresh, cRead, cWrite, outT, reas int
			cost                                          sql.NullFloat64
		)
		if err := rows.Scan(
			&id, &role, &tsMs, &subInt, &subID, &modelName,
			&inp, &fresh, &cRead, &cWrite, &outT, &reas, &cost,
		); err != nil {
			return nil, err
		}
		var costPtr *float64
		if cost.Valid && cost.Float64 > 0 {
			v := cost.Float64
			costPtr = &v
		}
		isSub := subInt != 0
		sidLabel := subID
		if sidLabel == "" && isSub {
			sidLabel = "subagent"
		}
		streamKey := "main"
		if isSub {
			streamKey = "sub:" + sidLabel
		}

		miss := model.IsLargeCacheMiss(inp, fresh, cRead, thr)
		prev := prevStream[streamKey]
		if miss {
			reason := "cold_start"
			if prev[1] > 0 || prev[0] >= thr {
				reason = "invalidation"
			}
			hitRate := 0.0
			if inp > 0 {
				hitRate = model.RoundFloat(float64(cRead)/float64(inp), 4)
			}
			evSubID := ""
			if isSub {
				evSubID = sidLabel
			}
			missEvents = append(missEvents, CacheMissEvent{
				MsgID:               id,
				TS:                  formatISOMs(tsMs),
				TSMs:                tsMs,
				Model:               modelName,
				Subagent:            isSub,
				SubagentID:          evSubID,
				InputTokens:         inp,
				FreshInputTokens:    fresh,
				CacheReadTokens:     cRead,
				CacheWriteTokens:    cWrite,
				OutputTokens:        outT,
				CacheHitRate:        hitRate,
				PrevCacheReadTokens: prev[1],
				Reason:              reason,
			})
		}
		if inp > 0 {
			prevStream[streamKey] = [2]int{inp, cRead}
		}

		totalAcc.add(inp, fresh, cRead, cWrite, outT, reas, costPtr, miss)
		if isSub {
			subAcc.add(inp, fresh, cRead, cWrite, outT, reas, costPtr, miss)
			ent, ok := inlineSubs[sidLabel]
			if !ok {
				ent = &inlineEntry{
					id:       sidLabel,
					modelSet: make(map[string]struct{}),
					firstTS:  tsMs,
					lastTS:   tsMs,
				}
				inlineSubs[sidLabel] = ent
				inlineOrder = append(inlineOrder, sidLabel)
			}
			ent.msgCount++
			if modelName != "" {
				if _, seen := ent.modelSet[modelName]; !seen {
					ent.modelSet[modelName] = struct{}{}
					ent.models = append(ent.models, modelName)
				}
			}
			if tsMs > 0 {
				if ent.firstTS == 0 || tsMs < ent.firstTS {
					ent.firstTS = tsMs
				}
				if tsMs > ent.lastTS {
					ent.lastTS = tsMs
				}
			}
			ent.acc.add(inp, fresh, cRead, cWrite, outT, reas, costPtr, miss)
		} else {
			mainAcc.add(inp, fresh, cRead, cWrite, outT, reas, costPtr, miss)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	subagents := make([]SubagentBreakdown, 0, len(inlineOrder))
	for _, k := range inlineOrder {
		ent := inlineSubs[k]
		models := ent.models
		if models == nil {
			models = []string{}
		}
		subagents = append(subagents, SubagentBreakdown{
			Kind:      "inline",
			ID:        ent.id,
			Agent:     sess.Agent,
			SessionID: sess.SessionID,
			Title:     ent.id,
			MsgCount:  ent.msgCount,
			Models:    models,
			FirstTS:   formatISOMs(ent.firstTS),
			LastTS:    formatISOMs(ent.lastTS),
			Usage:     ent.acc.summary(),
		})
	}

	// Linked child subagent sessions
	childRows, err := idx.readDB.Query(`
		SELECT agent, session_id, title, msg_count, models, first_ts, last_ts,
		       input_tokens, fresh_input_tokens, cache_read_tokens,
		       cache_write_tokens, output_tokens, reasoning_tokens,
		       cost_usd, large_cache_misses, large_cache_miss_tokens
		FROM sessions
		WHERE agent=? AND parent_session_id=?
		ORDER BY first_ts ASC, id ASC`,
		sess.Agent, sess.SessionID,
	)
	if err != nil {
		return nil, err
	}
	defer childRows.Close()

	withChildrenAcc := totalAcc
	for childRows.Next() {
		var (
			cAgent, cSID, cTitle, cModels                             string
			cMsgCount, cIn, cFresh, cRead, cWrite, cOut, cReas, cM, cMT int
			cFirst, cLast                                             int64
			cCost                                                     sql.NullFloat64
		)
		if err := childRows.Scan(
			&cAgent, &cSID, &cTitle, &cMsgCount, &cModels, &cFirst, &cLast,
			&cIn, &cFresh, &cRead, &cWrite, &cOut, &cReas, &cCost, &cM, &cMT,
		); err != nil {
			return nil, err
		}
		var cCostPtr *float64
		if cCost.Valid && cCost.Float64 > 0 {
			v := cCost.Float64
			cCostPtr = &v
		}
		title := cTitle
		if title == "" {
			title = cSID
		}
		modelsList := []string{}
		for _, m := range strings.Split(cModels, ",") {
			if m != "" {
				modelsList = append(modelsList, m)
			}
		}
		subagents = append(subagents, SubagentBreakdown{
			Kind:      "session",
			ID:        cSID,
			Agent:     cAgent,
			SessionID: cSID,
			Title:     title,
			MsgCount:  cMsgCount,
			Models:    modelsList,
			FirstTS:   formatISOMs(cFirst),
			LastTS:    formatISOMs(cLast),
			Usage:     model.NewUsageSummary(cIn, cFresh, cRead, cWrite, cOut, cReas, cCostPtr, cM, cMT),
		})
		for _, acc := range []*usageAcc{&subAcc, &withChildrenAcc} {
			acc.inputTokens += cIn
			acc.freshInputTokens += cFresh
			acc.cacheReadTokens += cRead
			acc.cacheWriteTokens += cWrite
			acc.outputTokens += cOut
			acc.reasoningTokens += cReas
			acc.largeCacheMisses += cM
			acc.largeCacheMissTokens += cMT
			if cCostPtr != nil {
				acc.costUSD += *cCostPtr
				acc.hasCost = true
			}
		}
	}
	if err := childRows.Err(); err != nil {
		return nil, err
	}

	var parentInfo *ParentSessionInfo
	if sess.ParentSessionID != "" {
		prow, err := getSessionExec(idx.readDB, sess.Agent, sess.ParentSessionID)
		if err != nil {
			return nil, err
		}
		parentInfo = &ParentSessionInfo{
			Agent:     sess.Agent,
			SessionID: sess.ParentSessionID,
			Indexed:   prow != nil,
		}
		if prow != nil {
			parentInfo.Title = prow.Title
		}
	}

	return &SessionUsageBreakdown{
		CacheMissThreshold: thr,
		Usage:              totalAcc.summary(),
		UsageWithChildren:  withChildrenAcc.summary(),
		MainUsage:          mainAcc.summary(),
		SubagentUsage:      subAcc.summary(),
		Subagents:          subagents,
		ParentSession:      parentInfo,
		CacheMissEvents:    missEvents,
	}, nil
}
