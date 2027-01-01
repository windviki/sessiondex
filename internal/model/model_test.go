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
	if got := Truncate("你好", 10); got != "你好" {
		t.Fatalf("Truncate short multi-byte = %q, want 你好", got)
	}
	if got := Truncate("hello", 0); got != "hello" {
		t.Fatalf("Truncate(0) = %q, want hello", got)
	}
	clipped, did := Clip("abcdef", 3)
	if !did || clipped != "abc\n… [truncated 3 chars]" {
		t.Fatalf("Clip = (%q, %v)", clipped, did)
	}
	if s, did := Clip("", 3); did || s != "" {
		t.Fatalf("Clip empty = (%q, %v)", s, did)
	}
	if s, did := Clip("abc", 3); did || s != "abc" {
		t.Fatalf("Clip exact = (%q, %v)", s, did)
	}
	if EstimateTokens("") != 0 || EstimateTokens("启动速度") < 4 || EstimateTokens("hello world") < 2 || EstimateTokens("a") != 1 {
		t.Fatalf("EstimateTokens sanity failed")
	}
	if RoundFloat(2.5, 0) != 2 || RoundFloat(3.5, 0) != 4 {
		t.Fatalf("RoundFloat banker's rounding failed")
	}
}

func TestModelFullCoverageHelpersMapsAndErrors(t *testing.T) {
	// EffectiveToolOutputPreviewCap + ReloadCapsFromEnv
	t.Setenv("SESSIONDEX_TOOL_OUTPUT_PREVIEW_CAP", "750")
	if got := EffectiveToolOutputPreviewCap(); got != 750 {
		t.Fatalf("EffectiveToolOutputPreviewCap = %d, want 750", got)
	}
	ReloadCapsFromEnv()
	if ToolOutputPreviewCap != 750 {
		t.Fatalf("ReloadCapsFromEnv ToolOutputPreviewCap = %d, want 750", ToolOutputPreviewCap)
	}
	t.Cleanup(func() {
		ToolOutputPreviewCap = DefaultToolOutputPreviewCap
	})

	// UsageStats.Clone, ToMap, Add(nil), MergeUsage(nil, nil), NewUsageSummary
	var nilUsage *UsageStats
	if nilUsage.Clone() != nil {
		t.Fatal("nil Clone should be nil")
	}
	nilUsage.Add(&UsageStats{InputTokens: 1}) // must not panic
	if MergeUsage(nil, nil) != nil {
		t.Fatal("MergeUsage(nil, nil) should be nil")
	}
	if MergeUsage(&UsageStats{}, &UsageStats{}) != nil {
		t.Fatal("MergeUsage empty should be nil")
	}

	u := MakeUsage(UsageInput{
		TotalInput:         500,
		CacheRead:          1000,
		CacheWrite:         200,
		Output:             100,
		Reasoning:          30,
		CostUSD:            floatPtr(0.05),
		InputIncludesCache: true,
	})
	if u == nil || u.InputTokens != 1200 || u.FreshInputTokens != 200 {
		t.Fatalf("OpenAI total<cache clamp failed: %+v", u)
	}
	cl := u.Clone()
	*cl.CostUSD = 99.0
	if *u.CostUSD != 0.05 {
		t.Fatal("Clone shared CostUSD pointer")
	}
	uMap := u.ToMap()
	if uMap["total_tokens"] != 1300 || uMap["reasoning_tokens"] != 30 || uMap["cost_usd"] != 0.05 {
		t.Fatalf("UsageStats.ToMap = %+v", uMap)
	}
	u.Add(nil)

	sum := NewUsageSummary(10000, 2000, 8000, 500, 400, 50, floatPtr(0.1234567), 1, 25000)
	if !sum.HasUsage || sum.TotalTokens != 10400 || sum.CacheHitRate == nil || *sum.CacheHitRate != 0.8 || sum.CostUSD == nil || *sum.CostUSD != 0.123457 {
		t.Fatalf("NewUsageSummary = %+v", sum)
	}
	zeroSum := NewUsageSummary(0, 0, 0, 0, 0, 0, floatPtr(0), 0, 0)
	if zeroSum.HasUsage || zeroSum.CacheHitRate != nil || zeroSum.CostUSD != nil {
		t.Fatalf("zero NewUsageSummary = %+v", zeroSum)
	}

	// MessageRecord.MessageKey (sdx, sqlite, jsonl) & ToMap
	sdxRec := MessageRecord{
		Agent:      "claude",
		SessionID:  "s-fallback",
		TSMs:       1000,
		Role:       "assistant",
		Text:       "hi",
		SubagentID: "sub-1",
		Tools:      []ToolCall{{Name: "Read", InputSummary: "a.go", ResultPreview: "pkg"}},
		Locator:    NewSDXLocator("m1", "claude/a.sdx", 0, "", 7, 1, 2),
		Usage:      u,
	}
	if got := sdxRec.MessageKey(); got != "sdx:claude:s-fallback:7" {
		t.Fatalf("SDX MessageKey = %q", got)
	}
	sqlRec := MessageRecord{Agent: "zcode", Locator: NewSQLiteLocator("zcode", "/db", "msg_1")}
	if got := sqlRec.MessageKey(); got != "zcode:msg_1" {
		t.Fatalf("SQLite MessageKey = %q", got)
	}
	mMap := sdxRec.ToMap()
	if mMap["subagent_id"] != "sub-1" || mMap["usage"] == nil {
		t.Fatalf("MessageRecord.ToMap = %+v", mMap)
	}

	// SessionMeta.EffectiveStorage & ToMap with all archive fields
	sm := SessionMeta{
		Agent:           "claude",
		SessionID:       "s1",
		ParentSessionID: "parent-1",
		Storage:         "archive",
		ArchiveMount:    "nas",
		ArchiveRelpath:  "claude/s1.sdx",
		ArchivedAt:      1700000000000,
		SourceHost:      "macbook",
		RootSessionID:   "root-1",
		ContentSHA256:   "deadbeef",
	}
	if sm.EffectiveStorage() != "archive" {
		t.Fatalf("EffectiveStorage = %q", sm.EffectiveStorage())
	}
	if (SessionMeta{}).EffectiveStorage() != "live" {
		t.Fatal("empty EffectiveStorage should be live")
	}
	smMap := sm.ToMap()
	for _, k := range []string{"parent_session_id", "storage", "archive_mount", "archive_relpath", "archived_at", "source_host", "root_session_id", "content_sha256"} {
		if _, ok := smMap[k]; !ok {
			t.Fatalf("SessionMeta.ToMap missing %q: %+v", k, smMap)
		}
	}

	// Locator.IsEmpty, custom kind, Extra preservation, and anyToString/anyToInt branches
	if !(Locator{}).IsEmpty() {
		t.Fatal("empty Locator should report IsEmpty=true")
	}
	customLoc := Locator{
		Kind:        "custom_kind",
		Path:        "/p",
		Line:        2,
		Agent:       "a",
		DB:          "/d",
		MessageID:   "m",
		RequestIndex: 3,
		Role:        "user",
		MountID:     "mt",
		Relpath:     "r",
		SessionIdx:  4,
		SessionID:   "sid",
		Seq:         5,
		Frame:       6,
		LineInFrame: 7,
		Extra:       map[string]any{"custom_key": "custom_val"},
	}
	if customLoc.IsEmpty() {
		t.Fatal("customLoc should not be empty")
	}
	cm := customLoc.ToMap()
	if cm["custom_key"] != "custom_val" || cm["frame"] != 6 || cm["line_in_frame"] != 7 {
		t.Fatalf("custom Locator.ToMap = %+v", cm)
	}
	var parsedLoc Locator
	if err := json.Unmarshal([]byte(`{"kind":"jsonl","path":123,"line":"42","extra_flag":true}`), &parsedLoc); err != nil {
		t.Fatalf("unmarshal locator with numeric/string coercion: %v", err)
	}
	if parsedLoc.Path != "123" || parsedLoc.Line != 42 || parsedLoc.Extra["extra_flag"] != true {
		t.Fatalf("parsedLoc = %+v", parsedLoc)
	}
	if anyToString(nil) != "" || anyToString(1.5) != "1.5" || anyToString(int(7)) != "7" || anyToString(int64(8)) != "8" || anyToString(json.Number("9")) != "9" || anyToString(true) != "true" {
		t.Fatal("anyToString branches failed")
	}
	if anyToInt(nil) != 0 || anyToInt(int(3)) != 3 || anyToInt(int64(4)) != 4 || anyToInt(json.Number("5")) != 5 || anyToInt("6") != 6 || anyToInt(true) != 0 {
		t.Fatal("anyToInt branches failed")
	}

	// All Archive*Error constructors, Unwrap, Error defaults, Is, As
	cause := errors.New("disk io error")
	baseErr := NewArchiveError("", cause)
	if baseErr.Error() != "disk io error" || !errors.Is(baseErr, cause) || !errors.Is(baseErr, ErrArchive) {
		t.Fatalf("ArchiveError cause failed: %v", baseErr)
	}
	if NewArchiveError("").Error() != ErrArchive.Error() {
		t.Fatal("empty ArchiveError should return ErrArchive.Error()")
	}
	if NewArchiveError("custom").Error() != "custom" {
		t.Fatal("custom ArchiveError message mismatch")
	}

	offDefault := NewArchiveOfflineError("", "", "", "", "")
	if !strings.Contains(offDefault.Error(), "unknown") {
		t.Fatalf("offDefault = %q", offDefault.Error())
	}
	offCustom := NewArchiveOfflineError("m", "L", "/r", "x", "explicit offline")
	offCustom.Cause = cause
	if offCustom.Error() != "explicit offline" || !errors.Is(offCustom, cause) {
		t.Fatalf("offCustom failed: %v", offCustom)
	}

	relocDefault := NewArchiveRelocatedError("", "s1", "", 0, "", "")
	if !strings.Contains(relocDefault.Error(), "external archive") {
		t.Fatalf("relocDefault = %q", relocDefault.Error())
	}
	relocCustom := NewArchiveRelocatedError("claude", "s1", "L", 0, "m", "explicit moved")
	relocCustom.Cause = cause
	if relocCustom.Error() != "explicit moved" || !errors.Is(relocCustom, cause) {
		t.Fatalf("relocCustom failed: %v", relocCustom)
	}
	var asBase *ArchiveError
	if !errors.As(relocCustom, &asBase) {
		t.Fatal("errors.As(*ArchiveError) failed on ArchiveRelocatedError")
	}

	for _, e := range []error{
		NewArchiveCorruptError("", cause),
		NewArchiveCorruptError(""),
		NewArchiveActiveSessionError("", cause),
		NewArchiveActiveSessionError(""),
		NewArchiveVerificationError("", cause),
		NewArchiveVerificationError(""),
	} {
		if e.Error() == "" {
			t.Fatalf("%T returned empty error", e)
		}
		if !errors.Is(e, ErrArchive) {
			t.Fatalf("%T does not match ErrArchive", e)
		}
	}
}
