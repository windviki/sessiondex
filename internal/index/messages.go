package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

func (idx *Index) upsertMessageExec(exec dbExecutor, rec model.MessageRecord, sessionRowID int64, opts UpsertMessageOptions) (int64, error) {
	key := MessageKey(rec)
	effTextCap := idx.effectiveTextCap(opts.TextCap)
	effReasoningCap := idx.effectiveReasoningCap(opts.TextCap)
	effToolInputCap := idx.effectiveToolInputCap()
	effToolOutputCap := idx.effectiveToolOutputCap(opts.ToolOutputCap)
	effPreviewCap := idx.effectiveToolOutputPreviewCap(effToolOutputCap)

	text := model.Truncate(rec.Text, effTextCap)
	reasoning := model.Truncate(rec.Reasoning, effReasoningCap)

	storedTools := make([]StoredTool, 0, len(rec.Tools))
	toolsTextParts := make([]string, 0, len(rec.Tools))
	outputsParts := make([]string, 0, len(rec.Tools))
	for _, t := range rec.Tools {
		storedTools = append(storedTools, StoredTool{
			Name:          t.Name,
			InputSummary:  model.Truncate(t.InputSummary, effToolInputCap),
			OutputPreview: model.Truncate(t.Output, effPreviewCap),
		})
		toolsTextParts = append(toolsTextParts, model.Truncate(t.Name+" "+t.InputSummary, effToolInputCap*2))
		if t.Output != "" {
			if effToolOutputCap > 0 {
				outputsParts = append(outputsParts, model.Truncate(t.Output, effToolOutputCap))
			} else {
				outputsParts = append(outputsParts, t.Output)
			}
		}
	}
	toolsText := model.Truncate(strings.Join(toolsTextParts, " "), 1200)
	outputsText := model.Truncate(strings.Join(outputsParts, "\n"), 512_000)

	snippetSrc := text
	if snippetSrc == "" {
		snippetSrc = reasoning
	}
	snippet := model.Truncate(strings.Join(strings.Fields(snippetSrc), " "), 200)

	var srcVal string
	if rec.Locator.Kind == model.LocatorKindSDX {
		if rec.Locator.MountID != "" && rec.Locator.Relpath != "" {
			srcVal = SDXURIPrefix + rec.Locator.MountID + "/" + rec.Locator.Relpath
		} else {
			srcVal = rec.Locator.Path
		}
	} else {
		srcVal = rec.Locator.Path
		if srcVal == "" {
			srcVal = rec.Locator.DB
		}
	}

	toolsJSON, err := json.Marshal(storedTools)
	if err != nil {
		return 0, fmt.Errorf("marshal tools: %w", err)
	}
	locatorJSON, err := json.Marshal(rec.Locator)
	if err != nil {
		return 0, fmt.Errorf("marshal locator: %w", err)
	}

	var oldID int64
	err = exec.QueryRow("SELECT id FROM messages WHERE msg_key=?", key).Scan(&oldID)
	if err == nil {
		// Schema v7 uses contentless_delete=1 so deleting the previous rowid
		// cleans up its FTS5 inverted-index postings cleanly.
		if _, err := exec.Exec("DELETE FROM messages_fts WHERE rowid=?", oldID); err != nil {
			return 0, fmt.Errorf("delete old messages_fts row %d: %w", oldID, err)
		}
		if _, err := exec.Exec("DELETE FROM message_tools WHERE message_id=?", oldID); err != nil {
			return 0, fmt.Errorf("delete old message_tools %d: %w", oldID, err)
		}
		if _, err := exec.Exec("DELETE FROM messages WHERE id=?", oldID); err != nil {
			return 0, fmt.Errorf("delete old message %d: %w", oldID, err)
		}
	} else if err != sql.ErrNoRows {
		return 0, fmt.Errorf("lookup msg_key %q: %w", key, err)
	}

	var (
		inTok, freshTok, cRead, cWrite, outTok, reasTok int
		costVal                                         any
	)
	if u := rec.Usage; u != nil {
		inTok = u.InputTokens
		freshTok = u.FreshInputTokens
		cRead = u.CacheReadTokens
		cWrite = u.CacheWriteTokens
		outTok = u.OutputTokens
		reasTok = u.ReasoningTokens
		if u.CostUSD != nil && *u.CostUSD > 0 {
			costVal = *u.CostUSD
		}
	}
	subInt := 0
	if rec.Subagent {
		subInt = 1
	}

	res, err := exec.Exec(`
		INSERT INTO messages(agent, session_rowid, src, msg_key, role, ts_ms,
		                     subagent, subagent_id, tools, locator, snippet, text,
		                     reasoning, model, input_tokens, fresh_input_tokens,
		                     cache_read_tokens, cache_write_tokens, output_tokens,
		                     reasoning_tokens, cost_usd)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		rec.Agent, sessionRowID, srcVal, key, rec.Role, rec.TSMs,
		subInt, rec.SubagentID, string(toolsJSON), string(locatorJSON), snippet, text,
		reasoning, rec.Model, inTok, freshTok, cRead, cWrite, outTok, reasTok, costVal,
	)
	if err != nil {
		return 0, fmt.Errorf("insert message %q: %w", key, err)
	}
	mid, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}

	if _, err := exec.Exec(
		"INSERT INTO messages_fts(rowid, text, reasoning, tools, outputs) VALUES(?,?,?,?,?)",
		mid,
		tokenize.IndexText(rec.Text),
		tokenize.IndexText(rec.Reasoning),
		model.Truncate(tokenize.IndexText(toolsText), 4000),
		tokenize.IndexText(outputsText),
	); err != nil {
		return 0, fmt.Errorf("insert messages_fts row %d: %w", mid, err)
	}

	for _, t := range rec.Tools {
		if t.Name == "" {
			continue
		}
		if _, err := exec.Exec(
			"INSERT INTO message_tools(message_id, agent, tool_name, tool_lower) VALUES(?,?,?,?)",
			mid, rec.Agent, t.Name, strings.ToLower(t.Name),
		); err != nil {
			return 0, fmt.Errorf("insert message_tools row %d: %w", mid, err)
		}
	}
	return mid, nil
}

// UpsertMessage indexes one normalized MessageRecord (deduplicating by msg_key
// and cleaning up replaced FTS5 postings via contentless_delete=1).
func (idx *Index) UpsertMessage(rec model.MessageRecord, sessionRowID int64, opts ...UpsertMessageOptions) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	var opt UpsertMessageOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	mid, err := idx.upsertMessageExec(tx, rec, sessionRowID, opt)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return mid, nil
}

// UpsertMessage indexes one normalized MessageRecord within the transaction.
func (t *Tx) UpsertMessage(rec model.MessageRecord, sessionRowID int64, opts ...UpsertMessageOptions) (int64, error) {
	var opt UpsertMessageOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	return t.idx.upsertMessageExec(t.tx, rec, sessionRowID, opt)
}

// GetMessage fetches a single message row by ID, or (nil, nil) if not found.
func (idx *Index) GetMessage(msgID int64) (*MessageRow, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	var m MessageRow
	var subInt int
	var cost sql.NullFloat64
	err := idx.readDB.QueryRow(`
		SELECT id, agent, session_rowid, src, msg_key, role, ts_ms,
		       subagent, subagent_id, tools, locator, model,
		       input_tokens, fresh_input_tokens, cache_read_tokens, cache_write_tokens,
		       output_tokens, reasoning_tokens, cost_usd, snippet, text, reasoning
		FROM messages WHERE id=?`,
		msgID,
	).Scan(
		&m.ID, &m.Agent, &m.SessionRowID, &m.Src, &m.MsgKey, &m.Role, &m.TSMs,
		&subInt, &m.SubagentID, &m.ToolsJSON, &m.LocatorJSON, &m.Model,
		&m.InputTokens, &m.FreshInputTokens, &m.CacheReadTokens, &m.CacheWriteTokens,
		&m.OutputTokens, &m.ReasoningTokens, &cost, &m.Snippet, &m.Text, &m.Reasoning,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.Subagent = subInt != 0
	if cost.Valid {
		v := cost.Float64
		m.CostUSD = &v
	}
	if m.ToolsJSON != "" {
		_ = json.Unmarshal([]byte(m.ToolsJSON), &m.Tools)
	}
	if m.Tools == nil {
		m.Tools = []StoredTool{}
	}
	if m.LocatorJSON != "" {
		_ = json.Unmarshal([]byte(m.LocatorJSON), &m.Locator)
	}
	return &m, nil
}

func deleteMessagesForSrcExec(exec dbExecutor, src string) (int64, error) {
	var exists int
	if err := exec.QueryRow("SELECT 1 FROM messages WHERE src=? LIMIT 1", src).Scan(&exists); err == sql.ErrNoRows {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("check messages for src %q: %w", src, err)
	}
	if _, err := exec.Exec(
		"DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE src=?)",
		src,
	); err != nil {
		return 0, fmt.Errorf("delete messages_fts for src %q: %w", src, err)
	}
	if _, err := exec.Exec(
		"DELETE FROM message_tools WHERE message_id IN (SELECT id FROM messages WHERE src=?)",
		src,
	); err != nil {
		return 0, fmt.Errorf("delete message_tools for src %q: %w", src, err)
	}
	res, err := exec.Exec("DELETE FROM messages WHERE src=?", src)
	if err != nil {
		return 0, fmt.Errorf("delete messages for src %q: %w", src, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteMessagesForSrc removes all indexed messages, tool rows, and FTS5 postings
// associated with one source file/URI.
func (idx *Index) DeleteMessagesForSrc(src string) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	n, err := deleteMessagesForSrcExec(tx, src)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteMessagesForSrc deletes all messages for src within the transaction.
func (t *Tx) DeleteMessagesForSrc(src string) (int64, error) {
	return deleteMessagesForSrcExec(t.tx, src)
}

func deleteMessagesForSessionExec(exec dbExecutor, sessionRowID int64) (int64, error) {
	var exists int
	if err := exec.QueryRow("SELECT 1 FROM messages WHERE session_rowid=? LIMIT 1", sessionRowID).Scan(&exists); err == sql.ErrNoRows {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("check messages for session %d: %w", sessionRowID, err)
	}
	if _, err := exec.Exec(
		"DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE session_rowid=?)",
		sessionRowID,
	); err != nil {
		return 0, fmt.Errorf("delete messages_fts for session %d: %w", sessionRowID, err)
	}
	if _, err := exec.Exec(
		"DELETE FROM message_tools WHERE message_id IN (SELECT id FROM messages WHERE session_rowid=?)",
		sessionRowID,
	); err != nil {
		return 0, fmt.Errorf("delete message_tools for session %d: %w", sessionRowID, err)
	}
	res, err := exec.Exec("DELETE FROM messages WHERE session_rowid=?", sessionRowID)
	if err != nil {
		return 0, fmt.Errorf("delete messages for session %d: %w", sessionRowID, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteMessagesForSession removes all indexed messages, tool rows, and FTS5
// postings belonging to sessionRowID.
func (idx *Index) DeleteMessagesForSession(sessionRowID int64) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	n, err := deleteMessagesForSessionExec(tx, sessionRowID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteMessagesForSession deletes all messages for sessionRowID within the transaction.
func (t *Tx) DeleteMessagesForSession(sessionRowID int64) (int64, error) {
	return deleteMessagesForSessionExec(t.tx, sessionRowID)
}

// DeleteSession deletes a single session (regardless of storage tier) and all its
// messages, tool rows, FTS5 postings, and unreferenced sources.
func (idx *Index) DeleteSession(agent, sessionID string) (int64, error) {
	return idx.DeleteSessions(agent, []string{sessionID}, "", nil)
}

// DeleteSessions atomically deletes specific sessions and their messages, FTS5
// postings, and tool rows. When storage is non-empty ("live" or "archive"), only
// sessions matching that storage tier are deleted. Candidate source rows are
// pruned only when no surviving message or session still references them.
func (idx *Index) DeleteSessions(agent string, sessionIDs []string, storage string, removeSources []string) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	sidSet := make(map[string]struct{}, len(sessionIDs))
	for _, s := range sessionIDs {
		if s != "" {
			sidSet[s] = struct{}{}
		}
	}
	sids := make([]string, 0, len(sidSet))
	for s := range sidSet {
		sids = append(sids, s)
	}
	sort.Strings(sids)

	candSources := make(map[string]struct{}, len(removeSources))
	for _, s := range removeSources {
		if s != "" {
			candSources[s] = struct{}{}
		}
	}
	if len(sids) == 0 && len(candSources) == 0 {
		return 0, nil
	}

	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var deletedRows int64
	var deletedSIDs []string

	for i := 0; i < len(sids); i += 400 {
		end := min(i+400, len(sids))
		chunk := sids[i:end]
		ph := placeholders(len(chunk))
		q := "SELECT id, session_id, file_path, sources FROM sessions WHERE agent=? AND session_id IN (" + ph + ")"
		args := make([]any, 0, len(chunk)+2)
		args = append(args, agent)
		for _, s := range chunk {
			args = append(args, s)
		}
		if storage != "" {
			q += " AND storage=?"
			args = append(args, storage)
		}

		rows, err := tx.Query(q, args...)
		if err != nil {
			return 0, err
		}
		var rowIDs []int64
		for rows.Next() {
			var id int64
			var sid, fp, srcsJSON string
			if err := rows.Scan(&id, &sid, &fp, &srcsJSON); err != nil {
				rows.Close()
				return 0, err
			}
			rowIDs = append(rowIDs, id)
			deletedSIDs = append(deletedSIDs, sid)
			if fp != "" {
				candSources[fp] = struct{}{}
			}
			var srcs []string
			if srcsJSON != "" && json.Unmarshal([]byte(srcsJSON), &srcs) == nil {
				for _, sp := range srcs {
					if sp != "" {
						candSources[sp] = struct{}{}
					}
				}
			}
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		if len(rowIDs) == 0 {
			continue
		}

		rph := placeholders(len(rowIDs))
		rargs := int64Anys(rowIDs)

		mrows, err := tx.Query("SELECT DISTINCT src FROM messages WHERE session_rowid IN ("+rph+")", rargs...)
		if err != nil {
			return 0, err
		}
		for mrows.Next() {
			var src string
			if err := mrows.Scan(&src); err != nil {
				mrows.Close()
				return 0, err
			}
			if src != "" {
				candSources[src] = struct{}{}
			}
		}
		if err := mrows.Close(); err != nil {
			return 0, err
		}

		if _, err := tx.Exec(
			"DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE session_rowid IN ("+rph+"))",
			rargs...,
		); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(
			"DELETE FROM message_tools WHERE message_id IN (SELECT id FROM messages WHERE session_rowid IN ("+rph+"))",
			rargs...,
		); err != nil {
			return 0, err
		}
		if _, err := tx.Exec("DELETE FROM messages WHERE session_rowid IN ("+rph+")", rargs...); err != nil {
			return 0, err
		}
		res, err := tx.Exec("DELETE FROM sessions WHERE id IN ("+rph+")", rargs...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		deletedRows += n
	}

	sortedCands := make([]string, 0, len(candSources))
	for s := range candSources {
		sortedCands = append(sortedCands, s)
	}
	sort.Strings(sortedCands)

	for _, src := range sortedCands {
		var exists int
		if err := tx.QueryRow("SELECT 1 FROM messages WHERE src=? LIMIT 1", src).Scan(&exists); err == nil {
			continue
		} else if err != sql.ErrNoRows {
			return 0, err
		}
		if err := tx.QueryRow("SELECT 1 FROM sessions WHERE file_path=? LIMIT 1", src).Scan(&exists); err == nil {
			continue
		} else if err != sql.ErrNoRows {
			return 0, err
		}
		if _, err := tx.Exec("DELETE FROM sources WHERE path=?", src); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if len(deletedSIDs) > 0 {
		idx.evictCachedSessions(agent, deletedSIDs)
	}
	return deletedRows, nil
}

// ClearLiveSourcesForSessions removes live source watermarks for agent/sessionIDs
// so the next incremental scan re-indexes surviving live transcripts.
func (idx *Index) ClearLiveSourcesForSessions(agent string, sessionIDs []string) (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var removed int64
	if agent == "zcode" || agent == "opencode" {
		res, err := tx.Exec("DELETE FROM sources WHERE agent=? AND storage='live'", agent)
		if err != nil {
			return 0, err
		}
		removed, _ = res.RowsAffected()
	} else if len(sessionIDs) > 0 {
		seen := make(map[string]struct{}, len(sessionIDs))
		keys := make([]string, 0, len(sessionIDs))
		for _, sid := range sessionIDs {
			if sid == "" {
				continue
			}
			k := agent + ":" + sid
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for i := 0; i < len(keys); i += 400 {
			chunk := keys[i:min(i+400, len(keys))]
			args := make([]any, 0, len(chunk)+1)
			args = append(args, agent)
			for _, k := range chunk {
				args = append(args, k)
			}
			res, err := tx.Exec(
				"DELETE FROM sources WHERE agent=? AND storage='live' AND session_key IN ("+placeholders(len(chunk))+")",
				args...,
			)
			if err != nil {
				return 0, err
			}
			n, _ := res.RowsAffected()
			removed += n
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return removed, nil
}

// DeleteAgent removes all indexed data for a single agent (live + archive, online + offline).
func (idx *Index) DeleteAgent(agent string) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE agent=?)", agent); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM message_tools WHERE agent=?", agent); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM messages WHERE agent=?", agent); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sources WHERE agent=?", agent); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE agent=?", agent); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	idx.evictCachedSessions(agent, nil)
	return nil
}

// DeleteAgentOnline removes indexed data for agent while preserving sessions,
// sources, messages, tool rows, and FTS5 postings belonging to offline archive
// mounts unless includeOfflineArchives is true.
func (idx *Index) DeleteAgentOnline(agent string, includeOfflineArchives bool) error {
	if includeOfflineArchives {
		return idx.DeleteAgent(agent)
	}
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	const offlineSessionClause = `
		storage = 'archive' AND archive_mount <> ''
		AND NOT EXISTS (
			SELECT 1 FROM archive_mounts am
			WHERE am.mount_id = sessions.archive_mount AND am.online = 1
		)`
	const offlineSourceClause = `
		storage = 'archive' AND mount_id <> ''
		AND NOT EXISTS (
			SELECT 1 FROM archive_mounts am
			WHERE am.mount_id = sources.mount_id AND am.online = 1
		)`

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		DELETE FROM messages_fts
		WHERE rowid IN (
			SELECT m.id FROM messages m
			WHERE m.agent = ?
			  AND m.session_rowid NOT IN (
				SELECT id FROM sessions WHERE agent = ? AND (`+offlineSessionClause+`)
			  )
		)`, agent, agent); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		DELETE FROM message_tools
		WHERE agent = ?
		  AND message_id IN (
			SELECT m.id FROM messages m
			WHERE m.agent = ?
			  AND m.session_rowid NOT IN (
				SELECT id FROM sessions WHERE agent = ? AND (`+offlineSessionClause+`)
			  )
		  )`, agent, agent, agent); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		DELETE FROM messages
		WHERE agent = ?
		  AND session_rowid NOT IN (
			SELECT id FROM sessions WHERE agent = ? AND (`+offlineSessionClause+`)
		  )`, agent, agent); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sources WHERE agent = ? AND NOT ("+offlineSourceClause+")", agent); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE agent = ? AND NOT ("+offlineSessionClause+")", agent); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	idx.evictCachedSessions(agent, nil)
	return nil
}

// -- Sources (scan watermarks) ------------------------------------------------

// GetSource returns the watermark row for path, or (nil, nil) if not found.
func (idx *Index) GetSource(path string) (*SourceRow, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	var s SourceRow
	var stateJSON string
	err := idx.readDB.QueryRow(
		"SELECT path, agent, session_key, size, mtime_ns, state, storage, mount_id FROM sources WHERE path=?",
		path,
	).Scan(&s.Path, &s.Agent, &s.SessionKey, &s.Size, &s.MtimeNS, &stateJSON, &s.Storage, &s.MountID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.State = map[string]any{}
	if stateJSON != "" {
		_ = json.Unmarshal([]byte(stateJSON), &s.State)
	}
	if s.State == nil {
		s.State = map[string]any{}
	}
	if s.Storage == "" {
		s.Storage = "live"
	}
	return &s, nil
}

func setSourceExec(exec dbExecutor, path, agent, sessionKey string, size, mtimeNS int64, state map[string]any, storage, mountID string) error {
	if state == nil {
		state = map[string]any{}
	}
	if storage == "" {
		storage = "live"
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal source state: %w", err)
	}
	_, err = exec.Exec(`
		INSERT INTO sources(path, agent, session_key, size, mtime_ns, state, storage, mount_id)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET
		  agent=excluded.agent,
		  session_key=excluded.session_key,
		  size=excluded.size,
		  mtime_ns=excluded.mtime_ns,
		  state=excluded.state,
		  storage=excluded.storage,
		  mount_id=excluded.mount_id`,
		path, agent, sessionKey, size, mtimeNS, string(stateJSON), storage, mountID,
	)
	return err
}

// SetSource upserts a source watermark row.
func (idx *Index) SetSource(path, agent, sessionKey string, size, mtimeNS int64, state map[string]any, storage, mountID string) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return setSourceExec(idx.writeDB, path, agent, sessionKey, size, mtimeNS, state, storage, mountID)
}

// SetSource upserts a source watermark row within the transaction.
func (t *Tx) SetSource(path, agent, sessionKey string, size, mtimeNS int64, state map[string]any, storage, mountID string) error {
	return setSourceExec(t.tx, path, agent, sessionKey, size, mtimeNS, state, storage, mountID)
}

// DeleteSource deletes a single source watermark row by path.
func (idx *Index) DeleteSource(path string) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	_, err := idx.writeDB.Exec("DELETE FROM sources WHERE path=?", path)
	return err
}

// PruneMissingSources removes watermark rows, indexed messages, FTS5 postings,
// and orphaned sessions for source files that no longer exist on disk.
//
// Archive sources (storage == "archive" or sdx:// URI) are ONLY pruned when
// their mount_id is present in onlineMountRoots AND the mount's sentinel file
// (.sessiondex-archive.json) is present AND the bundle file is missing.
// Passing nil for onlineMountRoots automatically uses online mounts recorded in
// the archive_mounts table (still re-verifying sentinel files on disk).
func (idx *Index) PruneMissingSources(onlineMountRoots map[string]string) (int, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	verifiedMounts := make(map[string]string)
	if onlineMountRoots != nil {
		for mid, root := range onlineMountRoots {
			if root != "" && fileExists(filepath.Join(root, SentinelFilename)) {
				verifiedMounts[mid] = root
			}
		}
	} else {
		mrows, err := tx.Query("SELECT mount_id, root_path FROM archive_mounts WHERE online = 1")
		if err != nil {
			return 0, err
		}
		for mrows.Next() {
			var mid, root string
			if err := mrows.Scan(&mid, &root); err != nil {
				mrows.Close()
				return 0, err
			}
			if root != "" && fileExists(filepath.Join(root, SentinelFilename)) {
				verifiedMounts[mid] = root
			}
		}
		if err := mrows.Close(); err != nil {
			return 0, err
		}
	}

	type srcEntry struct {
		path    string
		storage string
		mountID string
	}
	var allSources []srcEntry
	srows, err := tx.Query("SELECT path, storage, mount_id FROM sources")
	if err != nil {
		return 0, err
	}
	for srows.Next() {
		var e srcEntry
		if err := srows.Scan(&e.path, &e.storage, &e.mountID); err != nil {
			srows.Close()
			return 0, err
		}
		allSources = append(allSources, e)
	}
	if err := srows.Close(); err != nil {
		return 0, err
	}

	removed := 0
	for _, s := range allSources {
		if s.storage == "archive" || strings.HasPrefix(s.path, SDXURIPrefix) {
			mid, relpath, err := ParseSDXURI(s.path)
			if err != nil {
				continue
			}
			root, online := verifiedMounts[mid]
			if !online {
				continue
			}
			if !fileExists(filepath.Join(root, SentinelFilename)) {
				continue
			}
			if !fileExists(filepath.Join(root, filepath.FromSlash(relpath))) {
				if _, err := deleteMessagesForSrcExec(tx, s.path); err != nil {
					return 0, err
				}
				if _, err := tx.Exec("DELETE FROM sources WHERE path=?", s.path); err != nil {
					return 0, err
				}
				removed++
			}
		} else {
			if _, statErr := os.Stat(s.path); os.IsNotExist(statErr) {
				if _, err := deleteMessagesForSrcExec(tx, s.path); err != nil {
					return 0, err
				}
				if _, err := tx.Exec("DELETE FROM sources WHERE path=?", s.path); err != nil {
					return 0, err
				}
				removed++
			}
		}
	}

	var deadIDs []int64
	if removed > 0 {
		type deadSess struct {
			id      int64
			fp      string
			storage string
			mount   string
			relpath string
		}
		var cands []deadSess
		drows, err := tx.Query(`
			SELECT s.id, s.file_path, s.storage, s.archive_mount, s.archive_relpath
			FROM sessions s
			WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_rowid = s.id)`)
		if err != nil {
			return 0, err
		}
		for drows.Next() {
			var d deadSess
			if err := drows.Scan(&d.id, &d.fp, &d.storage, &d.mount, &d.relpath); err != nil {
				drows.Close()
				return 0, err
			}
			cands = append(cands, d)
		}
		if err := drows.Close(); err != nil {
			return 0, err
		}

		for _, d := range cands {
			if d.storage == "archive" || strings.HasPrefix(d.fp, SDXURIPrefix) {
				mid, rel := d.mount, d.relpath
				if (mid == "" || rel == "") && strings.HasPrefix(d.fp, SDXURIPrefix) {
					var parseErr error
					mid, rel, parseErr = ParseSDXURI(d.fp)
					if parseErr != nil {
						continue
					}
				}
				root, online := verifiedMounts[mid]
				if !online || !fileExists(filepath.Join(root, SentinelFilename)) {
					continue
				}
				if rel == "" || !fileExists(filepath.Join(root, filepath.FromSlash(rel))) {
					deadIDs = append(deadIDs, d.id)
				}
			} else if d.fp != "" {
				if _, statErr := os.Stat(d.fp); os.IsNotExist(statErr) {
					deadIDs = append(deadIDs, d.id)
				}
			}
		}

		for _, id := range deadIDs {
			if _, err := tx.Exec("DELETE FROM sessions WHERE id=?", id); err != nil {
				return 0, err
			}
		}

		var refreshIDs []int64
		rrows, err := tx.Query(`
			SELECT id FROM sessions
			WHERE msg_count <> (SELECT COUNT(*) FROM messages WHERE session_rowid = sessions.id)`)
		if err != nil {
			return 0, err
		}
		for rrows.Next() {
			var id int64
			if err := rrows.Scan(&id); err != nil {
				rrows.Close()
				return 0, err
			}
			refreshIDs = append(refreshIDs, id)
		}
		if err := rrows.Close(); err != nil {
			return 0, err
		}
		for _, id := range refreshIDs {
			if err := idx.refreshSessionStatsExec(tx, id); err != nil {
				return 0, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if len(deadIDs) > 0 {
		idx.clearSessionCache()
	}
	return removed, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func int64Anys(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}
