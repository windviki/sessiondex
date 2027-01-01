package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/windviki/sessiondex/internal/api"
	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/web"
)

// -- Test Fixtures & Helpers --------------------------------------------------

func makeTestConfig(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	fakeHome := filepath.Join(root, "home")
	cacheDir := filepath.Join(root, "cache")
	archiveDir := filepath.Join(root, "archive")
	cfgFile := filepath.Join(root, "config.toml")
	provRoot := filepath.Join(root, "providers")

	t.Setenv("SESSIONDEX_FAKE_HOME", fakeHome)
	t.Setenv("SESSIONDEX_NO_SERVICE_SYNC", "1")
	t.Setenv("SESSIONDEX_CONFIG", cfgFile)

	providers := map[string]string{
		"claude":      filepath.Join(provRoot, "claude"),
		"zcode":       filepath.Join(provRoot, "zcode", "db.sqlite"),
		"kimi":        filepath.Join(provRoot, "kimi"),
		"dsh":         filepath.Join(provRoot, "dsh"),
		"qoder":       filepath.Join(provRoot, "qoder"),
		"opencode":    filepath.Join(provRoot, "opencode", "opencode.db"),
		"antigravity": filepath.Join(provRoot, "antigravity"),
		"copilot":     filepath.Join(provRoot, "copilot"),
	}
	for ag, p := range providers {
		if ag == "zcode" || ag == "opencode" {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}

	return &config.Config{
		ConfigPath:              cfgFile,
		CacheDir:                cacheDir,
		IndexPath:               filepath.Join(cacheDir, "index.sqlite"),
		Host:                    "127.0.0.1",
		Port:                    8765,
		ScanInterval:            300,
		WebEnabled:              true,
		Autostart:               false,
		CacheMissThreshold:      20000,
		Providers:               providers,
		ArchiveDir:              archiveDir,
		ArchiveMounts:           map[string]string{},
		ArchiveCompressionLevel: 3,
		ArchiveFrameTargetKB:    1024,
	}
}

func writeClaudeJSONL(t *testing.T, claudeDir, sid, token, cwd string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(claudeDir, "projects", "-tmp-demo", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-24 * time.Hour).UTC()
	lines := []map[string]any{
		{
			"type":      "user",
			"timestamp": t0.Format(time.RFC3339),
			"cwd":       cwd,
			"message":   map[string]any{"role": "user", "content": fmt.Sprintf("User prompt for %s ch011 启动构建", token)},
		},
		{
			"type":      "assistant",
			"timestamp": t0.Add(time.Minute).Format(time.RFC3339),
			"cwd":       cwd,
			"message": map[string]any{
				"id":    "msg_" + sid[:8] + "_1",
				"role":  "assistant",
				"model": "claude-sonnet-4",
				"usage": map[string]any{
					"input_tokens":                1200,
					"cache_read_input_tokens":     8000,
					"cache_creation_input_tokens": 500,
					"output_tokens":               350,
				},
				"content": []map[string]any{
					{"type": "thinking", "thinking": "Inspecting build logs carefully"},
					{"type": "text", "text": fmt.Sprintf("Assistant reply for %s 构建失败 fixed", token)},
					{"type": "tool_use", "id": "tu_1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}},
				},
			},
		},
		{
			"type":      "user",
			"timestamp": t0.Add(2 * time.Minute).Format(time.RFC3339),
			"cwd":       cwd,
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "tu_1", "content": "PASS OUTFAR9d31 all green"},
				},
			},
		},
		{
			"type":      "assistant",
			"timestamp": t0.Add(3 * time.Minute).Format(time.RFC3339),
			"cwd":       cwd,
			"message": map[string]any{
				"id":    "msg_" + sid[:8] + "_2",
				"role":  "assistant",
				"model": "claude-sonnet-4",
				"content": []map[string]any{
					{"type": "text", "text": "Tests passed and ready to merge."},
				},
			},
		},
	}

	var buf bytes.Buffer
	for _, ln := range lines {
		b, err := json.Marshal(ln)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-age)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeKimiFixture(t *testing.T, kimiDir, sid string) {
	t.Helper()
	sessDir := filepath.Join(kimiDir, "sessions", "projhash1", sid)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-2 * time.Hour).Unix()
	state := map[string]any{
		"session_id": sid,
		"work_dir":   "/home/user/kimi-proj",
		"agents":     map[string]any{"default": map[string]any{"context_file": "context.jsonl"}},
	}
	sb, _ := json.Marshal(state)
	_ = os.WriteFile(filepath.Join(sessDir, "state.json"), sb, 0o644)

	ctxLines := []map[string]any{
		{"role": "user", "content": "Check ch011 deployment", "timestamp": now},
		{"role": "assistant", "content": "Running shell diagnostics", "timestamp": now + 5, "tool_calls": []map[string]any{
			{"id": "k1", "type": "function", "function": map[string]any{"name": "Shell", "arguments": `{"cmd":"ls"}`}},
		}},
		{"role": "tool", "tool_call_id": "k1", "content": "ok", "timestamp": now + 7},
	}
	var buf bytes.Buffer
	for _, w := range ctxLines {
		b, _ := json.Marshal(w)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(sessDir, "context.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeSampleCanonical(agent, sid, text string) archive.CanonicalSessionInput {
	t0 := time.Now().Add(-48 * time.Hour).UnixMilli()
	return archive.CanonicalSessionInput{
		Meta: model.SessionMeta{
			Agent:     agent,
			SessionID: sid,
			Title:     "Title " + sid,
			Cwd:       "/tmp/demo",
			FilePath:  "/tmp/" + sid + ".jsonl",
			FirstTS:   t0,
			LastTS:    t0 + 2000,
		},
		Messages: []model.MessageRecord{
			{
				Agent:     agent,
				SessionID: sid,
				Role:      "user",
				TSMs:      t0,
				Text:      "Question " + text,
				Cwd:       "/tmp/demo",
				Locator:   model.Locator{Kind: "jsonl", Path: "/tmp/" + sid + ".jsonl", Line: 1},
			},
			{
				Agent:     agent,
				SessionID: sid,
				Role:      "assistant",
				TSMs:      t0 + 2000,
				Text:      "Answer " + text,
				Model:     "claude-sonnet-4",
				Cwd:       "/tmp/demo",
				Locator:   model.Locator{Kind: "jsonl", Path: "/tmp/" + sid + ".jsonl", Line: 2},
			},
		},
	}
}

func scanCfg(t *testing.T, cfg *config.Config) {
	t.Helper()
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
}

func doReq(t *testing.T, client *http.Client, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rdr = strings.NewReader(b)
		case []byte:
			rdr = bytes.NewReader(b)
		default:
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func mustJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("expected JSON object, got error %v; body=%s", err, string(raw))
	}
	return out
}

func mustJSONSlice(t *testing.T, raw []byte) []any {
	t.Helper()
	var out []any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("expected JSON array, got error %v; body=%s", err, string(raw))
	}
	return out
}

// -- 1. Web UI, Health & Opt-out ----------------------------------------------

func TestWebUIAndHealth(t *testing.T) {
	cfg := makeTestConfig(t)
	writeClaudeJSONL(t, cfg.Providers["claude"], "11111111-1111-1111-1111-111111111111", "HEALTH", "/home/user/proj", 2*time.Hour)
	scanCfg(t, cfg)

	// Web enabled (default)
	srvOn := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srvOn.Close()
	tsOn := httptest.NewServer(srvOn.Handler())
	defer tsOn.Close()

	resp, body := doReq(t, tsOn.Client(), http.MethodGet, tsOn.URL+"/", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET / status=%d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / content-type=%q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("GET / cache-control=%q", resp.Header.Get("Cache-Control"))
	}
	if !bytes.Equal(body, web.IndexHTML) {
		t.Fatalf("GET / HTML mismatch with embedded web.IndexHTML")
	}
	html := string(body)
	if !strings.Contains(html, "./api/health") || strings.Contains(html, "fonts.googleapis.com") {
		t.Fatalf("Web UI proxy-safety / zero-CDN check failed")
	}

	resp, body = doReq(t, tsOn.Client(), http.MethodGet, tsOn.URL+"/index.html", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(body, web.IndexHTML) {
		t.Fatalf("GET /index.html status=%d", resp.StatusCode)
	}

	for _, path := range []string{"/api/health", "/api/status"} {
		resp, body = doReq(t, tsOn.Client(), http.MethodGet, tsOn.URL+path, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, string(body))
		}
		h := mustJSONMap(t, body)
		if h["version"] != model.Version {
			t.Fatalf("health version=%v want %s", h["version"], model.Version)
		}
		if h["web_enabled"] != true || h["auth_required"] != false || h["scanning"] != false {
			t.Fatalf("unexpected health flags: %v", h)
		}
		if int(h["sessions"].(float64)) < 1 {
			t.Fatalf("expected >=1 session, got %v", h["sessions"])
		}
		if len(h["agents"].([]any)) != 1 {
			t.Fatalf("expected 1 indexed agent, got %d", len(h["agents"].([]any)))
		}
	}

	// Web disabled opt-out
	cfgOff := cfg.Clone()
	cfgOff.WebEnabled = false
	srvOff := api.NewServer(cfgOff, api.WithDisableServiceSync(true))
	defer srvOff.Close()
	tsOff := httptest.NewServer(srvOff.Handler())
	defer tsOff.Close()

	resp, _ = doReq(t, tsOff.Client(), http.MethodGet, tsOff.URL+"/", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("GET / with web_enabled=false status=%d want 404", resp.StatusCode)
	}
	resp, _ = doReq(t, tsOff.Client(), http.MethodGet, tsOff.URL+"/index.html", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("GET /index.html with web_enabled=false status=%d want 404", resp.StatusCode)
	}
	resp, body = doReq(t, tsOff.Client(), http.MethodGet, tsOff.URL+"/api/health", nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["web_enabled"] != false {
		t.Fatalf("health web_enabled should be false: %s", string(body))
	}
	resp, _ = doReq(t, tsOff.Client(), http.MethodGet, tsOff.URL+"/api/agents", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/agents with web disabled status=%d", resp.StatusCode)
	}
}

// -- 2. Token Auth & CSRF Origin Protection -----------------------------------

func TestAuthAndCSRFProtection(t *testing.T) {
	cfg := makeTestConfig(t)
	writeClaudeJSONL(t, cfg.Providers["claude"], "22222222-1111-1111-1111-111111111111", "AUTH", "/home/user/proj", 2*time.Hour)
	scanCfg(t, cfg)

	protected := cfg.Clone()
	protected.Token = "tok-xyz-secret"
	srv := api.NewServer(protected, api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Web shell and health stay accessible so the UI can unlock
	resp, _ := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET / status=%d want 200", resp.StatusCode)
	}
	resp, body := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/health", nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["auth_required"] != true {
		t.Fatalf("health auth_required failed: %s", string(body))
	}

	// API rejects missing or wrong token
	for _, path := range []string{"/api/agents", "/api/workspaces", "/api/insights"} {
		resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+path, nil, nil)
		if resp.StatusCode != 401 {
			t.Fatalf("GET %s without token status=%d want 401", path, resp.StatusCode)
		}
		resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+path, nil, map[string]string{"Authorization": "Bearer wrong"})
		if resp.StatusCode != 401 {
			t.Fatalf("GET %s wrong token status=%d want 401", path, resp.StatusCode)
		}
	}

	// Accepted via Bearer, X-Sessiondex-Token, and ?token=
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/workspaces", nil, map[string]string{"Authorization": "Bearer tok-xyz-secret"})
	if resp.StatusCode != 200 {
		t.Fatalf("Bearer auth failed: %d", resp.StatusCode)
	}
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/workspaces", nil, map[string]string{"X-Sessiondex-Token": "tok-xyz-secret"})
	if resp.StatusCode != 200 {
		t.Fatalf("X-Sessiondex-Token auth failed: %d", resp.StatusCode)
	}
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/workspaces?token=tok-xyz-secret", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("query token auth failed: %d", resp.StatusCode)
	}

	// CSRF protection on unauthenticated open server
	srvOpen := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srvOpen.Close()
	tsOpen := httptest.NewServer(srvOpen.Handler())
	defer tsOpen.Close()

	// Cross-origin rejected with 403
	resp, _ = doReq(t, tsOpen.Client(), http.MethodPost, tsOpen.URL+"/api/scan", nil, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != 403 {
		t.Fatalf("evil Origin POST /api/scan status=%d want 403", resp.StatusCode)
	}
	resp, _ = doReq(t, tsOpen.Client(), http.MethodPut, tsOpen.URL+"/api/config", map[string]any{"key": "stats.large_cache_miss_tokens", "value": 15000}, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != 403 {
		t.Fatalf("evil Origin PUT /api/config status=%d want 403", resp.StatusCode)
	}
	resp, _ = doReq(t, tsOpen.Client(), http.MethodDelete, tsOpen.URL+"/api/sessions/claude/22222222", nil, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != 403 {
		t.Fatalf("evil Origin DELETE status=%d want 403", resp.StatusCode)
	}

	// Allowed: Sec-Fetch-Site: same-origin
	resp, _ = doReq(t, tsOpen.Client(), http.MethodPost, tsOpen.URL+"/api/scan", nil, map[string]string{
		"Origin":         "https://proxy.internal",
		"Sec-Fetch-Site": "same-origin",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("same-origin POST /api/scan status=%d want 200", resp.StatusCode)
	}

	// Allowed: loopback Origin
	resp, _ = doReq(t, tsOpen.Client(), http.MethodPost, tsOpen.URL+"/api/scan", nil, map[string]string{
		"Origin": "http://127.0.0.1:8765",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("loopback Origin POST /api/scan status=%d want 200", resp.StatusCode)
	}

	// Allowed: Origin matching X-Forwarded-Host
	resp, _ = doReq(t, tsOpen.Client(), http.MethodPost, tsOpen.URL+"/api/scan", nil, map[string]string{
		"Origin":           "https://sessions.internal",
		"X-Forwarded-Host": "sessions.internal, hop2",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("X-Forwarded-Host matching Origin status=%d want 200", resp.StatusCode)
	}
}

// -- 3. Search, Sessions, Analytics, Export, Raw Read -------------------------

func TestSearchSessionsAnalyticsAndExport(t *testing.T) {
	cfg := makeTestConfig(t)
	sidMain := "33333333-aaaa-bbbb-cccc-111111111111"
	sidOverlap := "33333333-dddd-eeee-ffff-222222222222"
	writeClaudeJSONL(t, cfg.Providers["claude"], sidMain, "ALPHA", "/home/user/proj", 2*time.Hour)
	writeClaudeJSONL(t, cfg.Providers["claude"], sidOverlap, "BETA", "/home/user/proj-other", 2*time.Hour)
	writeKimiFixture(t, cfg.Providers["kimi"], "kimi-sess-001")
	scanCfg(t, cfg)

	srv := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// /api/agents, /api/tools, /api/models, /api/workspaces, /api/insights
	resp, body := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/agents", nil, nil)
	if resp.StatusCode != 200 || len(mustJSONSlice(t, body)) < 2 {
		t.Fatalf("/api/agents failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/tools?agent=claude", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/api/tools status=%d", resp.StatusCode)
	}
	tools := mustJSONSlice(t, body)
	if len(tools) == 0 || tools[0].(map[string]any)["tool"] != "Bash" {
		t.Fatalf("unexpected tools: %s", string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/models", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "claude-sonnet-4") {
		t.Fatalf("/api/models failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/workspaces", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "/home/user/proj") {
		t.Fatalf("/api/workspaces failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/insights?days=30", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/api/insights status=%d body=%s", resp.StatusCode, string(body))
	}
	ins := mustJSONMap(t, body)
	if int(ins["days"].(float64)) != 30 || len(ins["activity"].([]any)) != 30 || len(ins["agents"].([]any)) < 2 {
		t.Fatalf("unexpected insights payload: %s", string(body))
	}

	// /api/search combinations + compact + relaxed + fields + validation
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?q=ALPHA&agent=claude&role=assistant", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/api/search status=%d body=%s", resp.StatusCode, string(body))
	}
	sr := mustJSONMap(t, body)
	if int(sr["total"].(float64)) != 1 {
		t.Fatalf("expected 1 search hit, got %v", sr["total"])
	}
	hit := sr["items"].([]any)[0].(map[string]any)
	msgID := int64(hit["id"].(float64))

	// Invalid date -> 422
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?date_from=nope", nil, nil)
	if resp.StatusCode != 422 {
		t.Fatalf("invalid date_from status=%d want 422", resp.StatusCode)
	}
	// Relative date accepted
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?date_from=-30d&limit=3", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("relative date status=%d want 200", resp.StatusCode)
	}
	// Compact & relaxed search
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?q=ALPHA&agent=claude&compact=true", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("compact search status=%d", resp.StatusCode)
	}
	cItem := mustJSONMap(t, body)["items"].([]any)[0].(map[string]any)
	if _, hasLoc := cItem["locator"]; hasLoc {
		t.Fatalf("compact search item should not include locator: %v", cItem)
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?q=ALPHA+NOPE999&agent=claude&relaxed=true", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("relaxed search status=%d body=%s", resp.StatusCode, string(body))
	}
	rMap := mustJSONMap(t, body)
	if rMap["relaxed"] != "any" {
		t.Fatalf("expected relaxed='any', got %v", rMap["relaxed"])
	}

	// Fields=outputs vs fields=text
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?q=OUTFAR9d31&fields=outputs", nil, nil)
	if int(mustJSONMap(t, body)["total"].(float64)) < 1 {
		t.Fatalf("fields=outputs should match OUTFAR9d31: %s", string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/search?q=OUTFAR9d31&fields=text", nil, nil)
	if int(mustJSONMap(t, body)["total"].(float64)) != 0 {
		t.Fatalf("fields=text should not match tool output: %s", string(body))
	}

	// /api/sessions with cwd vs cwd_exact
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions?cwd=/home/user/proj", nil, nil)
	if int(mustJSONMap(t, body)["total"].(float64)) != 2 {
		t.Fatalf("prefix cwd expected 2 sessions: %s", string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions?cwd=/home/user/proj&cwd_exact=true", nil, nil)
	exactSess := mustJSONMap(t, body)
	if int(exactSess["total"].(float64)) != 1 {
		t.Fatalf("cwd_exact expected 1 session: %s", string(body))
	}

	// Session detail, stats, outline, messages, export
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("session detail status=%d body=%s", resp.StatusCode, string(body))
	}
	det := mustJSONMap(t, body)
	if det["cwd"] != "/home/user/proj" || det["storage"] != "live" || det["stats"] == nil {
		t.Fatalf("unexpected session detail: %v", det)
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain+"/stats?threshold=500", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("session stats status=%d body=%s", resp.StatusCode, string(body))
	}
	st := mustJSONMap(t, body)
	if int(st["cache_miss_threshold"].(float64)) != 500 || st["usage"] == nil {
		t.Fatalf("unexpected session stats: %v", st)
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain+"/outline?include_usage=false", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("outline status=%d body=%s", resp.StatusCode, string(body))
	}
	out := mustJSONMap(t, body)
	if out["agent"] != "claude" || out["usage"] != nil {
		t.Fatalf("unexpected outline: %s", string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+fmt.Sprintf("/api/sessions/claude/%s/messages?around=%d&context=1", sidMain, msgID), nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("messages around status=%d body=%s", resp.StatusCode, string(body))
	}
	mRes := mustJSONMap(t, body)
	ret := int(mRes["returned"].(float64))
	if ret < 1 || ret > 3 {
		t.Fatalf("expected 1..3 messages around hit, got %d", ret)
	}

	// Messages with parts=dialogue
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain+"/messages?parts=dialogue", nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["agent"] != "claude" {
		t.Fatalf("messages parts=dialogue failed: %d %s", resp.StatusCode, string(body))
	}

	// Export markdown with prefix + download header + parts=full
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain[:13]+"/export?format=md&parts=full&download=true", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("export md status=%d body=%s", resp.StatusCode, string(body))
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/markdown") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), "attachment;") ||
		resp.Header.Get("X-Sessiondex-Agent") != "claude" ||
		!strings.Contains(string(body), "OUTFAR9d31") {
		t.Fatalf("unexpected export md headers=%v body=%s", resp.Header, string(body))
	}

	// Export outline with auto agent & include_usage=false, plus jsonl
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/auto/"+sidMain[:13]+"/export?format=outline&include_usage=false", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "# Outline:") || strings.Contains(string(body), "**Usage**") {
		t.Fatalf("export outline failed: %d %s", resp.StatusCode, string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain+"/export?format=jsonl&parts=dialogue", nil, nil)
	if resp.StatusCode != 200 || len(strings.Split(strings.TrimSpace(string(body)), "\n")) < 2 {
		t.Fatalf("export jsonl failed: %d %s", resp.StatusCode, string(body))
	}

	// Export invalid format -> 422
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidMain+"/export?format=nope", nil, nil)
	if resp.StatusCode != 422 {
		t.Fatalf("invalid export format status=%d want 422", resp.StatusCode)
	}

	// Raw message read via GET /api/messages/{id}/raw and POST /api/messages/read
	resp, body = doReq(t, ts.Client(), http.MethodGet, fmt.Sprintf("%s/api/messages/%d/raw", ts.URL, msgID), nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "message") {
		t.Fatalf("GET /api/messages/{id}/raw failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/messages/read", map[string]any{
		"agent":   hit["agent"],
		"locator": hit["locator"],
	}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "message") {
		t.Fatalf("POST /api/messages/read failed: status=%d body=%s", resp.StatusCode, string(body))
	}
}

// -- 4. Config & Service Sync -------------------------------------------------

func TestConfigAndServiceSync(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.Token = ""
	srv := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, body := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/config", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/config status=%d body=%s", resp.StatusCode, string(body))
	}
	cMap := mustJSONMap(t, body)
	if cMap["service_status"] == nil || cMap["runtime"] == nil {
		t.Fatalf("missing service_status/runtime in /api/config: %v", cMap)
	}

	// Update config values via PUT /api/config
	resp, body = doReq(t, ts.Client(), http.MethodPut, ts.URL+"/api/config", map[string]any{
		"updates": map[string]any{
			"stats.large_cache_miss_tokens": 12345,
			"archive.compression_level":     5,
		},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("PUT /api/config status=%d body=%s", resp.StatusCode, string(body))
	}
	putRes := mustJSONMap(t, body)
	if len(putRes["updated"].([]any)) != 2 {
		t.Fatalf("expected 2 updated keys, got %v", putRes["updated"])
	}
	cfgInner := putRes["config"].(map[string]any)
	rt := cfgInner["runtime"].(map[string]any)
	if int(rt["cache_miss_threshold"].(float64)) != 12345 {
		t.Fatalf("live cache_miss_threshold not updated: %v", rt)
	}

	// POST /api/service/sync (skipped safely in test mode)
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/service/sync", map[string]any{"autostart": false}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/service/sync status=%d body=%s", resp.StatusCode, string(body))
	}
	ss := mustJSONMap(t, body)["service_sync"].(map[string]any)
	if ss["action"] != "skipped" {
		t.Fatalf("expected service sync skipped in test mode, got %v", ss)
	}
}

// -- 5. Sync & Async Scan + Scan Interval Zero --------------------------------

func TestScanSyncAsyncAndScanIntervalZero(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.ScanInterval = 0
	writeClaudeJSONL(t, cfg.Providers["claude"], "44444444-1111-1111-1111-111111111111", "SCAN", "/tmp/demo", 2*time.Hour)
	scanCfg(t, cfg)

	// ScanInterval=0 with WithStartBackgroundScan(true) must NOT spawn background scan loop
	srv := api.NewServer(cfg, api.WithStartBackgroundScan(true), api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Incremental scan (nothing changed)
	resp, body := doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/scan", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/scan status=%d body=%s", resp.StatusCode, string(body))
	}
	sc := mustJSONMap(t, body)
	if int(sc["messages_indexed"].(float64)) != 0 {
		t.Fatalf("expected 0 messages_indexed on unchanged incremental scan, got %v", sc["messages_indexed"])
	}

	// Async scan (wait=false)
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/health", nil, nil)
	beforeLast := int64(mustJSONMap(t, body)["last_scan"].(float64))

	time.Sleep(15 * time.Millisecond)
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/scan?wait=false&agent=claude", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/scan?wait=false status=%d body=%s", resp.StatusCode, string(body))
	}
	asyncRes := mustJSONMap(t, body)
	if asyncRes["started"] != true || asyncRes["already_running"] != false {
		t.Fatalf("unexpected async scan response: %v", asyncRes)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, hb := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/health", nil, nil)
		h := mustJSONMap(t, hb)
		if h["scanning"] == false && int64(h["last_scan"].(float64)) > beforeLast {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("async scan did not complete and advance last_scan")
}

// -- 6. Full Single & Batch Archive/Verify/Restore/Delete + Maintenance -------

func TestArchiveVerifyRestoreDeleteBatchAndMaintenance(t *testing.T) {
	cfg := makeTestConfig(t)
	archDir := cfg.ArchiveDir
	coldDir := filepath.Join(filepath.Dir(archDir), "cold")
	coldDetached := filepath.Join(filepath.Dir(archDir), "cold_detached")
	if _, err := archive.EnsureArchiveRoot(archDir, &archive.MountOptions{Label: "Main Archive", MountID: "main-api-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureArchiveRoot(coldDir, &archive.MountOptions{Label: "Cold Disk", Removable: true, MountID: "cold-api-1"}); err != nil {
		t.Fatal(err)
	}
	cfg.ArchiveMounts["cold"] = coldDir

	claudeDir := cfg.Providers["claude"]
	dshDir := cfg.Providers["dsh"]

	sidDel := "1010aaaa-1111-2222-3333-444455556666"
	sidVR := "2020bbbb-1111-2222-3333-444455556666"
	sidB1 := "3030cccc-1111-2222-3333-444455556666"
	sidB2 := "4040dddd-1111-2222-3333-444455556666"
	sidAct := "5050eeee-1111-2222-3333-444455556666"
	sidOff := "6060ffff-1111-2222-3333-444455556666"
	sidArt := "7070aaaa-1111-2222-3333-444455556666"

	fDel := writeClaudeJSONL(t, claudeDir, sidDel, "DELSINGLE", "/tmp/demo", 2*time.Hour)
	fVR := writeClaudeJSONL(t, claudeDir, sidVR, "VERIFYRESTORE", "/tmp/demo", 2*time.Hour)
	fB1 := writeClaudeJSONL(t, claudeDir, sidB1, "BATCHONE", "/tmp/demo", 2*time.Hour)
	fB2 := writeClaudeJSONL(t, claudeDir, sidB2, "BATCHTWO", "/tmp/demo", 2*time.Hour)
	fAct := writeClaudeJSONL(t, claudeDir, sidAct, "ACTIVEAPI", "/tmp/demo", 3*time.Second)

	// Add dsh upgrade backup cache for maintenance testing
	cacheDir := filepath.Join(dshDir, "backups", "upgrade-2026-10")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "sessions.tar"), bytes.Repeat([]byte("x"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	// Add bundle on cold mount + duplicate bundle on main & cold for dedup + artifact bundle
	if _, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{makeSampleCanonical("claude", sidOff, "COLDOFF")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	dupCanon := makeSampleCanonical("claude", "dup-api-sess-1", "DUPTOKEN")
	if _, err := archive.WriteBundle(archDir, "claude", []archive.CanonicalSessionInput{dupCanon}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{dupCanon}, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Bundle with raw artifact (including space in filename)
	if _, err := archive.WriteBundle(archDir, "claude", []archive.CanonicalSessionInput{makeSampleCanonical("claude", sidArt, "ARTTEST")}, []archive.RawEntry{
		{
			Relpath:  "notes/my note.txt",
			Category: "sidecar",
			Data:     []byte("hello archived artifact!"),
		},
	}, nil); err != nil {
		t.Fatal(err)
	}

	scanCfg(t, cfg)

	srv := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. /api/archives overview
	resp, body := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/archives", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/archives status=%d body=%s", resp.StatusCode, string(body))
	}
	arcInfo := mustJSONMap(t, body)
	if len(arcInfo["mounts"].([]any)) < 2 || int(arcInfo["archived_sessions"].(float64)) < 3 {
		t.Fatalf("unexpected /api/archives: %s", string(body))
	}

	// 2. Single delete-plan (GET & POST with short prefix)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp, body = doReq(t, ts.Client(), method, ts.URL+"/api/sessions/claude/"+sidDel[:8]+"/delete-plan", nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%s delete-plan status=%d body=%s", method, resp.StatusCode, string(body))
		}
		dp := mustJSONMap(t, body)
		if dp["eligible"] != true || dp["has_live"] != true || dp["has_archive"] != false {
			t.Fatalf("unexpected delete-plan: %v", dp)
		}
	}

	// 3. Active session DELETE returns 409 session_active
	resp, body = doReq(t, ts.Client(), http.MethodDelete, ts.URL+"/api/sessions/claude/"+sidAct, nil, nil)
	if resp.StatusCode != 409 || mustJSONMap(t, body)["error"] != "session_active" {
		t.Fatalf("expected 409 session_active, got %d %s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(fAct); err != nil {
		t.Fatalf("active session file should still exist")
	}

	// 4. Single DELETE removes live file & index row
	resp, body = doReq(t, ts.Client(), http.MethodDelete, ts.URL+"/api/sessions/claude/"+sidDel[:8], nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["ok"] != true || mustJSONMap(t, body)["live_deleted"] != true {
		t.Fatalf("single DELETE failed: %d %s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(fDel); !os.IsNotExist(err) {
		t.Fatalf("deleted live file still exists")
	}
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidDel, nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("deleted session should 404, got %d", resp.StatusCode)
	}

	// 5. Archive-plan (GET & POST) -> Archive(purge_source=true) -> Already-archived 409 -> Verify -> Restore-plan -> Restore -> Dual-resident delete(scope=archive)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp, body = doReq(t, ts.Client(), method, ts.URL+"/api/sessions/claude/"+sidVR+"/archive-plan", nil, nil)
		if resp.StatusCode != 200 || mustJSONMap(t, body)["eligible"] != true {
			t.Fatalf("%s archive-plan failed: %d %s", method, resp.StatusCode, string(body))
		}
	}

	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/archive", map[string]any{"purge_source": true}, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["ok"] != true || mustJSONMap(t, body)["storage"] != "archive" {
		t.Fatalf("archive failed: %d %s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(fVR); !os.IsNotExist(err) {
		t.Fatalf("purged source file still exists")
	}

	// Re-archiving returns 409 already_archived
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/archive", map[string]any{}, nil)
	if resp.StatusCode != 409 || mustJSONMap(t, body)["error"] != "already_archived" {
		t.Fatalf("expected 409 already_archived, got %d %s", resp.StatusCode, string(body))
	}

	// Verify archived bundle
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/verify", map[string]any{"deep": true}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("verify failed: %d %s", resp.StatusCode, string(body))
	}
	ver := mustJSONMap(t, body)
	if ver["ok"] != true || len(ver["bundle_sha256"].(string)) != 64 {
		t.Fatalf("unexpected verify payload: %v", ver)
	}

	// Restore-plan & restore
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidVR+"/restore-plan", nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["restorable"] != true || mustJSONMap(t, body)["has_live"] != false {
		t.Fatalf("restore-plan failed: %d %s", resp.StatusCode, string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/restore", map[string]any{"force": false}, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["ok"] != true {
		t.Fatalf("restore failed: %d %s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(fVR); err != nil {
		t.Fatalf("restored live file missing: %v", err)
	}

	// Second restore without force -> 409 target_exists
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/restore", map[string]any{"force": false}, nil)
	if resp.StatusCode != 409 || mustJSONMap(t, body)["error"] != "target_exists" {
		t.Fatalf("expected 409 target_exists on duplicate restore, got %d %s", resp.StatusCode, string(body))
	}

	// Dual-resident delete with scope="archive" keeps live file & restores storage="live"
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/delete", map[string]any{"scope": "archive"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("dual-resident archive delete failed: %d %s", resp.StatusCode, string(body))
	}
	dr := mustJSONMap(t, body)
	if dr["archive_deleted"] != true || dr["surviving_storage"] != "live" {
		t.Fatalf("unexpected dual-resident delete result: %v", dr)
	}
	if _, err := os.Stat(fVR); err != nil {
		t.Fatalf("live file should survive scope=archive delete")
	}
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidVR, nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["storage"] != "live" {
		t.Fatalf("expected surviving storage=live, got %d %s", resp.StatusCode, string(body))
	}

	// Verify live session returns 409 not_archived
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidVR+"/verify", nil, nil)
	if resp.StatusCode != 409 || mustJSONMap(t, body)["error"] != "not_archived" {
		t.Fatalf("expected 409 not_archived on live verify, got %d %s", resp.StatusCode, string(body))
	}

	// 6. Artifacts list & stream (with space in key + nosniff + inline vs attachment)
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidArt+"/artifacts", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET artifacts failed: %d %s", resp.StatusCode, string(body))
	}
	artList := mustJSONMap(t, body)["artifacts"].([]any)
	if len(artList) != 1 || !strings.HasPrefix(artList[0].(map[string]any)["mime"].(string), "text/plain") {
		t.Fatalf("unexpected artifacts list: %s", string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidArt+"/artifacts/notes/my%20note.txt", nil, nil)
	if resp.StatusCode != 200 || string(body) != "hello archived artifact!" {
		t.Fatalf("GET artifact content failed: %d %q", resp.StatusCode, string(body))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "inline;") {
		t.Fatalf("unexpected artifact headers: %v", resp.Header)
	}
	resp, _ = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/"+sidArt+"/artifacts/notes/my%20note.txt?download=true", nil, nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected attachment disposition on download=true: %v", resp.Header)
	}

	// Corrupt bundle -> 422 archive_corrupt on POST /verify
	artBundleGlob, _ := filepath.Glob(filepath.Join(archDir, "claude", "*", "*", "*"+sidArt[:8]+"*.sdx"))
	if len(artBundleGlob) == 1 {
		origBytes, err := os.ReadFile(artBundleGlob[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(artBundleGlob[0], []byte("not-a-valid-sdx-zip"), 0o644); err != nil {
			t.Fatal(err)
		}
		resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/claude/"+sidArt+"/verify", map[string]any{"deep": true}, nil)
		_ = os.WriteFile(artBundleGlob[0], origBytes, 0o644)
		if resp.StatusCode != 422 || mustJSONMap(t, body)["error"] != "archive_corrupt" {
			t.Fatalf("expected 422 archive_corrupt on tampered bundle, got %d %s", resp.StatusCode, string(body))
		}
	}

	// 7. Batch archive-plan, archive, delete-plan, delete
	batchRefs := []map[string]any{
		{"agent": "claude", "session_id": sidB1},
		{"agent": "claude", "session_id": sidB2},
		{"agent": "claude", "session_id": sidAct},
	}
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/batch/archive-plan", map[string]any{"sessions": batchRefs}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("batch archive-plan failed: %d %s", resp.StatusCode, string(body))
	}
	bap := mustJSONMap(t, body)
	if int(bap["tree_count"].(float64)) != 2 || len(bap["skipped_active"].([]any)) != 1 {
		t.Fatalf("unexpected batch archive-plan: %s", string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/batch/archive", map[string]any{
		"sessions":     batchRefs,
		"purge_source": false,
	}, nil)
	if resp.StatusCode != 200 || int(mustJSONMap(t, body)["archived_count"].(float64)) != 2 {
		t.Fatalf("batch archive failed: %d %s", resp.StatusCode, string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/batch/delete-plan", map[string]any{
		"sessions": batchRefs,
		"scope":    "all",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("batch delete-plan failed: %d %s", resp.StatusCode, string(body))
	}
	bdp := mustJSONMap(t, body)
	if int(bdp["tree_count"].(float64)) != 2 || bdp["has_dual_resident"] != true || len(bdp["skipped_active"].([]any)) != 1 {
		t.Fatalf("unexpected batch delete-plan: %s", string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/sessions/batch/delete", map[string]any{
		"sessions": batchRefs,
		"scope":    "all",
	}, nil)
	if resp.StatusCode != 200 || int(mustJSONMap(t, body)["deleted_count"].(float64)) != 2 {
		t.Fatalf("batch delete failed: %d %s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(fB1); !os.IsNotExist(err) {
		t.Fatalf("batch deleted fB1 still exists")
	}
	if _, err := os.Stat(fB2); !os.IsNotExist(err) {
		t.Fatalf("batch deleted fB2 still exists")
	}

	// 8. Maintenance: caches, clean, dedup, ledger, compact-index
	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/maintenance/caches", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("maintenance/caches failed: %d %s", resp.StatusCode, string(body))
	}
	cRes := mustJSONMap(t, body)
	if int(cRes["count"].(float64)) < 1 {
		t.Fatalf("expected >=1 cache advisory: %s", string(body))
	}
	cacheID := cRes["items"].([]any)[0].(map[string]any)["id"].(string)

	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/maintenance/caches/clean", map[string]any{"ids": []string{cacheID}}, nil)
	if resp.StatusCode != 200 || int(mustJSONMap(t, body)["cleaned_count"].(float64)) != 1 {
		t.Fatalf("maintenance/caches/clean failed: %d %s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Fatalf("cleaned cacheDir still exists")
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/maintenance/dedup", nil, nil)
	if resp.StatusCode != 200 || len(mustJSONMap(t, body)["exact_duplicates"].([]any)) != 1 {
		t.Fatalf("dedup preview failed: %d %s", resp.StatusCode, string(body))
	}
	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/maintenance/dedup", nil, nil)
	if resp.StatusCode != 200 || int(mustJSONMap(t, body)["removed_count"].(float64)) != 1 {
		t.Fatalf("dedup apply failed: %d %s", resp.StatusCode, string(body))
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/maintenance/ledger", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ledger failed: %d %s", resp.StatusCode, string(body))
	}
	ledItems := mustJSONMap(t, body)["items"].([]any)
	evSet := map[string]bool{}
	for _, it := range ledItems {
		evSet[it.(map[string]any)["event"].(string)] = true
	}
	for _, want := range []string{"archived", "restored", "bundle_deleted", "dedup_removed"} {
		if !evSet[want] {
			t.Fatalf("ledger missing expected event %q (have: %v)", want, evSet)
		}
	}

	resp, body = doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/maintenance/ledger?event=restored", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("filtered ledger failed: %d", resp.StatusCode)
	}
	for _, it := range mustJSONMap(t, body)["items"].([]any) {
		if it.(map[string]any)["event"] != "restored" {
			t.Fatalf("filtered ledger returned non-restored event: %v", it)
		}
	}

	resp, body = doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/maintenance/compact-index", nil, nil)
	if resp.StatusCode != 200 || mustJSONMap(t, body)["ok"] != true || int64(mustJSONMap(t, body)["size_after"].(float64)) <= 0 {
		t.Fatalf("compact-index failed: %d %s", resp.StatusCode, string(body))
	}

	// 9. Detach cold mount -> 503 archive_offline on read, delete, verify, restore, export, outline
	if err := os.Rename(coldDir, coldDetached); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(coldDetached, coldDir)

	offlineChecks := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/sessions/claude/" + sidOff + "/messages"},
		{http.MethodGet, "/api/sessions/claude/" + sidOff + "/outline"},
		{http.MethodGet, "/api/sessions/claude/" + sidOff + "/export"},
		{http.MethodGet, "/api/sessions/claude/" + sidOff + "/artifacts"},
		{http.MethodDelete, "/api/sessions/claude/" + sidOff},
		{http.MethodPost, "/api/sessions/claude/" + sidOff + "/verify"},
		{http.MethodGet, "/api/sessions/claude/" + sidOff + "/restore-plan"},
		{http.MethodPost, "/api/sessions/claude/" + sidOff + "/restore"},
	}
	for _, chk := range offlineChecks {
		resp, body = doReq(t, ts.Client(), chk.method, ts.URL+chk.path, nil, nil)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s %s on offline mount: status=%d want 503 body=%s", chk.method, chk.path, resp.StatusCode, string(body))
		}
		errObj := mustJSONMap(t, body)
		if errObj["error"] != "archive_offline" || errObj["mount_id"] != "cold-api-1" {
			t.Fatalf("%s %s unexpected offline payload: %v", chk.method, chk.path, errObj)
		}
	}
}

// -- 7. Relocated Session 410 vs Missing 404 ----------------------------------

func TestRelocatedSession410AndMissing404(t *testing.T) {
	cfg := makeTestConfig(t)
	if _, err := archive.EnsureArchiveRoot(cfg.ArchiveDir, &archive.MountOptions{Label: "Cloud Primary", MountID: "cloud-1"}); err != nil {
		t.Fatal(err)
	}
	if err := archive.RecordRelocationStub(cfg.ArchiveDir, archive.RelocationStub{
		Agent:         "claude",
		SessionID:     "relocated-sess-999",
		RootSessionID: "relocated-sess-999",
		BatchID:       "tx-1",
		DestLabel:     "home-workstation",
		MountID:       "pc-ssd-1",
		MovedAt:       1798689600000,
		Relpath:       "claude/2026/12/x.sdx",
	}); err != nil {
		t.Fatal(err)
	}
	scanCfg(t, cfg)

	srv := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, suffix := range []string{"", "/stats", "/outline", "/messages", "/export", "/artifacts"} {
		resp, body := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/relocated-sess-999"+suffix, nil, nil)
		if resp.StatusCode != http.StatusGone {
			t.Fatalf("relocated GET %s status=%d want 410 body=%s", suffix, resp.StatusCode, string(body))
		}
		m := mustJSONMap(t, body)
		if m["error"] != "session_relocated" {
			t.Fatalf("unexpected 410 payload: %v", m)
		}
		rel := m["relocated"].(map[string]any)
		if rel["dest_label"] != "home-workstation" {
			t.Fatalf("unexpected relocated metadata: %v", rel)
		}
	}

	// Truly missing session -> 404
	resp, _ := doReq(t, ts.Client(), http.MethodGet, ts.URL+"/api/sessions/claude/does-not-exist-xyz", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing session status=%d want 404", resp.StatusCode)
	}
}

// -- 8. Mounted /mcp Streamable HTTP & ListenAndServe Lifecycle ---------------

func TestMountedMCPAndListenAndServeLifecycle(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.Port = 0
	writeClaudeJSONL(t, cfg.Providers["claude"], "88888888-1111-1111-1111-111111111111", "MCPHTTP", "/tmp/mcp-proj", 2*time.Hour)
	scanCfg(t, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- api.ListenAndServe(ctx, cfg, api.ServeOptions{
			Host:       "127.0.0.1",
			Port:       0,
			WebEnabled: true,
			NoScan:     true,
			OnListen: func(addr string) {
				addrCh <- addr
			},
		})
	}()

	var boundAddr string
	select {
	case boundAddr = <-addrCh:
	case err := <-errCh:
		t.Fatalf("ListenAndServe exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for ListenAndServe")
	}

	baseURL := "http://" + boundAddr
	client := &http.Client{Timeout: 5 * time.Second}

	// Verify server.json written by ListenAndServe
	st := daemon.ReadServerState(cfg)
	if st == nil || st.PID != os.Getpid() || st.WebEnabled != true {
		t.Fatalf("expected active server.json for pid %d, got %+v", os.Getpid(), st)
	}

	// Verify REST + Web UI reachable
	resp, body := doReq(t, client, http.MethodGet, baseURL+"/api/health", nil, nil)
	if resp.StatusCode != 200 || int(mustJSONMap(t, body)["sessions"].(float64)) < 1 {
		t.Fatalf("live ListenAndServe health failed: %d %s", resp.StatusCode, string(body))
	}

	// Connect real MCP Streamable HTTP client to /mcp
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "api-test-client", Version: "1.0.0"}, nil)
	mcpSession, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: client,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Streamable HTTP connect failed: %v", err)
	}
	toolRes, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_sessions",
		Arguments: map[string]any{"query": "MCPHTTP"},
	})
	if err != nil {
		t.Fatalf("MCP CallTool(search_sessions) failed: %v", err)
	}
	if toolRes.IsError || len(toolRes.Content) == 0 {
		t.Fatalf("unexpected MCP tool result: %+v", toolRes)
	}
	tc, ok := toolRes.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, "88888888-1111-1111-1111-111111111111") {
		t.Fatalf("MCP search_sessions output missing session: %+v", toolRes.Content)
	}
	_ = mcpSession.Close()

	// Cancel context -> graceful shutdown & server.json cleared
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ListenAndServe returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for ListenAndServe shutdown")
	}

	if _, err := os.Stat(daemon.StatePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("server.json was not cleared on shutdown")
	}
}
