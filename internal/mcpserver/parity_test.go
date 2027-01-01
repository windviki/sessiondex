package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/mcpserver"
	"github.com/windviki/sessiondex/internal/scanner"
)

func callToolRaw(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport error: %v", name, err)
	}
	if res.StructuredContent != nil {
		t.Fatalf("CallTool(%s) unexpectedly emitted StructuredContent: %#v", name, res.StructuredContent)
	}
	return res
}

func callToolTextParity(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res := callToolRaw(t, cs, name, args)
	if res.IsError {
		t.Fatalf("CallTool(%s) returned IsError=true: %v", name, res.Content)
	}
	if len(res.Content) == 0 {
		t.Fatalf("CallTool(%s) returned empty content", name)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("CallTool(%s) content[0] is %T, want *mcp.TextContent", name, res.Content[0])
	}
	return tc.Text
}

// Covers test_mcp_and_cli.py:
// - test_mcp_hidden_aliases_still_callable (including legacy extra arg include_raw=true)
// - test_mcp_usage_telemetry_is_opt_in (session.stats === null when include_usage=false!)
// - test_mcp_today_filter
// - test_mcp_model_fields_and_errors
// - test_mcp_zero_hit_diagnostics_and_relaxation
// - test_mcp_injected_user_rows_excluded_by_default
// - test_mcp_injected_xml_kimi_dsh_and_mixed_prompt_preserved
// - test_mcp_hook_result_stripped_with_reminders
// - test_mcp_read_session_truncates_at_message_boundary
// - test_mcp_truncate_inline_oversized_fenced_and_preset_output_path
// - test_mcp_read_session_not_found_rescans_and_explains
// - test_mcp_not_found_unknown_agent_ellipsized_id_and_dumps_list_choice
// - test_mcp_enum_arguments_are_validated
// - test_mcp_rows_are_emitted_one_per_line
// - test_mcp_read_session_date_filter
// - test_mcp_relaxed_term_hits_stale_hint_prefix_session_and_plain_snippet
func TestMCPFullPythonTestParity(t *testing.T) {
	cfg, paths := seedMCPEnv(t)
	srv := mcpserver.NewServer(cfg)
	cs, cleanup := connectInMemory(t, srv)
	defer cleanup()

	// 1. Hidden alias with legacy extra argument `include_raw: true` succeeds & no StructuredContent
	legacy := callToolTextParity(t, cs, "get_session_messages", map[string]any{
		"agent":       "claude",
		"session_id":  "claude-mcp-1",
		"limit":       1,
		"include_raw": true,
	})
	if !strings.Contains(legacy, "claude") {
		t.Fatalf("get_session_messages alias output missing claude: %s", legacy)
	}

	// 2. Usage telemetry is opt-in: outline omits Usage; format=json has explicit "stats": null
	outline := callToolTextParity(t, cs, "read_session", map[string]any{
		"session_id": "claude-mcp-1",
		"format":     "outline",
	})
	if strings.Contains(outline, "**Usage**") || strings.Contains(outline, "LARGE CACHE MISS") {
		t.Fatalf("outline should omit usage by default:\n%s", outline)
	}
	var jsonNoUsage map[string]any
	if err := json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"session_id": "claude-mcp-1",
		"format":     "json",
	})), &jsonNoUsage); err != nil {
		t.Fatalf("unmarshal read_session json: %v", err)
	}
	sessNoUsage := jsonNoUsage["session"].(map[string]any)
	statsVal, hasStatsKey := sessNoUsage["stats"]
	if !hasStatsKey || statsVal != nil {
		t.Fatalf("expected session.stats == null when include_usage=false, got hasKey=%v val=%#v", hasStatsKey, statsVal)
	}
	for _, rawMsg := range jsonNoUsage["messages"].([]any) {
		if _, hasU := rawMsg.(map[string]any)["usage"]; hasU {
			t.Fatalf("expected no per-message usage when include_usage=false: %#v", rawMsg)
		}
	}

	var jsonWithUsage map[string]any
	if err := json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"session_id":    "claude-mcp-1",
		"format":        "json",
		"include_usage": true,
	})), &jsonWithUsage); err != nil {
		t.Fatalf("unmarshal read_session json include_usage=true: %v", err)
	}
	if jsonWithUsage["session"].(map[string]any)["stats"] == nil {
		t.Fatal("expected non-nil session.stats when include_usage=true")
	}

	// 3. Today filter returns 0 with no staleness hint; future window returns refresh_index hint
	var todayRes map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"date_from": "today",
	})), &todayRes)
	if todayRes["total"].(float64) != 0 {
		t.Fatalf("expected 0 hits for today, got %v", todayRes["total"])
	}
	if _, hasHint := todayRes["index"].(map[string]any)["hint"]; hasHint {
		t.Fatalf("today filter should not emit staleness hint right after scan: %#v", todayRes["index"])
	}

	future := time.Now().Add(2 * time.Hour).Format(time.RFC3339)
	var futRes map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"date_from": future,
	})), &futRes)
	if hint, _ := futRes["index"].(map[string]any)["hint"].(string); !strings.Contains(hint, "refresh_index") {
		t.Fatalf("expected refresh_index hint for future window, got %#v", futRes["index"])
	}

	// 4. Model, fields, invalid date error
	var byModel map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":       "优化",
		"model":   "claude-test-1",
		"verbose": true,
	})), &byModel)
	if byModel["total"].(float64) < 1 {
		t.Fatalf("expected model filter hit, got %#v", byModel)
	}
	var noModel map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":     "优化",
		"model": "no-such-model",
	})), &noModel)
	if noModel["total"].(float64) != 0 {
		t.Fatalf("expected 0 hits for nonexistent model, got %#v", noModel)
	}

	var inOut map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":      "OUTFAR9d31",
		"fields": "outputs",
	})), &inOut)
	if inOut["total"].(float64) != 1 {
		t.Fatalf("expected outputs field hit, got %#v", inOut)
	}
	var inText map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":      "OUTFAR9d31",
		"fields": "text",
	})), &inText)
	if inText["total"].(float64) != 0 {
		t.Fatalf("expected 0 hits in text field for tool output token, got %#v", inText)
	}
	var badDate map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"date_from": "not-a-date",
	})), &badDate)
	if _, hasErr := badDate["error"]; !hasErr {
		t.Fatalf("expected JSON error for invalid date, got %#v", badDate)
	}

	// 5. Enum validation returns IsError=true
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"read_session", map[string]any{"session_id": "claude-mcp-1", "format": "bogus"}},
		{"search_sessions", map[string]any{"q": "x", "order": "tokens"}},
		{"list_sessions", map[string]any{"q": "x", "order": "weird"}},
		{"search_sessions", map[string]any{"q": "x", "role": "system"}},
		{"list_agents", map[string]any{"storage": "bogus"}},
		{"list_tools", map[string]any{"storage": "bogus"}},
		{"list_models", map[string]any{"storage": "bogus"}},
	} {
		res := callToolRaw(t, cs, tc.tool, tc.args)
		if !res.IsError {
			t.Fatalf("expected IsError=true for %s %v", tc.tool, tc.args)
		}
	}

	// 6. Preset shorthand as format + output_path infers format from extension
	txtOut := filepath.Join(t.TempDir(), "chat.txt")
	var manifest map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"session_id":  "claude-mcp-1",
		"format":      "dialogue",
		"output_path": txtOut,
	})), &manifest)
	if manifest["format"] != "text" {
		t.Fatalf("expected format=text inferred from .txt extension, got %#v", manifest)
	}
	rawTxt, err := os.ReadFile(txtOut)
	if err != nil || !strings.HasPrefix(string(rawTxt), "# Session:") {
		t.Fatalf("unexpected exported txt file: err=%v head=%q", err, string(rawTxt)[:min(40, len(rawTxt))])
	}

	// 7. read_session date_from filter & invalid date
	var emptyDate map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":      "claude",
		"session_id": "claude-mcp-1",
		"date_from":  "2099-01-01",
		"format":     "json",
	})), &emptyDate)
	if emptyDate["returned"].(float64) != 0 {
		t.Fatalf("expected 0 returned messages for future date_from, got %#v", emptyDate)
	}
	var badReadDate map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":      "claude",
		"session_id": "claude-mcp-1",
		"date_from":  "not-a-date",
		"format":     "json",
	})), &badReadDate)
	if _, hasErr := badReadDate["error"]; !hasErr {
		t.Fatalf("expected error for invalid read_session date, got %#v", badReadDate)
	}

	// 8. Injected XML / DSH / hook_result rows excluded by default with injected_hits transparency
	appendLine := func(content string, sid string) {
		if sid == "" {
			sid = "claude-mcp-1"
		}
		b, _ := json.Marshal(map[string]any{
			"type":      "user",
			"timestamp": "2026-10-22T12:00:00Z",
			"cwd":       "/home/user/proj",
			"sessionId": sid,
			"message":   map[string]any{"role": "user", "content": content},
		})
		fh, err := os.OpenFile(paths["claude_file"], os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fh.Write(append(b, '\n'))
		_ = fh.Close()
	}

	appendLine("启动速度，优化度优秀，但毫无关系的词", "")
	appendLine("<system-reminder>\nPURE_XML_REMINDER_TOKEN\n</system-reminder>", "")
	appendLine("<task-notification>\nTASK_NOTIF_TOKEN\n</task-notification>", "")
	appendLine("Skill tool loaded instructions for this request. SKILL_LOAD_TOKEN", "")
	appendLine("Current runtime context. This snapshot supersedes DSH_CTX_TOKEN", "")
	appendLine("PreToolUse hook additional context: SINGLELINE_HOOK_TOKEN", "")
	appendLine("<system-reminder>short note</system-reminder>\nMIXED_REAL_PROMPT_TOKEN", "")
	appendLine(`<hook_result hook_event="UserPromptSubmit">`+"\n[agentbus] HOOKNOISE\n</hook_result>\n\n真正的问题 HOOKPROMPT", "")

	callToolTextParity(t, cs, "refresh_index", map[string]any{"agent": "claude"})

	for _, tok := range []string{
		"PURE_XML_REMINDER_TOKEN",
		"TASK_NOTIF_TOKEN",
		"SKILL_LOAD_TOKEN",
		"DSH_CTX_TOKEN",
		"SINGLELINE_HOOK_TOKEN",
	} {
		var hidden map[string]any
		_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
			"q":     tok,
			"agent": "claude",
		})), &hidden)
		if hidden["total"].(float64) != 0 || hidden["injected_hits"].(float64) != 1 {
			t.Fatalf("expected injected %s hidden with injected_hits=1, got %#v", tok, hidden)
		}
		var shown map[string]any
		_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
			"q":                tok,
			"agent":            "claude",
			"include_injected": true,
		})), &shown)
		if shown["total"].(float64) != 1 {
			t.Fatalf("expected include_injected=true hit for %s, got %#v", tok, shown)
		}
	}

	// Mixed prompt stays searchable
	var mixed map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":     "MIXED_REAL_PROMPT_TOKEN",
		"agent": "claude",
	})), &mixed)
	if mixed["total"].(float64) != 1 {
		t.Fatalf("mixed prompt should remain searchable, got %#v", mixed)
	}

	// <hook_result> stripped when strip_reminders=true, preserved when false
	stripped := callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":      "claude",
		"session_id": "claude-mcp-1",
		"format":     "dialogue",
	})
	if !strings.Contains(stripped, "HOOKPROMPT") || strings.Contains(stripped, "HOOKNOISE") {
		t.Fatalf("hook_result should be stripped: %s", stripped)
	}
	unstripped := callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":           "claude",
		"session_id":      "claude-mcp-1",
		"format":          "dialogue",
		"strip_reminders": false,
	})
	if !strings.Contains(unstripped, "HOOKNOISE") {
		t.Fatalf("hook_result should appear when strip_reminders=false")
	}

	// 9. Zero-hit relaxation (loose & any), strict=true, term_hits, and stale index hint
	var loose map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":     "启动速度优化",
		"agent": "claude",
	})), &loose)
	if loose["relaxed"] != "loose" || loose["total"].(float64) < 1 {
		t.Fatalf("expected relaxed=loose hit, got %#v", loose)
	}
	var strict map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":      "启动速度优化",
		"agent":  "claude",
		"strict": true,
	})), &strict)
	if strict["total"].(float64) != 0 || strict["relaxed"] != nil {
		t.Fatalf("strict=true should return 0 without relaxation: %#v", strict)
	}
	var zero map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":     "不存在词汇 虚构词条",
		"agent": "claude",
	})), &zero)
	if zero["total"].(float64) != 0 || zero["term_hits"] == nil {
		t.Fatalf("expected term_hits on true zero, got %#v", zero)
	}

	// Age last_scan by 2 hours -> stale index hint appears on relaxed="any"
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = idx.SetMeta("last_scan", strconv.FormatInt(time.Now().Add(-2*time.Hour).UnixMilli(), 10))
	_ = idx.Close()

	var anyHit map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{
		"q":     "ch011 NEVEREXISTTERM99",
		"agent": "claude",
	})), &anyHit)
	if anyHit["relaxed"] != "any" || anyHit["total"].(float64) < 1 {
		t.Fatalf("expected relaxed=any hit, got %#v", anyHit)
	}
	if hint, _ := anyHit["index"].(map[string]any)["hint"].(string); !strings.Contains(hint, "refresh_index") {
		t.Fatalf("expected stale index hint on relaxed hit, got %#v", anyHit["index"])
	}

	// 10. list_sessions(order="tokens") preserves usage even in compact mode
	var byTok map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "list_sessions", map[string]any{
		"order": "tokens",
		"limit": 3,
	})), &byTok)
	if items := byTok["items"].([]any); len(items) == 0 || items[0].(map[string]any)["usage"] == nil {
		t.Fatalf("expected usage preserved on list_sessions(order=tokens), got %#v", byTok)
	}

	// 11. read_session truncation at message boundary + oversized single message
	cut := callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":            "claude",
		"session_id":       "claude-mcp-1",
		"parts":            "full",
		"max_inline_chars": 1500,
	})
	if !strings.Contains(cut, "inline output truncated") {
		t.Fatalf("expected truncation notice in cut output:\n%s", cut)
	}
	if m := regexp.MustCompile(`Continue with start=(\d+)`).FindStringSubmatch(cut); len(m) == 2 {
		startN, _ := strconv.Atoi(m[1])
		rest := callToolTextParity(t, cs, "read_session", map[string]any{
			"agent":      "claude",
			"session_id": "claude-mcp-1",
			"parts":      "full",
			"start":      startN,
		})
		if !strings.Contains(rest, "[#"+m[1]+"]") {
			t.Fatalf("expected continuation at #%s, got:\n%s", m[1], rest)
		}
	}

	// Oversized single message reports mid-message (#0 alone exceeds cap)
	bigSID := "33333333-aaaa-4bbb-8ccc-000000000001"
	bigFile := filepath.Join(filepath.Dir(paths["claude_file"]), bigSID+".jsonl")
	bigRow0, _ := json.Marshal(map[string]any{
		"type": "user", "timestamp": "2026-10-22T12:00:00Z", "cwd": "/home/user/proj",
		"sessionId": bigSID, "message": map[string]any{"role": "user", "content": "OVERSIZED_MSG " + strings.Repeat("Z", 2500)},
	})
	bigRow1, _ := json.Marshal(map[string]any{
		"type": "user", "timestamp": "2026-10-22T12:00:05Z", "cwd": "/home/user/proj",
		"sessionId": bigSID, "message": map[string]any{"role": "user", "content": "FOLLOWUP_AFTER_OVERSIZED"},
	})
	if err := os.WriteFile(bigFile, append(append(bigRow0, '\n'), append(bigRow1, '\n')...), 0o644); err != nil {
		t.Fatal(err)
	}
	// Auto-rescan finds unindexed bigSID and truncates mid-message cleanly!
	bigOut := callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":            "claude",
		"session_id":       bigSID,
		"max_inline_chars": 1500,
	})
	if !strings.Contains(bigOut, "mid-message (#0 alone exceeds cap)") || !strings.Contains(bigOut, "start=1") {
		t.Fatalf("expected mid-message truncation notice, got:\n%s", bigOut)
	}

	// 12. Unknown agent ("agy") & wrong agent ("kimi") & ellipsized id suggestions
	var agyErr map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":      "agy",
		"session_id": "claude-mcp-1",
	})), &agyErr)
	if hint, _ := agyErr["hint"].(string); !strings.Contains(hint, "unknown agent") || !strings.Contains(hint, "antigravity") {
		t.Fatalf("expected unknown agent hint for agy, got %#v", agyErr)
	}
	var wrongAg map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"agent":      "kimi",
		"session_id": "claude-mcp-1",
	})), &wrongAg)
	rawWrong, _ := json.Marshal(wrongAg)
	if !strings.Contains(string(rawWrong), "exists under another agent") {
		t.Fatalf("expected exists under another agent suggestion, got %s", string(rawWrong))
	}
	var ellErr map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "read_session", map[string]any{
		"session_id": "claude-mc…",
	})), &ellErr)
	rawEll, _ := json.Marshal(ellErr)
	if !strings.Contains(string(rawEll), "claude-mcp-1") {
		t.Fatalf("expected ellipsized suggestion, got %s", string(rawEll))
	}

	// 13. FormatJSON chooses "items" over earlier short list key & handles top-level slice
	itemsPayload := map[string]any{
		"warnings": []string{"one"},
		"items":    make([]map[string]any, 15),
	}
	for i := 0; i < 15; i++ {
		itemsPayload["items"].([]map[string]any)[i] = map[string]any{"id": i, "text": strings.Repeat("x", 200)}
	}
	dumped := mcpserver.FormatJSON(itemsPayload)
	lines := strings.Split(dumped, "\n")
	if len(lines) != 17 || !strings.HasSuffix(lines[0], `"items": [`) {
		t.Fatalf("FormatJSON did not split items cleanly: lines=%d first=%q", len(lines), lines[0])
	}
	bigArr := make([]map[string]any, 15)
	for i := 0; i < 15; i++ {
		bigArr[i] = map[string]any{"id": i, "text": strings.Repeat("y", 200)}
	}
	arrDumped := mcpserver.FormatJSON(bigArr)
	if !strings.HasPrefix(arrDumped, "[\n") || !strings.HasSuffix(arrDumped, "\n]") {
		t.Fatalf("FormatJSON array splitting failed: %q", arrDumped[:40])
	}
}

// Covers empty-DB non-null [] responses across list_agents/list_tools/list_models,
// service_hint on empty index + stopped service, and refresh_index 409/error/timeout paths.
func TestMCPEmptyDBNonNullAndRefreshServiceErrors(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		IndexPath: filepath.Join(dir, "empty", "index.sqlite"),
		CacheDir:  filepath.Join(dir, "cache"),
		Host:      "127.0.0.1",
		Port:      18992,
		Autostart: false,
	}
	// Ensure empty index exists
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()

	srv := mcpserver.NewServer(cfg)
	cs, cleanup := connectInMemory(t, srv)
	defer cleanup()

	// Empty DB must return "[]" (NOT "null") for list_agents, list_tools, list_models
	for _, tool := range []string{"list_agents", "list_tools", "list_models"} {
		out := strings.TrimSpace(callToolTextParity(t, cs, tool, map[string]any{}))
		if out != "[]" {
			t.Fatalf("%s on empty DB = %q, want \"[]\"", tool, out)
		}
	}

	// Empty index + stopped service adds service_running: false + service_hint
	var emptySearch map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "search_sessions", map[string]any{"q": "anything"})), &emptySearch)
	if emptySearch["total"].(float64) != 0 || emptySearch["service_running"] != false {
		t.Fatalf("expected service_running=false on empty search, got %#v", emptySearch)
	}
	if hint, _ := emptySearch["service_hint"].(string); !strings.Contains(hint, "ensure_service") {
		t.Fatalf("expected ensure_service in service_hint, got %#v", emptySearch)
	}

	// refresh_index via service: background error surfaces done=false, still_running=false, error=...
	var healthCalls int
	errMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			healthCalls++
			if healthCalls == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"scanning": false, "last_scan": 2000, "sessions": 2, "messages": 5})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"scanning": false, "last_scan": 2000, "last_scan_error": "disk full", "sessions": 2, "messages": 5})
			}
		case "/api/scan":
			_ = json.NewEncoder(w).Encode(map[string]any{"started": true, "already_running": false, "last_scan": 2000})
		}
	}))
	defer errMock.Close()

	// Write live server.json pointing to errMock
	var mockPort int
	if parts := strings.Split(strings.TrimPrefix(errMock.URL, "http://"), ":"); len(parts) == 2 {
		mockPort, _ = strconv.Atoi(parts[1])
	}
	if _, err := daemon.WriteServerState(cfg, "127.0.0.1", mockPort, true, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	defer daemon.ClearServerState(cfg, os.Getpid())

	var refErr map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "refresh_index", map[string]any{"wait_seconds": 2})), &refErr)
	if refErr["mode"] != "service" || refErr["done"] != false || refErr["still_running"] != false || refErr["error"] != "disk full" {
		t.Fatalf("unexpected refresh_index error payload: %#v", refErr)
	}

	// refresh_index archive_only runs in-process cleanly
	_, _ = scanner.ScanConfig(cfg, scanner.ScanOptions{ArchiveOnly: true})
	var refArch map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs, "refresh_index", map[string]any{"archive_only": true})), &refArch)
	if refArch["mode"] != "in-process" || refArch["done"] != true {
		t.Fatalf("unexpected archive_only refresh_index payload: %#v", refArch)
	}
}

// Covers ALL 8 public MCP tools + 2 hidden aliases over Streamable HTTP transport,
// WithStreamableHTTPOptions, and refresh_index 409/already_running/still_running handling.
func TestMCPAllToolsAndAliasesOverStreamableHTTPAnd409(t *testing.T) {
	cfg, _ := seedMCPEnv(t)

	// 1. Streamable HTTP server exercising ALL 8 tools + BOTH hidden aliases
	srv := mcpserver.NewServer(cfg, mcpserver.WithStreamableHTTPOptions(&mcp.StreamableHTTPOptions{
		Stateless: true,
	}))
	ts := httptest.NewServer(srv.HTTPHandler())
	defer ts.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "streamable-parity-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   ts.URL,
		HTTPClient: ts.Client(),
	}, nil)
	if err != nil {
		t.Fatalf("StreamableClientTransport connect: %v", err)
	}
	defer cs.Close()

	// Verify tool listing over Streamable HTTP exposes exactly the 8 public tools
	listed, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools over HTTP: %v", err)
	}
	if len(listed.Tools) != 8 {
		t.Fatalf("expected 8 public tools over HTTP, got %d", len(listed.Tools))
	}

	httpCalls := []struct {
		name string
		args map[string]any
		want string
	}{
		{"search_sessions", map[string]any{"q": "ch011"}, "ch011"},
		{"list_sessions", map[string]any{"agent": "claude"}, "claude-mcp-1"},
		{"read_session", map[string]any{"agent": "claude", "session_id": "claude-mcp-1", "format": "dialogue"}, "ch011"},
		{"ensure_service", map[string]any{"start": false}, `"running"`},
		{"list_agents", map[string]any{}, `"claude"`},
		{"list_tools", map[string]any{"agent": "claude"}, `"Bash"`},
		{"list_models", map[string]any{}, `"claude-test-1"`},
		{"refresh_index", map[string]any{"agent": "claude"}, `"done"`},
		{"export_session", map[string]any{"agent": "claude", "session_id": "claude-mcp-1", "format": "outline"}, "## Turns"},
		{"get_session_messages", map[string]any{"agent": "claude", "session_id": "claude-mcp-1", "limit": 2, "include_raw": true}, "claude-mcp-1"},
	}
	for _, tc := range httpCalls {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil {
			t.Fatalf("HTTP CallTool(%s): %v", tc.name, err)
		}
		if res.IsError {
			t.Fatalf("HTTP CallTool(%s) returned IsError: %+v", tc.name, res.Content)
		}
		if res.StructuredContent != nil {
			t.Fatalf("HTTP CallTool(%s) emitted StructuredContent", tc.name)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(text, tc.want) {
			t.Fatalf("HTTP CallTool(%s) missing %q in %q", tc.name, tc.want, text)
		}
	}

	// 2. refresh_index against a daemon returning HTTP 409 (already running) & still_running timeout
	busyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"scanning": true, "last_scan": 1000, "sessions": 1, "messages": 2})
		case "/api/scan":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"detail": "a scan is already running"})
		}
	}))
	defer busyMock.Close()

	var busyPort int
	if parts := strings.Split(strings.TrimPrefix(busyMock.URL, "http://"), ":"); len(parts) == 2 {
		busyPort, _ = strconv.Atoi(parts[1])
	}
	if _, err := daemon.WriteServerState(cfg, "127.0.0.1", busyPort, true, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	defer daemon.ClearServerState(cfg, os.Getpid())

	srv2 := mcpserver.NewServer(cfg, mcpserver.WithHTTPClient(busyMock.Client()))
	cs2, cleanup2 := connectInMemory(t, srv2)
	defer cleanup2()

	var busyRes map[string]any
	_ = json.Unmarshal([]byte(callToolTextParity(t, cs2, "refresh_index", map[string]any{"wait_seconds": 1})), &busyRes)
	if busyRes["mode"] != "service" || busyRes["already_running"] != true || busyRes["still_running"] != true || busyRes["done"] != false {
		t.Fatalf("expected 409/still_running response from refresh_index, got %#v", busyRes)
	}
}
