package provider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/windviki/sessiondex/internal/model"
)

type claudeToolUse struct {
	id  string
	idx int
}

type claudeToolResult struct {
	id      string
	text    string
	isError bool
}

// parseClaudeLine parses a single Claude/Qoder JSONL line, matching
// src/sessiondex/provider/claude_style.py:parse_claude_line.
func parseClaudeLine(
	raw []byte,
	agent string,
	path string,
	lineNo int,
	session model.SessionMeta,
	forIndex bool,
) (*model.MessageRecord, []claudeToolUse, []claudeToolResult, string) {
	if lineNo == 1 {
		raw = StripUTF8BOM(raw)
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
	content := msg["content"]

	var texts []string
	var reasoning []string
	var tools []model.ToolCall
	var toolResults []map[string]any
	var uses []claudeToolUse
	var results []claudeToolResult

	switch c := content.(type) {
	case string:
		texts = append(texts, c)
	case []any:
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok || block == nil {
				continue
			}
			btype, _ := block["type"].(string)
			switch btype {
			case "text":
				if s, ok := block["text"].(string); ok {
					texts = append(texts, s)
				}
			case "thinking":
				if s, ok := block["thinking"].(string); ok {
					reasoning = append(reasoning, s)
				}
			case "tool_use":
				callID := asString(block["id"])
				rawInput := block["input"]
				var storedInput any
				if !forIndex {
					storedInput = rawInput
				}
				call := model.ToolCall{
					Name:         asString(block["name"]),
					InputSummary: SummarizeInput(rawInput),
					Input:        storedInput,
					CallID:       callID,
				}
				tools = append(tools, call)
				uses = append(uses, claudeToolUse{id: callID, idx: len(tools) - 1})
			case "tool_result":
				var text string
				switch pv := block["content"].(type) {
				case []any:
					parts := make([]string, 0, len(pv))
					for _, sub := range pv {
						if sm, ok := sub.(map[string]any); ok {
							parts = append(parts, asString(sm["text"]))
						}
					}
					text = strings.Join(parts, "\n")
				case nil:
					text = ""
				default:
					text = asString(pv)
				}
				isErr := asBool(block["is_error"])
				results = append(results, claudeToolResult{
					id:      asString(block["tool_use_id"]),
					text:    text,
					isError: isErr,
				})
				if !forIndex {
					toolResults = append(toolResults, map[string]any{
						"tool_use_id": block["tool_use_id"],
						"preview":     model.Truncate(text, 500),
						"is_error":    isErr,
					})
				}
			}
		}
	}

	isSub := asBool(rec["isSidechain"]) || session.Subagent
	subID := ""
	if isSub {
		if rawAID, ok := rec["agentId"].(string); ok && rawAID != "" {
			subID = rawAID
		} else {
			base := filepath.Base(path)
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
		if f, ok := asPosFloat(topCost); ok {
			costVal = floatPtr(f)
		}
		usage = ParseUsageDict(msg["usage"], costVal, boolPtr(false))
		dedupKey = asString(msg["id"])
		if dedupKey == "" {
			dedupKey = asString(rec["requestId"])
		}
	}

	sid := asString(rec["sessionId"])
	if sid == "" {
		sid = session.SessionID
	}
	tsMS := ParseISOMS(rec["timestamp"])
	if tsMS == 0 {
		tsMS = session.FirstTS
	}
	effRole := role
	if effRole != "user" && effRole != "assistant" {
		effRole = rtype
	}
	cwd := asString(rec["cwd"])
	if cwd == "" {
		cwd = session.Cwd
	}
	modelName := asString(msg["model"])
	if modelName == "" {
		modelName = asString(rec["model"])
	}

	record := &model.MessageRecord{
		Agent:       agent,
		SessionID:   sid,
		TSMs:        tsMS,
		Role:        effRole,
		Text:        joinNonEmpty(texts, "\n"),
		Reasoning:   joinNonEmpty(reasoning, "\n"),
		Tools:       tools,
		ToolResults: toolResults,
		Locator:     model.NewJSONLLocator(path, lineNo),
		Subagent:    isSub,
		SubagentID:  subID,
		Cwd:         cwd,
		Model:       modelName,
		Usage:       usage,
	}
	if forIndex && record.Text == "" && record.Reasoning == "" && len(record.Tools) == 0 {
		return nil, uses, results, dedupKey
	}
	return record, uses, results, dedupKey
}

func joinNonEmpty(parts []string, sep string) string {
	filtered := parts[:0]
	for _, p := range parts {
		if p != "" {
			filtered = append(filtered, p)
		}
	}
	return strings.Join(filtered, sep)
}

func dedupClaudeUsage(
	record *model.MessageRecord,
	dedupKey string,
	owners map[string]*model.MessageRecord,
	prevSeenKey string,
) {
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
	if prevSeenKey != "" && dedupKey == prevSeenKey {
		record.Usage = nil
		return
	}
	owners[dedupKey] = record
}

func pathParts(p string) []string {
	cleaned := filepath.Clean(p)
	slashed := filepath.ToSlash(cleaned)
	rawParts := strings.Split(slashed, "/")
	out := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func relParts(path, base string) ([]string, bool) {
	if base == "" {
		return nil, false
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return nil, false
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, false
	}
	return pathParts(rel), true
}

func subagentSessionID(path, projectsDir string) string {
	if parts, ok := relParts(path, projectsDir); ok {
		for idx := len(parts) - 1; idx > 0; idx-- {
			if parts[idx] == "subagents" {
				return parts[idx-1]
			}
		}
	}
	parts := pathParts(path)
	for idx := len(parts) - 1; idx > 0; idx-- {
		if parts[idx] == "subagents" {
			return parts[idx-1]
		}
	}
	return filepath.Base(filepath.Dir(filepath.Dir(path)))
}

// ClaudeStyleProvider implements the shared Claude-Code-compatible JSONL
// provider used by Claude Code and Qoder.
type ClaudeStyleProvider struct {
	agent            string
	root             string
	includeSubagents bool
}

func (p *ClaudeStyleProvider) Name() string         { return p.agent }
func (p *ClaudeStyleProvider) Kind() string         { return "jsonl" }
func (p *ClaudeStyleProvider) SupportsAppend() bool { return true }
func (p *ClaudeStyleProvider) HasStorage() bool     { return pathExists(p.root) }

func (p *ClaudeStyleProvider) SourceFingerprint(path string) (int64, int64, error) {
	return DefaultSourceFingerprint(path)
}

func (p *ClaudeStyleProvider) projectsDir() string {
	return filepath.Join(p.root, "projects")
}

func (p *ClaudeStyleProvider) Discover() ([]model.SessionMeta, error) {
	projects := p.projectsDir()
	if !isDir(projects) {
		return nil, nil
	}

	var mainFiles []string
	var subFiles []string

	err := filepath.WalkDir(projects, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		parts, ok := relParts(path, projects)
		if !ok {
			return nil
		}
		if len(parts) == 2 {
			mainFiles = append(mainFiles, path)
		} else if p.includeSubagents && len(parts) >= 4 && parts[2] == "subagents" {
			subFiles = append(subFiles, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Strings(mainFiles)
	sort.Strings(subFiles)

	order := make([]string, 0)
	sessions := make(map[string]*model.SessionMeta)
	seenSources := make(map[string]map[string]struct{})

	addFile := func(path string, isSub bool) {
		var sid string
		if isSub {
			sid = subagentSessionID(path, projects)
		} else {
			base := filepath.Base(path)
			sid = strings.TrimSuffix(base, filepath.Ext(base))
		}
		meta, exists := sessions[sid]
		if !exists {
			meta = &model.SessionMeta{
				Agent:     p.agent,
				SessionID: sid,
				FilePath:  path,
				Subagent:  isSub,
			}
			sessions[sid] = meta
			seenSources[sid] = make(map[string]struct{})
			order = append(order, sid)
		} else if !isSub && meta.Subagent {
			meta.FilePath = path
			meta.Subagent = false
		}
		if _, dup := seenSources[sid][path]; !dup {
			seenSources[sid][path] = struct{}{}
			meta.Sources = append(meta.Sources, path)
		}
	}

	for _, f := range mainFiles {
		addFile(f, false)
	}
	for _, f := range subFiles {
		addFile(f, true)
	}

	out := make([]model.SessionMeta, 0, len(order))
	for _, sid := range order {
		out = append(out, *sessions[sid])
	}
	return out, nil
}

// SessionOf resolves the local SessionMeta (including Subagent and
// ParentSessionID) for a transcript path under projects/.
func (p *ClaudeStyleProvider) SessionOf(path string) model.SessionMeta {
	projects := p.projectsDir()
	checkParts, ok := relParts(path, projects)
	if !ok {
		checkParts = pathParts(path)
	}
	hasSubagents := false
	for _, part := range checkParts {
		if part == "subagents" {
			hasSubagents = true
			break
		}
	}
	if hasSubagents {
		parentID := subagentSessionID(path, projects)
		return model.SessionMeta{
			Agent:           p.agent,
			SessionID:       parentID,
			Subagent:        true,
			ParentSessionID: parentID,
		}
	}
	base := filepath.Base(path)
	return model.SessionMeta{
		Agent:     p.agent,
		SessionID: strings.TrimSuffix(base, filepath.Ext(base)),
	}
}

func (p *ClaudeStyleProvider) ScanSource(
	path string,
	session *model.SessionMeta,
	state map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	if session == nil {
		s := p.SessionOf(path)
		session = &s
	}
	offset := stateInt64(state, "offset")
	lineNo := stateInt(state, "line")
	local := p.SessionOf(path)
	local.Cwd = session.Cwd
	local.Subagent = session.Subagent || local.Subagent
	local.FirstTS = session.FirstTS

	var pending []*model.MessageRecord
	calls := make(map[string]toolRef)
	usageOwners := make(map[string]*model.MessageRecord)
	prevUsageKey := stateString(state, "last_usage_key")
	lastUsageKey := prevUsageKey
	hasCustomTitle := stateBool(state, "has_custom_title")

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
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) == 0 {
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return nil, readErr
			}
			break
		}
		if !bytes.HasSuffix(raw, []byte{'\n'}) {
			// Partially written trailing line; retry on next scan.
			break
		}
		lineNo++
		offset += int64(len(raw))

		if !local.Subagent && (bytes.Contains(raw, []byte(`"custom-title"`)) ||
			bytes.Contains(raw, []byte(`"ai-title"`)) ||
			bytes.Contains(raw, []byte(`"forkedFrom"`))) {
			titleRaw := raw
			if lineNo == 1 {
				titleRaw = StripUTF8BOM(titleRaw)
			}
			var trec map[string]any
			if json.Unmarshal(titleRaw, &trec) == nil && trec != nil {
				ttype, _ := trec["type"].(string)
				if ttype == "custom-title" {
					ct, _ := trec["customTitle"].(string)
					if ct == "" {
						ct, _ = trec["title"].(string)
					}
					if strings.TrimSpace(ct) != "" {
						session.Title = strings.TrimSpace(ct)
						hasCustomTitle = true
					}
				} else if ttype == "ai-title" && !hasCustomTitle {
					at, _ := trec["aiTitle"].(string)
					if at == "" {
						at, _ = trec["title"].(string)
					}
					if strings.TrimSpace(at) != "" {
						session.Title = strings.TrimSpace(at)
					}
				}
				if fork, ok := trec["forkedFrom"].(map[string]any); ok {
					if fsid := asString(fork["sessionId"]); fsid != "" && session.ParentSessionID == "" {
						session.ParentSessionID = fsid
					}
				}
			}
		}

		rec, uses, results, dedupKey := parseClaudeLine(raw, p.agent, path, lineNo, local, true)
		if rec != nil {
			for _, u := range uses {
				if u.id != "" {
					calls[u.id] = toolRef{rec: rec, idx: u.idx}
				}
			}
		}
		for _, res := range results {
			if ref, ok := calls[res.id]; ok {
				if call := ref.get(); call != nil {
					if res.text != "" {
						call.Output = capToolOutput(res.text, true)
						call.ResultPreview = model.Truncate(call.Output, 500)
					}
					if res.isError {
						call.IsError = true
					}
				}
			}
		}
		if rec != nil {
			dedupClaudeUsage(rec, dedupKey, usageOwners, prevUsageKey)
			if dedupKey != "" && rec.Usage != nil {
				lastUsageKey = dedupKey
			}
			if rec.Cwd != "" && session.Cwd == "" {
				session.Cwd = rec.Cwd
			}
			if rec.TSMs != 0 && session.FirstTS == 0 {
				session.FirstTS = rec.TSMs
			}
			if rec.TSMs != 0 && rec.TSMs > session.LastTS {
				session.LastTS = rec.TSMs
			}
			pending = append(pending, rec)
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}

	for _, rec := range pending {
		if err := emit(*rec); err != nil {
			return nil, err
		}
	}

	outState := map[string]any{
		"offset": offset,
		"line":   lineNo,
	}
	if hasCustomTitle {
		outState["has_custom_title"] = true
	}
	if lastUsageKey != "" {
		outState["last_usage_key"] = lastUsageKey
	}
	return outState, nil
}

func (p *ClaudeStyleProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error) {
	sources := session.Sources
	if len(sources) == 0 && session.FilePath != "" {
		sources = []string{session.FilePath}
	}
	var out []MessageWithRaw
	for _, source := range sources {
		local := p.SessionOf(source)
		local.Cwd = session.Cwd
		local.Subagent = session.Subagent || local.Subagent
		local.FirstTS = session.FirstTS

		fh, err := os.Open(source)
		if err != nil {
			continue
		}
		type pendingItem struct {
			rec *model.MessageRecord
			raw map[string]any
		}
		var pending []pendingItem
		calls := make(map[string]toolRef)
		usageOwners := make(map[string]*model.MessageRecord)

		reader := bufio.NewReaderSize(fh, 64*1024)
		lineNo := 0
		for {
			raw, readErr := reader.ReadBytes('\n')
			if len(raw) == 0 {
				break
			}
			lineNo++
			rec, uses, results, dedupKey := parseClaudeLine(raw, p.agent, source, lineNo, local, false)
			if rec != nil {
				for _, u := range uses {
					if u.id != "" {
						calls[u.id] = toolRef{rec: rec, idx: u.idx}
					}
				}
			}
			for _, res := range results {
				if ref, ok := calls[res.id]; ok {
					if call := ref.get(); call != nil {
						if res.text != "" {
							call.Output = res.text
							call.ResultPreview = model.Truncate(res.text, 500)
						}
						if res.isError {
							call.IsError = true
						}
					}
				}
			}
			if rec != nil {
				dedupClaudeUsage(rec, dedupKey, usageOwners, "")
				var rawObj map[string]any
				if includeRaw {
					lineRaw := raw
					if lineNo == 1 {
						lineRaw = StripUTF8BOM(lineRaw)
					}
					if json.Unmarshal(lineRaw, &rawObj) != nil || rawObj == nil {
						rawObj = map[string]any{}
					}
				}
				pending = append(pending, pendingItem{rec: rec, raw: rawObj})
			}
			if readErr != nil {
				break
			}
		}
		_ = fh.Close()

		for _, item := range pending {
			out = append(out, MessageWithRaw{
				Record: *item.rec,
				Raw:    item.raw,
			})
		}
	}
	return out, nil
}

func (p *ClaudeStyleProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	return readJSONLLineRaw(loc.Path, loc.Line)
}

func readJSONLLineRaw(path string, want int) (map[string]any, error) {
	if path == "" || want < 1 {
		return nil, fmt.Errorf("%w: line %d not found in %s", ErrNotFound, want, path)
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	reader := bufio.NewReaderSize(fh, 64*1024)
	lineNo := 0
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) == 0 {
			break
		}
		lineNo++
		if lineNo == want {
			if lineNo == 1 {
				raw = StripUTF8BOM(raw)
			}
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				return nil, err
			}
			return obj, nil
		}
		if readErr != nil {
			break
		}
	}
	return nil, fmt.Errorf("%w: line %d not found in %s", ErrNotFound, want, path)
}
