package collectors

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

var (
	agyAnnotationTitleRe    = regexp.MustCompile(`(?m)^title:"((?:[^"\\]|\\.)*)"`)
	agyAnnotationArchivedRe = regexp.MustCompile(`(?m)^\s*archived\s*:\s*true\b`)
	agyStepOutputRefRe      = regexp.MustCompile(`(?:file://[^\s"'<>]*?)?\.system_generated[/\\]steps[/\\](\d+)[/\\]output\.txt`)
	sqliteMagicHeader       = []byte("SQLite format 3\x00")
)

func init() {
	RegisterArchiver("antigravity", NewAntigravityArchiver)
	RegisterArchiver("copilot", NewCopilotArchiver)
}

// ---------------------------------------------------------------------------
// 7. Antigravity Archiver
// ---------------------------------------------------------------------------

type agySummariesCacheKey struct {
	dbPath  string
	dbSize  int64
	dbMtime int64
	walSize int64
	walMt   int64
}

type agySummariesResult struct {
	summaries   map[string]map[string]any
	archivedFTS map[string]bool
	parentsTbl  map[string]string
}

type agyConvSlot struct {
	ID             string
	BrainDirs      []string
	DBFiles        []string
	Annotations    []string
	Locks          []string
	Summary        map[string]any
	Title          string
	Cwd            string
	ParentID       string
	NativeArchived bool
	Status         string
	NotFullyIdle   bool
	FirstTS        int64
	LastTS         int64
	AuthTranscript string
}

type agyConvMeta struct {
	ID             string
	Title          string
	Cwd            string
	ParentID       string
	FirstTS        int64
	LastTS         int64
	NativeArchived bool
	AuthBrain      string
	BrainDirs      []string
	AuthDB         string
	DBFiles        []string
	AuthTranscript string
	Annotations    []string
	Locks          []string
}

// AntigravityArchiver implements dual-root lossless archival, step-output
// hydration, redundant chunk/transcript exclusion, WAL-safe optional DB backup,
// presence-lock / summary-status active guards, online LS / offline purge, and
// native restore for Antigravity (`antigravity` + `antigravity-cli`).
type AntigravityArchiver struct {
	BaseArchiver
	httpClient     *http.Client
	summariesMu    sync.Mutex
	summariesCache map[agySummariesCacheKey]*agySummariesResult
}

// NewAntigravityArchiver constructs an Antigravity AgentArchiver bound to cfg.
func NewAntigravityArchiver(cfg *config.Config) AgentArchiver {
	return &AntigravityArchiver{
		BaseArchiver: BaseArchiver{Cfg: cfg},
		httpClient:   &http.Client{Timeout: 3 * time.Second},
	}
}

func (a *AntigravityArchiver) Agent() string { return "antigravity" }

func (a *AntigravityArchiver) cacheDir() string {
	if a.Cfg == nil {
		return ""
	}
	return a.Cfg.CacheDir
}

func hydrateAntigravityStepOutput(brainDir, output string) (string, string) {
	if brainDir == "" || output == "" || !strings.Contains(output, "output.txt") {
		return output, ""
	}
	m := agyStepOutputRefRe.FindStringSubmatch(output)
	if len(m) < 2 {
		return output, ""
	}
	stepNum := m[1]
	relLabel := fmt.Sprintf(".system_generated/steps/%s/output.txt", stepNum)
	if hydrated, ok := provider.ResolveStepOutputFile(brainDir, output); ok {
		return hydrated, relLabel
	}
	// Fallback when pointer appears beyond the first 2048 chars (e.g. after ~10 KB head).
	stepFile := filepath.Join(brainDir, ".system_generated", "steps", stepNum, "output.txt")
	resolvedBase, err := filepath.Abs(brainDir)
	if err != nil {
		return output, ""
	}
	if evalBase, err := filepath.EvalSymlinks(resolvedBase); err == nil {
		resolvedBase = evalBase
	}
	resolvedTarget, err := filepath.EvalSymlinks(stepFile)
	if err != nil {
		return output, ""
	}
	resolvedTarget, err = filepath.Abs(resolvedTarget)
	if err != nil {
		return output, ""
	}
	if !isSubpath(resolvedBase, resolvedTarget) || !isRegularFile(resolvedTarget) {
		return output, ""
	}
	data, err := os.ReadFile(resolvedTarget)
	if err != nil {
		return output, ""
	}
	return string(data), relLabel
}

func (a *AntigravityArchiver) roots() []string {
	if a.Cfg == nil {
		return nil
	}
	primary := a.Cfg.ProviderPath("antigravity")
	if primary == "" {
		return nil
	}
	var out []string
	seen := make(map[string]bool)

	add := func(p string) {
		if !isExistingDir(p) {
			return
		}
		key := p
		if abs, err := filepath.Abs(p); err == nil {
			key = abs
		}
		if eval, err := filepath.EvalSymlinks(key); err == nil {
			key = eval
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}

	add(primary)
	// Unite sibling root in the SAME parent directory (works identically in ~/.gemini and t.TempDir()!).
	base := filepath.Base(primary)
	parent := filepath.Dir(primary)
	switch base {
	case "antigravity-cli":
		add(filepath.Join(parent, "antigravity"))
	case "antigravity":
		add(filepath.Join(parent, "antigravity-cli"))
	}
	return out
}

func (a *AntigravityArchiver) readSummariesDB(root string) *agySummariesResult {
	dbPath := filepath.Join(root, "conversation_summaries.db")
	if !isRegularFile(dbPath) {
		return nil
	}
	dbFP, _ := PathFingerprint(dbPath)
	walFP, _ := PathFingerprint(dbPath + "-wal")
	ckey := agySummariesCacheKey{
		dbPath:  dbPath,
		dbSize:  dbFP.Size,
		dbMtime: dbFP.MtimeNS,
		walSize: walFP.Size,
		walMt:   walFP.MtimeNS,
	}

	a.summariesMu.Lock()
	if a.summariesCache != nil {
		if cached, ok := a.summariesCache[ckey]; ok {
			a.summariesMu.Unlock()
			return cached
		}
	}
	a.summariesMu.Unlock()

	db, err := OpenSQLiteReadonly(dbPath, a.cacheDir())
	if err != nil {
		return nil
	}
	defer db.Close()

	res := &agySummariesResult{
		summaries:   make(map[string]map[string]any),
		archivedFTS: make(map[string]bool),
		parentsTbl:  make(map[string]string),
	}

	if SQLiteTableExists(db, "conversation_summaries") {
		cols, cerr := SQLiteTableColumns(db, "conversation_summaries")
		hasCID := false
		for _, c := range cols {
			if c == "conversation_id" {
				hasCID = true
				break
			}
		}
		if cerr == nil && hasCID {
			rows, qErr := db.Query("SELECT * FROM conversation_summaries")
			if qErr == nil {
				rCols, _ := rows.Columns()
				colTypes, _ := rows.ColumnTypes()
				isBlobCol := make([]bool, len(rCols))
				for i, col := range rCols {
					if col == "raw_summary" {
						isBlobCol[i] = true
					} else if i < len(colTypes) && strings.Contains(strings.ToUpper(colTypes[i].DatabaseTypeName()), "BLOB") {
						isBlobCol[i] = true
					}
				}
				vals := make([]any, len(rCols))
				ptrs := make([]any, len(rCols))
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
					obj := make(map[string]any, len(rCols))
					for i, col := range rCols {
						if b, ok := vals[i].([]byte); ok {
							cp := make([]byte, len(b))
							copy(cp, b)
							if isBlobCol[i] {
								obj[col] = cp
							} else {
								obj[col] = string(cp)
							}
						} else {
							obj[col] = vals[i]
						}
					}
					if cid := strVal(obj["conversation_id"]); cid != "" {
						res.summaries[cid] = obj
					}
				}
				_ = rows.Close()
			}
		}
	}

	if SQLiteTableExists(db, "conversations_fts") {
		fcols := colSet(db, "conversations_fts")
		if fcols["conversation_id"] && fcols["archived"] {
			if rows, qErr := db.Query("SELECT DISTINCT conversation_id FROM conversations_fts WHERE archived = 1"); qErr == nil {
				for rows.Next() {
					var cid sql.NullString
					if err := rows.Scan(&cid); err == nil && cid.String != "" {
						res.archivedFTS[cid.String] = true
					}
				}
				_ = rows.Close()
			}
		}
	}

	if SQLiteTableExists(db, "conversation_parents") {
		pcols := colSet(db, "conversation_parents")
		if pcols["conversation_id"] && pcols["parent_id"] {
			if rows, qErr := db.Query("SELECT conversation_id, parent_id FROM conversation_parents"); qErr == nil {
				for rows.Next() {
					var cid, pid sql.NullString
					if err := rows.Scan(&cid, &pid); err == nil && cid.String != "" && pid.String != "" {
						res.parentsTbl[cid.String] = pid.String
					}
				}
				_ = rows.Close()
			}
		}
	}

	a.summariesMu.Lock()
	if a.summariesCache == nil {
		a.summariesCache = make(map[agySummariesCacheKey]*agySummariesResult)
	}
	a.summariesCache[ckey] = res
	a.summariesMu.Unlock()
	return res
}

func readAgyAnnotation(pbtxtPath string) (title string, archived bool) {
	data, err := os.ReadFile(pbtxtPath)
	if err != nil {
		return "", false
	}
	text := string(data)
	if m := agyAnnotationTitleRe.FindStringSubmatch(text); len(m) >= 2 {
		var unescaped string
		if err := json.Unmarshal([]byte(`"`+m[1]+`"`), &unescaped); err == nil {
			title = unescaped
		} else {
			title = m[1]
		}
	}
	archived = agyAnnotationArchivedRe.MatchString(text)
	return title, archived
}

func parseAgySummaryTS(val any) int64 {
	switch v := val.(type) {
	case int:
		if v > 0 && v < 10_000_000_000 {
			return int64(v) * 1000
		}
		return int64(v)
	case int64:
		if v > 0 && v < 10_000_000_000 {
			return v * 1000
		}
		return v
	case float64:
		iv := int64(v)
		if iv > 0 && iv < 10_000_000_000 {
			return iv * 1000
		}
		return iv
	default:
		return provider.ParseISOMS(val)
	}
}

func agyBrainSizeExcludingRedundant(brainDir string) int64 {
	var total int64
	hasFull := isRegularFile(filepath.Join(brainDir, ".system_generated", "logs", "transcript_full.jsonl"))
	_ = filepath.WalkDir(brainDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(brainDir, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if relSlash == ".system_generated/logs/chunks" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(relSlash, ".system_generated/logs/chunks/") {
			return nil
		}
		if hasFull && relSlash == ".system_generated/logs/transcript.jsonl" {
			return nil
		}
		if st, lerr := os.Lstat(p); lerr == nil && st.Mode().IsRegular() {
			total += st.Size()
		}
		return nil
	})
	return total
}

func agyNotFullyIdleTruthy(val any) bool {
	if val == nil {
		return false
	}
	switch v := val.(type) {
	case bool:
		return v
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		s := strings.TrimSpace(v)
		if s == "" || s == "0" || strings.EqualFold(s, "false") {
			return false
		}
		if n, err := strconv.Atoi(s); err == nil {
			return n != 0
		}
		return true
	default:
		return boolVal(val)
	}
}

func (a *AntigravityArchiver) DiscoverTrees(opts ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	roots := a.roots()
	if len(roots) == 0 {
		return nil, nil
	}

	convs := make(map[string]*agyConvSlot)
	anySummariesDB := false

	slot := func(cid string) *agyConvSlot {
		sl, ok := convs[cid]
		if !ok {
			sl = &agyConvSlot{ID: cid}
			convs[cid] = sl
		}
		return sl
	}

	for _, root := range roots {
		sumRes := a.readSummariesDB(root)
		var summariesMap map[string]map[string]any
		if sumRes != nil {
			anySummariesDB = true
			summariesMap = sumRes.summaries
			for cid, srow := range sumRes.summaries {
				sl := slot(cid)
				if sl.Summary == nil {
					sl.Summary = srow
				}
				if sl.Title == "" && strVal(srow["title"]) != "" {
					sl.Title = strVal(srow["title"])
				}
				if sl.Cwd == "" && srow["workspace_uris"] != nil {
					sl.Cwd = provider.WorkspaceFromRaw(srow["workspace_uris"])
				}
				if sl.ParentID == "" && strVal(srow["parent_conversation_id"]) != "" {
					sl.ParentID = strVal(srow["parent_conversation_id"])
				}
				status := strVal(srow["status"])
				if status != "" && status != "CASCADE_RUN_STATUS_IDLE" {
					sl.Status = status
				} else if sl.Status == "" && status != "" {
					sl.Status = status
				}
				if agyNotFullyIdleTruthy(srow["not_fully_idle"]) {
					sl.NotFullyIdle = true
				}
				if tsMod := parseAgySummaryTS(srow["last_modified_time"]); tsMod > sl.LastTS {
					sl.LastTS = tsMod
				}
				if sumRes.archivedFTS[cid] {
					sl.NativeArchived = true
				}
			}
			for cid, pid := range sumRes.parentsTbl {
				_, cKnown := convs[cid]
				_, pKnown := convs[pid]
				if cKnown || pKnown {
					sl := slot(cid)
					if sl.ParentID == "" {
						sl.ParentID = pid
					}
				}
			}
		}

		// Scan conversations/*.db.
		convDir := filepath.Join(root, "conversations")
		if matches, err := filepath.Glob(filepath.Join(convDir, "*.db")); err == nil {
			sort.Strings(matches)
			for _, dbF := range matches {
				if isRegularFile(dbF) {
					cid := strings.TrimSuffix(filepath.Base(dbF), ".db")
					sl := slot(cid)
					sl.DBFiles = append(sl.DBFiles, dbF)
				}
			}
		}

		// Scan brain/<id>/.
		brainRoot := filepath.Join(root, "brain")
		if entries, err := os.ReadDir(brainRoot); err == nil {
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, de := range entries {
				bdir := filepath.Join(brainRoot, de.Name())
				st, lerr := os.Lstat(bdir)
				if lerr != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
					continue
				}
				cid := de.Name()
				logs := filepath.Join(bdir, ".system_generated", "logs")
				hasTr := isRegularFile(filepath.Join(logs, "transcript_full.jsonl")) ||
					isRegularFile(filepath.Join(logs, "transcript.jsonl"))
				hasDB := isRegularFile(filepath.Join(root, "conversations", cid+".db"))
				_, inSum := summariesMap[cid]
				if !(hasTr || hasDB || inSum) {
					continue
				}
				sl := slot(cid)
				sl.BrainDirs = append(sl.BrainDirs, bdir)
			}
		}

		// Scan annotations/*.pbtxt & presence/*.lock for known convs.
		annDir := filepath.Join(root, "annotations")
		if isExistingDir(annDir) {
			for cid, sl := range convs {
				af := filepath.Join(annDir, cid+".pbtxt")
				if isRegularFile(af) {
					sl.Annotations = append(sl.Annotations, af)
					atitle, aarch := readAgyAnnotation(af)
					if atitle != "" && sl.Title == "" {
						sl.Title = atitle
					}
					if aarch {
						sl.NativeArchived = true
					}
				}
			}
		}
		presDir := filepath.Join(root, "presence")
		if isExistingDir(presDir) {
			for cid, sl := range convs {
				lf := filepath.Join(presDir, cid+".lock")
				if pathExistsAny(lf) {
					sl.Locks = append(sl.Locks, lf)
				}
			}
		}
	}

	// Filter orphan brain dirs when summaries DB is valid and deduplicate path lists.
	liveConvs := make(map[string]*agyConvSlot, len(convs))
	for cid, sl := range convs {
		sl.BrainDirs = uniqueOrderedStrings(sl.BrainDirs)
		sl.DBFiles = uniqueOrderedStrings(sl.DBFiles)
		sl.Annotations = uniqueOrderedStrings(sl.Annotations)
		sl.Locks = uniqueOrderedStrings(sl.Locks)

		if anySummariesDB && len(sl.DBFiles) == 0 && sl.Summary == nil {
			continue
		}
		liveConvs[cid] = sl
	}

	// Build parent -> children graph (BFS over parent_conversation_id).
	childrenMap := make(map[string]map[string]bool, len(liveConvs))
	childSet := make(map[string]bool)
	for cid, sl := range liveConvs {
		if sl.ParentID != "" && sl.ParentID != cid {
			if _, ok := liveConvs[sl.ParentID]; ok {
				if childrenMap[sl.ParentID] == nil {
					childrenMap[sl.ParentID] = make(map[string]bool)
				}
				childrenMap[sl.ParentID][cid] = true
				childSet[cid] = true
			}
		}
	}

	allCIDs := make([]string, 0, len(liveConvs))
	for cid := range liveConvs {
		allCIDs = append(allCIDs, cid)
	}
	sort.Strings(allCIDs)

	type treePair struct {
		rootID  string
		treeIDs []string
	}
	var selectedTrees []treePair
	for _, rootID := range allCIDs {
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
				for _, cid := range treeIDs {
					if _, ok := sessionIDs[cid]; ok {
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
	}

	// Populate transcript metadata only for conversations inside selected trees.
	for _, tp := range selectedTrees {
		for _, cid := range tp.treeIDs {
			sl := liveConvs[cid]
			var authTr string
			var bestTrMt int64 = -1
			for _, bdir := range sl.BrainDirs {
				logs := filepath.Join(bdir, ".system_generated", "logs")
				for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
					cand := filepath.Join(logs, name)
					if isRegularFile(cand) {
						var mt int64
						if st, err := os.Stat(cand); err == nil {
							mt = st.ModTime().UnixNano()
						}
						if mt > bestTrMt {
							bestTrMt = mt
							authTr = cand
						}
						break
					}
				}
			}
			sl.AuthTranscript = authTr
			if authTr != "" {
				if fh, err := os.Open(authTr); err == nil {
					r := bufio.NewReaderSize(fh, 32*1024)
					if firstLn, rerr := r.ReadBytes('\n'); rerr == nil || len(firstLn) > 0 {
						var rec0 map[string]any
						if json.Unmarshal(provider.StripUTF8BOM(firstLn), &rec0) == nil && rec0 != nil {
							if ts0 := provider.ParseISOMS(rec0["created_at"]); ts0 != 0 {
								sl.FirstTS = ts0
							}
						}
					}
					_ = fh.Close()
				}
				if st, err := os.Stat(authTr); err == nil {
					mtMs := st.ModTime().UnixMilli()
					if sl.FirstTS == 0 {
						sl.FirstTS = mtMs
					}
					if mtMs > sl.LastTS {
						sl.LastTS = mtMs
					}
				}
			}
			if sl.LastTS == 0 && len(sl.DBFiles) > 0 {
				if mtNS := MaxMTimeNS(sl.DBFiles); mtNS > 0 {
					sl.LastTS = mtNS / 1_000_000
					if sl.FirstTS == 0 {
						sl.FirstTS = sl.LastTS
					}
				}
			}
			if sl.FirstTS == 0 {
				sl.FirstTS = sl.LastTS
			}
		}
	}

	items := make([]ArchivePlanItem, 0, len(selectedTrees))
	for _, tp := range selectedTrees {
		rsl := liveConvs[tp.rootID]
		_, parentExists := liveConvs[rsl.ParentID]
		orphanSub := rsl.ParentID != "" && !parentExists
		firstTS := rsl.FirstTS
		lastTS := rsl.LastTS
		nativeArch := rsl.NativeArchived
		var estBytes int64
		fps := make(map[string]Fingerprint)
		convsMeta := make(map[string]agyConvMeta, len(tp.treeIDs))

		for _, cid := range tp.treeIDs {
			sl := liveConvs[cid]
			if sl.NativeArchived {
				nativeArch = true
			}
			if sl.FirstTS != 0 && (firstTS == 0 || sl.FirstTS < firstTS) {
				firstTS = sl.FirstTS
			}
			if sl.LastTS > lastTS {
				lastTS = sl.LastTS
			}

			// Dedupe shared DBs: pick single authoritative DB (newest mtime, tie-break largest size).
			var authDB string
			if len(sl.DBFiles) > 0 {
				var bestMT, bestSZ int64 = -1, -1
				for _, dbf := range sl.DBFiles {
					var mt, sz int64
					if st, err := os.Stat(dbf); err == nil && st.Mode().IsRegular() {
						mt = st.ModTime().UnixNano()
						sz = st.Size()
					}
					if mt > bestMT || (mt == bestMT && sz > bestSZ) {
						bestMT = mt
						bestSZ = sz
						authDB = dbf
					}
					if fp, ok := PathFingerprint(dbf); ok {
						fps[dbf] = fp
					}
					wal := dbf + "-wal"
					if wfp, ok := PathFingerprint(wal); ok {
						fps[wal] = wfp
					}
				}
				if opts.IncludeAntigravityDB && authDB != "" && isRegularFile(authDB) {
					if st, err := os.Stat(authDB); err == nil {
						estBytes += st.Size()
					}
					if wst, err := os.Stat(authDB + "-wal"); err == nil && wst.Mode().IsRegular() {
						estBytes += wst.Size()
					}
				}
			}

			// Pick primary brain dir (with newest transcript), estimate excluding chunks/.
			var authBrain string
			if sl.AuthTranscript != "" {
				authBrain = filepath.Dir(filepath.Dir(filepath.Dir(sl.AuthTranscript)))
			} else if len(sl.BrainDirs) > 0 {
				authBrain = sl.BrainDirs[0]
			}
			if authBrain != "" {
				estBytes += agyBrainSizeExcludingRedundant(authBrain)
			}
			if sl.AuthTranscript != "" {
				if fp, ok := PathFingerprint(sl.AuthTranscript); ok {
					fps[sl.AuthTranscript] = fp
				}
			}
			for _, af := range sl.Annotations {
				estBytes += DirSizeBytes(af)
			}

			convsMeta[cid] = agyConvMeta{
				ID:             cid,
				Title:          sl.Title,
				Cwd:            sl.Cwd,
				ParentID:       sl.ParentID,
				FirstTS:        sl.FirstTS,
				LastTS:         sl.LastTS,
				NativeArchived: sl.NativeArchived,
				AuthBrain:      authBrain,
				BrainDirs:      copyStrings(sl.BrainDirs),
				AuthDB:         authDB,
				DBFiles:        copyStrings(sl.DBFiles),
				AuthTranscript: sl.AuthTranscript,
				Annotations:    copyStrings(sl.Annotations),
				Locks:          copyStrings(sl.Locks),
			}
		}

		items = append(items, ArchivePlanItem{
			Agent:              a.Agent(),
			RootSessionID:      tp.rootID,
			SessionIDs:         tp.treeIDs,
			Title:              rsl.Title,
			Cwd:                rsl.Cwd,
			FirstTS:            firstTS,
			LastTS:             lastTS,
			EstimatedBytes:     estBytes,
			NativeArchived:     nativeArch,
			OrphanSubagent:     orphanSub,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"roots": copyStrings(roots),
				"convs": convsMeta,
			},
		})
	}
	return items, nil
}

func (a *AntigravityArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	if item == nil {
		return ""
	}
	roots := metaStringSlice(item.Meta, "roots")
	if len(roots) == 0 {
		roots = a.roots()
	}
	convsMeta, _ := item.Meta["convs"].(map[string]agyConvMeta)
	sids := item.SessionIDs

	// 1. Active FD / flock check on presence/<id>.lock across ALL roots.
	for _, root := range roots {
		presDir := filepath.Join(root, "presence")
		if !isExistingDir(presDir) {
			continue
		}
		for _, cid := range sids {
			lf := filepath.Join(presDir, cid+".lock")
			if !pathExistsAny(lf) {
				continue
			}
			if IsFileLockHeld(lf) {
				return fmt.Sprintf("antigravity presence/%s.lock held by live flock", cid)
			}
			if holders := CheckOpenFDsForPaths([]string{lf}); len(holders) > 0 {
				return fmt.Sprintf("antigravity presence/%s.lock open by pids %v", cid, holders)
			}
		}
	}

	// 2. conversation_summaries.db status == CASCADE_RUN_STATUS_IDLE & not_fully_idle == 0.
	for _, root := range roots {
		sumRes := a.readSummariesDB(root)
		if sumRes == nil {
			continue
		}
		for _, cid := range sids {
			srow, ok := sumRes.summaries[cid]
			if !ok || srow == nil {
				continue
			}
			status := strVal(srow["status"])
			if status != "" && status != "CASCADE_RUN_STATUS_IDLE" {
				return fmt.Sprintf("antigravity conversation %s status=%s", cid, status)
			}
			if agyNotFullyIdleTruthy(srow["not_fully_idle"]) {
				return fmt.Sprintf("antigravity conversation %s not_fully_idle=%v", cid, srow["not_fully_idle"])
			}
		}
	}

	// 3. Mtime grace on .db, .db-wal, and transcripts.
	var watch []string
	for _, cid := range sids {
		cm := convsMeta[cid]
		if cm.AuthTranscript != "" {
			watch = append(watch, cm.AuthTranscript)
		}
		for _, dbf := range cm.DBFiles {
			watch = append(watch, dbf)
			if wal := dbf + "-wal"; isRegularFile(wal) {
				watch = append(watch, wal)
			}
		}
	}
	grace := opts.EffectiveGraceSeconds()
	if len(watch) > 0 && IsRecentMTime(MaxMTimeNS(watch), grace) {
		return fmt.Sprintf("antigravity conversation modified within %ds grace window", grace)
	}
	return ""
}

func (a *AntigravityArchiver) CollectTree(item *ArchivePlanItem, opts ArchiveOptions) (*CollectResult, error) {
	roots := metaStringSlice(item.Meta, "roots")
	if len(roots) == 0 {
		roots = a.roots()
	}
	convsMeta, _ := item.Meta["convs"].(map[string]agyConvMeta)

	// Load fresh summary rows across roots for raw capture.
	summaryRows := make(map[string]map[string]any)
	archivedFTSAll := make(map[string]bool)
	for _, root := range roots {
		res := a.readSummariesDB(root)
		if res == nil {
			continue
		}
		for cid := range res.archivedFTS {
			archivedFTSAll[cid] = true
		}
		for cid, srow := range res.summaries {
			if _, exists := summaryRows[cid]; !exists {
				summaryRows[cid] = srow
			}
		}
	}

	canonicalSessions := make([]archive.CanonicalSessionInput, 0, len(item.SessionIDs))
	rawEntries := make([]archive.RawEntry, 0)
	seenRel := make(map[string]bool)
	excluded := make([]string, 0)
	includedNativeDB := false

	addEntry := func(entry *archive.RawEntry) {
		if entry == nil || seenRel[entry.Relpath] {
			return
		}
		seenRel[entry.Relpath] = true
		rawEntries = append(rawEntries, *entry)
	}

	agyProv := provider.NewAntigravityProvider("", a.cacheDir())

	for _, cid := range item.SessionIDs {
		cm := convsMeta[cid]
		isSub := (cid != item.RootSessionID) || item.OrphanSubagent
		parentSID := ""
		if isSub {
			parentSID = cm.ParentID
		}
		var sources []string
		if cm.AuthTranscript != "" {
			sources = []string{cm.AuthTranscript}
		}
		smeta := model.SessionMeta{
			Agent:           a.Agent(),
			SessionID:       cid,
			Title:           cm.Title,
			Cwd:             cm.Cwd,
			FilePath:        cm.AuthTranscript,
			FirstTS:         cm.FirstTS,
			LastTS:          cm.LastTS,
			Subagent:        isSub,
			ParentSessionID: parentSID,
			Sources:         sources,
		}

		messages := make([]model.MessageRecord, 0)
		rawRefs := make([]map[string]any, 0)
		extras := make([]map[string]any, 0)

		if cm.AuthTranscript != "" && isRegularFile(cm.AuthTranscript) {
			trRel := fmt.Sprintf("brain/%s/.system_generated/logs/%s", cid, filepath.Base(cm.AuthTranscript))
			parsed, perr := agyProv.IterMessages(smeta, true)
			if perr != nil {
				return nil, fmt.Errorf("read antigravity transcript %s: %w", cm.AuthTranscript, perr)
			}
			for _, mwr := range parsed {
				rec := mwr.Record
				var hydratedFiles []string
				for i := range rec.Tools {
					if rec.Tools[i].Output != "" {
						newOut, stepRel := hydrateAntigravityStepOutput(cm.AuthBrain, rec.Tools[i].Output)
						if stepRel != "" {
							rec.Tools[i].Output = newOut
							rec.Tools[i].ResultPreview = model.Truncate(newOut, 500)
							hydratedFiles = append(hydratedFiles, stepRel)
						}
					}
				}
				if rec.TSMs != 0 {
					if smeta.FirstTS == 0 || rec.TSMs < smeta.FirstTS {
						smeta.FirstTS = rec.TSMs
					}
					if rec.TSMs > smeta.LastTS {
						smeta.LastTS = rec.TSMs
					}
				}
				messages = append(messages, rec)
				rawRefs = append(rawRefs, map[string]any{
					"member": "raw/transcripts.tar.zst",
					"entry":  trRel,
					"line":   rec.Locator.Line,
				})
				extra := make(map[string]any)
				if mwr.Raw != nil && mwr.Raw["step_index"] != nil {
					extra["step_index"] = mwr.Raw["step_index"]
				}
				if len(hydratedFiles) > 0 {
					extra["hydrated_step_outputs"] = hydratedFiles
				}
				extras = append(extras, extra)
			}
		}

		srow := summaryRows[cid]
		agentName := ""
		if srow != nil {
			agentName = strVal(srow["agent_name"])
		}
		subKind := agentName
		if subKind == "" && isSub {
			subKind = "subagent"
		}
		canonicalSessions = append(canonicalSessions, archive.CanonicalSessionInput{
			Meta:         smeta,
			Messages:     messages,
			RawRefs:      rawRefs,
			ExtraPerMsg:  extras,
			SubagentKind: subKind,
		})

		// 2. Raw brain/<cid>/ capture across all roots (auth_brain first so newest wins).
		var brainDirsOrdered []string
		if cm.AuthBrain != "" && isExistingDir(cm.AuthBrain) {
			brainDirsOrdered = append(brainDirsOrdered, cm.AuthBrain)
		}
		for _, bd := range cm.BrainDirs {
			if isExistingDir(bd) {
				dup := false
				for _, ex := range brainDirsOrdered {
					if ex == bd {
						dup = true
						break
					}
				}
				if !dup {
					brainDirsOrdered = append(brainDirsOrdered, bd)
				}
			}
		}

		hasFullTr := false
		for _, bd := range brainDirsOrdered {
			if isRegularFile(filepath.Join(bd, ".system_generated", "logs", "transcript_full.jsonl")) {
				hasFullTr = true
				break
			}
		}
		excluded = append(excluded, fmt.Sprintf("brain/%s/.system_generated/logs/chunks/*", cid))
		if hasFullTr {
			excluded = append(excluded, fmt.Sprintf("brain/%s/.system_generated/logs/transcript.jsonl", cid))
		}

		skipAgyBrain := func(_, relSub string) bool {
			if relSub == ".system_generated/logs/chunks" || strings.HasPrefix(relSub, ".system_generated/logs/chunks/") {
				return true
			}
			if hasFullTr && relSub == ".system_generated/logs/transcript.jsonl" {
				return true
			}
			return false
		}

		prefix := "brain/" + cid + "/"
		for _, bdir := range brainDirsOrdered {
			for _, ent := range CollectDirEntries(bdir, "brain/"+cid, "sidecar", skipAgyBrain) {
				subRel := strings.TrimPrefix(ent.Relpath, prefix)
				switch {
				case subRel == ".system_generated/logs/transcript_full.jsonl" || subRel == ".system_generated/logs/transcript.jsonl":
					ent.Category = "transcript"
				case strings.HasPrefix(subRel, ".system_generated/logs/media/") ||
					strings.HasPrefix(subRel, "media/") ||
					strings.HasPrefix(subRel, "tempmediaStorage/") ||
					strings.HasPrefix(subRel, ".user_uploaded/"):
					ent.Category = "media"
				}
				eCopy := ent
				addEntry(&eCopy)
			}
		}

		// 3. annotations/<cid>.pbtxt.
		for _, af := range cm.Annotations {
			if isRegularFile(af) {
				addEntry(CollectFileEntry(af, fmt.Sprintf("annotations/%s.pbtxt", cid), "transcript", nil))
				break
			}
		}

		// 4. conversation_summaries row (with lossless BLOB encoding for raw_summary!).
		if srow != nil {
			encodedRow := make(map[string]any, len(srow))
			for k, v := range srow {
				encodedRow[k] = EncodeSQLiteValue(v)
			}
			summaryDoc := map[string]any{
				"conversation_id": cid,
				"archived_fts":    archivedFTSAll[cid],
				"summary":         encodedRow,
			}
			if sumBytes, merr := marshalPrettyJSON(summaryDoc); merr == nil {
				addEntry(&archive.RawEntry{
					Relpath:  fmt.Sprintf("summaries/%s.json", cid),
					Data:     sumBytes,
					Category: "transcript",
				})
			}
		}

		// 5. Native .db ONLY if opts.IncludeAntigravityDB == true (default false!).
		if cm.AuthDB != "" && isRegularFile(cm.AuthDB) {
			if opts.IncludeAntigravityDB {
				var magic [16]byte
				isSQLite := false
				if fh, oerr := os.Open(cm.AuthDB); oerr == nil {
					n, _ := io.ReadFull(fh, magic[:])
					_ = fh.Close()
					isSQLite = n == len(sqliteMagicHeader) && bytes.Equal(magic[:], sqliteMagicHeader)
				}
				var dbBytes []byte
				if isSQLite {
					tmpDir, terr := os.MkdirTemp("", "sdx-agydb-*")
					if terr != nil {
						return nil, terr
					}
					stagedDB := filepath.Join(tmpDir, cid+".db")
					berr := BackupSQLiteToFile(cm.AuthDB, stagedDB)
					if berr == nil {
						dbBytes, berr = os.ReadFile(stagedDB)
					}
					_ = os.RemoveAll(tmpDir)
					if berr != nil {
						return nil, berr
					}
				} else {
					var rerr error
					dbBytes, rerr = os.ReadFile(cm.AuthDB)
					if rerr != nil {
						return nil, rerr
					}
				}
				var mtimeNS int64
				if st, serr := os.Stat(cm.AuthDB); serr == nil {
					mtimeNS = st.ModTime().UnixNano()
				}
				addEntry(&archive.RawEntry{
					Relpath:  fmt.Sprintf("conversations/%s.db", cid),
					Data:     dbBytes,
					Category: "native_db",
					MtimeNs:  mtimeNS,
				})
				includedNativeDB = true
			} else {
				excluded = append(excluded, fmt.Sprintf("conversations/%s.db", cid))
			}
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: excluded,
		NativeArchived:    item.NativeArchived,
		OrphanSubagent:    item.OrphanSubagent,
		IncludeNativeDB:   includedNativeDB,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":             a.Agent(),
			"root_session_id":   item.RootSessionID,
			"session_ids":       copyStrings(item.SessionIDs),
			"include_native_db": includedNativeDB,
		},
	}, nil
}

func (a *AntigravityArchiver) tryLSDeleteConversation(convID string) bool {
	addr := strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS"))
	if addr == "" {
		return false
	}
	baseURL := addr
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = "http://" + baseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	payload, err := json.Marshal(map[string]string{
		"cascadeId":      convID,
		"conversationId": convID,
	})
	if err != nil {
		return false
	}
	csrf := strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_CSRF_TOKEN"))
	client := a.httpClient
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}

	for _, endpoint := range []string{
		"/exa.language_server_pb.LanguageServerService/DeleteConversation",
		"/ConversationService/DeleteConversation",
	} {
		req, rerr := http.NewRequest(http.MethodPost, baseURL+endpoint, bytes.NewReader(payload))
		if rerr != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set("x-codeium-csrf-token", csrf)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true
		}
	}
	return false
}

func (a *AntigravityArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	roots := a.roots()
	if len(roots) == 0 && len(items) > 0 {
		roots = metaStringSlice(items[0].Meta, "roots")
	}

	purgedRoots := make([]string, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	offlineSummaryIDs := make([]string, 0)
	lsDeletedIDs := make([]string, 0)

	for i := range items {
		item := items[i]
		if reason := a.CheckActive(&item, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				Agent:         a.Agent(),
				RootSessionID: item.RootSessionID,
				Reason:        reason,
			})
			continue
		}

		itemRoots := copyStrings(roots)
		for _, r := range metaStringSlice(item.Meta, "roots") {
			if isExistingDir(r) {
				itemRoots = append(itemRoots, r)
			}
		}
		itemRoots = uniqueOrderedStrings(itemRoots)

		lsOK := a.tryLSDeleteConversation(item.RootSessionID)
		if lsOK {
			lsDeletedIDs = append(lsDeletedIDs, item.SessionIDs...)
			// Sweep leftover brain/, presence/, and duplicate copies in BOTH roots without touching LS summaries DB.
			// NEVER touch worktrees/!
			for _, root := range itemRoots {
				for _, cid := range item.SessionIDs {
					_ = SafeRmtree(filepath.Join(root, "brain", cid))
					SafeUnlink(filepath.Join(root, "presence", cid+".lock"))
					SafeUnlink(filepath.Join(root, "annotations", cid+".pbtxt"))
					for _, suf := range []string{"", "-wal", "-shm"} {
						SafeUnlink(filepath.Join(root, "conversations", cid+".db"+suf))
					}
					SafeUnlink(filepath.Join(root, "conversations_precompact", cid+".db"))
				}
			}
		} else {
			for _, root := range itemRoots {
				for _, cid := range item.SessionIDs {
					for _, suf := range []string{"", "-wal", "-shm"} {
						SafeUnlink(filepath.Join(root, "conversations", cid+".db"+suf))
					}
					SafeUnlink(filepath.Join(root, "conversations_precompact", cid+".db"))
					_ = SafeRmtree(filepath.Join(root, "brain", cid))
					SafeUnlink(filepath.Join(root, "annotations", cid+".pbtxt"))
					SafeUnlink(filepath.Join(root, "presence", cid+".lock"))
				}
			}
			offlineSummaryIDs = append(offlineSummaryIDs, item.SessionIDs...)
		}

		purgedRoots = append(purgedRoots, item.RootSessionID)
	}

	// Offline cleanup of conversation_summaries.db across BOTH roots (3 tables!).
	if len(offlineSummaryIDs) > 0 {
		uniqIDs := uniqueOrderedStrings(offlineSummaryIDs)
		sort.Strings(uniqIDs)

		allRoots := copyStrings(roots)
		for _, it := range items {
			for _, r := range metaStringSlice(it.Meta, "roots") {
				if isExistingDir(r) {
					allRoots = append(allRoots, r)
				}
			}
		}
		allRoots = uniqueOrderedStrings(allRoots)

		for _, root := range allRoots {
			sdb := filepath.Join(root, "conversation_summaries.db")
			if !isRegularFile(sdb) {
				continue
			}
			if !opts.ForceOnlineSQLite {
				if holders := CheckOpenFDsForPaths([]string{sdb, sdb + "-wal"}); len(holders) > 0 {
					continue
				}
			}
			db, err := OpenSQLiteReadWrite(sdb, 10000)
			if err != nil {
				continue
			}
			for i := 0; i < len(uniqIDs); i += 400 {
				end := i + 400
				if end > len(uniqIDs) {
					end = len(uniqIDs)
				}
				chunk := uniqIDs[i:end]
				ph := sqlPlaceholders(len(chunk))
				cArgs := stringArgs(chunk)
				_ = withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
					if SQLiteTableExists(q, "conversation_summaries") {
						_, _ = q.Exec("DELETE FROM conversation_summaries WHERE conversation_id IN ("+ph+")", cArgs...)
					}
					if SQLiteTableExists(q, "conversations_fts") {
						_, _ = q.Exec("DELETE FROM conversations_fts WHERE conversation_id IN ("+ph+")", cArgs...)
					}
					if SQLiteTableExists(q, "conversation_parents") {
						both := append(append([]any{}, cArgs...), cArgs...)
						_, _ = q.Exec("DELETE FROM conversation_parents WHERE conversation_id IN ("+ph+") OR parent_id IN ("+ph+")", both...)
					}
					return nil
				})
			}
			_ = db.Close()
		}
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedRoots,
		Skipped:       skipped,
		RemovedCount:  len(purgedRoots),
		Extra: map[string]any{
			"ls_deleted_ids": lsDeletedIDs,
		},
	}, nil
}

func (a *AntigravityArchiver) RestoreBundle(
	manifest *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	dest := opts.TargetRoot
	if dest == "" && a.Cfg != nil {
		dest = a.Cfg.ProviderPath("antigravity")
	}
	if dest == "" {
		return nil, model.NewArchiveError("no target root for antigravity restore")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}

	restored := make([]string, 0)
	var summaryFiles []string

	// 1. Restore brain/, annotations/, conversations/*.db (if included!).
	for _, ef := range IterExtractedFiles(rawDir, "") {
		if strings.HasPrefix(ef.Relpath, "summaries/") && strings.HasSuffix(ef.Relpath, ".json") {
			summaryFiles = append(summaryFiles, ef.AbsPath)
			continue
		}
		if strings.HasPrefix(ef.Relpath, "brain/") ||
			strings.HasPrefix(ef.Relpath, "annotations/") ||
			strings.HasPrefix(ef.Relpath, "conversations/") {
			dst := filepath.Join(dest, filepath.FromSlash(ef.Relpath))
			if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
				return nil, err
			}
			restored = append(restored, dst)
		}
	}

	// 2. Upsert conversation_summaries (+ conversation_parents) if summaries exist.
	if len(summaryFiles) > 0 {
		sdb := filepath.Join(dest, "conversation_summaries.db")
		db, err := OpenSQLiteReadWrite(sdb, 10000)
		if err != nil {
			return nil, err
		}
		sErr := func() error {
			defer db.Close()
			if !SQLiteTableExists(db, "conversation_summaries") {
				if _, err := db.Exec(
					"CREATE TABLE conversation_summaries (" +
						"conversation_id TEXT PRIMARY KEY, " +
						"title TEXT NOT NULL DEFAULT '', " +
						"workspace_uris TEXT NOT NULL DEFAULT '[]', " +
						"parent_conversation_id TEXT NOT NULL DEFAULT '', " +
						"status TEXT NOT NULL DEFAULT 'CASCADE_RUN_STATUS_IDLE', " +
						"not_fully_idle INTEGER NOT NULL DEFAULT 0, " +
						"last_modified_time TEXT NOT NULL DEFAULT '', " +
						"agent_name TEXT NOT NULL DEFAULT '', " +
						"raw_summary BLOB)",
				); err != nil {
					return err
				}
			}
			existingCols := colSet(db, "conversation_summaries")
			hasParentsTbl := SQLiteTableExists(db, "conversation_parents")

			return withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
				for _, sf := range summaryFiles {
					rawBytes, rerr := os.ReadFile(sf)
					if rerr != nil {
						return rerr
					}
					dec := json.NewDecoder(bytes.NewReader(rawBytes))
					dec.UseNumber()
					var doc map[string]any
					if err := dec.Decode(&doc); err != nil || doc == nil {
						continue
					}
					srow, ok := doc["summary"].(map[string]any)
					if !ok || srow == nil {
						continue
					}
					cols := make([]string, 0, len(srow))
					for c := range srow {
						if existingCols[c] {
							cols = append(cols, c)
						}
					}
					if len(cols) == 0 {
						continue
					}
					sort.Strings(cols)
					quoted := make([]string, len(cols))
					phs := make([]string, len(cols))
					vals := make([]any, len(cols))
					for i, c := range cols {
						quoted[i] = quoteSQLiteIdent(c)
						phs[i] = "?"
						vals[i] = DecodeSQLiteValue(srow[c])
					}
					stmt := fmt.Sprintf(
						"INSERT OR REPLACE INTO conversation_summaries (%s) VALUES (%s)",
						strings.Join(quoted, ", "), strings.Join(phs, ", "),
					)
					if _, err := q.Exec(stmt, vals...); err != nil {
						return err
					}
					cid := strVal(srow["conversation_id"])
					pid := strVal(srow["parent_conversation_id"])
					if hasParentsTbl && cid != "" && pid != "" {
						if _, err := q.Exec(
							"INSERT OR REPLACE INTO conversation_parents (conversation_id, parent_id) VALUES (?, ?)",
							cid, pid,
						); err != nil {
							return err
						}
					}
				}
				return nil
			})
		}()
		if sErr != nil {
			return nil, sErr
		}
		restored = append(restored, sdb)
	}

	return &RestoreBundleResult{
		RestoredPaths: restored,
		TargetRoot:    dest,
	}, nil
}

// ---------------------------------------------------------------------------
// 8. Copilot Archiver (VS Code Copilot Chat + Copilot CLI)
// ---------------------------------------------------------------------------

// CopilotArchiver implements lossless archival, active lock guards, safe purge,
// and full native restore for BOTH VS Code Copilot Chat and Copilot CLI.
type CopilotArchiver struct {
	BaseArchiver
}

// NewCopilotArchiver constructs a Copilot AgentArchiver bound to cfg.
func NewCopilotArchiver(cfg *config.Config) AgentArchiver {
	return &CopilotArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *CopilotArchiver) Agent() string { return "copilot" }

func (a *CopilotArchiver) cacheDir() string {
	if a.Cfg == nil {
		return ""
	}
	return a.Cfg.CacheDir
}

func (a *CopilotArchiver) allVSCodeUserDirs() []string {
	if a.Cfg == nil {
		return nil
	}
	cliRoot := a.Cfg.ProviderPath("copilot")
	if cliRoot == "" {
		return nil
	}
	if os.Getenv("SESSIONDEX_COPILOT_DIR") != "" || os.Getenv("SESSIONDEX_PROVIDERS_DIR") != "" {
		return nil
	}
	defaultRoot := config.DefaultProviderPaths(nil)["copilot"]
	if defaultRoot == "" {
		return nil
	}
	if !sameResolvedPathLoose(cliRoot, defaultRoot) {
		return nil
	}
	home := config.HomeDir()
	dirs := append([]string{}, config.VSCodeUserDirs(home)...)
	dataHome := filepath.Join(home, ".local", "share")
	if os.Getenv("SESSIONDEX_FAKE_HOME") == "" {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			dataHome = xdg
		}
	}
	dirs = append(dirs,
		filepath.Join(dataHome, "code-server", "User"),
		filepath.Join(home, ".vscode-server", "data", "User"),
	)
	out := make([]string, 0, len(dirs))
	seen := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		if !seen[d] && isExistingDir(d) {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

func sameResolvedPathLoose(a, b string) bool {
	resolve := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		if eval, err := filepath.EvalSymlinks(abs); err == nil {
			return eval
		}
		return abs
	}
	return resolve(a) == resolve(b)
}

type vscodeChatGroup struct {
	sid        string
	wsDir      string
	userDir    string
	isEmptyWin bool
	chatFiles  []string
}

func (a *CopilotArchiver) findVSCodeChatGroups() []*vscodeChatGroup {
	var scanRoots []string
	if a.Cfg != nil {
		if cliRoot := a.Cfg.ProviderPath("copilot"); cliRoot != "" && isExistingDir(cliRoot) {
			scanRoots = append(scanRoots, cliRoot)
		}
	}
	scanRoots = append(scanRoots, a.allVSCodeUserDirs()...)

	type groupKey struct {
		wsDir string
		sid   string
	}
	grouped := make(map[groupKey]*vscodeChatGroup)
	var order []groupKey
	seenFiles := make(map[string]bool)

	patterns := []string{
		"chatSessions",
		filepath.Join("*", "chatSessions"),
		filepath.Join("workspaceStorage", "*", "chatSessions"),
		"emptyWindowChatSessions",
		filepath.Join("globalStorage", "emptyWindowChatSessions"),
		filepath.Join("profiles", "*", "workspaceStorage", "*", "chatSessions"),
		filepath.Join("profiles", "*", "globalStorage", "emptyWindowChatSessions"),
	}

	for _, sroot := range scanRoots {
		for _, pat := range patterns {
			for _, ext := range []string{"jsonl", "json"} {
				matches, err := filepath.Glob(filepath.Join(sroot, pat, "*."+ext))
				if err != nil {
					continue
				}
				sort.Strings(matches)
				for _, fpath := range matches {
					if !isRegularFile(fpath) {
						continue
					}
					fkey := fpath
					if abs, err := filepath.Abs(fpath); err == nil {
						fkey = abs
					}
					if eval, err := filepath.EvalSymlinks(fkey); err == nil {
						fkey = eval
					}
					if seenFiles[fkey] {
						continue
					}
					seenFiles[fkey] = true

					base := filepath.Base(fpath)
					sid := strings.TrimSuffix(base, filepath.Ext(base))
					chatDir := filepath.Dir(fpath)
					wsDir := filepath.Dir(chatDir)
					isEmptyWin := filepath.Base(chatDir) == "emptyWindowChatSessions"
					var userDir string
					if isEmptyWin {
						if filepath.Base(wsDir) == "globalStorage" {
							userDir = filepath.Dir(wsDir)
						} else {
							userDir = wsDir
						}
					} else if filepath.Base(filepath.Dir(wsDir)) == "workspaceStorage" {
						userDir = filepath.Dir(filepath.Dir(wsDir))
					} else {
						userDir = wsDir
					}
					gk := groupKey{wsDir: wsDir, sid: sid}
					grp, ok := grouped[gk]
					if !ok {
						grp = &vscodeChatGroup{
							sid:        sid,
							wsDir:      wsDir,
							userDir:    userDir,
							isEmptyWin: isEmptyWin,
						}
						grouped[gk] = grp
						order = append(order, gk)
					}
					grp.chatFiles = append(grp.chatFiles, fpath)
				}
			}
		}
	}

	out := make([]*vscodeChatGroup, 0, len(order))
	for _, k := range order {
		out = append(out, grouped[k])
	}
	return out
}

func (a *CopilotArchiver) findCLISessions() []string {
	if a.Cfg == nil {
		return nil
	}
	cliRoot := a.Cfg.ProviderPath("copilot")
	if cliRoot == "" || !isExistingDir(cliRoot) {
		return nil
	}
	dirs := []string{filepath.Join(cliRoot, "session-state")}
	if filepath.Base(cliRoot) == "session-state" {
		dirs = append(dirs, cliRoot)
	}
	var out []string
	seen := make(map[string]bool)
	for _, d := range dirs {
		if !isExistingDir(d) {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(d, "*", "events.jsonl"))
		if err != nil {
			continue
		}
		sort.Strings(matches)
		for _, ev := range matches {
			if !isRegularFile(ev) {
				continue
			}
			k := ev
			if abs, err := filepath.Abs(ev); err == nil {
				k = abs
			}
			if eval, err := filepath.EvalSymlinks(k); err == nil {
				k = eval
			}
			if !seen[k] {
				seen[k] = true
				out = append(out, ev)
			}
		}
	}
	return out
}

func readVSCDBChatIndex(stateVSCDB, cacheDir string) map[string]any {
	if stateVSCDB == "" || !isRegularFile(stateVSCDB) {
		return nil
	}
	db, err := OpenSQLiteReadonly(stateVSCDB, cacheDir)
	if err != nil {
		return nil
	}
	defer db.Close()
	if !SQLiteTableExists(db, "ItemTable") {
		return nil
	}
	var rawVal any
	if err := db.QueryRow("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").Scan(&rawVal); err != nil || rawVal == nil {
		return nil
	}
	var rawStr string
	switch v := rawVal.(type) {
	case string:
		rawStr = v
	case []byte:
		rawStr = string(v)
	default:
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(rawStr), &doc); err != nil {
		return nil
	}
	return doc
}

func parseCopilotWorkspaceYAML(path string) map[string]string {
	out := make(map[string]string)
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	text := string(provider.StripUTF8BOM(raw))
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		k := strings.TrimSpace(line[:colon])
		v := strings.TrimSpace(line[colon+1:])
		v = strings.Trim(v, `"`)
		v = strings.Trim(v, `'`)
		out[k] = v
	}
	return out
}

func (a *CopilotArchiver) vscodeLockReason(wsDir, stateVSCDB string, opts ArchiveOptions) string {
	lockFile := filepath.Join(wsDir, "vscode.lock")
	if pathExistsAny(lockFile) {
		if IsFileLockHeld(lockFile) {
			return fmt.Sprintf("VS Code vscode.lock flocked in %s", filepath.Base(wsDir))
		}
		if holders := CheckOpenFDsForPaths([]string{lockFile}); len(holders) > 0 {
			return fmt.Sprintf("VS Code vscode.lock open by pids %v", holders)
		}
		rawBytes, err := os.ReadFile(lockFile)
		if err != nil {
			return fmt.Sprintf("VS Code vscode.lock present in %s", filepath.Base(wsDir))
		}
		raw := strings.TrimSpace(string(rawBytes))
		if isAllDigitsStr(raw) {
			if pid, perr := strconv.Atoi(raw); perr == nil && PIDIsAlive(pid) {
				return fmt.Sprintf("VS Code vscode.lock live pid=%s", raw)
			}
			// Dead PID -> stale lock.
		} else if strings.HasPrefix(raw, "{") {
			var obj map[string]any
			if jerr := json.Unmarshal([]byte(raw), &obj); jerr == nil && obj != nil {
				if pid, ok := anyToInt64(obj["pid"]); ok {
					if PIDIsAlive(int(pid)) {
						return fmt.Sprintf("VS Code vscode.lock live pid=%d", pid)
					}
				} else {
					return fmt.Sprintf("VS Code vscode.lock present in %s", filepath.Base(wsDir))
				}
			} else {
				return fmt.Sprintf("VS Code vscode.lock present in %s", filepath.Base(wsDir))
			}
		} else {
			// 0-byte or opaque vscode.lock presence marker -> refuse state.vscdb mutation!
			return fmt.Sprintf("VS Code vscode.lock present in %s", filepath.Base(wsDir))
		}
	}

	if stateVSCDB != "" && isRegularFile(stateVSCDB) && !opts.ForceOnlineSQLite {
		if holders := CheckOpenFDsForPaths([]string{stateVSCDB, stateVSCDB + "-wal"}); len(holders) > 0 {
			return fmt.Sprintf("VS Code state.vscdb open by live process %v", holders)
		}
	}
	return ""
}

func (a *CopilotArchiver) cliIDELockReason(cliRoot string, opts ArchiveOptions) string {
	ideDir := filepath.Join(cliRoot, "ide")
	if !isExistingDir(ideDir) {
		return ""
	}
	matches, err := filepath.Glob(filepath.Join(ideDir, "*.lock"))
	if err != nil {
		return ""
	}
	sort.Strings(matches)
	grace := opts.EffectiveGraceSeconds()
	for _, lf := range matches {
		name := filepath.Base(lf)
		if IsFileLockHeld(lf) {
			return fmt.Sprintf("copilot CLI ide lock flocked: %s", name)
		}
		rawBytes, rerr := os.ReadFile(lf)
		if rerr != nil {
			return fmt.Sprintf("copilot CLI ide lock unreadable: %s", name)
		}
		raw := strings.TrimSpace(string(rawBytes))
		if strings.HasPrefix(raw, "{") {
			var obj map[string]any
			if jerr := json.Unmarshal([]byte(raw), &obj); jerr == nil && obj != nil {
				if pid, ok := anyToInt64(obj["pid"]); ok {
					if PIDIsAlive(int(pid)) {
						return fmt.Sprintf("copilot CLI ide lock live pid=%d (%s)", pid, name)
					}
					continue
				}
			}
		} else if isAllDigitsStr(raw) {
			if pid, perr := strconv.Atoi(raw); perr == nil && PIDIsAlive(pid) {
				return fmt.Sprintf("copilot CLI ide lock live pid=%s (%s)", raw, name)
			}
			continue
		} else {
			var mtimeNS int64
			if st, serr := os.Stat(lf); serr == nil {
				mtimeNS = st.ModTime().UnixNano()
			}
			if raw == "" || IsRecentMTime(mtimeNS, grace) {
				return fmt.Sprintf("copilot CLI ide lock present: %s", name)
			}
		}
	}
	return ""
}

type vscodeChatHeaderMeta struct {
	sessionID string
	creation  int64
	title     string
}

// parseVSCodeChatLossless replays a VS Code chat JSONL patch stream (or JSON
// snapshot) WITHOUT skipping large result lines (only skipping noisy inputState
// draft patches) so archival captures 100% of toolCallResults and usage metadata.
func parseVSCodeChatLossless(path string) (vscodeChatHeaderMeta, []map[string]any) {
	var session map[string]any
	if strings.EqualFold(filepath.Ext(path), ".json") {
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(provider.StripUTF8BOM(raw), &session)
		}
	} else {
		session = make(map[string]any)
		if fh, err := os.Open(path); err == nil {
			r := bufio.NewReaderSize(fh, 64*1024)
			idx := 0
			for {
				line, rerr := r.ReadBytes('\n')
				if len(line) == 0 {
					if rerr != nil {
						break
					}
					break
				}
				if idx == 0 {
					line = provider.StripUTF8BOM(line)
				}
				idx++
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) == 0 {
					if rerr != nil {
						break
					}
					continue
				}
				var op map[string]any
				if err := json.Unmarshal(trimmed, &op); err != nil || op == nil {
					if rerr != nil {
						break
					}
					continue
				}
				kindI64, okKind := anyToInt64(op["kind"])
				if !okKind {
					if rerr != nil {
						break
					}
					continue
				}
				kind := int(kindI64)
				if kind == 0 {
					if val, ok := op["v"].(map[string]any); ok {
						session = val
					}
					if rerr != nil {
						break
					}
					continue
				}
				keys, ok := op["k"].([]any)
				if !ok || len(keys) == 0 {
					if rerr != nil {
						break
					}
					continue
				}
				// Skip noisy inputState draft patches during archival replay.
				if ks, ok := keys[0].(string); ok && ks == "inputState" {
					if rerr != nil {
						break
					}
					continue
				}
				var node any = session
				reached := true
				for _, k := range keys[:len(keys)-1] {
					node = vscodePatchChild(node, k)
					if node == nil {
						reached = false
						break
					}
				}
				if reached {
					last := keys[len(keys)-1]
					val := op["v"]
					switch kind {
					case 1:
						vscodePatchSetChild(node, last, val)
					case 2:
						target := vscodePatchChild(node, last)
						if target == nil {
							if nm, ok := node.(map[string]any); ok {
								if ls, ok := last.(string); ok {
									target = []any{}
									nm[ls] = target
								}
							}
						}
						if list, ok := target.([]any); ok {
							if startI, ok := anyToInt64(op["i"]); ok {
								start := int(startI)
								if start >= 0 && start <= len(list) {
									list = list[:start]
								}
							}
							if addVals, ok := val.([]any); ok {
								list = append(list, addVals...)
							}
							vscodePatchSetChild(node, last, list)
						}
					case 3:
						vscodePatchSetChild(node, last, nil)
					}
				}
				if rerr != nil {
					break
				}
			}
			_ = fh.Close()
		}
	}

	if session == nil {
		session = map[string]any{}
	}
	creation, _ := anyToInt64(session["creationDate"])
	meta := vscodeChatHeaderMeta{
		sessionID: strVal(session["sessionId"]),
		creation:  creation,
		title:     strVal(session["customTitle"]),
	}
	var reqs []map[string]any
	if rawReqs, ok := session["requests"].([]any); ok {
		for _, r := range rawReqs {
			if rm, ok := r.(map[string]any); ok {
				reqs = append(reqs, rm)
			}
		}
	}
	return meta, reqs
}

func vscodePatchChild(value, key any) any {
	switch c := value.(type) {
	case map[string]any:
		if ks, ok := key.(string); ok {
			return c[ks]
		}
	case []any:
		if idxI, ok := anyToInt64(key); ok {
			idx := int(idxI)
			if idx >= 0 && idx < len(c) {
				return c[idx]
			}
		}
	}
	return nil
}

func vscodePatchSetChild(container, key, val any) {
	switch c := container.(type) {
	case map[string]any:
		if ks, ok := key.(string); ok {
			c[ks] = val
		}
	case []any:
		if idxI, ok := anyToInt64(key); ok {
			idx := int(idxI)
			if idx >= 0 && idx < len(c) {
				c[idx] = val
			}
		}
	}
}

func vscodeTextOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		if s, ok := x["value"].(string); ok {
			return s
		}
	}
	return ""
}

func vscodeToolMessageText(item map[string]any) string {
	for _, k := range []string{"pastTenseMessage", "invocationMessage"} {
		if t := vscodeTextOf(item[k]); t != "" {
			return t
		}
	}
	return ""
}

func vscodeMakeTool(item map[string]any) model.ToolCall {
	tsd, _ := item["toolSpecificData"].(map[string]any)
	kind := ""
	if tsd != nil {
		kind, _ = tsd["kind"].(string)
	}
	toolID := firstNonEmptyStr(item["toolId"], kind)
	if toolID == "" {
		toolID = "tool"
	}
	callID := strVal(item["toolCallId"])

	var args any
	switch kind {
	case "terminal":
		cmdStr := ""
		if cmd, ok := tsd["commandLine"].(map[string]any); ok {
			cmdStr = firstNonEmptyStr(cmd["forDisplay"], cmd["original"], cmd["toolEdited"])
		}
		m := map[string]any{"command": cmdStr}
		if cwdObj, ok := tsd["cwd"].(map[string]any); ok {
			if p := firstNonEmptyStr(cwdObj["path"], cwdObj["fsPath"]); p != "" {
				m["cwd"] = p
			}
		}
		args = m
	case "subagent":
		args = map[string]any{
			"prompt":      strVal(tsd["prompt"]),
			"description": strVal(tsd["description"]),
			"name":        strVal(tsd["agentName"]),
		}
	case "input":
		if raw := tsd["rawInput"]; raw != nil {
			args = raw
		} else {
			args = map[string]any{}
		}
	default:
		if text := vscodeToolMessageText(item); text != "" {
			args = text
		}
	}
	if args == nil {
		if fb := vscodeToolMessageText(item); fb != "" {
			args = fb
		}
	}

	var outputParts []string
	isErr := boolVal(item["resultError"])
	if details, ok := item["resultDetails"].(map[string]any); ok {
		if boolVal(details["isError"]) {
			isErr = true
		}
		if out := details["output"]; out != nil {
			if flat := provider.FlattenPromptElement(out); flat != "" {
				outputParts = append(outputParts, flat)
			}
		}
	}
	if kind == "terminal" && tsd != nil {
		var exitCode any
		if st, ok := tsd["terminalCommandState"].(map[string]any); ok {
			exitCode = st["exitCode"]
		}
		if outObj, ok := tsd["terminalCommandOutput"].(map[string]any); ok {
			if s, ok := outObj["text"].(string); ok && s != "" {
				outputParts = append(outputParts, strings.TrimRight(s, "\n"))
			}
		}
		if exitCode != nil {
			if codeI, ok := anyToInt64(exitCode); !ok || codeI != 0 {
				outputParts = append(outputParts, "exit code "+strVal(exitCode))
				isErr = true
			}
		}
	}

	outStr := joinNonEmptyStrings(outputParts, "\n")
	call := model.ToolCall{
		Name:         toolID,
		InputSummary: provider.SummarizeInput(args),
		Input:        args,
		CallID:       callID,
		IsError:      isErr,
	}
	if outStr != "" {
		call.Output = outStr
		call.ResultPreview = model.Truncate(outStr, 500)
	}
	return call
}

func buildVSCodeRequestRecords(
	chatPath string,
	req map[string]any,
	reqIdx int,
	smeta model.SessionMeta,
) []model.MessageRecord {
	var userText string
	switch m := req["message"].(type) {
	case string:
		userText = m
	case map[string]any:
		if s, ok := m["text"].(string); ok {
			userText = s
		} else if parts, ok := m["parts"].([]any); ok {
			var chunks []string
			for _, p := range parts {
				if pm, ok := p.(map[string]any); ok {
					if s, ok := pm["text"].(string); ok && s != "" {
						chunks = append(chunks, s)
					}
				}
			}
			userText = strings.Join(chunks, "\n")
		}
	}

	ts := provider.ParseISOMS(req["timestamp"])
	if ts == 0 {
		ts = smeta.FirstTS
	}
	respTS := provider.ParseISOMS(req["responseTimestamp"])
	modelName := strVal(req["modelId"])

	// Extract response text, reasoning, tools, toolTS.
	var textParts []string
	var reasoningParts []string
	var tools []model.ToolCall
	callIdx := make(map[string]int)
	var toolTS int64

	switch resp := req["response"].(type) {
	case string:
		textParts = append(textParts, resp)
	case []any:
		seenThink := make(map[string]bool)
		for _, rawItem := range resp {
			if s, ok := rawItem.(string); ok {
				if s != "" {
					textParts = append(textParts, s)
				}
				continue
			}
			item, ok := rawItem.(map[string]any)
			if !ok || item == nil {
				continue
			}
			kind, hasKind := item["kind"].(string)
			switch {
			case hasKind && kind == "thinking":
				var val string
				switch v := item["value"].(type) {
				case string:
					val = v
				case []any:
					var ps []string
					for _, sv := range v {
						if s, ok := sv.(string); ok && s != "" {
							ps = append(ps, s)
						}
					}
					val = strings.Join(ps, "\n")
				}
				if val == "" {
					continue
				}
				if tid := strVal(item["id"]); tid != "" {
					if seenThink[tid] {
						continue
					}
					seenThink[tid] = true
				}
				reasoningParts = append(reasoningParts, val)
			case hasKind && kind == "toolInvocationSerialized":
				call := vscodeMakeTool(item)
				if call.CallID != "" {
					if idx, ok := callIdx[call.CallID]; ok {
						if call.InputSummary != "" {
							tools[idx].InputSummary = call.InputSummary
						}
						if call.Input != nil {
							tools[idx].Input = call.Input
						}
						if call.Output != "" {
							tools[idx].Output = call.Output
							tools[idx].ResultPreview = call.ResultPreview
						}
						if call.IsError {
							tools[idx].IsError = true
						}
					} else {
						callIdx[call.CallID] = len(tools)
						tools = append(tools, call)
					}
				} else {
					tools = append(tools, call)
				}
				tsv := item["completedAt"]
				if tsv == nil {
					tsv = item["startedAt"]
				}
				if t := provider.ParseISOMS(tsv); t > toolTS {
					toolTS = t
				}
			case !hasKind || kind == "" || kind == "value" || kind == "markdownContent":
				val, ok := item["value"].(string)
				if !ok {
					if cm, ok2 := item["content"].(map[string]any); ok2 {
						val, ok = cm["value"].(string)
					}
				}
				if ok && val != "" {
					textParts = append(textParts, val)
				}
			}
		}
	}

	text := strings.Join(textParts, "")
	reasoning := strings.Join(reasoningParts, "\n")
	baseLine := (reqIdx + 1) * 10
	var recs []model.MessageRecord

	if strings.TrimSpace(userText) != "" {
		recs = append(recs, model.MessageRecord{
			Agent:     "copilot",
			SessionID: smeta.SessionID,
			TSMs:      ts,
			Role:      "user",
			Text:      userText,
			Locator:   model.NewCopilotChatLocator(chatPath, baseLine, reqIdx, "user"),
			Subagent:  smeta.Subagent,
			Cwd:       smeta.Cwd,
		})
	}

	if text != "" || reasoning != "" || len(tools) > 0 {
		asstTS := ts
		if respTS > asstTS {
			asstTS = respTS
		}
		if toolTS > asstTS {
			asstTS = toolTS
		}

		var usage *model.UsageStats
		if resultObj, ok := req["result"].(map[string]any); ok && resultObj != nil {
			md, _ := resultObj["metadata"].(map[string]any)
			if md == nil {
				md = map[string]any{}
			}
			// 1. Hydrate tool outputs from request.result.metadata.toolCallResults
			//    (Pass 1: direct toolCallId match; Pass 2: toolCallRounds[].toolCalls[].id correlation).
			if tcr, ok := md["toolCallResults"].(map[string]any); ok && len(tcr) > 0 && len(tools) > 0 {
				applyTCR := func(call *model.ToolCall, entry any) {
					if call.Output == "" {
						if flat := provider.FlattenPromptElement(entry); flat != "" {
							call.Output = flat
							call.ResultPreview = model.Truncate(flat, 500)
						}
					}
					if em, ok := entry.(map[string]any); ok && (boolVal(em["isError"]) || boolVal(em["is_error"])) {
						call.IsError = true
					}
				}
				attached := make(map[int]bool, len(tools))
				usedKeys := make(map[string]bool, len(tcr))
				for i := range tools {
					cid := tools[i].CallID
					if cid != "" {
						if entry, exists := tcr[cid]; exists {
							applyTCR(&tools[i], entry)
							attached[i] = true
							usedKeys[cid] = true
						}
					}
				}
				if len(attached) < len(tools) {
					if rounds, ok := md["toolCallRounds"].([]any); ok {
						var roundCalls []map[string]any
						for _, rnd := range rounds {
							rm, ok := rnd.(map[string]any)
							if !ok {
								continue
							}
							tcs, ok := rm["toolCalls"].([]any)
							if !ok {
								continue
							}
							for _, tc := range tcs {
								if tcm, ok := tc.(map[string]any); ok {
									if id, ok := tcm["id"].(string); ok && id != "" {
										roundCalls = append(roundCalls, tcm)
									}
								}
							}
						}
						if len(roundCalls) == len(tools) {
							for idx, rc := range roundCalls {
								if attached[idx] {
									continue
								}
								rcID, _ := rc["id"].(string)
								if entry, exists := tcr[rcID]; exists && !usedKeys[rcID] {
									applyTCR(&tools[idx], entry)
									attached[idx] = true
									usedKeys[rcID] = true
								}
							}
						} else if len(roundCalls) > 0 {
							var unmatchedTools []int
							for idx := range tools {
								if !attached[idx] {
									unmatchedTools = append(unmatchedTools, idx)
								}
							}
							var unmatchedRCs []map[string]any
							for _, rc := range roundCalls {
								rcID, _ := rc["id"].(string)
								if _, exists := tcr[rcID]; exists && !usedKeys[rcID] {
									unmatchedRCs = append(unmatchedRCs, rc)
								}
							}
							if len(unmatchedTools) == len(unmatchedRCs) {
								for i, idx := range unmatchedTools {
									rcID, _ := unmatchedRCs[i]["id"].(string)
									applyTCR(&tools[idx], tcr[rcID])
									attached[idx] = true
									usedKeys[rcID] = true
								}
							} else {
								normTok := func(name string) string {
									s := strings.ToLower(name)
									for _, pref := range []string{"copilot_", "vscode_", "run_in_"} {
										if strings.HasPrefix(s, pref) {
											s = s[len(pref):]
											break
										}
									}
									var b strings.Builder
									for _, r := range s {
										if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
											b.WriteRune(r)
										}
									}
									return b.String()
								}
								compat := func(invName, roundName string) bool {
									a, b := normTok(invName), normTok(roundName)
									if a == "" || b == "" || a == b || strings.Contains(b, a) || strings.Contains(a, b) {
										return true
									}
									aliases := map[string]string{
										"listdirectory":   "listdir",
										"listdir":         "listdirectory",
										"findfiles":       "filesearch",
										"findtextinfiles": "grepsearch",
									}
									return aliases[a] == b
								}
								rcCur := 0
								for _, idx := range unmatchedTools {
									for rcCur < len(unmatchedRCs) {
										rc := unmatchedRCs[rcCur]
										if compat(tools[idx].Name, strVal(rc["name"])) {
											rcID, _ := rc["id"].(string)
											applyTCR(&tools[idx], tcr[rcID])
											attached[idx] = true
											usedKeys[rcID] = true
											rcCur++
											break
										}
										rcCur++
									}
								}
							}
						}
					}
				}
			}
			// 2. Resolve model from result.details or metadata.resolvedModel when empty or copilot/auto.
			if modelName == "" || strings.EqualFold(modelName, "copilot/auto") || strings.EqualFold(modelName, "auto") {
				resolved := strings.TrimSpace(strVal(md["resolvedModel"]))
				if resolved == "" {
					det := resultObj["details"]
					if det == nil || strVal(det) == "" {
						det = md["details"]
					}
					resolved = provider.ResolveModelFromDetails(det)
				}
				if resolved != "" {
					modelName = resolved
				}
			}
			// 3. Capture usage (including completionTokens) from result.usage or metadata.usage.
			uSrc := resultObj["usage"]
			if uSrc == nil {
				uSrc = md["usage"]
			}
			if uSrc == nil {
				uSrc = md
			}
			var costVal *float64
			costRaw := resultObj["cost"]
			if costRaw == nil {
				costRaw = md["cost"]
			}
			if f, ok := positiveFloat(costRaw); ok {
				costVal = Float64Ptr(f)
			}
			usage = provider.ParseUsageDict(uSrc, costVal, BoolPtr(true))
		}

		recs = append(recs, model.MessageRecord{
			Agent:     "copilot",
			SessionID: smeta.SessionID,
			TSMs:      asstTS,
			Role:      "assistant",
			Text:      text,
			Reasoning: reasoning,
			Tools:     tools,
			Locator:   model.NewCopilotChatLocator(chatPath, baseLine+1, reqIdx, "assistant"),
			Subagent:  smeta.Subagent,
			Cwd:       smeta.Cwd,
			Model:     modelName,
			Usage:     usage,
		})
	}

	return recs
}

func (a *CopilotArchiver) DiscoverTrees(opts ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	items := make([]ArchivePlanItem, 0)

	// 1. VS Code Copilot Chat sessions.
	for _, grp := range a.findVSCodeChatGroups() {
		chatFiles := copyStrings(grp.chatFiles)
		sort.Slice(chatFiles, func(i, j int) bool {
			li := 1
			if strings.EqualFold(filepath.Ext(chatFiles[i]), ".jsonl") {
				li = 0
			}
			lj := 1
			if strings.EqualFold(filepath.Ext(chatFiles[j]), ".jsonl") {
				lj = 0
			}
			if li != lj {
				return li < lj
			}
			return chatFiles[i] < chatFiles[j]
		})
		authChat := chatFiles[0]
		hMeta, reqs := parseVSCodeChatLossless(authChat)
		sid := hMeta.sessionID
		if sid == "" {
			sid = grp.sid
		}
		if sessionIDs != nil {
			if _, ok := sessionIDs[sid]; !ok {
				continue
			}
		}

		cwd := provider.WorkspaceCwd(authChat)
		var mtimeMs int64
		if st, err := os.Stat(authChat); err == nil {
			mtimeMs = st.ModTime().UnixMilli()
		}
		firstTS := hMeta.creation
		lastTS := firstTS
		var firstUserMsg string
		for _, req := range reqs {
			for _, tsField := range []string{"timestamp", "responseTimestamp"} {
				if t := provider.ParseISOMS(req[tsField]); t > 0 {
					if firstTS == 0 || t < firstTS {
						firstTS = t
					}
					if t > lastTS {
						lastTS = t
					}
				}
			}
			if firstUserMsg == "" {
				var ut string
				switch m := req["message"].(type) {
				case string:
					ut = m
				case map[string]any:
					if s, ok := m["text"].(string); ok {
						ut = s
					} else if parts, ok := m["parts"].([]any); ok {
						var chunks []string
						for _, p := range parts {
							if pm, ok := p.(map[string]any); ok {
								if s, ok := pm["text"].(string); ok && s != "" {
									chunks = append(chunks, s)
								}
							}
						}
						ut = strings.Join(chunks, " ")
					}
				}
				if cleaned := strings.Join(strings.Fields(ut), " "); cleaned != "" {
					firstUserMsg = model.Truncate(cleaned, 120)
				}
			}
		}
		if firstTS == 0 {
			firstTS = mtimeMs
		}
		if lastTS == 0 || mtimeMs > lastTS {
			lastTS = mtimeMs
		}

		stateVSCDB := filepath.Join(grp.wsDir, "state.vscdb")
		if !isRegularFile(stateVSCDB) && grp.isEmptyWin {
			cand := filepath.Join(grp.userDir, "globalStorage", "state.vscdb")
			if isRegularFile(cand) {
				stateVSCDB = cand
			}
		}
		if !isRegularFile(stateVSCDB) {
			stateVSCDB = ""
		}

		vscdbIdx := readVSCDBChatIndex(stateVSCDB, a.cacheDir())
		var entry map[string]any
		if entries, ok := vscdbIdx["entries"].(map[string]any); ok {
			entry, _ = entries[sid].(map[string]any)
		}
		nativeArch := boolVal(entry["isArchived"])
		title := hMeta.title
		if title == "" {
			title = strVal(entry["title"])
		}
		if title == "" {
			title = firstUserMsg
		}
		if lmd, ok := anyToInt64(entry["lastMessageDate"]); ok && lmd > lastTS {
			lastTS = lmd
		}

		editingDir := filepath.Join(grp.wsDir, "chatEditingSessions", sid)
		if !isExistingDir(editingDir) {
			editingDir = ""
		}
		agentHostDB := filepath.Join(grp.userDir, "globalStorage", "agent-host.db")
		if !isRegularFile(agentHostDB) {
			agentHostDB = ""
		}
		transcriptFile := filepath.Join(grp.userDir, "globalStorage", "github.copilot-chat", "transcripts", sid+".jsonl")
		if !isRegularFile(transcriptFile) {
			transcriptFile = ""
		}

		// Check agent-host.db archived flag if present.
		if !nativeArch && agentHostDB != "" {
			if adb, err := OpenSQLiteReadonly(agentHostDB, a.cacheDir()); err == nil {
				for _, tbl := range []string{"chats_v2", "session_chats"} {
					if !SQLiteTableExists(adb, tbl) {
						continue
					}
					acols := colSet(adb, tbl)
					if !acols["archived"] {
						continue
					}
					idCol := ""
					for _, c := range []string{"chat_id", "session_id", "id", "chat_uri"} {
						if acols[c] {
							idCol = c
							break
						}
					}
					if idCol == "" {
						continue
					}
					var arch int
					if qErr := adb.QueryRow(
						fmt.Sprintf("SELECT archived FROM %s WHERE %s LIKE ? LIMIT 1", quoteSQLiteIdent(tbl), quoteSQLiteIdent(idCol)),
						"%"+sid+"%",
					).Scan(&arch); qErr == nil && arch != 0 {
						nativeArch = true
						break
					}
				}
				_ = adb.Close()
			}
		}

		var est int64
		fps := make(map[string]Fingerprint)
		for _, cf := range chatFiles {
			est += DirSizeBytes(cf)
			if fp, ok := PathFingerprint(cf); ok {
				fps[cf] = fp
			}
		}
		if editingDir != "" {
			est += DirSizeBytes(editingDir)
		}
		if transcriptFile != "" {
			est += DirSizeBytes(transcriptFile)
			if fp, ok := PathFingerprint(transcriptFile); ok {
				fps[transcriptFile] = fp
			}
		}

		items = append(items, ArchivePlanItem{
			Agent:              a.Agent(),
			RootSessionID:      sid,
			SessionIDs:         []string{sid},
			Title:              title,
			Cwd:                cwd,
			FirstTS:            firstTS,
			LastTS:             lastTS,
			EstimatedBytes:     est,
			NativeArchived:     nativeArch,
			OrphanSubagent:     false,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"kind":            "vscode",
				"ws_dir":          grp.wsDir,
				"user_dir":        grp.userDir,
				"is_empty_win":    grp.isEmptyWin,
				"chat_files":      chatFiles,
				"auth_chat":       authChat,
				"editing_dir":     editingDir,
				"state_vscdb":     stateVSCDB,
				"agent_host_db":   agentHostDB,
				"transcript_file": transcriptFile,
			},
		})
	}

	// 2. Copilot CLI sessions (~/.copilot/session-state/<id>/).
	cliRoot := ""
	if a.Cfg != nil {
		cliRoot = a.Cfg.ProviderPath("copilot")
	}
	for _, evPath := range a.findCLISessions() {
		sdir := filepath.Dir(evPath)
		info := parseCopilotWorkspaceYAML(filepath.Join(sdir, "workspace.yaml"))
		sid := info["id"]
		if sid == "" {
			sid = filepath.Base(sdir)
		}
		if sessionIDs != nil {
			if _, ok := sessionIDs[sid]; !ok {
				continue
			}
		}
		var mtimeMs int64
		if st, err := os.Stat(evPath); err == nil {
			mtimeMs = st.ModTime().UnixMilli()
		}
		firstTS := provider.ParseISOMS(info["created_at"])
		if firstTS == 0 {
			firstTS = mtimeMs
		}
		lastTS := provider.ParseISOMS(info["updated_at"])
		if lastTS == 0 {
			lastTS = mtimeMs
		}
		title := info["name"]
		if title == "" {
			title = info["summary"]
		}
		if title == "" {
			title = info["title"]
		}

		var storeDBs []string
		if cliRoot != "" {
			if cdb := filepath.Join(cliRoot, "session-store.db"); isRegularFile(cdb) {
				storeDBs = append(storeDBs, cdb)
			}
		}
		for _, udir := range a.allVSCodeUserDirs() {
			if vdb := filepath.Join(udir, "globalStorage", "github.copilot-chat", "session-store.db"); isRegularFile(vdb) {
				storeDBs = append(storeDBs, vdb)
			}
		}
		if cliRoot != "" {
			if localVDB := filepath.Join(cliRoot, "globalStorage", "github.copilot-chat", "session-store.db"); isRegularFile(localVDB) {
				storeDBs = append(storeDBs, localVDB)
			}
		}
		storeDBs = uniqueOrderedStrings(storeDBs)

		fps := make(map[string]Fingerprint)
		for _, f := range []string{evPath, filepath.Join(sdir, "workspace.yaml")} {
			if fp, ok := PathFingerprint(f); ok {
				fps[f] = fp
			}
		}

		effCLIRoot := cliRoot
		if effCLIRoot == "" {
			effCLIRoot = filepath.Dir(filepath.Dir(sdir))
		}

		items = append(items, ArchivePlanItem{
			Agent:              a.Agent(),
			RootSessionID:      sid,
			SessionIDs:         []string{sid},
			Title:              title,
			Cwd:                info["cwd"],
			FirstTS:            firstTS,
			LastTS:             lastTS,
			EstimatedBytes:     DirSizeBytes(sdir),
			NativeArchived:     false,
			OrphanSubagent:     false,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"kind":              "cli",
				"cli_root":          effCLIRoot,
				"state_dir":         sdir,
				"events_file":       evPath,
				"session_store_dbs": storeDBs,
			},
		})
	}

	return items, nil
}

func (a *CopilotArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	if item == nil {
		return ""
	}
	kind := strVal(item.Meta["kind"])
	grace := opts.EffectiveGraceSeconds()

	switch kind {
	case "vscode":
		wsDir := strVal(item.Meta["ws_dir"])
		vscdb := strVal(item.Meta["state_vscdb"])
		if lockR := a.vscodeLockReason(wsDir, vscdb, opts); lockR != "" {
			return lockR
		}
		watch := metaStringSlice(item.Meta, "chat_files")
		if ed := strVal(item.Meta["editing_dir"]); ed != "" {
			watch = append(watch, ed)
		}
		if len(watch) > 0 && IsRecentMTime(MaxMTimeNS(watch), grace) {
			return fmt.Sprintf("VS Code copilot session modified within %ds grace window", grace)
		}
		return ""

	case "cli":
		cliRoot := strVal(item.Meta["cli_root"])
		if ideR := a.cliIDELockReason(cliRoot, opts); ideR != "" {
			return ideR
		}
		if !opts.ForceOnlineSQLite {
			for _, dbp := range metaStringSlice(item.Meta, "session_store_dbs") {
				if holders := CheckOpenFDsForPaths([]string{dbp, dbp + "-wal"}); len(holders) > 0 {
					return fmt.Sprintf("copilot session-store.db open by live process %v", holders)
				}
			}
		}
		ev := strVal(item.Meta["events_file"])
		if ev != "" && IsRecentMTime(MaxMTimeNS([]string{ev}), grace) {
			return fmt.Sprintf("copilot CLI session modified within %ds grace window", grace)
		}
		return ""
	}
	return ""
}

func (a *CopilotArchiver) CollectTree(item *ArchivePlanItem, opts ArchiveOptions) (*CollectResult, error) {
	kind := strVal(item.Meta["kind"])
	sid := item.RootSessionID
	rawEntries := make([]archive.RawEntry, 0)
	seenRel := make(map[string]bool)

	addEntry := func(entry *archive.RawEntry) {
		if entry == nil || seenRel[entry.Relpath] {
			return
		}
		seenRel[entry.Relpath] = true
		rawEntries = append(rawEntries, *entry)
	}

	if kind == "vscode" {
		wsDir := strVal(item.Meta["ws_dir"])
		authChat := strVal(item.Meta["auth_chat"])
		chatFiles := metaStringSlice(item.Meta, "chat_files")

		// 1. Canonical replay WITH full toolCallResults / completionTokens / resolved model!
		chatMeta, requests := parseVSCodeChatLossless(authChat)
		title := chatMeta.title
		if title == "" {
			title = item.Title
		}
		firstTS := chatMeta.creation
		if firstTS == 0 {
			firstTS = item.FirstTS
		}
		smeta := model.SessionMeta{
			Agent:     a.Agent(),
			SessionID: sid,
			Title:     title,
			Cwd:       item.Cwd,
			FilePath:  authChat,
			FirstTS:   firstTS,
			LastTS:    item.LastTS,
			Sources:   []string{authChat},
		}
		messages := make([]model.MessageRecord, 0)
		rawRefs := make([]map[string]any, 0)
		chatBase := filepath.Base(authChat)
		for reqIdx, req := range requests {
			recs := buildVSCodeRequestRecords(authChat, req, reqIdx, smeta)
			for _, r := range recs {
				if r.TSMs != 0 && r.TSMs > smeta.LastTS {
					smeta.LastTS = r.TSMs
				}
				messages = append(messages, r)
				rawRefs = append(rawRefs, map[string]any{
					"member":        "raw/transcripts.tar.zst",
					"entry":         "chatSessions/" + chatBase,
					"request_index": reqIdx,
				})
			}
		}

		// 2. Raw capture: chatSessions/*.{jsonl,json}.
		for _, cf := range chatFiles {
			if isRegularFile(cf) {
				addEntry(CollectFileEntry(cf, "chatSessions/"+filepath.Base(cf), "transcript", nil))
			}
		}
		for _, metaName := range []string{"workspace.json", "meta.json"} {
			mf := filepath.Join(wsDir, metaName)
			if isRegularFile(mf) {
				addEntry(CollectFileEntry(mf, metaName, "transcript", nil))
			}
		}
		if ed := strVal(item.Meta["editing_dir"]); ed != "" && isExistingDir(ed) {
			for _, e := range CollectDirEntries(ed, "chatEditingSessions/"+sid, "sidecar", nil) {
				eCopy := e
				addEntry(&eCopy)
			}
		}
		if tr := strVal(item.Meta["transcript_file"]); tr != "" && isRegularFile(tr) {
			addEntry(CollectFileEntry(tr, "transcripts/"+sid+".jsonl", "transcript", nil))
		}

		// Extracted state.vscdb entries.
		if vscdb := strVal(item.Meta["state_vscdb"]); vscdb != "" && isRegularFile(vscdb) {
			idxDoc := readVSCDBChatIndex(vscdb, a.cacheDir())
			if entries, ok := idxDoc["entries"].(map[string]any); ok {
				if ent, exists := entries[sid]; exists {
					if data, merr := marshalPrettyJSON(map[string]any{
						"session_id": sid,
						"entry":      ent,
					}); merr == nil {
						addEntry(&archive.RawEntry{
							Relpath:  "vscdb/chat_session_index.json",
							Data:     data,
							Category: "transcript",
						})
					}
				}
			}
		}

		// Extracted agent-host.db rows if present.
		if ahDB := strVal(item.Meta["agent_host_db"]); ahDB != "" && isRegularFile(ahDB) {
			if adb, err := OpenSQLiteReadonly(ahDB, a.cacheDir()); err == nil {
				for _, tbl := range []string{
					"sessions",
					"sessions_v2",
					"session_chats",
					"chats_v2",
					"session_chat_state",
					"chat_row_mirror",
				} {
					if !SQLiteTableExists(adb, tbl) {
						continue
					}
					acols := colSet(adb, tbl)
					var idCols []string
					for _, c := range []string{"chat_id", "session_id", "id", "chat_uri", "session_uri"} {
						if acols[c] {
							idCols = append(idCols, c)
						}
					}
					if len(idCols) == 0 {
						continue
					}
					clauses := make([]string, len(idCols))
					params := make([]any, len(idCols))
					for i, c := range idCols {
						clauses[i] = quoteSQLiteIdent(c) + " LIKE ?"
						params[i] = "%" + sid + "%"
					}
					data, cnt, derr := SQLiteDumpTableJSONL(adb, tbl, strings.Join(clauses, " OR "), params...)
					if derr == nil && cnt > 0 {
						addEntry(&archive.RawEntry{
							Relpath:  "agent_host/" + tbl + ".jsonl",
							Data:     data,
							Category: "transcript",
						})
					}
				}
				_ = adb.Close()
			}
		}

		return &CollectResult{
			Sessions: []archive.CanonicalSessionInput{
				{Meta: smeta, Messages: messages, RawRefs: rawRefs},
			},
			RawEntries:        rawEntries,
			ExcludedRedundant: []string{"commandEmbeddings.json", "settingEmbeddings.json"},
			NativeArchived:    item.NativeArchived,
			OrphanSubagent:    false,
			IncludeNativeDB:   false,
			Restorable:        true,
			RestoreSpec: map[string]any{
				"agent":           a.Agent(),
				"copilot_kind":    "vscode",
				"root_session_id": sid,
				"ws_hash":         filepath.Base(wsDir),
				"is_empty_win":    boolVal(item.Meta["is_empty_win"]),
				"source_ws_dir":   wsDir,
			},
		}, nil
	}

	// Copilot CLI.
	sdir := strVal(item.Meta["state_dir"])
	evFile := strVal(item.Meta["events_file"])
	smeta := model.SessionMeta{
		Agent:     a.Agent(),
		SessionID: sid,
		Title:     item.Title,
		Cwd:       item.Cwd,
		FilePath:  evFile,
		FirstTS:   item.FirstTS,
		LastTS:    item.LastTS,
		Sources:   []string{evFile},
	}

	cpProv := provider.NewCopilotProvider(strVal(item.Meta["cli_root"]))
	parsed, err := cpProv.IterMessages(smeta, true)
	if err != nil {
		return nil, err
	}
	messages := make([]model.MessageRecord, 0, len(parsed))
	rawRefs := make([]map[string]any, 0, len(parsed))
	for _, mwr := range parsed {
		messages = append(messages, mwr.Record)
		rawRefs = append(rawRefs, map[string]any{
			"member": "raw/transcripts.tar.zst",
			"entry":  fmt.Sprintf("session-state/%s/events.jsonl", sid),
			"line":   mwr.Record.Locator.Line,
		})
	}

	// Collect entire session-state/<id>/ directory.
	prefix := fmt.Sprintf("session-state/%s/", sid)
	for _, entry := range CollectDirEntries(sdir, "session-state/"+sid, "sidecar", nil) {
		subRel := strings.TrimPrefix(entry.Relpath, prefix)
		if subRel == "workspace.yaml" || subRel == "events.jsonl" {
			entry.Category = "transcript"
		}
		eCopy := entry
		addEntry(&eCopy)
	}

	// Extract session-store.db rows if present.
	for _, dbp := range metaStringSlice(item.Meta, "session_store_dbs") {
		if !isRegularFile(dbp) {
			continue
		}
		sdb, serr := OpenSQLiteReadonly(dbp, a.cacheDir())
		if serr != nil {
			continue
		}
		if ddl, derr := SQLiteDumpDDL(sdb, nil); derr == nil {
			addEntry(&archive.RawEntry{
				Relpath:  "session_store/ddl.json",
				Data:     ddl,
				Category: "transcript",
			})
		}
		for _, spec := range []struct{ tbl, col string }{
			{"sessions", "id"},
			{"turns", "session_id"},
			{"checkpoints", "session_id"},
			{"session_files", "session_id"},
			{"session_refs", "session_id"},
		} {
			if SQLiteTableExists(sdb, spec.tbl) && colSet(sdb, spec.tbl)[spec.col] {
				data, cnt, derr := SQLiteDumpTableJSONL(sdb, spec.tbl, quoteSQLiteIdent(spec.col)+" = ?", sid)
				if derr == nil && cnt > 0 {
					addEntry(&archive.RawEntry{
						Relpath:  "session_store/" + spec.tbl + ".jsonl",
						Data:     data,
						Category: "transcript",
					})
				}
			}
		}
		_ = sdb.Close()
		break
	}

	return &CollectResult{
		Sessions: []archive.CanonicalSessionInput{
			{Meta: smeta, Messages: messages, RawRefs: rawRefs},
		},
		RawEntries:        rawEntries,
		ExcludedRedundant: []string{"logs/process-*.log"},
		NativeArchived:    false,
		OrphanSubagent:    false,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":           a.Agent(),
			"copilot_kind":    "cli",
			"root_session_id": sid,
		},
	}, nil
}

func (a *CopilotArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	purgedRoots := make([]string, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)

	vscdbRemovals := make(map[string]map[string]bool)
	agentHostRemovals := make(map[string]map[string]bool)
	cliStoreRemovals := make(map[string]map[string]bool)

	addToSet := func(m map[string]map[string]bool, key, sid string) {
		if m[key] == nil {
			m[key] = make(map[string]bool)
		}
		m[key][sid] = true
	}

	for i := range items {
		item := items[i]
		sid := item.RootSessionID
		if reason := a.CheckActive(&item, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				Agent:         a.Agent(),
				RootSessionID: sid,
				Reason:        reason,
			})
			continue
		}

		switch strVal(item.Meta["kind"]) {
		case "vscode":
			wsDir := strVal(item.Meta["ws_dir"])
			vscdb := strVal(item.Meta["state_vscdb"])
			// Double-check vscode.lock strictly before ANY mutation!
			if lockR := a.vscodeLockReason(wsDir, vscdb, opts); lockR != "" {
				skipped = append(skipped, PurgeSkipItem{
					Agent:         a.Agent(),
					RootSessionID: sid,
					Reason:        lockR,
				})
				continue
			}

			// Delete chatSessions/<id>.{jsonl,json} (NEVER workspace.json / meta.json!).
			for _, cf := range metaStringSlice(item.Meta, "chat_files") {
				SafeUnlink(cf)
			}
			if ed := strVal(item.Meta["editing_dir"]); ed != "" {
				_ = SafeRmtree(ed)
			}
			if tr := strVal(item.Meta["transcript_file"]); tr != "" {
				SafeUnlink(tr)
			}
			if vscdb != "" && isRegularFile(vscdb) {
				addToSet(vscdbRemovals, vscdb, sid)
			}
			if ah := strVal(item.Meta["agent_host_db"]); ah != "" && isRegularFile(ah) {
				addToSet(agentHostRemovals, ah, sid)
			}
			purgedRoots = append(purgedRoots, sid)

		case "cli":
			if sdir := strVal(item.Meta["state_dir"]); sdir != "" {
				_ = SafeRmtree(sdir)
			}
			for _, dbp := range metaStringSlice(item.Meta, "session_store_dbs") {
				if isRegularFile(dbp) {
					addToSet(cliStoreRemovals, dbp, sid)
				}
			}
			purgedRoots = append(purgedRoots, sid)
		}
	}

	// Atomic batch update of VS Code state.vscdb ItemTable JSON.
	for vscdb, sids := range vscdbRemovals {
		db, err := OpenSQLiteReadWrite(vscdb, 10000)
		if err != nil {
			continue
		}
		if SQLiteTableExists(db, "ItemTable") {
			_ = withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
				var rawVal any
				if qErr := q.QueryRow("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").Scan(&rawVal); qErr == nil && rawVal != nil {
					rawStr := sqliteAnyToString(rawVal)
					var doc map[string]any
					if json.Unmarshal([]byte(rawStr), &doc) == nil && doc != nil {
						if entries, ok := doc["entries"].(map[string]any); ok {
							changed := false
							for sid := range sids {
								if _, exists := entries[sid]; exists {
									delete(entries, sid)
									changed = true
								}
							}
							if changed {
								if newVal, merr := marshalCompactJSONBytes(doc); merr == nil {
									_, _ = q.Exec(
										"UPDATE ItemTable SET value = ? WHERE key = 'chat.ChatSessionStore.index'",
										string(newVal),
									)
								}
							}
						}
					}
				}

				// Also clean agentSessions.state.cache if present.
				var rawA any
				if qErr := q.QueryRow("SELECT value FROM ItemTable WHERE key = 'agentSessions.state.cache'").Scan(&rawA); qErr == nil && rawA != nil {
					rawAStr := sqliteAnyToString(rawA)
					var adoc any
					if json.Unmarshal([]byte(rawAStr), &adoc) == nil && adoc != nil {
						changedA := false
						switch typed := adoc.(type) {
						case map[string]any:
							for k := range typed {
								for sid := range sids {
									if strings.Contains(k, sid) {
										delete(typed, k)
										changedA = true
										break
									}
								}
							}
						case []any:
							newList := make([]any, 0, len(typed))
							for _, x := range typed {
								match := false
								if xm, ok := x.(map[string]any); ok {
									for sid := range sids {
										for _, field := range []string{"id", "sessionId", "resource"} {
											if strings.Contains(strVal(xm[field]), sid) {
												match = true
												break
											}
										}
										if match {
											break
										}
									}
								}
								if !match {
									newList = append(newList, x)
								}
							}
							if len(newList) != len(typed) {
								adoc = newList
								changedA = true
							}
						}
						if changedA {
							if newVal, merr := marshalCompactJSONBytes(adoc); merr == nil {
								_, _ = q.Exec(
									"UPDATE ItemTable SET value = ? WHERE key = 'agentSessions.state.cache'",
									string(newVal),
								)
							}
						}
					}
				}
				return nil
			})
		}
		_ = db.Close()
	}

	// Clean agent-host.db rows if present.
	for ahDB, sids := range agentHostRemovals {
		db, err := OpenSQLiteReadWrite(ahDB, 10000)
		if err != nil {
			continue
		}
		_, _ = db.Exec("PRAGMA foreign_keys = ON")
		sidList := sortedMapKeys(sids)
		_ = withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
			for _, tbl := range []string{
				"chat_row_mirror",
				"session_chat_state",
				"chats_v2",
				"session_chats",
				"sessions_v2",
				"sessions",
			} {
				if !SQLiteTableExists(q, tbl) {
					continue
				}
				cols := colSet(q, tbl)
				var idCols []string
				for _, c := range []string{"chat_id", "session_id", "id", "chat_uri", "session_uri"} {
					if cols[c] {
						idCols = append(idCols, c)
					}
				}
				for _, sid := range sidList {
					for _, col := range idCols {
						_, _ = q.Exec(
							fmt.Sprintf("DELETE FROM %s WHERE %s LIKE ?", quoteSQLiteIdent(tbl), quoteSQLiteIdent(col)),
							"%"+sid+"%",
						)
					}
				}
			}
			return nil
		})
		_ = db.Close()
	}

	// FK-ordered delete from Copilot CLI session-store.db (children before sessions!).
	for storeDB, sids := range cliStoreRemovals {
		slist := sortedMapKeys(sids)
		db, err := OpenSQLiteReadWrite(storeDB, 10000)
		if err != nil {
			return nil, err
		}
		stErr := func() error {
			defer db.Close()
			if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
				return err
			}
			return withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
				for i := 0; i < len(slist); i += 400 {
					end := i + 400
					if end > len(slist) {
						end = len(slist)
					}
					chunk := slist[i:end]
					ph := sqlPlaceholders(len(chunk))
					cArgs := stringArgs(chunk)
					for _, spec := range []struct{ tbl, col string }{
						{"search_index", "session_id"},
						{"turns", "session_id"},
						{"checkpoints", "session_id"},
						{"session_files", "session_id"},
						{"session_refs", "session_id"},
						{"sessions", "id"},
					} {
						if SQLiteTableExists(q, spec.tbl) {
							if _, err := q.Exec(
								fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)", quoteSQLiteIdent(spec.tbl), quoteSQLiteIdent(spec.col), ph),
								cArgs...,
							); err != nil {
								return err
							}
						}
					}
				}
				return nil
			})
		}()
		if stErr != nil {
			return nil, stErr
		}
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedRoots,
		Skipped:       skipped,
		RemovedCount:  len(purgedRoots),
	}, nil
}

func (a *CopilotArchiver) RestoreBundle(
	manifest *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	rm := LoadExtractedRawManifest(rawDir)
	var copilotKind, wsHash, sourceWSDir string
	if rm != nil && rm.RestoreSpec != nil {
		copilotKind = strVal(rm.RestoreSpec["copilot_kind"])
		wsHash = strVal(rm.RestoreSpec["ws_hash"])
		sourceWSDir = strVal(rm.RestoreSpec["source_ws_dir"])
	}
	if wsHash == "" {
		wsHash = "restored"
	}
	if copilotKind == "" {
		rootID := ""
		if manifest != nil {
			rootID = manifest.RootSessionID
		}
		if FindExtractedFile(rawDir, fmt.Sprintf("session-state/%s/events.jsonl", rootID)) != "" {
			copilotKind = "cli"
		} else {
			copilotKind = "vscode"
		}
	}

	restored := make([]string, 0)

	if copilotKind == "vscode" {
		var wsDest string
		if opts.TargetRoot != "" {
			if isExistingDir(filepath.Join(opts.TargetRoot, "chatSessions")) ||
				isRegularFile(filepath.Join(opts.TargetRoot, "state.vscdb")) ||
				isRegularFile(filepath.Join(opts.TargetRoot, "workspace.json")) ||
				isRegularFile(filepath.Join(opts.TargetRoot, "meta.json")) {
				wsDest = opts.TargetRoot
			} else {
				wsDest = filepath.Join(opts.TargetRoot, "workspaceStorage", wsHash)
			}
		} else if sourceWSDir != "" {
			wsDest = sourceWSDir
		} else if a.Cfg != nil && a.Cfg.ProviderPath("copilot") != "" {
			wsDest = filepath.Join(a.Cfg.ProviderPath("copilot"), "workspaceStorage", wsHash)
		} else {
			return nil, model.NewArchiveError("no target root for copilot vscode restore")
		}

		// Refuse state.vscdb mutation if vscode.lock active!
		vscdb := filepath.Join(wsDest, "state.vscdb")
		checkVSCDB := ""
		if isRegularFile(vscdb) {
			checkVSCDB = vscdb
		}
		if lockR := a.vscodeLockReason(wsDest, checkVSCDB, DefaultArchiveOptions()); lockR != "" {
			return nil, model.NewArchiveActiveSessionError(lockR)
		}

		if err := os.MkdirAll(wsDest, 0o755); err != nil {
			return nil, err
		}
		for _, ef := range IterExtractedFiles(rawDir, "") {
			if strings.HasPrefix(ef.Relpath, "vscdb/") || strings.HasPrefix(ef.Relpath, "agent_host/") {
				continue
			}
			if ef.Relpath == "workspace.json" || ef.Relpath == "meta.json" {
				dst := filepath.Join(wsDest, ef.Relpath)
				if !pathExistsAny(dst) {
					if err := CopyRestoredFile(ef.AbsPath, dst, true); err != nil {
						return nil, err
					}
					restored = append(restored, dst)
				}
				continue
			}
			dst := filepath.Join(wsDest, filepath.FromSlash(ef.Relpath))
			if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
				return nil, err
			}
			restored = append(restored, dst)
		}

		// Upsert chat.ChatSessionStore.index entry back into state.vscdb.
		if vscSlice := FindExtractedFile(rawDir, "vscdb/chat_session_index.json"); vscSlice != "" && isRegularFile(vscdb) {
			if rawSlice, rerr := os.ReadFile(vscSlice); rerr == nil {
				var sdoc map[string]any
				if json.Unmarshal(rawSlice, &sdoc) == nil && sdoc != nil {
					rsid := strVal(sdoc["session_id"])
					rentry, okEnt := sdoc["entry"].(map[string]any)
					if rsid != "" && okEnt {
						if db, derr := OpenSQLiteReadWrite(vscdb, 10000); derr == nil {
							if SQLiteTableExists(db, "ItemTable") {
								_ = withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
									var rawVal any
									var idoc map[string]any
									if qErr := q.QueryRow("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").Scan(&rawVal); qErr == nil && rawVal != nil {
										_ = json.Unmarshal([]byte(sqliteAnyToString(rawVal)), &idoc)
									}
									if idoc == nil {
										idoc = map[string]any{"version": 1, "entries": map[string]any{}}
									}
									entries, ok := idoc["entries"].(map[string]any)
									if !ok || entries == nil {
										entries = make(map[string]any)
										idoc["entries"] = entries
									}
									entries[rsid] = rentry
									if newVal, merr := marshalCompactJSONBytes(idoc); merr == nil {
										_, _ = q.Exec(
											"INSERT OR REPLACE INTO ItemTable(key, value) VALUES('chat.ChatSessionStore.index', ?)",
											string(newVal),
										)
									}
									return nil
								})
								restored = append(restored, vscdb)
							}
							_ = db.Close()
						}
					}
				}
			}
		}

		return &RestoreBundleResult{
			RestoredPaths: restored,
			TargetRoot:    wsDest,
			Extra:         map[string]any{"copilot_kind": "vscode"},
		}, nil
	}

	// Copilot CLI restore.
	dest := opts.TargetRoot
	if dest == "" && a.Cfg != nil {
		dest = a.Cfg.ProviderPath("copilot")
	}
	if dest == "" {
		return nil, model.NewArchiveError("no target root for copilot CLI restore")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	for _, ef := range IterExtractedFiles(rawDir, "") {
		if strings.HasPrefix(ef.Relpath, "session_store/") {
			continue
		}
		dst := filepath.Join(dest, filepath.FromSlash(ef.Relpath))
		if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
			return nil, err
		}
		restored = append(restored, dst)
	}

	// Restore session-store.db rows (parent `sessions` before children!).
	storeDB := filepath.Join(dest, "session-store.db")
	sessDump := FindExtractedFile(rawDir, "session_store/sessions.jsonl")
	ddlFile := FindExtractedFile(rawDir, "session_store/ddl.json")
	if sessDump != "" && (isRegularFile(storeDB) || ddlFile != "") {
		db, err := OpenSQLiteReadWrite(storeDB, 10000)
		if err != nil {
			return nil, err
		}
		sErr := func() error {
			defer db.Close()
			if ddlFile != "" {
				if ddlBytes, rerr := os.ReadFile(ddlFile); rerr == nil {
					_ = SQLiteApplyDDL(db, ddlBytes)
				}
			}
			if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
				return err
			}
			return withSQLiteImmediateTx(db, func(q SQLiteQuerier) error {
				for _, tbl := range []string{"sessions", "turns", "checkpoints", "session_files", "session_refs"} {
					tf := FindExtractedFile(rawDir, "session_store/"+tbl+".jsonl")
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
		if sErr != nil {
			return nil, sErr
		}
		restored = append(restored, storeDB)
	}

	return &RestoreBundleResult{
		RestoredPaths: restored,
		TargetRoot:    dest,
		Extra:         map[string]any{"copilot_kind": "cli"},
	}, nil
}

func sqliteAnyToString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return strVal(v)
	}
}

func marshalCompactJSONBytes(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
