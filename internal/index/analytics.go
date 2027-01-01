package index

import (
	"database/sql"
	"os"
	"strconv"
	"strings"

	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

// Stats returns the full index statistics payload (matching Python Index.stats()).
func (idx *Index) Stats() (*IndexStats, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	countOne := func(q string) (int, error) {
		var n int
		err := idx.readDB.QueryRow(q).Scan(&n)
		return n, err
	}

	sessions, err := countOne("SELECT COUNT(*) FROM sessions")
	if err != nil {
		return nil, err
	}
	liveSessions, err := countOne("SELECT COUNT(*) FROM sessions WHERE storage = 'live'")
	if err != nil {
		return nil, err
	}
	archivedSessions, err := countOne("SELECT COUNT(*) FROM sessions WHERE storage = 'archive'")
	if err != nil {
		return nil, err
	}
	messages, err := countOne("SELECT COUNT(*) FROM messages")
	if err != nil {
		return nil, err
	}

	agentRows, err := idx.readDB.Query(`
		SELECT s.agent AS agent, COUNT(DISTINCT s.id) AS sessions,
		       COALESCE(SUM(s.msg_count), 0) AS messages,
		       COALESCE(MAX(s.last_ts), 0) AS last_ts
		FROM sessions s GROUP BY s.agent ORDER BY s.agent`)
	if err != nil {
		return nil, err
	}
	agents := []AgentStats{}
	for agentRows.Next() {
		var a AgentStats
		if err := agentRows.Scan(&a.Agent, &a.Sessions, &a.Messages, &a.LastTS); err != nil {
			agentRows.Close()
			return nil, err
		}
		agents = append(agents, a)
	}
	if err := agentRows.Close(); err != nil {
		return nil, err
	}

	var (
		inTok, freshTok, cRead, cWrite, outTok, reasTok, misses, missToks int
		costSum                                                           sql.NullFloat64
	)
	if err := idx.readDB.QueryRow(`
		SELECT COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(fresh_input_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(reasoning_tokens), 0),
		       SUM(cost_usd),
		       COALESCE(SUM(large_cache_misses), 0),
		       COALESCE(SUM(large_cache_miss_tokens), 0)
		FROM sessions`).Scan(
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

	mounts, err := listArchiveMountsExec(idx.readDB)
	if err != nil {
		return nil, err
	}

	toolsIdxStr, err := getMetaExec(idx.readDB, "tools_indexed", "0")
	if err != nil {
		return nil, err
	}
	lastScanStr, err := getMetaExec(idx.readDB, "last_scan", "0")
	if err != nil {
		return nil, err
	}
	lastScan, _ := strconv.ParseInt(lastScanStr, 10, 64)

	var sizeBytes int64
	if fi, err := os.Stat(idx.path); err == nil {
		sizeBytes = fi.Size()
	}

	return &IndexStats{
		IndexPath:        idx.path,
		IndexSizeBytes:   sizeBytes,
		Sessions:         sessions,
		LiveSessions:     liveSessions,
		ArchivedSessions: archivedSessions,
		Messages:         messages,
		ToolsIndexed:     toolsIdxStr == "1",
		Agents:           agents,
		ArchiveMounts:    mounts,
		Usage:            model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, costPtr, misses, missToks),
		LastScan:         lastScan,
	}, nil
}

// Status is an alias for Stats.
func (idx *Index) Status() (*IndexStats, error) {
	return idx.Stats()
}

// AgentCounts returns per-agent session/message counts, last activity, and usage rollups.
func (idx *Index) AgentCounts(storage string) ([]AgentStats, error) {
	normStorage, err := normalizeStorageFilter(storage)
	if err != nil {
		return nil, err
	}

	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	q := `
		SELECT agent, COUNT(*) AS sessions, COALESCE(SUM(msg_count), 0) AS messages,
		       COALESCE(MAX(last_ts), 0) AS last_ts,
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(fresh_input_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(reasoning_tokens), 0),
		       SUM(cost_usd),
		       COALESCE(SUM(large_cache_misses), 0),
		       COALESCE(SUM(large_cache_miss_tokens), 0)
		FROM sessions`
	var args []any
	if normStorage != "" {
		q += " WHERE storage = ?"
		args = append(args, normStorage)
	}
	q += " GROUP BY agent ORDER BY agent"

	rows, err := idx.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AgentStats{}
	for rows.Next() {
		var (
			a                                                                 AgentStats
			inTok, freshTok, cRead, cWrite, outTok, reasTok, misses, missToks int
			costSum                                                           sql.NullFloat64
		)
		if err := rows.Scan(
			&a.Agent, &a.Sessions, &a.Messages, &a.LastTS,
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
		a.LastActivity = formatISOMs(a.LastTS)
		summary := model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, costPtr, misses, missToks)
		a.Usage = &summary
		out = append(out, a)
	}
	return out, rows.Err()
}

// ToolCounts returns the top 500 tool names and invocation counts, optionally
// filtered by agent and/or storage ("all" | "live" | "archive").
func (idx *Index) ToolCounts(agent, storage string) ([]ToolCount, error) {
	normStorage, err := normalizeStorageFilter(storage)
	if err != nil {
		return nil, err
	}
	ag := strings.ToLower(strings.TrimSpace(agent))

	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	toolsIdxStr, err := getMetaExec(idx.readDB, "tools_indexed", "0")
	if err != nil {
		return nil, err
	}

	var q string
	var args []any
	if toolsIdxStr == "1" {
		if normStorage != "" {
			where := []string{"s.storage = ?"}
			args = append(args, normStorage)
			if ag != "" {
				where = append(where, "mt.agent = ?")
				args = append(args, ag)
			}
			q = `
				SELECT mt.tool_name AS name, COUNT(*) AS n
				FROM message_tools mt
				JOIN messages m ON m.id = mt.message_id
				JOIN sessions s ON s.id = m.session_rowid
				WHERE ` + strings.Join(where, " AND ") + `
				GROUP BY mt.tool_name ORDER BY n DESC LIMIT 500`
		} else if ag != "" {
			q = "SELECT tool_name AS name, COUNT(*) AS n FROM message_tools WHERE agent = ? GROUP BY tool_name ORDER BY n DESC LIMIT 500"
			args = append(args, ag)
		} else {
			q = "SELECT tool_name AS name, COUNT(*) AS n FROM message_tools GROUP BY tool_name ORDER BY n DESC LIMIT 500"
		}
	} else {
		where := []string{"json_extract(je.value, '$.name') IS NOT NULL", "json_extract(je.value, '$.name') <> ''"}
		joinS := ""
		if ag != "" {
			where = append(where, "m.agent = ?")
			args = append(args, ag)
		}
		if normStorage != "" {
			joinS = " JOIN sessions s ON s.id = m.session_rowid"
			where = append(where, "s.storage = ?")
			args = append(args, normStorage)
		}
		q = `
			SELECT json_extract(je.value, '$.name') AS name, COUNT(*) AS n
			FROM messages m` + joinS + `, json_each(m.tools) je
			WHERE ` + strings.Join(where, " AND ") + `
			GROUP BY name ORDER BY n DESC LIMIT 500`
	}

	rows, err := idx.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ToolCount{}
	for rows.Next() {
		var tc ToolCount
		if err := rows.Scan(&tc.Tool, &tc.Count); err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	return out, rows.Err()
}

// ModelStats returns per-model message, session, and token/cost usage rollups.
func (idx *Index) ModelStats(opts ModelStatsOptions) ([]ModelStat, error) {
	normStorage, err := normalizeStorageFilter(opts.Storage)
	if err != nil {
		return nil, err
	}

	where := []string{"m.model <> ''"}
	var filterArgs []any

	var cleanAgents []string
	for _, a := range opts.Agents {
		if trimmed := strings.ToLower(strings.TrimSpace(a)); trimmed != "" {
			cleanAgents = append(cleanAgents, trimmed)
		}
	}
	if len(cleanAgents) > 0 {
		where = append(where, "m.agent IN ("+placeholders(len(cleanAgents))+")")
		for _, a := range cleanAgents {
			filterArgs = append(filterArgs, a)
		}
	}
	if cwd := strings.TrimSpace(opts.Cwd); cwd != "" {
		clause, glob := cwdGlobSQL(cwd, "s.cwd")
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

	var thr int
	if opts.CacheMissThreshold != nil {
		thr = *opts.CacheMissThreshold
	} else {
		thr = idx.effectiveCacheMissThreshold()
	}

	missCond := "0"
	var args []any
	if thr > 0 {
		missCond = "m.input_tokens > 0 AND m.fresh_input_tokens >= ? AND CAST(m.cache_read_tokens AS REAL) / m.input_tokens < 0.5"
		args = append(args, thr, thr)
	}
	args = append(args, filterArgs...)

	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	rows, err := idx.readDB.Query(`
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

	out := []ModelStat{}
	for rows.Next() {
		var (
			ms                                                                ModelStat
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
		ms.FirstTS = formatISOMs(firstTS)
		ms.LastTS = formatISOMs(lastTS)
		ms.Usage = model.NewUsageSummary(inTok, freshTok, cRead, cWrite, outTok, reasTok, costPtr, misses, missToks)
		out = append(out, ms)
	}
	return out, rows.Err()
}

func cwdGlobSQL(cwd, col string) (clause string, glob string) {
	cwd = tokenize.NormalizeText(cwd)
	expanded := cwd
	if expanded == "~" || strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`) {
		home := strings.TrimSpace(os.Getenv("SESSIONDEX_FAKE_HOME"))
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			expanded = home + expanded[1:]
		}
	}
	norm := strings.ReplaceAll(expanded, `\`, "/")
	hasGlob := strings.ContainsAny(norm, "*?[")
	if !hasGlob {
		for len(norm) > 1 && strings.HasSuffix(norm, "/") {
			if len(norm) == 3 && isASCIIAlpha(norm[0]) && norm[1] == ':' {
				break
			}
			norm = norm[:len(norm)-1]
		}
		glob = norm + "*"
	} else {
		glob = norm
	}
	colNorm := `replace(` + col + `, '\', '/')`
	isWin := strings.Contains(expanded, `\`) ||
		strings.HasPrefix(norm, "//") ||
		(len(norm) >= 3 && isASCIIAlpha(norm[0]) && norm[1] == ':' && norm[2] == '/')
	if isWin {
		return "lower(" + colNorm + ") GLOB ?", strings.ToLower(glob)
	}
	return colNorm + " GLOB ?", glob
}
