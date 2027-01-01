package exporter

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/windviki/sessiondex/internal/model"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }
func boolPtr(v bool) *bool    { return &v }
func floatPtr(v float64) *float64 {
	return &v
}

// buildClaudeLikeFixture mirrors the 7-record Claude fixture from tests/test_exporter.py
// (including 2 empty tool_result carriers, a Grep with >1500 char output, and a subagent message).
func buildClaudeLikeFixture() (model.SessionMeta, []model.MessageRecord, map[string]int64) {
	baseTS := int64(1_767_139_200_000)
	longOut := "OUTNEAR3c1d " + strings.Repeat("padding_line_data ", 110) + " OUTFAR9d31"
	sid := "sess-claude-001"
	meta := model.SessionMeta{
		Agent:     "claude",
		SessionID: sid,
		Title:     "Claude Test Session",
		Cwd:       "/home/coder/project",
		FirstTS:   baseTS,
		LastTS:    baseTS + 6000,
	}
	msgs := []model.MessageRecord{
		{
			Agent: "claude", SessionID: sid, TSMs: baseTS, Role: "user",
			Text:    "Please check boot status",
			Locator: model.NewJSONLLocator("/tmp/c.jsonl", 1),
		},
		{
			Agent: "claude", SessionID: sid, TSMs: baseTS + 1000, Role: "assistant",
			Model:     "claude-opus-4-6",
			Text:      "Running bash check now.",
			Reasoning: "Need to verify boot log",
			Tools: []model.ToolCall{{
				Name:          "Bash",
				InputSummary:  "echo boot ok",
				ResultPreview: "boot ok",
				Input:         map[string]any{"command": "echo boot ok"},
				Output:        "boot ok",
				CallID:        "call_1",
			}},
			Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 500, CacheRead: 1500, Output: 120, CostUSD: floatPtr(0.0123)}),
			Locator: model.NewJSONLLocator("/tmp/c.jsonl", 2),
		},
		{
			// Empty user tool_result carrier (index 2)
			Agent: "claude", SessionID: sid, TSMs: baseTS + 2000, Role: "user",
			Text:        "",
			ToolResults: []map[string]any{{"tool_use_id": "call_1", "content": "boot ok"}},
			Locator:     model.NewJSONLLocator("/tmp/c.jsonl", 3),
		},
		{
			// User message with TAILMARKER7f3a (index 3)
			Agent: "claude", SessionID: sid, TSMs: baseTS + 3000, Role: "user",
			Text:    "Search for TAILMARKER7f3a in codebase",
			Locator: model.NewJSONLLocator("/tmp/c.jsonl", 4),
		},
		{
			// Assistant with Grep tool & long >1500 char output (index 4)
			Agent: "claude", SessionID: sid, TSMs: baseTS + 4000, Role: "assistant",
			Model:     "claude-opus-4-6",
			Text:      "Searching with Grep.",
			Reasoning: "Use Grep for MARKER",
			Tools: []model.ToolCall{{
				Name:          "Grep",
				InputSummary:  "MARKER",
				ResultPreview: "OUTNEAR3c1d ...",
				Input:         map[string]any{"pattern": "MARKER"},
				Output:        longOut,
				CallID:        "call_2",
			}},
			Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 25000, CacheRead: 1000, Output: 200}),
			Locator: model.NewJSONLLocator("/tmp/c.jsonl", 5),
		},
		{
			// Empty user tool_result carrier (index 5)
			Agent: "claude", SessionID: sid, TSMs: baseTS + 5000, Role: "user",
			Text:        "",
			ToolResults: []map[string]any{{"tool_use_id": "call_2", "content": longOut}},
			Locator:     model.NewJSONLLocator("/tmp/c.jsonl", 6),
		},
		{
			// Subagent message (index 6)
			Agent: "claude", SessionID: sid, TSMs: baseTS + 6000, Role: "assistant",
			Model:      "claude-sonnet-4-6",
			Text:       "Subagent summary done.",
			Subagent:   true,
			SubagentID: "agent-sub-1",
			Locator:    model.NewJSONLLocator("/tmp/sub.jsonl", 1),
		},
	}
	msgIDs := make(map[string]int64, len(msgs))
	for i, m := range msgs {
		msgIDs[m.MessageKey()] = int64(100 + i)
	}
	return meta, msgs, msgIDs
}

func TestParsePartsPresetsAndModifiers(t *testing.T) {
	cases := []struct {
		spec string
		want []string
	}{
		{"", []string{"text", "tools"}},
		{"dialogue", []string{"text"}},
		{"chat", []string{"text"}},
		{"standard", []string{"text", "thinking", "tools", "tool_previews"}},
		{"full", []string{"text", "thinking", "tools", "tool_inputs", "tool_outputs"}},
		{"tools_only", []string{"tools", "tool_inputs", "tool_outputs"}},
		{"standard,-thinking", []string{"text", "tools", "tool_previews"}},
		{"standard,+tool_outputs", []string{"text", "thinking", "tools", "tool_outputs"}},
		{"text,tool_outputs", []string{"text", "tools", "tool_outputs"}},
		{"-tools", []string{"text"}},
		{"all", []string{"text", "thinking", "tools", "tool_inputs", "tool_outputs", "raw"}},
	}
	for _, tc := range cases {
		got, err := ParseParts(tc.spec)
		if err != nil {
			t.Fatalf("ParseParts(%q) unexpected error: %v", tc.spec, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("ParseParts(%q) = %v, want %v", tc.spec, got, tc.want)
		}
	}

	if _, err := ParseParts("nonexistent_part"); !errors.Is(err, ErrInvalidPart) {
		t.Fatalf("expected ErrInvalidPart, got %v", err)
	}
	if _, err := ParseParts("dialogue,-text"); !errors.Is(err, ErrEmptyParts) {
		t.Fatalf("expected ErrEmptyParts, got %v", err)
	}
}

func TestResolveFormatAndExtensionInference(t *testing.T) {
	cases := []struct {
		fmt  string
		path string
		want Format
	}{
		{"auto", "", FormatMarkdown},
		{"auto", "out.txt", FormatText},
		{"auto", "out.jsonl", FormatJSONL},
		{"auto", "out.json", FormatJSON},
		{"auto", "out.html", FormatHTML},
		{"auto", "out.md", FormatMarkdown},
		{"toc", "", FormatOutline},
		{"ndjson", "", FormatJSONL},
	}
	for _, tc := range cases {
		got, err := ResolveFormat(tc.fmt, tc.path)
		if err != nil {
			t.Fatalf("ResolveFormat(%q, %q) error: %v", tc.fmt, tc.path, err)
		}
		if got != tc.want {
			t.Fatalf("ResolveFormat(%q, %q) = %q, want %q", tc.fmt, tc.path, got, tc.want)
		}
	}
	if _, err := ResolveFormat("docx", ""); !errors.Is(err, ErrInvalidFormat) {
		t.Fatalf("expected ErrInvalidFormat, got %v", err)
	}

	// Preset shorthand as format (e.g. format="dialogue" with output="x.txt")
	f, parts, err := ResolveFormatAndParts("dialogue", "", nil, "x.txt")
	if err != nil || f != FormatText || !reflect.DeepEqual(parts, []string{"text"}) {
		t.Fatalf("ResolveFormatAndParts(dialogue, x.txt) = (%q, %v, %v)", f, parts, err)
	}
}

func TestStripSystemReminders(t *testing.T) {
	raw := "<system-reminder>Secret hook text</system-reminder>\n" +
		"Actual user question here.\n" +
		"<SYSTEM_MESSAGE>[agentbus] ping</SYSTEM_MESSAGE>\n" +
		"<ADDITIONAL_METADATA>time: 123</ADDITIONAL_METADATA>\n" +
		"<hook_result name=\"pre\">hook output</hook_result>\n" +
		"<bash-stdout>ignored</bash-stdout>"
	if got := StripSystemReminders(raw); got != "Actual user question here." {
		t.Fatalf("StripSystemReminders=%q", got)
	}

	injected := []string{
		"SessionStart hook additional context:\n#1\n[agentbus] hello",
		"The following skills are available for use with the Skill tool:\n\n- a: b\n",
		"# Environment\nYou have been invoked in the following environment:\n- linux",
		"[Terminal 1234-abcd notification: exited]",
		"Today's date is 2027-01-01.",
	}
	for _, s := range injected {
		if got := StripSystemReminders(s); got != "" {
			t.Fatalf("expected empty string for %q, got %q", s, got)
		}
	}
}

func TestExtractDialogueSkipsEmptyCarriersAndStripsTools(t *testing.T) {
	meta, msgs, msgIDs := buildClaudeLikeFixture()
	data, err := Extract(meta, msgs, Options{
		Parts:      "dialogue",
		MessageIDs: msgIDs,
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !reflect.DeepEqual(data.Parts, []string{"text"}) {
		t.Fatalf("parts=%v, want [text]", data.Parts)
	}
	if data.Total != 7 || data.Returned != 5 {
		t.Fatalf("total=%d returned=%d, want 7/5", data.Total, data.Returned)
	}

	// Verify exact JSON key presence parity with Python
	rawJSON, err := RenderJSON(data)
	if err != nil {
		t.Fatalf("RenderJSON: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	items := parsed["messages"].([]any)
	for _, it := range items {
		m := it.(map[string]any)
		txt, ok := m["text"].(string)
		if !ok || strings.TrimSpace(txt) == "" {
			t.Fatalf("expected non-empty text in dialogue message: %+v", m)
		}
		for _, forbidden := range []string{"thinking", "tools", "raw"} {
			if _, exists := m[forbidden]; exists {
				t.Fatalf("dialogue message must not contain %q: %+v", forbidden, m)
			}
		}
	}
}

func TestExtractFullUntruncatedAndExplicitClip(t *testing.T) {
	meta, msgs, msgIDs := buildClaudeLikeFixture()

	// Even when global indexing cap is small, export preserves untruncated output.
	origCap := model.ToolOutputIndexCap
	model.ToolOutputIndexCap = 32
	t.Cleanup(func() { model.ToolOutputIndexCap = origCap })

	data, err := Extract(meta, msgs, Options{Parts: "full", MessageIDs: msgIDs})
	if err != nil {
		t.Fatalf("Extract(full): %v", err)
	}
	var grepTool *ProjectedTool
	for _, m := range data.Messages {
		if m.Tools == nil {
			continue
		}
		for i := range *m.Tools {
			if (*m.Tools)[i].Name == "Grep" {
				grepTool = &(*m.Tools)[i]
				break
			}
		}
	}
	if grepTool == nil {
		t.Fatalf("Grep tool missing")
	}
	if !strings.Contains(grepTool.Output, "OUTNEAR3c1d") || !strings.Contains(grepTool.Output, "OUTFAR9d31") || len(grepTool.Output) <= 1500 {
		t.Fatalf("expected full untruncated output, got len=%d", len(grepTool.Output))
	}

	// Explicit MaxToolOutput clips cleanly
	clipped, err := Extract(meta, msgs, Options{
		Parts:         "full",
		MaxToolOutput: 50,
		MessageIDs:    msgIDs,
	})
	if err != nil {
		t.Fatalf("Extract(clipped): %v", err)
	}
	var cTool *ProjectedTool
	for _, m := range clipped.Messages {
		if m.Tools == nil {
			continue
		}
		for i := range *m.Tools {
			if (*m.Tools)[i].Name == "Grep" {
				cTool = &(*m.Tools)[i]
				break
			}
		}
	}
	if cTool == nil || !cTool.OutputTruncated || !strings.Contains(cTool.Output, "truncated") {
		t.Fatalf("expected clipped Grep tool, got %+v", cTool)
	}
}

func TestSelectMessagesSlicingTailGrepContextAndFilters(t *testing.T) {
	meta, msgs, msgIDs := buildClaudeLikeFixture()

	// Tail=2 returns last 2 matching messages
	tailRes, err := Extract(meta, msgs, Options{Parts: "dialogue", Tail: intPtr(2), MessageIDs: msgIDs})
	if err != nil || tailRes.Returned != 2 || !tailRes.Messages[1].Subagent {
		t.Fatalf("tail=2 failed: %+v err=%v", tailRes, err)
	}

	// Subagent=false excludes subagent transcript
	mainOnly, err := Extract(meta, msgs, Options{Parts: "dialogue", Subagent: boolPtr(false), MessageIDs: msgIDs})
	if err != nil || mainOnly.Returned != 4 {
		t.Fatalf("subagent=false failed: returned=%d err=%v", mainOnly.Returned, err)
	}
	for _, m := range mainOnly.Messages {
		if m.Subagent {
			t.Fatalf("unexpected subagent message: %+v", m)
		}
	}

	// Start/End canonical 0-based slice
	sliced, err := Extract(meta, msgs, Options{Parts: "standard", Start: intPtr(0), End: intPtr(2), MessageIDs: msgIDs})
	if err != nil || len(sliced.Messages) != 2 || sliced.Messages[0].Index != 0 || sliced.Messages[1].Index != 1 {
		t.Fatalf("start/end slice failed: %+v err=%v", sliced, err)
	}

	// Grep + Context expands around matches
	grepped, err := Extract(meta, msgs, Options{Parts: "compact", Grep: "TAILMARKER7f3a", Context: 1, MessageIDs: msgIDs})
	if err != nil || grepped.Returned < 2 {
		t.Fatalf("grep+context failed: returned=%d err=%v", grepped.Returned, err)
	}
	foundMarker := false
	for _, m := range grepped.Messages {
		if m.Text != nil && strings.Contains(*m.Text, "TAILMARKER7f3a") {
			foundMarker = true
		}
	}
	if !foundMarker {
		t.Fatalf("grep marker missing in results")
	}

	// Invalid regex falls back to literal match cleanly
	lit, err := Extract(meta, msgs, Options{Parts: "dialogue", Grep: "[unclosed", MessageIDs: msgIDs})
	if err != nil || lit.Returned != 0 {
		t.Fatalf("invalid regex fallback failed: %+v err=%v", lit, err)
	}

	// Tool filter (case-insensitive)
	onlyGrep, err := Extract(meta, msgs, Options{Parts: "tools_only", Tools: []string{"grep"}, MessageIDs: msgIDs})
	if err != nil || onlyGrep.Returned != 1 || (*onlyGrep.Messages[0].Tools)[0].Name != "Grep" {
		t.Fatalf("tool filter failed: %+v err=%v", onlyGrep, err)
	}

	// AroundMessageID pointing to user message (index 3, id=103) + Role="assistant" still centers!
	around, err := Extract(meta, msgs, Options{
		Parts:           "compact",
		Role:            "assistant",
		AroundMessageID: int64Ptr(103),
		Context:         1,
		MessageIDs:      msgIDs,
	})
	if err != nil || around.Returned != 1 || around.Messages[0].Index != 4 {
		t.Fatalf("around+role failed: %+v err=%v", around, err)
	}

	// Unknown AroundMessageID returns ErrAroundMessageNotFound
	if _, err := Extract(meta, msgs, Options{AroundMessageID: int64Ptr(99999), MessageIDs: msgIDs}); !errors.Is(err, ErrAroundMessageNotFound) {
		t.Fatalf("expected ErrAroundMessageNotFound, got %v", err)
	}
}

func TestExportAllFormatsNoUsageAndFileOutput(t *testing.T) {
	baseTS := int64(1_767_200_000_000)
	sid := "agy-conv-001"
	meta := model.SessionMeta{
		Agent:     "antigravity",
		SessionID: sid,
		Title:     "Coverage Review <script>alert(1)</script>",
		Cwd:       "/home/coder/repo",
		FirstTS:   baseTS,
		LastTS:    baseTS + 2000,
	}
	msgs := []model.MessageRecord{
		{
			Agent: "antigravity", SessionID: sid, TSMs: baseTS, Role: "user",
			Text:    "Review coverage for <tag>",
			Locator: model.NewJSONLLocator("/tmp/agy.jsonl", 1),
		},
		{
			Agent: "antigravity", SessionID: sid, TSMs: baseTS + 1000, Role: "assistant",
			Model:     "gemini-3-pro",
			Text:      "",
			Reasoning: "Checking files",
			Tools: []model.ToolCall{
				{Name: "read_file", InputSummary: "a.go", Input: map[string]any{"path": "a.go"}, Output: "package a"},
				{Name: "run_command", InputSummary: "go test", Input: map[string]any{"cmd": "go test"}, Output: "AGYOUT7e2a\n```go\nfmt.Println()\n```"},
			},
			Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 1000, CacheRead: 4000, Output: 250, CostUSD: floatPtr(0.05)}),
			Locator: model.NewJSONLLocator("/tmp/agy.jsonl", 2),
		},
		{
			Agent: "antigravity", SessionID: sid, TSMs: baseTS + 2000, Role: "assistant",
			Model:   "gemini-3-pro",
			Text:    "All coverage checks passed.",
			Locator: model.NewJSONLLocator("/tmp/agy.jsonl", 3),
		},
	}

	uSum := model.NewUsageSummary(5000, 1000, 4000, 0, 250, 0, floatPtr(0.05), 0, 0)
	stats := &SessionStats{
		Usage:     &uSum,
		MainUsage: &uSum,
		Subagents: []SubagentStat{{ID: "sub-1", Kind: "subagent", MsgCount: 2, Usage: &uSum}},
	}

	// Markdown
	md, err := Export(meta, msgs, Options{Format: "md", Parts: "full", Stats: stats})
	if err != nil || md.Format != FormatMarkdown {
		t.Fatalf("markdown export failed: %v", err)
	}
	for _, needle := range []string{"agent: antigravity", "<details>", "AGYOUT7e2a", "````\n", "> **Usage**:", "| `sub-1` |"} {
		if !strings.Contains(md.Content, needle) {
			t.Fatalf("markdown missing %q:\n%s", needle, md.Content)
		}
	}

	// --no-usage omits usage telemetry in Markdown & Outline while preserving subagent roster
	mdNoUsage, err := Export(meta, msgs, Options{Format: "md", Parts: "full", Stats: stats, IncludeUsage: boolPtr(false)})
	if err != nil {
		t.Fatalf("markdown --no-usage failed: %v", err)
	}
	if strings.Contains(mdNoUsage.Content, "> **Usage**:") || strings.Contains(mdNoUsage.Content, "input_tokens:") {
		t.Fatalf("--no-usage leaked usage telemetry:\n%s", mdNoUsage.Content)
	}

	// Plain text
	txt, err := Export(meta, msgs, Options{Format: "txt", Parts: "full", Stats: stats})
	if err != nil || txt.Format != FormatText {
		t.Fatalf("text export failed: %v", err)
	}
	if !strings.Contains(txt.Content, "[#0] USER") || !strings.Contains(txt.Content, "[tool: run_command]") || !strings.Contains(txt.Content, "AGYOUT7e2a") {
		t.Fatalf("unexpected text output:\n%s", txt.Content)
	}

	// JSON
	js, err := Export(meta, msgs, Options{Format: "json", Parts: "dialogue"})
	if err != nil {
		t.Fatalf("json export failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(js.Content), &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if parsed["agent"] != "antigravity" || int(parsed["returned"].(float64)) != 2 {
		t.Fatalf("unexpected json payload: %+v", parsed)
	}

	// JSONL
	jl, err := Export(meta, msgs, Options{Format: "jsonl", Parts: "compact"})
	if err != nil {
		t.Fatalf("jsonl export failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(jl.Content), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 jsonl lines, got %d", len(lines))
	}
	var row1 map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &row1); err != nil {
		t.Fatalf("unmarshal jsonl row 1: %v", err)
	}
	tools1 := row1["tools"].([]any)
	if tools1[0].(map[string]any)["name"] != "read_file" {
		t.Fatalf("unexpected row1 tools: %+v", tools1)
	}

	// HTML (self-contained + strictly escaped!)
	ht, err := Export(meta, msgs, Options{Format: "html", Parts: "full", Stats: stats})
	if err != nil {
		t.Fatalf("html export failed: %v", err)
	}
	if !strings.Contains(ht.Content, "<!DOCTYPE html>") || !strings.Contains(ht.Content, `id="msg-0"`) || !strings.Contains(ht.Content, "AGYOUT7e2a") {
		t.Fatalf("html output missing expected markers")
	}
	if strings.Contains(ht.Content, "<script>alert(1)</script>") {
		t.Fatalf("HTML failed to escape <script> tag!")
	}
	if !strings.Contains(ht.Content, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("HTML missing escaped title")
	}

	// Outline (with and without usage)
	ol, err := Export(meta, msgs, Options{Format: "outline", Stats: stats})
	if err != nil || ol.Format != FormatOutline {
		t.Fatalf("outline export failed: %v", err)
	}
	if !strings.Contains(ol.Content, "Turn 1 [#0..#2]") || !strings.Contains(ol.Content, "`read_file`×1") {
		t.Fatalf("unexpected outline:\n%s", ol.Content)
	}
	olNoU, err := Export(meta, msgs, Options{Format: "outline", Stats: stats, IncludeUsage: boolPtr(false)})
	if err != nil || olNoU.Outline.Usage != nil || len(olNoU.Outline.Subagents) != 1 {
		t.Fatalf("outline --no-usage should omit usage but keep structural subagents: %+v", olNoU.Outline)
	}

	// Write to disk with auto extension inference
	outFile := filepath.Join(t.TempDir(), "nested", "session.txt")
	written, err := Export(meta, msgs, Options{
		Format:     "auto",
		Parts:      "dialogue",
		OutputPath: outFile,
	})
	if err != nil {
		t.Fatalf("Export to file: %v", err)
	}
	if written.Format != FormatText {
		t.Fatalf("inferred format=%q, want text", written.Format)
	}
	rawDisk, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read written file: %v", err)
	}
	if string(rawDisk) != written.Content || written.Bytes != len(rawDisk) {
		t.Fatalf("file content/bytes mismatch: written.Bytes=%d disk=%d", written.Bytes, len(rawDisk))
	}
}

func TestMarkdownFenceEscapesInnerBackticks(t *testing.T) {
	fenced := MarkdownFence("```python\nprint('hi')\n```", "md")
	if !strings.HasPrefix(fenced, "````md\n") || !strings.HasSuffix(fenced, "\n````") {
		t.Fatalf("unexpected fence:\n%s", fenced)
	}
}

func TestTruncateInlineBoundariesFencesAndUTF8(t *testing.T) {
	// 1. Markdown clean boundary cut ignores quoted headers inside fenced code blocks
	md := "# Title\n\n" +
		"## [#0] User\n\n" +
		"```md\n## [#55] Assistant\nquoted fake header\n```\n\n" +
		"## [#1] Assistant\n\n" + strings.Repeat("中文内容", 120) + "\n\n" +
		"## [#2] User\n\n" + strings.Repeat("tail ", 200) + "\n"

	head, info := TruncateInline(md, FormatMarkdown, 1200)
	if info == nil {
		t.Fatalf("expected truncation info")
	}
	if !info.Boundary {
		t.Fatalf("expected clean boundary cut, got %+v", info)
	}
	if info.NextStart == nil || *info.NextStart != 1 {
		got := -1
		if info.NextStart != nil {
			got = *info.NextStart
		}
		t.Fatalf("expected NextStart=1 (ignoring fake #55 in code fence), got %d", got)
	}
	if !utf8.ValidString(head) {
		t.Fatalf("head is invalid UTF-8")
	}

	// 2. Single oversized message sets OversizedIndex and advances NextStart
	big := "## [#0] User\n\n" + strings.Repeat("很长的消息", 500) + "\n\n## [#1] Assistant\n\nshort\n"
	headBig, infoBig := TruncateInline(big, FormatMarkdown, 1000)
	if infoBig == nil || infoBig.Boundary {
		t.Fatalf("expected hard cut for oversized single message: %+v", infoBig)
	}
	if infoBig.OversizedIndex == nil || *infoBig.OversizedIndex != 0 {
		t.Fatalf("expected OversizedIndex=0, got %+v", infoBig.OversizedIndex)
	}
	if infoBig.NextStart == nil || *infoBig.NextStart != 1 {
		t.Fatalf("expected NextStart=1, got %+v", infoBig.NextStart)
	}
	if !utf8.ValidString(headBig) {
		t.Fatalf("headBig is invalid UTF-8")
	}

	// 3. JSONL clean line boundary cut with NextStart parsed from next line
	jl := "{\"index\":0,\"text\":\"" + strings.Repeat("a", 400) + "\"}\n" +
		"{\"index\":1,\"text\":\"" + strings.Repeat("b", 400) + "\"}\n" +
		"{\"index\":2,\"text\":\"" + strings.Repeat("c", 400) + "\"}\n"
	headJL, infoJL := TruncateInline(jl, FormatJSONL, 1200)
	if infoJL == nil || !infoJL.Boundary || infoJL.NextStart == nil || *infoJL.NextStart != 1 {
		t.Fatalf("unexpected JSONL truncation: %+v head=%q", infoJL, headJL)
	}

	// 4. Export(..., MaxInlineChars) populates Result.Truncation
	meta, msgs, msgIDs := buildClaudeLikeFixture()
	res, err := Export(meta, msgs, Options{
		Format:         "markdown",
		Parts:          "full",
		MessageIDs:     msgIDs,
		MaxInlineChars: 1200,
	})
	if err != nil {
		t.Fatalf("Export with MaxInlineChars: %v", err)
	}
	if res.Truncation == nil || res.Truncation.Cap != 1200 {
		t.Fatalf("expected Truncation with Cap=1200, got %+v", res.Truncation)
	}
}
