package provider

import (
	"container/list"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/windviki/sessiondex/internal/model"
)

const dshDecompCacheMaxBytes = 128 * 1024 * 1024

type dshFingerprint struct {
	size    int64
	mtimeNS int64
}

type dshCacheEntry struct {
	path  string
	fp    dshFingerprint
	lines [][]byte
	bytes int64
}

type dshLRU struct {
	mu      sync.Mutex
	maxSize int64
	curSize int64
	ll      *list.List
	items   map[string]*list.Element
}

func newDshLRU(maxSize int64) *dshLRU {
	return &dshLRU{
		maxSize: maxSize,
		ll:      list.New(),
		items:   make(map[string]*list.Element),
	}
}

func (c *dshLRU) get(path string, fp dshFingerprint) ([][]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[path]; ok {
		ent := elem.Value.(*dshCacheEntry)
		if ent.fp == fp {
			c.ll.MoveToFront(elem)
			return ent.lines, true
		}
	}
	return nil, false
}

func (c *dshLRU) put(path string, fp dshFingerprint, lines [][]byte) {
	var total int64
	for _, l := range lines {
		total += int64(len(l))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[path]; ok {
		old := elem.Value.(*dshCacheEntry)
		c.curSize -= old.bytes
		old.fp = fp
		old.lines = lines
		old.bytes = total
		c.curSize += total
		c.ll.MoveToFront(elem)
	} else {
		ent := &dshCacheEntry{path: path, fp: fp, lines: lines, bytes: total}
		elem := c.ll.PushFront(ent)
		c.items[path] = elem
		c.curSize += total
	}
	for c.curSize > c.maxSize && c.ll.Len() > 1 {
		back := c.ll.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*dshCacheEntry)
		c.ll.Remove(back)
		delete(c.items, ent.path)
		c.curSize -= ent.bytes
	}
}

var dshCache = newDshLRU(dshDecompCacheMaxBytes)

func splitBytesLines(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	var lines [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			end := i
			if end > start && data[end-1] == '\r' {
				end--
			}
			lines = append(lines, data[start:end])
			start = i + 1
		} else if data[i] == '\r' {
			lines = append(lines, data[start:i])
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

// decompressDshLines decompresses a single- or multi-frame zstd JSONL file and
// caches its lines in a bounded thread-safe LRU keyed by (path, size, mtime).
func decompressDshLines(path string) ([][]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	fp := dshFingerprint{size: st.Size(), mtimeNS: st.ModTime().UnixNano()}
	if cached, ok := dshCache.get(path, fp); ok {
		return cached, nil
	}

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

	raw, err := io.ReadAll(dec)
	if err != nil {
		return nil, err
	}
	lines := splitBytesLines(raw)
	dshCache.put(path, fp, lines)
	return lines, nil
}

func extractDshText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, 0, len(c))
		for _, item := range c {
			switch it := item.(type) {
			case string:
				parts = append(parts, it)
			case map[string]any:
				if s, ok := it["text"].(string); ok {
					parts = append(parts, s)
				} else if it["content"] != nil {
					if nested := extractDshText(it["content"]); nested != "" {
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

func parseDshLines(
	lines [][]byte,
	agent string,
	path string,
	session *model.SessionMeta,
	forIndex bool,
	includeRaw bool,
) []MessageWithRaw {
	type pendingItem struct {
		rec *model.MessageRecord
		raw map[string]any
	}
	var pending []pendingItem
	lastCall := make(map[string]toolRef)
	currentModel := ""

	for idx, raw := range lines {
		lineNo := idx + 1
		if lineNo == 1 {
			raw = StripUTF8BOM(raw)
		}
		var rec map[string]any
		if err := json.Unmarshal(raw, &rec); err != nil || rec == nil {
			continue
		}
		rtype, _ := rec["type"].(string)
		ts := ParseISOMS(rec["time"])

		if rtype == "session" {
			if cwd := asString(rec["cwd"]); cwd != "" {
				session.Cwd = cwd
			}
			parent := asString(rec["parentSession"])
			if parent == "" {
				parent = asString(rec["parentId"])
			}
			if parent == "" {
				parent = asString(rec["parentSessionId"])
			}
			if parent != "" && session.ParentSessionID == "" {
				session.ParentSessionID = parent
			}
			if asString(rec["origin"]) == "subagent" || session.ParentSessionID != "" {
				session.Subagent = true
			}
			continue
		}

		if rtype == "session/title" {
			var titleVal string
			if tData, ok := rec["data"].(map[string]any); ok {
				if s, ok := tData["title"].(string); ok {
					titleVal = s
				}
			}
			if titleVal == "" {
				if s, ok := rec["title"].(string); ok {
					titleVal = s
				}
			}
			if trimmed := strings.TrimSpace(titleVal); trimmed != "" {
				session.Title = trimmed
			}
			continue
		}

		if rtype == "request/header" {
			if d, ok := rec["data"].(map[string]any); ok {
				if h, ok := d["header"].(map[string]any); ok {
					if cfg, ok := h["config"].(map[string]any); ok {
						if m := asString(cfg["model"]); m != "" {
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
			if u := ParseUsageDict(uSrc, nil, nil); u != nil {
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

		var role string
		var blocks any
		modelName := ""
		var usage *model.UsageStats

		switch rtype {
		case "user/message":
			role = "user"
			blocks = data["content"]

		case "assistant/message":
			msg, _ := data["message"].(map[string]any)
			if msg == nil {
				continue
			}
			role, _ = msg["role"].(string)
			blocks = msg["content"]
			if src, ok := msg["source"].(map[string]any); ok {
				modelName = asString(src["model"])
			}
			if modelName == "" {
				modelName = currentModel
			}
			rawU := data["usage"]
			if !isTruthy(rawU) {
				rawU = msg["usage"]
			}
			if rawU != nil {
				usage = ParseUsageDict(rawU, nil, nil)
			}

		case "tool/result":
			msg, _ := data["message"].(map[string]any)
			if msg == nil {
				continue
			}
			sourceObj, _ := msg["source"].(map[string]any)
			fallbackCallID := asString(msg["toolCallId"])
			if fallbackCallID == "" {
				fallbackCallID = asString(data["toolCallId"])
			}
			if fallbackCallID == "" {
				fallbackCallID = asString(data["callId"])
			}
			if fallbackCallID == "" && sourceObj != nil {
				fallbackCallID = asString(sourceObj["callId"])
			}

			msgContent := msg["content"]
			var nestedResults []map[string]any
			if listContent, ok := msgContent.([]any); ok {
				for _, item := range listContent {
					if bm, ok := item.(map[string]any); ok && bm["type"] == "tool-result" {
						nestedResults = append(nestedResults, bm)
					}
				}
			}

			if len(nestedResults) > 0 {
				for _, block := range nestedResults {
					cid := asString(block["toolCallId"])
					if cid == "" {
						cid = asString(block["callId"])
					}
					if cid == "" {
						cid = fallbackCallID
					}
					ref, ok := lastCall[cid]
					if !ok {
						continue
					}
					call := ref.get()
					if call == nil {
						continue
					}
					output := capToolOutput(extractDshText(block["content"]), forIndex)
					call.Output = output
					call.ResultPreview = model.Truncate(output, 500)
					if asBool(block["isError"]) || asBool(msg["isError"]) || asBool(data["isError"]) {
						call.IsError = true
					}
				}
			} else if ref, ok := lastCall[fallbackCallID]; ok {
				if call := ref.get(); call != nil {
					output := capToolOutput(extractDshText(msgContent), forIndex)
					call.Output = output
					call.ResultPreview = model.Truncate(output, 500)
					if asBool(msg["isError"]) || asBool(data["isError"]) {
						call.IsError = true
					}
				}
			}
			continue

		default:
			continue
		}

		if role != "user" && role != "assistant" {
			continue
		}

		var texts []string
		var reasoning []string
		var tools []model.ToolCall
		type callRec struct {
			id  string
			idx int
		}
		var newCalls []callRec

		switch b := blocks.(type) {
		case string:
			texts = append(texts, b)
		case []any:
			for _, item := range b {
				block, ok := item.(map[string]any)
				if !ok || block == nil {
					continue
				}
				switch block["type"] {
				case "text":
					if s, ok := block["text"].(string); ok {
						texts = append(texts, s)
					}
				case "reasoning":
					if s, ok := block["text"].(string); ok {
						reasoning = append(reasoning, s)
					}
				case "tool-call":
					args := block["arguments"]
					if s, ok := args.(string); ok {
						var parsed any
						if json.Unmarshal([]byte(s), &parsed) == nil {
							args = parsed
						}
					}
					callID := asString(block["id"])
					var storedInput any
					if !forIndex {
						storedInput = args
					}
					call := model.ToolCall{
						Name:         asString(block["name"]),
						InputSummary: SummarizeInput(args),
						Input:        storedInput,
						CallID:       callID,
					}
					tools = append(tools, call)
					if callID != "" {
						newCalls = append(newCalls, callRec{id: callID, idx: len(tools) - 1})
					}
				}
			}
		}

		record := &model.MessageRecord{
			Agent:     agent,
			SessionID: session.SessionID,
			TSMs:      ts,
			Role:      role,
			Text:      joinNonEmpty(texts, "\n"),
			Reasoning: joinNonEmpty(reasoning, "\n"),
			Tools:     tools,
			Locator:   model.NewJSONLZstLocator(path, lineNo),
			Subagent:  session.Subagent,
			Cwd:       session.Cwd,
			Model:     modelName,
			Usage:     usage,
		}
		if forIndex && record.Text == "" && record.Reasoning == "" && len(record.Tools) == 0 {
			continue
		}
		for _, nc := range newCalls {
			lastCall[nc.id] = toolRef{rec: record, idx: nc.idx}
		}
		var rawCopy map[string]any
		if includeRaw {
			rawCopy = rec
		}
		pending = append(pending, pendingItem{rec: record, raw: rawCopy})
	}

	out := make([]MessageWithRaw, 0, len(pending))
	for _, item := range pending {
		out = append(out, MessageWithRaw{
			Record: *item.rec,
			Raw:    item.raw,
		})
	}
	return out
}

// DSHProvider reads dsh (DeepSeek CLI) zstd-compressed JSONL sessions under ~/.dsh.
type DSHProvider struct {
	root string
}

// NewDSHProvider constructs a dsh provider rooted at root (or the default dsh
// storage directory when root is empty).
func NewDSHProvider(root string, opts ...Options) *DSHProvider {
	if root == "" {
		var o Options
		if len(opts) > 0 {
			o = opts[0]
		}
		root = DefaultProviderPaths(o)["dsh"]
	}
	return &DSHProvider{root: root}
}

func (p *DSHProvider) Name() string         { return "dsh" }
func (p *DSHProvider) Kind() string         { return "jsonl_zst" }
func (p *DSHProvider) SupportsAppend() bool { return false }
func (p *DSHProvider) HasStorage() bool     { return pathExists(p.root) }

func (p *DSHProvider) SourceFingerprint(path string) (int64, int64, error) {
	return DefaultSourceFingerprint(path)
}

func (p *DSHProvider) Discover() ([]model.SessionMeta, error) {
	sessionsRoot := filepath.Join(p.root, "sessions")
	if !isDir(sessionsRoot) {
		return nil, nil
	}
	projEntries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		return nil, err
	}
	sort.Slice(projEntries, func(i, j int) bool { return projEntries[i].Name() < projEntries[j].Name() })

	candidates := []string{
		"session.v4.jsonl.zstd",
		"session.v3.jsonl.zstd",
		"session.jsonl.zstd",
	}

	var out []model.SessionMeta
	for _, proj := range projEntries {
		if !proj.IsDir() {
			continue
		}
		projPath := filepath.Join(sessionsRoot, proj.Name())
		sessEntries, err := os.ReadDir(projPath)
		if err != nil {
			continue
		}
		sort.Slice(sessEntries, func(i, j int) bool { return sessEntries[i].Name() < sessEntries[j].Name() })
		for _, sess := range sessEntries {
			if !sess.IsDir() {
				continue
			}
			sessPath := filepath.Join(projPath, sess.Name())
			var source string
			for _, name := range candidates {
				cand := filepath.Join(sessPath, name)
				if isFile(cand) {
					source = cand
					break
				}
			}
			if source == "" {
				continue
			}
			out = append(out, model.SessionMeta{
				Agent:     p.Name(),
				SessionID: sess.Name(),
				FilePath:  source,
				Subagent:  !strings.HasPrefix(sess.Name(), "session-"),
				Sources:   []string{source},
			})
		}
	}
	return out, nil
}

func (p *DSHProvider) ScanSource(
	path string,
	session *model.SessionMeta,
	_ map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	if session == nil {
		session = &model.SessionMeta{Agent: p.Name()}
	}
	lines, err := decompressDshLines(path)
	if err != nil {
		return nil, err
	}
	items := parseDshLines(lines, p.Name(), path, session, true, false)
	for _, it := range items {
		if err := emit(it.Record); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"lines":    len(lines),
		"messages": len(items),
	}, nil
}

func (p *DSHProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]MessageWithRaw, error) {
	sources := session.Sources
	if len(sources) == 0 && session.FilePath != "" {
		sources = []string{session.FilePath}
	}
	var out []MessageWithRaw
	for _, source := range sources {
		lines, err := decompressDshLines(source)
		if err != nil {
			return nil, err
		}
		local := session
		items := parseDshLines(lines, p.Name(), source, &local, false, includeRaw)
		out = append(out, items...)
	}
	return out, nil
}

func (p *DSHProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	lines, err := decompressDshLines(loc.Path)
	if err != nil {
		return nil, err
	}
	if loc.Line < 1 || loc.Line > len(lines) {
		return nil, fmt.Errorf("%w: line %d not found in %s", ErrNotFound, loc.Line, loc.Path)
	}
	raw := lines[loc.Line-1]
	if loc.Line == 1 {
		raw = StripUTF8BOM(raw)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	return obj, nil
}
