package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/windviki/sessiondex/internal/cli"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	name := "sessiondex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	build := exec.Command("go", "build", "-tags", "sqlite_fts5", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=1")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}
	return bin
}

func isolatedEnv(fakeHome string) []string {
	provRoot := filepath.Join(fakeHome, "providers")
	return append(os.Environ(),
		"SESSIONDEX_FAKE_HOME="+fakeHome,
		"SESSIONDEX_CONFIG="+filepath.Join(fakeHome, "config.toml"),
		"SESSIONDEX_CACHE_DIR="+filepath.Join(fakeHome, "cache"),
		"SESSIONDEX_INDEX="+filepath.Join(fakeHome, "cache", "index.sqlite"),
		"SESSIONDEX_ARCHIVE_DIR="+filepath.Join(fakeHome, "archive"),
		"SESSIONDEX_PROVIDERS_DIR="+provRoot,
		"SESSIONDEX_NO_SERVICE_SYNC=1",
	)
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func writeSampleClaudeSession(t *testing.T, claudeDir, sid, token string) {
	t.Helper()
	p := filepath.Join(claudeDir, "projects", "-tmp-e2e", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-1 * time.Hour).UTC()
	lines := []map[string]any{
		{
			"type":      "user",
			"timestamp": now.Format(time.RFC3339),
			"cwd":       "/tmp/e2e-proj",
			"message":   map[string]any{"role": "user", "content": "Please verify " + token},
		},
		{
			"type":      "assistant",
			"timestamp": now.Add(time.Minute).Format(time.RFC3339),
			"cwd":       "/tmp/e2e-proj",
			"message": map[string]any{
				"id":    "msg_e2e_1",
				"role":  "assistant",
				"model": "claude-sonnet-4",
				"content": []map[string]any{
					{"type": "text", "text": "Confirmed " + token + " end-to-end."},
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
}

func TestMainBinaryVersionAndMCPStdio(t *testing.T) {
	bin := buildTestBinary(t)
	fakeHome := t.TempDir()
	env := isolatedEnv(fakeHome)

	// 1. Fast `version` with zero index creation
	cmd := exec.Command(bin, "version")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sessiondex version failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "sessiondex "+model.Version) {
		t.Fatalf("unexpected version output: %q", string(out))
	}
	if _, err := os.Stat(filepath.Join(fakeHome, "cache", "index.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("version must not open or create index.sqlite")
	}

	// 2. Real MCP stdio JSON-RPC handshake + tools/list via official go-sdk CommandTransport
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mcpCmd := exec.CommandContext(ctx, bin, "mcp")
	mcpCmd.Env = env
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-stdio-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: mcpCmd}, nil)
	if err != nil {
		t.Fatalf("MCP stdio connect failed: %v", err)
	}
	defer session.Close()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("MCP stdio ListTools failed: %v", err)
	}
	if len(toolsRes.Tools) < 8 {
		t.Fatalf("expected >=8 MCP tools over stdio, got %d", len(toolsRes.Tools))
	}
}

func TestMainBinaryServeHTTPWebAndMCP(t *testing.T) {
	bin := buildTestBinary(t)
	fakeHome := t.TempDir()
	env := isolatedEnv(fakeHome)

	sid := "e2e00001-1111-2222-3333-444455556666"
	writeSampleClaudeSession(t, filepath.Join(fakeHome, "providers", "claude"), sid, "E2EBINARY")

	// Scan synthetic store using the compiled binary
	scanCmd := exec.Command(bin, "scan", "--json")
	scanCmd.Env = env
	if out, err := scanCmd.CombinedOutput(); err != nil {
		t.Fatalf("sessiondex scan failed: %v\n%s", err, string(out))
	}

	// Launch `sessiondex serve --host 127.0.0.1 --port <ephemeral> --no-scan --web`
	port := freeTCPPort(t)
	serveCmd := exec.Command(bin, "serve", "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port), "--no-scan", "--web")
	serveCmd.Env = env
	var stderrBuf bytes.Buffer
	serveCmd.Stderr = &stderrBuf
	if err := serveCmd.Start(); err != nil {
		t.Fatalf("start sessiondex serve: %v", err)
	}
	defer func() {
		if serveCmd.Process != nil {
			if runtime.GOOS == "windows" {
				_ = serveCmd.Process.Kill()
			} else {
				_ = serveCmd.Process.Signal(syscall.SIGTERM)
			}
			done := make(chan error, 1)
			go func() { done <- serveCmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = serveCmd.Process.Kill()
				<-done
			}
		}
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}

	// Wait until /api/health responds
	ready := false
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := httpClient.Get(baseURL + "/api/health")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("sessiondex serve did not become ready at %s\nstderr:\n%s", baseURL, stderrBuf.String())
	}

	getJSON := func(path string) (int, []byte) {
		resp, err := httpClient.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return resp.StatusCode, b
	}

	// 1. Embedded Web UI at GET /
	status, htmlBytes := getJSON("/")
	if status != 200 || !strings.Contains(string(htmlBytes), "./api/health") {
		t.Fatalf("GET / failed: status=%d len=%d", status, len(htmlBytes))
	}

	// 2. GET /api/health and /api/status
	for _, p := range []string{"/api/health", "/api/status"} {
		st, body := getJSON(p)
		if st != 200 {
			t.Fatalf("GET %s status=%d body=%s", p, st, string(body))
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("decode %s: %v", p, err)
		}
		if m["web_enabled"] != true || int(m["sessions"].(float64)) < 1 {
			t.Fatalf("unexpected %s payload: %s", p, string(body))
		}
	}

	// 3. GET /api/agents and /api/search
	st, agentsBody := getJSON("/api/agents")
	if st != 200 || !strings.Contains(string(agentsBody), `"claude"`) {
		t.Fatalf("GET /api/agents failed: status=%d body=%s", st, string(agentsBody))
	}
	st, searchBody := getJSON("/api/search?q=E2EBINARY")
	if st != 200 {
		t.Fatalf("GET /api/search failed: status=%d body=%s", st, string(searchBody))
	}
	var sr map[string]any
	if err := json.Unmarshal(searchBody, &sr); err != nil || int(sr["total"].(float64)) < 1 {
		t.Fatalf("unexpected /api/search response: %s", string(searchBody))
	}

	// 4. Live Streamable HTTP /mcp JSON-RPC initialize + tools/list + tool call
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-http-client", Version: "1.0"}, nil)
	mcpSess, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Streamable HTTP connect failed: %v", err)
	}
	defer mcpSess.Close()

	toolsRes, err := mcpSess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("MCP HTTP ListTools failed: %v", err)
	}
	if len(toolsRes.Tools) < 8 {
		t.Fatalf("expected >=8 MCP tools over HTTP, got %d", len(toolsRes.Tools))
	}
	callRes, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_sessions",
		Arguments: map[string]any{"q": "E2EBINARY"},
	})
	if err != nil || callRes.IsError || len(callRes.Content) == 0 {
		t.Fatalf("MCP HTTP search_sessions failed: err=%v res=%+v", err, callRes)
	}
	tc, ok := callRes.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, sid) {
		t.Fatalf("MCP HTTP search_sessions missing %s: %+v", sid, callRes.Content)
	}
}

func TestWireDefaultServeFunc(t *testing.T) {
	orig := cli.DefaultServeFunc
	t.Cleanup(func() { cli.DefaultServeFunc = orig })
	cli.DefaultServeFunc = nil
	wireDefaultServeFunc()
	if cli.DefaultServeFunc == nil {
		t.Fatal("wireDefaultServeFunc did not register cli.DefaultServeFunc")
	}
	dir := t.TempDir()
	port := freeTCPPort(t)
	cfg := &config.Config{
		CacheDir:   filepath.Join(dir, "cache"),
		IndexPath:  filepath.Join(dir, "cache", "index.sqlite"),
		Host:       "127.0.0.1",
		Port:       port,
		WebEnabled: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- cli.DefaultServeFunc(ctx, cfg, cli.ServeOptions{
			Host:       "127.0.0.1",
			Port:       port,
			WebEnabled: true,
			NoScan:     true,
		})
	}()
	// Wait briefly for server readiness then cancel gracefully
	client := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	deadline := time.Now().Add(3 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", port))
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("DefaultServeFunc returned error: %v", err)
	}
	if !ready {
		t.Fatal("wired server did not become healthy before timeout")
	}
}

// Covers test_windows.py::test_cli_json_pipe_is_utf8_under_legacy_locale:
// piped --json CLI stdout is always valid UTF-8 with CJK characters intact.
func TestMainBinaryJSONPipeUTF8(t *testing.T) {
	bin := buildTestBinary(t)
	fakeHome := t.TempDir()
	env := append(isolatedEnv(fakeHome), "LC_ALL=C", "LANG=C")

	sid := "e2e00002-1111-2222-3333-444455556666"
	writeSampleClaudeSession(t, filepath.Join(fakeHome, "providers", "claude"), sid, "中文管道UTF8测试")

	scanCmd := exec.Command(bin, "scan", "--quiet")
	scanCmd.Env = env
	if out, err := scanCmd.CombinedOutput(); err != nil {
		t.Fatalf("scan failed: %v\n%s", err, string(out))
	}

	srchCmd := exec.Command(bin, "search", "中文管道UTF8测试", "--agent", "claude", "--json")
	srchCmd.Env = env
	out, err := srchCmd.Output()
	if err != nil {
		t.Fatalf("piped search --json failed: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("piped JSON invalid UTF-8/JSON: %v\n%s", err, string(out))
	}
	if total, _ := body["total"].(float64); total < 1 {
		t.Fatalf("expected >=1 hit for CJK UTF-8 query, got %#v", body)
	}
}
