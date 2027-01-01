package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/mcpserver"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/service"
)

func seedMCPEnv(t *testing.T) (*config.Config, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	primaryArch := filepath.Join(dir, "archive-primary")
	coldArch := filepath.Join(dir, "archive-cold")

	// Live Claude session (multi-turn, reminder, injected user row, long output)
	proj := filepath.Join(claudeDir, "projects", "-home-user-proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(proj, "claude-mcp-1.jsonl")
	lines := []string{
		`{"type":"user","uuid":"u1","sessionId":"claude-mcp-1","timestamp":"2026-10-20T10:00:00.000Z","cwd":"/home/user/proj","message":{"role":"user","content":"帮我优化 ch011 模块的启动速度"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"claude-mcp-1","timestamp":"2026-10-20T10:01:00.000Z","cwd":"/home/user/proj","message":{"role":"assistant","model":"claude-test-1","usage":{"input_tokens":1000,"cache_read_input_tokens":4000,"output_tokens":200},"content":[{"type":"thinking","thinking":"先查看启动链路"},{"type":"text","text":"优化完成"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"pytest -q"}}]}}`,
		`{"type":"user","uuid":"u2","sessionId":"claude-mcp-1","timestamp":"2026-10-20T10:01:05.000Z","cwd":"/home/user/proj","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"` + strings.Repeat("x", 1500) + ` OUTFAR9d31"}]}}`,
		`{"type":"user","uuid":"u3","sessionId":"claude-mcp-1","timestamp":"2026-10-20T10:02:00.000Z","cwd":"/home/user/proj","message":{"role":"user","content":"# Environment\nYou have been invoked in the following environment: INJECTEDMARKER"}}`,
	}
	if err := os.WriteFile(claudeFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Primary online archive + removable cold archive + relocated stub
	_, err := archive.EnsureArchiveRoot(primaryArch, &archive.MountOptions{Label: "MCP Primary", MountID: "mcp-pri-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.WriteBundle(primaryArch, "claude", []archive.CanonicalSessionInput{{
		Meta: model.SessionMeta{Agent: "claude", SessionID: "mcp-arch-1", Title: "MCP Archived Hot", FirstTS: 1700000001000, LastTS: 1700000002000},
		Messages: []model.MessageRecord{
			{Agent: "claude", SessionID: "mcp-arch-1", TSMs: 1700000001000, Role: "user", Text: "MCPHOTKEY501 " + strings.Repeat("d", 2500) + " DEEPARCHTAIL772"},
			{Agent: "claude", SessionID: "mcp-arch-1", TSMs: 1700000002000, Role: "assistant", Model: "mcp-arch-model", Text: "done MCPHOTKEY501"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.EnsureArchiveRoot(coldArch, &archive.MountOptions{Label: "MCP Cold USB", MountID: "mcp-cold-2", Removable: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.WriteBundle(coldArch, "claude", []archive.CanonicalSessionInput{{
		Meta: model.SessionMeta{Agent: "claude", SessionID: "mcp-arch-cold-2", Title: "MCP Archived Cold", FirstTS: 1700000001000, LastTS: 1700000002000},
		Messages: []model.MessageRecord{
			{Agent: "claude", SessionID: "mcp-arch-cold-2", TSMs: 1700000001000, Role: "user", Text: "MCPCOLDKEY502"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = archive.RecordRelocationStub(primaryArch, archive.RelocationStub{
		Agent: "claude", SessionID: "mcp-relocated-99", DestLabel: "Home NAS Archive", MountID: "nas-01", MovedAt: 1798689600000,
	})

	cfg := &config.Config{
		IndexPath:     filepath.Join(dir, "index.sqlite"),
		CacheDir:      filepath.Join(dir, "cache"),
		Host:          "127.0.0.1",
		Port:          8765,
		ArchiveDir:    primaryArch,
		ArchiveMounts: map[string]string{"cold": coldArch},
		Providers: map[string]string{
			"claude":      claudeDir,
			"zcode":       filepath.Join(dir, "missing-zcode.sqlite"),
			"kimi":        filepath.Join(dir, "missing-kimi"),
			"dsh":         filepath.Join(dir, "missing-dsh"),
			"qoder":       filepath.Join(dir, "missing-qoder"),
			"opencode":    filepath.Join(dir, "missing-opencode.db"),
			"antigravity": filepath.Join(dir, "missing-agy"),
			"copilot":     filepath.Join(dir, "missing-copilot"),
		},
		ClaudeDir:          claudeDir,
		CacheMissThreshold: 20000,
	}

	if _, err := scanner.ScanConfig(cfg, scanner.ScanOptions{}); err != nil {
		t.Fatalf("ScanConfig: %v", err)
	}
	return cfg, map[string]string{
		"dir":          dir,
		"claude_file":  claudeFile,
		"primary_arch": primaryArch,
		"cold_arch":    coldArch,
	}
}

func connectInMemory(t *testing.T, srv *mcpserver.Server) (*mcp.ClientSession, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	clientT, serverT := mcp.NewInMemoryTransports()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.MCPServer().Run(ctx, serverT)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		cancel()
		t.Fatalf("client.Connect: %v", err)
	}
	cleanup := func() {
		_ = cs.Close()
		cancel()
		<-errCh
	}
	return cs, cleanup
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func callToolText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res := callTool(t, cs, name, args)
	if res.StructuredContent != nil {
		t.Fatalf("CallTool(%s) returned non-nil StructuredContent (must be nil to avoid duplicate rendering)", name)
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

func TestMCPToolsListedHiddenAliasesAndNoStructuredContent(t *testing.T) {
	cfg, _ := seedMCPEnv(t)
	srv := mcpserver.NewServer(cfg)
	cs, cleanup := connectInMemory(t, srv)
	defer cleanup()

	// Exact 8 advertised tools
	listRes, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotNames := make([]string, len(listRes.Tools))
	for i, tool := range listRes.Tools {
		gotNames[i] = tool.Name
	}
	sort.Strings(gotNames)
	wantNames := []string{
		"ensure_service",
		"list_agents",
		"list_models",
		"list_sessions",
		"list_tools",
		"read_session",
		"refresh_index",
		"search_sessions",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("ListTools = %v, want %v", gotNames, wantNames)
	}

	// Hidden aliases remain callable via tools/call and ignore legacy extra args
	outline := callToolText(t, cs, "export_session", map[string]any{
		"agent": "claude", "session_id": "claude-mcp-1", "format": "outline",
	})
	if !strings.Contains(outline, "# Outline:") {
		t.Fatalf("export_session alias outline = %q", outline)
	}
	legacy := callToolText(t, cs, "get_session_messages", map[string]any{
		"agent": "claude", "session_id": "claude-mcp-1", "limit": 1, "include_raw": true,
	})
	if !strings.Contains(legacy, "claude-mcp-1") {
		t.Fatalf("get_session_messages alias = %q", legacy)
	}

	// Enum validation rejects invalid values cleanly
	badRole := callTool(t, cs, "search_sessions", map[string]any{"role": "system"})
	if !badRole.IsError {
		t.Fatalf("expected IsError=true for invalid role enum, got %+v", badRole)
	}
}

func TestMCPSearchReadArchiveOfflineRelocatedAndFileExport(t *testing.T) {
	cfg, paths := seedMCPEnv(t)
	srv := mcpserver.NewServer(cfg)
	cs, cleanup := connectInMemory(t, srv)
	defer cleanup()

	// 1. Compact search default (plain snippet, index envelope, excludes injected rows)
	rawSearch := callToolText(t, cs, "search_sessions", map[string]any{"q": "ch011"})
	var sr map[string]any
	if err := json.Unmarshal([]byte(rawSearch), &sr); err != nil {
		t.Fatalf("unmarshal search_sessions: %v (%s)", err, rawSearch)
	}
	if sr["total"] != float64(1) {
		t.Fatalf("search_sessions ch011 total = %v", sr["total"])
	}
	items := sr["items"].([]any)
	first := items[0].(map[string]any)
	if strings.Contains(first["snippet"].(string), "<mark>") || !strings.Contains(first["snippet"].(string), "**ch011**") {
		t.Fatalf("compact snippet should use **bold**, got %q", first["snippet"])
	}
	if _, hasAge := sr["index"].(map[string]any)["age_s"]; !hasAge {
		t.Fatalf("expected index.age_s in search_sessions: %v", sr["index"])
	}

	// Verbose search retains <mark> and full fields
	rawVerbose := callToolText(t, cs, "search_sessions", map[string]any{"q": "ch011", "verbose": true})
	var vr map[string]any
	_ = json.Unmarshal([]byte(rawVerbose), &vr)
	vItem := vr["items"].([]any)[0].(map[string]any)
	if !strings.Contains(vItem["snippet"].(string), "<mark>") || vItem["locator"] == nil {
		t.Fatalf("verbose row missing <mark> or locator: %v", vItem)
	}

	// Field-scoped search into deep tool output
	rawOut := callToolText(t, cs, "search_sessions", map[string]any{"q": "OUTFAR9d31", "fields": "outputs"})
	var outRes map[string]any
	_ = json.Unmarshal([]byte(rawOut), &outRes)
	if outRes["total"] != float64(1) {
		t.Fatalf("fields=outputs OUTFAR9d31 = %v", outRes)
	}

	// Harness-injected rows excluded by default, included when include_injected=true
	var injOff, injOn map[string]any
	_ = json.Unmarshal([]byte(callToolText(t, cs, "search_sessions", map[string]any{"q": "INJECTEDMARKER"})), &injOff)
	_ = json.Unmarshal([]byte(callToolText(t, cs, "search_sessions", map[string]any{"q": "INJECTEDMARKER", "include_injected": true})), &injOn)
	if injOff["total"] != float64(0) || injOn["total"] != float64(1) {
		t.Fatalf("injected filtering failed: off=%v on=%v", injOff, injOn)
	}

	// 2. Archive storage filtering + deep archived snippet
	var archHits map[string]any
	_ = json.Unmarshal([]byte(callToolText(t, cs, "search_sessions", map[string]any{"q": "DEEPARCHTAIL772", "storage": "archived"})), &archHits)
	if archHits["total"] != float64(1) {
		t.Fatalf("archived deep hit = %v", archHits)
	}
	aItem := archHits["items"].([]any)[0].(map[string]any)
	if aItem["storage"] != "archive" || !strings.Contains(aItem["snippet"].(string), "**DEEPARCHTAIL772**") {
		t.Fatalf("archived compact item = %v", aItem)
	}

	// list_sessions, list_agents, list_tools, list_models
	var ls map[string]any
	_ = json.Unmarshal([]byte(callToolText(t, cs, "list_sessions", map[string]any{"storage": "archived"})), &ls)
	if ls["total"] != float64(2) {
		t.Fatalf("list_sessions archived = %v", ls)
	}
	var models []map[string]any
	_ = json.Unmarshal([]byte(callToolText(t, cs, "list_models", map[string]any{"storage": "archived"})), &models)
	if len(models) != 1 || models[0]["model"] != "mcp-arch-model" {
		t.Fatalf("list_models archived = %v", models)
	}
	var tools []map[string]any
	_ = json.Unmarshal([]byte(callToolText(t, cs, "list_tools", map[string]any{"agent": "claude"})), &tools)
	if len(tools) == 0 || tools[0]["tool"] != "Bash" {
		t.Fatalf("list_tools claude = %v", tools)
	}

	// 3. read_session: default strip_reminders=true, include_usage=false, auto agent, file output_path
	md := callToolText(t, cs, "read_session", map[string]any{"session_id": "claude-mcp-1", "format": "dialogue"})
	if !strings.Contains(md, "优化完成") || strings.Contains(md, "INJECTEDMARKER") || strings.Contains(md, "**Usage**") {
		t.Fatalf("read_session defaults unexpected: %s", md)
	}
	outFile := filepath.Join(paths["dir"], "export.md")
	manifestRaw := callToolText(t, cs, "read_session", map[string]any{
		"session_id":  "mcp-arch-1",
		"output_path": outFile,
	})
	var manifest map[string]any
	if err := json.Unmarshal([]byte(manifestRaw), &manifest); err != nil {
		t.Fatalf("file export manifest JSON error: %v (%s)", err, manifestRaw)
	}
	if _, hasContent := manifest["content"]; hasContent {
		t.Fatalf("file export manifest must not include inline content: %v", manifest)
	}
	if data, err := os.ReadFile(outFile); err != nil || !strings.Contains(string(data), "DEEPARCHTAIL772") {
		t.Fatalf("exported file missing content: err=%v", err)
	}

	// 4. Relocated ledger stub surfaces cleanly on read_session
	relRaw := callToolText(t, cs, "read_session", map[string]any{"agent": "claude", "session_id": "mcp-relocated-99"})
	var relBody map[string]any
	_ = json.Unmarshal([]byte(relRaw), &relBody)
	if relBody["relocated"] == nil || !strings.Contains(relBody["hint"].(string), "Home NAS Archive") {
		t.Fatalf("expected relocated stub hint: %v", relBody)
	}

	// 5. Offline removable mount returns graceful structured archive_offline JSON
	coldDetached := paths["cold_arch"] + "-detached"
	if err := os.Rename(paths["cold_arch"], coldDetached); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(coldDetached, paths["cold_arch"]) }()

	offRaw := callToolText(t, cs, "read_session", map[string]any{"agent": "claude", "session_id": "mcp-arch-cold-2"})
	var offBody map[string]any
	if err := json.Unmarshal([]byte(offRaw), &offBody); err != nil {
		t.Fatalf("offline JSON parse: %v (%s)", err, offRaw)
	}
	if offBody["error"] != "archive_offline" || offBody["mount_id"] != "mcp-cold-2" || !strings.Contains(strings.ToLower(offBody["hint"].(string)), "offline") {
		t.Fatalf("unexpected archive_offline payload: %v", offBody)
	}
}

func TestMCPRefreshViaServiceEnsureServiceStreamableHTTPAndFormatJSON(t *testing.T) {
	cfg, _ := seedMCPEnv(t)

	// Mock local daemon for refresh_index service delegation (including 409 already_running)
	var scanHits atomic.Int32
	var lastScan atomic.Int64
	lastScan.Store(1000)
	mockDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":    "ok",
				"scanning":  false,
				"last_scan": lastScan.Load(),
				"sessions":  3,
				"messages":  7,
			})
		case "/api/scan":
			scanHits.Add(1)
			lastScan.Store(time.Now().UnixMilli())
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "scan already running"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockDaemon.Close()

	// Write fake server.json pointing at mockDaemon with current PID (alive!)
	statePath := daemon.StatePath(cfg)
	_ = os.MkdirAll(filepath.Dir(statePath), 0o755)
	stateBytes, _ := json.Marshal(daemon.ServerState{
		PID:        os.Getpid(),
		Host:       "127.0.0.1",
		Port:       8765,
		WebEnabled: true,
		URL:        mockDaemon.URL,
		StartedAt:  float64(time.Now().Unix()),
	})
	if err := os.WriteFile(statePath, stateBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var ensureCalled bool
	var ensureStartArg bool
	srv := mcpserver.NewServer(
		cfg,
		mcpserver.WithHTTPClient(mockDaemon.Client()),
		mcpserver.WithEnsureServiceFunc(func(_ *config.Config, start bool) (service.ServiceStatus, error) {
			ensureCalled = true
			ensureStartArg = start
			return service.ServiceStatus{Running: true, URL: mockDaemon.URL}, nil
		}),
	)

	// Verify Streamable HTTP transport mounted at /mcp using real httptest.Server + MCP Client!
	mux := http.NewServeMux()
	mux.Handle("/mcp", srv.HTTPHandler())
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "http-test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   httpSrv.URL + "/mcp",
		HTTPClient: httpSrv.Client(),
	}, nil)
	if err != nil {
		t.Fatalf("StreamableClientTransport.Connect: %v", err)
	}
	defer cs.Close()

	// refresh_index delegates to mockDaemon and handles 409 cleanly
	refRaw := callToolText(t, cs, "refresh_index", map[string]any{"wait_seconds": 2})
	var ref map[string]any
	if err := json.Unmarshal([]byte(refRaw), &ref); err != nil {
		t.Fatalf("unmarshal refresh_index: %v (%s)", err, refRaw)
	}
	if ref["mode"] != "service" || ref["already_running"] != true || ref["done"] != true || scanHits.Load() != 1 {
		t.Fatalf("unexpected service refresh_index result: %v (hits=%d)", ref, scanHits.Load())
	}

	// ensure_service tool
	ensRaw := callToolText(t, cs, "ensure_service", map[string]any{"start": false})
	if !ensureCalled || ensureStartArg != false || !strings.Contains(ensRaw, `"running":true`) {
		t.Fatalf("ensure_service = %q (called=%v start=%v)", ensRaw, ensureCalled, ensureStartArg)
	}

	// FormatJSON one-row-per-line guarantee for >1800 char payloads
	bigItems := make([]map[string]any, 25)
	for i := range bigItems {
		bigItems[i] = map[string]any{"id": i, "snippet": strings.Repeat("abcde ", 20)}
	}
	formatted := mcpserver.FormatJSON(map[string]any{"total": 25, "items": bigItems})
	if strings.Count(formatted, "\n") < 25 {
		t.Fatalf("expected one-row-per-line JSON, got %d newlines", strings.Count(formatted, "\n"))
	}
	var roundtrip map[string]any
	if err := json.Unmarshal([]byte(formatted), &roundtrip); err != nil || roundtrip["total"] != float64(25) {
		t.Fatalf("FormatJSON produced invalid JSON: %v", err)
	}
}
