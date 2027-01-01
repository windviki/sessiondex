package collectors

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

// ZCodeOwnedChildTaskTypes lists ZCode session task_type values that are owned
// descendants of their parent session. Importantly, "fork" is strictly excluded
// because forked sessions are independent roots that must never be bundled or
// purged when archiving/purging their fork parent.
var ZCodeOwnedChildTaskTypes = map[string]bool{
	"subagent_child":        true,
	"selection_side_chat":   true,
	"workflow_child":        true,
	"nested_workflow_child": true,
}

var (
	zcodeArtifactURIRe = regexp.MustCompile(`zcode-artifact://([^/\s"'<>]+)/([^\s"'<>\\]+)`)
	opencodeToolOutRe  = regexp.MustCompile(`tool-output/(tool_[A-Za-z0-9_-]+)`)
)

func init() {
	RegisterArchiver("zcode", NewZCodeArchiver)
	RegisterArchiver("opencode", NewOpenCodeArchiver)
}

// ---------------------------------------------------------------------------
// Shared SQLite Collector Helpers
// ---------------------------------------------------------------------------

func tableHasFKTo(q SQLiteQuerier, table, targetTable string) bool {
	rows, err := q.Query("PRAGMA foreign_key_list(" + quoteSQLiteIdent(table) + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var id, seq int
		var refTable, fromCol, toCol, onUpdate, onDelete, match sql.NullString
		if err := rows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
			continue
		}
		if refTable.String == targetTable {
			return true
		}
	}
	return false
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(n*2 - 1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	return b.String()
}

func stringArgs(vals []string) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		out[i] = v
	}
	return out
}

func colSet(q SQLiteQuerier, table string) map[string]bool {
	cols, err := SQLiteTableColumns(q, table)
	if err != nil {
		return nil
	}
	out := make(map[string]bool, len(cols))
	for _, c := range cols {
		out[c] = true
	}
	return out
}

func dbFingerprintsNoShm(dbPath string) map[string]Fingerprint {
	fps := make(map[string]Fingerprint)
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		if fp, ok := PathFingerprint(p); ok {
			fps[p] = fp
		}
	}
	return fps
}

func parseJSONMapUseNumber(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil
	}
	return obj
}

func loadSQLiteSessionMessages(
	db *sql.DB,
	agent, dbPath string,
	sessionMeta model.SessionMeta,
	opencodeToolOutputDir string,
) ([]model.MessageRecord, []map[string]any, []map[string]any, error) {
	if !SQLiteTableExists(db, "message") {
		return nil, nil, nil, nil
	}
	msgCols := colSet(db, "message")
	partExists := SQLiteTableExists(db, "part")
	var partCols map[string]bool
	if partExists {
		partCols = colSet(db, "part")
	}

	msgOrder := "ORDER BY rowid"
	if msgCols["sequence"] {
		msgOrder = "ORDER BY COALESCE(sequence, rowid), time_created, id"
	}
	partOrder := "ORDER BY rowid"
	if partCols["sequence"] && partCols["time_created"] {
		partOrder = "ORDER BY COALESCE(sequence, rowid), time_created, id"
	}

	type rawMsgRow struct {
		id          string
		timeCreated int64
		hasCreated  bool
		data        string
	}
	rows, err := db.Query(
		"SELECT rowid, id, session_id, time_created, data FROM message WHERE session_id = ? "+msgOrder,
		sessionMeta.SessionID,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	var msgRows []rawMsgRow
	for rows.Next() {
		var rowid int64
		var id, sid, data sql.NullString
		var tc sql.NullInt64
		if err := rows.Scan(&rowid, &id, &sid, &tc, &data); err != nil {
			_ = rows.Close()
			return nil, nil, nil, err
		}
		msgRows = append(msgRows, rawMsgRow{
			id:          id.String,
			timeCreated: tc.Int64,
			hasCreated:  tc.Valid,
			data:        data.String,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, nil, err
	}
	_ = rows.Close()

	messages := make([]model.MessageRecord, 0, len(msgRows))
	rawRefs := make([]map[string]any, 0, len(msgRows))
	extras := make([]map[string]any, 0, len(msgRows))

	for msgIdx, row := range msgRows {
		messageID := row.id
		data := parseJSONMapUseNumber(row.data)
		if data == nil {
			continue
		}
		role, _ := data["role"].(string)
		if role != "user" && role != "assistant" {
			continue
		}

		var ts int64
		if timeObj, ok := data["time"].(map[string]any); ok && timeObj != nil {
			if v, ok := anyToInt64(timeObj["created"]); ok {
				ts = v
			}
		}
		if ts == 0 && row.hasCreated {
			ts = row.timeCreated
		}

		cwd := ""
		if pathObj, ok := data["path"].(map[string]any); ok && pathObj != nil {
			cwd = strVal(pathObj["cwd"])
		}
		if cwd == "" {
			if snap, ok := data["contextSnapshot"].(map[string]any); ok && snap != nil {
				if env, ok := snap["envInfo"].(map[string]any); ok && env != nil {
					cwd = strVal(env["cwd"])
				}
			}
		}
		if cwd == "" {
			cwd = sessionMeta.Cwd
		}

		modelName := firstNonEmptyStr(data["modelId"], data["modelID"])
		if modelName == "" {
			if ms, ok := data["model"].(string); ok {
				modelName = ms
			}
		}
		if modelName == "" {
			if sel, ok := data["modelSelection"].(map[string]any); ok && sel != nil {
				modelName = firstNonEmptyStr(sel["modelId"], sel["modelID"])
			}
		}
		if modelName == "" {
			if mobj, ok := data["model"].(map[string]any); ok && mobj != nil {
				modelName = firstNonEmptyStr(mobj["modelID"], mobj["modelId"], mobj["id"])
			}
		}

		var texts []string
		var reasoning []string
		var tools []model.ToolCall
		var stepUsage model.UsageStats

		if partExists {
			pRows, pErr := db.Query("SELECT data FROM part WHERE message_id = ? "+partOrder, messageID)
			if pErr == nil {
				for pRows.Next() {
					var pRaw sql.NullString
					if err := pRows.Scan(&pRaw); err != nil {
						continue
					}
					pdata := parseJSONMapUseNumber(pRaw.String)
					if pdata == nil {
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
						if f, ok := positiveFloat(pdata["cost"]); ok {
							costVal = Float64Ptr(f)
						}
						tokSrc := pdata["tokens"]
						if tokSrc == nil {
							tokSrc = pdata["usage"]
						}
						if u := provider.ParseUsageDict(tokSrc, costVal, BoolPtr(false)); u != nil {
							stepUsage.Add(u)
						}
					case "tool":
						state, _ := pdata["state"].(map[string]any)
						var rawInput any
						if state != nil {
							rawInput = state["input"]
						}
						call := model.ToolCall{
							Name:         strVal(pdata["tool"]),
							InputSummary: provider.SummarizeInput(rawInput),
							Input:        rawInput,
							CallID:       firstNonEmptyStr(pdata["callID"], pdata["callId"]),
						}
						if state != nil {
							outVal := state["output"]
							errVal := state["error"]
							var outS string
							if outVal == nil && errVal != nil && strVal(errVal) != "" {
								outS = "error: " + strVal(errVal)
							} else if s, ok := outVal.(string); ok {
								outS = s
							} else if outVal != nil {
								outS = strVal(outVal)
							}
							// Hydrate OpenCode spilled tool-output/tool_* files into canonical output.
							if opencodeToolOutputDir != "" && outS != "" {
								if m := opencodeToolOutRe.FindStringSubmatch(outS); len(m) >= 2 {
									spill := filepath.Join(opencodeToolOutputDir, m[1])
									if isRegularFile(spill) {
										if b, rerr := os.ReadFile(spill); rerr == nil {
											outS = string(b)
										}
									}
								}
							}
							call.Output = outS
							call.ResultPreview = model.Truncate(outS, 500)
							if strVal(state["status"]) == "error" || (errVal != nil && boolVal(errVal)) {
								call.IsError = true
							}
						}
						tools = append(tools, call)
					}
				}
				_ = pRows.Close()
			}
		}

		var usage *model.UsageStats
		if stepUsage.HasData() {
			uCopy := stepUsage
			usage = &uCopy
		} else if role == "assistant" {
			var costVal *float64
			if f, ok := positiveFloat(data["cost"]); ok {
				costVal = Float64Ptr(f)
			}
			tokSrc := data["tokens"]
			if tokSrc == nil {
				tokSrc = data["usage"]
			}
			usage = provider.ParseUsageDict(tokSrc, costVal, BoolPtr(false))
		}

		rec := model.MessageRecord{
			Agent:     agent,
			SessionID: sessionMeta.SessionID,
			TSMs:      ts,
			Role:      role,
			Text:      joinNonEmptyStrings(texts, "\n"),
			Reasoning: joinNonEmptyStrings(reasoning, "\n"),
			Tools:     tools,
			Locator:   model.NewSQLiteLocator(agent, dbPath, messageID),
			Subagent:  sessionMeta.Subagent,
			Cwd:       cwd,
			Model:     modelName,
			Usage:     usage,
		}
		messages = append(messages, rec)
		rawRefs = append(rawRefs, map[string]any{
			"member":     "raw/transcripts.tar.zst",
			"entry":      "db/message.jsonl",
			"message_id": messageID,
			"line":       msgIdx + 1,
		})
		extra := map[string]any{"native_msg_id": messageID}
		if pid := strVal(data["parentID"]); pid != "" {
			extra["parent_msg_id"] = pid
		}
		if fin := strVal(data["finish"]); fin != "" {
			extra["finish_reason"] = fin
		}
		if syn, hasSyn := data["synthetic"]; hasSyn && syn != nil {
			extra["synthetic"] = boolVal(syn)
		}
		extras = append(extras, extra)
	}

	return messages, rawRefs, extras, nil
}

// buildTopologicalSessionSortLess computes a topological comparator (parents
// strictly before children, breaking ties by time_created then id) from a
// session.jsonl dump so SQLiteInsertJSONLRows preserves json.Number precision
// while satisfying self-referential parent_id foreign keys.
func buildTopologicalSessionSortLess(jsonlBytes []byte) (func(a, b map[string]any) bool, []string) {
	parentByID := make(map[string]string)
	var allIDs []string

	for _, rawLine := range bytes.Split(jsonlBytes, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil || obj == nil {
			continue
		}
		sid := strVal(obj["id"])
		if sid == "" {
			continue
		}
		allIDs = append(allIDs, sid)
		parentByID[sid] = strVal(obj["parent_id"])
	}

	depthCache := make(map[string]int, len(parentByID))
	var depth func(sid string, visiting map[string]bool) int
	depth = func(sid string, visiting map[string]bool) int {
		if d, ok := depthCache[sid]; ok {
			return d
		}
		if visiting[sid] {
			return 0
		}
		visiting[sid] = true
		pid := parentByID[sid]
		d := 0
		if pid != "" {
			if _, exists := parentByID[pid]; exists {
				d = 1 + depth(pid, visiting)
			}
		}
		delete(visiting, sid)
		depthCache[sid] = d
		return d
	}
	for sid := range parentByID {
		depth(sid, make(map[string]bool))
	}

	less := func(a, b map[string]any) bool {
		aid := strVal(a["id"])
		bid := strVal(b["id"])
		da, db := depthCache[aid], depthCache[bid]
		if da != db {
			return da < db
		}
		ta, _ := anyToInt64(a["time_created"])
		tb, _ := anyToInt64(b["time_created"])
		if ta != tb {
			return ta < tb
		}
		return aid < bid
	}
	return less, allIDs
}

// withSQLiteImmediateTx runs fn inside an explicit `BEGIN IMMEDIATE` ... `COMMIT`
// transaction on a single-connection *sql.DB (as returned by OpenSQLiteReadWrite),
// rolling back cleanly on any error.
func withSQLiteImmediateTx(db *sql.DB, fn func(q SQLiteQuerier) error) error {
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := fn(db); err != nil {
		_, _ = db.Exec("ROLLBACK")
		return err
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		_, _ = db.Exec("ROLLBACK")
		return err
	}
	return nil
}

func filterSessionTaskLinksToExistingSessions(q SQLiteQuerier, jsonlBytes []byte) []byte {
	if len(bytes.TrimSpace(jsonlBytes)) == 0 || !SQLiteTableExists(q, "session") {
		return jsonlBytes
	}
	existing := make(map[string]bool)
	rows, err := q.Query("SELECT id FROM session")
	if err != nil {
		return jsonlBytes
	}
	for rows.Next() {
		var id sql.NullString
		if rows.Scan(&id) == nil && id.String != "" {
			existing[id.String] = true
		}
	}
	_ = rows.Close()

	var out bytes.Buffer
	for _, rawLine := range bytes.Split(jsonlBytes, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
			continue
		}
		cid := strVal(obj["child_session_id"])
		if cid != "" && !existing[cid] {
			continue
		}
		pid := strVal(obj["parent_session_id"])
		if pid != "" && !existing[pid] {
			continue
		}
		out.Write(trimmed)
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func isSQLiteConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "constraint") || strings.Contains(msg, "unique") || strings.Contains(msg, "foreign key")
}

// ---------------------------------------------------------------------------
// 5. ZCode Archiver
// ---------------------------------------------------------------------------

type zcodeSessionInfo struct {
	ID           string
	Directory    string
	Title        string
	TimeCreated  int64
	TimeUpdated  int64
	TaskType     string
	ParentID     string
	TimeArchived int64
	TimeDeleted  int64
}

type zcodePlanActiveCache struct {
	dbPath          string
	fdHolders       []OpenFDHolder
	presenceReasons map[string]string
	inputAdmitted   map[string]bool
	targetActive    map[string]bool
}

// ZCodeArchiver implements lossless archival, fork-safe owned tree discovery,
// cross-session artifact protection, safe purge + VACUUM INTO compaction,
// cache advisories, and FK-safe restore for ZCode.
type ZCodeArchiver struct {
	BaseArchiver
	cacheMu    sync.Mutex
	batchCache *zcodePlanActiveCache
}

// NewZCodeArchiver constructs a ZCode AgentArchiver bound to cfg.
func NewZCodeArchiver(cfg *config.Config) AgentArchiver {
	return &ZCodeArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *ZCodeArchiver) Agent() string { return "zcode" }

func (a *ZCodeArchiver) dbPath() string {
	if a.Cfg == nil {
		return ""
	}
	p := a.Cfg.ProviderPath("zcode")
	if p == "" || !isRegularFile(p) {
		return ""
	}
	return p
}

func (a *ZCodeArchiver) cacheDir() string {
	if a.Cfg == nil {
		return ""
	}
	return a.Cfg.CacheDir
}

func zcodeDirs(dbPath string) (zcodeRoot, cliDir, tasksDB string) {
	parent := filepath.Dir(dbPath)
	grand := filepath.Dir(parent)
	if filepath.Base(parent) == "db" && filepath.Base(grand) == "cli" {
		cliDir = grand
		zcodeRoot = filepath.Dir(cliDir)
	} else {
		zcodeRoot = parent
		candCLI := filepath.Join(zcodeRoot, "cli")
		if isExistingDir(candCLI) {
			cliDir = candCLI
		} else {
			cliDir = zcodeRoot
		}
	}
	for _, cand := range []string{
		filepath.Join(zcodeRoot, "v2", "tasks-index.sqlite"),
		filepath.Join(zcodeRoot, "tasks-index.sqlite"),
	} {
		if isRegularFile(cand) {
			tasksDB = cand
			break
		}
	}
	return zcodeRoot, cliDir, tasksDB
}

func (a *ZCodeArchiver) siblingPathsForSID(cliDir, sid string) []string {
	cands := []string{
		filepath.Join(cliDir, "artifacts", sid),
		filepath.Join(cliDir, "agents", sid),
		filepath.Join(cliDir, "exec", sid),
		filepath.Join(cliDir, "sessions", sid),
		filepath.Join(cliDir, "image-cache", sid),
		filepath.Join(cliDir, "debug", "model-io-"+sid+".jsonl"),
		filepath.Join(cliDir, "rollout", "model-io-"+sid+".jsonl"),
	}
	out := make([]string, 0, len(cands))
	for _, p := range cands {
		if pathExistsAny(p) {
			out = append(out, p)
		}
	}
	return out
}

func (a *ZCodeArchiver) tasksIndexArchivedSet(tasksDB string) map[string]bool {
	archived := make(map[string]bool)
	if tasksDB == "" || !isRegularFile(tasksDB) {
		return archived
	}
	db, err := OpenSQLiteReadonly(tasksDB, a.cacheDir())
	if err != nil {
		return archived
	}
	defer db.Close()
	if !SQLiteTableExists(db, "tasks") {
		return archived
	}
	cols := colSet(db, "tasks")
	if !cols["task_id"] || !cols["archived"] {
		return archived
	}
	rows, err := db.Query("SELECT task_id FROM tasks WHERE archived = 1")
	if err != nil {
		return archived
	}
	defer rows.Close()
	for rows.Next() {
		var tid sql.NullString
		if err := rows.Scan(&tid); err == nil && tid.String != "" {
			archived[tid.String] = true
		}
	}
	return archived
}

func (a *ZCodeArchiver) DiscoverTrees(opts ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return nil, nil
	}
	zcodeRoot, cliDir, tasksDB := zcodeDirs(dbPath)
	tiArchived := a.tasksIndexArchivedSet(tasksDB)

	db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
	if err != nil {
		return nil, err
	}
	defer db.Close()

	if !SQLiteTableExists(db, "session") {
		return nil, nil
	}
	cols := colSet(db, "session")
	candidateCols := []string{
		"id", "directory", "title", "time_created", "time_updated",
		"task_type", "parent_id", "time_archived", "time_deleted",
	}
	var wanted []string
	for _, c := range candidateCols {
		if cols[c] {
			wanted = append(wanted, c)
		}
	}
	if !cols["id"] {
		return nil, nil
	}

	rows, err := db.Query("SELECT " + strings.Join(wanted, ", ") + " FROM session")
	if err != nil {
		return nil, err
	}

	sessions := make(map[string]zcodeSessionInfo)
	vals := make([]any, len(wanted))
	ptrs := make([]any, len(wanted))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		for i := range vals {
			vals[i] = nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rowMap := make(map[string]any, len(wanted))
		for i, c := range wanted {
			if b, ok := vals[i].([]byte); ok {
				rowMap[c] = string(b)
			} else {
				rowMap[c] = vals[i]
			}
		}
		sid := strVal(rowMap["id"])
		if sid == "" {
			continue
		}
		tt := strVal(rowMap["task_type"])
		if tt == "" {
			tt = "interactive"
		}
		tc, _ := anyToInt64(rowMap["time_created"])
		tu, _ := anyToInt64(rowMap["time_updated"])
		ta, _ := anyToInt64(rowMap["time_archived"])
		td, _ := anyToInt64(rowMap["time_deleted"])
		sessions[sid] = zcodeSessionInfo{
			ID:           sid,
			Directory:    strVal(rowMap["directory"]),
			Title:        strVal(rowMap["title"]),
			TimeCreated:  tc,
			TimeUpdated:  tu,
			TaskType:     tt,
			ParentID:     strVal(rowMap["parent_id"]),
			TimeArchived: ta,
			TimeDeleted:  td,
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(sessions) == 0 {
		return nil, nil
	}

	// Read session_task_link if present (strictly excluding task_type == 'fork').
	taskLinks := make(map[string]map[string]bool)
	if SQLiteTableExists(db, "session_task_link") {
		lcols := colSet(db, "session_task_link")
		if lcols["parent_session_id"] && lcols["child_session_id"] {
			lRows, lErr := db.Query("SELECT parent_session_id, child_session_id FROM session_task_link")
			if lErr == nil {
				for lRows.Next() {
					var pID, cID sql.NullString
					if err := lRows.Scan(&pID, &cID); err != nil {
						continue
					}
					ps, cs := pID.String, cID.String
					if ps == "" || cs == "" {
						continue
					}
					if _, okP := sessions[ps]; !okP {
						continue
					}
					cInfo, okC := sessions[cs]
					if !okC || cInfo.TaskType == "fork" {
						continue
					}
					if taskLinks[ps] == nil {
						taskLinks[ps] = make(map[string]bool)
					}
					taskLinks[ps][cs] = true
				}
				_ = lRows.Close()
			}
		}
	}

	// Build owned parent -> children adjacency (STRICTLY EXCLUDING task_type='fork'!).
	childrenMap := make(map[string]map[string]bool, len(sessions))
	ownedChildSet := make(map[string]bool)

	for sid, info := range sessions {
		if info.TaskType == "fork" {
			// Forks are ALWAYS independent roots!
			continue
		}
		isOwnedType := ZCodeOwnedChildTaskTypes[info.TaskType] || strings.HasPrefix(sid, "sess_subagent")
		if info.ParentID != "" && isOwnedType {
			if _, ok := sessions[info.ParentID]; ok {
				if childrenMap[info.ParentID] == nil {
					childrenMap[info.ParentID] = make(map[string]bool)
				}
				childrenMap[info.ParentID][sid] = true
				ownedChildSet[sid] = true
			}
		}
	}
	for pID, cSet := range taskLinks {
		for cID := range cSet {
			if cID != pID && sessions[cID].TaskType != "fork" {
				if childrenMap[pID] == nil {
					childrenMap[pID] = make(map[string]bool)
				}
				childrenMap[pID][cID] = true
				ownedChildSet[cID] = true
			}
		}
	}

	// Resolve owned trees via deterministic BFS.
	allSIDs := make([]string, 0, len(sessions))
	for sid := range sessions {
		allSIDs = append(allSIDs, sid)
	}
	sort.Strings(allSIDs)

	type treePair struct {
		rootID  string
		treeIDs []string
	}
	var selectedTrees []treePair
	targetSIDs := make(map[string]bool)

	for _, rootID := range allSIDs {
		if ownedChildSet[rootID] {
			continue
		}
		var treeIDs []string
		queue := []string{rootID}
		seen := make(map[string]bool)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if seen[cur] {
				continue
			}
			seen[cur] = true
			treeIDs = append(treeIDs, cur)
			children := sortedMapKeys(childrenMap[cur])
			for _, ch := range children {
				if !seen[ch] {
					queue = append(queue, ch)
				}
			}
		}
		if sessionIDs != nil {
			matched := false
			if _, ok := sessionIDs[rootID]; ok {
				matched = true
			} else {
				for _, sid := range treeIDs {
					if _, ok := sessionIDs[sid]; ok {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}
		selectedTrees = append(selectedTrees, treePair{rootID: rootID, treeIDs: treeIDs})
		for _, sid := range treeIDs {
			targetSIDs[sid] = true
		}
	}

	if len(selectedTrees) == 0 {
		return nil, nil
	}

	// Compute per-session DB payload size estimate (scoped to targetSIDs when filtered).
	dbBytesBySID := make(map[string]int64)
	addBytesQuery := func(query string, args ...any) {
		r, qErr := db.Query(query, args...)
		if qErr != nil {
			return
		}
		defer r.Close()
		for r.Next() {
			var sid sql.NullString
			var sz sql.NullInt64
			if err := r.Scan(&sid, &sz); err == nil && sid.String != "" {
				dbBytesBySID[sid.String] += sz.Int64
			}
		}
	}

	hasMsg := SQLiteTableExists(db, "message")
	hasPart := SQLiteTableExists(db, "part")
	partHasSID := hasPart && colSet(db, "part")["session_id"]

	if sessionIDs != nil {
		targetList := sortedMapKeys(targetSIDs)
		for i := 0; i < len(targetList); i += 400 {
			end := i + 400
			if end > len(targetList) {
				end = len(targetList)
			}
			chunk := targetList[i:end]
			ph := sqlPlaceholders(len(chunk))
			args := stringArgs(chunk)
			if hasMsg {
				addBytesQuery(
					"SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM message WHERE session_id IN ("+ph+") GROUP BY session_id",
					args...,
				)
			}
			if hasPart {
				if partHasSID {
					addBytesQuery(
						"SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM part WHERE session_id IN ("+ph+") GROUP BY session_id",
						args...,
					)
				} else {
					addBytesQuery(
						"SELECT m.session_id, COALESCE(SUM(LENGTH(p.data)), 0) FROM part p JOIN message m ON p.message_id = m.id WHERE m.session_id IN ("+ph+") GROUP BY m.session_id",
						args...,
					)
				}
			}
		}
	} else {
		if hasMsg {
			addBytesQuery("SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM message GROUP BY session_id")
		}
		if hasPart {
			if partHasSID {
				addBytesQuery("SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM part GROUP BY session_id")
			} else {
				addBytesQuery("SELECT m.session_id, COALESCE(SUM(LENGTH(p.data)), 0) FROM part p JOIN message m ON p.message_id = m.id GROUP BY m.session_id")
			}
		}
	}

	dbFPs := dbFingerprintsNoShm(dbPath)
	items := make([]ArchivePlanItem, 0, len(selectedTrees))

	for _, tp := range selectedTrees {
		rinfo := sessions[tp.rootID]
		_, parentExists := sessions[rinfo.ParentID]
		orphanSub := (ZCodeOwnedChildTaskTypes[rinfo.TaskType] || strings.HasPrefix(tp.rootID, "sess_subagent")) &&
			rinfo.ParentID != "" && !parentExists
		nativeArch := rinfo.TimeArchived != 0 || tiArchived[tp.rootID]

		firstTS := rinfo.TimeCreated
		lastTS := rinfo.TimeUpdated
		if lastTS == 0 {
			lastTS = rinfo.TimeCreated
		}
		var estBytes int64
		fps := make(map[string]Fingerprint, len(dbFPs))
		for k, v := range dbFPs {
			fps[k] = v
		}
		treeMeta := make(map[string]zcodeSessionInfo, len(tp.treeIDs))
		for _, sid := range tp.treeIDs {
			sinfo := sessions[sid]
			treeMeta[sid] = sinfo
			if sinfo.TimeCreated != 0 && (firstTS == 0 || sinfo.TimeCreated < firstTS) {
				firstTS = sinfo.TimeCreated
			}
			if sinfo.TimeUpdated > lastTS {
				lastTS = sinfo.TimeUpdated
			}
			estBytes += dbBytesBySID[sid]
			for _, sp := range a.siblingPathsForSID(cliDir, sid) {
				estBytes += DirSizeBytes(sp)
				if isRegularFile(sp) {
					if fp, ok := PathFingerprint(sp); ok {
						fps[sp] = fp
					}
				}
			}
		}

		forkedFrom := ""
		if rinfo.TaskType == "fork" {
			forkedFrom = rinfo.ParentID
		}

		items = append(items, ArchivePlanItem{
			Agent:              a.Agent(),
			RootSessionID:      tp.rootID,
			SessionIDs:         tp.treeIDs,
			Title:              rinfo.Title,
			Cwd:                rinfo.Directory,
			FirstTS:            firstTS,
			LastTS:             lastTS,
			EstimatedBytes:     estBytes,
			NativeArchived:     nativeArch,
			OrphanSubagent:     orphanSub,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"db_path":        dbPath,
				"zcode_root":     zcodeRoot,
				"cli_dir":        cliDir,
				"tasks_db":       tasksDB,
				"root_task_type": rinfo.TaskType,
				"forked_from":    forkedFrom,
				"sessions_meta":  treeMeta,
			},
		})
	}
	return items, nil
}

func (a *ZCodeArchiver) BeginPlanBatch(opts ArchiveOptions) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return
	}
	cache := &zcodePlanActiveCache{
		dbPath:          dbPath,
		presenceReasons: make(map[string]string),
		inputAdmitted:   make(map[string]bool),
		targetActive:    make(map[string]bool),
	}
	if !opts.ForceOnlineSQLite {
		cache.fdHolders = CheckOpenFDsForPaths([]string{dbPath, dbPath + "-wal"})
	}
	db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
	if err == nil {
		if SQLiteTableExists(db, "session_runtime_presence") {
			pcols := colSet(db, "session_runtime_presence")
			if pcols["session_id"] {
				if pcols["pid"] {
					if rows, qErr := db.Query("SELECT session_id, pid FROM session_runtime_presence"); qErr == nil {
						for rows.Next() {
							var sid sql.NullString
							var pid sql.NullInt64
							if err := rows.Scan(&sid, &pid); err == nil && pid.Valid && PIDIsAlive(int(pid.Int64)) {
								cache.presenceReasons[sid.String] = fmt.Sprintf(
									"zcode session_runtime_presence live pid=%d (%s)", pid.Int64, sid.String,
								)
							}
						}
						_ = rows.Close()
					}
				} else {
					if rows, qErr := db.Query("SELECT session_id FROM session_runtime_presence"); qErr == nil {
						for rows.Next() {
							var sid sql.NullString
							if err := rows.Scan(&sid); err == nil && sid.String != "" {
								cache.presenceReasons[sid.String] = fmt.Sprintf(
									"zcode session_runtime_presence active (%s)", sid.String,
								)
							}
						}
						_ = rows.Close()
					}
				}
			}
		}
		if SQLiteTableExists(db, "session_input") {
			icols := colSet(db, "session_input")
			if icols["session_id"] && icols["status"] {
				if rows, qErr := db.Query("SELECT session_id FROM session_input WHERE status = 'admitted'"); qErr == nil {
					for rows.Next() {
						var sid sql.NullString
						if err := rows.Scan(&sid); err == nil && sid.String != "" {
							cache.inputAdmitted[sid.String] = true
						}
					}
					_ = rows.Close()
				}
			}
		}
		if SQLiteTableExists(db, "session_target") {
			tcols := colSet(db, "session_target")
			if tcols["session_id"] && tcols["status"] {
				if rows, qErr := db.Query("SELECT session_id FROM session_target WHERE status = 'active'"); qErr == nil {
					for rows.Next() {
						var sid sql.NullString
						if err := rows.Scan(&sid); err == nil && sid.String != "" {
							cache.targetActive[sid.String] = true
						}
					}
					_ = rows.Close()
				}
			}
		}
		_ = db.Close()
	}

	a.cacheMu.Lock()
	a.batchCache = cache
	a.cacheMu.Unlock()
}

func (a *ZCodeArchiver) EndPlanBatch() {
	a.cacheMu.Lock()
	a.batchCache = nil
	a.cacheMu.Unlock()
}

func (a *ZCodeArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	dbPath := a.dbPath()
	if dbPath == "" || item == nil || len(item.SessionIDs) == 0 {
		return ""
	}
	sids := item.SessionIDs

	a.cacheMu.Lock()
	batch := a.batchCache
	a.cacheMu.Unlock()

	if batch != nil && batch.dbPath == dbPath {
		if !opts.ForceOnlineSQLite && len(batch.fdHolders) > 0 {
			return fmt.Sprintf("zcode db.sqlite open by live process %v", batch.fdHolders)
		}
		for _, sid := range sids {
			if reason, ok := batch.presenceReasons[sid]; ok {
				return reason
			}
		}
		for _, sid := range sids {
			if batch.inputAdmitted[sid] {
				return fmt.Sprintf("zcode session_input status='admitted' (%s)", sid)
			}
		}
		for _, sid := range sids {
			if batch.targetActive[sid] {
				return fmt.Sprintf("zcode session_target status='active' (%s)", sid)
			}
		}
	} else {
		// 1. Open-FD check on db.sqlite (refuse while live writer holds it unless ForceOnlineSQLite).
		if !opts.ForceOnlineSQLite {
			holders := CheckOpenFDsForPaths([]string{dbPath, dbPath + "-wal"})
			if len(holders) > 0 {
				return fmt.Sprintf("zcode db.sqlite open by live process %v", holders)
			}
		}

		// 2. DB-level active guards: session_runtime_presence, session_input, session_target.
		db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
		if err == nil {
			defer db.Close()
			ph := sqlPlaceholders(len(sids))
			args := stringArgs(sids)

			if SQLiteTableExists(db, "session_runtime_presence") {
				pcols := colSet(db, "session_runtime_presence")
				if pcols["session_id"] {
					if pcols["pid"] {
						if rows, qErr := db.Query(
							"SELECT session_id, pid FROM session_runtime_presence WHERE session_id IN ("+ph+")",
							args...,
						); qErr == nil {
							for rows.Next() {
								var sid sql.NullString
								var pid sql.NullInt64
								if err := rows.Scan(&sid, &pid); err == nil && pid.Valid && PIDIsAlive(int(pid.Int64)) {
									_ = rows.Close()
									return fmt.Sprintf("zcode session_runtime_presence live pid=%d (%s)", pid.Int64, sid.String)
								}
							}
							_ = rows.Close()
						}
					} else {
						var sid sql.NullString
						if qErr := db.QueryRow(
							"SELECT session_id FROM session_runtime_presence WHERE session_id IN ("+ph+") LIMIT 1",
							args...,
						).Scan(&sid); qErr == nil && sid.String != "" {
							return fmt.Sprintf("zcode session_runtime_presence active (%s)", sid.String)
						}
					}
				}
			}

			if SQLiteTableExists(db, "session_input") {
				icols := colSet(db, "session_input")
				if icols["session_id"] && icols["status"] {
					var sid sql.NullString
					if qErr := db.QueryRow(
						"SELECT session_id FROM session_input WHERE session_id IN ("+ph+") AND status = 'admitted' LIMIT 1",
						args...,
					).Scan(&sid); qErr == nil && sid.String != "" {
						return fmt.Sprintf("zcode session_input status='admitted' (%s)", sid.String)
					}
				}
			}

			if SQLiteTableExists(db, "session_target") {
				tcols := colSet(db, "session_target")
				if tcols["session_id"] && tcols["status"] {
					var sid sql.NullString
					if qErr := db.QueryRow(
						"SELECT session_id FROM session_target WHERE session_id IN ("+ph+") AND status = 'active' LIMIT 1",
						args...,
					).Scan(&sid); qErr == nil && sid.String != "" {
						return fmt.Sprintf("zcode session_target status='active' (%s)", sid.String)
					}
				}
			}
		}
	}

	// 3. Timestamp / sibling file mtime grace window.
	grace := opts.EffectiveGraceSeconds()
	if IsRecentTSMs(item.LastTS, grace) {
		return fmt.Sprintf("zcode session updated within %ds grace window", grace)
	}
	cliDir := strVal(item.Meta["cli_dir"])
	if cliDir == "" {
		_, cliDir, _ = zcodeDirs(dbPath)
	}
	var sibs []string
	for _, sid := range sids {
		sibs = append(sibs, a.siblingPathsForSID(cliDir, sid)...)
	}
	if len(sibs) > 0 && IsRecentMTime(MaxMTimeNS(sibs), grace) {
		return fmt.Sprintf("zcode sibling files modified within %ds grace window", grace)
	}
	return ""
}

func (a *ZCodeArchiver) CollectTree(item *ArchivePlanItem, opts ArchiveOptions) (*CollectResult, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return nil, model.NewArchiveError("zcode db.sqlite not found")
	}
	_, cliDir, tasksDB := zcodeDirs(dbPath)
	sids := copyStrings(item.SessionIDs)
	sessionsMeta, _ := item.Meta["sessions_meta"].(map[string]zcodeSessionInfo)

	canonicalSessions := make([]archive.CanonicalSessionInput, 0, len(sids))
	rawEntries := make([]archive.RawEntry, 0)
	dumpedTables := make([]string, 0)
	dumpedTITables := make([]string, 0)

	db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// 1. Canonical sessions (root first, then owned descendants).
	for _, sid := range sids {
		sinfo := sessionsMeta[sid]
		ttype := sinfo.TaskType
		if ttype == "" {
			ttype = "interactive"
		}
		isSub := (sid != item.RootSessionID) || item.OrphanSubagent
		parentSID := ""
		if isSub {
			parentSID = sinfo.ParentID
		}
		smeta := model.SessionMeta{
			Agent:           a.Agent(),
			SessionID:       sid,
			Title:           sinfo.Title,
			Cwd:             sinfo.Directory,
			FilePath:        dbPath,
			FirstTS:         sinfo.TimeCreated,
			LastTS:          sinfo.TimeUpdated,
			Subagent:        isSub,
			ParentSessionID: parentSID,
			Sources:         []string{dbPath},
		}
		msgs, rrefs, extras, merr := loadSQLiteSessionMessages(db, a.Agent(), dbPath, smeta, "")
		if merr != nil {
			return nil, merr
		}
		forkedFrom := ""
		if ttype == "fork" {
			forkedFrom = sinfo.ParentID
		}
		subKind := ""
		if isSub {
			subKind = ttype
		}
		canonicalSessions = append(canonicalSessions, archive.CanonicalSessionInput{
			Meta:                smeta,
			Messages:            msgs,
			RawRefs:             rrefs,
			ExtraPerMsg:         extras,
			ForkedFromSessionID: forkedFrom,
			SubagentKind:        subKind,
		})
	}

	// 2. Schema DDL + ALL 14+ session-linked tables from db.sqlite.
	if ddl, derr := SQLiteDumpDDL(db, nil); derr == nil {
		rawEntries = append(rawEntries, archive.RawEntry{
			Relpath:  "db/ddl.json",
			Data:     ddl,
			Category: "transcript",
		})
	}

	ph := sqlPlaceholders(len(sids))
	sidArgs := stringArgs(sids)

	dumpTbl := func(table, whereSQL string, params ...any) {
		data, cnt, derr := SQLiteDumpTableJSONL(db, table, whereSQL, params...)
		if derr == nil && cnt > 0 {
			rawEntries = append(rawEntries, archive.RawEntry{
				Relpath:  "db/" + table + ".jsonl",
				Data:     data,
				Category: "transcript",
			})
			dumpedTables = append(dumpedTables, table)
		}
	}

	dumpTbl("session", "id IN ("+ph+")", sidArgs...)
	dumpTbl("message", "session_id IN ("+ph+")", sidArgs...)

	if SQLiteTableExists(db, "part") {
		pcols := colSet(db, "part")
		if pcols["session_id"] {
			dumpTbl("part", "session_id IN ("+ph+")", sidArgs...)
		} else {
			dumpTbl("part", "message_id IN (SELECT id FROM message WHERE session_id IN ("+ph+"))", sidArgs...)
		}
	}

	for _, tbl := range []string{
		"session_entry",
		"session_input",
		"session_target",
		"todo",
		"model_usage",
		"tool_usage",
		"turn_usage",
		"input_history",
		"session_runtime_presence",
	} {
		if SQLiteTableExists(db, tbl) && colSet(db, tbl)["session_id"] {
			dumpTbl(tbl, "session_id IN ("+ph+")", sidArgs...)
		}
	}

	if SQLiteTableExists(db, "session_task_link") {
		both := append(append([]any{}, sidArgs...), sidArgs...)
		dumpTbl("session_task_link", "child_session_id IN ("+ph+") OR parent_session_id IN ("+ph+")", both...)
	}

	// workflow_* tables.
	var wfRunIDs []string
	if SQLiteTableExists(db, "workflow_run") && colSet(db, "workflow_run")["parent_session_id"] {
		dumpTbl("workflow_run", "parent_session_id IN ("+ph+")", sidArgs...)
		if r, qErr := db.Query("SELECT id FROM workflow_run WHERE parent_session_id IN ("+ph+")", sidArgs...); qErr == nil {
			for r.Next() {
				var id sql.NullString
				if err := r.Scan(&id); err == nil && id.String != "" {
					wfRunIDs = append(wfRunIDs, id.String)
				}
			}
			_ = r.Close()
		}
	}
	if SQLiteTableExists(db, "workflow_activity") {
		if len(wfRunIDs) > 0 {
			wph := sqlPlaceholders(len(wfRunIDs))
			wArgs := append(stringArgs(wfRunIDs), sidArgs...)
			dumpTbl("workflow_activity", "run_id IN ("+wph+") OR child_session_id IN ("+ph+")", wArgs...)
		} else if colSet(db, "workflow_activity")["child_session_id"] {
			dumpTbl("workflow_activity", "child_session_id IN ("+ph+")", sidArgs...)
		}
	}
	if len(wfRunIDs) > 0 && SQLiteTableExists(db, "workflow_event") {
		wph := sqlPlaceholders(len(wfRunIDs))
		dumpTbl("workflow_event", "run_id IN ("+wph+")", stringArgs(wfRunIDs)...)
	}

	// dwf_* tables.
	var dwfRunIDs []string
	if SQLiteTableExists(db, "dwf_run") && colSet(db, "dwf_run")["parent_session_id"] {
		dumpTbl("dwf_run", "parent_session_id IN ("+ph+")", sidArgs...)
		if r, qErr := db.Query("SELECT id FROM dwf_run WHERE parent_session_id IN ("+ph+")", sidArgs...); qErr == nil {
			for r.Next() {
				var id sql.NullString
				if err := r.Scan(&id); err == nil && id.String != "" {
					dwfRunIDs = append(dwfRunIDs, id.String)
				}
			}
			_ = r.Close()
		}
	}
	if len(dwfRunIDs) > 0 {
		dph := sqlPlaceholders(len(dwfRunIDs))
		dArgs := stringArgs(dwfRunIDs)
		for _, dtbl := range []string{"dwf_actor", "dwf_node", "dwf_event"} {
			if SQLiteTableExists(db, dtbl) {
				dumpTbl(dtbl, "run_id IN ("+dph+")", dArgs...)
			}
		}
	}

	// 3. Dump matching tasks-index.sqlite rows if present.
	if tasksDB != "" && isRegularFile(tasksDB) {
		if tdb, terr := OpenSQLiteReadonly(tasksDB, a.cacheDir()); terr == nil {
			if tddl, derr := SQLiteDumpDDL(tdb, nil); derr == nil {
				rawEntries = append(rawEntries, archive.RawEntry{
					Relpath:  "tasks_index/ddl.json",
					Data:     tddl,
					Category: "transcript",
				})
			}
			for _, spec := range []struct{ tbl, col string }{
				{"tasks", "task_id"},
				{"task_group_members", "task_id"},
				{"task_group_admissions", "task_id"},
				{"session_creation_commands", "session_id"},
			} {
				if SQLiteTableExists(tdb, spec.tbl) && colSet(tdb, spec.tbl)[spec.col] {
					data, cnt, derr := SQLiteDumpTableJSONL(tdb, spec.tbl, spec.col+" IN ("+ph+")", sidArgs...)
					if derr == nil && cnt > 0 {
						rawEntries = append(rawEntries, archive.RawEntry{
							Relpath:  "tasks_index/" + spec.tbl + ".jsonl",
							Data:     data,
							Category: "transcript",
						})
						dumpedTITables = append(dumpedTITables, spec.tbl)
					}
				}
			}
			if SQLiteTableExists(tdb, "task_group_view_node_orders") {
				vcols := colSet(tdb, "task_group_view_node_orders")
				if vcols["node_type"] && vcols["node_key"] {
					clauses := make([]string, len(sids))
					params := make([]any, len(sids))
					for i, sid := range sids {
						clauses[i] = "node_key LIKE ?"
						params[i] = fmt.Sprintf(`%%"%s"]`, sid)
					}
					data, cnt, derr := SQLiteDumpTableJSONL(
						tdb,
						"task_group_view_node_orders",
						"node_type = 'task' AND ("+strings.Join(clauses, " OR ")+")",
						params...,
					)
					if derr == nil && cnt > 0 {
						rawEntries = append(rawEntries, archive.RawEntry{
							Relpath:  "tasks_index/task_group_view_node_orders.jsonl",
							Data:     data,
							Category: "transcript",
						})
						dumpedTITables = append(dumpedTITables, "task_group_view_node_orders")
					}
				}
			}
			_ = tdb.Close()
		}
	}

	// 4. Collect sibling dirs & model-io logs.
	seenRel := make(map[string]bool, len(rawEntries))
	for _, e := range rawEntries {
		seenRel[e.Relpath] = true
	}
	addEntry := func(entry *archive.RawEntry) {
		if entry == nil || seenRel[entry.Relpath] {
			return
		}
		seenRel[entry.Relpath] = true
		rawEntries = append(rawEntries, *entry)
	}

	for _, sid := range sids {
		for _, fc := range []struct{ folder, cat string }{
			{"artifacts", "sidecar"},
			{"agents", "sidecar"},
			{"exec", "sidecar"},
			{"sessions", "sidecar"},
			{"image-cache", "media"},
		} {
			sdir := filepath.Join(cliDir, fc.folder, sid)
			if st, serr := os.Lstat(sdir); serr == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
				for _, e := range CollectDirEntries(sdir, fmt.Sprintf("cli/%s/%s", fc.folder, sid), fc.cat, nil) {
					eCopy := e
					addEntry(&eCopy)
				}
			}
		}
		for _, logFolder := range []string{"debug", "rollout"} {
			lf := filepath.Join(cliDir, logFolder, "model-io-"+sid+".jsonl")
			if st, serr := os.Lstat(lf); serr == nil && st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 {
				addEntry(CollectFileEntry(lf, fmt.Sprintf("cli/%s/model-io-%s.jsonl", logFolder, sid), "sidecar", nil))
			}
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: []string{"cli/log/*", "cli/plugins/*", "server-*/*", "sandbox-*/*"},
		NativeArchived:    item.NativeArchived,
		OrphanSubagent:    item.OrphanSubagent,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":              a.Agent(),
			"root_session_id":    item.RootSessionID,
			"session_ids":        sids,
			"tables":             dumpedTables,
			"tasks_index_tables": dumpedTITables,
		},
	}, nil
}

func (a *ZCodeArchiver) scanCrossSessionArtifactRefs(db *sql.DB, purgedIDs map[string]bool) map[string]map[string]bool {
	retained := make(map[string]map[string]bool)
	if len(purgedIDs) == 0 {
		return retained
	}
	purgedList := sortedMapKeys(purgedIDs)
	ph := sqlPlaceholders(len(purgedList))
	pArgs := stringArgs(purgedList)

	scanText := func(val string) {
		if !strings.Contains(val, "zcode-artifact://") {
			return
		}
		for _, m := range zcodeArtifactURIRe.FindAllStringSubmatch(val, -1) {
			if len(m) < 3 {
				continue
			}
			refSID, refArt := m[1], m[2]
			if purgedIDs[refSID] {
				if retained[refSID] == nil {
					retained[refSID] = make(map[string]bool)
				}
				retained[refSID][refArt] = true
			}
		}
	}

	type scanSpec struct {
		table   string
		exclCol string
		cols    []string
	}
	specs := []scanSpec{
		{"part", "session_id", []string{"data"}},
		{"message", "session_id", []string{"data"}},
		{"session", "id", []string{"revert", "summary_diffs"}},
		{"session_input", "session_id", []string{"payload", "data", "content"}},
		{"session_entry", "session_id", []string{"data"}},
		{"input_history", "session_id", []string{"attachments", "content", "data"}},
		{"workflow_run", "parent_session_id", []string{"data", "input", "output", "context"}},
		{"workflow_activity", "child_session_id", []string{"data", "input", "output"}},
		{"workflow_event", "", []string{"data", "payload"}},
		{"dwf_run", "parent_session_id", []string{"data", "input", "output"}},
		{"dwf_actor", "", []string{"data"}},
		{"dwf_node", "", []string{"data"}},
		{"dwf_event", "", []string{"data", "payload"}},
	}

	for _, sp := range specs {
		if !SQLiteTableExists(db, sp.table) {
			continue
		}
		existing := colSet(db, sp.table)
		var textCols []string
		for _, c := range sp.cols {
			if existing[c] {
				textCols = append(textCols, c)
			}
		}
		if len(textCols) == 0 {
			continue
		}
		quoted := make([]string, len(textCols))
		for i, c := range textCols {
			quoted[i] = quoteSQLiteIdent(c)
		}
		colSQL := strings.Join(quoted, ", ")
		var query string
		var params []any
		if sp.table == "part" && !existing["session_id"] {
			query = fmt.Sprintf(
				"SELECT %s FROM part WHERE message_id NOT IN (SELECT id FROM message WHERE session_id IN (%s))",
				colSQL, ph,
			)
			params = pArgs
		} else if sp.exclCol != "" && existing[sp.exclCol] {
			query = fmt.Sprintf(
				"SELECT %s FROM %s WHERE %s IS NULL OR %s NOT IN (%s)",
				colSQL, quoteSQLiteIdent(sp.table), quoteSQLiteIdent(sp.exclCol), quoteSQLiteIdent(sp.exclCol), ph,
			)
			params = pArgs
		} else {
			query = fmt.Sprintf("SELECT %s FROM %s", colSQL, quoteSQLiteIdent(sp.table))
		}

		rows, err := db.Query(query, params...)
		if err != nil {
			continue
		}
		vals := make([]any, len(textCols))
		ptrs := make([]any, len(textCols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			for i := range vals {
				vals[i] = nil
			}
			if err := rows.Scan(ptrs...); err != nil {
				continue
			}
			for _, cell := range vals {
				switch v := cell.(type) {
				case string:
					scanText(v)
				case []byte:
					scanText(string(v))
				}
			}
		}
		_ = rows.Close()
	}

	return retained
}

func (a *ZCodeArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: []PurgeSkipItem{}}, nil
	}
	_, cliDir, tasksDB := zcodeDirs(dbPath)

	// Open-FD guard before mutating SQLite.
	if !opts.ForceOnlineSQLite {
		checkPaths := []string{dbPath, dbPath + "-wal"}
		if tasksDB != "" {
			checkPaths = append(checkPaths, tasksDB, tasksDB+"-wal")
		}
		if holders := CheckOpenFDsForPaths(checkPaths); len(holders) > 0 {
			return nil, model.NewArchiveActiveSessionError(
				fmt.Sprintf("refusing zcode purge: live process holds SQLite DB open (%v)", holders),
			)
		}
	}

	eligible := make([]ArchivePlanItem, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	for i := range items {
		it := items[i]
		if reason := a.CheckActive(&it, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				Agent:         a.Agent(),
				RootSessionID: it.RootSessionID,
				Reason:        reason,
			})
		} else {
			eligible = append(eligible, it)
		}
	}
	if len(eligible) == 0 {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: skipped}, nil
	}

	allPurgedSet := make(map[string]bool)
	for _, it := range eligible {
		for _, sid := range it.SessionIDs {
			allPurgedSet[sid] = true
		}
	}
	allPurgedSIDs := sortedMapKeys(allPurgedSet)

	// 1. Cross-session zcode-artifact:// scan + batch DELETE in db.sqlite (NO tombstones!).
	db, err := OpenSQLiteReadWrite(dbPath, 10000)
	if err != nil {
		return nil, err
	}
	var retainedArtifacts map[string]map[string]bool
	dbErr := func() error {
		defer db.Close()
		if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
			return err
		}
		retainedArtifacts = a.scanCrossSessionArtifactRefs(db, allPurgedSet)

		msgHasFK := tableHasFKTo(db, "message", "session")
		partHasFK := tableHasFKTo(db, "part", "message")
		wfActFK := tableHasFKTo(db, "workflow_activity", "workflow_run")
		wfEvFK := tableHasFKTo(db, "workflow_event", "workflow_run")
		dwfActFK := tableHasFKTo(db, "dwf_actor", "dwf_run")

		for i := 0; i < len(allPurgedSIDs); i += 400 {
			end := i + 400
			if end > len(allPurgedSIDs) {
				end = len(allPurgedSIDs)
			}
			chunk := allPurgedSIDs[i:end]
			ph := sqlPlaceholders(len(chunk))
			cArgs := stringArgs(chunk)

			if err := withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
				if SQLiteTableExists(q, "input_history") {
					if _, err := q.Exec("DELETE FROM input_history WHERE session_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				if SQLiteTableExists(q, "dwf_run") {
					if !dwfActFK {
						var rids []string
						if r, qErr := q.Query("SELECT id FROM dwf_run WHERE parent_session_id IN ("+ph+")", cArgs...); qErr == nil {
							for r.Next() {
								var id sql.NullString
								if err := r.Scan(&id); err == nil && id.String != "" {
									rids = append(rids, id.String)
								}
							}
							_ = r.Close()
						}
						if len(rids) > 0 {
							rph := sqlPlaceholders(len(rids))
							rArgs := stringArgs(rids)
							for _, dt := range []string{"dwf_event", "dwf_node", "dwf_actor"} {
								if SQLiteTableExists(q, dt) {
									if _, err := q.Exec("DELETE FROM "+quoteSQLiteIdent(dt)+" WHERE run_id IN ("+rph+")", rArgs...); err != nil {
										return err
									}
								}
							}
						}
					}
					if _, err := q.Exec("DELETE FROM dwf_run WHERE parent_session_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				if SQLiteTableExists(q, "workflow_run") {
					if !(wfActFK && wfEvFK) {
						var wids []string
						if r, qErr := q.Query("SELECT id FROM workflow_run WHERE parent_session_id IN ("+ph+")", cArgs...); qErr == nil {
							for r.Next() {
								var id sql.NullString
								if err := r.Scan(&id); err == nil && id.String != "" {
									wids = append(wids, id.String)
								}
							}
							_ = r.Close()
						}
						if len(wids) > 0 {
							wph := sqlPlaceholders(len(wids))
							wArgs := stringArgs(wids)
							for _, wt := range []string{"workflow_event", "workflow_activity"} {
								if SQLiteTableExists(q, wt) {
									if _, err := q.Exec("DELETE FROM "+quoteSQLiteIdent(wt)+" WHERE run_id IN ("+wph+")", wArgs...); err != nil {
										return err
									}
								}
							}
						}
					}
					if _, err := q.Exec("DELETE FROM workflow_run WHERE parent_session_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				if SQLiteTableExists(q, "session_runtime_presence") {
					if _, err := q.Exec("DELETE FROM session_runtime_presence WHERE session_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				if SQLiteTableExists(q, "session_task_link") {
					both := append(append([]any{}, cArgs...), cArgs...)
					if _, err := q.Exec("DELETE FROM session_task_link WHERE child_session_id IN ("+ph+") OR parent_session_id IN ("+ph+")", both...); err != nil {
						return err
					}
				}
				// Explicit child cleanup ONLY when schema lacks ON DELETE CASCADE.
				if !partHasFK && SQLiteTableExists(q, "part") {
					if colSet(q, "part")["session_id"] {
						if _, err := q.Exec("DELETE FROM part WHERE session_id IN ("+ph+")", cArgs...); err != nil {
							return err
						}
					} else {
						if _, err := q.Exec("DELETE FROM part WHERE message_id IN (SELECT id FROM message WHERE session_id IN ("+ph+"))", cArgs...); err != nil {
							return err
						}
					}
				}
				if !msgHasFK && SQLiteTableExists(q, "message") {
					if _, err := q.Exec("DELETE FROM message WHERE session_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				// Cascade-deleting parent session rows (NEVER writing session_purge 'deleted' tombstones!).
				if _, err := q.Exec("DELETE FROM session WHERE id IN ("+ph+")", cArgs...); err != nil {
					return err
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}()
	if dbErr != nil {
		return nil, dbErr
	}

	// 2. Clean tasks-index.sqlite (NEVER writing task_purge 'deleted' tombstones!).
	tiModified := false
	if tasksDB != "" && isRegularFile(tasksDB) {
		tdb, terr := OpenSQLiteReadWrite(tasksDB, 10000)
		if terr != nil {
			return nil, terr
		}
		tiErr := func() error {
			defer tdb.Close()
			if _, err := tdb.Exec("PRAGMA foreign_keys = ON"); err != nil {
				return err
			}
			for i := 0; i < len(allPurgedSIDs); i += 400 {
				end := i + 400
				if end > len(allPurgedSIDs) {
					end = len(allPurgedSIDs)
				}
				chunk := allPurgedSIDs[i:end]
				ph := sqlPlaceholders(len(chunk))
				cArgs := stringArgs(chunk)

				if err := withSQLiteImmediateTx(tdb, func(q SQLiteQuerier) error {
					for _, spec := range []struct{ tbl, col string }{
						{"task_group_members", "task_id"},
						{"task_group_admissions", "task_id"},
						{"session_creation_commands", "session_id"},
					} {
						if SQLiteTableExists(q, spec.tbl) && colSet(q, spec.tbl)[spec.col] {
							if _, err := q.Exec(
								fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)", quoteSQLiteIdent(spec.tbl), quoteSQLiteIdent(spec.col), ph),
								cArgs...,
							); err != nil {
								return err
							}
						}
					}
					if SQLiteTableExists(q, "task_group_view_node_orders") {
						vcols := colSet(q, "task_group_view_node_orders")
						if vcols["node_type"] && vcols["node_key"] {
							for _, sid := range chunk {
								if _, err := q.Exec(
									"DELETE FROM task_group_view_node_orders WHERE node_type = 'task' AND node_key LIKE ?",
									fmt.Sprintf(`%%"%s"]`, sid),
								); err != nil {
									return err
								}
							}
						}
					}
					if SQLiteTableExists(q, "automations") && colSet(q, "automations")["target_task_id"] {
						if _, err := q.Exec("UPDATE automations SET target_task_id = NULL WHERE target_task_id IN ("+ph+")", cArgs...); err != nil {
							return err
						}
					}
					if SQLiteTableExists(q, "off_peak_tasks") && colSet(q, "off_peak_tasks")["session_id"] {
						if _, err := q.Exec("UPDATE off_peak_tasks SET session_id = NULL WHERE session_id IN ("+ph+")", cArgs...); err != nil {
							return err
						}
					}
					if SQLiteTableExists(q, "tasks") && colSet(q, "tasks")["task_id"] {
						if _, err := q.Exec("DELETE FROM tasks WHERE task_id IN ("+ph+")", cArgs...); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					return err
				}
				tiModified = true
			}
			return nil
		}()
		if tiErr != nil {
			return nil, tiErr
		}
	}

	// 3. Remove unreferenced sibling dirs (protecting cross-session retained artifacts!).
	retainedList := make([]string, 0)
	for _, sid := range allPurgedSIDs {
		artDir := filepath.Join(cliDir, "artifacts", sid)
		if isExistingDir(artDir) {
			keepSet := retainedArtifacts[sid]
			if len(keepSet) == 0 {
				_ = SafeRmtree(artDir)
			} else {
				var files []string
				var dirs []string
				_ = filepath.WalkDir(artDir, func(p string, d fs.DirEntry, walkErr error) error {
					if walkErr != nil || p == artDir {
						return nil
					}
					if d.Type()&os.ModeSymlink != 0 {
						files = append(files, p)
						return nil
					}
					if d.IsDir() {
						dirs = append(dirs, p)
					} else {
						files = append(files, p)
					}
					return nil
				})
				sort.Strings(files)
				for _, f := range files {
					rel, rerr := filepath.Rel(artDir, f)
					if rerr != nil {
						continue
					}
					relSlash := filepath.ToSlash(rel)
					baseName := filepath.Base(f)
					keep := keepSet[relSlash] || keepSet[baseName]
					if !keep {
						for k := range keepSet {
							if strings.HasPrefix(relSlash, strings.TrimRight(k, "/")+"/") {
								keep = true
								break
							}
						}
					}
					if keep {
						retainedList = append(retainedList, fmt.Sprintf("zcode-artifact://%s/%s", sid, relSlash))
					} else {
						SafeUnlink(f)
					}
				}
				// Prune any now-empty directories bottom-up.
				sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
				for _, d := range dirs {
					_ = os.Remove(d)
				}
			}
		}

		for _, folder := range []string{"agents", "exec", "sessions", "image-cache"} {
			sdir := filepath.Join(cliDir, folder, sid)
			if pathExistsAny(sdir) {
				_ = SafeRmtree(sdir)
			}
		}
		for _, logFolder := range []string{"debug", "rollout"} {
			lf := filepath.Join(cliDir, logFolder, "model-io-"+sid+".jsonl")
			SafeUnlink(lf)
		}
	}

	// 4. Single batch VACUUM INTO compaction -> verify -> atomic swap -> WAL!
	dbCompact, err := SQLiteCompactInto(dbPath, &SQLiteCompactOptions{
		ReenableWAL:  BoolPtr(true),
		CheckOpenFDs: BoolPtr(true),
		ForceOnline:  opts.ForceOnlineSQLite,
	})
	if err != nil {
		return nil, err
	}
	var tiCompact *SQLiteCompactResult
	if tiModified && tasksDB != "" && isRegularFile(tasksDB) {
		tiCompact, err = SQLiteCompactInto(tasksDB, &SQLiteCompactOptions{
			ReenableWAL:  BoolPtr(true),
			CheckOpenFDs: BoolPtr(true),
			ForceOnline:  opts.ForceOnlineSQLite,
		})
		if err != nil {
			return nil, err
		}
	}

	purgedRoots := make([]string, len(eligible))
	for i, it := range eligible {
		purgedRoots[i] = it.RootSessionID
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedRoots,
		Skipped:       skipped,
		RemovedCount:  len(allPurgedSIDs),
		Extra: map[string]any{
			"purged_session_ids":     allPurgedSIDs,
			"retained_artifacts":     retainedList,
			"db_compaction":          dbCompact,
			"tasks_index_compaction": tiCompact,
		},
	}, nil
}

func (a *ZCodeArchiver) ScanCaches() ([]CacheAdvisory, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return nil, nil
	}
	zcodeRoot, _, _ := zcodeDirs(dbPath)
	v2Dir := filepath.Join(zcodeRoot, "v2")
	if !isExistingDir(v2Dir) {
		return nil, nil
	}
	matches, err := filepath.Glob(filepath.Join(v2Dir, "repo-snapshot-quarantine*"))
	if err != nil {
		return nil, nil
	}
	sort.Strings(matches)
	var advisories []CacheAdvisory
	for _, entry := range matches {
		sz := DirSizeBytes(entry)
		if sz > 0 {
			name := filepath.Base(entry)
			advisories = append(advisories, CacheAdvisory{
				ID:              "zcode/v2/" + name,
				Agent:           a.Agent(),
				Path:            entry,
				Bytes:           sz,
				Description:     fmt.Sprintf("ZCode legacy encrypted repo snapshot quarantine (%s)", name),
				SafeWhenOffline: true,
			})
		}
	}
	return advisories, nil
}

func (a *ZCodeArchiver) CheckCacheSafe(advisory CacheAdvisory) string {
	dbPath := a.dbPath()
	if dbPath == "" || !advisory.SafeWhenOffline {
		return ""
	}
	if holders := CheckOpenFDsForPaths([]string{dbPath, dbPath + "-wal"}); len(holders) > 0 {
		return fmt.Sprintf("zcode db.sqlite open by live process %v", holders)
	}
	return ""
}

func (a *ZCodeArchiver) RestoreBundle(
	manifest *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	var targetDB string
	if opts.TargetRoot != "" {
		ext := strings.ToLower(filepath.Ext(opts.TargetRoot))
		if ext == ".sqlite" || ext == ".db" {
			targetDB = opts.TargetRoot
		} else {
			targetDB = filepath.Join(opts.TargetRoot, "cli", "db", "db.sqlite")
		}
	} else if a.Cfg != nil {
		targetDB = a.Cfg.ProviderPath("zcode")
	}
	if targetDB == "" {
		return nil, model.NewArchiveError("no target db path for zcode restore")
	}

	zcodeRoot, cliDir, tasksDB := zcodeDirs(targetDB)
	if err := os.MkdirAll(filepath.Dir(targetDB), 0o755); err != nil {
		return nil, err
	}
	restoredTables := make(map[string]int)

	db, err := OpenSQLiteReadWrite(targetDB, 10000)
	if err != nil {
		return nil, err
	}
	dbRestoreErr := func() error {
		defer db.Close()
		if ddlFile := FindExtractedFile(rawDir, "db/ddl.json"); ddlFile != "" {
			if ddlBytes, rerr := os.ReadFile(ddlFile); rerr == nil {
				_ = SQLiteApplyDDL(db, ddlBytes)
			}
		}
		if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
			return err
		}
		return withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
			// Topological insert of session rows (parents before children!).
			if sessFile := FindExtractedFile(rawDir, "db/session.jsonl"); sessFile != "" {
				sessBytes, rerr := os.ReadFile(sessFile)
				if rerr != nil {
					return rerr
				}
				sortLess, sids := buildTopologicalSessionSortLess(sessBytes)
				if opts.Force && SQLiteTableExists(q, "session_purge") && len(sids) > 0 {
					ph := sqlPlaceholders(len(sids))
					if _, err := q.Exec("DELETE FROM session_purge WHERE session_id IN ("+ph+")", stringArgs(sids)...); err != nil {
						return err
					}
				}
				cnt, ierr := SQLiteInsertJSONLRows(q, "session", sessBytes, &SQLiteInsertOptions{
					Force:    opts.Force,
					SortLess: sortLess,
				})
				if ierr != nil {
					return ierr
				}
				restoredTables["session"] = cnt
			}

			// Insert remaining tables in strict FK order.
			tableOrder := []string{
				"message",
				"part",
				"session_entry",
				"session_input",
				"session_target",
				"todo",
				"model_usage",
				"tool_usage",
				"turn_usage",
				"input_history",
				"workflow_run",
				"workflow_activity",
				"workflow_event",
				"dwf_run",
				"dwf_actor",
				"dwf_node",
				"dwf_event",
				"session_task_link",
			}
			for _, tbl := range tableOrder {
				tf := FindExtractedFile(rawDir, "db/"+tbl+".jsonl")
				if tf == "" {
					continue
				}
				tBytes, rerr := os.ReadFile(tf)
				if rerr != nil {
					return rerr
				}
				if tbl == "session_task_link" {
					tBytes = filterSessionTaskLinksToExistingSessions(q, tBytes)
				}
				cnt, ierr := SQLiteInsertJSONLRows(q, tbl, tBytes, &SQLiteInsertOptions{Force: opts.Force})
				if ierr != nil {
					return ierr
				}
				if cnt > 0 {
					restoredTables[tbl] = cnt
				}
			}
			return nil
		})
	}()
	if dbRestoreErr != nil {
		if isSQLiteConstraintErr(dbRestoreErr) {
			return nil, model.NewArchiveError(fmt.Sprintf("zcode restore conflict (use force=true): %v", dbRestoreErr), dbRestoreErr)
		}
		return nil, dbRestoreErr
	}

	// Restore tasks-index.sqlite if dumped.
	tiDDL := FindExtractedFile(rawDir, "tasks_index/ddl.json")
	tiTasks := FindExtractedFile(rawDir, "tasks_index/tasks.jsonl")
	if tiTasks != "" {
		if tasksDB == "" {
			tasksDB = filepath.Join(zcodeRoot, "v2", "tasks-index.sqlite")
		}
		if err := os.MkdirAll(filepath.Dir(tasksDB), 0o755); err != nil {
			return nil, err
		}
		tdb, terr := OpenSQLiteReadWrite(tasksDB, 10000)
		if terr != nil {
			return nil, terr
		}
		tiErr := func() error {
			defer tdb.Close()
			if tiDDL != "" {
				if ddlBytes, rerr := os.ReadFile(tiDDL); rerr == nil {
					_ = SQLiteApplyDDL(tdb, ddlBytes)
				}
			}
			_, _ = tdb.Exec("PRAGMA foreign_keys = ON")
			return withSQLiteImmediateTx(tdb, func(q SQLiteQuerier) error {
				for _, tbl := range []string{
					"tasks",
					"task_group_members",
					"task_group_admissions",
					"session_creation_commands",
					"task_group_view_node_orders",
				} {
					tf := FindExtractedFile(rawDir, "tasks_index/"+tbl+".jsonl")
					if tf == "" {
						continue
					}
					tBytes, rerr := os.ReadFile(tf)
					if rerr != nil {
						return rerr
					}
					if _, ierr := SQLiteInsertJSONLRows(q, tbl, tBytes, &SQLiteInsertOptions{Force: opts.Force}); ierr != nil {
						return ierr
					}
				}
				return nil
			})
		}()
		if tiErr != nil {
			if isSQLiteConstraintErr(tiErr) {
				return nil, model.NewArchiveError(fmt.Sprintf("zcode tasks-index restore conflict (use force=true): %v", tiErr), tiErr)
			}
			return nil, tiErr
		}
	}

	// Unpack sibling dirs under cli/.
	restoredFiles := make([]string, 0)
	for _, ef := range IterExtractedFiles(rawDir, "cli") {
		subRel := strings.TrimPrefix(ef.Relpath, "cli/")
		dst := filepath.Join(cliDir, filepath.FromSlash(subRel))
		if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
			return nil, err
		}
		restoredFiles = append(restoredFiles, dst)
	}

	restoredPaths := make([]string, 0, 2+len(restoredFiles))
	restoredPaths = append(restoredPaths, targetDB)
	if tiTasks != "" && tasksDB != "" {
		restoredPaths = append(restoredPaths, tasksDB)
	}
	restoredPaths = append(restoredPaths, restoredFiles...)

	return &RestoreBundleResult{
		RestoredPaths: restoredPaths,
		TargetRoot:    targetDB,
		Extra: map[string]any{
			"target_db":       targetDB,
			"restored_tables": restoredTables,
			"restored_files":  restoredFiles,
		},
	}, nil
}

// ---------------------------------------------------------------------------
// 6. OpenCode Archiver
// ---------------------------------------------------------------------------

type opencodeSessionInfo struct {
	ID           string
	ParentID     string
	ProjectID    string
	Slug         string
	Directory    string
	Title        string
	TimeCreated  int64
	TimeUpdated  int64
	TimeArchived int64
}

// OpenCodeArchiver implements lossless archival, spilled tool-output hydration,
// optional event/event_sequence archival, safe purge + VACUUM INTO compaction,
// shared snapshot/auth.json protection, and FK-safe restore for OpenCode.
type OpenCodeArchiver struct {
	BaseArchiver
}

// NewOpenCodeArchiver constructs an OpenCode AgentArchiver bound to cfg.
func NewOpenCodeArchiver(cfg *config.Config) AgentArchiver {
	return &OpenCodeArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *OpenCodeArchiver) Agent() string { return "opencode" }

func (a *OpenCodeArchiver) dbPath() string {
	if a.Cfg == nil {
		return ""
	}
	p := a.Cfg.ProviderPath("opencode")
	if p == "" || !isRegularFile(p) {
		return ""
	}
	return p
}

func (a *OpenCodeArchiver) cacheDir() string {
	if a.Cfg == nil {
		return ""
	}
	return a.Cfg.CacheDir
}

func (a *OpenCodeArchiver) referencedToolOutputs(q SQLiteQuerier, sessionIDs []string, toolOutDir string) []string {
	if len(sessionIDs) == 0 || !isExistingDir(toolOutDir) || !SQLiteTableExists(q, "part") {
		return nil
	}
	ph := sqlPlaceholders(len(sessionIDs))
	args := stringArgs(sessionIDs)
	pcols := colSet(q, "part")
	var query string
	if pcols["session_id"] {
		query = "SELECT data FROM part WHERE session_id IN (" + ph + ")"
	} else {
		query = "SELECT p.data FROM part p JOIN message m ON p.message_id = m.id WHERE m.session_id IN (" + ph + ")"
	}
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()

	names := make(map[string]bool)
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		if raw.Valid && strings.Contains(raw.String, "tool-output/") {
			for _, m := range opencodeToolOutRe.FindAllStringSubmatch(raw.String, -1) {
				if len(m) >= 2 && isRegularFile(filepath.Join(toolOutDir, m[1])) {
					names[m[1]] = true
				}
			}
		}
	}
	return sortedMapKeys(names)
}

func (a *OpenCodeArchiver) matchingPlans(dataDir string, sessionsMeta map[string]opencodeSessionInfo) []string {
	plansDir := filepath.Join(dataDir, "plans")
	if !isExistingDir(plansDir) {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	// Iterate deterministically over sorted session IDs.
	sids := make([]string, 0, len(sessionsMeta))
	for sid := range sessionsMeta {
		sids = append(sids, sid)
	}
	sort.Strings(sids)
	for _, sid := range sids {
		sinfo := sessionsMeta[sid]
		if sinfo.Slug != "" && sinfo.TimeCreated != 0 {
			cand := filepath.Join(plansDir, fmt.Sprintf("%d-%s.md", sinfo.TimeCreated, sinfo.Slug))
			if isRegularFile(cand) && !seen[cand] {
				seen[cand] = true
				out = append(out, cand)
			}
		}
	}
	return out
}

func (a *OpenCodeArchiver) DiscoverTrees(opts ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return nil, nil
	}
	dataDir := filepath.Dir(dbPath)
	toolOutDir := filepath.Join(dataDir, "tool-output")

	db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
	if err != nil {
		return nil, err
	}
	defer db.Close()

	if !SQLiteTableExists(db, "session") {
		return nil, nil
	}
	cols := colSet(db, "session")
	if !cols["id"] {
		return nil, nil
	}
	candidateCols := []string{
		"id", "parent_id", "project_id", "slug", "directory",
		"title", "time_created", "time_updated", "time_archived",
	}
	var wanted []string
	for _, c := range candidateCols {
		if cols[c] {
			wanted = append(wanted, c)
		}
	}

	rows, err := db.Query("SELECT " + strings.Join(wanted, ", ") + " FROM session")
	if err != nil {
		return nil, err
	}
	sessions := make(map[string]opencodeSessionInfo)
	vals := make([]any, len(wanted))
	ptrs := make([]any, len(wanted))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		for i := range vals {
			vals[i] = nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rowMap := make(map[string]any, len(wanted))
		for i, c := range wanted {
			if b, ok := vals[i].([]byte); ok {
				rowMap[c] = string(b)
			} else {
				rowMap[c] = vals[i]
			}
		}
		sid := strVal(rowMap["id"])
		if sid == "" {
			continue
		}
		tc, _ := anyToInt64(rowMap["time_created"])
		tu, _ := anyToInt64(rowMap["time_updated"])
		ta, _ := anyToInt64(rowMap["time_archived"])
		sessions[sid] = opencodeSessionInfo{
			ID:           sid,
			ParentID:     strVal(rowMap["parent_id"]),
			ProjectID:    strVal(rowMap["project_id"]),
			Slug:         strVal(rowMap["slug"]),
			Directory:    strVal(rowMap["directory"]),
			Title:        strVal(rowMap["title"]),
			TimeCreated:  tc,
			TimeUpdated:  tu,
			TimeArchived: ta,
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(sessions) == 0 {
		return nil, nil
	}

	// Recursive parent_id adjacency.
	childrenMap := make(map[string]map[string]bool, len(sessions))
	childSet := make(map[string]bool)
	for sid, info := range sessions {
		if info.ParentID != "" && info.ParentID != sid {
			if _, ok := sessions[info.ParentID]; ok {
				if childrenMap[info.ParentID] == nil {
					childrenMap[info.ParentID] = make(map[string]bool)
				}
				childrenMap[info.ParentID][sid] = true
				childSet[sid] = true
			}
		}
	}

	// Estimate DB bytes per session.
	dbBytes := make(map[string]int64)
	addBytes := func(query string) {
		r, qErr := db.Query(query)
		if qErr != nil {
			return
		}
		defer r.Close()
		for r.Next() {
			var sid sql.NullString
			var sz sql.NullInt64
			if err := r.Scan(&sid, &sz); err == nil && sid.String != "" {
				dbBytes[sid.String] += sz.Int64
			}
		}
	}
	if SQLiteTableExists(db, "message") {
		addBytes("SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM message GROUP BY session_id")
	}
	if SQLiteTableExists(db, "part") {
		if colSet(db, "part")["session_id"] {
			addBytes("SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM part GROUP BY session_id")
		} else {
			addBytes("SELECT m.session_id, COALESCE(SUM(LENGTH(p.data)), 0) FROM part p JOIN message m ON p.message_id = m.id GROUP BY m.session_id")
		}
	}
	if opts.IncludeOpenCodeEvents && SQLiteTableExists(db, "event") {
		ecols := colSet(db, "event")
		if ecols["aggregate_id"] && ecols["data"] {
			addBytes("SELECT aggregate_id, COALESCE(SUM(LENGTH(data)), 0) FROM event GROUP BY aggregate_id")
		}
	}

	dbFPs := dbFingerprintsNoShm(dbPath)
	allSIDs := make([]string, 0, len(sessions))
	for sid := range sessions {
		allSIDs = append(allSIDs, sid)
	}
	sort.Strings(allSIDs)

	items := make([]ArchivePlanItem, 0)
	for _, rootID := range allSIDs {
		if childSet[rootID] {
			continue
		}
		var treeIDs []string
		queue := []string{rootID}
		seen := make(map[string]bool)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if seen[cur] {
				continue
			}
			seen[cur] = true
			treeIDs = append(treeIDs, cur)
			for _, ch := range sortedMapKeys(childrenMap[cur]) {
				if !seen[ch] {
					queue = append(queue, ch)
				}
			}
		}
		if sessionIDs != nil {
			matched := false
			if _, ok := sessionIDs[rootID]; ok {
				matched = true
			} else {
				for _, sid := range treeIDs {
					if _, ok := sessionIDs[sid]; ok {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}

		rinfo := sessions[rootID]
		_, parentExists := sessions[rinfo.ParentID]
		orphanSub := rinfo.ParentID != "" && !parentExists
		firstTS := rinfo.TimeCreated
		lastTS := rinfo.TimeUpdated
		if lastTS == 0 {
			lastTS = rinfo.TimeCreated
		}
		var est int64
		treeMeta := make(map[string]opencodeSessionInfo, len(treeIDs))
		for _, sid := range treeIDs {
			si := sessions[sid]
			treeMeta[sid] = si
			if si.TimeCreated != 0 && (firstTS == 0 || si.TimeCreated < firstTS) {
				firstTS = si.TimeCreated
			}
			if si.TimeUpdated > lastTS {
				lastTS = si.TimeUpdated
			}
			est += dbBytes[sid]
		}

		refTools := a.referencedToolOutputs(db, treeIDs, toolOutDir)
		fps := make(map[string]Fingerprint, len(dbFPs)+len(refTools))
		for k, v := range dbFPs {
			fps[k] = v
		}
		for _, tn := range refTools {
			tp := filepath.Join(toolOutDir, tn)
			est += DirSizeBytes(tp)
			if fp, ok := PathFingerprint(tp); ok {
				fps[tp] = fp
			}
		}
		plans := a.matchingPlans(dataDir, treeMeta)
		for _, pl := range plans {
			est += DirSizeBytes(pl)
			if fp, ok := PathFingerprint(pl); ok {
				fps[pl] = fp
			}
		}

		items = append(items, ArchivePlanItem{
			Agent:              a.Agent(),
			RootSessionID:      rootID,
			SessionIDs:         treeIDs,
			Title:              rinfo.Title,
			Cwd:                rinfo.Directory,
			FirstTS:            firstTS,
			LastTS:             lastTS,
			EstimatedBytes:     est,
			NativeArchived:     rinfo.TimeArchived != 0,
			OrphanSubagent:     orphanSub,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"db_path":       dbPath,
				"data_dir":      dataDir,
				"sessions_meta": treeMeta,
				"tool_outputs":  refTools,
				"plans":         plans,
			},
		})
	}
	return items, nil
}

func (a *OpenCodeArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	dbPath := a.dbPath()
	if dbPath == "" || item == nil {
		return ""
	}
	if !opts.ForceOnlineSQLite {
		holders := CheckOpenFDsForPaths([]string{dbPath, dbPath + "-wal"})
		if len(holders) > 0 {
			return fmt.Sprintf("opencode.db open by live process %v", holders)
		}
	}
	grace := opts.EffectiveGraceSeconds()
	if IsRecentTSMs(item.LastTS, grace) {
		return fmt.Sprintf("opencode session updated within %ds grace window", grace)
	}
	return ""
}

func (a *OpenCodeArchiver) CollectTree(item *ArchivePlanItem, opts ArchiveOptions) (*CollectResult, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return nil, model.NewArchiveError("opencode.db not found")
	}
	dataDir := filepath.Dir(dbPath)
	toolOutDir := filepath.Join(dataDir, "tool-output")
	sids := copyStrings(item.SessionIDs)
	sessionsMeta, _ := item.Meta["sessions_meta"].(map[string]opencodeSessionInfo)

	canonicalSessions := make([]archive.CanonicalSessionInput, 0, len(sids))
	rawEntries := make([]archive.RawEntry, 0)
	dumpedTables := make([]string, 0)
	excluded := []string{"auth.json", "snapshot/*"}

	db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// 1. Canonical sessions (hydrating spilled tool-output/tool_* files!).
	for _, sid := range sids {
		sinfo := sessionsMeta[sid]
		isSub := (sid != item.RootSessionID) || item.OrphanSubagent
		parentSID := ""
		if isSub {
			parentSID = sinfo.ParentID
		}
		smeta := model.SessionMeta{
			Agent:           a.Agent(),
			SessionID:       sid,
			Title:           sinfo.Title,
			Cwd:             sinfo.Directory,
			FilePath:        dbPath,
			FirstTS:         sinfo.TimeCreated,
			LastTS:          sinfo.TimeUpdated,
			Subagent:        isSub,
			ParentSessionID: parentSID,
			Sources:         []string{dbPath},
		}
		msgs, rrefs, extras, merr := loadSQLiteSessionMessages(db, a.Agent(), dbPath, smeta, toolOutDir)
		if merr != nil {
			return nil, merr
		}
		subKind := ""
		if isSub {
			subKind = "subagent"
		}
		canonicalSessions = append(canonicalSessions, archive.CanonicalSessionInput{
			Meta:         smeta,
			Messages:     msgs,
			RawRefs:      rrefs,
			ExtraPerMsg:  extras,
			SubagentKind: subKind,
		})
	}

	// 2. DDL + session-linked tables.
	if ddl, derr := SQLiteDumpDDL(db, nil); derr == nil {
		rawEntries = append(rawEntries, archive.RawEntry{
			Relpath:  "db/ddl.json",
			Data:     ddl,
			Category: "transcript",
		})
	}
	ph := sqlPlaceholders(len(sids))
	sidArgs := stringArgs(sids)

	dumpTbl := func(table, whereSQL string, params ...any) {
		data, cnt, derr := SQLiteDumpTableJSONL(db, table, whereSQL, params...)
		if derr == nil && cnt > 0 {
			rawEntries = append(rawEntries, archive.RawEntry{
				Relpath:  "db/" + table + ".jsonl",
				Data:     data,
				Category: "transcript",
			})
			dumpedTables = append(dumpedTables, table)
		}
	}

	// Dump matching project rows (for FK-clean restore).
	projSet := make(map[string]bool)
	for _, sinfo := range sessionsMeta {
		if sinfo.ProjectID != "" {
			projSet[sinfo.ProjectID] = true
		}
	}
	if len(projSet) > 0 && SQLiteTableExists(db, "project") {
		projIDs := sortedMapKeys(projSet)
		dumpTbl("project", "id IN ("+sqlPlaceholders(len(projIDs))+")", stringArgs(projIDs)...)
	}

	dumpTbl("session", "id IN ("+ph+")", sidArgs...)
	dumpTbl("message", "session_id IN ("+ph+")", sidArgs...)
	if SQLiteTableExists(db, "part") {
		if colSet(db, "part")["session_id"] {
			dumpTbl("part", "session_id IN ("+ph+")", sidArgs...)
		} else {
			dumpTbl("part", "message_id IN (SELECT id FROM message WHERE session_id IN ("+ph+"))", sidArgs...)
		}
	}

	for _, tbl := range []string{
		"todo",
		"session_share",
		"session_input",
		"session_message",
		"session_context_epoch",
	} {
		if SQLiteTableExists(db, tbl) && colSet(db, tbl)["session_id"] {
			dumpTbl(tbl, "session_id IN ("+ph+")", sidArgs...)
		}
	}

	// event & event_sequence ONLY when IncludeOpenCodeEvents=true!
	if opts.IncludeOpenCodeEvents {
		for _, etbl := range []string{"event_sequence", "event"} {
			if SQLiteTableExists(db, etbl) && colSet(db, etbl)["aggregate_id"] {
				dumpTbl(etbl, "aggregate_id IN ("+ph+")", sidArgs...)
			}
		}
	} else {
		excluded = append(excluded, "event", "event_sequence")
	}

	// 3. Referenced tool-output/tool_* files.
	for _, tn := range a.referencedToolOutputs(db, sids, toolOutDir) {
		tp := filepath.Join(toolOutDir, tn)
		if entry := CollectFileEntry(tp, "tool-output/"+tn, "sidecar", nil); entry != nil {
			rawEntries = append(rawEntries, *entry)
		}
	}

	// 4. Matching plans/*.md (NEVER auth.json or shared snapshot/!).
	for _, pl := range a.matchingPlans(dataDir, sessionsMeta) {
		if entry := CollectFileEntry(pl, "plans/"+filepath.Base(pl), "sidecar", nil); entry != nil {
			rawEntries = append(rawEntries, *entry)
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: excluded,
		NativeArchived:    item.NativeArchived,
		OrphanSubagent:    item.OrphanSubagent,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":                   a.Agent(),
			"root_session_id":         item.RootSessionID,
			"session_ids":             sids,
			"tables":                  dumpedTables,
			"include_opencode_events": opts.IncludeOpenCodeEvents,
		},
	}, nil
}

func (a *OpenCodeArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	dbPath := a.dbPath()
	if dbPath == "" {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: []PurgeSkipItem{}}, nil
	}
	dataDir := filepath.Dir(dbPath)
	toolOutDir := filepath.Join(dataDir, "tool-output")

	if !opts.ForceOnlineSQLite {
		if holders := CheckOpenFDsForPaths([]string{dbPath, dbPath + "-wal"}); len(holders) > 0 {
			return nil, model.NewArchiveActiveSessionError(
				fmt.Sprintf("refusing opencode purge: live process holds opencode.db open (%v)", holders),
			)
		}
	}

	eligible := make([]ArchivePlanItem, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	for i := range items {
		it := items[i]
		if reason := a.CheckActive(&it, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				Agent:         a.Agent(),
				RootSessionID: it.RootSessionID,
				Reason:        reason,
			})
		} else {
			eligible = append(eligible, it)
		}
	}
	if len(eligible) == 0 {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: skipped}, nil
	}

	purgedSet := make(map[string]bool)
	for _, it := range eligible {
		for _, sid := range it.SessionIDs {
			purgedSet[sid] = true
		}
	}
	allPurgedSIDs := sortedMapKeys(purgedSet)

	db, err := OpenSQLiteReadWrite(dbPath, 10000)
	if err != nil {
		return nil, err
	}

	var purgedToolOuts []string
	stillReferenced := make(map[string]bool)

	dbErr := func() error {
		defer db.Close()
		if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
			return err
		}

		// Compute tool-output files referenced by purged vs remaining live sessions.
		purgedToolOuts = a.referencedToolOutputs(db, allPurgedSIDs, toolOutDir)
		if len(purgedToolOuts) > 0 && SQLiteTableExists(db, "part") {
			ph := sqlPlaceholders(len(allPurgedSIDs))
			args := stringArgs(allPurgedSIDs)
			var query string
			if colSet(db, "part")["session_id"] {
				query = "SELECT data FROM part WHERE session_id NOT IN (" + ph + ")"
			} else {
				query = "SELECT p.data FROM part p JOIN message m ON p.message_id = m.id WHERE m.session_id NOT IN (" + ph + ")"
			}
			if rows, qErr := db.Query(query, args...); qErr == nil {
				for rows.Next() {
					var raw sql.NullString
					if err := rows.Scan(&raw); err == nil && raw.Valid && strings.Contains(raw.String, "tool-output/") {
						for _, m := range opencodeToolOutRe.FindAllStringSubmatch(raw.String, -1) {
							if len(m) >= 2 {
								stillReferenced[m[1]] = true
							}
						}
					}
				}
				_ = rows.Close()
			}
		}

		msgHasFK := tableHasFKTo(db, "message", "session")
		partHasFK := tableHasFKTo(db, "part", "message")

		for i := 0; i < len(allPurgedSIDs); i += 400 {
			end := i + 400
			if end > len(allPurgedSIDs) {
				end = len(allPurgedSIDs)
			}
			chunk := allPurgedSIDs[i:end]
			ph := sqlPlaceholders(len(chunk))
			cArgs := stringArgs(chunk)

			if err := withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
				// CRITICAL: event has NO FK to session! Always delete event_sequence + event!
				if SQLiteTableExists(q, "event_sequence") {
					if _, err := q.Exec("DELETE FROM event_sequence WHERE aggregate_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				if SQLiteTableExists(q, "event") {
					if _, err := q.Exec("DELETE FROM event WHERE aggregate_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				if !partHasFK && SQLiteTableExists(q, "part") {
					if colSet(q, "part")["session_id"] {
						if _, err := q.Exec("DELETE FROM part WHERE session_id IN ("+ph+")", cArgs...); err != nil {
							return err
						}
					} else {
						if _, err := q.Exec("DELETE FROM part WHERE message_id IN (SELECT id FROM message WHERE session_id IN ("+ph+"))", cArgs...); err != nil {
							return err
						}
					}
				}
				if !msgHasFK && SQLiteTableExists(q, "message") {
					if _, err := q.Exec("DELETE FROM message WHERE session_id IN ("+ph+")", cArgs...); err != nil {
						return err
					}
				}
				for _, aux := range []string{"todo", "session_share", "session_input", "session_message", "session_context_epoch"} {
					if SQLiteTableExists(q, aux) && !tableHasFKTo(q, aux, "session") {
						if _, err := q.Exec("DELETE FROM "+quoteSQLiteIdent(aux)+" WHERE session_id IN ("+ph+")", cArgs...); err != nil {
							return err
						}
					}
				}
				if _, err := q.Exec("DELETE FROM session WHERE id IN ("+ph+")", cArgs...); err != nil {
					return err
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}()
	if dbErr != nil {
		return nil, dbErr
	}

	// Delete unreferenced tool-output/tool_* files (NEVER touch auth.json or snapshot/!).
	removedToolOuts := make([]string, 0)
	retainedToolOuts := make([]string, 0)
	for _, tn := range purgedToolOuts {
		if stillReferenced[tn] {
			retainedToolOuts = append(retainedToolOuts, tn)
		} else if SafeUnlink(filepath.Join(toolOutDir, tn)) {
			removedToolOuts = append(removedToolOuts, tn)
		}
	}

	// Delete matching plans/*.md.
	for _, it := range eligible {
		for _, plStr := range metaStringSlice(it.Meta, "plans") {
			SafeUnlink(plStr)
		}
	}

	// Single batch VACUUM INTO -> integrity/FK verify -> atomic swap -> WAL.
	compaction, err := SQLiteCompactInto(dbPath, &SQLiteCompactOptions{
		ReenableWAL:  BoolPtr(true),
		CheckOpenFDs: BoolPtr(true),
		ForceOnline:  opts.ForceOnlineSQLite,
	})
	if err != nil {
		return nil, err
	}

	purgedRoots := make([]string, len(eligible))
	for i, it := range eligible {
		purgedRoots[i] = it.RootSessionID
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedRoots,
		Skipped:       skipped,
		RemovedCount:  len(allPurgedSIDs),
		Extra: map[string]any{
			"purged_session_ids":    allPurgedSIDs,
			"removed_tool_outputs":  removedToolOuts,
			"retained_tool_outputs": retainedToolOuts,
			"db_compaction":         compaction,
		},
	}, nil
}

func (a *OpenCodeArchiver) RestoreBundle(
	manifest *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	var targetDB string
	if opts.TargetRoot != "" {
		ext := strings.ToLower(filepath.Ext(opts.TargetRoot))
		if ext == ".db" || ext == ".sqlite" {
			targetDB = opts.TargetRoot
		} else {
			targetDB = filepath.Join(opts.TargetRoot, "opencode.db")
		}
	} else if a.Cfg != nil {
		targetDB = a.Cfg.ProviderPath("opencode")
	}
	if targetDB == "" {
		return nil, model.NewArchiveError("no target db path for opencode restore")
	}

	dataDir := filepath.Dir(targetDB)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	restoredTables := make(map[string]int)

	db, err := OpenSQLiteReadWrite(targetDB, 10000)
	if err != nil {
		return nil, err
	}
	dbRestoreErr := func() error {
		defer db.Close()
		if ddlFile := FindExtractedFile(rawDir, "db/ddl.json"); ddlFile != "" {
			if ddlBytes, rerr := os.ReadFile(ddlFile); rerr == nil {
				_ = SQLiteApplyDDL(db, ddlBytes)
			}
		}
		if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
			return err
		}
		return withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
			// Insert referenced project rows with IGNORE so existing projects stay intact.
			if projFile := FindExtractedFile(rawDir, "db/project.jsonl"); projFile != "" {
				pBytes, rerr := os.ReadFile(projFile)
				if rerr != nil {
					return rerr
				}
				cnt, ierr := SQLiteInsertJSONLRows(q, "project", pBytes, &SQLiteInsertOptions{IgnoreConflicts: true})
				if ierr != nil {
					return ierr
				}
				if cnt > 0 {
					restoredTables["project"] = cnt
				}
			}

			if sessFile := FindExtractedFile(rawDir, "db/session.jsonl"); sessFile != "" {
				sessBytes, rerr := os.ReadFile(sessFile)
				if rerr != nil {
					return rerr
				}
				sortLess, _ := buildTopologicalSessionSortLess(sessBytes)
				cnt, ierr := SQLiteInsertJSONLRows(q, "session", sessBytes, &SQLiteInsertOptions{
					Force:    opts.Force,
					SortLess: sortLess,
				})
				if ierr != nil {
					return ierr
				}
				restoredTables["session"] = cnt
			}

			for _, tbl := range []string{
				"message",
				"part",
				"todo",
				"session_share",
				"session_input",
				"session_message",
				"session_context_epoch",
				"event_sequence",
				"event",
			} {
				tf := FindExtractedFile(rawDir, "db/"+tbl+".jsonl")
				if tf == "" {
					continue
				}
				tBytes, rerr := os.ReadFile(tf)
				if rerr != nil {
					return rerr
				}
				cnt, ierr := SQLiteInsertJSONLRows(q, tbl, tBytes, &SQLiteInsertOptions{Force: opts.Force})
				if ierr != nil {
					return ierr
				}
				if cnt > 0 {
					restoredTables[tbl] = cnt
				}
			}
			return nil
		})
	}()
	if dbRestoreErr != nil {
		if isSQLiteConstraintErr(dbRestoreErr) {
			return nil, model.NewArchiveError(fmt.Sprintf("opencode restore conflict (use force=true): %v", dbRestoreErr), dbRestoreErr)
		}
		return nil, dbRestoreErr
	}

	restoredFiles := make([]string, 0)
	for _, prefix := range []string{"tool-output", "plans"} {
		for _, ef := range IterExtractedFiles(rawDir, prefix) {
			dst := filepath.Join(dataDir, filepath.FromSlash(ef.Relpath))
			if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
				return nil, err
			}
			restoredFiles = append(restoredFiles, dst)
		}
	}

	restoredPaths := make([]string, 0, 1+len(restoredFiles))
	restoredPaths = append(restoredPaths, targetDB)
	restoredPaths = append(restoredPaths, restoredFiles...)

	return &RestoreBundleResult{
		RestoredPaths: restoredPaths,
		TargetRoot:    targetDB,
		Extra: map[string]any{
			"target_db":       targetDB,
			"restored_tables": restoredTables,
			"restored_files":  restoredFiles,
		},
	}, nil
}
