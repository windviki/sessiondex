package exporter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/windviki/sessiondex/internal/model"
)

func TestStripSystemRemindersAllPatternsAndPrefixes(t *testing.T) {
	// All 15 tag & boilerplate patterns must be stripped while preserving real prompt text.
	tagInputs := []string{
		"<system-reminder>a</system-reminder>\nkeep",
		"<SYSTEM_MESSAGE>b</SYSTEM_MESSAGE>\nkeep",
		"<ADDITIONAL_METADATA>c</ADDITIONAL_METADATA>\nkeep",
		`<hook_result name="UserPromptSubmit">d</hook_result> keep`,
		"<task-notification>e</task-notification>\nkeep",
		"<local-command-caveat>f</local-command-caveat>\nkeep",
		"<command-name>/help</command-name>\nkeep",
		"<command-message>g</command-message>\nkeep",
		"<command-args>h</command-args>\nkeep",
		"<local-command-stdout>i</local-command-stdout>\nkeep",
		"<bash-input>j</bash-input>\nkeep",
		"<bash-stdout>k</bash-stdout>\nkeep",
		"<bash-stderr>l</bash-stderr>\nkeep",
		"The following is a <SYSTEM_MESSAGE> not actually sent by the user. Note.\nkeep",
		"keep\n\nThe following skills are available for use with the Skill tool:\n- skill1: desc\n- skill2: desc\n",
	}
	for _, in := range tagInputs {
		if got := StripSystemReminders(in); got != "keep" {
			t.Errorf("StripSystemReminders(%q) = %q, want %q", in, got, "keep")
		}
	}

	// All 13 standalone injected user prefixes + 3 hook/terminal/rank patterns strip to "".
	standalone := []string{
		"# Environment\nYou have been invoked in the following environment:\nlinux",
		"# Environment update\nPATH=/usr/bin",
		"You are powered by the model named claude",
		"Available agent types for the Agent tool:\n- explore",
		"The following skills are available for use with the Skill tool:\n- a: b",
		"Codebase and user instructions are shown below.\n...",
		"As you answer the user's questions, you can use the following context:\n...",
		"Today's date is 2027-01-01.",
		"The user hasn't heard from you in a while.",
		"The TodoWrite tool hasn't been used recently.",
		"Skill tool loaded instructions for this request.",
		"Current runtime context. This snapshot supersedes earlier state.",
		"Time sampled while preparing turn 3",
		"SessionStart hook additional context:\nhello",
		"[Terminal deadbeef-1234 notification: done]",
		"[rank0]: torch init",
		"[op:compile]: ready",
		"[transformers]: loaded",
	}
	for _, s := range standalone {
		if got := StripSystemReminders("  \n" + s); got != "" {
			t.Errorf("StripSystemReminders standalone(%q) = %q, want empty", s, got)
		}
	}
	if StripSystemReminders("") != "" {
		t.Fatal("empty input should return empty")
	}
}

func TestRenderAllEdgeCasesRawUsageMissesOutlineAndFileWrite(t *testing.T) {
	baseTS := int64(1_767_200_000_000)
	meta := model.SessionMeta{
		Agent:           "claude",
		SessionID:       "edge-sess-1",
		Title:           "", // fallback to session_id in headings
		Cwd:             "",
		ParentSessionID: "parent-0",
		Storage:         "archive",
		ArchiveMount:    "m1",
		ArchiveRelpath:  "claude/edge.sdx",
	}
	msgs := []model.MessageRecord{
		// Leading assistant message (no preceding user prompt in outline) + error tool + string input + large cache miss
		{
			Agent: "claude", SessionID: "edge-sess-1", TSMs: baseTS, Role: "assistant",
			Model: "claude-opus-4", Text: "bootstrapped", Reasoning: "deep thought",
			Subagent: true, SubagentID: "worker-1",
			Tools: []model.ToolCall{{
				Name:          "Bash",
				InputSummary:  "false",
				Input:         "raw string cmd",
				Output:        "exit 1",
				ResultPreview: "exit 1",
				IsError:       true,
				CallID:        "c1",
			}},
			Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 25000, CacheRead: 500, CacheWrite: 1500, Output: 12000, CostUSD: floatPtr(0.25)}),
			Locator: model.NewJSONLLocator("/tmp/e.jsonl", 1),
		},
		// User prompt with reminders
		{
			Agent: "claude", SessionID: "edge-sess-1", TSMs: baseTS + 1000, Role: "user",
			Text:    "<system-reminder>skip</system-reminder>\n" + strings.Repeat("长文本测试", 50),
			Locator: model.NewJSONLLocator("/tmp/e.jsonl", 2),
		},
		// Empty user carrier (extends turn EndIndex)
		{
			Agent: "claude", SessionID: "edge-sess-1", TSMs: baseTS + 2000, Role: "user",
			Text:    "",
			Locator: model.NewJSONLLocator("/tmp/e.jsonl", 3),
		},
		// Assistant with >1M tokens to exercise fmtTok M/k branches
		{
			Agent: "claude", SessionID: "edge-sess-1", TSMs: baseTS + 3000, Role: "assistant",
			Model: "claude-opus-4", Text: "done",
			Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 1_200_000, CacheRead: 15_000, Output: 1500}),
			Locator: model.NewJSONLLocator("/tmp/e.jsonl", 4),
		},
	}

	uBig := model.NewUsageSummary(1_242_000, 1_226_500, 15_500, 1500, 13_500, 0, floatPtr(1.5), 2, 1_225_000)
	stats := &SessionStats{
		Usage:              &uBig,
		MainUsage:          &uBig,
		CacheMissThreshold: 20000,
		CacheMissEvents: []CacheMissEvent{
			{MsgID: 1, Reason: "cold_start", FreshInputTokens: 25000, InputTokens: 25500, CacheHitRate: 0.0196},
		},
		Subagents: []SubagentStat{
			{ID: "worker-1", Kind: "inline", MsgCount: 1, Usage: &uBig},
		},
	}

	// 1. Preset "all" includes "raw" (and empty map marshals as "raw": {})
	resJSON, err := Export(meta, msgs, Options{
		Format:         "json",
		Parts:          "all",
		Stats:          stats,
		StripReminders: true,
		RawRecords:     []map[string]any{{"orig": true}, nil},
	})
	if err != nil {
		t.Fatalf("Export json all: %v", err)
	}
	if !strings.Contains(resJSON.Content, `"raw": {}`) || !strings.Contains(resJSON.Content, `"orig": true`) {
		t.Fatalf("expected raw presence for both populated and nil RawRecords:\n%s", resJSON.Content)
	}

	// 2. Markdown, Text, HTML with all parts + large cache miss + error tool + string input + parent_session_id
	for _, fmtName := range []string{"markdown", "text", "html"} {
		r, err := Export(meta, msgs, Options{
			Format: fmtName, Parts: "all", Stats: stats, StripReminders: true,
		})
		if err != nil {
			t.Fatalf("Export(%s): %v", fmtName, err)
		}
		if !strings.Contains(r.Content, "LARGE CACHE MISS") || !strings.Contains(r.Content, "raw string cmd") {
			t.Fatalf("Export(%s) missing LARGE CACHE MISS or raw string cmd:\n%s", fmtName, r.Content)
		}
	}

	// 3. Outline with leading assistant message, cache miss events, subagents, >1M tokens
	ol, err := Export(meta, msgs, Options{Format: "outline", Stats: stats, PreviewChars: 20})
	if err != nil {
		t.Fatalf("Export outline: %v", err)
	}
	if !strings.Contains(ol.Content, "(no preceding user prompt)") || !strings.Contains(ol.Content, "Large cache misses") || !strings.Contains(ol.Content, "1.24M") {
		t.Fatalf("unexpected outline:\n%s", ol.Content)
	}

	// 4. Negative Start/End + TSFrom/TSTo + Offset/Limit + SkipEmpty=false + AroundMessageKey
	negSlice, err := Extract(meta, msgs, Options{
		Parts: "dialogue", Start: intPtr(-2), End: intPtr(4), SkipEmpty: boolPtr(false),
	})
	if err != nil || negSlice.Returned != 2 {
		t.Fatalf("negative start/end + SkipEmpty=false = (%+v, %v)", negSlice, err)
	}
	tsSlice, err := Extract(meta, msgs, Options{
		Parts: "compact", TSFrom: int64Ptr(baseTS + 1000), TSTo: int64Ptr(baseTS + 2500), Offset: 0, Limit: intPtr(1),
	})
	if err != nil || tsSlice.Returned != 1 {
		t.Fatalf("ts + offset/limit = (%+v, %v)", tsSlice, err)
	}
	// AroundMessageKey matching message 0
	akRes, err := Extract(meta, msgs, Options{
		Parts: "compact", AroundMessageKey: msgs[0].MessageKey(), Context: 0,
	})
	if err != nil || akRes.Returned != 1 || akRes.Messages[0].Index != 0 {
		t.Fatalf("AroundMessageKey = (%+v, %v)", akRes, err)
	}
	// Non-matching AroundMessageKey still honors Limit
	akMiss, err := Extract(meta, msgs, Options{
		Parts: "compact", AroundMessageKey: "does-not-exist", Limit: intPtr(1),
	})
	if err != nil || akMiss.Returned != 1 {
		t.Fatalf("non-matching AroundMessageKey should honor Limit: (%+v, %v)", akMiss, err)
	}

	// 5. WriteToFile with ~ expansion via SESSIONDEX_FAKE_HOME + empty path error
	fakeHome := t.TempDir()
	t.Setenv("SESSIONDEX_FAKE_HOME", fakeHome)
	manifest, err := WriteToFile("~/exports/out.md", "hello\nworld\n", 2)
	if err != nil || manifest.Bytes != 12 || manifest.Lines != 2 || manifest.Messages != 2 {
		t.Fatalf("WriteToFile(~) = (%+v, %v)", manifest, err)
	}
	if _, err := os.Stat(filepath.Join(fakeHome, "exports", "out.md")); err != nil {
		t.Fatalf("expected file in fake home: %v", err)
	}
	if _, err := WriteToFile("   ", "x", 1); err == nil {
		t.Fatal("empty WriteToFile path should error")
	}

	// 6. RenderJSONL empty messages returns ""
	emptyJL, err := RenderJSONL(&ExtractedSession{Agent: "claude", SessionID: "s"})
	if err != nil || emptyJL != "" {
		t.Fatalf("empty RenderJSONL = (%q, %v)", emptyJL, err)
	}
	// NormalizeFormat alias
	if nf, err := NormalizeFormat("htm", ""); err != nil || nf != FormatHTML {
		t.Fatalf("NormalizeFormat(htm) = (%q, %v)", nf, err)
	}
	_ = json.Valid
}

func TestTruncateInlineTextOutlineTildeFenceOversizedJSONLAndHardCut(t *testing.T) {
	// 1. Text format clean boundary cut
	txt := "# Header\n\n[#0] USER (2026-10-20)\n" + strings.Repeat("a", 250) +
		"\n\n[#1] ASSISTANT (2026-10-20)\n" + strings.Repeat("b", 500) +
		"\n\n[#2] USER (2026-10-20)\n" + strings.Repeat("c", 500) + "\n"
	_, infoTxt := TruncateInline(txt, FormatText, 1100)
	if infoTxt == nil || !infoTxt.Boundary || infoTxt.NextStart == nil || *infoTxt.NextStart != 1 {
		t.Fatalf("text TruncateInline = %+v", infoTxt)
	}

	// 2. Outline format clean turn boundary cut
	ol := "# Outline\n\n## Turns\n\n### Turn 1 [#0..#1] 2026\n" + strings.Repeat("x", 250) +
		"\n\n### Turn 2 [#2..#4] 2026\n" + strings.Repeat("y", 500) +
		"\n\n### Turn 3 [#5] 2026\n" + strings.Repeat("z", 500) + "\n"
	_, infoOL := TruncateInline(ol, FormatOutline, 1100)
	if infoOL == nil || !infoOL.Boundary || infoOL.NextStart == nil || *infoOL.NextStart != 2 {
		t.Fatalf("outline TruncateInline = %+v", infoOL)
	}

	// 3. Markdown tilde fence (~~~) ignores fake header inside fence
	mdTilde := "## [#0] User\n\n~~~\n## [#99] Assistant\n~~~\n\n## [#1] Assistant\n\n" + strings.Repeat("w", 1200) + "\n"
	_, infoTilde := TruncateInline(mdTilde, FormatMarkdown, 1000)
	if infoTilde == nil || !infoTilde.Boundary || infoTilde.NextStart == nil || *infoTilde.NextStart != 1 {
		t.Fatalf("tilde fence TruncateInline = %+v", infoTilde)
	}

	// 4. Oversized first JSONL line sets OversizedIndex and NextStart from line 2
	bigJL := `{"index":0,"text":"` + strings.Repeat("汉", 1000) + "\"}\n" +
		`{"index":1,"text":"short"}` + "\n"
	headBigJL, infoBigJL := TruncateInline(bigJL, FormatJSONL, 900)
	if infoBigJL == nil || infoBigJL.Boundary || infoBigJL.OversizedIndex == nil || *infoBigJL.OversizedIndex != 0 || infoBigJL.NextStart == nil || *infoBigJL.NextStart != 1 {
		t.Fatalf("oversized JSONL TruncateInline = %+v", infoBigJL)
	}
	if !utf8.ValidString(headBigJL) {
		t.Fatal("oversized JSONL cut produced invalid UTF-8")
	}

	// 5. JSON format (no header/line boundary) performs UTF-8-safe hard cut
	bigJSON := `{"text":"` + strings.Repeat("中", 1000) + `"}`
	headJ, infoJ := TruncateInline(bigJSON, FormatJSON, 900)
	if infoJ == nil || infoJ.Boundary || !utf8.ValidString(headJ) {
		t.Fatalf("JSON hard cut = %+v", infoJ)
	}

	// 6. Content within maxChars returns nil info
	same, infoNil := TruncateInline("short", FormatMarkdown, 100)
	if infoNil != nil || same != "short" {
		t.Fatalf("no-truncation fast path failed: (%q, %+v)", same, infoNil)
	}
}
