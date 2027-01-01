package provider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/windviki/sessiondex/internal/model"
)

// MaxResultParseBytes caps JSON decoding of oversized VS Code Copilot Chat
// kind=1 request result lines before falling back to regex extraction.
var MaxResultParseBytes = 8 * 1024 * 1024

const (
	copilotHeaderBytes = 262144
	copilotTailBytes   = 65536
)

var (
	cpPromptTokensRe     = regexp.MustCompile(`"promptTokens"\s*:\s*(\d+)`)
	cpOutputTokensRe     = regexp.MustCompile(`"outputTokens"\s*:\s*(\d+)`)
	cpCompletionTokensRe = regexp.MustCompile(`"completionTokens"\s*:\s*(\d+)`)
	cpCacheReadRe        = regexp.MustCompile(`"cacheReadTokens"\s*:\s*(\d+)`)
	cpCacheWriteRe       = regexp.MustCompile(`"cacheWriteTokens"\s*:\s*(\d+)`)
	cpCostRe             = regexp.MustCompile(`"cost"\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
	cpDetailsRe          = regexp.MustCompile(`"details"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	cpModelDetailsSepRe  = regexp.MustCompile(`\s*[•·|]\s*`)
	cpSessionIDRe        = regexp.MustCompile(`"sessionId"\s*:\s*"([^"\\]+)"`)
	cpCreationRe         = regexp.MustCompile(`"creationDate"\s*:\s*(\d+)`)
	cpCustomTitleRe      = regexp.MustCompile(`"customTitle"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	cpCustomTitlePatchRe = regexp.MustCompile(`"k"\s*:\s*\[\s*"customTitle"\s*\]\s*,(?:\s*"kind"\s*:\s*1\s*,)?\s*"v"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	cpKind1KeyRe         = regexp.MustCompile(`^\{\s*"kind"\s*:\s*1\s*,\s*"k"\s*:\s*(\[[^\]]{1,200}\])`)
	cpKind1KeyAltRe      = regexp.MustCompile(`^\{\s*"k"\s*:\s*(\[[^\]]{1,200}\])\s*,\s*"kind"\s*:\s*1\b`)
	cpNonAlnumRe         = regexp.MustCompile(`[^a-z0-9]`)
)

// VSCodeUserDirs returns all default VS Code (and compatible fork / remote /
// portable) User data directories for home, matching copilot.py:_vscode_user_dirs.
func VSCodeUserDirs(home string, envLookup func(string) (string, bool)) []string {
	lookup := func(key string) string {
		if envLookup != nil {
			v, _ := envLookup(key)
			return v
		}
		v, _ := os.LookupEnv(key)
		return v
	}

	isolated := lookup("SESSIONDEX_FAKE_HOME") != ""
	var xdgConfig, xdgData, appdataEnv, portable string
	if !isolated {
		xdgConfig = lookup("XDG_CONFIG_HOME")
		xdgData = lookup("XDG_DATA_HOME")
		appdataEnv = lookup("APPDATA")
		portable = lookup("VSCODE_PORTABLE")
	}

	configHome := filepath.Join(home, ".config")
	if xdgConfig != "" {
		configHome = expandTilde(xdgConfig, home)
	}
	dataHome := filepath.Join(home, ".local", "share")
	if xdgData != "" {
		dataHome = expandTilde(xdgData, home)
	}
	appdata := filepath.Join(home, "AppData", "Roaming")
	if appdataEnv != "" {
		appdata = expandTilde(appdataEnv, home)
	}

	bases := []string{
		filepath.Join(home, "Library", "Application Support"),
		configHome,
		appdata,
	}
	editions := []string{"Code", "Code - Insiders", "Code - Exploration", "VSCodium"}

	var rawDirs []string
	for _, base := range bases {
		for _, edition := range editions {
			rawDirs = append(rawDirs, filepath.Join(base, edition, "User"))
		}
	}
	rawDirs = append(rawDirs,
		filepath.Join(dataHome, "code-server", "User"),
		filepath.Join(home, ".vscode-server", "data", "User"),
		filepath.Join(home, ".vscode-server-insiders", "data", "User"),
	)
	if portable != "" {
		rawDirs = append(rawDirs, filepath.Join(expandTilde(portable, home), "user-data", "User"))
	}

	seen := make(map[string]struct{}, len(rawDirs))
	out := make([]string, 0, len(rawDirs))
	for _, d := range rawDirs {
		cleaned := filepath.Clean(d)
		if _, ok := seen[cleaned]; !ok {
			seen[cleaned] = struct{}{}
			out = append(out, cleaned)
		}
	}
	return out
}

// VSCodeWorkspaceStorageDirs returns the workspaceStorage subdirectories under
// each VS Code User directory.
func VSCodeWorkspaceStorageDirs(home string, envLookup func(string) (string, bool)) []string {
	users := VSCodeUserDirs(home, envLookup)
	out := make([]string, len(users))
	for i, u := range users {
		out[i] = filepath.Join(u, "workspaceStorage")
	}
	return out
}

func normalizeVSCodePath(value any) string {
	s, ok := value.(string)
	if !ok || s == "" {
		return ""
	}
	if len(s) >= 3 && s[0] == '/' && isASCIILetter(s[1]) && s[2] == ':' {
		return s[1:]
	}
	return s
}

// WorkspaceCwd extracts the workspace folder path from the sibling
// workspace.json (or code-server meta.json fallback) adjacent to chatSessions/.
func WorkspaceCwd(chatFile string) string {
	parentDir := filepath.Dir(chatFile)
	if filepath.Base(parentDir) == "emptyWindowChatSessions" {
		return ""
	}
	wsDir := filepath.Dir(parentDir)

	if raw, err := os.ReadFile(filepath.Join(wsDir, "workspace.json")); err == nil {
		var obj map[string]any
		if json.Unmarshal(StripUTF8BOM(raw), &obj) == nil && obj != nil {
			for _, key := range []string{"folder", "workspace"} {
				val := obj[key]
				cwd := FileURIPath(val)
				if cwd == "" {
					if s, ok := val.(string); ok && len(s) >= 16 && strings.EqualFold(s[:16], "vscode-remote://") {
						rest := s[16:]
						if idx := strings.IndexAny(rest, "?#"); idx >= 0 {
							rest = rest[:idx]
						}
						if slash := strings.IndexByte(rest, '/'); slash >= 0 {
							p := unquotePercent(rest[slash:])
							cwd = normalizeVSCodePath(p)
							if cwd != "" && !isASCII(cwd) {
								cwd = norm.NFC.String(cwd)
							}
						}
					}
				}
				if cwd != "" {
					return cwd
				}
			}
		}
	}

	if raw, err := os.ReadFile(filepath.Join(wsDir, "meta.json")); err == nil {
		var meta map[string]any
		if json.Unmarshal(StripUTF8BOM(raw), &meta) == nil && meta != nil {
			for _, key := range []string{"folder", "workspace"} {
				val := meta[key]
				if cwd := FileURIPath(val); cwd != "" {
					return cwd
				}
				if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
					return normalizeVSCodePath(strings.TrimSpace(s))
				}
			}
			for _, key := range []string{"name", "id"} {
				if s, ok := meta[key].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}

	return ""
}

func parseWorkspaceYAML(path string) map[string]string {
	out := make(map[string]string)
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	text := string(StripUTF8BOM(raw))
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmedLeft := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmedLeft, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		val = strings.Trim(val, `"`)
		val = strings.Trim(val, `'`)
		out[key] = val
	}
	return out
}

func cpTextOf(v any) string {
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

func cpToolMessageText(item map[string]any) string {
	for _, key := range []string{"pastTenseMessage", "invocationMessage"} {
		if text := cpTextOf(item[key]); text != "" {
			return text
		}
	}
	return ""
}

func cpURIFromItem(item map[string]any) string {
	for _, key := range []string{"pastTenseMessage", "invocationMessage"} {
		msg, ok := item[key].(map[string]any)
		if !ok || msg == nil {
			continue
		}
		uris, ok := msg["uris"].(map[string]any)
		if !ok || len(uris) == 0 {
			continue
		}
		// Deterministic key order.
		keys := make([]string, 0, len(uris))
		for k := range uris {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if vm, ok := uris[k].(map[string]any); ok {
				p := vm["path"]
				if p == nil || p == "" {
					p = vm["fsPath"]
				}
				if path := normalizeVSCodePath(p); path != "" {
					return path
				}
			}
		}
	}
	return ""
}

func cpInlineRefText(item map[string]any) string {
	ref, ok := item["inlineReference"].(map[string]any)
	if !ok || ref == nil {
		return ""
	}
	if name, ok := ref["name"].(string); ok && name != "" {
		return name
	}
	if loc, ok := ref["location"].(map[string]any); ok {
		if uri, ok := loc["uri"].(map[string]any); ok {
			if s, ok := uri["path"].(string); ok && s != "" {
				return baseOrPath(s)
			}
			if s, ok := uri["fsPath"].(string); ok && s != "" {
				return baseOrPath(s)
			}
		}
	}
	if s, ok := ref["path"].(string); ok && s != "" {
		return baseOrPath(s)
	}
	if s, ok := ref["fsPath"].(string); ok && s != "" {
		return baseOrPath(s)
	}
	return ""
}

func baseOrPath(p string) string {
	b := filepath.Base(p)
	if b != "" && b != "." && b != "/" {
		return b
	}
	return p
}

func cpResultDetailsText(details any) string {
	if m, ok := details.(map[string]any); ok {
		details = m["output"]
	}
	var list []any
	switch d := details.(type) {
	case string:
		list = []any{d}
	case map[string]any:
		list = []any{d}
	case []any:
		list = d
	default:
		return ""
	}
	limit := len(list)
	if limit > 5000 {
		limit = 5000
	}
	var lines []string
	for _, entry := range list[:limit] {
		if s, ok := entry.(string); ok {
			lines = append(lines, s)
			continue
		}
		em, ok := entry.(map[string]any)
		if !ok || em == nil {
			continue
		}
		matched := false
		for _, key := range []string{"value", "text"} {
			if s, ok := em[key].(string); ok && s != "" {
				lines = append(lines, s)
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		path, _ := em["fsPath"].(string)
		if path == "" {
			path, _ = em["path"].(string)
		}
		if path == "" {
			if um, ok := em["uri"].(map[string]any); ok {
				path, _ = um["fsPath"].(string)
				if path == "" {
					path, _ = um["path"].(string)
				}
			}
		}
		if path != "" {
			if rng, ok := em["range"].(map[string]any); ok && rng["startLineNumber"] != nil {
				lines = append(lines, fmt.Sprintf("%s:%s", path, formatScalar(rng["startLineNumber"])))
			} else {
				lines = append(lines, path)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func cpMakeTool(item map[string]any, forIndex bool) model.ToolCall {
	tsd, _ := item["toolSpecificData"].(map[string]any)
	kind := ""
	if tsd != nil {
		kind, _ = tsd["kind"].(string)
	}
	toolID := asString(item["toolId"])
	if toolID == "" {
		toolID = kind
	}
	if toolID == "" {
		toolID = "tool"
	}
	callID := asString(item["toolCallId"])

	var args any
	switch kind {
	case "terminal":
		command := ""
		if cmd, ok := tsd["commandLine"].(map[string]any); ok {
			command = asString(cmd["forDisplay"])
			if command == "" {
				command = asString(cmd["original"])
			}
			if command == "" {
				command = asString(cmd["toolEdited"])
			}
		}
		m := map[string]any{"command": command}
		if cwdObj, ok := tsd["cwd"].(map[string]any); ok {
			p := cwdObj["path"]
			if p == nil || p == "" {
				p = cwdObj["fsPath"]
			}
			if path := normalizeVSCodePath(p); path != "" {
				m["cwd"] = path
			}
		}
		args = m

	case "subagent":
		args = map[string]any{
			"prompt":      asString(tsd["prompt"]),
			"description": asString(tsd["description"]),
			"name":        asString(tsd["agentName"]),
		}

	case "todoList":
		var titles []string
		if todos, ok := tsd["todoList"].([]any); ok {
			for _, t := range todos {
				if tm, ok := t.(map[string]any); ok {
					if title := asString(tm["title"]); title != "" {
						titles = append(titles, title)
					}
				}
			}
		}
		args = map[string]any{"name": strings.Join(titles, "; ")}

	case "input":
		if raw := tsd["rawInput"]; raw != nil {
			args = raw
		} else {
			args = map[string]any{}
		}

	default:
		path := cpURIFromItem(item)
		text := cpToolMessageText(item)
		if path != "" {
			m := map[string]any{"file_path": path}
			if text != "" {
				m["description"] = text
			}
			args = m
		} else if text != "" {
			args = text
		}
	}

	if m, ok := args.(map[string]any); ok {
		anyVal := false
		for _, v := range m {
			if isTruthy(v) {
				anyVal = true
				break
			}
		}
		if !anyVal {
			if fb := cpToolMessageText(item); fb != "" {
				args = fb
			} else {
				args = nil
			}
		}
	}
	if args == nil {
		if fb := cpToolMessageText(item); fb != "" {
			args = fb
		}
	}

	var outputParts []string
	details := item["resultDetails"]
	isError := asBool(item["resultError"])
	if dm, ok := details.(map[string]any); ok && asBool(dm["isError"]) {
		isError = true
	}
	if kind == "terminal" && tsd != nil {
		var code any
		if st, ok := tsd["terminalCommandState"].(map[string]any); ok {
			code = st["exitCode"]
		}
		text := ""
		if outObj, ok := tsd["terminalCommandOutput"].(map[string]any); ok {
			text, _ = outObj["text"].(string)
		}
		codeZeroOrNil := code == nil
		if !codeZeroOrNil {
			if n, ok := asExactInt(code); ok && n == 0 {
				codeZeroOrNil = true
			}
		}
		if strings.TrimSpace(text) != "" || codeZeroOrNil {
			if text != "" {
				outputParts = append(outputParts, strings.TrimRight(text, "\n"))
			}
		}
		if !codeZeroOrNil {
			outputParts = append(outputParts, "exit code "+formatScalar(code))
			isError = true
		}
	}
	if dt := cpResultDetailsText(details); dt != "" {
		outputParts = append(outputParts, dt)
	}

	output := capToolOutput(joinNonEmpty(outputParts, "\n"), forIndex)
	var storedInput any
	if !forIndex {
		storedInput = args
	}
	call := model.ToolCall{
		Name:         toolID,
		InputSummary: SummarizeInput(args),
		Input:        storedInput,
		CallID:       callID,
		IsError:      isError,
	}
	if output != "" {
		call.Output = output
		call.ResultPreview = model.Truncate(output, 500)
	}
	return call
}

func cpMergeTool(existing *model.ToolCall, newer model.ToolCall) {
	if newer.InputSummary != "" {
		existing.InputSummary = newer.InputSummary
	}
	if newer.Input != nil {
		existing.Input = newer.Input
	}
	if newer.Output != "" {
		existing.Output = newer.Output
		existing.ResultPreview = newer.ResultPreview
	}
	if newer.IsError {
		existing.IsError = true
	}
}

func cpExtractResponse(items any, forIndex bool) (string, string, []model.ToolCall, int64) {
	if s, ok := items.(string); ok {
		return s, "", nil, 0
	}
	list, ok := items.([]any)
	if !ok {
		return "", "", nil, 0
	}

	var reasoningParts []string
	seenThinkingIDs := make(map[string]struct{})
	var textParts []string
	textLen := 0
	var tools []model.ToolCall
	callIdx := make(map[string]int)
	var lastTS int64

	addText := func(chunk string) {
		if chunk == "" {
			return
		}
		if len(textParts) > 0 && len(chunk) == textLen && chunk == strings.Join(textParts, "") {
			return
		}
		textParts = append(textParts, chunk)
		textLen += len(chunk)
	}

	for _, rawItem := range list {
		if s, ok := rawItem.(string); ok {
			addText(s)
			continue
		}
		item, ok := rawItem.(map[string]any)
		if !ok || item == nil {
			continue
		}
		kind, hasKind := item["kind"].(string)
		switch {
		case hasKind && kind == "thinking":
			var value string
			switch v := item["value"].(type) {
			case string:
				value = v
			case []any:
				parts := make([]string, 0, len(v))
				for _, sv := range v {
					if s, ok := sv.(string); ok && s != "" {
						parts = append(parts, s)
					}
				}
				value = strings.Join(parts, "\n")
			}
			if value == "" {
				continue
			}
			if tid, ok := item["id"].(string); ok && tid != "" {
				if _, dup := seenThinkingIDs[tid]; dup {
					continue
				}
				seenThinkingIDs[tid] = struct{}{}
			}
			if len(reasoningParts) > 0 && reasoningParts[len(reasoningParts)-1] == value {
				continue
			}
			reasoningParts = append(reasoningParts, value)

		case hasKind && kind == "inlineReference":
			addText(cpInlineRefText(item))

		case hasKind && kind == "toolInvocationSerialized":
			call := cpMakeTool(item, forIndex)
			if call.CallID != "" {
				if idx, ok := callIdx[call.CallID]; ok {
					cpMergeTool(&tools[idx], call)
				} else {
					callIdx[call.CallID] = len(tools)
					tools = append(tools, call)
				}
			} else {
				tools = append(tools, call)
			}
			tsVal := item["completedAt"]
			if !isTruthy(tsVal) {
				tsVal = item["startedAt"]
			}
			if ts := ParseISOMS(tsVal); ts > lastTS {
				lastTS = ts
			}

		case !hasKind || kind == "" || kind == "value" || kind == "markdownContent":
			val, ok := item["value"].(string)
			if !ok {
				if cm, ok2 := item["content"].(map[string]any); ok2 {
					val, ok = cm["value"].(string)
				}
			}
			if ok {
				addText(val)
			}
		}
	}

	return strings.Join(textParts, ""), strings.Join(reasoningParts, "\n"), tools, lastTS
}

func asExactInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x == math.Trunc(x) {
			return int(x), true
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

func cpChild(value any, key any) any {
	switch container := value.(type) {
	case map[string]any:
		if ks, ok := key.(string); ok {
			return container[ks]
		}
	case []any:
		if idx, ok := asExactInt(key); ok && idx >= 0 && idx < len(container) {
			return container[idx]
		}
	}
	return nil
}

func cpSetChild(container any, key any, val any) {
	switch c := container.(type) {
	case map[string]any:
		if ks, ok := key.(string); ok {
			c[ks] = val
		}
	case []any:
		if idx, ok := asExactInt(key); ok && idx >= 0 && idx < len(c) {
			c[idx] = val
		}
	}
}

type cpChatMeta struct {
	sessionID string
	creation  int64
	title     string
}

func cpChatParts(session map[string]any) (cpChatMeta, []map[string]any) {
	meta := cpChatMeta{
		sessionID: asString(session["sessionId"]),
		creation:  ParseISOMS(session["creationDate"]),
	}
	if t, ok := session["customTitle"].(string); ok {
		meta.title = t
	}
	var outReqs []map[string]any
	if reqs, ok := session["requests"].([]any); ok {
		for _, r := range reqs {
			if rm, ok := r.(map[string]any); ok {
				outReqs = append(outReqs, rm)
			}
		}
	}
	return meta, outReqs
}

func matchKind1Keys(raw []byte) ([]any, bool) {
	probe := raw
	if len(probe) > 240 {
		probe = probe[:240]
	}
	m := cpKind1KeyRe.FindSubmatch(probe)
	if len(m) < 2 {
		m = cpKind1KeyAltRe.FindSubmatch(probe)
	}
	if len(m) < 2 {
		return nil, false
	}
	var keys []any
	if err := json.Unmarshal(m[1], &keys); err != nil || len(keys) == 0 {
		return nil, false
	}
	return keys, true
}

func shouldSkipLargeKind1(raw []byte) bool {
	if len(raw) <= 100_000 {
		return false
	}
	keys, ok := matchKind1Keys(raw)
	if !ok {
		return false
	}
	if ks, ok := keys[0].(string); ok {
		if ks == "customTitle" {
			return false
		}
		if ks == "requests" {
			if len(keys) <= 2 {
				return false
			}
			if k2, ok := keys[2].(string); ok {
				switch k2 {
				case "message", "response", "modelId", "timestamp", "responseTimestamp":
					return false
				}
			}
			return true
		}
	}
	return true
}

// FlattenPromptElement flattens VS Code toolCallResults (nested PromptElement
// AST nodes, strings, arrays, or wrapper envelopes) into plain text iteratively.
func FlattenPromptElement(obj any) string {
	return flattenPromptElementLimit(obj, 200_000)
}

func flattenPromptElementLimit(obj any, maxNodes int) string {
	if obj == nil {
		return ""
	}
	if s, ok := obj.(string); ok {
		return s
	}
	type frame struct {
		node        any
		breakBefore bool
	}
	var parts []string
	stack := []frame{{node: obj, breakBefore: false}}
	visited := 0

	for len(stack) > 0 && visited < maxNodes {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		visited++

		if top.node == nil {
			continue
		}
		switch node := top.node.(type) {
		case string:
			if node != "" {
				if top.breakBefore && len(parts) > 0 && !strings.HasSuffix(parts[len(parts)-1], "\n") {
					parts = append(parts, "\n")
				}
				parts = append(parts, node)
			}
		case []any:
			for i := len(node) - 1; i >= 0; i-- {
				item := node[i]
				sep := top.breakBefore
				if i != 0 {
					_, isStr := item.(string)
					isMid := false
					if im, ok := item.(map[string]any); ok {
						_, isMid = im["$mid"]
					}
					sep = isStr || isMid
				}
				stack = append(stack, frame{node: item, breakBefore: sep})
			}
		case map[string]any:
			lbb := top.breakBefore || asBool(node["lineBreakBefore"])
			text, isTextStr := node["text"].(string)
			children, _ := node["children"].([]any)
			if isTextStr && text != "" {
				if lbb && len(parts) > 0 && !strings.HasSuffix(parts[len(parts)-1], "\n") {
					parts = append(parts, "\n")
				}
				parts = append(parts, text)
				lbb = false
			}
			if len(children) > 0 {
				for i := len(children) - 1; i >= 0; i-- {
					childLBB := false
					if i == 0 {
						childLBB = lbb
					}
					stack = append(stack, frame{node: children[i], breakBefore: childLBB})
				}
				continue
			}
			if isTextStr {
				continue
			}
			if v, ok := node["node"]; ok && v != nil {
				stack = append(stack, frame{node: v, breakBefore: lbb})
			} else if v, ok := node["value"]; ok && v != nil {
				stack = append(stack, frame{node: v, breakBefore: lbb})
			} else if v, ok := node["content"]; ok && v != nil {
				stack = append(stack, frame{node: v, breakBefore: lbb})
			}
		}
	}
	return strings.Join(parts, "")
}

// ResolveModelFromDetails extracts the resolved model name from VS Code
// result.details strings such as "Grok Code Fast 1 • 1x" -> "Grok Code Fast 1".
func ResolveModelFromDetails(details any) string {
	s, ok := details.(string)
	if !ok {
		return ""
	}
	text := strings.TrimSpace(s)
	if text == "" {
		return ""
	}
	parts := cpModelDetailsSepRe.Split(text, 2)
	return strings.TrimSpace(parts[0])
}

func tcrIsError(entry any) bool {
	m, ok := entry.(map[string]any)
	return ok && (asBool(m["isError"]) || asBool(m["is_error"]))
}

func slimResultObj(val any) map[string]any {
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	out := make(map[string]any)
	if details, ok := m["details"].(string); ok && strings.TrimSpace(details) != "" {
		out["details"] = details
	}
	if usage, ok := m["usage"].(map[string]any); ok {
		slimU := make(map[string]any, len(usage))
		for k, v := range usage {
			if k != "promptTokenDetails" {
				slimU[k] = v
			}
		}
		if len(slimU) > 0 {
			out["usage"] = slimU
		}
	}
	if _, ok := asPosFloat(m["cost"]); ok {
		out["cost"] = m["cost"]
	}

	if md, ok := m["metadata"].(map[string]any); ok {
		slimMD := make(map[string]any)
		for _, key := range []string{
			"usage",
			"resolvedModel",
			"details",
			"promptTokens",
			"outputTokens",
			"completionTokens",
			"cacheReadTokens",
			"cacheWriteTokens",
			"cost",
		} {
			if v, ok := md[key]; ok && v != nil {
				slimMD[key] = v
			}
		}
		if rounds, ok := md["toolCallRounds"].([]any); ok {
			var slimRounds []any
			for _, rnd := range rounds {
				rm, ok := rnd.(map[string]any)
				if !ok {
					continue
				}
				tcs, ok := rm["toolCalls"].([]any)
				if !ok || len(tcs) == 0 {
					continue
				}
				var slimTCs []any
				for _, tc := range tcs {
					tcm, ok := tc.(map[string]any)
					if ok && isTruthy(tcm["id"]) {
						slimTCs = append(slimTCs, map[string]any{
							"id":   tcm["id"],
							"name": tcm["name"],
						})
					}
				}
				if len(slimTCs) > 0 {
					slimRounds = append(slimRounds, map[string]any{"toolCalls": slimTCs})
				}
			}
			if len(slimRounds) > 0 {
				slimMD["toolCallRounds"] = slimRounds
			}
		}
		if tcr, ok := md["toolCallResults"].(map[string]any); ok && len(tcr) > 0 {
			flatTCR := make(map[string]any, len(tcr))
			for cid, entry := range tcr {
				if cid == "" {
					continue
				}
				flatText := FlattenPromptElement(entry)
				isErr := tcrIsError(entry)
				if flatText != "" || isErr {
					flatTCR[cid] = map[string]any{"text": flatText, "isError": isErr}
				}
			}
			if len(flatTCR) > 0 {
				slimMD["toolCallResults"] = flatTCR
			}
		}
		if len(slimMD) > 0 {
			out["metadata"] = slimMD
		}
	}
	return out
}

func normToolToken(name string) string {
	s := strings.ToLower(name)
	for _, prefix := range []string{"copilot_", "vscode_", "run_in_"} {
		if strings.HasPrefix(s, prefix) {
			s = s[len(prefix):]
		}
	}
	return cpNonAlnumRe.ReplaceAllString(s, "")
}

func unquoteJSONFragment(fragment []byte) (string, bool) {
	quoted := make([]byte, 0, len(fragment)+2)
	quoted = append(quoted, '"')
	quoted = append(quoted, fragment...)
	quoted = append(quoted, '"')
	var parsed string
	if err := json.Unmarshal(quoted, &parsed); err != nil {
		return "", false
	}
	return parsed, true
}

func toolsCompatible(invName, roundName string) bool {
	a, b := normToolToken(invName), normToolToken(roundName)
	if a == "" || b == "" {
		return true
	}
	if a == b || strings.Contains(b, a) || strings.Contains(a, b) {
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

func attachToolCallResults(tools []model.ToolCall, md map[string]any, forIndex bool) {
	tcr, ok := md["toolCallResults"].(map[string]any)
	if !ok || len(tcr) == 0 || len(tools) == 0 {
		return
	}

	apply := func(call *model.ToolCall, entry any) {
		text := FlattenPromptElement(entry)
		isErr := tcrIsError(entry)
		if text != "" && call.Output == "" {
			out := capToolOutput(text, forIndex)
			call.Output = out
			call.ResultPreview = model.Truncate(out, 500)
		}
		if isErr {
			call.IsError = true
		}
	}

	attached := make(map[int]bool)
	usedKeys := make(map[string]bool)

	// Pass 1: direct match by toolCallId.
	for idx := range tools {
		cid := tools[idx].CallID
		if cid != "" {
			if entry, ok := tcr[cid]; ok {
				apply(&tools[idx], entry)
				attached[idx] = true
				usedKeys[cid] = true
			}
		}
	}

	// Pass 2: correlate UI UUIDs with toolCallRounds[].toolCalls[].id.
	rounds, ok := md["toolCallRounds"].([]any)
	if !ok || len(attached) == len(tools) {
		return
	}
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
	if len(roundCalls) == 0 {
		return
	}

	if len(tools) == len(roundCalls) {
		for idx, rc := range roundCalls {
			if attached[idx] {
				continue
			}
			rcID, _ := rc["id"].(string)
			if entry, ok := tcr[rcID]; ok && !usedKeys[rcID] {
				apply(&tools[idx], entry)
				attached[idx] = true
				usedKeys[rcID] = true
			}
		}
		return
	}

	var unmatchedTools []int
	for idx := range tools {
		if !attached[idx] {
			unmatchedTools = append(unmatchedTools, idx)
		}
	}
	var unmatchedRCs []map[string]any
	for _, rc := range roundCalls {
		rcID, _ := rc["id"].(string)
		if _, ok := tcr[rcID]; ok && !usedKeys[rcID] {
			unmatchedRCs = append(unmatchedRCs, rc)
		}
	}
	if len(unmatchedTools) == len(unmatchedRCs) {
		for i, idx := range unmatchedTools {
			rcID, _ := unmatchedRCs[i]["id"].(string)
			apply(&tools[idx], tcr[rcID])
			attached[idx] = true
			usedKeys[rcID] = true
		}
		return
	}

	rcCursor := 0
	for _, idx := range unmatchedTools {
		for rcCursor < len(unmatchedRCs) {
			rc := unmatchedRCs[rcCursor]
			rcName := asString(rc["name"])
			if toolsCompatible(tools[idx].Name, rcName) {
				rcID, _ := rc["id"].(string)
				apply(&tools[idx], tcr[rcID])
				attached[idx] = true
				usedKeys[rcID] = true
				rcCursor++
				break
			}
			rcCursor++
		}
	}
}

// ExtractSkippedResultMeta pulls lightweight token/cost/model metadata from
// oversized or unparseable kind=1 ["requests", idx, "result"] lines via regex.
func ExtractSkippedResultMeta(raw []byte) (int, map[string]any, bool) {
	keys, ok := matchKind1Keys(raw)
	if !ok || len(keys) != 3 {
		return 0, nil, false
	}
	k0, _ := keys[0].(string)
	reqIdx, ok1 := asExactInt(keys[1])
	k2, _ := keys[2].(string)
	if k0 != "requests" || !ok1 || k2 != "result" {
		return 0, nil, false
	}

	tail := raw
	if len(raw) > 16384 {
		tail = raw[len(raw)-16384:]
	}
	md := make(map[string]any)
	intSpecs := []struct {
		rx   *regexp.Regexp
		name string
	}{
		{cpPromptTokensRe, "promptTokens"},
		{cpOutputTokensRe, "outputTokens"},
		{cpCompletionTokensRe, "completionTokens"},
		{cpCacheReadRe, "cacheReadTokens"},
		{cpCacheWriteRe, "cacheWriteTokens"},
	}
	for _, sp := range intSpecs {
		match := sp.rx.FindSubmatch(tail)
		if match == nil {
			match = sp.rx.FindSubmatch(raw)
		}
		if len(match) >= 2 {
			if v, err := strconv.Atoi(string(match[1])); err == nil {
				md[sp.name] = v
			}
		}
	}
	costMatch := cpCostRe.FindSubmatch(tail)
	if costMatch == nil {
		costMatch = cpCostRe.FindSubmatch(raw)
	}
	if len(costMatch) >= 2 {
		if f, err := strconv.ParseFloat(string(costMatch[1]), 64); err == nil {
			md["cost"] = f
		}
	}

	detailsStr := ""
	dmList := cpDetailsRe.FindAllSubmatch(tail, -1)
	if len(dmList) == 0 {
		dmList = cpDetailsRe.FindAllSubmatch(raw, -1)
	}
	if len(dmList) > 0 {
		last := dmList[len(dmList)-1][1]
		if parsed, ok := unquoteJSONFragment(last); ok && strings.TrimSpace(parsed) != "" {
			detailsStr = parsed
		}
	}

	stub := make(map[string]any)
	if len(md) > 0 {
		stub["metadata"] = md
	}
	if detailsStr != "" {
		stub["details"] = detailsStr
	}
	if len(stub) == 0 {
		return 0, nil, false
	}
	return reqIdx, stub, true
}

func extractLargeResultPatch(raw []byte) (int, map[string]any, bool) {
	keys, ok := matchKind1Keys(raw)
	if !ok || len(keys) != 3 {
		return 0, nil, false
	}
	k0, _ := keys[0].(string)
	reqIdx, ok1 := asExactInt(keys[1])
	k2, _ := keys[2].(string)
	if k0 != "requests" || !ok1 || k2 != "result" {
		return 0, nil, false
	}
	if len(raw) <= MaxResultParseBytes {
		var op map[string]any
		if err := json.Unmarshal(raw, &op); err != nil {
			return ExtractSkippedResultMeta(raw)
		}
		if op == nil {
			return 0, nil, false
		}
		slim := slimResultObj(op["v"])
		if len(slim) == 0 {
			return 0, nil, false
		}
		return reqIdx, slim, true
	}
	return ExtractSkippedResultMeta(raw)
}

func parsePatchChatFile(path string) (cpChatMeta, []map[string]any, error) {
	fh, err := os.Open(path)
	if err != nil {
		return cpChatMeta{}, nil, err
	}
	defer fh.Close()

	session := make(map[string]any)
	reader := bufio.NewReaderSize(fh, 64*1024)
	idx := 0
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) == 0 {
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return cpChatMeta{}, nil, readErr
			}
			break
		}
		if idx == 0 {
			raw = StripUTF8BOM(raw)
		}
		idx++
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			if readErr != nil {
				break
			}
			continue
		}

		if shouldSkipLargeKind1(trimmed) {
			if reqIdx, resStub, ok := extractLargeResultPatch(trimmed); ok {
				if reqs, ok := session["requests"].([]any); ok && reqIdx >= 0 && reqIdx < len(reqs) {
					if rm, ok := reqs[reqIdx].(map[string]any); ok {
						rm["result"] = resStub
					}
				}
			}
			if readErr != nil {
				break
			}
			continue
		}

		var op map[string]any
		if err := json.Unmarshal(trimmed, &op); err != nil || op == nil {
			if readErr != nil {
				break
			}
			continue
		}
		kind, ok := asExactInt(op["kind"])
		if !ok {
			if readErr != nil {
				break
			}
			continue
		}
		if kind == 0 {
			if val, ok := op["v"].(map[string]any); ok {
				session = val
			}
			if readErr != nil {
				break
			}
			continue
		}
		keys, ok := op["k"].([]any)
		if !ok || len(keys) == 0 {
			if readErr != nil {
				break
			}
			continue
		}

		var node any = session
		reached := true
		for _, k := range keys[:len(keys)-1] {
			node = cpChild(node, k)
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
				cpSetChild(node, last, val)
			case 2:
				target := cpChild(node, last)
				if target == nil {
					if nm, ok := node.(map[string]any); ok {
						if ls, ok := last.(string); ok {
							target = []any{}
							nm[ls] = target
						}
					}
				}
				if list, ok := target.([]any); ok {
					if start, ok := asExactInt(op["i"]); ok && start >= 0 && start <= len(list) {
						list = list[:start]
					}
					if addVals, ok := val.([]any); ok {
						list = append(list, addVals...)
					}
					cpSetChild(node, last, list)
				}
			case 3:
				cpSetChild(node, last, nil)
			}
		}

		if readErr != nil {
			break
		}
	}

	meta, reqs := cpChatParts(session)
	return meta, reqs, nil
}

func parseChatFile(path string) (cpChatMeta, []map[string]any, error) {
	if !strings.EqualFold(filepath.Ext(path), ".json") {
		return parsePatchChatFile(path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cpChatMeta{}, nil, err
	}
	var session map[string]any
	if err := json.Unmarshal(StripUTF8BOM(raw), &session); err != nil || session == nil {
		session = map[string]any{}
	}
	meta, reqs := cpChatParts(session)
	return meta, reqs, nil
}

func cpUserText(message any) string {
	switch m := message.(type) {
	case string:
		return m
	case map[string]any:
		if s, ok := m["text"].(string); ok {
			return s
		}
		if parts, ok := m["parts"].([]any); ok {
			var chunks []string
			for _, p := range parts {
				if pm, ok := p.(map[string]any); ok {
					if s, ok := pm["text"].(string); ok && s != "" {
						chunks = append(chunks, s)
					}
				}
			}
			return strings.Join(chunks, "\n")
		}
	}
	return ""
}

func cpChatRecords(
	path string,
	request map[string]any,
	requestIndex int,
	session model.SessionMeta,
	forIndex bool,
	includeRaw bool,
) []MessageWithRaw {
	userText := cpUserText(request["message"])
	ts := ParseISOMS(request["timestamp"])
	if ts == 0 {
		ts = session.FirstTS
	}
	responseTS := ParseISOMS(request["responseTimestamp"])
	modelName := asString(request["modelId"])
	text, reasoning, tools, toolTS := cpExtractResponse(request["response"], forIndex)

	var recs []model.MessageRecord
	baseLine := (requestIndex + 1) * 10
	if strings.TrimSpace(userText) != "" {
		recs = append(recs, model.MessageRecord{
			Agent:     "copilot",
			SessionID: session.SessionID,
			TSMs:      ts,
			Role:      "user",
			Text:      userText,
			Locator:   model.NewCopilotChatLocator(path, baseLine, requestIndex, "user"),
			Subagent:  session.Subagent,
			Cwd:       session.Cwd,
		})
	}
	if text != "" || reasoning != "" || len(tools) > 0 {
		assistantTS := ts
		if responseTS > assistantTS {
			assistantTS = responseTS
		}
		if toolTS > assistantTS {
			assistantTS = toolTS
		}

		var reqUsage *model.UsageStats
		if resultObj, ok := request["result"].(map[string]any); ok {
			md, _ := resultObj["metadata"].(map[string]any)
			if md == nil {
				md = map[string]any{}
			}
			attachToolCallResults(tools, md, forIndex)
			var uSrc any
			if isTruthy(resultObj["usage"]) {
				uSrc = resultObj["usage"]
			} else if isTruthy(md["usage"]) {
				uSrc = md["usage"]
			} else {
				uSrc = md
			}
			fallbackCost := resultObj["cost"]
			if fallbackCost == nil {
				fallbackCost = md["cost"]
			}
			var costVal *float64
			if f, ok := asPosFloat(fallbackCost); ok {
				costVal = floatPtr(f)
			}
			reqUsage = ParseUsageDict(uSrc, costVal, boolPtr(true))

			resolved := ""
			if rm, ok := md["resolvedModel"].(string); ok && strings.TrimSpace(rm) != "" {
				resolved = strings.TrimSpace(rm)
			}
			if resolved == "" {
				det := resultObj["details"]
				if det == nil || det == "" {
					det = md["details"]
				}
				resolved = ResolveModelFromDetails(det)
			}
			if resolved != "" && (modelName == "" || strings.EqualFold(modelName, "copilot/auto") || strings.EqualFold(modelName, "auto")) {
				modelName = resolved
			}
		}

		recs = append(recs, model.MessageRecord{
			Agent:     "copilot",
			SessionID: session.SessionID,
			TSMs:      assistantTS,
			Role:      "assistant",
			Text:      text,
			Reasoning: reasoning,
			Tools:     tools,
			Locator:   model.NewCopilotChatLocator(path, baseLine+1, requestIndex, "assistant"),
			Subagent:  session.Subagent,
			Cwd:       session.Cwd,
			Model:     modelName,
			Usage:     reqUsage,
		})
	}

	out := make([]MessageWithRaw, len(recs))
	for i, r := range recs {
		var raw map[string]any
		if includeRaw {
			raw = request
		}
		out[i] = MessageWithRaw{Record: r, Raw: raw}
	}
	return out
}

func cpEventsReasoning(data map[string]any) string {
	if s, ok := data["reasoningText"].(string); ok && s != "" {
		return s
	}
	blocks := data["reasoningBlocks"]
	if bm, ok := blocks.(map[string]any); ok {
		blocks = bm["blocks"]
	}
	list, ok := blocks.([]any)
	if !ok {
		return ""
	}
	var out []string
	for _, item := range list {
		bm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if summary, ok := bm["summary"].([]any); ok {
			for _, entry := range summary {
				if em, ok := entry.(map[string]any); ok {
					if s, ok := em["text"].(string); ok && s != "" {
						out = append(out, s)
					}
				}
			}
		}
	}
	return strings.Join(out, "\n")
}

func iterCopilotEvents(
	path string,
	session *model.SessionMeta,
	forIndex bool,
	includeRaw bool,
) ([]MessageWithRaw, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	var records []*model.MessageRecord
	raws := make(map[*model.MessageRecord]map[string]any)
	calls := make(map[string]toolRef)
	byAPICall := make(map[string]*model.MessageRecord)
	type queuedUsage struct {
		usage    *model.UsageStats
		fallback *model.MessageRecord
	}
	pendingUsage := make(map[string]*queuedUsage)
	var pendingUsageOrder []string
	var lastAssistant *model.MessageRecord
	cwd := session.Cwd
	modelName := ""

	addUsage := func(target *model.MessageRecord, u *model.UsageStats) {
		if target.Usage == nil {
			target.Usage = u
		} else {
			target.Usage.Add(u)
		}
	}

	addRec := func(rec *model.MessageRecord, raw map[string]any) {
		records = append(records, rec)
		if includeRaw {
			raws[rec] = raw
		}
		if rec.Role == "assistant" {
			lastAssistant = rec
		}
	}

	reader := bufio.NewReaderSize(fh, 64*1024)
	lineNo := 0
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
		lineNo++
		if lineNo == 1 {
			raw = StripUTF8BOM(raw)
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			if readErr != nil {
				break
			}
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(trimmed, &ev); err != nil || ev == nil {
			if readErr != nil {
				break
			}
			continue
		}
		etype, _ := ev["type"].(string)
		data, _ := ev["data"].(map[string]any)
		if data == nil {
			data = map[string]any{}
		}
		ts := ParseISOMS(ev["timestamp"])
		if ts == 0 {
			ts = session.FirstTS
		}
		loc := model.NewCopilotEventsLocator(path, lineNo)

		switch etype {
		case "session.start", "session.resume":
			if ctx, ok := data["context"].(map[string]any); ok {
				if c, ok := ctx["cwd"].(string); ok {
					cwd = c
					if cwd != "" && session.Cwd == "" {
						session.Cwd = cwd
					}
				}
			}
			if selected, ok := data["selectedModel"].(string); ok && selected != "" {
				modelName = selected
			}

		case "session.model_change":
			if nm, ok := data["newModel"].(string); ok && nm != "" {
				modelName = nm
			}

		case "user.message":
			if text, ok := data["content"].(string); ok && strings.TrimSpace(text) != "" {
				addRec(&model.MessageRecord{
					Agent:     "copilot",
					SessionID: session.SessionID,
					TSMs:      ts,
					Role:      "user",
					Text:      text,
					Locator:   loc,
					Subagent:  session.Subagent,
					Cwd:       cwd,
				}, ev)
			}

		case "assistant.message":
			text, _ := data["content"].(string)
			reasoning := cpEventsReasoning(data)
			var tools []model.ToolCall
			type pendingCall struct {
				id  string
				idx int
			}
			var newCalls []pendingCall
			if reqs, ok := data["toolRequests"].([]any); ok {
				for _, item := range reqs {
					req, ok := item.(map[string]any)
					if !ok || req == nil {
						continue
					}
					args := req["arguments"]
					var storedInput any
					if !forIndex {
						storedInput = args
					}
					call := model.ToolCall{
						Name:         asString(req["name"]),
						InputSummary: SummarizeInput(args),
						Input:        storedInput,
						CallID:       asString(req["toolCallId"]),
					}
					tools = append(tools, call)
					if call.CallID != "" {
						newCalls = append(newCalls, pendingCall{id: call.CallID, idx: len(tools) - 1})
					}
				}
			}
			if text != "" || reasoning != "" || len(tools) > 0 {
				msgModel, _ := data["model"].(string)
				if msgModel == "" {
					msgModel = modelName
				}
				apiCallID := asString(data["apiCallId"])
				rec := &model.MessageRecord{
					Agent:     "copilot",
					SessionID: session.SessionID,
					TSMs:      ts,
					Role:      "assistant",
					Text:      text,
					Reasoning: reasoning,
					Tools:     tools,
					Locator:   loc,
					Subagent:  session.Subagent,
					Cwd:       cwd,
					Model:     msgModel,
				}
				for _, nc := range newCalls {
					calls[nc.id] = toolRef{rec: rec, idx: nc.idx}
				}
				if apiCallID != "" {
					byAPICall[apiCallID] = rec
					if queued, ok := pendingUsage[apiCallID]; ok {
						delete(pendingUsage, apiCallID)
						addUsage(rec, queued.usage)
					}
				}
				addRec(rec, ev)
			}

		case "session.usage_record", "assistant.usage":
			uObj := data
			if um, ok := data["usage"].(map[string]any); ok {
				uObj = um
			}
			ptype := strings.ToLower(asString(uObj["providerType"]))
			includesCache := ptype != "anthropic"
			if u := ParseUsageDict(uObj, nil, boolPtr(includesCache)); u != nil {
				apiCallID := asString(uObj["apiCallId"])
				if apiCallID == "" {
					apiCallID = asString(data["apiCallId"])
				}
				if apiCallID != "" {
					if target, ok := byAPICall[apiCallID]; ok {
						addUsage(target, u)
					} else if q, ok := pendingUsage[apiCallID]; ok {
						q.usage.Add(u)
					} else {
						pendingUsage[apiCallID] = &queuedUsage{usage: u, fallback: lastAssistant}
						pendingUsageOrder = append(pendingUsageOrder, apiCallID)
					}
				} else if lastAssistant != nil {
					addUsage(lastAssistant, u)
				}
			}

		case "tool.execution_complete":
			ref, ok := calls[asString(data["toolCallId"])]
			if !ok {
				break
			}
			call := ref.get()
			if call == nil {
				break
			}
			outStr := ""
			switch result := data["result"].(type) {
			case map[string]any:
				if c, ok := result["content"].(string); ok {
					outStr = c
				} else if result["content"] != nil {
					outStr = asString(result["content"])
				}
			case string:
				outStr = result
			}
			errObj := data["error"]
			if outStr == "" {
				if em, ok := errObj.(map[string]any); ok {
					if msg, ok := em["message"].(string); ok {
						outStr = "error: " + msg
					}
				}
			}
			if outStr != "" {
				outStr = capToolOutput(outStr, forIndex)
				call.Output = outStr
				call.ResultPreview = model.Truncate(outStr, 500)
			}
			if s, ok := data["success"].(bool); (ok && !s) || isTruthy(errObj) {
				call.IsError = true
			}
		}

		if readErr != nil {
			break
		}
	}

	for _, id := range pendingUsageOrder {
		q, ok := pendingUsage[id]
		if !ok {
			continue
		}
		target := q.fallback
		if target == nil {
			target = lastAssistant
		}
		if target != nil {
			addUsage(target, q.usage)
		}
	}

	out := make([]MessageWithRaw, len(records))
	for i, rec := range records {
		var raw map[string]any
		if includeRaw {
			raw = raws[rec]
			if raw == nil {
				raw = map[string]any{}
			}
		}
		out[i] = MessageWithRaw{Record: *rec, Raw: raw}
	}
	return out, nil
}

// CopilotProvider reads VS Code Copilot Chat sessions (JSONL patch streams &
// JSON snapshots across Code/Insiders/Exploration/VSCodium/code-server/remote/
// portable) and Copilot CLI ~/.copilot/session-state/*/events.jsonl sessions.
type CopilotProvider struct {
	root string
	opts Options
}

// NewCopilotProvider constructs a Copilot provider rooted at root (or the
// default ~/.copilot path when root is empty).
func NewCopilotProvider(root string, opts ...Options) *CopilotProvider {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if root == "" {
		root = DefaultProviderPaths(o)["copilot"]
	}
	return &CopilotProvider{
		root: root,
		opts: o,
	}
}

func (p *CopilotProvider) Name() string         { return "copilot" }
func (p *CopilotProvider) Kind() string         { return "jsonl" }
func (p *CopilotProvider) SupportsAppend() bool { return false }

func (p *CopilotProvider) SourceFingerprint(path string) (int64, int64, error) {
	return DefaultSourceFingerprint(path)
}

func (p *CopilotProvider) extraChatStores() []string {
	if p.opts.envString("SESSIONDEX_COPILOT_DIR") != "" ||
		p.opts.envString("SESSIONDEX_PROVIDERS_DIR") != "" {
		return nil
	}
	defaultRoot := envDefaultProviderPaths(p.opts)["copilot"]
	if !sameResolvedPath(p.root, defaultRoot) {
		return nil
	}
	home := p.opts.EffectiveHome()
	if home == "" {
		return nil
	}
	var candidates []string
	for _, userDir := range VSCodeUserDirs(home, p.opts.lookupEnv) {
		candidates = append(candidates,
			filepath.Join(userDir, "workspaceStorage"),
			filepath.Join(userDir, "globalStorage", "emptyWindowChatSessions"),
			filepath.Join(userDir, "profiles"),
		)
	}
	seen := make(map[string]struct{}, len(candidates))
	var out []string
	for _, c := range candidates {
		cleaned := filepath.Clean(c)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		if isDir(cleaned) {
			out = append(out, cleaned)
		}
	}
	return out
}

func (p *CopilotProvider) HasStorage() bool {
	return pathExists(p.root) || len(p.extraChatStores()) > 0
}

func (p *CopilotProvider) chatFiles() []string {
	extra := p.extraChatStores()
	roots := make([]string, 0, 1+len(extra))
	roots = append(roots, p.root)
	roots = append(roots, extra...)

	var files []string
	seen := make(map[string]struct{})

	for _, root := range roots {
		if !isDir(root) {
			continue
		}
		base := filepath.Base(root)
		var patterns []string
		switch base {
		case "chatSessions", "emptyWindowChatSessions":
			patterns = []string{"."}
		case "workspaceStorage":
			patterns = []string{filepath.Join("*", "chatSessions"), "chatSessions"}
		case "profiles":
			patterns = []string{
				filepath.Join("*", "globalStorage", "emptyWindowChatSessions"),
				filepath.Join("*", "workspaceStorage", "*", "chatSessions"),
			}
		default:
			patterns = []string{
				"chatSessions",
				filepath.Join("*", "chatSessions"),
				filepath.Join("workspaceStorage", "*", "chatSessions"),
				filepath.Join("workspaceStorage", "chatSessions"),
				"emptyWindowChatSessions",
				filepath.Join("globalStorage", "emptyWindowChatSessions"),
				filepath.Join("*", "globalStorage", "emptyWindowChatSessions"),
				filepath.Join("*", "workspaceStorage", "*", "chatSessions"),
				filepath.Join("profiles", "*", "globalStorage", "emptyWindowChatSessions"),
				filepath.Join("profiles", "*", "workspaceStorage", "*", "chatSessions"),
			}
		}

		for _, dirPat := range patterns {
			for _, ext := range []string{"jsonl", "json"} {
				var globPat string
				if dirPat == "." {
					globPat = filepath.Join(root, "*."+ext)
				} else {
					globPat = filepath.Join(root, dirPat, "*."+ext)
				}
				matches, err := filepath.Glob(globPat)
				if err != nil {
					continue
				}
				sort.Strings(matches)
				for _, m := range matches {
					if !isFile(m) {
						continue
					}
					key := m
					if abs, err := filepath.Abs(m); err == nil {
						key = abs
					}
					if eval, err := filepath.EvalSymlinks(key); err == nil {
						key = eval
					}
					if _, dup := seen[key]; dup {
						continue
					}
					seen[key] = struct{}{}
					files = append(files, m)
				}
			}
		}
	}
	return files
}

func (p *CopilotProvider) stateFiles() []string {
	dirs := []string{filepath.Join(p.root, "session-state")}
	if filepath.Base(p.root) == "session-state" {
		dirs = append(dirs, p.root)
	}
	var files []string
	seen := make(map[string]struct{})
	for _, dir := range dirs {
		if !isDir(dir) {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(dir, "*", "events.jsonl"))
		if err != nil {
			continue
		}
		sort.Strings(matches)
		for _, m := range matches {
			if !isFile(m) {
				continue
			}
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			files = append(files, m)
		}
	}
	return files
}

func (p *CopilotProvider) chatMeta(path string) model.SessionMeta {
	sid := ""
	var creation int64
	title := ""

	if st, err := os.Stat(path); err == nil {
		fileSize := st.Size()
		if fh, err := os.Open(path); err == nil {
			prefix := make([]byte, copilotHeaderBytes)
			n, _ := io.ReadFull(fh, prefix)
			prefix = prefix[:n]
			if !bytes.Contains(prefix, []byte(`"sessionId"`)) {
				if _, err := fh.Seek(0, io.SeekStart); err == nil {
					r := bufio.NewReaderSize(fh, 64*1024)
					if firstLine, err := r.ReadBytes('\n'); err == nil || len(firstLine) > 0 {
						if bytes.Contains(firstLine, []byte(`"sessionId"`)) {
							prefix = firstLine
						}
					}
				}
			}
			var tail []byte
			if fileSize > copilotHeaderBytes {
				seekPos := fileSize - copilotTailBytes
				if seekPos < 0 {
					seekPos = 0
				}
				if _, err := fh.Seek(seekPos, io.SeekStart); err == nil {
					tail = make([]byte, copilotTailBytes)
					tn, _ := io.ReadFull(fh, tail)
					tail = tail[:tn]
				}
			}
			_ = fh.Close()

			sample := prefix
			if len(tail) > 0 {
				sample = make([]byte, 0, len(prefix)+1+len(tail))
				sample = append(sample, prefix...)
				sample = append(sample, '\n')
				sample = append(sample, tail...)
			}
			if m := cpSessionIDRe.FindSubmatch(sample); len(m) >= 2 {
				sid = string(m[1])
			}
			if m := cpCreationRe.FindSubmatch(sample); len(m) >= 2 {
				if v, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil {
					creation = v
				}
			}
			titleMatches := cpCustomTitlePatchRe.FindAllSubmatch(sample, -1)
			if len(titleMatches) == 0 {
				titleMatches = cpCustomTitleRe.FindAllSubmatch(sample, -1)
			}
			if len(titleMatches) > 0 {
				last := titleMatches[len(titleMatches)-1][1]
				if parsed, ok := unquoteJSONFragment(last); ok {
					title = parsed
				}
			}
		}
	}

	if sid == "" {
		base := filepath.Base(path)
		sid = strings.TrimSuffix(base, filepath.Ext(base))
	}
	var mtime int64
	if st, err := os.Stat(path); err == nil {
		mtime = st.ModTime().UnixMilli()
	}
	firstTS := creation
	if firstTS == 0 {
		firstTS = mtime
	}
	return model.SessionMeta{
		Agent:     p.Name(),
		SessionID: sid,
		Title:     title,
		Cwd:       WorkspaceCwd(path),
		FilePath:  path,
		FirstTS:   firstTS,
		LastTS:    mtime,
		Subagent:  false,
		Sources:   []string{path},
	}
}

func (p *CopilotProvider) stateMeta(eventsPath string) model.SessionMeta {
	parent := filepath.Dir(eventsPath)
	info := parseWorkspaceYAML(filepath.Join(parent, "workspace.yaml"))
	var mtime int64
	if st, err := os.Stat(eventsPath); err == nil {
		mtime = st.ModTime().UnixMilli()
	}
	sid := info["id"]
	if sid == "" {
		sid = filepath.Base(parent)
	}
	title := info["name"]
	if title == "" {
		title = info["summary"]
	}
	if title == "" {
		title = info["title"]
	}
	firstTS := ParseISOMS(info["created_at"])
	if firstTS == 0 {
		firstTS = mtime
	}
	lastTS := ParseISOMS(info["updated_at"])
	if lastTS == 0 {
		lastTS = mtime
	}
	return model.SessionMeta{
		Agent:     p.Name(),
		SessionID: sid,
		Title:     title,
		Cwd:       info["cwd"],
		FilePath:  eventsPath,
		FirstTS:   firstTS,
		LastTS:    lastTS,
		Subagent:  false,
		Sources:   []string{eventsPath},
	}
}

func (p *CopilotProvider) Discover() ([]model.SessionMeta, error) {
	byID := make(map[string]*model.SessionMeta)
	var order []string

	for _, path := range p.chatFiles() {
		meta := p.chatMeta(path)
		if existing, ok := byID[meta.SessionID]; ok {
			newIsJSONL := 0
			if strings.EqualFold(filepath.Ext(path), ".jsonl") {
				newIsJSONL = 1
			}
			oldIsJSONL := 0
			if strings.EqualFold(filepath.Ext(existing.FilePath), ".jsonl") {
				oldIsJSONL = 1
			}
			newWins := meta.LastTS > existing.LastTS || (meta.LastTS == existing.LastTS && newIsJSONL > oldIsJSONL)
			if newWins {
				if meta.Title == "" && existing.Title != "" {
					meta.Title = existing.Title
				}
				if meta.Cwd == "" && existing.Cwd != "" {
					meta.Cwd = existing.Cwd
				}
				*existing = meta
			} else {
				if existing.Title == "" && meta.Title != "" {
					existing.Title = meta.Title
				}
				if existing.Cwd == "" && meta.Cwd != "" {
					existing.Cwd = meta.Cwd
				}
			}
			continue
		}
		cp := meta
		byID[meta.SessionID] = &cp
		order = append(order, meta.SessionID)
	}

	for _, events := range p.stateFiles() {
		meta := p.stateMeta(events)
		if _, exists := byID[meta.SessionID]; exists {
			continue
		}
		cp := meta
		byID[meta.SessionID] = &cp
		order = append(order, meta.SessionID)
	}

	out := make([]model.SessionMeta, 0, len(order))
	for _, sid := range order {
		out = append(out, *byID[sid])
	}
	return out, nil
}

func (p *CopilotProvider) iterSource(
	path string,
	session *model.SessionMeta,
	forIndex bool,
	includeRaw bool,
) ([]MessageWithRaw, error) {
	if filepath.Base(path) == "events.jsonl" || filepath.Base(filepath.Dir(path)) == "session-state" {
		return iterCopilotEvents(path, session, forIndex, includeRaw)
	}
	chatMeta, requests, err := parseChatFile(path)
	if err != nil {
		return nil, err
	}
	if chatMeta.title != "" {
		session.Title = chatMeta.title
	}
	if chatMeta.creation != 0 && (session.FirstTS == 0 || chatMeta.creation < session.FirstTS) {
		session.FirstTS = chatMeta.creation
	}
	var out []MessageWithRaw
	for reqIdx, req := range requests {
		out = append(out, cpChatRecords(path, req, reqIdx, *session, forIndex, includeRaw)...)
	}
	return out, nil
}

func (p *CopilotProvider) ScanSource(
	path string,
	session *model.SessionMeta,
	_ map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	if session == nil {
		session = &model.SessionMeta{Agent: p.Name()}
	}
	items, err := p.iterSource(path, session, true, false)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if err := emit(it.Record); err != nil {
			return nil, err
		}
	}
	return map[string]any{}, nil
}

func (p *CopilotProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error) {
	sources := session.Sources
	if len(sources) == 0 && session.FilePath != "" {
		sources = []string{session.FilePath}
	}
	var out []MessageWithRaw
	for _, source := range sources {
		local := session
		items, err := p.iterSource(source, &local, false, includeRaw)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func (p *CopilotProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	if loc.Path == "" {
		return nil, fmt.Errorf("%w: locator missing path", ErrNotFound)
	}
	switch loc.Kind {
	case model.LocatorKindCopilotChat:
		_, requests, err := parseChatFile(loc.Path)
		if err != nil {
			return nil, err
		}
		if loc.RequestIndex >= 0 && loc.RequestIndex < len(requests) {
			return requests[loc.RequestIndex], nil
		}
		return nil, fmt.Errorf("%w: request %d not found in %s", ErrNotFound, loc.RequestIndex, loc.Path)
	case model.LocatorKindCopilotEvents, model.LocatorKindJSONL:
		return readJSONLLineRaw(loc.Path, loc.Line)
	default:
		return nil, fmt.Errorf("%w: unknown copilot locator kind %q", ErrNotFound, loc.Kind)
	}
}
