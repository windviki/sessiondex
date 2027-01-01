package provider

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

// SQLiteReadonlyURI builds a properly percent-encoded SQLite read-only file URI
// for POSIX paths, Windows drive paths, UNC paths, and extended-length \\?\
// Windows paths (matching src/sessiondex/provider/sqlite_provider.py:sqlite_readonly_uri).
func SQLiteReadonlyURI(dbPath string) string {
	return sqliteFileURI(dbPath, true)
}

func sqliteFileURI(dbPath string, readonly bool) string {
	raw := dbPath

	// Handle Windows extended-length prefixes before normalizing separators.
	isUNC := false
	if len(raw) >= 8 && strings.EqualFold(raw[:8], `\\?\UNC\`) {
		raw = `\\` + raw[8:]
		isUNC = true
	} else if len(raw) >= 4 && raw[:4] == `\\?\` {
		raw = raw[4:]
	} else if strings.HasPrefix(raw, `\\`) {
		isUNC = true
	}

	// Detect Windows drive-letter paths (e.g. C:\... or C:/...).
	isWinDrive := !isUNC && len(raw) >= 2 && isASCIILetter(raw[0]) && raw[1] == ':'

	suffix := ""
	if readonly {
		suffix = "?mode=ro"
	}

	if isUNC {
		trimmed := strings.TrimLeft(raw, `\/`)
		slashed := strings.ReplaceAll(trimmed, `\`, "/")
		// SQLite rejects non-empty URI authorities (file://server/share/...);
		// UNC paths must use an empty authority (file:////server/share/...).
		return "file:////" + escapeURIPathSegments(slashed, false) + suffix
	}

	if isWinDrive {
		slashed := strings.ReplaceAll(raw, `\`, "/")
		return "file:///" + escapeURIPathSegments(slashed, true) + suffix
	}

	// Native POSIX path: resolve to absolute path if possible.
	target := raw
	if abs, err := filepath.Abs(target); err == nil {
		target = abs
	}
	if eval, err := filepath.EvalSymlinks(target); err == nil {
		target = eval
	}
	slashed := filepath.ToSlash(target)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + escapeURIPathSegments(slashed, false) + suffix
}

func escapeURIPathSegments(slashed string, keepDriveColon bool) string {
	parts := strings.Split(slashed, "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		if keepDriveColon && i == 0 && len(part) == 2 && isASCIILetter(part[0]) && part[1] == ':' {
			continue
		}
		parts[i] = escapeURISegment(part)
	}
	return strings.Join(parts, "/")
}

func escapeURISegment(seg string) string {
	// url.PathEscape escapes space -> %20, # -> %23, % -> %25, ? -> %3F, and UTF-8 bytes.
	return url.PathEscape(seg)
}

// ConnectReadonly opens dbPath strictly read-only via SQLite URI mode=ro and
// probes sqlite_master + message. If the read-only open or probe fails (e.g. a
// stale WAL needing recovery) and cacheDir is non-empty, it falls back to a
// recovered snapshot copy inside cacheDir without ever modifying dbPath.
func ConnectReadonly(dbPath string, cacheDir string) (*sql.DB, error) {
	uri := SQLiteReadonlyURI(dbPath)
	db, err := sql.Open("sqlite3", uri)
	if err == nil {
		db.SetMaxOpenConns(1)
		if _, pErr := db.Exec("PRAGMA busy_timeout=3000"); pErr == nil {
			var cnt int
			if qErr := db.QueryRow("SELECT count(*) FROM sqlite_master").Scan(&cnt); qErr == nil {
				rows, mErr := db.Query("SELECT rowid FROM message LIMIT 1")
				if mErr == nil {
					for rows.Next() {
					}
					rErr := rows.Err()
					_ = rows.Close()
					if rErr == nil {
						return db, nil
					}
					err = rErr
				} else {
					err = mErr
				}
			} else {
				err = qErr
			}
		} else {
			err = pErr
		}
		_ = db.Close()
	}
	if cacheDir == "" {
		return nil, err
	}
	return OpenSnapshot(dbPath, cacheDir)
}

// OpenSnapshot copies dbPath (and any sibling -wal sidecar) into a uniquely
// keyed staging directory under cacheDir/snapshots, atomically renames it into
// place, opens the recovered snapshot, and prunes older snapshots for the same
// database path.
func OpenSnapshot(dbPath string, cacheDir string) (*sql.DB, error) {
	st, err := os.Stat(dbPath)
	if err != nil {
		return nil, err
	}
	walPath := dbPath + "-wal"
	stamp := st.ModTime().UnixNano()
	var walSize int64
	hasWal := false
	if wst, wErr := os.Stat(walPath); wErr == nil && !wst.IsDir() {
		hasWal = true
		if wst.ModTime().UnixNano() > stamp {
			stamp = wst.ModTime().UnixNano()
		}
		walSize = wst.Size()
	}

	resolved := dbPath
	if abs, aErr := filepath.Abs(dbPath); aErr == nil {
		resolved = abs
	}
	if eval, eErr := filepath.EvalSymlinks(resolved); eErr == nil {
		resolved = eval
	}
	sum := sha256.Sum256([]byte(resolved))
	pathHash := hex.EncodeToString(sum[:])[:8]

	baseName := filepath.Base(dbPath)
	stem := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	snapPrefix := fmt.Sprintf("%s-%s", stem, pathHash)
	snapsRoot := filepath.Join(cacheDir, "snapshots")
	if err := os.MkdirAll(snapsRoot, 0o755); err != nil {
		return nil, err
	}
	snapDir := filepath.Join(snapsRoot, fmt.Sprintf("%s-%d-%d", snapPrefix, stamp, walSize))
	target := filepath.Join(snapDir, baseName)

	if !isFile(target) {
		staging, err := os.MkdirTemp(snapsRoot, "."+snapPrefix+"-")
		if err != nil {
			return nil, err
		}
		cleanupStaging := true
		defer func() {
			if cleanupStaging {
				_ = os.RemoveAll(staging)
			}
		}()
		if err := copyFileContents(dbPath, filepath.Join(staging, baseName)); err != nil {
			return nil, err
		}
		if hasWal {
			if err := copyFileContents(walPath, filepath.Join(staging, baseName+"-wal")); err != nil {
				return nil, err
			}
		}
		if err := os.Rename(staging, snapDir); err != nil {
			if !isFile(target) {
				return nil, err
			}
		} else {
			cleanupStaging = false
		}
	}

	db, err := sql.Open("sqlite3", sqliteFileURI(target, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=3000"); err != nil {
		_ = db.Close()
		return nil, err
	}

	// Prune older snapshots for the same database path.
	if entries, err := os.ReadDir(snapsRoot); err == nil {
		prefix := snapPrefix + "-"
		snapBase := filepath.Base(snapDir)
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasPrefix(name, prefix) && name != snapBase {
				_ = os.RemoveAll(filepath.Join(snapsRoot, name))
			}
		}
	}
	return db, nil
}

func copyFileContents(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

type sqliteSessionRow struct {
	id          string
	directory   string
	title       string
	timeCreated int64
	timeUpdated int64
	taskType    string
	parentID    string
}

type sqliteSessionInfo struct {
	cwd      string
	subagent bool
	excluded bool
}

// SQLiteProvider implements shared read-only SQLite session discovery,
// incremental rowid watermark scanning, and message normalization for ZCode
// and OpenCode.
type SQLiteProvider struct {
	agent            string
	dbPath           string
	cacheDir         string
	isSubagentFn     func(row sqliteSessionRow) bool
	sessionFilterSQL func(cols map[string]bool) string
}

func (p *SQLiteProvider) Name() string         { return p.agent }
func (p *SQLiteProvider) Kind() string         { return "sqlite" }
func (p *SQLiteProvider) SupportsAppend() bool { return true }
func (p *SQLiteProvider) HasStorage() bool     { return pathExists(p.dbPath) }

// SourceFingerprint folds -wal and -shm sidecars into (size, mtimeNS) so
// WAL-only writes trigger incremental scans.
func (p *SQLiteProvider) SourceFingerprint(path string) (int64, int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	size := st.Size()
	mtime := st.ModTime().UnixNano()
	for _, suffix := range []string{"-wal", "-shm"} {
		if sst, sErr := os.Stat(path + suffix); sErr == nil && !sst.IsDir() {
			size += sst.Size()
			if sst.ModTime().UnixNano() > mtime {
				mtime = sst.ModTime().UnixNano()
			}
		}
	}
	return size, mtime, nil
}

func (p *SQLiteProvider) connect() (*sql.DB, error) {
	return ConnectReadonly(p.dbPath, p.cacheDir)
}

func (p *SQLiteProvider) isSubagent(row sqliteSessionRow) bool {
	if p.isSubagentFn != nil {
		return p.isSubagentFn(row)
	}
	return false
}

func (p *SQLiteProvider) filterSQL(cols map[string]bool) string {
	if p.sessionFilterSQL != nil {
		return p.sessionFilterSQL(cols)
	}
	return ""
}

func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func partOrderSQL(db *sql.DB) string {
	cols, err := tableColumns(db, "part")
	if err != nil {
		return "rowid"
	}
	if cols["sequence"] {
		orderCols := []string{"sequence"}
		if cols["time_created"] {
			orderCols = append(orderCols, "time_created")
		}
		if cols["id"] {
			orderCols = append(orderCols, "id")
		}
		return strings.Join(orderCols, ", ")
	}
	return "rowid"
}

func querySessionRows(db *sql.DB, wanted []string, where string) ([]sqliteSessionRow, error) {
	query := "SELECT " + strings.Join(wanted, ", ") + " FROM session"
	if where != "" {
		query += " WHERE " + where
	}
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []sqliteSessionRow
	for rows.Next() {
		var r sqliteSessionRow
		ptrs := make([]any, len(wanted))
		nullStrs := make([]sql.NullString, len(wanted))
		nullInts := make([]sql.NullInt64, len(wanted))
		for i, col := range wanted {
			switch col {
			case "time_created", "time_updated":
				ptrs[i] = &nullInts[i]
			default:
				ptrs[i] = &nullStrs[i]
			}
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, col := range wanted {
			switch col {
			case "id":
				r.id = nullStrs[i].String
			case "directory":
				r.directory = nullStrs[i].String
			case "title":
				r.title = nullStrs[i].String
			case "time_created":
				r.timeCreated = nullInts[i].Int64
			case "time_updated":
				r.timeUpdated = nullInts[i].Int64
			case "task_type":
				r.taskType = nullStrs[i].String
			case "parent_id":
				r.parentID = nullStrs[i].String
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *SQLiteProvider) Discover() ([]model.SessionMeta, error) {
	if !isFile(p.dbPath) {
		return nil, nil
	}
	db, err := p.connect()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	cols, err := tableColumns(db, "session")
	if err != nil {
		return nil, err
	}
	candidates := []string{"id", "directory", "title", "time_created", "time_updated", "task_type", "parent_id"}
	var wanted []string
	for _, c := range candidates {
		if cols[c] {
			wanted = append(wanted, c)
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}

	where := p.filterSQL(cols)
	rows, err := querySessionRows(db, wanted, where)
	if err != nil {
		return nil, err
	}

	out := make([]model.SessionMeta, 0, len(rows))
	for _, row := range rows {
		out = append(out, model.SessionMeta{
			Agent:           p.agent,
			SessionID:       row.id,
			Title:           row.title,
			Cwd:             row.directory,
			FilePath:        p.dbPath,
			FirstTS:         row.timeCreated,
			LastTS:          row.timeUpdated,
			Subagent:        p.isSubagent(row),
			ParentSessionID: row.parentID,
			Sources:         []string{p.dbPath},
		})
	}
	return out, nil
}

func (p *SQLiteProvider) sessionIndex(db *sql.DB) (map[string]sqliteSessionInfo, error) {
	out := make(map[string]sqliteSessionInfo)
	cols, err := tableColumns(db, "session")
	if err != nil {
		return out, err
	}
	var wanted []string
	for _, c := range []string{"id", "directory", "task_type", "parent_id"} {
		if cols[c] {
			wanted = append(wanted, c)
		}
	}
	if len(wanted) == 0 {
		return out, nil
	}
	where := p.filterSQL(cols)
	rows, err := querySessionRows(db, wanted, where)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.id] = sqliteSessionInfo{
			cwd:      row.directory,
			subagent: p.isSubagent(row),
		}
	}
	if where != "" {
		exRows, err := db.Query("SELECT id FROM session WHERE NOT (" + where + ")")
		if err != nil {
			return nil, err
		}
		defer exRows.Close()
		for exRows.Next() {
			var id string
			if err := exRows.Scan(&id); err != nil {
				return nil, err
			}
			out[id] = sqliteSessionInfo{excluded: true}
		}
		if err := exRows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (p *SQLiteProvider) loadMessage(
	db *sql.DB,
	messageID string,
	sessions map[string]sqliteSessionInfo,
	dbPath string,
	forIndex bool,
	partOrder string,
) (*model.MessageRecord, error) {
	var rowid int64
	var id, sessionID string
	var timeCreated sql.NullInt64
	var rawData sql.NullString
	err := db.QueryRow(
		"SELECT rowid, id, session_id, time_created, data FROM message WHERE id = ?",
		messageID,
	).Scan(&rowid, &id, &sessionID, &timeCreated, &rawData)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var data map[string]any
	if rawData.Valid && rawData.String != "" {
		_ = json.Unmarshal([]byte(rawData.String), &data)
	}
	if data == nil {
		data = map[string]any{}
	}
	role, _ := data["role"].(string)
	if role != "user" && role != "assistant" {
		return nil, nil
	}

	var ts int64
	if timeObj, ok := data["time"].(map[string]any); ok {
		ts = ParseISOMS(timeObj["created"])
	}
	if ts == 0 && timeCreated.Valid {
		ts = timeCreated.Int64
	}

	sinfo := sessions[sessionID]
	if forIndex && sinfo.excluded {
		return nil, nil
	}

	cwd := ""
	if pathObj, ok := data["path"].(map[string]any); ok {
		cwd = asString(pathObj["cwd"])
	}
	modelName := asString(data["modelId"])
	if modelName == "" {
		modelName = asString(data["modelID"])
	}
	if modelName == "" {
		if ms, ok := data["model"].(string); ok {
			modelName = ms
		}
	}
	if modelName == "" {
		if sel, ok := data["modelSelection"].(map[string]any); ok {
			modelName = asString(sel["modelId"])
			if modelName == "" {
				modelName = asString(sel["modelID"])
			}
		}
	}
	if modelName == "" {
		if mobj, ok := data["model"].(map[string]any); ok {
			modelName = asString(mobj["modelID"])
			if modelName == "" {
				modelName = asString(mobj["modelId"])
			}
		}
	}
	if cwd == "" {
		if snap, ok := data["contextSnapshot"].(map[string]any); ok {
			if env, ok := snap["envInfo"].(map[string]any); ok {
				cwd = asString(env["cwd"])
			}
		}
	}
	if cwd == "" {
		cwd = sinfo.cwd
	}

	orderSQL := partOrder
	if orderSQL == "" {
		orderSQL = partOrderSQL(db)
	}
	partRows, err := db.Query(
		"SELECT data FROM part WHERE message_id = ? ORDER BY "+orderSQL,
		messageID,
	)
	if err != nil {
		return nil, err
	}
	defer partRows.Close()

	var texts []string
	var reasoning []string
	var tools []model.ToolCall
	var stepUsage model.UsageStats

	for partRows.Next() {
		var pRaw sql.NullString
		if err := partRows.Scan(&pRaw); err != nil {
			return nil, err
		}
		if !pRaw.Valid || pRaw.String == "" {
			continue
		}
		var pdata map[string]any
		if err := json.Unmarshal([]byte(pRaw.String), &pdata); err != nil || pdata == nil {
			continue
		}
		ptype, _ := pdata["type"].(string)
		switch ptype {
		case "text":
			if s, ok := pdata["text"].(string); ok {
				texts = append(texts, s)
			}
		case "reasoning":
			if s, ok := pdata["text"].(string); ok {
				reasoning = append(reasoning, s)
			}
		case "step-finish":
			var costVal *float64
			if f, ok := asPosFloat(pdata["cost"]); ok {
				costVal = floatPtr(f)
			}
			uSrc := pdata["tokens"]
			if !isTruthy(uSrc) {
				uSrc = pdata["usage"]
			}
			if u := ParseUsageDict(uSrc, costVal, boolPtr(false)); u != nil {
				stepUsage.Add(u)
			}
		case "tool":
			stateMap, _ := pdata["state"].(map[string]any)
			var rawInput any
			if stateMap != nil {
				rawInput = stateMap["input"]
			}
			var storedInput any
			if !forIndex {
				storedInput = rawInput
			}
			callID := asString(pdata["callID"])
			if callID == "" {
				callID = asString(pdata["callId"])
			}
			call := model.ToolCall{
				Name:         asString(pdata["tool"]),
				InputSummary: SummarizeInput(rawInput),
				Input:        storedInput,
				CallID:       callID,
			}
			if stateMap != nil {
				rawOut := stateMap["output"]
				rawErr := stateMap["error"]
				var outStr string
				if rawOut == nil && isTruthy(rawErr) {
					outStr = "error: " + asString(rawErr)
				} else if rawOut != nil {
					if s, ok := rawOut.(string); ok {
						outStr = s
					} else {
						outStr = asString(rawOut)
					}
				}
				outStr = capToolOutput(outStr, forIndex)
				call.Output = outStr
				call.ResultPreview = model.Truncate(outStr, 500)
				if asString(stateMap["status"]) == "error" || isTruthy(rawErr) {
					call.IsError = true
				}
			}
			tools = append(tools, call)
		}
	}
	if err := partRows.Err(); err != nil {
		return nil, err
	}

	var usage *model.UsageStats
	if stepUsage.HasData() {
		u := stepUsage
		usage = &u
	} else if role == "assistant" {
		var costVal *float64
		if f, ok := asPosFloat(data["cost"]); ok {
			costVal = floatPtr(f)
		}
		uSrc := data["tokens"]
		if !isTruthy(uSrc) {
			uSrc = data["usage"]
		}
		usage = ParseUsageDict(uSrc, costVal, boolPtr(false))
	}

	rec := &model.MessageRecord{
		Agent:     p.agent,
		SessionID: sessionID,
		TSMs:      ts,
		Role:      role,
		Text:      joinNonEmpty(texts, "\n"),
		Reasoning: joinNonEmpty(reasoning, "\n"),
		Tools:     tools,
		Locator:   model.NewSQLiteLocator(p.agent, dbPath, messageID),
		Subagent:  sinfo.subagent,
		Cwd:       cwd,
		Model:     modelName,
		Usage:     usage,
	}
	if forIndex && rec.Text == "" && rec.Reasoning == "" && len(rec.Tools) == 0 {
		return nil, nil
	}
	return rec, nil
}

func (p *SQLiteProvider) ScanSource(
	path string,
	_ *model.SessionMeta,
	state map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	dbPath := path
	if dbPath == "" {
		dbPath = p.dbPath
	}
	db, err := ConnectReadonly(dbPath, p.cacheDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	msgWM := stateInt64(state, "msg_wm")
	partWM := stateInt64(state, "part_wm")

	var maxMsg, maxPart int64
	if err := db.QueryRow("SELECT COALESCE(MAX(rowid), 0) FROM message").Scan(&maxMsg); err != nil {
		return nil, err
	}
	if err := db.QueryRow("SELECT COALESCE(MAX(rowid), 0) FROM part").Scan(&maxPart); err != nil {
		return nil, err
	}

	// VACUUM renumbers rowids so MAX(rowid) can drop below persisted watermarks;
	// self-heal by resetting both watermarks to 0.
	if maxMsg < msgWM || maxPart < partWM {
		msgWM = 0
		partWM = 0
	}

	affected := make(map[string]struct{})
	mRows, err := db.Query("SELECT id FROM message WHERE rowid > ? ORDER BY rowid", msgWM)
	if err != nil {
		return nil, err
	}
	for mRows.Next() {
		var id string
		if err := mRows.Scan(&id); err != nil {
			_ = mRows.Close()
			return nil, err
		}
		affected[id] = struct{}{}
	}
	if err := mRows.Err(); err != nil {
		_ = mRows.Close()
		return nil, err
	}
	_ = mRows.Close()

	pRows, err := db.Query("SELECT DISTINCT message_id FROM part WHERE rowid > ?", partWM)
	if err != nil {
		return nil, err
	}
	for pRows.Next() {
		var mid sql.NullString
		if err := pRows.Scan(&mid); err != nil {
			_ = pRows.Close()
			return nil, err
		}
		if mid.Valid && mid.String != "" {
			affected[mid.String] = struct{}{}
		}
	}
	if err := pRows.Err(); err != nil {
		_ = pRows.Close()
		return nil, err
	}
	_ = pRows.Close()

	if len(affected) > 0 {
		sessions, err := p.sessionIndex(db)
		if err != nil {
			return nil, err
		}
		orderSQL := partOrderSQL(db)
		ids := make([]string, 0, len(affected))
		for id := range affected {
			ids = append(ids, id)
		}
		sort.Strings(ids)

		for start := 0; start < len(ids); start += 500 {
			end := start + 500
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			placeholders := strings.Repeat("?,", len(chunk))
			placeholders = placeholders[:len(placeholders)-1]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			qRows, err := db.Query(
				"SELECT id FROM message WHERE id IN ("+placeholders+") ORDER BY rowid",
				args...,
			)
			if err != nil {
				return nil, err
			}
			var orderedIDs []string
			for qRows.Next() {
				var mid string
				if err := qRows.Scan(&mid); err != nil {
					_ = qRows.Close()
					return nil, err
				}
				orderedIDs = append(orderedIDs, mid)
			}
			if err := qRows.Err(); err != nil {
				_ = qRows.Close()
				return nil, err
			}
			_ = qRows.Close()

			for _, mid := range orderedIDs {
				rec, err := p.loadMessage(db, mid, sessions, dbPath, true, orderSQL)
				if err != nil {
					return nil, err
				}
				if rec != nil {
					if err := emit(*rec); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	return map[string]any{
		"msg_wm":  maxMsg,
		"part_wm": maxPart,
	}, nil
}

func (p *SQLiteProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error) {
	dbPath := session.FilePath
	if dbPath == "" {
		dbPath = p.dbPath
	}
	db, err := ConnectReadonly(dbPath, p.cacheDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	sessions, err := p.sessionIndex(db)
	if err != nil {
		return nil, err
	}
	orderSQL := partOrderSQL(db)

	rows, err := db.Query("SELECT id FROM message WHERE session_id = ? ORDER BY rowid", session.SessionID)
	if err != nil {
		return nil, err
	}
	var msgIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		msgIDs = append(msgIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	out := make([]MessageWithRaw, 0, len(msgIDs))
	for _, mid := range msgIDs {
		rec, err := p.loadMessage(db, mid, sessions, dbPath, false, orderSQL)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			continue
		}
		var raw map[string]any
		if includeRaw {
			raw, err = rawSQLiteMessage(db, mid, orderSQL)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, MessageWithRaw{Record: *rec, Raw: raw})
	}
	return out, nil
}

func queryRowsAsMaps(db *sql.DB, query string, args ...any) ([]map[string]any, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(cols))
		for i, col := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[col] = string(b)
			} else {
				m[col] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func rawSQLiteMessage(db *sql.DB, messageID string, partOrder string) (map[string]any, error) {
	msgRows, err := queryRowsAsMaps(db, "SELECT * FROM message WHERE id = ?", messageID)
	if err != nil {
		return nil, err
	}
	msgMap := map[string]any{}
	if len(msgRows) > 0 {
		msgMap = msgRows[0]
	}
	orderSQL := partOrder
	if orderSQL == "" {
		orderSQL = partOrderSQL(db)
	}
	parts, err := queryRowsAsMaps(db, "SELECT * FROM part WHERE message_id = ? ORDER BY "+orderSQL, messageID)
	if err != nil {
		return nil, err
	}
	if parts == nil {
		parts = []map[string]any{}
	}
	return map[string]any{
		"message": msgMap,
		"parts":   parts,
	}, nil
}

func (p *SQLiteProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	dbPath := loc.DB
	if dbPath == "" {
		dbPath = p.dbPath
	}
	db, err := ConnectReadonly(dbPath, p.cacheDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return rawSQLiteMessage(db, loc.MessageID, "")
}
