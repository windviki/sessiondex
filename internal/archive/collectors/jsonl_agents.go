package collectors

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

var (
	sha256HexRe  = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	kimiFileIDRe = regexp.MustCompile(`\bf_[0-9a-fA-F-]{8,64}\b`)
	dshVerRe     = regexp.MustCompile(`^session(?:\.v(\d+))?\.jsonl(\.zstd)?$`)

	// Protected project-level names in Claude projects/* that MUST NEVER be
	// treated as session IDs or deleted.
	claudeProtectedNames = map[string]bool{
		"memory":              true,
		".session-aliases":    true,
		"sessions-index.json": true,
		".":                   true,
		"..":                  true,
	}
)

func init() {
	RegisterArchiver("claude", NewClaudeArchiver)
	RegisterArchiver("qoder", NewQoderArchiver)
	RegisterArchiver("kimi", NewKimiArchiver)
	RegisterArchiver("dsh", NewDshArchiver)
}

// ---------------------------------------------------------------------------
// Shared Helpers for Claude-Style Transcripts (Claude Code & Qoder)
// ---------------------------------------------------------------------------

type claudeToolUseRef struct {
	id  string
	idx int
}

type claudeToolResultRef struct {
	id      string
	text    string
	isError bool
}

func parseClaudeLineFull(
	raw []byte,
	agent, srcPath string,
	lineNo int,
	session model.SessionMeta,
) (*model.MessageRecord, []claudeToolUseRef, []claudeToolResultRef, string) {
	if lineNo == 1 {
		raw = provider.StripUTF8BOM(raw)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil || rec == nil {
		return nil, nil, nil, ""
	}
	rtype, _ := rec["type"].(string)
	if rtype != "user" && rtype != "assistant" {
		return nil, nil, nil, ""
	}
	msg, _ := rec["message"].(map[string]any)
	if msg == nil {
		return nil, nil, nil, ""
	}
	role, _ := msg["role"].(string)
	if role == "" {
		role = rtype
	}

	var texts []string
	var reasoning []string
	var tools []model.ToolCall
	var toolResults []map[string]any
	var uses []claudeToolUseRef
	var results []claudeToolResultRef

	switch c := msg["content"].(type) {
	case string:
		texts = append(texts, c)
	case []any:
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok || block == nil {
				continue
			}
			switch strVal(block["type"]) {
			case "text":
				if s, ok := block["text"].(string); ok {
					texts = append(texts, s)
				}
			case "thinking":
				if s, ok := block["thinking"].(string); ok {
					reasoning = append(reasoning, s)
				}
			case "tool_use":
				callID := strVal(block["id"])
				rawInput := block["input"]
				call := model.ToolCall{
					Name:         strVal(block["name"]),
					InputSummary: provider.SummarizeInput(rawInput),
					Input:        rawInput,
					CallID:       callID,
				}
				tools = append(tools, call)
				uses = append(uses, claudeToolUseRef{id: callID, idx: len(tools) - 1})
			case "tool_result":
				var text string
				switch pv := block["content"].(type) {
				case []any:
					parts := make([]string, 0, len(pv))
					for _, sub := range pv {
						if sm, ok := sub.(map[string]any); ok {
							parts = append(parts, strVal(sm["text"]))
						}
					}
					text = strings.Join(parts, "\n")
				case nil:
					text = ""
				default:
					text = strVal(pv)
				}
				isErr := boolVal(block["is_error"])
				results = append(results, claudeToolResultRef{
					id:      strVal(block["tool_use_id"]),
					text:    text,
					isError: isErr,
				})
				toolResults = append(toolResults, map[string]any{
					"tool_use_id": block["tool_use_id"],
					"preview":     model.Truncate(text, 500),
					"is_error":    isErr,
				})
			}
		}
	}

	isSub := boolVal(rec["isSidechain"]) || session.Subagent
	subID := ""
	if isSub {
		if rawAID, ok := rec["agentId"].(string); ok && rawAID != "" {
			subID = rawAID
		} else {
			base := filepath.Base(srcPath)
			subID = strings.TrimSuffix(base, filepath.Ext(base))
		}
	}

	var usage *model.UsageStats
	dedupKey := ""
	if role == "assistant" || rtype == "assistant" {
		topCost := rec["costUSD"]
		if topCost == nil {
			topCost = rec["cost_usd"]
		}
		var costVal *float64
		if f, ok := positiveFloat(topCost); ok {
			costVal = Float64Ptr(f)
		}
		usage = provider.ParseUsageDict(msg["usage"], costVal, BoolPtr(false))
		dedupKey = strVal(msg["id"])
		if dedupKey == "" {
			dedupKey = strVal(rec["requestId"])
		}
	}

	sid := strVal(rec["sessionId"])
	if sid == "" {
		sid = session.SessionID
	}
	tsMS := provider.ParseISOMS(rec["timestamp"])
	if tsMS == 0 {
		tsMS = session.FirstTS
	}
	effRole := role
	if effRole != "user" && effRole != "assistant" {
		effRole = rtype
	}
	cwd := strVal(rec["cwd"])
	if cwd == "" {
		cwd = session.Cwd
	}
	modelName := strVal(msg["model"])
	if modelName == "" {
		modelName = strVal(rec["model"])
	}

	record := &model.MessageRecord{
		Agent:       agent,
		SessionID:   sid,
		TSMs:        tsMS,
		Role:        effRole,
		Text:        joinNonEmptyStrings(texts, "\n"),
		Reasoning:   joinNonEmptyStrings(reasoning, "\n"),
		Tools:       tools,
		ToolResults: toolResults,
		Locator:     model.NewJSONLLocator(srcPath, lineNo),
		Subagent:    isSub,
		SubagentID:  subID,
		Cwd:         cwd,
		Model:       modelName,
		Usage:       usage,
	}
	return record, uses, results, dedupKey
}

func dedupClaudeUsage(record *model.MessageRecord, dedupKey string, owners map[string]*model.MessageRecord) {
	if dedupKey == "" || record.Usage == nil {
		return
	}
	if prev, ok := owners[dedupKey]; ok {
		prevU := prev.Usage
		if prevU != nil && (prevU.OutputTokens > record.Usage.OutputTokens ||
			(prevU.OutputTokens == record.Usage.OutputTokens && prevU.TotalTokens() > record.Usage.TotalTokens())) {
			record.Usage = nil
			return
		}
		prev.Usage = nil
		owners[dedupKey] = record
		return
	}
	owners[dedupKey] = record
}

func hasPathPart(relPath, part string) bool {
	for _, p := range strings.Split(filepath.ToSlash(relPath), "/") {
		if p == part {
			return true
		}
	}
	return false
}

func scanClaudeStyleTranscripts(
	agent, root, sessionID string,
	transcriptFiles []string,
	orphanSubagent bool,
) (model.SessionMeta, []model.MessageRecord, []map[string]any, []map[string]any, string) {
	projects := filepath.Join(root, "projects")
	var title, cwd, forkedFrom string
	var hasCustomTitle bool
	var firstTS, lastTS int64

	var allMessages []model.MessageRecord
	var allRawRefs []map[string]any
	var allExtra []map[string]any

	isSubPath := func(p string) bool {
		rel, err := filepath.Rel(projects, p)
		if err != nil {
			rel = p
		}
		return hasPathPart(rel, "subagents")
	}

	ordered := copyStrings(transcriptFiles)
	sort.Slice(ordered, func(i, j int) bool {
		si, sj := isSubPath(ordered[i]), isSubPath(ordered[j])
		if si != sj {
			return !si && sj // main transcripts before subagents
		}
		return ordered[i] < ordered[j]
	})

	primaryFile := ""
	if len(ordered) > 0 {
		primaryFile = ordered[0]
	}

	type pendingEntry struct {
		rec    *model.MessageRecord
		rawObj map[string]any
		lineNo int
	}
	type callRef struct {
		rec *model.MessageRecord
		idx int
	}

	for _, src := range ordered {
		relToRoot := filepath.Base(src)
		if rel, err := filepath.Rel(root, src); err == nil {
			relToRoot = filepath.ToSlash(rel)
		}
		isSub := isSubPath(src)
		localMeta := model.SessionMeta{
			Agent:     agent,
			SessionID: sessionID,
			Cwd:       cwd,
			FilePath:  src,
			Subagent:  isSub,
		}
		calls := make(map[string]callRef)
		usageOwners := make(map[string]*model.MessageRecord)
		var pending []pendingEntry

		fh, err := os.Open(src)
		if err != nil {
			continue
		}
		reader := bufio.NewReaderSize(fh, 64*1024)
		lineNo := 0
		for {
			raw, readErr := reader.ReadBytes('\n')
			if len(raw) == 0 && errors.Is(readErr, io.EOF) {
				break
			}
			lineNo++
			clean := raw
			if lineNo == 1 {
				clean = provider.StripUTF8BOM(clean)
			}
			var rawObj map[string]any
			if jerr := json.Unmarshal(clean, &rawObj); jerr == nil && rawObj != nil {
				rtype := strVal(rawObj["type"])
				if !isSub {
					if rtype == "custom-title" {
						ct := firstNonEmptyStr(rawObj["customTitle"], rawObj["title"])
						if strings.TrimSpace(ct) != "" {
							title = strings.TrimSpace(ct)
							hasCustomTitle = true
						}
					} else if rtype == "ai-title" && !hasCustomTitle {
						at := firstNonEmptyStr(rawObj["aiTitle"], rawObj["title"])
						if strings.TrimSpace(at) != "" {
							title = strings.TrimSpace(at)
						}
					}
					if fork, ok := rawObj["forkedFrom"].(map[string]any); ok && forkedFrom == "" {
						if fsid := strVal(fork["sessionId"]); fsid != "" {
							forkedFrom = fsid
						}
					}
					if rtype == "workspace-directories" && cwd == "" {
						if dirs, ok := rawObj["directories"].([]any); ok && len(dirs) > 0 {
							if d0, ok := dirs[0].(string); ok && d0 != "" {
								cwd = d0
							}
						}
					}
				}

				rec, uses, results, dedupKey := parseClaudeLineFull(clean, agent, src, lineNo, localMeta)
				if rec != nil {
					for _, u := range uses {
						if u.id != "" {
							calls[u.id] = callRef{rec: rec, idx: u.idx}
						}
					}
				}
				for _, res := range results {
					if cref, ok := calls[res.id]; ok && cref.rec != nil && cref.idx < len(cref.rec.Tools) {
						call := &cref.rec.Tools[cref.idx]
						if res.text != "" {
							call.Output = res.text
							call.ResultPreview = model.Truncate(res.text, 500)
						}
						if res.isError {
							call.IsError = true
						}
					}
				}
				if rec != nil {
					dedupClaudeUsage(rec, dedupKey, usageOwners)
					if rec.Cwd != "" && cwd == "" {
						cwd = rec.Cwd
					}
					if rec.TSMs > 0 {
						if firstTS == 0 || rec.TSMs < firstTS {
							firstTS = rec.TSMs
						}
						if rec.TSMs > lastTS {
							lastTS = rec.TSMs
						}
					}
					pending = append(pending, pendingEntry{rec: rec, rawObj: rawObj, lineNo: lineNo})
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				break
			}
		}
		_ = fh.Close()

		for _, pe := range pending {
			if pe.rec.Cwd == "" && cwd != "" {
				pe.rec.Cwd = cwd
			}
			allMessages = append(allMessages, *pe.rec)
			allRawRefs = append(allRawRefs, map[string]any{
				"member": "raw/transcripts.tar.zst",
				"entry":  relToRoot,
				"line":   pe.lineNo,
			})
			extra := make(map[string]any)
			for _, key := range []string{"uuid", "parentUuid", "logicalParentUuid", "gitBranch", "isSidechain", "agentId"} {
				if v, ok := pe.rawObj[key]; ok && v != nil {
					extra[key] = v
				}
			}
			if v, ok := pe.rawObj["toolUseResult"]; ok && v != nil {
				extra["has_tool_use_result"] = true
			}
			if msgObj, ok := pe.rawObj["message"].(map[string]any); ok {
				if sr, ok := msgObj["stop_reason"]; ok && sr != nil && strVal(sr) != "" {
					extra["finish_reason"] = sr
				}
			}
			allExtra = append(allExtra, extra)
		}
	}

	if (firstTS == 0 || lastTS == 0) && len(ordered) > 0 {
		var minMT, maxMT int64
		for _, p := range ordered {
			if st, err := os.Stat(p); err == nil {
				mt := st.ModTime().UnixMilli()
				if minMT == 0 || mt < minMT {
					minMT = mt
				}
				if mt > maxMT {
					maxMT = mt
				}
			}
		}
		if firstTS == 0 {
			firstTS = minMT
		}
		if lastTS == 0 {
			lastTS = maxMT
		}
	}

	meta := model.SessionMeta{
		Agent:           agent,
		SessionID:       sessionID,
		Title:           title,
		Cwd:             cwd,
		FilePath:        primaryFile,
		FirstTS:         firstTS,
		LastTS:          lastTS,
		Subagent:        orphanSubagent,
		ParentSessionID: forkedFrom,
		Sources:         ordered,
	}
	return meta, allMessages, allRawRefs, allExtra, forkedFrom
}

func quickClaudeMeta(transcriptFiles []string) (title, cwd string, firstTS, lastTS int64) {
	hasCustom := false
	for _, src := range transcriptFiles {
		fh, err := os.Open(src)
		if err != nil {
			continue
		}
		reader := bufio.NewReaderSize(fh, 64*1024)
		lineNo := 0
		for {
			raw, readErr := reader.ReadBytes('\n')
			if len(raw) == 0 && errors.Is(readErr, io.EOF) {
				break
			}
			lineNo++
			clean := raw
			if lineNo == 1 {
				clean = provider.StripUTF8BOM(clean)
			}
			var rec map[string]any
			if jerr := json.Unmarshal(clean, &rec); jerr == nil && rec != nil {
				rtype := strVal(rec["type"])
				switch rtype {
				case "custom-title":
					ct := firstNonEmptyStr(rec["customTitle"], rec["title"])
					if strings.TrimSpace(ct) != "" {
						title = strings.TrimSpace(ct)
						hasCustom = true
					}
				case "ai-title":
					if !hasCustom {
						at := firstNonEmptyStr(rec["aiTitle"], rec["title"])
						if strings.TrimSpace(at) != "" {
							title = strings.TrimSpace(at)
						}
					}
				case "workspace-directories":
					if cwd == "" {
						if dirs, ok := rec["directories"].([]any); ok && len(dirs) > 0 {
							if d0, ok := dirs[0].(string); ok && d0 != "" {
								cwd = d0
							}
						}
					}
				}
				if cwd == "" {
					if c, ok := rec["cwd"].(string); ok && c != "" {
						cwd = c
					}
				}
				if ts := provider.ParseISOMS(rec["timestamp"]); ts > 0 {
					if firstTS == 0 || ts < firstTS {
						firstTS = ts
					}
					if ts > lastTS {
						lastTS = ts
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				break
			}
		}
		_ = fh.Close()
	}

	if (firstTS == 0 || lastTS == 0) && len(transcriptFiles) > 0 {
		var minMT, maxMT int64
		for _, p := range transcriptFiles {
			if st, err := os.Stat(p); err == nil {
				mt := st.ModTime().UnixMilli()
				if minMT == 0 || mt < minMT {
					minMT = mt
				}
				if mt > maxMT {
					maxMT = mt
				}
			}
		}
		if firstTS == 0 {
			firstTS = minMT
		}
		if lastTS == 0 {
			lastTS = maxMT
		}
	}
	return title, cwd, firstTS, lastTS
}

// ---------------------------------------------------------------------------
// 1. Claude Code Archiver
// ---------------------------------------------------------------------------

// ClaudeArchiver implements AgentArchiver for Claude Code (~/.claude).
type ClaudeArchiver struct {
	BaseArchiver
}

// NewClaudeArchiver constructs a Claude Code archiver bound to cfg.
func NewClaudeArchiver(cfg *config.Config) AgentArchiver {
	return &ClaudeArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *ClaudeArchiver) Agent() string { return "claude" }

func (a *ClaudeArchiver) root() string {
	if a.Cfg == nil {
		return ""
	}
	p := a.Cfg.ProviderPath("claude")
	if !isExistingDir(p) {
		return ""
	}
	return p
}

func (a *ClaudeArchiver) liveSessionPIDs(root string) map[string]int {
	out := make(map[string]int)
	sessDir := filepath.Join(root, "sessions")
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		return out
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(sessDir, ent.Name()))
		if err != nil {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			continue
		}
		pid64, okPID := anyToInt64(obj["pid"])
		sid, okSID := obj["sessionId"].(string)
		if okPID && okSID && sid != "" && PIDIsAlive(int(pid64)) {
			out[sid] = int(pid64)
		}
	}
	return out
}

func (a *ClaudeArchiver) DiscoverTrees(_ ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	root := a.root()
	if root == "" {
		return nil, nil
	}
	projects := filepath.Join(root, "projects")
	projEntries, err := os.ReadDir(projects)
	if err != nil {
		return nil, nil
	}

	type claudeSlot struct {
		mainFiles   map[string]bool
		subFiles    map[string]bool
		projectDirs map[string]bool
		sessionDirs map[string]bool
	}
	grouped := make(map[string]*claudeSlot)
	getSlot := func(sid string) *claudeSlot {
		s, ok := grouped[sid]
		if !ok {
			s = &claudeSlot{
				mainFiles:   make(map[string]bool),
				subFiles:    make(map[string]bool),
				projectDirs: make(map[string]bool),
				sessionDirs: make(map[string]bool),
			}
			grouped[sid] = s
		}
		return s
	}

	sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
	for _, pe := range projEntries {
		projDir := filepath.Join(projects, pe.Name())
		lst, lerr := os.Lstat(projDir)
		if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entries, rerr := os.ReadDir(projDir)
		if rerr != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			name := ent.Name()
			if claudeProtectedNames[name] {
				continue
			}
			full := filepath.Join(projDir, name)
			elst, elerr := os.Lstat(full)
			if elerr != nil {
				continue
			}
			if elst.Mode().IsRegular() && strings.HasSuffix(name, ".jsonl") {
				sid := strings.TrimSuffix(name, ".jsonl")
				if claudeProtectedNames[sid] {
					continue
				}
				if sessionIDs != nil {
					if _, ok := sessionIDs[sid]; !ok {
						continue
					}
				}
				slot := getSlot(sid)
				slot.mainFiles[full] = true
				slot.projectDirs[projDir] = true
			} else if elst.IsDir() && elst.Mode()&os.ModeSymlink == 0 {
				sid := name
				if claudeProtectedNames[sid] {
					continue
				}
				if sessionIDs != nil {
					if _, ok := sessionIDs[sid]; !ok {
						continue
					}
				}
				subDir := filepath.Join(full, "subagents")
				hasSessionContent := isExistingDir(subDir) ||
					isExistingDir(filepath.Join(full, "tool-results")) ||
					isExistingDir(filepath.Join(full, "session-memory"))
				if !hasSessionContent {
					continue
				}
				slot := getSlot(sid)
				slot.sessionDirs[full] = true
				slot.projectDirs[projDir] = true
				if isExistingDir(subDir) {
					for _, sf := range findRecursiveJSONL(subDir) {
						slot.subFiles[sf] = true
					}
				}
			}
		}
	}

	sids := make([]string, 0, len(grouped))
	for sid := range grouped {
		sids = append(sids, sid)
	}
	sort.Strings(sids)

	items := make([]ArchivePlanItem, 0, len(sids))
	for _, sid := range sids {
		slot := grouped[sid]
		mainFiles := sortedMapKeys(slot.mainFiles)
		subFiles := sortedMapKeys(slot.subFiles)
		projDirs := sortedMapKeys(slot.projectDirs)
		allTranscripts := append(copyStrings(mainFiles), subFiles...)
		if len(allTranscripts) == 0 {
			continue
		}
		orphanSub := len(mainFiles) == 0 && len(subFiles) > 0
		title, cwd, firstTS, lastTS := quickClaudeMeta(allTranscripts)

		ownedPaths := copyStrings(mainFiles)
		for _, pd := range projDirs {
			castFile := filepath.Join(pd, sid+".cast")
			if isRegularFile(castFile) {
				ownedPaths = append(ownedPaths, castFile)
			}
			sdir := filepath.Join(pd, sid)
			if isExistingDir(sdir) {
				ownedPaths = append(ownedPaths, sdir)
			}
		}
		for _, subName := range []string{"file-history", "tasks", "session-env", "image-cache"} {
			p := filepath.Join(root, subName, sid)
			if pathExistsAny(p) {
				ownedPaths = append(ownedPaths, p)
			}
		}
		for _, dbg := range []string{
			filepath.Join(root, "debug", sid+".txt"),
			filepath.Join(root, "startup-perf", sid+".txt"),
		} {
			if lst, err := os.Lstat(dbg); err == nil && lst.Mode().IsRegular() {
				ownedPaths = append(ownedPaths, dbg)
			}
		}

		var estBytes int64
		for _, p := range ownedPaths {
			estBytes += DirSizeBytes(p)
		}
		fps := make(map[string]Fingerprint, len(allTranscripts))
		for _, tf := range allTranscripts {
			if fp, ok := PathFingerprint(tf); ok {
				fps[tf] = fp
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
			EstimatedBytes:     estBytes,
			NativeArchived:     false,
			OrphanSubagent:     orphanSub,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"root":         root,
				"main_files":   mainFiles,
				"sub_files":    subFiles,
				"project_dirs": projDirs,
			},
		})
	}
	return items, nil
}

func (a *ClaudeArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	root := a.root()
	if root == "" {
		return ""
	}
	live := a.liveSessionPIDs(root)
	if pid, ok := live[item.RootSessionID]; ok {
		return fmt.Sprintf("claude session active in sessions/*.json (pid=%d)", pid)
	}
	transcripts := append(
		metaStringSlice(item.Meta, "main_files"),
		metaStringSlice(item.Meta, "sub_files")...,
	)
	grace := opts.EffectiveGraceSeconds()
	if IsRecentMTime(MaxMTimeNS(transcripts), grace) {
		return fmt.Sprintf("claude transcript modified within %ds grace window", grace)
	}
	return ""
}

func (a *ClaudeArchiver) CollectTree(item *ArchivePlanItem, _ ArchiveOptions) (*CollectResult, error) {
	root := a.root()
	if root == "" {
		return nil, model.NewArchiveError("claude root directory not found")
	}
	sid := item.RootSessionID
	var mainFiles, subFiles []string
	for _, p := range metaStringSlice(item.Meta, "main_files") {
		if isRegularFile(p) {
			mainFiles = append(mainFiles, p)
		}
	}
	for _, p := range metaStringSlice(item.Meta, "sub_files") {
		if isRegularFile(p) {
			subFiles = append(subFiles, p)
		}
	}
	allTranscripts := append(mainFiles, subFiles...)

	meta, messages, rawRefs, extraPerMsg, forkedFrom := scanClaudeStyleTranscripts(
		a.Agent(), root, sid, allTranscripts, item.OrphanSubagent,
	)
	canonicalSessions := []archive.CanonicalSessionInput{
		{
			Meta:                meta,
			Messages:            messages,
			RawRefs:             rawRefs,
			ExtraPerMsg:         extraPerMsg,
			ForkedFromSessionID: forkedFrom,
		},
	}

	var rawEntries []archive.RawEntry
	seenRel := make(map[string]bool)
	addEntry := func(e *archive.RawEntry) {
		if e == nil || seenRel[e.Relpath] {
			return
		}
		seenRel[e.Relpath] = true
		rawEntries = append(rawEntries, *e)
	}

	// 1. Transcripts & per-project session dirs across ALL projects/*/.
	var projSlugs []string
	projectsDir := filepath.Join(root, "projects")
	if projEntries, err := os.ReadDir(projectsDir); err == nil {
		sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
		for _, pe := range projEntries {
			projDir := filepath.Join(projectsDir, pe.Name())
			lst, lerr := os.Lstat(projDir)
			if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
				continue
			}
			slug := pe.Name()
			touched := false
			mainJL := filepath.Join(projDir, sid+".jsonl")
			if isRegularFile(mainJL) {
				addEntry(CollectFileEntry(mainJL, fmt.Sprintf("projects/%s/%s.jsonl", slug, sid), "transcript", nil))
				touched = true
			}
			castF := filepath.Join(projDir, sid+".cast")
			if isRegularFile(castF) {
				addEntry(CollectFileEntry(castF, fmt.Sprintf("projects/%s/%s.cast", slug, sid), "sidecar", nil))
				touched = true
			}
			sdir := filepath.Join(projDir, sid)
			if slst, serr := os.Lstat(sdir); serr == nil && slst.IsDir() && slst.Mode()&os.ModeSymlink == 0 {
				touched = true
				subDir := filepath.Join(sdir, "subagents")
				if isExistingDir(subDir) {
					for _, e := range CollectDirEntries(subDir, fmt.Sprintf("projects/%s/%s/subagents", slug, sid), "transcript", nil) {
						ec := e
						addEntry(&ec)
					}
				}
				if subEntries, rerr := os.ReadDir(sdir); rerr == nil {
					sort.Slice(subEntries, func(i, j int) bool { return subEntries[i].Name() < subEntries[j].Name() })
					for _, se := range subEntries {
						if se.Name() == "subagents" {
							continue
						}
						child := filepath.Join(sdir, se.Name())
						clst, clerr := os.Lstat(child)
						if clerr != nil {
							continue
						}
						if clst.IsDir() && clst.Mode()&os.ModeSymlink == 0 {
							for _, e := range CollectDirEntries(child, fmt.Sprintf("projects/%s/%s/%s", slug, sid, se.Name()), "sidecar", nil) {
								ec := e
								addEntry(&ec)
							}
						} else {
							addEntry(CollectFileEntry(child, fmt.Sprintf("projects/%s/%s/%s", slug, sid, se.Name()), "sidecar", nil))
						}
					}
				}
			}
			if touched {
				projSlugs = append(projSlugs, slug)
			}
		}
	}

	// 2. Global per-session sidecar dirs & debug files.
	for _, pair := range [][2]string{
		{"file-history", "sidecar"},
		{"tasks", "sidecar"},
		{"session-env", "sidecar"},
		{"image-cache", "media"},
	} {
		targetDir := filepath.Join(root, pair[0], sid)
		if lst, err := os.Lstat(targetDir); err == nil && lst.IsDir() && lst.Mode()&os.ModeSymlink == 0 {
			for _, e := range CollectDirEntries(targetDir, fmt.Sprintf("%s/%s", pair[0], sid), pair[1], nil) {
				ec := e
				addEntry(&ec)
			}
		}
	}
	for _, dbgRel := range []string{fmt.Sprintf("debug/%s.txt", sid), fmt.Sprintf("startup-perf/%s.txt", sid)} {
		dbgPath := filepath.Join(root, filepath.FromSlash(dbgRel))
		if pathExistsAny(dbgPath) {
			addEntry(CollectFileEntry(dbgPath, dbgRel, "sidecar", nil))
		}
	}

	// 3. Filtered history.jsonl slice + referenced paste-cache/<hash>.txt.
	pasteHashes := make(map[string]bool)
	histFile := filepath.Join(root, "history.jsonl")
	if isRegularFile(histFile) {
		var sliceBuf bytes.Buffer
		if fh, err := os.Open(histFile); err == nil {
			reader := bufio.NewReaderSize(fh, 64*1024)
			for {
				raw, rerr := reader.ReadBytes('\n')
				if len(raw) == 0 && errors.Is(rerr, io.EOF) {
					break
				}
				var rec map[string]any
				if json.Unmarshal(raw, &rec) == nil && rec != nil && strVal(rec["sessionId"]) == sid {
					sliceBuf.Write(raw)
					if !bytes.HasSuffix(raw, []byte{'\n'}) {
						sliceBuf.WriteByte('\n')
					}
					if pasted, ok := rec["pastedContents"].(map[string]any); ok {
						for _, pv := range pasted {
							if pmap, ok := pv.(map[string]any); ok {
								if ch, ok := pmap["contentHash"].(string); ok && ch != "" {
									pasteHashes[ch] = true
								}
							}
						}
					}
				}
				if errors.Is(rerr, io.EOF) || rerr != nil {
					break
				}
			}
			_ = fh.Close()
		}
		if sliceBuf.Len() > 0 {
			addEntry(&archive.RawEntry{
				Relpath:  "slices/history.jsonl",
				Data:     sliceBuf.Bytes(),
				Category: "transcript",
			})
		}
	}

	pasteDir := filepath.Join(root, "paste-cache")
	if isExistingDir(pasteDir) && len(pasteHashes) > 0 {
		for _, chash := range sortedMapKeys(pasteHashes) {
			safeH := filepath.Base(chash)
			for _, cand := range []string{filepath.Join(pasteDir, safeH+".txt"), filepath.Join(pasteDir, safeH)} {
				if lst, err := os.Lstat(cand); err == nil && lst.Mode().IsRegular() {
					addEntry(CollectFileEntry(cand, "paste-cache/"+filepath.Base(cand), "sidecar", nil))
					break
				}
			}
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: []string{"projects/*/memory/*", "projects/*/.session-aliases"},
		NativeArchived:    false,
		OrphanSubagent:    item.OrphanSubagent,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":           a.Agent(),
			"root_session_id": sid,
			"project_slugs":   projSlugs,
			"source_root":     root,
		},
	}, nil
}

func (a *ClaudeArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	root := a.root()
	if root == "" {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: []PurgeSkipItem{}}, nil
	}

	purgedIDs := make([]string, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	removedCount := 0
	projectsDir := filepath.Join(root, "projects")

	for i := range items {
		item := items[i]
		sid := item.RootSessionID
		if sid == "" || claudeProtectedNames[sid] || strings.ContainsAny(sid, `/\`) {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: sid,
				Reason:        "unsafe/protected session id",
			})
			continue
		}
		if reason := a.CheckActive(&item, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: sid,
				Reason:        reason,
			})
			continue
		}

		if projEntries, err := os.ReadDir(projectsDir); err == nil {
			sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
			for _, pe := range projEntries {
				projDir := filepath.Join(projectsDir, pe.Name())
				lst, lerr := os.Lstat(projDir)
				if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
					continue
				}
				for _, fname := range []string{sid + ".jsonl", sid + ".cast"} {
					if SafeUnlink(filepath.Join(projDir, fname)) {
						removedCount++
					}
				}
				sdir := filepath.Join(projDir, sid)
				if pathExistsAny(sdir) && !claudeProtectedNames[filepath.Base(sdir)] {
					if SafeRmtree(sdir) == nil {
						removedCount++
					}
				}
				legacyIdx := filepath.Join(projDir, "sessions-index.json")
				if isRegularFile(legacyIdx) {
					a.pruneLegacySessionsIndex(legacyIdx, map[string]bool{sid: true})
				}
			}
		}

		for _, folder := range []string{"file-history", "tasks", "session-env", "image-cache"} {
			tdir := filepath.Join(root, folder, sid)
			if pathExistsAny(tdir) {
				if SafeRmtree(tdir) == nil {
					removedCount++
				}
			}
		}
		for _, dbg := range []string{
			filepath.Join(root, "debug", sid+".txt"),
			filepath.Join(root, "startup-perf", sid+".txt"),
		} {
			if lst, err := os.Lstat(dbg); err == nil && lst.Mode()&os.ModeSymlink == 0 {
				if SafeUnlink(dbg) {
					removedCount++
				}
			}
		}
		purgedIDs = append(purgedIDs, sid)
	}

	// Prune history.jsonl ONLY when NO Claude process is live.
	if len(purgedIDs) > 0 && len(a.liveSessionPIDs(root)) == 0 {
		histFile := filepath.Join(root, "history.jsonl")
		if isRegularFile(histFile) {
			purgedSet := make(map[string]bool, len(purgedIDs))
			for _, id := range purgedIDs {
				purgedSet[id] = true
			}
			if rawAll, err := os.ReadFile(histFile); err == nil {
				var kept bytes.Buffer
				changed := false
				reader := bufio.NewReader(bytes.NewReader(rawAll))
				for {
					line, rerr := reader.ReadBytes('\n')
					if len(line) == 0 && errors.Is(rerr, io.EOF) {
						break
					}
					var rec map[string]any
					if json.Unmarshal(line, &rec) == nil && rec != nil && purgedSet[strVal(rec["sessionId"])] {
						changed = true
					} else {
						kept.Write(line)
					}
					if errors.Is(rerr, io.EOF) || rerr != nil {
						break
					}
				}
				if changed {
					_ = AtomicWriteBytes(histFile, kept.Bytes())
				}
			}
		}
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedIDs,
		Skipped:       skipped,
		RemovedCount:  removedCount,
	}, nil
}

func (a *ClaudeArchiver) pruneLegacySessionsIndex(idxPath string, purged map[string]bool) {
	raw, err := os.ReadFile(idxPath)
	if err != nil {
		return
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	changed := false
	switch d := doc.(type) {
	case map[string]any:
		if entries, ok := d["entries"].([]any); ok {
			filtered := make([]any, 0, len(entries))
			for _, e := range entries {
				if em, ok := e.(map[string]any); ok && purged[strVal(em["sessionId"])] {
					changed = true
					continue
				}
				filtered = append(filtered, e)
			}
			if changed {
				d["entries"] = filtered
			}
		} else {
			for sid := range purged {
				if _, ok := d[sid]; ok {
					delete(d, sid)
					changed = true
				}
			}
		}
	case []any:
		filtered := make([]any, 0, len(d))
		for _, e := range d {
			if em, ok := e.(map[string]any); ok && purged[strVal(em["sessionId"])] {
				changed = true
				continue
			}
			filtered = append(filtered, e)
		}
		if changed {
			doc = filtered
		}
	}
	if changed {
		if out, err := marshalPrettyJSON(doc); err == nil {
			_ = AtomicWriteBytes(idxPath, out)
		}
	}
}

func (a *ClaudeArchiver) RestoreBundle(
	_ *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	dest := opts.TargetRoot
	if dest == "" && a.Cfg != nil {
		dest = a.Cfg.ProviderPath("claude")
	}
	if dest == "" {
		return nil, model.NewArchiveError("no target root for claude restore")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}

	var restored []string
	for _, ef := range IterExtractedFiles(rawDir, "") {
		if strings.HasPrefix(ef.Relpath, "slices/") {
			continue
		}
		if hasPathPart(ef.Relpath, "memory") || hasPathPart(ef.Relpath, ".session-aliases") {
			continue
		}
		dst := filepath.Join(dest, filepath.FromSlash(ef.Relpath))
		if strings.HasPrefix(ef.Relpath, "paste-cache/") && pathExistsAny(dst) && !opts.Force {
			continue
		}
		if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
			return nil, err
		}
		restored = append(restored, dst)
	}

	if histSlice := FindExtractedFile(rawDir, "slices/history.jsonl"); histSlice != "" {
		histDst := filepath.Join(dest, "history.jsonl")
		existingLines := make(map[string]bool)
		if rawExist, err := os.ReadFile(histDst); err == nil {
			for _, ln := range bytes.Split(rawExist, []byte{'\n'}) {
				if len(ln) > 0 {
					existingLines[string(ln)] = true
				}
			}
		}
		if sliceBytes, err := os.ReadFile(histSlice); err == nil {
			var toAppend bytes.Buffer
			for _, ln := range bytes.Split(sliceBytes, []byte{'\n'}) {
				if len(bytes.TrimSpace(ln)) == 0 {
					continue
				}
				if !existingLines[string(ln)] {
					toAppend.Write(ln)
					toAppend.WriteByte('\n')
				}
			}
			if toAppend.Len() > 0 {
				f, oerr := os.OpenFile(histDst, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
				if oerr == nil {
					_, _ = f.Write(toAppend.Bytes())
					_ = f.Close()
					restored = append(restored, histDst)
				}
			}
		}
	}

	return &RestoreBundleResult{
		RestoredPaths: restored,
		TargetRoot:    dest,
	}, nil
}

// ---------------------------------------------------------------------------
// 2. Qoder Archiver
// ---------------------------------------------------------------------------

// QoderArchiver implements AgentArchiver for Qoder (~/.qoder).
type QoderArchiver struct {
	BaseArchiver
}

// NewQoderArchiver constructs a Qoder archiver bound to cfg.
func NewQoderArchiver(cfg *config.Config) AgentArchiver {
	return &QoderArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *QoderArchiver) Agent() string { return "qoder" }

func (a *QoderArchiver) root() string {
	if a.Cfg == nil {
		return ""
	}
	p := a.Cfg.ProviderPath("qoder")
	if !isExistingDir(p) {
		return ""
	}
	return p
}

func (a *QoderArchiver) DiscoverTrees(_ ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	root := a.root()
	if root == "" {
		return nil, nil
	}
	projects := filepath.Join(root, "projects")
	projEntries, err := os.ReadDir(projects)
	if err != nil {
		return nil, nil
	}

	type qoderSlot struct {
		mainFiles   map[string]bool
		subFiles    map[string]bool
		sessionDirs map[string]bool
		projectDirs map[string]bool
	}
	grouped := make(map[string]*qoderSlot)
	getSlot := func(sid string) *qoderSlot {
		s, ok := grouped[sid]
		if !ok {
			s = &qoderSlot{
				mainFiles:   make(map[string]bool),
				subFiles:    make(map[string]bool),
				sessionDirs: make(map[string]bool),
				projectDirs: make(map[string]bool),
			}
			grouped[sid] = s
		}
		return s
	}

	sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
	for _, pe := range projEntries {
		projDir := filepath.Join(projects, pe.Name())
		lst, lerr := os.Lstat(projDir)
		if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entries, rerr := os.ReadDir(projDir)
		if rerr != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			name := ent.Name()
			full := filepath.Join(projDir, name)
			elst, elerr := os.Lstat(full)
			if elerr != nil {
				continue
			}
			if elst.Mode().IsRegular() && strings.HasSuffix(name, ".jsonl") {
				sid := strings.TrimSuffix(name, ".jsonl")
				if sessionIDs != nil {
					if _, ok := sessionIDs[sid]; !ok {
						continue
					}
				}
				slot := getSlot(sid)
				slot.mainFiles[full] = true
				slot.projectDirs[projDir] = true
			} else if elst.IsDir() && elst.Mode()&os.ModeSymlink == 0 {
				sid := name
				if sessionIDs != nil {
					if _, ok := sessionIDs[sid]; !ok {
						continue
					}
				}
				subDir := filepath.Join(full, "subagents")
				hasQoder := isExistingDir(subDir) ||
					isRegularFile(filepath.Join(full, "state.json")) ||
					isExistingDir(filepath.Join(full, "compression-v2"))
				if !hasQoder {
					continue
				}
				slot := getSlot(sid)
				slot.sessionDirs[full] = true
				slot.projectDirs[projDir] = true
				if isExistingDir(subDir) {
					for _, sf := range findRecursiveJSONL(subDir) {
						slot.subFiles[sf] = true
					}
				}
			}
		}
	}

	sids := make([]string, 0, len(grouped))
	for sid := range grouped {
		sids = append(sids, sid)
	}
	sort.Strings(sids)

	tmpRoot := filepath.Join(root, "tmp")
	items := make([]ArchivePlanItem, 0, len(sids))
	for _, sid := range sids {
		slot := grouped[sid]
		mainFiles := sortedMapKeys(slot.mainFiles)
		subFiles := sortedMapKeys(slot.subFiles)
		sessDirs := sortedMapKeys(slot.sessionDirs)
		allTranscripts := append(copyStrings(mainFiles), subFiles...)
		if len(allTranscripts) == 0 && len(sessDirs) == 0 {
			continue
		}
		orphanSub := len(mainFiles) == 0
		title, cwd, firstTS, lastTS := quickClaudeMeta(allTranscripts)
		if lastTS == 0 {
			if mtNS := MaxMTimeNS(sessDirs); mtNS > 0 {
				lastTS = mtNS / 1_000_000
				if firstTS == 0 {
					firstTS = lastTS
				}
			}
		}

		ownedPaths := append(copyStrings(mainFiles), sessDirs...)
		for _, folder := range []string{"file-history", "tasks", "session-env"} {
			p := filepath.Join(root, folder, sid)
			if pathExistsAny(p) {
				ownedPaths = append(ownedPaths, p)
			}
		}
		if tmpEntries, terr := os.ReadDir(tmpRoot); terr == nil {
			sort.Slice(tmpEntries, func(i, j int) bool { return tmpEntries[i].Name() < tmpEntries[j].Name() })
			for _, te := range tmpEntries {
				if te.Name() == "telemetry" {
					continue
				}
				tproj := filepath.Join(tmpRoot, te.Name())
				if !isExistingDir(tproj) {
					continue
				}
				for _, cand := range []string{
					filepath.Join(tproj, "logs", "session-"+sid+".jsonl"),
					filepath.Join(tproj, "tool-outputs", "session-"+sid),
					filepath.Join(tproj, sid),
				} {
					if pathExistsAny(cand) {
						ownedPaths = append(ownedPaths, cand)
					}
				}
			}
		}

		var estBytes int64
		for _, p := range ownedPaths {
			estBytes += DirSizeBytes(p)
		}
		fps := make(map[string]Fingerprint, len(allTranscripts)+len(sessDirs))
		for _, tf := range allTranscripts {
			if fp, ok := PathFingerprint(tf); ok {
				fps[tf] = fp
			}
		}
		for _, sdir := range sessDirs {
			stF := filepath.Join(sdir, "state.json")
			if isRegularFile(stF) {
				if fp, ok := PathFingerprint(stF); ok {
					fps[stF] = fp
				}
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
			EstimatedBytes:     estBytes,
			NativeArchived:     false,
			OrphanSubagent:     orphanSub,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"root":         root,
				"main_files":   mainFiles,
				"sub_files":    subFiles,
				"session_dirs": sessDirs,
			},
		})
	}
	return items, nil
}

func (a *QoderArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	root := a.root()
	if root == "" {
		return ""
	}
	sid := item.RootSessionID
	grace := opts.EffectiveGraceSeconds()

	// 1. tmp/telemetry/active-runs/
	activeRuns := filepath.Join(root, "tmp", "telemetry", "active-runs")
	if entries, err := os.ReadDir(activeRuns); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			full := filepath.Join(activeRuns, ent.Name())
			matchedName := strings.Contains(ent.Name(), sid)
			var obj map[string]any
			if raw, rerr := os.ReadFile(full); rerr == nil {
				_ = json.Unmarshal(raw, &obj)
			}
			if obj != nil {
				recSID := firstNonEmptyStr(obj["sessionId"], obj["session_id"])
				if recSID == sid || matchedName {
					if pid, ok := anyToInt64(obj["pid"]); ok {
						if PIDIsAlive(int(pid)) {
							return fmt.Sprintf("qoder active-run marker live (pid=%d)", pid)
						}
					} else {
						return fmt.Sprintf("qoder active-run marker present: %s", ent.Name())
					}
				}
			} else if matchedName {
				return fmt.Sprintf("qoder active-run marker present: %s", ent.Name())
			}
		}
	}

	// 2. tasks/<sid>/.lock & .task-locks/*.lease
	taskLock := filepath.Join(root, "tasks", sid, ".lock")
	if pathExistsAny(taskLock) {
		if IsFileLockHeld(taskLock) {
			return fmt.Sprintf("qoder tasks/%s/.lock held by live process", sid)
		}
		rawBytes, rerr := os.ReadFile(taskLock)
		if rerr != nil {
			return fmt.Sprintf("qoder tasks/%s/.lock unreadable", sid)
		}
		raw := strings.TrimSpace(string(rawBytes))
		if isAllDigitsStr(raw) {
			if pid, perr := strconv.Atoi(raw); perr == nil && PIDIsAlive(pid) {
				return fmt.Sprintf("qoder tasks/%s/.lock pid=%d alive", sid, pid)
			}
		} else if strings.HasPrefix(raw, "{") {
			var obj map[string]any
			if json.Unmarshal([]byte(raw), &obj) == nil && obj != nil {
				if pid, ok := anyToInt64(obj["pid"]); ok && PIDIsAlive(int(pid)) {
					return fmt.Sprintf("qoder tasks/%s/.lock pid=%d alive", sid, pid)
				}
			} else {
				return fmt.Sprintf("qoder tasks/%s/.lock unreadable", sid)
			}
		} else {
			if st, serr := os.Stat(taskLock); serr == nil && IsRecentMTime(st.ModTime().UnixNano(), grace) {
				return fmt.Sprintf("qoder tasks/%s/.lock recently touched", sid)
			}
		}
	}

	leaseDir := filepath.Join(root, "tasks", sid, ".task-locks")
	if entries, err := os.ReadDir(leaseDir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".lease") {
				continue
			}
			lease := filepath.Join(leaseDir, ent.Name())
			raw, rerr := os.ReadFile(lease)
			var obj map[string]any
			if rerr == nil && json.Unmarshal(raw, &obj) == nil && obj != nil {
				if pid, ok := anyToInt64(obj["pid"]); ok && PIDIsAlive(int(pid)) {
					return fmt.Sprintf("qoder task lease active (pid=%d)", pid)
				}
			} else if IsFileLockHeld(lease) {
				return fmt.Sprintf("qoder task lease flocked: %s", ent.Name())
			}
		}
	}

	// 3. Mtime grace
	var watch []string
	watch = append(watch, metaStringSlice(item.Meta, "main_files")...)
	watch = append(watch, metaStringSlice(item.Meta, "sub_files")...)
	watch = append(watch, metaStringSlice(item.Meta, "session_dirs")...)
	if IsRecentMTime(MaxMTimeNS(watch), grace) {
		return fmt.Sprintf("qoder session modified within %ds grace window", grace)
	}
	return ""
}

func (a *QoderArchiver) CollectTree(item *ArchivePlanItem, _ ArchiveOptions) (*CollectResult, error) {
	root := a.root()
	if root == "" {
		return nil, model.NewArchiveError("qoder root directory not found")
	}
	sid := item.RootSessionID
	var mainFiles, subFiles []string
	for _, p := range metaStringSlice(item.Meta, "main_files") {
		if isRegularFile(p) {
			mainFiles = append(mainFiles, p)
		}
	}
	for _, p := range metaStringSlice(item.Meta, "sub_files") {
		if isRegularFile(p) {
			subFiles = append(subFiles, p)
		}
	}
	allTranscripts := append(mainFiles, subFiles...)

	meta, messages, rawRefs, extraPerMsg, forkedFrom := scanClaudeStyleTranscripts(
		a.Agent(), root, sid, allTranscripts, item.OrphanSubagent,
	)
	canonicalSessions := []archive.CanonicalSessionInput{
		{
			Meta:                meta,
			Messages:            messages,
			RawRefs:             rawRefs,
			ExtraPerMsg:         extraPerMsg,
			ForkedFromSessionID: forkedFrom,
		},
	}

	var rawEntries []archive.RawEntry
	seenRel := make(map[string]bool)
	addEntry := func(e *archive.RawEntry) {
		if e == nil || seenRel[e.Relpath] {
			return
		}
		seenRel[e.Relpath] = true
		rawEntries = append(rawEntries, *e)
	}

	// 1. Cross-worktree projects/*/<sid>.jsonl & projects/*/<sid>/
	projectsDir := filepath.Join(root, "projects")
	var projSlugs []string
	if projEntries, err := os.ReadDir(projectsDir); err == nil {
		sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
		for _, pe := range projEntries {
			projDir := filepath.Join(projectsDir, pe.Name())
			lst, lerr := os.Lstat(projDir)
			if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
				continue
			}
			slug := pe.Name()
			touched := false
			mainJL := filepath.Join(projDir, sid+".jsonl")
			if isRegularFile(mainJL) {
				addEntry(CollectFileEntry(mainJL, fmt.Sprintf("projects/%s/%s.jsonl", slug, sid), "transcript", nil))
				touched = true
			}
			sdir := filepath.Join(projDir, sid)
			if slst, serr := os.Lstat(sdir); serr == nil && slst.IsDir() && slst.Mode()&os.ModeSymlink == 0 {
				touched = true
				for _, e := range CollectDirEntries(sdir, fmt.Sprintf("projects/%s/%s", slug, sid), "transcript", nil) {
					ec := e
					addEntry(&ec)
				}
			}
			if touched {
				projSlugs = append(projSlugs, slug)
			}
		}
	}

	// 2. file-history, tasks, session-env
	for _, folder := range []string{"file-history", "tasks", "session-env"} {
		tdir := filepath.Join(root, folder, sid)
		if lst, err := os.Lstat(tdir); err == nil && lst.IsDir() && lst.Mode()&os.ModeSymlink == 0 {
			for _, e := range CollectDirEntries(tdir, fmt.Sprintf("%s/%s", folder, sid), "sidecar", nil) {
				ec := e
				addEntry(&ec)
			}
		}
	}

	// 3. tmp/<proj>/{logs/session-<id>.jsonl, tool-outputs/session-<id>/, <id>/, logs.json slice}
	tmpRoot := filepath.Join(root, "tmp")
	if tmpEntries, err := os.ReadDir(tmpRoot); err == nil {
		sort.Slice(tmpEntries, func(i, j int) bool { return tmpEntries[i].Name() < tmpEntries[j].Name() })
		for _, te := range tmpEntries {
			tslug := te.Name()
			if tslug == "telemetry" {
				continue
			}
			tproj := filepath.Join(tmpRoot, tslug)
			lst, lerr := os.Lstat(tproj)
			if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
				continue
			}
			logF := filepath.Join(tproj, "logs", "session-"+sid+".jsonl")
			if isRegularFile(logF) {
				addEntry(CollectFileEntry(logF, fmt.Sprintf("tmp/%s/logs/session-%s.jsonl", tslug, sid), "sidecar", nil))
			}
			toutD := filepath.Join(tproj, "tool-outputs", "session-"+sid)
			if isExistingDir(toutD) {
				for _, e := range CollectDirEntries(toutD, fmt.Sprintf("tmp/%s/tool-outputs/session-%s", tslug, sid), "sidecar", nil) {
					ec := e
					addEntry(&ec)
				}
			}
			tmpSdir := filepath.Join(tproj, sid)
			if isExistingDir(tmpSdir) {
				for _, e := range CollectDirEntries(tmpSdir, fmt.Sprintf("tmp/%s/%s", tslug, sid), "sidecar", nil) {
					ec := e
					addEntry(&ec)
				}
			}
			logsJSON := filepath.Join(tproj, "logs.json")
			if raw, rerr := os.ReadFile(logsJSON); rerr == nil {
				var doc []any
				if json.Unmarshal(raw, &doc) == nil {
					var matched []any
					for _, r := range doc {
						if rm, ok := r.(map[string]any); ok && strVal(rm["sessionId"]) == sid {
							matched = append(matched, rm)
						}
					}
					if len(matched) > 0 {
						if data, merr := marshalPrettyJSON(matched); merr == nil {
							addEntry(&archive.RawEntry{
								Relpath:  fmt.Sprintf("slices/tmp/%s/logs.json", tslug),
								Data:     data,
								Category: "transcript",
							})
						}
					}
				}
			}
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: []string{"bin/*", "logs/runs/*"},
		NativeArchived:    false,
		OrphanSubagent:    item.OrphanSubagent,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":           a.Agent(),
			"root_session_id": sid,
			"project_slugs":   projSlugs,
			"source_root":     root,
		},
	}, nil
}

func (a *QoderArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	root := a.root()
	if root == "" {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: []PurgeSkipItem{}}, nil
	}

	purgedIDs := make([]string, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	removedCount := 0
	projectsDir := filepath.Join(root, "projects")
	tmpRoot := filepath.Join(root, "tmp")

	for i := range items {
		item := items[i]
		sid := item.RootSessionID
		if sid == "" || sid == "." || sid == ".." || strings.ContainsAny(sid, `/\`) {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: sid,
				Reason:        "unsafe/protected session id",
			})
			continue
		}
		if reason := a.CheckActive(&item, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: sid,
				Reason:        reason,
			})
			continue
		}

		// Leak locations 1 & 2: ALL cross-worktree projects/*/<sid>.jsonl & projects/*/<sid>/
		if projEntries, err := os.ReadDir(projectsDir); err == nil {
			sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
			for _, pe := range projEntries {
				projDir := filepath.Join(projectsDir, pe.Name())
				lst, lerr := os.Lstat(projDir)
				if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if SafeUnlink(filepath.Join(projDir, sid+".jsonl")) {
					removedCount++
				}
				sdir := filepath.Join(projDir, sid)
				if pathExistsAny(sdir) && SafeRmtree(sdir) == nil {
					removedCount++
				}
			}
		}

		// Leak locations 3, 4, 5: file-history, tasks, session-env
		for _, folder := range []string{"file-history", "tasks", "session-env"} {
			tdir := filepath.Join(root, folder, sid)
			if pathExistsAny(tdir) && SafeRmtree(tdir) == nil {
				removedCount++
			}
		}

		// Leak location 6: tmp/<proj>/{logs/session-<id>.jsonl, tool-outputs/session-<id>/, <id>/}
		if tmpEntries, err := os.ReadDir(tmpRoot); err == nil {
			sort.Slice(tmpEntries, func(i, j int) bool { return tmpEntries[i].Name() < tmpEntries[j].Name() })
			for _, te := range tmpEntries {
				if te.Name() == "telemetry" {
					continue
				}
				tproj := filepath.Join(tmpRoot, te.Name())
				lst, lerr := os.Lstat(tproj)
				if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if SafeUnlink(filepath.Join(tproj, "logs", "session-"+sid+".jsonl")) {
					removedCount++
				}
				for _, d := range []string{
					filepath.Join(tproj, "tool-outputs", "session-"+sid),
					filepath.Join(tproj, sid),
				} {
					if pathExistsAny(d) && SafeRmtree(d) == nil {
						removedCount++
					}
				}
			}
		}

		purgedIDs = append(purgedIDs, sid)
	}

	// Clean tmp/<proj>/logs.json slices in batch.
	if len(purgedIDs) > 0 && isExistingDir(tmpRoot) {
		purgedSet := make(map[string]bool, len(purgedIDs))
		for _, id := range purgedIDs {
			purgedSet[id] = true
		}
		if tmpEntries, err := os.ReadDir(tmpRoot); err == nil {
			for _, te := range tmpEntries {
				if te.Name() == "telemetry" {
					continue
				}
				logsJSON := filepath.Join(tmpRoot, te.Name(), "logs.json")
				raw, rerr := os.ReadFile(logsJSON)
				if rerr != nil {
					continue
				}
				var doc []any
				if json.Unmarshal(raw, &doc) != nil {
					continue
				}
				filtered := make([]any, 0, len(doc))
				for _, r := range doc {
					if rm, ok := r.(map[string]any); ok && purgedSet[strVal(rm["sessionId"])] {
						continue
					}
					filtered = append(filtered, r)
				}
				if len(filtered) != len(doc) {
					if out, merr := marshalPrettyJSON(filtered); merr == nil {
						_ = AtomicWriteBytes(logsJSON, out)
					}
				}
			}
		}
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedIDs,
		Skipped:       skipped,
		RemovedCount:  removedCount,
	}, nil
}

func (a *QoderArchiver) RestoreBundle(
	_ *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	dest := opts.TargetRoot
	if dest == "" && a.Cfg != nil {
		dest = a.Cfg.ProviderPath("qoder")
	}
	if dest == "" {
		return nil, model.NewArchiveError("no target root for qoder restore")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}

	var restored []string
	for _, ef := range IterExtractedFiles(rawDir, "") {
		if strings.HasPrefix(ef.Relpath, "slices/") {
			if strings.HasPrefix(ef.Relpath, "slices/tmp/") && strings.HasSuffix(ef.Relpath, "/logs.json") {
				targetRel := strings.TrimPrefix(ef.Relpath, "slices/")
				dst := filepath.Join(dest, filepath.FromSlash(targetRel))
				rawSlice, err := os.ReadFile(ef.AbsPath)
				if err != nil {
					continue
				}
				var entries []any
				if json.Unmarshal(rawSlice, &entries) != nil {
					continue
				}
				var existing []any
				if rawExist, rerr := os.ReadFile(dst); rerr == nil {
					_ = json.Unmarshal(rawExist, &existing)
				}
				existing = append(existing, entries...)
				if out, merr := marshalPrettyJSON(existing); merr == nil {
					if AtomicWriteBytes(dst, out) == nil {
						restored = append(restored, dst)
					}
				}
			}
			continue
		}
		dst := filepath.Join(dest, filepath.FromSlash(ef.Relpath))
		if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
			return nil, err
		}
		restored = append(restored, dst)
	}

	return &RestoreBundleResult{
		RestoredPaths: restored,
		TargetRoot:    dest,
	}, nil
}

// ---------------------------------------------------------------------------
// 3. Kimi Code Archiver
// ---------------------------------------------------------------------------

// KimiArchiver implements AgentArchiver for Kimi Code (~/.kimi-code).
type KimiArchiver struct {
	BaseArchiver
}

// NewKimiArchiver constructs a Kimi Code archiver bound to cfg.
func NewKimiArchiver(cfg *config.Config) AgentArchiver {
	return &KimiArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *KimiArchiver) Agent() string { return "kimi" }

func (a *KimiArchiver) root() string {
	if a.Cfg == nil {
		return ""
	}
	p := a.Cfg.ProviderPath("kimi")
	if !isExistingDir(p) {
		return ""
	}
	return p
}

func (a *KimiArchiver) searchIndexLockedReason(root string) string {
	lockFile := filepath.Join(root, "search-index", "db.lock")
	if !pathExistsAny(lockFile) {
		return ""
	}
	if IsFileLockHeld(lockFile) {
		return "kimi search-index/db.lock flocked by live process"
	}
	if raw, err := os.ReadFile(lockFile); err == nil {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			if pid, ok := anyToInt64(obj["pid"]); ok && PIDIsAlive(int(pid)) {
				return fmt.Sprintf("kimi search-index/db.lock held by live pid=%d", pid)
			}
		}
	}
	return ""
}

func (a *KimiArchiver) sessionLockReason(root, sid, dirName string) string {
	locksDir := filepath.Join(root, "locks", "sessions")
	if !isExistingDir(locksDir) {
		return ""
	}
	myHost, _ := os.Hostname()
	for _, name := range uniqueOrderedStrings([]string{sid + ".lock", dirName + ".lock"}) {
		lf := filepath.Join(locksDir, name)
		if !pathExistsAny(lf) {
			continue
		}
		if IsFileLockHeld(lf) {
			return fmt.Sprintf("kimi session lock flocked: %s", name)
		}
		raw, err := os.ReadFile(lf)
		if err != nil {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			continue
		}
		if pid, ok := anyToInt64(obj["pid"]); ok {
			host := strVal(obj["hostname"])
			if (host == "" || host == myHost || host == "localhost") && PIDIsAlive(int(pid)) {
				return fmt.Sprintf("kimi session lock held by live pid=%d (%s)", pid, name)
			}
			if host != "" && host != myHost && host != "localhost" {
				return fmt.Sprintf("kimi session lock held by remote host %s (%s)", host, name)
			}
		}
	}
	return ""
}

func (a *KimiArchiver) referencedGlobalFiles(root, sessionDir string) []string {
	filesDir := filepath.Join(root, "files")
	if !isExistingDir(filesDir) {
		return nil
	}
	foundIDs := make(map[string]bool)
	candidates := []string{filepath.Join(sessionDir, "state.json")}
	if wires, err := filepath.Glob(filepath.Join(sessionDir, "agents", "*", "wire.jsonl")); err == nil {
		candidates = append(candidates, wires...)
	}
	for _, f := range candidates {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, m := range kimiFileIDRe.FindAllString(string(raw), -1) {
			foundIDs[m] = true
		}
	}
	var out []string
	for _, fid := range sortedMapKeys(foundIDs) {
		cand := filepath.Join(filesDir, fid)
		if lst, err := os.Lstat(cand); err == nil && lst.Mode().IsRegular() {
			out = append(out, cand)
		}
	}
	return out
}

func (a *KimiArchiver) DiscoverTrees(opts ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	root := a.root()
	if root == "" {
		return nil, nil
	}
	sessionsRoot := filepath.Join(root, "sessions")
	if !isExistingDir(sessionsRoot) {
		return nil, nil
	}
	matches, err := filepath.Glob(filepath.Join(sessionsRoot, "*", "*", "state.json"))
	if err != nil {
		return nil, nil
	}
	sort.Strings(matches)

	items := make([]ArchivePlanItem, 0, len(matches))
	for _, stateFile := range matches {
		if !isRegularFile(stateFile) {
			continue
		}
		sessionDir := filepath.Dir(stateFile)
		raw, rerr := os.ReadFile(stateFile)
		if rerr != nil {
			continue
		}
		var data map[string]any
		if json.Unmarshal(provider.StripUTF8BOM(raw), &data) != nil || data == nil {
			continue
		}
		wdKey := filepath.Base(filepath.Dir(sessionDir))
		dirName := filepath.Base(sessionDir)
		sid := strVal(data["id"])
		if sid == "" {
			sid = dirName
		}
		if sessionIDs != nil {
			_, ok1 := sessionIDs[sid]
			_, ok2 := sessionIDs[dirName]
			if !ok1 && !ok2 {
				continue
			}
		}

		title := strVal(data["title"])
		cwd := firstNonEmptyStr(data["cwd"], data["workDir"])
		firstTS := provider.ParseISOMS(data["createdAt"])
		lastTS := provider.ParseISOMS(data["updatedAt"])
		nativeArchived := boolVal(data["archived"])

		var wires []string
		if agentsMap, ok := data["agents"].(map[string]any); ok {
			names := make([]string, 0, len(agentsMap))
			for aname := range agentsMap {
				names = append(names, aname)
			}
			sort.Strings(names)
			for _, aname := range names {
				w := filepath.Join(sessionDir, "agents", aname, "wire.jsonl")
				if isRegularFile(w) {
					wires = append(wires, w)
				}
			}
		}
		if len(wires) == 0 {
			if found, gerr := filepath.Glob(filepath.Join(sessionDir, "agents", "*", "wire.jsonl")); gerr == nil {
				for _, w := range found {
					if isRegularFile(w) {
						wires = append(wires, w)
					}
				}
			}
		}
		sort.Slice(wires, func(i, j int) bool {
			im := filepath.Base(filepath.Dir(wires[i])) == "main"
			jm := filepath.Base(filepath.Dir(wires[j])) == "main"
			if im != jm {
				return im && !jm
			}
			return wires[i] < wires[j]
		})

		if lastTS == 0 {
			watch := append([]string{stateFile}, wires...)
			if mt := MaxMTimeNS(watch); mt > 0 {
				lastTS = mt / 1_000_000
				if firstTS == 0 {
					firstTS = lastTS
				}
			}
		}

		// Estimate bytes excluding presence/ and image-fit-cache/.
		var est int64
		_ = filepath.WalkDir(sessionDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() && p != sessionDir {
				rel, err := filepath.Rel(sessionDir, p)
				if err == nil {
					top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
					if top == "presence" || top == "image-fit-cache" {
						return filepath.SkipDir
					}
				}
				return nil
			}
			if d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					est += info.Size()
				}
			}
			return nil
		})
		filesDir := filepath.Join(root, "files")
		if isExistingDir(filesDir) {
			seenF := make(map[string]bool)
			for _, fid := range kimiFileIDRe.FindAllString(string(raw), -1) {
				if seenF[fid] {
					continue
				}
				seenF[fid] = true
				gf := filepath.Join(filesDir, fid)
				if lst, err := os.Lstat(gf); err == nil && lst.Mode().IsRegular() {
					est += lst.Size()
				}
			}
		}
		if opts.IncludeKimiServerEvents {
			sev := filepath.Join(root, "server", "events", sid+".jsonl")
			if st, err := os.Stat(sev); err == nil && st.Mode().IsRegular() {
				est += st.Size()
			}
		}

		fps := make(map[string]Fingerprint, 1+len(wires))
		for _, p := range append([]string{stateFile}, wires...) {
			if fp, ok := PathFingerprint(p); ok {
				fps[p] = fp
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
			NativeArchived:     nativeArchived,
			OrphanSubagent:     false,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"root":        root,
				"session_dir": sessionDir,
				"wd_key":      wdKey,
				"dir_name":    dirName,
				"wires":       wires,
				"forked_from": strVal(data["forkedFrom"]),
			},
		})
	}
	return items, nil
}

func (a *KimiArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	root := a.root()
	if root == "" {
		return ""
	}
	dirName := strVal(item.Meta["dir_name"])
	if dirName == "" {
		dirName = item.RootSessionID
	}
	if lockReason := a.sessionLockReason(root, item.RootSessionID, dirName); lockReason != "" {
		return lockReason
	}
	if siReason := a.searchIndexLockedReason(root); siReason != "" {
		return siReason
	}
	sessionDir := strVal(item.Meta["session_dir"])
	watch := append([]string{filepath.Join(sessionDir, "state.json")}, metaStringSlice(item.Meta, "wires")...)
	grace := opts.EffectiveGraceSeconds()
	if IsRecentMTime(MaxMTimeNS(watch), grace) {
		return fmt.Sprintf("kimi session modified within %ds grace window", grace)
	}
	return ""
}

func (a *KimiArchiver) CollectTree(item *ArchivePlanItem, opts ArchiveOptions) (*CollectResult, error) {
	root := a.root()
	if root == "" {
		return nil, model.NewArchiveError("kimi root directory not found")
	}
	sid := item.RootSessionID
	sessionDir := strVal(item.Meta["session_dir"])
	wdKey := strVal(item.Meta["wd_key"])
	dirName := strVal(item.Meta["dir_name"])

	var wires []string
	for _, w := range metaStringSlice(item.Meta, "wires") {
		if isRegularFile(w) {
			wires = append(wires, w)
		}
	}

	meta := model.SessionMeta{
		Agent:     a.Agent(),
		SessionID: sid,
		Title:     item.Title,
		Cwd:       item.Cwd,
		FilePath:  sessionDir,
		FirstTS:   item.FirstTS,
		LastTS:    item.LastTS,
		Sources:   wires,
	}

	kp := provider.NewKimiProvider(root)
	var messages []model.MessageRecord
	var rawRefs []map[string]any
	var extras []map[string]any
	for _, w := range wires {
		rel := filepath.Base(w)
		if r, err := filepath.Rel(root, w); err == nil {
			rel = filepath.ToSlash(r)
		}
		singleMeta := meta
		singleMeta.Sources = []string{w}
		streamMsgs, err := kp.IterMessages(singleMeta, true)
		if err != nil {
			continue
		}
		for _, mr := range streamMsgs {
			messages = append(messages, mr.Record)
			rawRefs = append(rawRefs, map[string]any{
				"member": "raw/transcripts.tar.zst",
				"entry":  rel,
				"line":   mr.Record.Locator.Line,
			})
			extra := make(map[string]any)
			if mr.Raw != nil {
				if aid := strVal(mr.Raw["agentId"]); aid != "" {
					extra["agent_id"] = aid
				}
			}
			extras = append(extras, extra)
		}
	}

	canonicalSessions := []archive.CanonicalSessionInput{
		{
			Meta:                meta,
			Messages:            messages,
			RawRefs:             rawRefs,
			ExtraPerMsg:         extras,
			ForkedFromSessionID: strVal(item.Meta["forked_from"]),
		},
	}

	var rawEntries []archive.RawEntry
	seenRel := make(map[string]bool)
	excluded := []string{"presence/*", "image-fit-cache/*"}
	addEntry := func(e *archive.RawEntry) {
		if e == nil || seenRel[e.Relpath] {
			return
		}
		seenRel[e.Relpath] = true
		rawEntries = append(rawEntries, *e)
	}

	// 1. Entire session dir excluding presence/ and image-fit-cache/.
	baseRel := fmt.Sprintf("sessions/%s/%s", wdKey, dirName)
	skipKimi := func(_, relSub string) bool {
		top := strings.SplitN(relSub, "/", 2)[0]
		return top == "presence" || top == "image-fit-cache"
	}
	for _, entry := range CollectDirEntries(sessionDir, baseRel, "sidecar", skipKimi) {
		ec := entry
		subRel := strings.TrimPrefix(ec.Relpath, baseRel+"/")
		if subRel == "state.json" || (strings.HasPrefix(subRel, "agents/") && strings.HasSuffix(subRel, "/wire.jsonl")) {
			ec.Category = "transcript"
		} else if strings.HasPrefix(subRel, "media/") || strings.HasPrefix(subRel, "media-originals/") {
			ec.Category = "media"
		}
		addEntry(&ec)
	}

	// 2. Filtered session_index.jsonl slice.
	idxJSONL := filepath.Join(root, "session_index.jsonl")
	if isRegularFile(idxJSONL) {
		var sliceBuf bytes.Buffer
		if fh, err := os.Open(idxJSONL); err == nil {
			reader := bufio.NewReaderSize(fh, 64*1024)
			for {
				raw, rerr := reader.ReadBytes('\n')
				if len(raw) == 0 && errors.Is(rerr, io.EOF) {
					break
				}
				var rec map[string]any
				if json.Unmarshal(raw, &rec) == nil && rec != nil {
					if strVal(rec["sessionId"]) == sid || strVal(rec["id"]) == sid {
						sliceBuf.Write(raw)
						if !bytes.HasSuffix(raw, []byte{'\n'}) {
							sliceBuf.WriteByte('\n')
						}
					}
				}
				if errors.Is(rerr, io.EOF) || rerr != nil {
					break
				}
			}
			_ = fh.Close()
		}
		if sliceBuf.Len() > 0 {
			addEntry(&archive.RawEntry{
				Relpath:  "slices/session_index.jsonl",
				Data:     sliceBuf.Bytes(),
				Category: "transcript",
			})
		}
	}

	// 3. session-index-v5.sqlite row.
	idxDB := filepath.Join(root, "database", "session-index-v5.sqlite")
	if isRegularFile(idxDB) {
		cacheDir := ""
		if a.Cfg != nil {
			cacheDir = a.Cfg.CacheDir
		}
		if conn, err := OpenSQLiteReadonly(idxDB, cacheDir); err == nil {
			if data, cnt, derr := SQLiteDumpTableJSONL(conn, "session_summary", "id = ?", sid); derr == nil && cnt > 0 {
				addEntry(&archive.RawEntry{
					Relpath:  "slices/session-index-v5.jsonl",
					Data:     data,
					Category: "transcript",
				})
			}
			_ = conn.Close()
		}
	}

	// 4. Referenced global files/f_<uuid> + file/index.json slice.
	refFiles := a.referencedGlobalFiles(root, sessionDir)
	refNames := make(map[string]bool, len(refFiles))
	for _, gf := range refFiles {
		name := filepath.Base(gf)
		refNames[name] = true
		addEntry(CollectFileEntry(gf, "files/"+name, "sidecar", nil))
	}
	fileIndex := filepath.Join(root, "file", "index.json")
	if len(refNames) > 0 && isRegularFile(fileIndex) {
		if raw, err := os.ReadFile(fileIndex); err == nil {
			var fdoc map[string]any
			if json.Unmarshal(raw, &fdoc) == nil && fdoc != nil {
				subDoc := make(map[string]any)
				for k, v := range fdoc {
					if refNames[k] {
						subDoc[k] = v
					}
				}
				if len(subDoc) > 0 {
					if data, merr := marshalPrettyJSON(subDoc); merr == nil {
						addEntry(&archive.RawEntry{
							Relpath:  "slices/file_index.json",
							Data:     data,
							Category: "transcript",
						})
					}
				}
			}
		}
	}

	// 5. server/events/<sid>.jsonl ONLY when opts.IncludeKimiServerEvents == true.
	sev := filepath.Join(root, "server", "events", sid+".jsonl")
	if isRegularFile(sev) {
		if opts.IncludeKimiServerEvents {
			addEntry(CollectFileEntry(sev, fmt.Sprintf("server/events/%s.jsonl", sid), "transcript", nil))
		} else {
			excluded = append(excluded, fmt.Sprintf("server/events/%s.jsonl", sid))
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: excluded,
		NativeArchived:    item.NativeArchived,
		OrphanSubagent:    false,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":           a.Agent(),
			"root_session_id": sid,
			"wd_key":          wdKey,
			"dir_name":        dirName,
			"source_root":     root,
		},
	}, nil
}

func (a *KimiArchiver) PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error) {
	root := a.root()
	if root == "" {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: []PurgeSkipItem{}}, nil
	}

	// Global search-index lock check: refuse mutating SQLite index while Kimi daemon runs.
	if siReason := a.searchIndexLockedReason(root); siReason != "" {
		return nil, model.NewArchiveActiveSessionError(siReason)
	}

	purgedIDs := make([]string, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	wdPurged := make(map[string]map[string]bool)

	for i := range items {
		item := items[i]
		sid := item.RootSessionID
		if sid == "" || sid == "." || sid == ".." || strings.ContainsAny(sid, `/\`) {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: sid,
				Reason:        "unsafe/protected session id",
			})
			continue
		}
		if reason := a.CheckActive(&item, opts); reason != "" {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: sid,
				Reason:        reason,
			})
			continue
		}
		sessionDir := strVal(item.Meta["session_dir"])
		wdKey := strVal(item.Meta["wd_key"])
		dirName := strVal(item.Meta["dir_name"])

		// 1. Remove session directory.
		_ = SafeRmtree(sessionDir)

		// 2. Remove server/events/<sid>.jsonl.
		SafeUnlink(filepath.Join(root, "server", "events", sid+".jsonl"))

		// 3. Clean stale lock file ONLY if confirmed dead PID.
		locksDir := filepath.Join(root, "locks", "sessions")
		if isExistingDir(locksDir) {
			for _, lname := range uniqueOrderedStrings([]string{sid + ".lock", dirName + ".lock"}) {
				lf := filepath.Join(locksDir, lname)
				if isRegularFile(lf) && a.sessionLockReason(root, sid, dirName) == "" {
					SafeUnlink(lf)
				}
			}
		}

		purgedIDs = append(purgedIDs, sid)
		if wdPurged[wdKey] == nil {
			wdPurged[wdKey] = make(map[string]bool)
		}
		wdPurged[wdKey][sid] = true
	}

	if len(purgedIDs) > 0 {
		// 4. Append deleted tombstones to session_index.jsonl.
		idxJSONL := filepath.Join(root, "session_index.jsonl")
		var tombstones bytes.Buffer
		for _, sid := range purgedIDs {
			line, _ := json.Marshal(map[string]any{"sessionId": sid, "deleted": true})
			tombstones.Write(line)
			tombstones.WriteByte('\n')
		}
		if f, err := os.OpenFile(idxJSONL, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			_, _ = f.Write(tombstones.Bytes())
			_ = f.Sync()
			_ = f.Close()
		}

		// 5. Delete rows from database/session-index-v5.sqlite (offline only).
		idxDB := filepath.Join(root, "database", "session-index-v5.sqlite")
		if isRegularFile(idxDB) {
			if conn, err := OpenSQLiteReadWrite(idxDB, 5000); err == nil {
				if SQLiteTableExists(conn, "session_summary") {
					if tx, terr := conn.Begin(); terr == nil {
						for i := 0; i < len(purgedIDs); i += 400 {
							end := min(i+400, len(purgedIDs))
							chunk := purgedIDs[i:end]
							phs := make([]string, len(chunk))
							args := make([]any, len(chunk))
							for j, id := range chunk {
								phs[j] = "?"
								args[j] = id
							}
							_, _ = tx.Exec("DELETE FROM session_summary WHERE id IN ("+strings.Join(phs, ",")+")", args...)
						}
						_ = tx.Commit()
					}
				}
				_ = conn.Close()
			}
		}

		// 6. Clean file-history/<wd_key> JSON references.
		fhDir := filepath.Join(root, "file-history")
		if isExistingDir(fhDir) {
			for wdKey, sids := range wdPurged {
				fhFile := filepath.Join(fhDir, wdKey)
				raw, rerr := os.ReadFile(fhFile)
				if rerr != nil {
					continue
				}
				var doc map[string]any
				if json.Unmarshal(raw, &doc) != nil || doc == nil {
					continue
				}
				sessionsList, ok := doc["sessions"].([]any)
				if !ok {
					continue
				}
				newList := make([]any, 0, len(sessionsList))
				for _, e := range sessionsList {
					if em, ok := e.(map[string]any); ok && sids[strVal(em["id"])] {
						continue
					}
					newList = append(newList, e)
				}
				if len(newList) != len(sessionsList) {
					doc["sessions"] = newList
					if out, merr := marshalPrettyJSON(doc); merr == nil {
						_ = AtomicWriteBytes(fhFile, out)
					}
				}
			}
		}
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedIDs,
		Skipped:       skipped,
	}, nil
}

func (a *KimiArchiver) ScanCaches() ([]CacheAdvisory, error) {
	root := a.root()
	if root == "" {
		return nil, nil
	}
	si := filepath.Join(root, "search-index")
	if isExistingDir(si) {
		if sz := DirSizeBytes(si); sz > 0 {
			return []CacheAdvisory{
				{
					ID:              "kimi/search-index",
					Agent:           a.Agent(),
					Path:            si,
					Bytes:           sz,
					Description:     "Kimi Code rebuildable generational FTS search index",
					SafeWhenOffline: true,
				},
			}, nil
		}
	}
	return nil, nil
}

func (a *KimiArchiver) CheckCacheSafe(_ CacheAdvisory) string {
	root := a.root()
	if root == "" {
		return ""
	}
	return a.searchIndexLockedReason(root)
}

func (a *KimiArchiver) RestoreBundle(
	_ *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	dest := opts.TargetRoot
	if dest == "" && a.Cfg != nil {
		dest = a.Cfg.ProviderPath("kimi")
	}
	if dest == "" {
		return nil, model.NewArchiveError("no target root for kimi restore")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}

	sourceRoot := ""
	if rm := LoadExtractedRawManifest(rawDir); rm != nil && rm.RestoreSpec != nil {
		sourceRoot = strVal(rm.RestoreSpec["source_root"])
	}

	var restored []string
	for _, ef := range IterExtractedFiles(rawDir, "") {
		if strings.HasPrefix(ef.Relpath, "slices/") {
			continue
		}
		dst := filepath.Join(dest, filepath.FromSlash(ef.Relpath))
		if strings.HasPrefix(ef.Relpath, "files/") && pathExistsAny(dst) && !opts.Force {
			continue
		}
		if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
			return nil, err
		}
		// Rewrite absolute source_root paths inside state.json when restoring to a different root.
		// Handle both raw paths and JSON-escaped paths (required on Windows where "\" becomes "\\").
		if strings.HasSuffix(ef.Relpath, "/state.json") && sourceRoot != "" && dest != sourceRoot {
			if rawTxt, rerr := os.ReadFile(dst); rerr == nil {
				txt := string(rawTxt)
				updated := txt
				if strings.Contains(updated, sourceRoot) {
					updated = strings.ReplaceAll(updated, sourceRoot, dest)
				}
				if srcEnc, err1 := json.Marshal(sourceRoot); err1 == nil {
					if dstEnc, err2 := json.Marshal(dest); err2 == nil {
						srcInner := string(srcEnc[1 : len(srcEnc)-1])
						dstInner := string(dstEnc[1 : len(dstEnc)-1])
						if srcInner != sourceRoot && strings.Contains(updated, srcInner) {
							updated = strings.ReplaceAll(updated, srcInner, dstInner)
						}
					}
				}
				if updated != txt {
					_ = os.WriteFile(dst, []byte(updated), 0o644)
				}
			}
		}
		restored = append(restored, dst)
	}

	// Re-insert into session_index.jsonl if slice exists.
	if idxSlice := FindExtractedFile(rawDir, "slices/session_index.jsonl"); idxSlice != "" {
		if rawSlice, err := os.ReadFile(idxSlice); err == nil {
			var buf bytes.Buffer
			for _, ln := range bytes.Split(rawSlice, []byte{'\n'}) {
				if len(bytes.TrimSpace(ln)) == 0 {
					continue
				}
				compact := bytes.ReplaceAll(ln, []byte{' '}, nil)
				if bytes.Contains(compact, []byte(`"deleted":true`)) {
					continue
				}
				buf.Write(ln)
				buf.WriteByte('\n')
			}
			if buf.Len() > 0 {
				idxDst := filepath.Join(dest, "session_index.jsonl")
				if f, oerr := os.OpenFile(idxDst, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); oerr == nil {
					_, _ = f.Write(buf.Bytes())
					_ = f.Close()
					restored = append(restored, idxDst)
				}
			}
		}
	}

	// Re-insert into session-index-v5.sqlite if DB and slice exist.
	if dbSlice := FindExtractedFile(rawDir, "slices/session-index-v5.jsonl"); dbSlice != "" {
		idxDB := filepath.Join(dest, "database", "session-index-v5.sqlite")
		if isRegularFile(idxDB) {
			if sliceData, err := os.ReadFile(dbSlice); err == nil {
				if conn, cerr := OpenSQLiteReadWrite(idxDB, 10000); cerr == nil {
					if tx, terr := conn.Begin(); terr == nil {
						_, _ = SQLiteInsertJSONLRows(tx, "session_summary", sliceData, &SQLiteInsertOptions{Force: true})
						_ = tx.Commit()
					}
					_ = conn.Close()
				}
			}
		}
	}

	return &RestoreBundleResult{
		RestoredPaths: restored,
		TargetRoot:    dest,
	}, nil
}

// ---------------------------------------------------------------------------
// 4. dsh (DeepSeek Harness) Archiver
// ---------------------------------------------------------------------------

func dshDecompressBytes(path string) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	dec, err := zstd.NewReader(fh)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	return io.ReadAll(dec)
}

func dshReadHeader(path string) map[string]any {
	fh, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()

	var firstLine []byte
	if strings.HasSuffix(path, ".zstd") {
		dec, err := zstd.NewReader(fh)
		if err != nil {
			return nil
		}
		defer dec.Close()
		reader := bufio.NewReaderSize(dec, 64*1024)
		line, _ := reader.ReadBytes('\n')
		firstLine = line
	} else {
		reader := bufio.NewReaderSize(fh, 64*1024)
		line, _ := reader.ReadBytes('\n')
		firstLine = line
	}
	var obj map[string]any
	if err := json.Unmarshal(provider.StripUTF8BOM(firstLine), &obj); err != nil {
		return nil
	}
	return obj
}

func dshExtractToolResultText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, block := range c {
			switch b := block.(type) {
			case string:
				if b != "" {
					parts = append(parts, b)
				}
			case map[string]any:
				if t, ok := b["text"].(string); ok && t != "" {
					parts = append(parts, t)
				} else if strVal(b["type"]) == "tool-result" {
					if nested := dshExtractToolResultText(b["content"]); nested != "" {
						parts = append(parts, nested)
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func parseDshRawJSONL(
	rawJSONL []byte,
	sessionMeta *model.SessionMeta,
	relEntry string,
) ([]model.MessageRecord, []map[string]any, []map[string]any) {
	type pendingEntry struct {
		rec    *model.MessageRecord
		rawObj map[string]any
		lineNo int
	}
	type callRef struct {
		rec *model.MessageRecord
		idx int
	}

	var pending []pendingEntry
	lastCall := make(map[string]callRef)
	currentModel := ""

	lines := bytes.Split(rawJSONL, []byte{'\n'})
	for idx, raw := range lines {
		lineNo := idx + 1
		if lineNo == 1 {
			raw = provider.StripUTF8BOM(raw)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var rec map[string]any
		if json.Unmarshal(raw, &rec) != nil || rec == nil {
			continue
		}
		rtype := strVal(rec["type"])
		ts, _ := anyToInt64(rec["time"])
		if ts > 0 {
			if sessionMeta.FirstTS == 0 || ts < sessionMeta.FirstTS {
				sessionMeta.FirstTS = ts
			}
			if ts > sessionMeta.LastTS {
				sessionMeta.LastTS = ts
			}
		}

		switch rtype {
		case "session":
			if cwd := strVal(rec["cwd"]); cwd != "" {
				sessionMeta.Cwd = cwd
			}
			if strVal(rec["origin"]) == "subagent" {
				sessionMeta.Subagent = true
			}
			parent := firstNonEmptyStr(rec["parentSession"], rec["parentId"], rec["parentSessionId"])
			if parent != "" && sessionMeta.ParentSessionID == "" {
				sessionMeta.ParentSessionID = parent
			}
			if created, _ := anyToInt64(rec["createdAt"]); created > 0 {
				if sessionMeta.FirstTS == 0 || created < sessionMeta.FirstTS {
					sessionMeta.FirstTS = created
				}
			}
			continue

		case "session/title":
			data, _ := rec["data"].(map[string]any)
			t := ""
			if data != nil {
				t = strVal(data["title"])
			}
			if t == "" {
				t = strVal(rec["title"])
			}
			if strings.TrimSpace(t) != "" {
				sessionMeta.Title = strings.TrimSpace(t)
			}
			continue

		case "request/header":
			if data, ok := rec["data"].(map[string]any); ok {
				if hdr, ok := data["header"].(map[string]any); ok {
					if cfgMap, ok := hdr["config"].(map[string]any); ok {
						if m := strVal(cfgMap["model"]); m != "" {
							currentModel = m
						}
					}
				}
			}
			continue
		}

		data, _ := rec["data"].(map[string]any)
		if data == nil {
			continue
		}

		if rtype == "response/usage" || rtype == "usage" {
			uSrc := any(data)
			if um, ok := data["usage"].(map[string]any); ok {
				uSrc = um
			}
			if u := provider.ParseUsageDict(uSrc, nil, nil); u != nil {
				for i := len(pending) - 1; i >= 0; i-- {
					if pending[i].rec.Role == "assistant" {
						if pending[i].rec.Usage == nil {
							pending[i].rec.Usage = u
						} else {
							pending[i].rec.Usage.Add(u)
						}
						break
					}
				}
			}
			continue
		}

		if rtype == "tool/result" {
			msg, _ := data["message"].(map[string]any)
			if msg != nil {
				callID := strVal(msg["toolCallId"])
				content := msg["content"]
				// v0 nests toolCallId inside content[{"type":"tool-result","toolCallId":...,"content":[...]}]
				if callID == "" {
					if blks, ok := content.([]any); ok {
						for _, blk := range blks {
							bm, ok := blk.(map[string]any)
							if !ok || strVal(bm["type"]) != "tool-result" {
								continue
							}
							cid := strVal(bm["toolCallId"])
							out := dshExtractToolResultText(bm["content"])
							if cref, ok := lastCall[cid]; ok && cref.rec != nil && cref.idx < len(cref.rec.Tools) {
								call := &cref.rec.Tools[cref.idx]
								call.Output = out
								call.ResultPreview = model.Truncate(out, 500)
								if boolVal(bm["isError"]) || boolVal(msg["isError"]) || boolVal(data["isError"]) {
									call.IsError = true
								}
							}
						}
					}
					continue
				}
				out := dshExtractToolResultText(content)
				if cref, ok := lastCall[callID]; ok && cref.rec != nil && cref.idx < len(cref.rec.Tools) {
					call := &cref.rec.Tools[cref.idx]
					call.Output = out
					call.ResultPreview = model.Truncate(out, 500)
					if boolVal(msg["isError"]) || boolVal(data["isError"]) {
						call.IsError = true
					}
				}
			}
			continue
		}

		var role, modelName string
		var blocks any
		var usage *model.UsageStats
		switch rtype {
		case "user/message":
			role = "user"
			blocks = data["content"]
		case "assistant/message":
			msg, _ := data["message"].(map[string]any)
			if msg != nil {
				role = strVal(msg["role"])
				blocks = msg["content"]
				if source, ok := msg["source"].(map[string]any); ok {
					modelName = strVal(source["model"])
				}
				if modelName == "" {
					modelName = currentModel
				}
				rawU := data["usage"]
				if rawU == nil {
					rawU = msg["usage"]
				}
				if rawU != nil {
					usage = provider.ParseUsageDict(rawU, nil, nil)
				}
			}
		default:
			continue
		}

		if role != "user" && role != "assistant" {
			continue
		}

		var texts []string
		var reasoning []string
		var tools []model.ToolCall
		var newCallIDs []struct {
			id  string
			idx int
		}

		switch b := blocks.(type) {
		case string:
			texts = append(texts, b)
		case []any:
			for _, item := range b {
				bm, ok := item.(map[string]any)
				if !ok || bm == nil {
					continue
				}
				switch strVal(bm["type"]) {
				case "text":
					if s, ok := bm["text"].(string); ok {
						texts = append(texts, s)
					}
				case "reasoning":
					if s, ok := bm["text"].(string); ok {
						reasoning = append(reasoning, s)
					}
				case "tool-call":
					args := bm["arguments"]
					if s, ok := args.(string); ok {
						var parsed any
						if json.Unmarshal([]byte(s), &parsed) == nil {
							args = parsed
						}
					}
					cid := strVal(bm["id"])
					call := model.ToolCall{
						Name:         strVal(bm["name"]),
						InputSummary: provider.SummarizeInput(args),
						Input:        args,
						CallID:       cid,
					}
					tools = append(tools, call)
					if cid != "" {
						newCallIDs = append(newCallIDs, struct {
							id  string
							idx int
						}{id: cid, idx: len(tools) - 1})
					}
				}
			}
		}

		effTS := ts
		if effTS == 0 {
			effTS = sessionMeta.FirstTS
		}
		record := &model.MessageRecord{
			Agent:     "dsh",
			SessionID: sessionMeta.SessionID,
			TSMs:      effTS,
			Role:      role,
			Text:      joinNonEmptyStrings(texts, "\n"),
			Reasoning: joinNonEmptyStrings(reasoning, "\n"),
			Tools:     tools,
			Locator:   model.NewJSONLZstLocator(sessionMeta.FilePath, lineNo),
			Subagent:  sessionMeta.Subagent,
			Cwd:       sessionMeta.Cwd,
			Model:     modelName,
			Usage:     usage,
		}
		for _, nc := range newCallIDs {
			lastCall[nc.id] = callRef{rec: record, idx: nc.idx}
		}
		pending = append(pending, pendingEntry{rec: record, rawObj: rec, lineNo: lineNo})
	}

	messages := make([]model.MessageRecord, 0, len(pending))
	rawRefs := make([]map[string]any, 0, len(pending))
	extras := make([]map[string]any, 0, len(pending))
	for _, pe := range pending {
		messages = append(messages, *pe.rec)
		rawRefs = append(rawRefs, map[string]any{
			"member": "raw/transcripts.tar.zst",
			"entry":  relEntry,
			"line":   pe.lineNo,
		})
		extra := make(map[string]any)
		if seq, ok := pe.rawObj["seq"]; ok && seq != nil {
			extra["seq"] = seq
		}
		extras = append(extras, extra)
	}
	return messages, rawRefs, extras
}

// DshArchiver implements AgentArchiver for dsh (DeepSeek Harness).
type DshArchiver struct {
	BaseArchiver
}

// NewDshArchiver constructs a dsh archiver bound to cfg.
func NewDshArchiver(cfg *config.Config) AgentArchiver {
	return &DshArchiver{BaseArchiver: BaseArchiver{Cfg: cfg}}
}

func (a *DshArchiver) Agent() string { return "dsh" }

func (a *DshArchiver) root() string {
	if a.Cfg == nil {
		return ""
	}
	p := a.Cfg.ProviderPath("dsh")
	if !isExistingDir(p) {
		return ""
	}
	return p
}

func (a *DshArchiver) sqliteBackendReason(root string, sessionIDs []string) string {
	segDir := filepath.Join(root, "sessions", ".segments")
	if pathExistsAny(filepath.Join(segDir, "sessions.sqlite")) {
		return "dsh SQLite persistence backend (.segments/sessions.sqlite) detected; refusing direct directory mutation"
	}
	if isExistingDir(segDir) && len(sessionIDs) > 0 {
		for _, sid := range sessionIDs {
			sum := sha256.Sum256([]byte(sid))
			h := hex.EncodeToString(sum[:])
			if pathExistsAny(filepath.Join(segDir, h+".json")) {
				return fmt.Sprintf("dsh .segments marker present for %s", sid)
			}
		}
	}
	return ""
}

func (a *DshArchiver) searchCacheHasLiveWriters(root string) bool {
	scDir := filepath.Join(root, "cache", "session-search")
	dbs, err := filepath.Glob(filepath.Join(scDir, "*.sqlite"))
	if err != nil {
		return false
	}
	for _, dbPath := range dbs {
		conn, cerr := OpenSQLiteReadonly(dbPath, "")
		if cerr != nil {
			continue
		}
		live := false
		if SQLiteTableExists(conn, "writers") {
			if rows, qerr := conn.Query("SELECT pid FROM writers"); qerr == nil {
				for rows.Next() {
					var pid int
					if rows.Scan(&pid) == nil && PIDIsAlive(pid) {
						live = true
						break
					}
				}
				_ = rows.Close()
			}
		}
		_ = conn.Close()
		if live {
			return true
		}
	}
	return false
}

func (a *DshArchiver) archivedIDSet(root string) map[string]bool {
	archived := make(map[string]bool)
	ws := filepath.Join(root, "storages", "workspace.json")
	if raw, err := os.ReadFile(ws); err == nil {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil && doc != nil {
			if g, ok := doc["global"].(map[string]any); ok {
				for _, sid := range parseStringSlice(g["archivedSessionIds"]) {
					archived[sid] = true
				}
			}
		}
	}
	ledger := filepath.Join(root, "dsh-session-archive", "archive-ledger.json")
	if raw, err := os.ReadFile(ledger); err == nil {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil && doc != nil {
			if entries, ok := doc["entries"].(map[string]any); ok {
				for k := range entries {
					archived[k] = true
				}
			}
		}
	}
	return archived
}

type dshSessionFile struct {
	version int
	isZstd  bool
	path    string
}

func (a *DshArchiver) findSessionFiles(sessionDir string) []dshSessionFile {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return nil
	}
	var found []dshSessionFile
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		m := dshVerRe.FindStringSubmatch(ent.Name())
		if m == nil {
			continue
		}
		ver := 0
		if m[1] != "" {
			ver, _ = strconv.Atoi(m[1])
		}
		found = append(found, dshSessionFile{
			version: ver,
			isZstd:  m[2] != "",
			path:    filepath.Join(sessionDir, ent.Name()),
		})
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].version != found[j].version {
			return found[i].version > found[j].version
		}
		if found[i].isZstd != found[j].isZstd {
			return found[i].isZstd && !found[j].isZstd
		}
		return found[i].path < found[j].path
	})
	return found
}

type dshMemberMeta struct {
	DirID           string
	HdrID           string
	BareID          string
	ProjSlug        string
	SessDir         string
	AuthPath        string
	AuthVer         int
	AuthZstd        bool
	AllFiles        []string
	ParentSessionID string
	IsSub           bool
	Cwd             string
	Title           string
	FirstTS         int64
	LastTS          int64
	Projcache       string
}

func (a *DshArchiver) DiscoverTrees(_ ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error) {
	root := a.root()
	if root == "" {
		return nil, nil
	}
	sessionsRoot := filepath.Join(root, "sessions")
	projEntries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		return nil, nil
	}
	archivedIDs := a.archivedIDSet(root)

	type dshNode struct {
		dirID     string
		hdrID     string
		bareID    string
		projSlug  string
		sessDir   string
		authPath  string
		authVer   int
		authZstd  bool
		allFiles  []string
		parentRaw string
		isSub     bool
		cwd       string
		title     string
		firstTS   int64
		lastTS    int64
		projcache string
	}
	nodes := make(map[string]*dshNode)
	aliasToKey := make(map[string]string)

	sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })
	for _, pe := range projEntries {
		if pe.Name() == ".segments" {
			continue
		}
		projDir := filepath.Join(sessionsRoot, pe.Name())
		lst, lerr := os.Lstat(projDir)
		if lerr != nil || !lst.IsDir() || lst.Mode()&os.ModeSymlink != 0 {
			continue
		}
		sessEntries, rerr := os.ReadDir(projDir)
		if rerr != nil {
			continue
		}
		sort.Slice(sessEntries, func(i, j int) bool { return sessEntries[i].Name() < sessEntries[j].Name() })
		for _, se := range sessEntries {
			if strings.Contains(se.Name(), "~deleting-") {
				continue
			}
			sessDir := filepath.Join(projDir, se.Name())
			slst, slerr := os.Lstat(sessDir)
			if slerr != nil || !slst.IsDir() || slst.Mode()&os.ModeSymlink != 0 {
				continue
			}
			sfiles := a.findSessionFiles(sessDir)
			if len(sfiles) == 0 {
				continue
			}
			auth := sfiles[0]
			hdr := dshReadHeader(auth.path)
			dirID := se.Name()
			hdrID := strVal(hdr["id"])
			parentRaw := firstNonEmptyStr(hdr["parentSession"], hdr["parentId"], hdr["parentSessionId"])
			origin := strVal(hdr["origin"])
			isSub := origin == "subagent" || (!strings.HasPrefix(dirID, "session-") && parentRaw != "")
			cwd := strVal(hdr["cwd"])
			createdAt, _ := anyToInt64(hdr["createdAt"])
			var mtimeMs int64
			if st, serr := os.Stat(auth.path); serr == nil {
				mtimeMs = st.ModTime().UnixMilli()
			}
			baseForBare := hdrID
			if baseForBare == "" {
				baseForBare = dirID
			}
			bare := strings.TrimPrefix(baseForBare, "session-")
			title := ""
			pcFile := filepath.Join(root, "storages", "session_projcache", "sessions", bare+".json")
			pcPath := ""
			if isRegularFile(pcFile) {
				pcPath = pcFile
				if rawPC, perr := os.ReadFile(pcFile); perr == nil {
					var pc map[string]any
					if json.Unmarshal(rawPC, &pc) == nil && pc != nil {
						if t, ok := pc["title"].(string); ok {
							title = t
						}
					}
				}
			}

			allFilePaths := make([]string, len(sfiles))
			for i, sf := range sfiles {
				allFilePaths[i] = sf.path
			}
			firstTS := createdAt
			if firstTS == 0 {
				firstTS = mtimeMs
			}
			lastTS := max(createdAt, mtimeMs)

			nodes[dirID] = &dshNode{
				dirID:     dirID,
				hdrID:     hdrID,
				bareID:    bare,
				projSlug:  pe.Name(),
				sessDir:   sessDir,
				authPath:  auth.path,
				authVer:   auth.version,
				authZstd:  auth.isZstd,
				allFiles:  allFilePaths,
				parentRaw: parentRaw,
				isSub:     isSub,
				cwd:       cwd,
				title:     title,
				firstTS:   firstTS,
				lastTS:    lastTS,
				projcache: pcPath,
			}
			aliasToKey[dirID] = dirID
			if hdrID != "" {
				if _, exists := aliasToKey[hdrID]; !exists {
					aliasToKey[hdrID] = dirID
				}
				if _, exists := aliasToKey["session-"+hdrID]; !exists {
					aliasToKey["session-"+hdrID] = dirID
				}
			}
			if _, exists := aliasToKey[bare]; !exists {
				aliasToKey[bare] = dirID
			}
		}
	}

	// Build parent -> children graph across ALL projects.
	children := make(map[string][]string, len(nodes))
	resolvedParent := make(map[string]string, len(nodes))
	for key, info := range nodes {
		pkey := ""
		if info.parentRaw != "" {
			if resolved, ok := aliasToKey[info.parentRaw]; ok && resolved != key {
				pkey = resolved
			}
		}
		resolvedParent[key] = pkey
		if pkey != "" {
			children[pkey] = append(children[pkey], key)
		}
	}

	var roots []string
	var allKeys []string
	for k := range nodes {
		allKeys = append(allKeys, k)
		if resolvedParent[k] == "" {
			roots = append(roots, k)
		}
	}
	sort.Strings(roots)
	sort.Strings(allKeys)

	visitedGlobal := make(map[string]bool, len(nodes))
	var items []ArchivePlanItem

	buildFamily := func(rootKey string) {
		var order []string
		queue := []string{rootKey}
		seenLocal := make(map[string]bool)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if seenLocal[cur] {
				continue
			}
			seenLocal[cur] = true
			visitedGlobal[cur] = true
			order = append(order, cur)
			chList := copyStrings(children[cur])
			sort.Strings(chList)
			for _, ch := range chList {
				if !seenLocal[ch] {
					queue = append(queue, ch)
				}
			}
		}

		if sessionIDs != nil {
			matchedAny := false
			for _, k := range order {
				n := nodes[k]
				if _, ok := sessionIDs[k]; ok {
					matchedAny = true
					break
				}
				if _, ok := sessionIDs[n.hdrID]; ok {
					matchedAny = true
					break
				}
				if _, ok := sessionIDs[n.bareID]; ok {
					matchedAny = true
					break
				}
			}
			if !matchedAny {
				return
			}
		}

		rinfo := nodes[rootKey]
		orphanSub := rinfo.isSub && rinfo.parentRaw != ""
		var est int64
		fps := make(map[string]Fingerprint)
		firstTS := rinfo.firstTS
		lastTS := rinfo.lastTS
		nativeArch := false
		members := make([]dshMemberMeta, 0, len(order))

		for _, k := range order {
			n := nodes[k]
			if archivedIDs[n.dirID] || archivedIDs[n.bareID] || archivedIDs[n.hdrID] {
				nativeArch = true
			}
			if n.firstTS > 0 && (firstTS == 0 || n.firstTS < firstTS) {
				firstTS = n.firstTS
			}
			if n.lastTS > lastTS {
				lastTS = n.lastTS
			}
			est += DirSizeBytes(n.sessDir)
			if n.projcache != "" {
				est += DirSizeBytes(n.projcache)
			}
			for _, f := range n.allFiles {
				if fp, ok := PathFingerprint(f); ok {
					fps[f] = fp
				}
			}
			parentID := resolvedParent[k]
			if parentID == "" {
				parentID = n.parentRaw
			}
			members = append(members, dshMemberMeta{
				DirID:           n.dirID,
				HdrID:           n.hdrID,
				BareID:          n.bareID,
				ProjSlug:        n.projSlug,
				SessDir:         n.sessDir,
				AuthPath:        n.authPath,
				AuthVer:         n.authVer,
				AuthZstd:        n.authZstd,
				AllFiles:        n.allFiles,
				ParentSessionID: parentID,
				IsSub:           k != rootKey || orphanSub,
				Cwd:             n.cwd,
				Title:           n.title,
				FirstTS:         n.firstTS,
				LastTS:          n.lastTS,
				Projcache:       n.projcache,
			})
		}

		items = append(items, ArchivePlanItem{
			Agent:              a.Agent(),
			RootSessionID:      rootKey,
			SessionIDs:         order,
			Title:              rinfo.title,
			Cwd:                rinfo.cwd,
			FirstTS:            firstTS,
			LastTS:             lastTS,
			EstimatedBytes:     est,
			NativeArchived:     nativeArch,
			OrphanSubagent:     orphanSub,
			SourceFingerprints: fps,
			Meta: map[string]any{
				"root":    root,
				"members": members,
			},
		})
	}

	for _, rk := range roots {
		buildFamily(rk)
	}
	for _, k := range allKeys {
		if !visitedGlobal[k] {
			buildFamily(k)
		}
	}
	return items, nil
}

func dshMembersFromMeta(meta map[string]any) []dshMemberMeta {
	if meta == nil {
		return nil
	}
	if members, ok := meta["members"].([]dshMemberMeta); ok {
		return members
	}
	return nil
}

func (a *DshArchiver) CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string {
	root := a.root()
	if root == "" {
		return ""
	}
	if sqlReason := a.sqliteBackendReason(root, item.SessionIDs); sqlReason != "" {
		return sqlReason
	}

	// Acquire non-blocking flock across ENTIRE connected family.
	var acquired []*FileLock
	defer func() {
		for _, lk := range acquired {
			_ = ReleaseFileLock(lk)
		}
	}()
	var watchFiles []string
	for _, m := range dshMembersFromMeta(item.Meta) {
		lockFile := filepath.Join(m.SessDir, "session.lock")
		if pathExistsAny(lockFile) {
			lk, err := TryNonBlockingFileLock(lockFile, false)
			if err != nil {
				if errors.Is(err, ErrFileLocked) || pathExistsAny(lockFile) {
					return fmt.Sprintf("dsh session.lock held for %s", m.DirID)
				}
			}
			if lk != nil {
				acquired = append(acquired, lk)
			}
		}
		watchFiles = append(watchFiles, m.AllFiles...)
	}

	grace := opts.EffectiveGraceSeconds()
	if IsRecentMTime(MaxMTimeNS(watchFiles), grace) {
		return fmt.Sprintf("dsh session modified within %ds grace window", grace)
	}
	return ""
}

type dshAttachmentRef struct {
	absPath  string
	relpath  string
	category string
}

func (a *DshArchiver) collectReferencedAttachments(root string, rawJSONLBlobs [][]byte) []dshAttachmentRef {
	attRoot := filepath.Join(root, "attachments", "v1")
	if !isExistingDir(attRoot) {
		return nil
	}
	hashes := make(map[string]bool)
	for _, blob := range rawJSONLBlobs {
		for _, h := range sha256HexRe.FindAllString(string(blob), -1) {
			hashes[h] = true
		}
	}
	var out []dshAttachmentRef
	seen := make(map[string]bool)
	for _, h := range sortedMapKeys(hashes) {
		prefix := h[:2]
		objP := filepath.Join(attRoot, "objects", prefix, h)
		if lst, err := os.Lstat(objP); err == nil && lst.Mode().IsRegular() {
			rel := fmt.Sprintf("attachments/v1/objects/%s/%s", prefix, h)
			if !seen[rel] {
				seen[rel] = true
				out = append(out, dshAttachmentRef{absPath: objP, relpath: rel, category: "media"})
			}
		}
		fobjP := filepath.Join(attRoot, "file-objects", prefix, h)
		if lst, err := os.Lstat(fobjP); err == nil && lst.Mode().IsRegular() {
			rel := fmt.Sprintf("attachments/v1/file-objects/%s/%s", prefix, h)
			if !seen[rel] {
				seen[rel] = true
				out = append(out, dshAttachmentRef{absPath: fobjP, relpath: rel, category: "media"})
			}
		}
		filesDir := filepath.Join(attRoot, "files", prefix, h)
		if lst, err := os.Lstat(filesDir); err == nil && lst.IsDir() && lst.Mode()&os.ModeSymlink == 0 {
			if entries, rerr := os.ReadDir(filesDir); rerr == nil {
				sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
				for _, ent := range entries {
					fp := filepath.Join(filesDir, ent.Name())
					if flst, flerr := os.Lstat(fp); flerr == nil && flst.Mode().IsRegular() {
						rel := fmt.Sprintf("attachments/v1/files/%s/%s/%s", prefix, h, ent.Name())
						if !seen[rel] {
							seen[rel] = true
							out = append(out, dshAttachmentRef{absPath: fp, relpath: rel, category: "media"})
						}
					}
				}
			}
		}
	}
	return out
}

func (a *DshArchiver) CollectTree(item *ArchivePlanItem, _ ArchiveOptions) (*CollectResult, error) {
	root := a.root()
	if root == "" {
		return nil, model.NewArchiveError("dsh root directory not found")
	}

	var canonicalSessions []archive.CanonicalSessionInput
	var rawEntries []archive.RawEntry
	seenRel := make(map[string]bool)
	var allJSONLBlobs [][]byte
	unwrappedMap := make(map[string]string)
	familyAliases := make(map[string]bool)

	addEntry := func(e *archive.RawEntry) {
		if e == nil || seenRel[e.Relpath] {
			return
		}
		seenRel[e.Relpath] = true
		rawEntries = append(rawEntries, *e)
	}

	for _, m := range dshMembersFromMeta(item.Meta) {
		for _, alias := range []string{m.DirID, m.HdrID, m.BareID} {
			if alias != "" {
				familyAliases[alias] = true
			}
		}

		var authRawJSONL []byte
		authUnwrappedRel := ""

		for _, fpath := range m.AllFiles {
			if !isRegularFile(fpath) {
				continue
			}
			wasZstd := strings.HasSuffix(fpath, ".zstd")
			var rawBytes []byte
			var rerr error
			if wasZstd {
				rawBytes, rerr = dshDecompressBytes(fpath)
			} else {
				rawBytes, rerr = os.ReadFile(fpath)
			}
			if rerr != nil {
				return nil, rerr
			}
			allJSONLBlobs = append(allJSONLBlobs, rawBytes)
			baseName := filepath.Base(fpath)
			unwrappedName := baseName
			if wasZstd {
				unwrappedName = strings.TrimSuffix(baseName, ".zstd")
			}
			rel := fmt.Sprintf("sessions/%s/%s/%s", m.ProjSlug, m.DirID, unwrappedName)
			origSHA := BytesSHA256(rawBytes)
			codec := ""
			if wasZstd {
				codec = "zstd"
				unwrappedMap[rel] = fmt.Sprintf("sessions/%s/%s/%s", m.ProjSlug, m.DirID, baseName)
			}
			var mtimeNS int64
			if st, serr := os.Stat(fpath); serr == nil {
				mtimeNS = st.ModTime().UnixNano()
			}
			addEntry(&archive.RawEntry{
				Relpath:        rel,
				Data:           rawBytes,
				Category:       "transcript",
				CodecUnwrapped: codec,
				OriginalSHA256: origSHA,
				MtimeNs:        mtimeNS,
				Extra: map[string]any{
					"original_filename": baseName,
					"session_id":        m.DirID,
				},
			})
			if fpath == m.AuthPath {
				authRawJSONL = rawBytes
				authUnwrappedRel = rel
			}
		}

		smeta := model.SessionMeta{
			Agent:           a.Agent(),
			SessionID:       m.DirID,
			Title:           m.Title,
			Cwd:             m.Cwd,
			FilePath:        m.AuthPath,
			FirstTS:         m.FirstTS,
			LastTS:          m.LastTS,
			Subagent:        m.IsSub,
			ParentSessionID: m.ParentSessionID,
			Sources:         []string{m.AuthPath},
		}
		msgs, rrefs, extras := parseDshRawJSONL(authRawJSONL, &smeta, authUnwrappedRel)
		subKind := ""
		if smeta.Subagent {
			subKind = "subagent"
		}
		canonicalSessions = append(canonicalSessions, archive.CanonicalSessionInput{
			Meta:         smeta,
			Messages:     msgs,
			RawRefs:      rrefs,
			ExtraPerMsg:  extras,
			SubagentKind: subKind,
		})

		if m.Projcache != "" && isRegularFile(m.Projcache) {
			addEntry(CollectFileEntry(
				m.Projcache,
				fmt.Sprintf("storages/session_projcache/sessions/%s.json", m.BareID),
				"transcript",
				nil,
			))
		}
	}

	// Referenced content-addressed attachments/v1/*
	for _, att := range a.collectReferencedAttachments(root, allJSONLBlobs) {
		addEntry(CollectFileEntry(att.absPath, att.relpath, att.category, nil))
	}

	// workspace.json, archive-ledger.json, vision_toolkit_evidence.json slices
	wsFile := filepath.Join(root, "storages", "workspace.json")
	if raw, err := os.ReadFile(wsFile); err == nil {
		var wsDoc map[string]any
		if json.Unmarshal(raw, &wsDoc) == nil && wsDoc != nil {
			wsSlice := make(map[string]any)
			if g, ok := wsDoc["global"].(map[string]any); ok {
				for _, key := range []string{"archivedSessionIds", "pinnedSessionIds"} {
					var matched []string
					for _, x := range parseStringSlice(g[key]) {
						if familyAliases[x] {
							matched = append(matched, x)
						}
					}
					if len(matched) > 0 {
						wsSlice[key] = matched
					}
				}
			}
			if len(wsSlice) > 0 {
				if data, merr := marshalPrettyJSON(wsSlice); merr == nil {
					addEntry(&archive.RawEntry{
						Relpath:  "slices/workspace.json",
						Data:     data,
						Category: "transcript",
					})
				}
			}
		}
	}

	alFile := filepath.Join(root, "dsh-session-archive", "archive-ledger.json")
	if raw, err := os.ReadFile(alFile); err == nil {
		var alDoc map[string]any
		if json.Unmarshal(raw, &alDoc) == nil && alDoc != nil {
			if entries, ok := alDoc["entries"].(map[string]any); ok {
				subAL := make(map[string]any)
				for k, v := range entries {
					if familyAliases[k] {
						subAL[k] = v
					}
				}
				if len(subAL) > 0 {
					if data, merr := marshalPrettyJSON(subAL); merr == nil {
						addEntry(&archive.RawEntry{
							Relpath:  "slices/archive-ledger.json",
							Data:     data,
							Category: "transcript",
						})
					}
				}
			}
		}
	}

	visFile := filepath.Join(root, "storages", "vision_toolkit_evidence.json")
	if raw, err := os.ReadFile(visFile); err == nil {
		var vdoc []any
		if json.Unmarshal(raw, &vdoc) == nil {
			var matched []any
			for _, r := range vdoc {
				if rm, ok := r.(map[string]any); ok && familyAliases[strVal(rm["sessionId"])] {
					matched = append(matched, rm)
				}
			}
			if len(matched) > 0 {
				if data, merr := marshalPrettyJSON(matched); merr == nil {
					addEntry(&archive.RawEntry{
						Relpath:  "slices/vision_toolkit_evidence.json",
						Data:     data,
						Category: "sidecar",
					})
				}
			}
		}
	}

	return &CollectResult{
		Sessions:          canonicalSessions,
		RawEntries:        rawEntries,
		ExcludedRedundant: []string{"backups/upgrade-*", "cache/session-search/*"},
		NativeArchived:    item.NativeArchived,
		OrphanSubagent:    item.OrphanSubagent,
		IncludeNativeDB:   false,
		Restorable:        true,
		RestoreSpec: map[string]any{
			"agent":              a.Agent(),
			"root_session_id":    item.RootSessionID,
			"unwrapped_zstd_map": unwrappedMap,
			"source_root":        root,
		},
	}, nil
}

func (a *DshArchiver) PurgeTrees(items []ArchivePlanItem, _ ArchiveOptions) (*PurgeAgentResult, error) {
	root := a.root()
	if root == "" {
		return &PurgeAgentResult{PurgedRootIDs: []string{}, Skipped: []PurgeSkipItem{}}, nil
	}

	// Global SQLite persistence backend refusal.
	if sqlReason := a.sqliteBackendReason(root, nil); sqlReason != "" {
		return nil, model.NewArchiveActiveSessionError(sqlReason)
	}

	purgedRoots := make([]string, 0, len(items))
	skipped := make([]PurgeSkipItem, 0)
	allPurgedAliases := make(map[string]bool)

	type dirLock struct {
		dir string
		lk  *FileLock
	}

	for i := range items {
		item := items[i]
		members := dshMembersFromMeta(item.Meta)
		if sqlM := a.sqliteBackendReason(root, item.SessionIDs); sqlM != "" {
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: item.RootSessionID,
				Reason:        sqlM,
			})
			continue
		}

		// Acquire exclusive non-blocking flock on EVERY member BEFORE mutating ANY member!
		var lockHandles []dirLock
		lockFailedReason := ""
		for _, m := range members {
			if !isExistingDir(m.SessDir) {
				continue
			}
			lockFile := filepath.Join(m.SessDir, "session.lock")
			lk, err := TryNonBlockingFileLock(lockFile, true)
			if err != nil || lk == nil {
				lockFailedReason = fmt.Sprintf("dsh session.lock held for %s", m.DirID)
				break
			}
			lockHandles = append(lockHandles, dirLock{dir: m.SessDir, lk: lk})
		}

		if lockFailedReason != "" {
			for _, dl := range lockHandles {
				_ = ReleaseFileLock(dl.lk)
			}
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: item.RootSessionID,
				Reason:        lockFailedReason,
			})
			continue
		}

		// Atomic two-step deletion: rename to <name>~deleting-<12hex> -> SafeRmtree.
		// On Unix we keep flock held across Rename; on Windows NTFS forbids renaming a
		// directory while any file handle inside it is open, so release the handle first.
		var deletingDirs []string
		var renameErr error
		for j, dl := range lockHandles {
			delDir := filepath.Join(
				filepath.Dir(dl.dir),
				fmt.Sprintf("%s~deleting-%s", filepath.Base(dl.dir), randomHex(6)),
			)
			if runtime.GOOS == "windows" {
				_ = ReleaseFileLock(dl.lk)
				lockHandles[j].lk = nil
			}
			rerr := os.Rename(dl.dir, delDir)
			if lockHandles[j].lk != nil {
				_ = ReleaseFileLock(dl.lk)
				lockHandles[j].lk = nil
			}
			if rerr != nil {
				renameErr = rerr
				break
			}
			deletingDirs = append(deletingDirs, delDir)
		}
		if renameErr != nil {
			for _, dl := range lockHandles {
				if dl.lk != nil {
					_ = ReleaseFileLock(dl.lk)
				}
			}
			skipped = append(skipped, PurgeSkipItem{
				RootSessionID: item.RootSessionID,
				Reason:        renameErr.Error(),
			})
			continue
		}

		for _, ddir := range deletingDirs {
			_ = SafeRmtree(ddir)
		}

		for _, m := range members {
			pc := filepath.Join(root, "storages", "session_projcache", "sessions", m.BareID+".json")
			SafeUnlink(pc)
			for _, alias := range []string{m.DirID, m.HdrID, m.BareID} {
				if alias != "" {
					allPurgedAliases[alias] = true
				}
			}
		}
		purgedRoots = append(purgedRoots, item.RootSessionID)
	}

	// Offline cleanup of workspace.json & archive-ledger.json (NEVER touch shared attachments/v1/!).
	if len(allPurgedAliases) > 0 && !a.searchCacheHasLiveWriters(root) {
		wsFile := filepath.Join(root, "storages", "workspace.json")
		if raw, err := os.ReadFile(wsFile); err == nil {
			var wsDoc map[string]any
			if json.Unmarshal(raw, &wsDoc) == nil && wsDoc != nil {
				changed := false
				if g, ok := wsDoc["global"].(map[string]any); ok {
					for _, key := range []string{"archivedSessionIds", "pinnedSessionIds"} {
						if arr, ok := g[key].([]any); ok {
							nl := make([]any, 0, len(arr))
							for _, x := range arr {
								if allPurgedAliases[strVal(x)] {
									changed = true
									continue
								}
								nl = append(nl, x)
							}
							g[key] = nl
						}
					}
				}
				if tables, ok := wsDoc["tables"].(map[string]any); ok {
					if workspaces, ok := tables["workspaces"].(map[string]any); ok {
						for _, wv := range workspaces {
							wobj, ok := wv.(map[string]any)
							if !ok {
								continue
							}
							if arr, ok := wobj["sessionIds"].([]any); ok {
								nl := make([]any, 0, len(arr))
								for _, x := range arr {
									if allPurgedAliases[strVal(x)] {
										changed = true
										continue
									}
									nl = append(nl, x)
								}
								wobj["sessionIds"] = nl
							}
						}
					}
				}
				if changed {
					if out, merr := marshalPrettyJSON(wsDoc); merr == nil {
						_ = AtomicWriteBytes(wsFile, out)
					}
				}
			}
		}

		alFile := filepath.Join(root, "dsh-session-archive", "archive-ledger.json")
		if raw, err := os.ReadFile(alFile); err == nil {
			var alDoc map[string]any
			if json.Unmarshal(raw, &alDoc) == nil && alDoc != nil {
				if entries, ok := alDoc["entries"].(map[string]any); ok {
					changed := false
					for aid := range entries {
						if allPurgedAliases[aid] {
							delete(entries, aid)
							changed = true
						}
					}
					if changed {
						if out, merr := marshalPrettyJSON(alDoc); merr == nil {
							_ = AtomicWriteBytes(alFile, out)
						}
					}
				}
			}
		}
	}

	return &PurgeAgentResult{
		PurgedRootIDs: purgedRoots,
		Skipped:       skipped,
	}, nil
}

func (a *DshArchiver) ScanCaches() ([]CacheAdvisory, error) {
	root := a.root()
	if root == "" {
		return nil, nil
	}
	var advisories []CacheAdvisory
	backupsDir := filepath.Join(root, "backups")
	if matches, err := filepath.Glob(filepath.Join(backupsDir, "upgrade-*")); err == nil {
		sort.Strings(matches)
		for _, up := range matches {
			if sz := DirSizeBytes(up); sz > 0 {
				name := filepath.Base(up)
				advisories = append(advisories, CacheAdvisory{
					ID:              "dsh/backups/" + name,
					Agent:           a.Agent(),
					Path:            up,
					Bytes:           sz,
					Description:     fmt.Sprintf("dsh upgrade backup snapshot (%s)", name),
					SafeWhenOffline: true,
				})
			}
		}
	}
	sc := filepath.Join(root, "cache", "session-search")
	if isExistingDir(sc) {
		if sz := DirSizeBytes(sc); sz > 0 {
			advisories = append(advisories, CacheAdvisory{
				ID:              "dsh/cache/session-search",
				Agent:           a.Agent(),
				Path:            sc,
				Bytes:           sz,
				Description:     "dsh rebuildable SQLite FTS session search cache",
				SafeWhenOffline: true,
			})
		}
	}
	return advisories, nil
}

func (a *DshArchiver) CheckCacheSafe(advisory CacheAdvisory) string {
	root := a.root()
	if root == "" {
		return ""
	}
	if advisory.ID == "dsh/cache/session-search" && a.searchCacheHasLiveWriters(root) {
		return "dsh session-search cache has active writer process"
	}
	return ""
}

func (a *DshArchiver) RestoreBundle(
	_ *archive.BundleManifest,
	rawDir string,
	opts RestoreBundleOptions,
) (*RestoreBundleResult, error) {
	dest := opts.TargetRoot
	if dest == "" && a.Cfg != nil {
		dest = a.Cfg.ProviderPath("dsh")
	}
	if dest == "" {
		return nil, model.NewArchiveError("no target root for dsh restore")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}

	unwrappedMap := make(map[string]string)
	if rm := LoadExtractedRawManifest(rawDir); rm != nil {
		if rs, ok := rm.RestoreSpec["unwrapped_zstd_map"].(map[string]any); ok {
			for k, v := range rs {
				unwrappedMap[k] = strVal(v)
			}
		}
		for _, ent := range rm.Entries {
			if ent.CodecUnwrapped == "zstd" && ent.Relpath != "" {
				if _, exists := unwrappedMap[ent.Relpath]; !exists {
					if origFn := strVal(ent.Extra["original_filename"]); origFn != "" {
						dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(ent.Relpath)))
						if dir == "." {
							unwrappedMap[ent.Relpath] = origFn
						} else {
							unwrappedMap[ent.Relpath] = dir + "/" + origFn
						}
					} else {
						unwrappedMap[ent.Relpath] = ent.Relpath + ".zstd"
					}
				}
			}
		}
	}

	enc, err := zstd.NewWriter(
		nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(6)),
		zstd.WithEncoderCRC(true),
	)
	if err != nil {
		return nil, err
	}
	defer enc.Close()

	var restored []string
	for _, ef := range IterExtractedFiles(rawDir, "") {
		if strings.HasPrefix(ef.Relpath, "slices/") {
			continue
		}
		targetRel, isUnwrapped := unwrappedMap[ef.Relpath]
		if isUnwrapped || (strings.HasPrefix(ef.Relpath, "sessions/") && strings.HasSuffix(ef.Relpath, ".jsonl")) {
			if !isUnwrapped {
				if strings.HasSuffix(ef.Relpath, "/session.jsonl") {
					targetRel = strings.TrimSuffix(ef.Relpath, "session.jsonl") + "session.v4.jsonl.zstd"
				} else {
					targetRel = ef.Relpath + ".zstd"
				}
			}
			dst := filepath.Join(dest, filepath.FromSlash(targetRel))
			if pathExistsAny(dst) && !opts.Force {
				return nil, model.NewArchiveError(fmt.Sprintf("restore target already exists: %s", dst))
			}
			rawBytes, rerr := os.ReadFile(ef.AbsPath)
			if rerr != nil {
				return nil, rerr
			}
			compressed := enc.EncodeAll(rawBytes, nil)
			if werr := AtomicWriteBytes(dst, compressed); werr != nil {
				return nil, werr
			}
			restored = append(restored, dst)
			continue
		}

		dst := filepath.Join(dest, filepath.FromSlash(ef.Relpath))
		if strings.HasPrefix(ef.Relpath, "attachments/v1/") && pathExistsAny(dst) && !opts.Force {
			continue
		}
		if err := CopyRestoredFile(ef.AbsPath, dst, opts.Force); err != nil {
			return nil, err
		}
		restored = append(restored, dst)
	}

	return &RestoreBundleResult{
		RestoredPaths: restored,
		TargetRoot:    dest,
	}, nil
}

// ---------------------------------------------------------------------------
// Internal JSONL Collector Utilities
// ---------------------------------------------------------------------------

func findRecursiveJSONL(rootDir string) []string {
	var out []string
	_ = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".jsonl") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func metaStringSlice(meta map[string]any, key string) []string {
	if meta == nil {
		return nil
	}
	switch v := meta[key].(type) {
	case []string:
		return copyStrings(v)
	case []any:
		return parseStringSlice(v)
	default:
		return nil
	}
}

func firstNonEmptyStr(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func boolVal(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	default:
		return true
	}
}

func positiveFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, x > 0
	case int:
		return float64(x), x > 0
	case int64:
		return float64(x), x > 0
	case json.Number:
		if f, err := x.Float64(); err == nil && f > 0 {
			return f, true
		}
	}
	return 0, false
}

func joinNonEmptyStrings(parts []string, sep string) string {
	filtered := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			filtered = append(filtered, p)
		}
	}
	return strings.Join(filtered, sep)
}

func isAllDigitsStr(s string) bool {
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

func marshalPrettyJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
