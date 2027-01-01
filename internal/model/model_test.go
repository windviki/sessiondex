package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func floatPtr(v float64) *float64 { return &v }

func TestAgentsAndVersion(t *testing.T) {
	want := []string{"claude", "zcode", "kimi", "dsh", "qoder", "opencode", "antigravity", "copilot"}
	if !reflect.DeepEqual(Agents, want) {
		t.Fatalf("Agents = %#v, want %#v", Agents, want)
	}
	if Version == "" {
		t.Fatal("Version should not be empty")
	}
	if !IsValidAgent("claude") || !IsValidAgent("copilot") || IsValidAgent("unknown") {
		t.Fatal("IsValidAgent failed")
	}
}

func TestCapEnvHelpers(t *testing.T) {
	t.Setenv("SESSIONDEX_TEXT_CAP", "4096")
	t.Setenv("SESSIONDEX_REASONING_CAP", "bad-int")
	t.Setenv("SESSIONDEX_TOOL_INPUT_CAP", "128")
	t.Setenv("SESSIONDEX_TOOL_OUTPUT_CAP", "32768")
	t.Setenv("SESSIONDEX_CACHE_MISS_THRESHOLD", "15000")

	if got := EffectiveTextCap(); got != 4096 {
		t.Fatalf("EffectiveTextCap = %d, want 4096", got)
	}
	if got := EffectiveReasoningCap(); got != DefaultReasoningCap {
		t.Fatalf("EffectiveReasoningCap invalid env = %d, want %d", got, DefaultReasoningCap)
	}
	if got := EffectiveToolInputSummaryCap(); got != 128 {
		t.Fatalf("EffectiveToolInputSummaryCap = %d, want 128", got)
	}
	if got := EffectiveToolOutputIndexCap(); got != 32768 {
		t.Fatalf("EffectiveToolOutputIndexCap = %d, want 32768", got)
	}
	if got := EffectiveLargeCacheMissTokens(); got != 15000 {
		t.Fatalf("EffectiveLargeCacheMissTokens = %d, want 15000", got)
	}
}

func TestUsageStatsAndHelpers(t *testing.T) {
	// Anthropic-style disjoint counters
	u := MakeUsage(UsageInput{
		UncachedInput: 1000,
		CacheRead:     8000,
		CacheWrite:    1000,
		Output:        500,
		Reasoning:     120,
		CostUSD:       floatPtr(0.0123456),
	})
	if u == nil {
		t.Fatal("expected non-nil UsageStats")
	}
	if u.FreshInputTokens != 2000 || u.InputTokens != 10000 || u.TotalTokens() != 10500 {
		t.Fatalf("unexpected Anthropic usage: %+v", u)
	}
	if rate := u.CacheHitRate(); rate == nil || *rate != 0.8 {
		t.Fatalf("CacheHitRate = %v, want 0.8", rate)
	}

	// OpenAI-style total_input includes cache_read
	oai := NormalizeUsage(UsageInput{
		TotalInput:         10000,
		CacheRead:          3000,
		Output:             400,
		InputIncludesCache: true,
	})
	if oai == nil || oai.FreshInputTokens != 7000 || oai.InputTokens != 10000 {
		t.Fatalf("unexpected OpenAI usage: %+v", oai)
	}

	// Empty usage returns nil
	if empty := MakeUsage(UsageInput{}); empty != nil {
		t.Fatalf("expected nil for empty usage, got %+v", empty)
	}

	// MergeUsage does not mutate inputs
	merged := MergeUsage(u, oai)
	if merged.InputTokens != 20000 || merged.OutputTokens != 900 || merged.CacheReadTokens != 11000 {
		t.Fatalf("unexpected merged usage: %+v", merged)
	}
	if u.InputTokens != 10000 {
		t.Fatalf("MergeUsage mutated input: %+v", u)
	}

	// JSON shape matches Python to_dict()
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("marshal UsageStats: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal UsageStats map: %v", err)
	}
	if m["total_tokens"] != float64(10500) || m["cache_hit_rate"] != 0.8 || m["cost_usd"] != 0.012346 {
		t.Fatalf("unexpected UsageStats JSON: %s", string(raw))
	}

	// Large cache miss detection
	if !IsLargeCacheMiss(30000, 25000, 5000, 20000) {
		t.Fatal("expected large cache miss")
	}
	if IsLargeCacheMiss(50000, 20000, 30000, 20000) {
		t.Fatal("60% cache hit should not be flagged as large cache miss")
	}
	if IsLargeCacheMiss(30000, 25000, 5000, 0) {
		t.Fatal("threshold 0 should disable large cache miss")
	}
}

func TestMessageRecordAndSessionMetaJSONParity(t *testing.T) {
	rec := MessageRecord{
		Agent:     "claude",
		SessionID: "sess-1",
		TSMs:      1700000000000,
		Role:      "assistant",
		Text:      "hello",
		Tools: []ToolCall{
			{Name: "Bash", InputSummary: "ls -la", Output: "secret-unserialized", CallID: "call-1", IsError: true},
			{Name: "Read", InputSummary: "main.go", ResultPreview: "package main"},
		},
		Locator: NewJSONLLocator("/tmp/s.jsonl", 42),
		Model:   "claude-sonnet",
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal MessageRecord: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal MessageRecord: %v", err)
	}
	if _, hasSubID := obj["subagent_id"]; hasSubID {
		t.Fatalf("empty subagent_id should be omitted: %s", raw)
	}
	if _, hasUsage := obj["usage"]; hasUsage {
		t.Fatalf("nil usage should be omitted: %s", raw)
	}
	if res, ok := obj["tool_results"].([]any); !ok || len(res) != 0 {
		t.Fatalf("nil tool_results should marshal as []: %s", raw)
	}
	tools := obj["tools"].([]any)
	t0 := tools[0].(map[string]any)
	if _, hasOut := t0["output"]; hasOut {
		t.Fatalf("ToolCall.Output must not serialize in tools JSON: %s", raw)
	}
	if _, hasPrev := t0["result_preview"]; hasPrev {
		t.Fatalf("empty result_preview should be omitted: %s", raw)
	}
	t1 := tools[1].(map[string]any)
	if t1["result_preview"] != "package main" {
		t.Fatalf("non-empty result_preview missing: %s", raw)
	}
	if rec.MessageKey() != "/tmp/s.jsonl:42" {
		t.Fatalf("MessageKey = %q", rec.MessageKey())
	}

	// SessionMeta omits storage when "live" and emits sources as []
	live := SessionMeta{Agent: "claude", SessionID: "s1", Storage: "live"}
	liveBytes, err := json.Marshal(live)
	if err != nil {
		t.Fatalf("marshal live SessionMeta: %v", err)
	}
	if strings.Contains(string(liveBytes), `"storage"`) {
		t.Fatalf("live storage should be omitted in JSON: %s", liveBytes)
	}
	if !strings.Contains(string(liveBytes), `"sources":[]`) {
		t.Fatalf("nil sources should marshal as []: %s", liveBytes)
	}
	var decoded SessionMeta
	if err := json.Unmarshal(liveBytes, &decoded); err != nil {
		t.Fatalf("unmarshal SessionMeta: %v", err)
	}
	if decoded.Storage != "live" {
		t.Fatalf("decoded live SessionMeta.Storage = %q, want live", decoded.Storage)
	}

	archived := SessionMeta{
		Agent:          "claude",
		SessionID:      "s2",
		Storage:        "archive",
		ArchiveMount:   "nas-1",
		ArchiveRelpath: "claude/2026/s2.sdx",
		ArchivedAt:     1700000000000,
	}
	archBytes, err := json.Marshal(archived)
	if err != nil {
		t.Fatalf("marshal archived SessionMeta: %v", err)
	}
	if !strings.Contains(string(archBytes), `"storage":"archive"`) {
		t.Fatalf("archive storage must be present in JSON: %s", archBytes)
	}
}

func TestLocatorRoundTripAllKinds(t *testing.T) {
	cases := []struct {
		name     string
		loc      Locator
		wantKeys []string
	}{
		{"empty", Locator{}, nil},
		{"jsonl", NewJSONLLocator("/a/b.jsonl", 7), []string{"kind", "path", "line"}},
		{"jsonl_zst", NewJSONLZstLocator("/a/b.jsonl.zst", 3), []string{"kind", "path", "line"}},
		{"sqlite", NewSQLiteLocator("zcode", "/a/db.sqlite", "msg_99"), []string{"kind", "agent", "db", "message_id"}},
		{"copilot_chat_zero", NewCopilotChatLocator("/a/c.json", 10, 0, "user"), []string{"kind", "path", "line", "request_index", "role"}},
		{"copilot_events", NewCopilotEventsLocator("/a/e.jsonl", 5), []string{"kind", "path", "line"}},
		{"sdx_zeros", NewSDXLocator("m1", "claude/x.sdx", 0, "sid-1", 0, 0, 0), []string{"kind", "mount_id", "relpath", "session_idx", "session_id", "seq", "frame", "line_in_frame"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.loc)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var raw map[string]any
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatalf("unmarshal map: %v", err)
			}
			if len(raw) != len(tc.wantKeys) {
				t.Fatalf("key count = %d (%s), want %d (%v)", len(raw), data, len(tc.wantKeys), tc.wantKeys)
			}
			for _, k := range tc.wantKeys {
				if _, ok := raw[k]; !ok {
					t.Fatalf("missing key %q in %s", k, data)
				}
			}
			var got Locator
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("unmarshal Locator: %v", err)
			}
			if !reflect.DeepEqual(got, tc.loc) {
				t.Fatalf("roundtrip = %#v, want %#v", got, tc.loc)
			}
		})
	}
}

func TestArchiveErrorHierarchy(t *testing.T) {
	offline := NewArchiveOfflineError("usb-1", "ColdDrive", "/mnt/cold", "claude/a.sdx", "")
	wantOffline := "Archive mount 'ColdDrive' at /mnt/cold is offline or unavailable (claude/a.sdx). Attach/mount the archive volume and retry."
	if offline.Error() != wantOffline {
		t.Fatalf("offline.Error() = %q, want %q", offline.Error(), wantOffline)
	}
	wrapped := fmt.Errorf("open bundle: %w", offline)
	if !errors.Is(wrapped, ErrArchiveOffline) || !errors.Is(wrapped, ErrArchive) {
		t.Fatal("wrapped ArchiveOfflineError must match ErrArchiveOffline and ErrArchive")
	}
	var asOffline *ArchiveOfflineError
	if !errors.As(wrapped, &asOffline) || asOffline.MountID != "usb-1" {
		t.Fatal("errors.As ArchiveOfflineError failed")
	}
	var asBase *ArchiveError
	if !errors.As(wrapped, &asBase) {
		t.Fatal("errors.As ArchiveError failed on ArchiveOfflineError")
	}

	reloc := NewArchiveRelocatedError("claude", "abc123", "HomeNAS", 1735689600000, "nas-1", "")
	wantReloc := "Session claude/abc123 was losslessly moved off-host to 'HomeNAS' on 2025-01-01."
	if reloc.Error() != wantReloc {
		t.Fatalf("reloc.Error() = %q, want %q", reloc.Error(), wantReloc)
	}
	if !errors.Is(reloc, ErrArchiveRelocated) || !errors.Is(reloc, ErrArchive) {
		t.Fatal("ArchiveRelocatedError sentinel match failed")
	}

	for _, tc := range []struct {
		err      error
		sentinel error
	}{
		{NewArchiveCorruptError("bad header"), ErrArchiveCorrupt},
		{NewArchiveActiveSessionError("locked"), ErrArchiveActiveSession},
		{NewArchiveVerificationError("sha256 mismatch"), ErrArchiveVerification},
	} {
		if !errors.Is(tc.err, tc.sentinel) || !errors.Is(tc.err, ErrArchive) {
			t.Fatalf("%T failed sentinel matching", tc.err)
		}
		var base *ArchiveError
		if !errors.As(tc.err, &base) {
			t.Fatalf("%T failed errors.As(*ArchiveError)", tc.err)
		}
	}
}

func TestTruncateClipAndEstimateTokens(t *testing.T) {
	if got := Truncate("你好世界abc", 4); got != "你好世界" {
		t.Fatalf("Truncate CJK = %q, want 你好世界", got)
	}
	if got := Truncate("hello", 0); got != "hello" {
		t.Fatalf("Truncate(0) = %q, want hello", got)
	}
	clipped, did := Clip("abcdef", 3)
	if !did || clipped != "abc\n… [truncated 3 chars]" {
		t.Fatalf("Clip = (%q, %v)", clipped, did)
	}
	if EstimateTokens("") != 0 || EstimateTokens("启动速度") < 4 || EstimateTokens("hello world") < 2 {
		t.Fatalf("EstimateTokens sanity failed")
	}
}
