package provider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/windviki/sessiondex/internal/model"
)

type wireLine struct {
	lineNo int
	offset int64
	raw    []byte
}

type kimiStepKey struct {
	agentID string
	turnID  string
	step    string
}

type kimiUsageSig struct {
	inputTokens      int
	freshInputTokens int
	cacheReadTokens  int
	cacheWriteTokens int
	outputTokens     int
	reasoningTokens  int
}

func usageSigOf(u *model.UsageStats) kimiUsageSig {
	return kimiUsageSig{
		inputTokens:      u.InputTokens,
		freshInputTokens: u.FreshInputTokens,
		cacheReadTokens:  u.CacheReadTokens,
		cacheWriteTokens: u.CacheWriteTokens,
		outputTokens:     u.OutputTokens,
		reasoningTokens:  u.ReasoningTokens,
	}
}

type kimiMarks struct {
	endOffset    int64
	endLine      int
	rewindOffset int64
	rewindLine   int
}

func readWireLines(path string, offset int64, lineNo int, requireNewline bool) ([]wireLine, error) {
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
	var out []wireLine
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
		if requireNewline && !bytes.HasSuffix(raw, []byte{'\n'}) {
			break
		}
		lineNo++
		out = append(out, wireLine{
			lineNo: lineNo,
			offset: curOffset,
			raw:    raw,
		})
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

func parseKimiEvents(
	lines []wireLine,
	agent string,
	path string,
	session model.SessionMeta,
	subagent bool,
	forIndex bool,
	includeRaw bool,
	marks *kimiMarks,
	initialModels map[string]string,
	outModels map[string]string,
) []MessageWithRaw {
	var pending []*model.MessageRecord
	lastAssistant := make(map[string]*model.MessageRecord)
	lastCall := make(map[string]toolRef)
	rawByLine := make(map[int]map[string]any)
	currentModel := make(map[string]string, len(initialModels))
	for k, v := range initialModels {
		currentModel[k] = v
	}

	openSteps := make(map[kimiStepKey]*model.MessageRecord)
	var openStepOrder []kimiStepKey
	type stepLoc struct {
		offset int64
		lineNo int
	}
	stepOffsets := make(map[kimiStepKey]stepLoc)
	stepEndUsage := make(map[*model.MessageRecord]kimiUsageSig)

	subID := ""
	if subagent {
		subID = filepath.Base(filepath.Dir(path))
	}

	attachUsage := func(target *model.MessageRecord, u *model.UsageStats) {
		if target == nil || u == nil {
			return
		}
		if target.Usage == nil {
			target.Usage = u
		} else {
			target.Usage.Add(u)
		}
	}

	updateRewind := func() {
		if marks == nil {
			return
		}
		if len(stepOffsets) == 0 {
			marks.rewindOffset = 0
			marks.rewindLine = 0
			return
		}
		first := true
		var minOff int64
		var minLine int
		for _, loc := range stepOffsets {
			if first || loc.offset < minOff {
				minOff = loc.offset
				minLine = loc.lineNo
				first = false
			}
		}
		marks.rewindOffset = minOff
		marks.rewindLine = minLine
	}

	removeOpenStep := func(k kimiStepKey) *model.MessageRecord {
		rec, ok := openSteps[k]
		if !ok {
			return nil
		}
		delete(openSteps, k)
		delete(stepOffsets, k)
		for i, okKey := range openStepOrder {
			if okKey == k {
				openStepOrder = append(openStepOrder[:i], openStepOrder[i+1:]...)
				break
			}
		}
		return rec
	}

	makeStepKey := func(event map[string]any, agentID string) kimiStepKey {
		stepStr := ""
		if event["step"] != nil {
			stepStr = asString(event["step"])
		}
		return kimiStepKey{
			agentID: agentID,
			turnID:  asString(event["turnId"]),
			step:    stepStr,
		}
	}

	closeAgentSteps := func(agentID string, keepTurn string) {
		var stale []kimiStepKey
		for _, k := range openStepOrder {
			if k.agentID == agentID && (keepTurn == "" || k.turnID != keepTurn) {
				stale = append(stale, k)
			}
		}
		if len(stale) == 0 {
			return
		}
		for _, k := range stale {
			rec := removeOpenStep(k)
			if rec != nil && (rec.Text != "" || rec.Reasoning != "" || len(rec.Tools) > 0) {
				pending = append(pending, rec)
			}
		}
		updateRewind()
	}

	startStep := func(event map[string]any, agentID string, ts int64, lineNo int, offset int64, raw map[string]any) *model.MessageRecord {
		turnID := asString(event["turnId"])
		if turnID != "" {
			closeAgentSteps(agentID, turnID)
		}
		key := makeStepKey(event, agentID)
		if existing, ok := openSteps[key]; ok {
			return existing
		}
		stepTS := ParseISOMS(event["startedAt"])
		if stepTS == 0 {
			stepTS = ts
		}
		record := &model.MessageRecord{
			Agent:      agent,
			SessionID:  session.SessionID,
			TSMs:       stepTS,
			Role:       "assistant",
			Locator:    model.NewJSONLLocator(path, lineNo),
			Subagent:   subagent,
			SubagentID: subID,
			Cwd:        session.Cwd,
			Model:      currentModel[agentID],
		}
		openSteps[key] = record
		openStepOrder = append(openStepOrder, key)
		stepOffsets[key] = stepLoc{offset: offset, lineNo: lineNo}
		lastAssistant[agentID] = record
		if includeRaw {
			rawByLine[lineNo] = raw
		}
		updateRewind()
		return record
	}

	for _, wl := range lines {
		if marks != nil {
			marks.endOffset = wl.offset + int64(len(wl.raw))
			marks.endLine = wl.lineNo
		}
		rawBytes := wl.raw
		if wl.lineNo == 1 {
			rawBytes = StripUTF8BOM(rawBytes)
		}
		var rec map[string]any
		if err := json.Unmarshal(rawBytes, &rec); err != nil || rec == nil {
			continue
		}
		rtype, _ := rec["type"].(string)
		ts := ParseISOMS(rec["time"])
		agentID := asString(rec["agentId"])
		if agentID == "" {
			agentID = "main"
		}

		if rtype == "profile.bind" || rtype == "llm.request" || rtype == "usage.record" {
			alias := ""
			if s, ok := rec["modelAlias"].(string); ok && s != "" {
				alias = s
			} else if s, ok := rec["model"].(string); ok && s != "" {
				alias = s
			}
			if alias != "" {
				currentModel[agentID] = alias
				if rtype == "usage.record" {
					for _, k := range openStepOrder {
						if k.agentID == agentID {
							if openRec := openSteps[k]; openRec != nil && openRec.Model == "" {
								openRec.Model = alias
							}
						}
					}
				}
			}
			if rtype == "usage.record" {
				uObj := any(rec)
				if um, ok := rec["usage"].(map[string]any); ok {
					uObj = um
				}
				rawCost := rec["costUSD"]
				if rawCost == nil {
					rawCost = rec["cost_usd"]
				}
				if rawCost == nil {
					rawCost = rec["cost"]
				}
				var costVal *float64
				if f, ok := asPosFloat(rawCost); ok {
					costVal = floatPtr(f)
				}
				u := ParseUsageDict(uObj, costVal, nil)
				if u != nil {
					var lastOpen *model.MessageRecord
					for _, k := range openStepOrder {
						if k.agentID == agentID {
							lastOpen = openSteps[k]
						}
					}
					if lastOpen != nil {
						attachUsage(lastOpen, u)
					} else if target := lastAssistant[agentID]; target != nil {
						prevSig, hadPrev := stepEndUsage[target]
						delete(stepEndUsage, target)
						if !hadPrev || prevSig != usageSigOf(u) {
							attachUsage(target, u)
						}
					}
				}
			}
			continue
		}

		if rtype == "agent.message.appended" || rtype == "context.append_message" {
			envelope, ok := rec["message"].(map[string]any)
			if !ok || envelope == nil {
				continue
			}
			var msg map[string]any
			if rtype == "agent.message.appended" {
				msg, _ = envelope["message"].(map[string]any)
			} else {
				msg = envelope
			}
			if msg == nil {
				continue
			}
			role, _ := msg["role"].(string)
			if role != "user" && role != "assistant" {
				continue
			}
			if role == "user" {
				closeAgentSteps(agentID, "")
			}
			var texts []string
			var thinks []string
			switch content := msg["content"].(type) {
			case string:
				texts = append(texts, content)
			case []any:
				for _, item := range content {
					block, ok := item.(map[string]any)
					if !ok || block == nil {
						continue
					}
					switch block["type"] {
					case "text":
						if s, ok := block["text"].(string); ok {
							texts = append(texts, s)
						}
					case "think":
						if s, ok := block["think"].(string); ok {
							thinks = append(thinks, s)
						}
					}
				}
			}
			tsMS := ParseISOMS(envelope["createdAt"])
			if tsMS == 0 {
				tsMS = ts
			}
			record := &model.MessageRecord{
				Agent:      agent,
				SessionID:  session.SessionID,
				TSMs:       tsMS,
				Role:       role,
				Text:       joinNonEmpty(texts, "\n"),
				Reasoning:  joinNonEmpty(thinks, "\n"),
				Locator:    model.NewJSONLLocator(path, wl.lineNo),
				Subagent:   subagent,
				SubagentID: subID,
				Cwd:        session.Cwd,
				Model:      currentModel[agentID],
			}
			pending = append(pending, record)
			if includeRaw {
				rawByLine[wl.lineNo] = rec
			}
			if role == "assistant" {
				lastAssistant[agentID] = record
			}
			continue
		}

		if rtype == "context.append_loop_event" {
			event, ok := rec["event"].(map[string]any)
			if !ok || event == nil {
				continue
			}
			etype, _ := event["type"].(string)
			hasStep := event["turnId"] != nil || event["step"] != nil
			key := makeStepKey(event, agentID)

			switch etype {
			case "step.begin":
				startStep(event, agentID, ts, wl.lineNo, wl.offset, rec)

			case "content.part":
				var target *model.MessageRecord
				if hasStep {
					target = openSteps[key]
					if target == nil {
						target = startStep(event, agentID, ts, wl.lineNo, wl.offset, rec)
					}
				} else {
					target = lastAssistant[agentID]
				}
				if target != nil {
					if part, ok := event["part"].(map[string]any); ok {
						ptype, _ := part["type"].(string)
						if ptype == "text" {
							if s, ok := part["text"].(string); ok && s != "" {
								target.Text = joinNonEmpty([]string{target.Text, s}, "\n")
							}
						} else if ptype == "think" {
							if s, ok := part["think"].(string); ok && s != "" {
								target.Reasoning = joinNonEmpty([]string{target.Reasoning, s}, "\n")
							}
						}
					}
				}

			case "tool.call":
				callID := asString(event["toolCallId"])
				rawArgs := event["args"]
				var storedInput any
				if !forIndex {
					storedInput = rawArgs
				}
				call := model.ToolCall{
					Name:         asString(event["name"]),
					InputSummary: SummarizeInput(rawArgs),
					Input:        storedInput,
					CallID:       callID,
				}
				var target *model.MessageRecord
				if hasStep {
					target = openSteps[key]
					if target == nil {
						target = startStep(event, agentID, ts, wl.lineNo, wl.offset, rec)
					}
				} else {
					target = lastAssistant[agentID]
				}
				if target != nil {
					target.Tools = append(target.Tools, call)
					if callID != "" {
						lastCall[callID] = toolRef{rec: target, idx: len(target.Tools) - 1}
					}
				}

			case "tool.result":
				callID := asString(event["toolCallId"])
				var output string
				var isErr bool
				switch result := event["result"].(type) {
				case map[string]any:
					rawOut := result["output"]
					if rawOut == nil && isTruthy(result["error"]) {
						output = "error: " + asString(result["error"])
					} else {
						output = asString(rawOut)
					}
					isErr = asBool(result["isError"]) || asBool(result["is_error"]) || asBool(event["isError"])
				case string:
					output = result
					isErr = asBool(event["isError"])
				default:
					output = ""
					isErr = asBool(event["isError"])
				}
				output = capToolOutput(output, forIndex)
				if ref, ok := lastCall[callID]; ok {
					if call := ref.get(); call != nil {
						call.Output = output
						call.ResultPreview = model.Truncate(output, 500)
						if isErr {
							call.IsError = true
						}
					}
				} else if target := lastAssistant[agentID]; target != nil && output != "" {
					target.ToolResults = append(target.ToolResults, map[string]any{
						"preview": model.Truncate(output, 500),
					})
				}

			case "step.end":
				record := removeOpenStep(key)
				modelName := asString(event["model"])
				if modelName != "" {
					currentModel[agentID] = modelName
					if record != nil {
						record.Model = modelName
					}
				}
				if record != nil && record.Usage == nil && event["usage"] != nil {
					if stepU := ParseUsageDict(event["usage"], nil, nil); stepU != nil {
						attachUsage(record, stepU)
						stepEndUsage[record] = usageSigOf(stepU)
					}
				}
				if record != nil {
					if record.Text != "" || record.Reasoning != "" || len(record.Tools) > 0 {
						pending = append(pending, record)
					} else if lastAssistant[agentID] == record {
						var prev *model.MessageRecord
						for i := len(pending) - 1; i >= 0; i-- {
							if pending[i].Role == "assistant" {
								prev = pending[i]
								break
							}
						}
						if prev == nil {
							delete(lastAssistant, agentID)
						} else {
							lastAssistant[agentID] = prev
						}
					}
				}
				updateRewind()
			}
		}
	}

	if outModels != nil {
		for k := range outModels {
			delete(outModels, k)
		}
		for k, v := range currentModel {
			outModels[k] = v
		}
	}

	if !forIndex || marks == nil {
		for _, k := range openStepOrder {
			if rec := openSteps[k]; rec != nil && (rec.Text != "" || rec.Reasoning != "" || len(rec.Tools) > 0) {
				pending = append(pending, rec)
			}
		}
	}

	out := make([]MessageWithRaw, 0, len(pending))
	for _, rec := range pending {
		var raw map[string]any
		if includeRaw {
			raw = rawByLine[rec.Locator.Line]
			if raw == nil {
				raw = map[string]any{}
			}
		}
		out = append(out, MessageWithRaw{Record: *rec, Raw: raw})
	}
	return out
}

// KimiProvider reads Kimi Code sessions under ~/.kimi-code/sessions/.
type KimiProvider struct {
	root string
}

// NewKimiProvider constructs a Kimi Code provider rooted at root (or the
// default Kimi storage directory when root is empty).
func NewKimiProvider(root string, opts ...Options) *KimiProvider {
	if root == "" {
		var o Options
		if len(opts) > 0 {
			o = opts[0]
		}
		root = DefaultProviderPaths(o)["kimi"]
	}
	return &KimiProvider{root: root}
}

func (p *KimiProvider) Name() string         { return "kimi" }
func (p *KimiProvider) Kind() string         { return "jsonl" }
func (p *KimiProvider) SupportsAppend() bool { return true }
func (p *KimiProvider) HasStorage() bool     { return pathExists(p.root) }

func (p *KimiProvider) SourceFingerprint(path string) (int64, int64, error) {
	return DefaultSourceFingerprint(path)
}

func (p *KimiProvider) Discover() ([]model.SessionMeta, error) {
	sessionsRoot := filepath.Join(p.root, "sessions")
	if !isDir(sessionsRoot) {
		return nil, nil
	}
	matches, err := filepath.Glob(filepath.Join(sessionsRoot, "*", "*", "state.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)

	out := make([]model.SessionMeta, 0, len(matches))
	for _, stateFile := range matches {
		raw, err := os.ReadFile(stateFile)
		if err != nil {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(StripUTF8BOM(raw), &data); err != nil || data == nil {
			continue
		}
		sessionDir := filepath.Dir(stateFile)
		var sources []string
		if agents, ok := data["agents"].(map[string]any); ok && len(agents) > 0 {
			names := make([]string, 0, len(agents))
			for k := range agents {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, agentName := range names {
				wire := filepath.Join(sessionDir, "agents", agentName, "wire.jsonl")
				if isFile(wire) {
					sources = append(sources, wire)
				}
			}
		}
		if len(sources) == 0 {
			wires, _ := filepath.Glob(filepath.Join(sessionDir, "agents", "*", "wire.jsonl"))
			sort.Strings(wires)
			for _, w := range wires {
				if isFile(w) {
					sources = append(sources, w)
				}
			}
		}
		sort.SliceStable(sources, func(i, j int) bool {
			iMain := filepath.Base(filepath.Dir(sources[i])) == "main"
			jMain := filepath.Base(filepath.Dir(sources[j])) == "main"
			return iMain && !jMain
		})

		sid := asString(data["id"])
		if sid == "" {
			sid = filepath.Base(sessionDir)
		}
		cwd := asString(data["cwd"])
		if cwd == "" {
			cwd = asString(data["workDir"])
		}
		out = append(out, model.SessionMeta{
			Agent:     p.Name(),
			SessionID: sid,
			Title:     asString(data["title"]),
			Cwd:       cwd,
			FilePath:  sessionDir,
			FirstTS:   ParseISOMS(data["createdAt"]),
			LastTS:    ParseISOMS(data["updatedAt"]),
			Sources:   sources,
		})
	}
	return out, nil
}

func kimiSubagentFlag(path string) bool {
	return filepath.Base(filepath.Dir(path)) != "main"
}

func (p *KimiProvider) ScanSource(
	path string,
	session *model.SessionMeta,
	state map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	var meta model.SessionMeta
	if session != nil {
		meta = *session
	}
	offset := stateInt64(state, "offset")
	lineNo := stateInt(state, "line")
	rewindLine := stateInt(state, "rewind_line")
	if rewindLine > 0 {
		offset = stateInt64(state, "rewind_offset")
		lineNo = rewindLine - 1
	}

	marks := &kimiMarks{endOffset: offset, endLine: lineNo}
	models := make(map[string]string)
	if state != nil {
		switch sm := state["models"].(type) {
		case map[string]any:
			for k, v := range sm {
				if s, ok := v.(string); ok && s != "" {
					models[k] = s
				}
			}
		case map[string]string:
			for k, v := range sm {
				if v != "" {
					models[k] = v
				}
			}
		}
	}

	lines, err := readWireLines(path, offset, lineNo, true)
	if err != nil {
		return nil, err
	}

	items := parseKimiEvents(
		lines,
		p.Name(),
		path,
		meta,
		kimiSubagentFlag(path),
		true,
		false,
		marks,
		models,
		models,
	)
	for _, it := range items {
		rec := it.Record
		if rec.Text != "" || rec.Reasoning != "" || len(rec.Tools) > 0 {
			if err := emit(rec); err != nil {
				return nil, err
			}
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
	if len(models) > 0 {
		mCopy := make(map[string]string, len(models))
		for k, v := range models {
			mCopy[k] = v
		}
		outState["models"] = mCopy
	}
	return outState, nil
}

func (p *KimiProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error) {
	var out []MessageWithRaw
	for _, source := range session.Sources {
		lines, err := readWireLines(source, 0, 0, false)
		if err != nil {
			continue
		}
		items := parseKimiEvents(
			lines,
			p.Name(),
			source,
			session,
			kimiSubagentFlag(source),
			false,
			includeRaw,
			nil,
			nil,
			nil,
		)
		out = append(out, items...)
	}
	return out, nil
}

func (p *KimiProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	return readJSONLLineRaw(loc.Path, loc.Line)
}
