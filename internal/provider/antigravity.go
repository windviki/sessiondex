package provider

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/windviki/sessiondex/internal/model"
)

var (
	agyUserRequestRe       = regexp.MustCompile(`(?s)<USER_REQUEST>\n?(.*?)\n?</USER_REQUEST>`)
	agyTaskMessageRe       = regexp.MustCompile(`(?s)\[Message\] timestamp=\S+ sender=(\S+) priority=\S+\s+content=(.*)`)
	agyMessageEndRe        = regexp.MustCompile(`\s*</SYSTEM_MESSAGE>\s*$`)
	agyAnnotationTitleRe   = regexp.MustCompile(`(?m)^title:"((?:[^"\\]|\\.)*)"`)
	agyStepOutputPointerRe = regexp.MustCompile(`(?:file://[^\s'"<>]*|[^\s'"<>]*)?\.system_generated[/\\]steps[/\\](\d+)[/\\]output\.txt`)
)

var agyArgKeys = map[string]string{
	"commandline": "command",
	"path":        "file_path",
	"target":      "pattern",
	"message":     "prompt",
}

// ResolveStepOutputFile hydrates truncated Antigravity tool outputs from
// brainDir (strictly read-only). When content points to
// .system_generated/steps/<n>/output.txt and that file resolves safely inside
// brainDir (preventing symlink escapes), it returns the full UTF-8 text.
func ResolveStepOutputFile(brainDir, content string) (string, bool) {
	if !strings.Contains(content, "output.txt") {
		return "", false
	}
	probe := model.Truncate(content, 2048)
	match := agyStepOutputPointerRe.FindStringSubmatch(probe)
	if len(match) < 2 {
		return "", false
	}
	stepNum := match[1]
	target := filepath.Join(brainDir, ".system_generated", "steps", stepNum, "output.txt")

	resolvedBase, err := filepath.Abs(brainDir)
	if err != nil {
		return "", false
	}
	if evalBase, err := filepath.EvalSymlinks(resolvedBase); err == nil {
		resolvedBase = evalBase
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", false
	}
	resolvedTarget, err = filepath.Abs(resolvedTarget)
	if err != nil {
		return "", false
	}

	rel, err := filepath.Rel(resolvedBase, resolvedTarget)
	if err != nil {
		return "", false
	}
	rel = filepath.Clean(rel)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	if !isFile(resolvedTarget) {
		return "", false
	}
	data, err := os.ReadFile(resolvedTarget)
	if err != nil {
		return "", false
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), true
}

func agyUserText(content string) string {
	if m := agyUserRequestRe.FindStringSubmatch(content); len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(content)
}

func agyToolArgs(args any) any {
	if s, ok := args.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			return map[string]any{"input": s}
		}
		args = parsed
	}
	if m, ok := args.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for k, v := range m {
			lk := strings.ToLower(k)
			if mapped, ok := agyArgKeys[lk]; ok {
				lk = mapped
			}
			out[lk] = v
		}
		return out
	}
	return args
}

// WorkspaceFromRaw decodes the first file:// workspace URI from an Antigravity
// conversation_summaries.workspace_uris JSON column (matching _workspace).
func WorkspaceFromRaw(raw any) string {
	var uris any
	switch v := raw.(type) {
	case string:
		if err := json.Unmarshal([]byte(v), &uris); err != nil {
			return ""
		}
	case []byte:
		if err := json.Unmarshal(v, &uris); err != nil {
			return ""
		}
	default:
		uris = raw
	}
	list, ok := uris.([]any)
	if !ok {
		return ""
	}
	for _, item := range list {
		if path := FileURIPath(item); path != "" {
			return path
		}
	}
	return ""
}

type agyLine struct {
	lineNo int
	offset int64
	raw    []byte
}

func readAgyLines(path string, offset int64, lineNo int) ([]agyLine, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	if offset > 0 {
		if _, err := fh.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
	}
	reader := bufio.NewReaderSize(fh, 64*1024)
	curOffset := offset
	var out []agyLine
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) == 0 {
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return out, readErr
			}
			break
		}
		if !bytes.HasSuffix(raw, []byte{'\n'}) {
			// Partially written trailing line; wait for next scan.
			break
		}
		lineNo++
		out = append(out, agyLine{lineNo: lineNo, offset: curOffset, raw: raw})
		curOffset += int64(len(raw))
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return out, readErr
		}
	}
	return out, nil
}

type agyMarks struct {
	endOffset    int64
	endLine      int
	rewindOffset int64
	rewindLine   int
}

func parseAgyTranscript(
	lines []agyLine,
	agent string,
	path string,
	session model.SessionMeta,
	forIndex bool,
	includeRaw bool,
	marks *agyMarks,
) []MessageWithRaw {
	if marks == nil {
		marks = &agyMarks{}
	}
	var out []MessageWithRaw
	var waiting *model.MessageRecord
	var waitingRaw map[string]any
	var waitingCalls []toolRef

	keep := func(record *model.MessageRecord, raw map[string]any) {
		if forIndex && record.Text == "" && record.Reasoning == "" && len(record.Tools) == 0 {
			return
		}
		var r map[string]any
		if includeRaw {
			r = raw
		}
		out = append(out, MessageWithRaw{Record: *record, Raw: r})
	}

	closeWaiting := func(settled bool) {
		if waiting == nil {
			return
		}
		rec, raw := waiting, waitingRaw
		waiting, waitingRaw, waitingCalls = nil, nil, nil
		if settled {
			marks.rewindOffset = 0
			marks.rewindLine = 0
		}
		keep(rec, raw)
	}

	for _, al := range lines {
		marks.endOffset = al.offset + int64(len(al.raw))
		marks.endLine = al.lineNo
		rawBytes := al.raw
		if al.lineNo == 1 {
			rawBytes = StripUTF8BOM(rawBytes)
		}
		var rec map[string]any
		if err := json.Unmarshal(rawBytes, &rec); err != nil || rec == nil {
			continue
		}
		rtype, _ := rec["type"].(string)
		tsMS := ParseISOMS(rec["created_at"])
		loc := model.NewJSONLLocator(path, al.lineNo)

		switch rtype {
		case "PLANNER_RESPONSE":
			closeWaiting(true)
			var calls []model.ToolCall
			if rawCalls, ok := rec["tool_calls"].([]any); ok {
				for _, item := range rawCalls {
					cm, ok := item.(map[string]any)
					if !ok || cm == nil {
						continue
					}
					rawArgs := cm["args"]
					var parsedArgs any
					if !forIndex {
						if s, ok := rawArgs.(string); ok {
							var p any
							if json.Unmarshal([]byte(s), &p) == nil {
								parsedArgs = p
							} else {
								parsedArgs = s
							}
						} else {
							parsedArgs = rawArgs
						}
					}
					calls = append(calls, model.ToolCall{
						Name:         asString(cm["name"]),
						InputSummary: SummarizeInput(agyToolArgs(rawArgs)),
						Input:        parsedArgs,
						CallID:       asString(cm["id"]),
					})
				}
			}
			text, _ := rec["content"].(string)
			thinking, _ := rec["thinking"].(string)
			record := &model.MessageRecord{
				Agent:     agent,
				SessionID: session.SessionID,
				TSMs:      tsMS,
				Role:      "assistant",
				Text:      text,
				Reasoning: thinking,
				Tools:     calls,
				Locator:   loc,
				Subagent:  session.Subagent,
				Cwd:       session.Cwd,
				Model:     asString(rec["model"]),
				Usage:     ParseUsageDict(rec, nil, boolPtr(false)),
			}
			if len(calls) > 0 {
				waiting = record
				waitingRaw = rec
				waitingCalls = make([]toolRef, len(calls))
				for i := range calls {
					waitingCalls[i] = toolRef{rec: record, idx: i}
				}
				marks.rewindOffset = al.offset
				marks.rewindLine = al.lineNo
			} else {
				keep(record, rec)
			}

		case "GENERIC":
			output, _ := rec["content"].(string)
			errStr, _ := rec["error"].(string)
			isErr := false
			if output == "" && errStr != "" {
				output = "error: " + errStr
				isErr = true
			}
			if len(waitingCalls) > 0 {
				capped := capToolOutput(output, forIndex)
				ref := waitingCalls[0]
				waitingCalls = waitingCalls[1:]
				if call := ref.get(); call != nil {
					call.Output = capped
					call.ResultPreview = model.Truncate(capped, 500)
					if isErr {
						call.IsError = true
					}
				}
				if len(waitingCalls) == 0 {
					closeWaiting(true)
				}
			} else if output != "" && waiting != nil && !forIndex {
				waiting.ToolResults = append(waiting.ToolResults, map[string]any{
					"preview": model.Truncate(output, 500),
				})
			}

		case "USER_INPUT":
			closeWaiting(true)
			content, _ := rec["content"].(string)
			record := &model.MessageRecord{
				Agent:     agent,
				SessionID: session.SessionID,
				TSMs:      tsMS,
				Role:      "user",
				Text:      agyUserText(content),
				Locator:   loc,
				Subagent:  session.Subagent,
				Cwd:       session.Cwd,
			}
			keep(record, rec)

		case "SYSTEM_MESSAGE":
			if asString(rec["source"]) == "SYSTEM" && session.Subagent {
				content, _ := rec["content"].(string)
				if m := agyTaskMessageRe.FindStringSubmatch(content); len(m) >= 3 && m[1] != session.SessionID {
					closeWaiting(true)
					body := strings.TrimSpace(agyMessageEndRe.ReplaceAllString(m[2], ""))
					record := &model.MessageRecord{
						Agent:     agent,
						SessionID: session.SessionID,
						TSMs:      tsMS,
						Role:      "user",
						Text:      body,
						Locator:   loc,
						Subagent:  session.Subagent,
						Cwd:       session.Cwd,
					}
					keep(record, rec)
				}
			}
		}
	}

	closeWaiting(false)
	return out
}

type agySummaryInfo struct {
	title           string
	cwd             string
	subagent        bool
	parentSessionID string
}

// agyOpenSummariesReadonly is an overridable package hook used by tests to
// simulate a stale WAL read-only open failure on conversation_summaries.db.
var agyOpenSummariesReadonly = func(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", SQLiteReadonlyURI(dbPath))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=3000"); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// AntigravityProvider reads Antigravity CLI/App conversations under
// ~/.gemini/antigravity-cli and ~/.gemini/antigravity.
type AntigravityProvider struct {
	root     string
	cacheDir string
	opts     Options
}

// NewAntigravityProvider constructs an Antigravity provider rooted at root (or
// the default Antigravity CLI directory when empty).
func NewAntigravityProvider(root, cacheDir string, opts ...Options) *AntigravityProvider {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if root == "" {
		root = DefaultProviderPaths(o)["antigravity"]
	}
	return &AntigravityProvider{
		root:     root,
		cacheDir: cacheDir,
		opts:     o,
	}
}

func (p *AntigravityProvider) Name() string         { return "antigravity" }
func (p *AntigravityProvider) Kind() string         { return "jsonl" }
func (p *AntigravityProvider) SupportsAppend() bool { return true }

func (p *AntigravityProvider) SourceFingerprint(path string) (int64, int64, error) {
	return DefaultSourceFingerprint(path)
}

func (p *AntigravityProvider) extraRoots() []string {
	if p.opts.envString("SESSIONDEX_ANTIGRAVITY_DIR") != "" ||
		p.opts.envString("SESSIONDEX_PROVIDERS_DIR") != "" {
		return nil
	}
	defaultRoot := envDefaultProviderPaths(p.opts)["antigravity"]
	if !sameResolvedPath(p.root, defaultRoot) {
		return nil
	}
	home := p.opts.EffectiveHome()
	if home == "" {
		return nil
	}
	alt := filepath.Join(home, ".gemini", "antigravity")
	if !isDir(alt) || sameResolvedPath(alt, p.root) {
		return nil
	}
	return []string{alt}
}

func (p *AntigravityProvider) roots() []string {
	extra := p.extraRoots()
	out := make([]string, 0, 1+len(extra))
	out = append(out, p.root)
	out = append(out, extra...)
	return out
}

func (p *AntigravityProvider) HasStorage() bool {
	return pathExists(p.root) || len(p.extraRoots()) > 0
}

func (p *AntigravityProvider) summaries(root string) map[string]agySummaryInfo {
	base := p.root
	if root != "" {
		base = root
	}
	dbPath := filepath.Join(base, "conversation_summaries.db")
	if !isFile(dbPath) {
		return nil
	}
	const query = "SELECT conversation_id, title, workspace_uris, parent_conversation_id FROM conversation_summaries"

	queryRows := func(db *sql.DB) (map[string]agySummaryInfo, error) {
		rows, err := db.Query(query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make(map[string]agySummaryInfo)
		for rows.Next() {
			var convID, title, wsURIs, parentID sql.NullString
			if err := rows.Scan(&convID, &title, &wsURIs, &parentID); err != nil {
				return nil, err
			}
			out[convID.String] = agySummaryInfo{
				title:           title.String,
				cwd:             WorkspaceFromRaw(wsURIs.String),
				subagent:        parentID.String != "",
				parentSessionID: parentID.String,
			}
		}
		return out, rows.Err()
	}

	db, err := agyOpenSummariesReadonly(dbPath)
	if err == nil {
		res, qErr := queryRows(db)
		_ = db.Close()
		if qErr == nil {
			return res
		}
	}
	if p.cacheDir == "" {
		return nil
	}
	snapDB, err := OpenSnapshot(dbPath, p.cacheDir)
	if err != nil {
		return nil
	}
	defer snapDB.Close()
	res, err := queryRows(snapDB)
	if err != nil {
		return nil
	}
	return res
}

func (p *AntigravityProvider) convExists(convID string, summaries map[string]agySummaryInfo, root string) bool {
	if isFile(filepath.Join(root, "conversations", convID+".db")) {
		return true
	}
	if summaries == nil {
		return true
	}
	_, ok := summaries[convID]
	return ok
}

func (p *AntigravityProvider) annotationTitle(convID, root string) string {
	base := p.root
	if root != "" {
		base = root
	}
	data, err := os.ReadFile(filepath.Join(base, "annotations", convID+".pbtxt"))
	if err != nil {
		return ""
	}
	m := agyAnnotationTitleRe.FindSubmatch(data)
	if len(m) < 2 {
		return ""
	}
	var unescaped string
	if err := json.Unmarshal([]byte(`"`+string(m[1])+`"`), &unescaped); err == nil {
		return unescaped
	}
	return string(m[1])
}

func (p *AntigravityProvider) Discover() ([]model.SessionMeta, error) {
	type entry struct {
		mtimeNS int64
		meta    model.SessionMeta
	}
	byID := make(map[string]*entry)
	var order []string

	for _, root := range p.roots() {
		brain := filepath.Join(root, "brain")
		if !isDir(brain) {
			continue
		}
		summaries := p.summaries(root)
		entries, err := os.ReadDir(brain)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			convID := ent.Name()
			if !p.convExists(convID, summaries, root) {
				continue
			}
			logsDir := filepath.Join(brain, convID, ".system_generated", "logs")
			source := ""
			for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
				cand := filepath.Join(logsDir, name)
				if isFile(cand) {
					source = cand
					break
				}
			}
			if source == "" {
				continue
			}
			var mtimeNS int64
			if st, err := os.Stat(source); err == nil {
				mtimeNS = st.ModTime().UnixNano()
			}
			info := summaries[convID]
			title := info.title
			if title == "" {
				title = p.annotationTitle(convID, root)
			}
			meta := model.SessionMeta{
				Agent:           p.Name(),
				SessionID:       convID,
				Title:           title,
				Cwd:             info.cwd,
				FilePath:        source,
				Subagent:        info.subagent,
				ParentSessionID: info.parentSessionID,
				Sources:         []string{source},
			}
			if existing, ok := byID[convID]; !ok {
				byID[convID] = &entry{mtimeNS: mtimeNS, meta: meta}
				order = append(order, convID)
			} else if mtimeNS > existing.mtimeNS {
				if meta.Title == "" && existing.meta.Title != "" {
					meta.Title = existing.meta.Title
				}
				if meta.Cwd == "" && existing.meta.Cwd != "" {
					meta.Cwd = existing.meta.Cwd
				}
				if !meta.Subagent && existing.meta.Subagent {
					meta.Subagent = existing.meta.Subagent
				}
				if meta.ParentSessionID == "" && existing.meta.ParentSessionID != "" {
					meta.ParentSessionID = existing.meta.ParentSessionID
				}
				existing.mtimeNS = mtimeNS
				existing.meta = meta
			} else {
				if existing.meta.Title == "" && meta.Title != "" {
					existing.meta.Title = meta.Title
				}
				if existing.meta.Cwd == "" && meta.Cwd != "" {
					existing.meta.Cwd = meta.Cwd
				}
				if !existing.meta.Subagent && meta.Subagent {
					existing.meta.Subagent = meta.Subagent
				}
				if existing.meta.ParentSessionID == "" && meta.ParentSessionID != "" {
					existing.meta.ParentSessionID = meta.ParentSessionID
				}
			}
		}
	}

	out := make([]model.SessionMeta, 0, len(order))
	for _, cid := range order {
		out = append(out, byID[cid].meta)
	}
	return out, nil
}

func (p *AntigravityProvider) ScanSource(
	path string,
	session *model.SessionMeta,
	state map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	if session == nil {
		session = &model.SessionMeta{Agent: p.Name()}
	}
	offset := stateInt64(state, "offset")
	lineNo := stateInt(state, "line")
	rewindLine := stateInt(state, "rewind_line")
	if rewindLine > 0 {
		offset = stateInt64(state, "rewind_offset")
		lineNo = rewindLine - 1
	}
	marks := &agyMarks{endOffset: offset, endLine: lineNo}
	lines, err := readAgyLines(path, offset, lineNo)
	if err != nil {
		return nil, err
	}
	items := parseAgyTranscript(lines, p.Name(), path, *session, true, false, marks)
	for _, it := range items {
		rec := it.Record
		if rec.TSMs != 0 && session.FirstTS == 0 {
			session.FirstTS = rec.TSMs
		}
		if rec.TSMs != 0 && rec.TSMs > session.LastTS {
			session.LastTS = rec.TSMs
		}
		if err := emit(rec); err != nil {
			return nil, err
		}
	}
	outState := map[string]any{
		"offset": marks.endOffset,
		"line":   marks.endLine,
	}
	if marks.rewindLine > 0 {
		outState["rewind_offset"] = marks.rewindOffset
		outState["rewind_line"] = marks.rewindLine
	}
	return outState, nil
}

func (p *AntigravityProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error) {
	sources := session.Sources
	if len(sources) == 0 && session.FilePath != "" {
		sources = []string{session.FilePath}
	}
	var out []MessageWithRaw
	for _, source := range sources {
		lines, err := readAgyLines(source, 0, 0)
		if err != nil {
			continue
		}
		items := parseAgyTranscript(lines, p.Name(), source, session, false, includeRaw, nil)
		out = append(out, items...)
	}
	return out, nil
}

func (p *AntigravityProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	lines, err := readAgyLines(loc.Path, 0, 0)
	if err != nil {
		return nil, err
	}
	for _, al := range lines {
		if al.lineNo == loc.Line {
			raw := al.raw
			if al.lineNo == 1 {
				raw = StripUTF8BOM(raw)
			}
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				return nil, err
			}
			return obj, nil
		}
	}
	return nil, fmt.Errorf("%w: line %d not found in %s", ErrNotFound, loc.Line, loc.Path)
}
