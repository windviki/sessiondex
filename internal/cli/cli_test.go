package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/cli"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/model"
)

// ---------------------------------------------------------------------------
// Test Harness & Synthetic Fixtures (strictly isolated via t.TempDir())
// ---------------------------------------------------------------------------

type cliEnv struct {
	root       string
	fakeHome   string
	configFile string
	cacheDir   string
	indexPath  string
	archiveDir string
	providers  string
	claudeDir  string
	qoderDir   string
	dshDir     string
	kimiDir    string
}

var clearEnvVars = []string{
	"SESSIONDEX_FAKE_HOME",
	"SESSIONDEX_CONFIG",
	"SESSIONDEX_HOST",
	"SESSIONDEX_PORT",
	"SESSIONDEX_TOKEN",
	"SESSIONDEX_SCAN_INTERVAL",
	"SESSIONDEX_WEB",
	"SESSIONDEX_AUTOSTART",
	"SESSIONDEX_CACHE_MISS_THRESHOLD",
	"SESSIONDEX_CACHE_DIR",
	"SESSIONDEX_INDEX",
	"SESSIONDEX_PROVIDERS_DIR",
	"SESSIONDEX_CLAUDE_DIR",
	"SESSIONDEX_ZCODE_DB",
	"SESSIONDEX_KIMI_DIR",
	"SESSIONDEX_DSH_DIR",
	"SESSIONDEX_QODER_DIR",
	"SESSIONDEX_OPENCODE_DB",
	"SESSIONDEX_ANTIGRAVITY_DIR",
	"SESSIONDEX_COPILOT_DIR",
	"SESSIONDEX_ARCHIVE_DIR",
	"SESSIONDEX_ARCHIVE_MOUNTS",
	"SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB",
	"SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS",
	"SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS",
	"SESSIONDEX_NO_SERVICE_SYNC",
	"NO_COLOR",
}

func newIsolatedEnv(t *testing.T) *cliEnv {
	t.Helper()
	for _, k := range clearEnvVars {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	e := &cliEnv{
		root:       root,
		fakeHome:   filepath.Join(root, "home"),
		configFile: filepath.Join(root, "config.toml"),
		cacheDir:   filepath.Join(root, "cache"),
		indexPath:  filepath.Join(root, "cache", "index.sqlite"),
		archiveDir: filepath.Join(root, "archive"),
		providers:  filepath.Join(root, "providers"),
	}
	e.claudeDir = filepath.Join(e.providers, "claude")
	e.qoderDir = filepath.Join(e.providers, "qoder")
	e.dshDir = filepath.Join(e.providers, "dsh")
	e.kimiDir = filepath.Join(e.providers, "kimi")

	for _, d := range []string{e.fakeHome, e.cacheDir, e.claudeDir, e.qoderDir, e.dshDir, e.kimiDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	t.Setenv("SESSIONDEX_FAKE_HOME", e.fakeHome)
	t.Setenv("SESSIONDEX_CONFIG", e.configFile)
	t.Setenv("SESSIONDEX_CACHE_DIR", e.cacheDir)
	t.Setenv("SESSIONDEX_INDEX", e.indexPath)
	t.Setenv("SESSIONDEX_ARCHIVE_DIR", e.archiveDir)
	t.Setenv("SESSIONDEX_PROVIDERS_DIR", e.providers)
	t.Setenv("SESSIONDEX_NO_SERVICE_SYNC", "1")
	t.Setenv("TERM", "xterm-256color")
	return e
}

type runResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(args ...string) runResult {
	var outBuf, errBuf bytes.Buffer
	code := cli.ExecuteArgs(
		context.Background(),
		args,
		cli.WithIO(strings.NewReader(""), &outBuf, &errBuf),
	)
	return runResult{code: code, stdout: outBuf.String(), stderr: errBuf.String()}
}

func runCLITTY(stdin string, ttyIn, ttyOut bool, args ...string) runResult {
	var outBuf, errBuf bytes.Buffer
	code := cli.ExecuteArgs(
		context.Background(),
		args,
		cli.WithIO(strings.NewReader(stdin), &outBuf, &errBuf),
		cli.WithTTY(
			func(io.Writer) bool { return ttyOut },
			func(io.Reader) bool { return ttyIn },
		),
	)
	return runResult{code: code, stdout: outBuf.String(), stderr: errBuf.String()}
}

func mustJSONMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("invalid JSON object: %v\nraw:\n%s", err, raw)
	}
	return m
}

func mustJSONSlice(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var s []map[string]any
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatalf("invalid JSON array: %v\nraw:\n%s", err, raw)
	}
	return s
}

func writeClaudeSession(t *testing.T, claudeDir, sid, cwd, userText, assistantText, toolName, toolOutput string, ageSec int) string {
	t.Helper()
	p := filepath.Join(claudeDir, "projects", "-work-demo", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rows := []map[string]any{
		{
			"type":      "user",
			"uuid":      "u1-" + sid,
			"sessionId": sid,
			"timestamp": "2026-10-20T10:00:00Z",
			"cwd":       cwd,
			"message": map[string]any{
				"role":    "user",
				"content": userText,
			},
		},
		{
			"type":      "assistant",
			"uuid":      "a1-" + sid,
			"sessionId": sid,
			"timestamp": "2026-10-20T10:01:00Z",
			"cwd":       cwd,
			"message": map[string]any{
				"id":    "msg_" + sid[:8],
				"role":  "assistant",
				"model": "claude-test-1",
				"content": []map[string]any{
					{"type": "thinking", "thinking": "Inspecting session details carefully"},
					{"type": "text", "text": assistantText},
					{"type": "tool_use", "id": "call_1", "name": toolName, "input": map[string]any{"cmd": "go test"}},
				},
				"usage": map[string]any{
					"input_tokens":                25000,
					"cache_read_input_tokens":     2000,
					"cache_creation_input_tokens": 500,
					"output_tokens":               400,
				},
			},
		},
		{
			"type":      "user",
			"uuid":      "tr1-" + sid,
			"sessionId": sid,
			"timestamp": "2026-10-20T10:01:05Z",
			"cwd":       cwd,
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "call_1", "content": toolOutput},
				},
			},
		},
	}
	var buf bytes.Buffer
	for _, r := range rows {
		b, _ := json.Marshal(r)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write claude session: %v", err)
	}
	old := time.Now().Add(-time.Duration(ageSec) * time.Second)
	_ = os.Chtimes(p, old, old)
	return p
}

func writeQoderSession(t *testing.T, qoderDir, sid, cwd, userText, assistantText string, ageSec int) string {
	t.Helper()
	p := filepath.Join(qoderDir, "projects", "-work-shop", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rows := []map[string]any{
		{
			"type":      "user",
			"uuid":      "qu1-" + sid,
			"sessionId": sid,
			"timestamp": "2026-10-21T08:00:00Z",
			"cwd":       cwd,
			"message":   map[string]any{"role": "user", "content": userText},
		},
		{
			"type":      "assistant",
			"uuid":      "qa1-" + sid,
			"sessionId": sid,
			"timestamp": "2026-10-21T08:01:00Z",
			"cwd":       cwd,
			"message": map[string]any{
				"id":    "qmsg_" + sid[:8],
				"role":  "assistant",
				"model": "qwen-test-2",
				"content": []map[string]any{
					{"type": "text", "text": assistantText},
					{"type": "tool_use", "id": "qcall_1", "name": "EnterWorktree", "input": map[string]any{"branch": "fix"}},
				},
			},
		},
	}
	var buf bytes.Buffer
	for _, r := range rows {
		b, _ := json.Marshal(r)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write qoder session: %v", err)
	}
	old := time.Now().Add(-time.Duration(ageSec) * time.Second)
	_ = os.Chtimes(p, old, old)
	return p
}

// ---------------------------------------------------------------------------
// 1. Duration & Size Parsing Helpers
// ---------------------------------------------------------------------------

func TestParseDurationAndSizeHelpers(t *testing.T) {
	durCases := []struct {
		in   string
		want float64
	}{
		{"30d", 30.0},
		{"12h", 0.5},
		{"2w", 14.0},
		{"90", 90.0},
		{"1.5d", 1.5},
		{"6mo", 180.0},
		{"1y", 365.0},
		{"86400s", 1.0},
		{"1440m", 1.0},
	}
	for _, tc := range durCases {
		got, err := cli.ParseDurationDays(tc.in)
		if err != nil {
			t.Fatalf("ParseDurationDays(%q) err: %v", tc.in, err)
		}
		if got < tc.want-1e-6 || got > tc.want+1e-6 {
			t.Fatalf("ParseDurationDays(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	if _, err := cli.ParseDurationDays("not-a-duration"); err == nil {
		t.Fatalf("expected error for invalid duration")
	}

	sizeCases := []struct {
		in   string
		want int64
	}{
		{"1024", 1024},
		{"500K", 500 * 1024},
		{"2M", 2 * 1024 * 1024},
		{"1.5G", int64(1.5 * 1024 * 1024 * 1024)},
		{"1TiB", 1024 * 1024 * 1024 * 1024},
	}
	for _, tc := range sizeCases {
		got, err := cli.ParseSizeBytes(tc.in)
		if err != nil {
			t.Fatalf("ParseSizeBytes(%q) err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ParseSizeBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if _, err := cli.ParseSizeBytes("nope"); err == nil {
		t.Fatalf("expected error for invalid size")
	}
}

// ---------------------------------------------------------------------------
// 2. Version & Global Flags
// ---------------------------------------------------------------------------

func TestVersionAndGlobalFlags(t *testing.T) {
	e := newIsolatedEnv(t)

	// Fast version commands must NOT create or open the SQLite index!
	r1 := runCLI("version")
	if r1.code != 0 || !strings.Contains(r1.stdout, "sessiondex "+model.Version) {
		t.Fatalf("version failed: %+v", r1)
	}
	r2 := runCLI("--version")
	if r2.code != 0 || !strings.Contains(r2.stdout, "sessiondex "+model.Version) {
		t.Fatalf("--version failed: %+v", r2)
	}
	if _, err := os.Stat(e.indexPath); !os.IsNotExist(err) {
		t.Fatalf("version command must not create index file")
	}

	// Global --index flag overrides index path cleanly (missing -> exit 1 mentioning custom path).
	customIdx := filepath.Join(e.root, "custom [v2]", "idx.sqlite")
	rMissing := runCLI("--index", customIdx, "status")
	if rMissing.code != 1 || !strings.Contains(rMissing.stderr, "custom [v2]") {
		t.Fatalf("expected missing index exit 1 with bracketed path, got: %+v", rMissing)
	}

	// Global -f / --config works at root level too.
	altCfg := filepath.Join(e.root, "global_alt.toml")
	if err := os.WriteFile(altCfg, []byte("[server]\nport = 9199\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rCfg := runCLI("-f", altCfg, "config", "server.port")
	if rCfg.code != 0 || strings.TrimSpace(rCfg.stdout) != "9199" {
		t.Fatalf("global -f config failed: %+v", rCfg)
	}
}

// ---------------------------------------------------------------------------
// 3. Scan, Search, Sessions, Models, Agents, Tools, Status
// ---------------------------------------------------------------------------

func TestScanSearchSessionsModelsAgentsToolsStatus(t *testing.T) {
	e := newIsolatedEnv(t)
	claudeSID := "1111aaaa-1111-4222-8333-000000000001"
	qoderSID := "2222bbbb-1111-4222-8333-000000000002"

	writeClaudeSession(t, e.claudeDir, claudeSID, "/work/demo",
		"帮我优化 ch011 启动速度",
		"已定位 ch011 瓶颈，附带尾标 TAILMARKER7f3a",
		"Bash", "output OUTFAR9d31 ok", 7200)
	writeQoderSession(t, e.qoderDir, qoderSID, "/work/shop",
		"修复优惠券并发扣减问题",
		"已完成优惠券锁改造", 7200)

	// Scan (JSON mode)
	rScanJSON := runCLI("scan", "--json")
	if rScanJSON.code != 0 {
		t.Fatalf("scan --json failed: %+v", rScanJSON)
	}
	scanMap := mustJSONMap(t, rScanJSON.stdout)
	if int(scanMap["messages_indexed"].(float64)) < 4 {
		t.Fatalf("expected >=4 messages indexed, got %v", scanMap)
	}

	// Scan (human table mode)
	rScan := runCLI("scan")
	if rScan.code != 0 || !strings.Contains(rScan.stdout, "messages indexed") {
		t.Fatalf("scan human failed: %+v", rScan)
	}

	// Search JSON + field scoping (--in / --fields) + compact + relaxed + non-JSON compact
	rSrch := runCLI("search", "ch011", "--agent", "claude", "--json")
	if rSrch.code != 0 {
		t.Fatalf("search failed: %+v", rSrch)
	}
	srchBody := mustJSONMap(t, rSrch.stdout)
	if int(srchBody["total"].(float64)) < 1 {
		t.Fatalf("expected hits for ch011: %v", srchBody)
	}
	// Verify SetEscapeHTML(false): <mark> must NOT be escaped to \u003cmark\u003e.
	if !strings.Contains(rSrch.stdout, "<mark>") {
		t.Fatalf("expected unescaped <mark> in JSON snippet, got:\n%s", rSrch.stdout)
	}
	if _, ok := srchBody["index"].(map[string]any)["age_s"]; !ok {
		t.Fatalf("expected index.age_s in search JSON: %v", srchBody["index"])
	}

	// Compact JSON search
	rCompact := runCLI("search", "ch011", "--agent", "claude", "--compact", "--json")
	if rCompact.code != 0 {
		t.Fatalf("compact search failed: %+v", rCompact)
	}
	cItems := mustJSONMap(t, rCompact.stdout)["items"].([]any)
	firstItem := cItems[0].(map[string]any)
	if _, hasSessionObj := firstItem["session"]; hasSessionObj {
		t.Fatalf("compact search item should be flat, got: %v", firstItem)
	}
	if strings.Contains(firstItem["snippet"].(string), "<mark>") {
		t.Fatalf("compact search snippet should be plain, got: %v", firstItem["snippet"])
	}

	// Compact WITHOUT --json must render cleanly without crashing
	rCompactHuman := runCLI("search", "ch011", "--compact")
	if rCompactHuman.code != 0 || !strings.Contains(rCompactHuman.stdout, "claude") {
		t.Fatalf("search --compact human failed: %+v", rCompactHuman)
	}

	// Field-scoped search (--in outputs & --fields outputs)
	rInOut := runCLI("search", "OUTFAR9d31", "--in", "outputs", "--json")
	if rInOut.code != 0 || int(mustJSONMap(t, rInOut.stdout)["total"].(float64)) != 1 {
		t.Fatalf("--in outputs failed: %+v", rInOut)
	}
	rFieldsOut := runCLI("search", "OUTFAR9d31", "--fields", "outputs", "--json")
	if rFieldsOut.code != 0 || int(mustJSONMap(t, rFieldsOut.stdout)["total"].(float64)) != 1 {
		t.Fatalf("--fields outputs failed: %+v", rFieldsOut)
	}
	rInText := runCLI("search", "OUTFAR9d31", "--in", "text", "--json")
	if rInText.code != 0 || int(mustJSONMap(t, rInText.stdout)["total"].(float64)) != 0 {
		t.Fatalf("--in text should miss tool output: %+v", rInText)
	}

	// Relaxed zero-hit reports per-term hits
	rZero := runCLI("search", "zzqqxx zzqqyy", "--relaxed", "--json")
	if rZero.code != 0 {
		t.Fatalf("relaxed search failed: %+v", rZero)
	}
	zeroBody := mustJSONMap(t, rZero.stdout)
	th := zeroBody["term_hits"].(map[string]any)
	if len(th) != 2 {
		t.Fatalf("expected 2 term_hits, got: %v", th)
	}

	// ANSI color output on TTY vs NO_COLOR
	rColor := runCLITTY("", false, true, "search", "优惠券", "--role", "user")
	if rColor.code != 0 || !strings.Contains(rColor.stdout, "\x1b[") || !strings.Contains(rColor.stdout, "qoder") {
		t.Fatalf("expected ANSI colored TTY search output: %+v", rColor)
	}
	t.Setenv("NO_COLOR", "1")
	rNoColor := runCLITTY("", false, true, "search", "优惠券", "--role", "user")
	if rNoColor.code != 0 || strings.Contains(rNoColor.stdout, "\x1b[") {
		t.Fatalf("NO_COLOR must disable ANSI escapes: %+v", rNoColor)
	}
	t.Setenv("NO_COLOR", "")

	// Sessions JSON & compact & order=tokens & human
	rSess := runCLI("sessions", "优惠券", "--json", "--compact")
	if rSess.code != 0 {
		t.Fatalf("sessions failed: %+v", rSess)
	}
	sessBody := mustJSONMap(t, rSess.stdout)
	if int(sessBody["total"].(float64)) != 1 {
		t.Fatalf("expected 1 session hit, got %v", sessBody)
	}
	firstSess := sessBody["items"].([]any)[0].(map[string]any)
	if _, hasUsage := firstSess["usage"]; hasUsage {
		t.Fatalf("compact sessions without order=tokens should omit usage")
	}

	rSessTok := runCLI("sessions", "--order", "tokens", "--json")
	if rSessTok.code != 0 || int(mustJSONMap(t, rSessTok.stdout)["total"].(float64)) < 2 {
		t.Fatalf("sessions --order tokens failed: %+v", rSessTok)
	}
	rSessHuman := runCLI("sessions", "--compact")
	if rSessHuman.code != 0 || !strings.Contains(rSessHuman.stdout, "session(s)") {
		t.Fatalf("sessions human failed: %+v", rSessHuman)
	}

	// Models, Agents, Tools, Status
	rModels := runCLI("models", "--json")
	if rModels.code != 0 {
		t.Fatalf("models --json failed: %+v", rModels)
	}
	if len(mustJSONMap(t, rModels.stdout)["items"].([]any)) < 2 {
		t.Fatalf("expected >=2 models, got: %s", rModels.stdout)
	}
	if r := runCLI("models"); r.code != 0 || !strings.Contains(r.stdout, "claude-test-1") {
		t.Fatalf("models human failed: %+v", r)
	}

	rAgents := runCLI("agents", "--json")
	if rAgents.code != 0 || len(mustJSONSlice(t, rAgents.stdout)) != 2 {
		t.Fatalf("agents --json failed: %+v", rAgents)
	}
	if r := runCLI("agents"); r.code != 0 || !strings.Contains(r.stdout, "qoder") {
		t.Fatalf("agents human failed: %+v", r)
	}

	rTools := runCLI("tools", "--json")
	if rTools.code != 0 || !strings.Contains(rTools.stdout, "Bash") || !strings.Contains(rTools.stdout, "EnterWorktree") {
		t.Fatalf("tools --json failed: %+v", rTools)
	}
	if r := runCLI("tools", "--agent", "qoder"); r.code != 0 || !strings.Contains(r.stdout, "EnterWorktree") {
		t.Fatalf("tools --agent qoder failed: %+v", r)
	}

	rStatus := runCLI("status", "--json")
	if rStatus.code != 0 {
		t.Fatalf("status --json failed: %+v", rStatus)
	}
	stBody := mustJSONMap(t, rStatus.stdout)
	if int(stBody["sessions"].(float64)) != 2 {
		t.Fatalf("expected 2 sessions in status, got %v", stBody["sessions"])
	}
	if r := runCLI("status"); r.code != 0 || !strings.Contains(r.stdout, "live=2") {
		t.Fatalf("status human failed: %+v", r)
	}

	// scan --full --agent claude must NOT wipe qoder
	if r := runCLI("scan", "--full", "--agent", "claude", "--quiet"); r.code != 0 {
		t.Fatalf("scoped full scan failed: %+v", r)
	}
	if len(mustJSONSlice(t, runCLI("agents", "--json").stdout)) != 2 {
		t.Fatalf("scoped full scan wiped other agents")
	}
}

// ---------------------------------------------------------------------------
// 4. Show, Export, Stats (including single-arg auto resolution & not-found)
// ---------------------------------------------------------------------------

func TestShowExportStatsAndAutoResolution(t *testing.T) {
	e := newIsolatedEnv(t)
	claudeSID := "3333cccc-1111-4222-8333-000000000003"
	writeClaudeSession(t, e.claudeDir, claudeSID, "/work/demo",
		"<system-reminder>HIDDEN_REMINDER</system-reminder>\n优化 ch011 核心链路",
		"处理完成 TAILMARKER7f3a",
		"Bash", "tool_out_12345", 7200)

	if r := runCLI("scan", "--quiet"); r.code != 0 {
		t.Fatalf("scan failed: %+v", r)
	}

	// show with <agent> <sid>, single-arg <prefix>, and --parts + --strip-reminders
	rShow := runCLI("show", "claude", claudeSID, "--json")
	if rShow.code != 0 {
		t.Fatalf("show --json failed: %+v", rShow)
	}
	showMap := mustJSONMap(t, rShow.stdout)
	if int(showMap["total"].(float64)) < 2 {
		t.Fatalf("unexpected show total: %v", showMap)
	}

	// Single-arg prefix auto resolution!
	rShowSingle := runCLI("show", claudeSID[:10], "--strip-reminders", "--json")
	if rShowSingle.code != 0 {
		t.Fatalf("single-arg show failed: %+v", rShowSingle)
	}
	msgsSingle := mustJSONMap(t, rShowSingle.stdout)["messages"].([]any)
	msg0Text := msgsSingle[0].(map[string]any)["text"].(string)
	if strings.Contains(msg0Text, "HIDDEN_REMINDER") || !strings.Contains(msg0Text, "优化 ch011") {
		t.Fatalf("--strip-reminders should strip reminder block from message text: %q", msg0Text)
	}

	// show with --parts
	rShowParts := runCLI("show", claudeSID[:10], "-P", "dialogue", "--json")
	if rShowParts.code != 0 || !strings.Contains(rShowParts.stdout, "优化 ch011") {
		t.Fatalf("show -P dialogue failed: %+v", rShowParts)
	}

	// show with -f outline --no-usage (verifies local -f overrides persistent -f!)
	rShowFmt := runCLI("show", "claude", claudeSID, "-f", "outline", "--no-usage")
	if rShowFmt.code != 0 || !strings.Contains(rShowFmt.stdout, "# Outline:") || strings.Contains(rShowFmt.stdout, "**Usage**") {
		t.Fatalf("show -f outline --no-usage failed: %+v", rShowFmt)
	}

	// show human output
	rShowHuman := runCLI("show", "claude", claudeSID[:10])
	if rShowHuman.code != 0 || !strings.Contains(rShowHuman.stdout, claudeSID) {
		t.Fatalf("show human failed: %+v", rShowHuman)
	}

	// export to stdout (-f txt, -f outline, single-arg prefix)
	rExpTxt := runCLI("export", claudeSID[:10], "-f", "txt", "-P", "dialogue")
	if rExpTxt.code != 0 || !strings.Contains(rExpTxt.stdout, "优化 ch011") {
		t.Fatalf("export -f txt failed: %+v", rExpTxt)
	}
	rExpOut := runCLI("export", "auto", claudeSID[:10], "-f", "outline", "--no-usage")
	if rExpOut.code != 0 || !strings.Contains(rExpOut.stdout, "# Outline:") || strings.Contains(rExpOut.stdout, "**Usage**") {
		t.Fatalf("export outline failed: %+v", rExpOut)
	}

	// export to file with --json manifest
	outMD := filepath.Join(e.root, "out.md")
	rExpFile := runCLI("export", "claude", claudeSID, "-P", "full", "-o", outMD, "--json")
	if rExpFile.code != 0 {
		t.Fatalf("export -o failed: %+v", rExpFile)
	}
	man := mustJSONMap(t, rExpFile.stdout)
	if man["format"] != "markdown" {
		t.Fatalf("expected markdown format, got %v", man)
	}
	rawMD, err := os.ReadFile(outMD)
	if err != nil || !strings.Contains(string(rawMD), "tool_out_12345") {
		t.Fatalf("exported markdown missing tool output: err=%v", err)
	}

	// stats (single-arg prefix + JSON + human with cache miss event)
	rStats := runCLI("stats", claudeSID[:10], "--json")
	if rStats.code != 0 {
		t.Fatalf("stats --json failed: %+v", rStats)
	}
	stMap := mustJSONMap(t, rStats.stdout)
	if stMap["session_id"] != claudeSID || stMap["storage"] != "live" {
		t.Fatalf("unexpected stats payload: %v", stMap)
	}
	rStatsHuman := runCLI("stats", "claude", claudeSID)
	if rStatsHuman.code != 0 || !strings.Contains(rStatsHuman.stdout, "large_cache_misses=") {
		t.Fatalf("stats human failed: %+v", rStatsHuman)
	}
	// stats --storage mismatch -> exit 1
	if r := runCLI("stats", "claude", claudeSID, "--storage", "archived"); r.code != 1 {
		t.Fatalf("expected exit 1 on storage mismatch, got %+v", r)
	}

	// Not-found diagnostics
	rMiss := runCLI("show", "claude", "99999999-aaaa-4bbb-8ccc-000000000099")
	if rMiss.code != 1 || !strings.Contains(rMiss.stderr, "session not found") || !strings.Contains(rMiss.stderr, "rescan") {
		t.Fatalf("expected actionable not-found error, got: %+v", rMiss)
	}
}

// ---------------------------------------------------------------------------
// 5. Delete Command (Dry-Run, Red Danger Warning, Interactive/Non-TTY, Filters)
// ---------------------------------------------------------------------------

func TestDeleteCommandLifecycleAndDangerWarning(t *testing.T) {
	e := newIsolatedEnv(t)
	if _, err := archive.EnsureArchiveRoot(e.archiveDir, &archive.MountOptions{MountID: "cli-del-1", Label: "CLI Arch"}); err != nil {
		t.Fatal(err)
	}

	sid1 := "7777aaaa-1111-2222-3333-444455556666"
	sid2 := "8888bbbb-1111-2222-3333-444455556666"
	sid3 := "9999cccc-1111-2222-3333-444455556666"
	f1 := writeClaudeSession(t, e.claudeDir, sid1, "/work/demo", "delete one", "ans one", "Bash", "ok", 86400*5)
	f2 := writeClaudeSession(t, e.claudeDir, sid2, "/work/demo", "delete two", "ans two", "Bash", "ok", 86400*10)
	f3 := writeClaudeSession(t, e.claudeDir, sid3, "/work/demo", "delete three", "ans three", "Bash", "ok", 86400*10)

	if r := runCLI("scan", "--quiet"); r.code != 0 {
		t.Fatalf("scan failed: %+v", r)
	}

	// 1. Bare delete refused (exit 2)
	if r := runCLI("delete"); r.code != 2 {
		t.Fatalf("bare delete should exit 2, got %+v", r)
	}

	// 2. Dry-run preview leaves file untouched
	rDry := runCLI("delete", sid1[:8], "--dry-run", "--json")
	if rDry.code != 0 {
		t.Fatalf("delete --dry-run failed: %+v", rDry)
	}
	dryMap := mustJSONMap(t, rDry.stdout)
	if dryMap["dry_run"] != true || len(dryMap["items"].([]any)) != 1 {
		t.Fatalf("unexpected dry-run payload: %v", dryMap)
	}
	if _, err := os.Stat(f1); err != nil {
		t.Fatalf("dry-run deleted file!")
	}

	// 3. Non-TTY without --yes refuses (exit 2) and prints RED irreversible warning!
	rRefuse := runCLI("delete", sid1[:8])
	if rRefuse.code != 2 {
		t.Fatalf("non-TTY delete without --yes must exit 2, got %+v", rRefuse)
	}
	combined := rRefuse.stdout + rRefuse.stderr
	if !strings.Contains(combined, "PERMANENT DELETION") || !strings.Contains(combined, "--yes") {
		t.Fatalf("expected PERMANENT DELETION warning + --yes hint, got:\nstdout=%s\nstderr=%s", rRefuse.stdout, rRefuse.stderr)
	}
	if _, err := os.Stat(f1); err != nil {
		t.Fatalf("refused delete mutated file!")
	}

	// 4. Interactive TTY confirmation: 'n' aborts (exit 1), 'y' deletes (exit 0)
	rAbort := runCLITTY("n\n", true, true, "delete", sid1[:8])
	if rAbort.code != 1 || !strings.Contains(rAbort.stderr, "\x1b[1;31m") {
		t.Fatalf("interactive abort expected exit 1 + red ANSI warning: %+v", rAbort)
	}
	if _, err := os.Stat(f1); err != nil {
		t.Fatalf("aborted delete removed file!")
	}

	rConfirm := runCLITTY("y\n", true, false, "delete", sid1[:8])
	if rConfirm.code != 0 {
		t.Fatalf("interactive confirm failed: %+v", rConfirm)
	}
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("expected f1 to be deleted")
	}

	// 5. Delete via <agent> <id> --yes --json
	rDel2 := runCLI("delete", "claude", sid2[:8], "--yes", "--json")
	if rDel2.code != 0 || int(mustJSONMap(t, rDel2.stdout)["deleted_count"].(float64)) != 1 {
		t.Fatalf("delete <agent> <id> --yes failed: %+v", rDel2)
	}
	if _, err := os.Stat(f2); !os.IsNotExist(err) {
		t.Fatalf("expected f2 to be deleted")
	}

	// 6. Filter-based delete with --older-than & --compact-index
	rFilt := runCLI("delete", "--agent", "claude", "--older-than", "3d", "--compact-index", "--yes", "--json")
	if rFilt.code != 0 {
		t.Fatalf("filter delete failed: %+v", rFilt)
	}
	filtMap := mustJSONMap(t, rFilt.stdout)
	if int(filtMap["deleted_count"].(float64)) != 1 || filtMap["compacted_index"] != true {
		t.Fatalf("unexpected filter delete result: %v", filtMap)
	}
	if _, err := os.Stat(f3); !os.IsNotExist(err) {
		t.Fatalf("expected f3 to be deleted")
	}

	// 7. `archive ledger` records session_deleted events
	rLed := runCLI("archive", "ledger", "--event", "session_deleted", "--json")
	if rLed.code != 0 {
		t.Fatalf("archive ledger failed: %+v", rLed)
	}
	ledMap := mustJSONMap(t, rLed.stdout)
	if int(ledMap["total"].(float64)) < 3 {
		t.Fatalf("expected >=3 ledger events, got %v", ledMap)
	}
	if r := runCLI("archive", "ledger", "--event", "session_deleted"); r.code != 0 || !strings.Contains(r.stdout, "session_deleted") {
		t.Fatalf("archive ledger table failed: %+v", r)
	}
}

// ---------------------------------------------------------------------------
// 6. Full Archive Lifecycle, Transfer, Mounts, Dedup, Caches, Offline/Relocated
// ---------------------------------------------------------------------------

func TestArchiveFullLifecycleAndOfflineRelocated(t *testing.T) {
	e := newIsolatedEnv(t)
	claudeSID := "4444aaaa-1111-4222-8333-000000000004"
	qoderSID := "5555bbbb-1111-4222-8333-000000000005"
	activeSID := "6666cccc-1111-4222-8333-000000000006"

	claudeFile := writeClaudeSession(t, e.claudeDir, claudeSID, "/work/demo",
		"archive claude prompt", "archive claude reply TAILARCH991", "Bash", "ok", 86400*5)
	qoderFile := writeQoderSession(t, e.qoderDir, qoderSID, "/work/shop",
		"archive 优惠券 prompt", "archive 优惠券 reply", 86400*5)
	_ = writeClaudeSession(t, e.claudeDir, activeSID, "/work/demo",
		"active right now", "still typing", "Bash", "ok", 2)

	// Add synthetic non-session caches for clean-caches test
	dshBackup := filepath.Join(e.dshDir, "backups", "upgrade-20260101")
	if err := os.MkdirAll(dshBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dshBackup, "old.bak"), bytes.Repeat([]byte("B"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	if r := runCLI("scan", "--quiet"); r.code != 0 {
		t.Fatalf("initial scan failed: %+v", r)
	}

	// 1. archive status
	rSt := runCLI("archive", "status", "--json")
	if rSt.code != 0 {
		t.Fatalf("archive status failed: %+v", rSt)
	}
	if int(mustJSONMap(t, rSt.stdout)["live_sessions"].(float64)) != 3 {
		t.Fatalf("expected 3 live sessions, got: %s", rSt.stdout)
	}

	// 2. archive plan (short prefix, skips active session, shows cache advisory)
	rPlan := runCLI("archive", "plan", "--agent", "claude,dsh", "--json")
	if rPlan.code != 0 {
		t.Fatalf("archive plan failed: %+v", rPlan)
	}
	planMap := mustJSONMap(t, rPlan.stdout)
	if len(planMap["items"].([]any)) != 1 || len(planMap["skipped_active"].([]any)) != 1 {
		t.Fatalf("expected 1 eligible + 1 active skip: %v", planMap)
	}
	if len(planMap["cache_advisories"].([]any)) < 1 {
		t.Fatalf("expected dsh backup cache advisory: %v", planMap)
	}
	// Human plan
	if r := runCLI("archive", "plan", "--session", claudeSID[:8]); r.code != 0 || !strings.Contains(r.stdout, "archive plan") {
		t.Fatalf("archive plan human failed: %+v", r)
	}

	// 3. archive run --no-purge (archive-only preserves live file)
	rRun1 := runCLI("archive", "run", "--session", claudeSID[:8], "--no-purge", "--json")
	if rRun1.code != 0 {
		t.Fatalf("archive run --no-purge failed: %+v", rRun1)
	}
	run1 := mustJSONMap(t, rRun1.stdout)
	if int(run1["archived_count"].(float64)) != 1 || int(run1["purged_count"].(float64)) != 0 {
		t.Fatalf("unexpected run1: %v", run1)
	}
	if _, err := os.Stat(claudeFile); err != nil {
		t.Fatalf("live file should remain with --no-purge")
	}
	claudeBundle := run1["archived"].([]any)[0].(map[string]any)["path"].(string)
	batchID1 := run1["batch_id"].(string)

	// 4. archive verify (file deep, --all --quick, by session_id)
	rVer1 := runCLI("archive", "verify", claudeBundle, "--deep", "--json")
	if rVer1.code != 0 || mustJSONMap(t, rVer1.stdout)["ok"] != true {
		t.Fatalf("verify deep failed: %+v", rVer1)
	}
	rVerAll := runCLI("archive", "verify", "--all", "--quick", "--json")
	if rVerAll.code != 0 || mustJSONMap(t, rVerAll.stdout)["deep"] != false {
		t.Fatalf("verify --all --quick failed: %+v", rVerAll)
	}
	rVerByID := runCLI("archive", "verify", claudeSID[:8], "--json")
	if rVerByID.code != 0 || mustJSONMap(t, rVerByID.stdout)["verified"].(float64) != 1 {
		t.Fatalf("verify by session id failed: %+v", rVerByID)
	}

	// 5. archive purge-source (refuses without --yes, succeeds with --yes)
	if r := runCLI("archive", "purge-source", "--batch", batchID1); r.code != 2 {
		t.Fatalf("purge-source without --yes should exit 2, got %+v", r)
	}
	rPS := runCLI("archive", "purge-source", "--batch", batchID1, "--yes", "--json")
	if rPS.code != 0 || int(mustJSONMap(t, rPS.stdout)["purged_count"].(float64)) != 1 {
		t.Fatalf("purge-source --yes failed: %+v", rPS)
	}
	if _, err := os.Stat(claudeFile); !os.IsNotExist(err) {
		t.Fatalf("expected live claude file to be purged")
	}

	// 6. archive run --purge-source --yes on qoder
	if r := runCLI("archive", "run", "--agent", "qoder", "--session", qoderSID, "--purge-source"); r.code != 2 {
		t.Fatalf("archive run --purge-source without --yes should exit 2, got %+v", r)
	}
	rRun2 := runCLI("archive", "run", "--agent", "qoder", "--session", qoderSID, "--purge-source", "--yes", "--json")
	if rRun2.code != 0 || int(mustJSONMap(t, rRun2.stdout)["purged_count"].(float64)) != 1 {
		t.Fatalf("archive run --purge-source --yes failed: %+v", rRun2)
	}
	if _, err := os.Stat(qoderFile); !os.IsNotExist(err) {
		t.Fatalf("expected live qoder file to be purged")
	}

	// 7. Search/show/export/stats on archived sessions
	rSrchArch := runCLI("search", "优惠券", "--storage", "archived", "--json")
	if rSrchArch.code != 0 || int(mustJSONMap(t, rSrchArch.stdout)["total"].(float64)) != 2 {
		t.Fatalf("search --storage archived failed: %+v", rSrchArch)
	}
	rShowArch := runCLI("show", "qoder", qoderSID, "--json")
	if rShowArch.code != 0 || !strings.Contains(rShowArch.stdout, "优惠券") {
		t.Fatalf("show archived session failed: %+v", rShowArch)
	}

	// 8. archive restore (by <agent> <sid> AND by bundle path)
	restDir1 := filepath.Join(e.root, "restored_qoder")
	rRest1 := runCLI("archive", "restore", "qoder", qoderSID, "--target-root", restDir1, "--json")
	if rRest1.code != 0 || mustJSONMap(t, rRest1.stdout)["agent"] != "qoder" {
		t.Fatalf("restore by agent+sid failed: %+v", rRest1)
	}
	restDir2 := filepath.Join(e.root, "restored_claude")
	rRest2 := runCLI("archive", "restore", claudeBundle, "--target-root", restDir2, "--json")
	if rRest2.code != 0 || mustJSONMap(t, rRest2.stdout)["agent"] != "claude" {
		t.Fatalf("restore by bundle path failed: %+v", rRest2)
	}

	// 9. Transfer pipeline: pack-transfer -> export-batch -> receive -> purge-cloud
	rPack := runCLI("archive", "pack-transfer", "--dest-label", "Local PC Archive", "--json")
	if rPack.code != 0 {
		t.Fatalf("pack-transfer failed: %+v", rPack)
	}
	packMap := mustJSONMap(t, rPack.stdout)
	if int(packMap["bundle_count"].(float64)) != 2 {
		t.Fatalf("expected 2 bundles packed: %v", packMap)
	}
	manifestPath := packMap["manifest_path"].(string)

	exportDir := filepath.Join(e.root, "export_chunks")
	rExpB := runCLI("archive", "export-batch", "--manifest", manifestPath, "--out-dir", exportDir, "--split-gb", "0.5", "--json")
	if rExpB.code != 0 || int(mustJSONMap(t, rExpB.stdout)["bundle_count"].(float64)) != 2 {
		t.Fatalf("export-batch failed: %+v", rExpB)
	}

	// Receive on simulated PC host (separate archive & index)
	pcArch := filepath.Join(e.root, "pc_archive")
	pcIndex := filepath.Join(e.root, "pc_cache", "index.sqlite")
	rRecv := runCLI("--index", pcIndex, "archive", "receive", "--manifest", manifestPath, "--source", exportDir, "--archive-dir", pcArch, "--json")
	if rRecv.code != 0 {
		t.Fatalf("archive receive failed: %+v", rRecv)
	}
	recvMap := mustJSONMap(t, rRecv.stdout)
	if recvMap["all_verified"] != true || int(recvMap["verified_count"].(float64)) != 2 {
		t.Fatalf("unexpected receive result: %v", recvMap)
	}
	receiptPath := recvMap["receipt_path"].(string)

	// Cloud purge-cloud: dry-run, refuse without --yes, then execute with --compact-index --yes
	rPCDry := runCLI("archive", "purge-cloud", "--receipt", receiptPath, "--dry-run", "--json")
	if rPCDry.code != 0 || int(mustJSONMap(t, rPCDry.stdout)["purged_count"].(float64)) != 2 {
		t.Fatalf("purge-cloud --dry-run failed: %+v", rPCDry)
	}
	if r := runCLI("archive", "purge-cloud", "--receipt", receiptPath); r.code != 2 {
		t.Fatalf("purge-cloud without --yes must exit 2, got %+v", r)
	}
	rPCGo := runCLI("archive", "purge-cloud", "--receipt", receiptPath, "--manifest", manifestPath, "--compact-index", "--yes", "--json")
	if rPCGo.code != 0 {
		t.Fatalf("purge-cloud --yes failed: %+v", rPCGo)
	}
	pcGoMap := mustJSONMap(t, rPCGo.stdout)
	if int(pcGoMap["purged_count"].(float64)) != 2 || pcGoMap["compacted"] != true {
		t.Fatalf("unexpected purge-cloud result: %v", pcGoMap)
	}

	// Relocated session notice via `show`
	rShowRel := runCLI("show", "qoder", qoderSID)
	if rShowRel.code != 1 || !strings.Contains(rShowRel.stderr, "Local PC Archive") {
		t.Fatalf("expected relocated notice for purged cloud session, got: %+v", rShowRel)
	}

	// 10. clean-caches: dry-run, refuse without --yes, --apply --yes
	rCCDry := runCLI("archive", "clean-caches", "--json")
	if rCCDry.code != 0 || int(mustJSONMap(t, rCCDry.stdout)["cleaned_count"].(float64)) < 1 {
		t.Fatalf("clean-caches dry-run failed: %+v", rCCDry)
	}
	if r := runCLI("archive", "clean-caches", "--apply"); r.code != 2 {
		t.Fatalf("clean-caches --apply without --yes must exit 2, got %+v", r)
	}
	rCCApply := runCLI("archive", "clean-caches", "--apply", "--yes", "--json")
	if rCCApply.code != 0 || int(mustJSONMap(t, rCCApply.stdout)["cleaned_count"].(float64)) < 1 {
		t.Fatalf("clean-caches --apply --yes failed: %+v", rCCApply)
	}
	if _, err := os.Stat(dshBackup); !os.IsNotExist(err) {
		t.Fatalf("expected dsh backup cache dir to be removed")
	}
}

func TestArchiveMountsDedupAndOfflineShow(t *testing.T) {
	e := newIsolatedEnv(t)
	priDir := e.archiveDir
	coldDir := filepath.Join(e.root, "cold_usb")
	coldDetached := filepath.Join(e.root, "cold_usb_detached")
	if err := os.MkdirAll(coldDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// mounts init / add / list
	if r := runCLI("archive", "mounts", "init", priDir, "--label", "Primary SSD", "--json"); r.code != 0 {
		t.Fatalf("mounts init failed: %+v", r)
	}
	rAdd := runCLI("archive", "mounts", "add", "cold_usb", coldDir, "--label", "Cold USB", "--removable", "--json")
	if rAdd.code != 0 || mustJSONMap(t, rAdd.stdout)["removable"] != true {
		t.Fatalf("mounts add failed: %+v", rAdd)
	}
	rList := runCLI("archive", "mounts", "list", "--json")
	if rList.code != 0 || len(mustJSONMap(t, rList.stdout)["mounts"].([]any)) != 2 {
		t.Fatalf("mounts list failed: %+v", rList)
	}

	// Create duplicate bundle across primary & cold + cold-only bundle
	makeCanon := func(sid, text string) archive.CanonicalSessionInput {
		t0 := int64(1700000000000)
		return archive.CanonicalSessionInput{
			Meta: model.SessionMeta{
				Agent: "claude", SessionID: sid, Title: "Title " + sid, Cwd: "/tmp/demo",
				FirstTS: t0, LastTS: t0 + 1000,
			},
			Messages: []model.MessageRecord{
				{Agent: "claude", SessionID: sid, Role: "user", TSMs: t0, Text: "Prompt " + text, Cwd: "/tmp/demo"},
				{Agent: "claude", SessionID: sid, Role: "assistant", TSMs: t0 + 1000, Text: "Reply " + text, Model: "m1", Cwd: "/tmp/demo"},
			},
		}
	}
	if _, err := archive.WriteBundle(priDir, "claude", []archive.CanonicalSessionInput{makeCanon("dup-1", "DUP")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{makeCanon("dup-1", "DUP")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{makeCanon("cold-only-77", "COLD")}, nil, nil); err != nil {
		t.Fatal(err)
	}

	if r := runCLI("scan", "--archive-only", "--quiet"); r.code != 0 {
		t.Fatalf("scan --archive-only failed: %+v", r)
	}

	// dedup dry-run -> refuse without --yes -> apply --yes
	rDD := runCLI("archive", "dedup", "--json")
	if rDD.code != 0 || len(mustJSONMap(t, rDD.stdout)["exact_duplicates"].([]any)) != 1 {
		t.Fatalf("dedup dry-run failed: %+v", rDD)
	}
	if r := runCLI("archive", "dedup", "--apply"); r.code != 2 {
		t.Fatalf("dedup --apply without --yes must exit 2")
	}
	rDDApply := runCLI("archive", "dedup", "--apply", "--yes", "--json")
	if rDDApply.code != 0 || int(mustJSONMap(t, rDDApply.stdout)["removed_count"].(float64)) != 1 {
		t.Fatalf("dedup --apply --yes failed: %+v", rDDApply)
	}

	// Detach cold mount -> show & export exit 2 with offline mount label + path
	if err := os.Rename(coldDir, coldDetached); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(coldDetached, coldDir) }()

	rOffShow := runCLI("show", "claude", "cold-only-77")
	if rOffShow.code != 2 || !strings.Contains(strings.ToLower(rOffShow.stderr), "offline") || !strings.Contains(rOffShow.stderr, "Cold USB") {
		t.Fatalf("expected offline error exit 2 with mount label, got: %+v", rOffShow)
	}
	rOffExp := runCLI("export", "claude", "cold-only-77")
	if rOffExp.code != 2 || !strings.Contains(strings.ToLower(rOffExp.stderr), "offline") {
		t.Fatalf("expected offline export exit 2, got: %+v", rOffExp)
	}

	// mounts remove
	rRm := runCLI("archive", "mounts", "remove", "cold_usb", "--json")
	if rRm.code != 0 || mustJSONMap(t, rRm.stdout)["existed"] != true {
		t.Fatalf("mounts remove failed: %+v", rRm)
	}
}

// ---------------------------------------------------------------------------
// 7. Config Git-Style CLI
// ---------------------------------------------------------------------------

func TestConfigGitStyleCLI(t *testing.T) {
	e := newIsolatedEnv(t)

	// Default summary before config file exists
	rSum := runCLI("config")
	if rSum.code != 0 || !strings.Contains(rSum.stdout, "service.autostart") || !strings.Contains(rSum.stdout, "web.enabled") {
		t.Fatalf("config default summary failed: %+v", rSum)
	}
	rPath := runCLI("config", "--path")
	if rPath.code != 0 || strings.TrimSpace(rPath.stdout) != e.configFile {
		t.Fatalf("config --path failed: %+v", rPath)
	}
	if r := runCLI("config", "--raw"); r.code != 1 {
		t.Fatalf("config --raw on missing file should exit 1, got %+v", r)
	}

	// --list
	rList := runCLI("config", "--list")
	if rList.code != 0 || !strings.Contains(rList.stdout, "server.port=8765") || !strings.Contains(rList.stdout, "web.enabled=true") {
		t.Fatalf("config --list failed: %+v", rList)
	}

	// Single-key read (positional & --get) & nullable unset exits 1
	if r := runCLI("config", "server.port"); r.code != 0 || strings.TrimSpace(r.stdout) != "8765" {
		t.Fatalf("config server.port failed: %+v", r)
	}
	if r := runCLI("config", "--get", "service.autostart"); r.code != 0 || strings.TrimSpace(r.stdout) != "true" {
		t.Fatalf("config --get failed: %+v", r)
	}
	if r := runCLI("config", "server.token"); r.code != 1 {
		t.Fatalf("unset server.token should exit 1, got %+v", r)
	}
	rTokJSON := runCLI("config", "server.token", "--json")
	if rTokJSON.code != 0 || mustJSONMap(t, rTokJSON.stdout)["value"] != nil {
		t.Fatalf("server.token --json failed: %+v", rTokJSON)
	}

	// Set, --show-origin, --raw, secret masking, --unset
	if r := runCLI("config", "server.port", "9090"); r.code != 0 {
		t.Fatalf("config set failed: %+v", r)
	}
	rOrig := runCLI("config", "server.port", "--show-origin")
	if rOrig.code != 0 || strings.TrimSpace(rOrig.stdout) != "file:"+e.configFile+"\t9090" {
		t.Fatalf("config --show-origin failed: %+v", rOrig)
	}
	if r := runCLI("config", "--raw"); r.code != 0 || !strings.Contains(r.stdout, "port = 9090") {
		t.Fatalf("config --raw failed: %+v", r)
	}

	if r := runCLI("config", "server.token", "super-secret"); r.code != 0 {
		t.Fatalf("set token failed: %+v", r)
	}
	rMasked := runCLI("config", "--list")
	if strings.Contains(rMasked.stdout, "super-secret") || !strings.Contains(rMasked.stdout, "server.token=********") {
		t.Fatalf("token must be masked in --list: %s", rMasked.stdout)
	}
	rReveal := runCLI("config", "--list", "--show-secrets")
	if !strings.Contains(rReveal.stdout, "server.token=super-secret") {
		t.Fatalf("--show-secrets should reveal token: %s", rReveal.stdout)
	}

	rUnset := runCLI("config", "--unset", "server.port", "--json")
	if rUnset.code != 0 || int(mustJSONMap(t, rUnset.stdout)["value"].(float64)) != 8765 {
		t.Fatalf("config --unset failed: %+v", rUnset)
	}

	// -f / --file targets separate file
	alt := filepath.Join(e.root, "alt.toml")
	if r := runCLI("config", "-f", alt, "server.host", "0.0.0.0"); r.code != 0 {
		t.Fatalf("config -f set failed: %+v", r)
	}
	if r := runCLI("config", "-f", alt, "server.host"); r.code != 0 || strings.TrimSpace(r.stdout) != "0.0.0.0" {
		t.Fatalf("config -f get failed: %+v", r)
	}

	// --init --no-web --no-autostart on fresh file
	initFile := filepath.Join(e.root, "starter.toml")
	if r := runCLI("config", "-f", initFile, "--init", "--no-web", "--no-autostart", "--no-sync"); r.code != 0 {
		t.Fatalf("config --init failed: %+v", r)
	}
	// Duplicate --init without --force exits 1
	if r := runCLI("config", "-f", initFile, "--init", "--no-sync"); r.code != 1 {
		t.Fatalf("duplicate --init without --force should exit 1, got %+v", r)
	}

	// Validation errors exit 2
	for _, bad := range [][]string{
		{"config", "unknown.key"},
		{"config", "server.port", "0"},
		{"config", "server.port", "70000"},
		{"config", "web.enabled", "maybe"},
		{"config", "--unset"},
		{"config", "--list", "server.port"},
	} {
		if r := runCLI(bad...); r.code != 2 {
			t.Fatalf("expected exit 2 for %v, got %+v", bad, r)
		}
	}
}

// ---------------------------------------------------------------------------
// 8. Service CLI
// ---------------------------------------------------------------------------

func TestServiceCLI(t *testing.T) {
	e := newIsolatedEnv(t)
	// Use a high unused port so daemon.Status probe never hits a real local server
	if r := runCLI("config", "server.port", "19871"); r.code != 0 {
		t.Fatalf("set port failed: %+v", r)
	}

	rSt := runCLI("service", "status", "--json")
	if rSt.code != 0 {
		t.Fatalf("service status --json failed: %+v", rSt)
	}
	st := mustJSONMap(t, rSt.stdout)
	if st["running"] != false || st["ensure_command"] != "sessiondex service ensure" {
		t.Fatalf("unexpected service status: %v", st)
	}
	if r := runCLI("service", "status"); r.code != 0 || !strings.Contains(r.stdout, "stopped") {
		t.Fatalf("service status human failed: %+v", r)
	}

	// install --no-start / uninstall / enable --no-start / disable / sync inside isolated fake home
	rInst := runCLI("service", "install", "--no-start", "--json")
	if rInst.code != 0 || mustJSONMap(t, rInst.stdout)["installed"] != true {
		t.Fatalf("service install failed: %+v", rInst)
	}
	rUninst := runCLI("service", "uninstall", "--json")
	if rUninst.code != 0 || mustJSONMap(t, rUninst.stdout)["installed"] != false {
		t.Fatalf("service uninstall failed: %+v", rUninst)
	}
	rEn := runCLI("service", "enable", "--no-start", "--json")
	if rEn.code != 0 || mustJSONMap(t, rEn.stdout)["value"] != true {
		t.Fatalf("service enable failed: %+v", rEn)
	}
	rDis := runCLI("service", "disable", "--json")
	if rDis.code != 0 || mustJSONMap(t, rDis.stdout)["value"] != false {
		t.Fatalf("service disable failed: %+v", rDis)
	}
	rSync := runCLI("service", "sync", "--json")
	if rSync.code != 0 {
		t.Fatalf("service sync failed: %+v", rSync)
	}

	// stop when not running -> exit 1
	rStop := runCLI("service", "stop", "--json")
	if rStop.code != 1 || mustJSONMap(t, rStop.stdout)["stopped"] != false {
		t.Fatalf("service stop when stopped should exit 1: %+v", rStop)
	}
	_ = e
}

// ---------------------------------------------------------------------------
// 9. Serve, Web, Stop (Decoupled via DefaultServeFunc)
// ---------------------------------------------------------------------------

func TestServeWebAndStopWithMock(t *testing.T) {
	e := newIsolatedEnv(t)
	origServe := cli.DefaultServeFunc
	origOpen := cli.OpenBrowserFunc
	defer func() {
		cli.DefaultServeFunc = origServe
		cli.OpenBrowserFunc = origOpen
	}()

	// 1. nil DefaultServeFunc returns clear error exit 1
	cli.DefaultServeFunc = nil
	rNil := runCLI("serve", "--port", "19872", "--no-scan")
	if rNil.code != 1 || !strings.Contains(rNil.stderr, "DefaultServeFunc") {
		t.Fatalf("expected clear error when DefaultServeFunc is nil, got: %+v", rNil)
	}

	// 2. Mock DefaultServeFunc captures resolved ServeOptions & verifies server.json lifecycle
	var gotOpts cli.ServeOptions
	var gotCfg *config.Config
	var stateExistedDuringServe bool
	cli.DefaultServeFunc = func(ctx context.Context, cfg *config.Config, opts cli.ServeOptions) error {
		gotOpts = opts
		gotCfg = cfg
		_, err := os.Stat(daemon.StatePath(cfg))
		stateExistedDuringServe = err == nil
		return nil
	}
	cli.OpenBrowserFunc = func(string) error { return nil }

	rServe := runCLI("serve", "--host", "127.0.0.1", "--port", "19873", "--no-web", "--no-scan", "--token", "tok123")
	if rServe.code != 0 {
		t.Fatalf("mock serve failed: %+v", rServe)
	}
	if !stateExistedDuringServe {
		t.Fatalf("expected server.json to exist while DefaultServeFunc runs")
	}
	if _, err := os.Stat(filepath.Join(e.cacheDir, "server.json")); !os.IsNotExist(err) {
		t.Fatalf("expected server.json to be cleaned up after serve exits")
	}
	if gotOpts.Host != "127.0.0.1" || gotOpts.Port != 19873 || gotOpts.WebEnabled || !gotOpts.NoScan || gotOpts.Token != "tok123" {
		t.Fatalf("unexpected ServeOptions: %+v", gotOpts)
	}
	if gotCfg == nil || gotCfg.ScanInterval != 0 || gotCfg.Token != "tok123" {
		t.Fatalf("unexpected cfg passed to DefaultServeFunc: %+v", gotCfg)
	}

	// 3. `web` respects web.enabled = false unless --force is passed
	if r := runCLI("config", "web.enabled", "false"); r.code != 0 {
		t.Fatalf("disable web.enabled failed: %+v", r)
	}
	rWebDis := runCLI("web", "--port", "19874")
	if rWebDis.code != 1 || !strings.Contains(rWebDis.stderr, "disabled") {
		t.Fatalf("expected web disabled error exit 1, got: %+v", rWebDis)
	}

	rWebForce := runCLI("web", "--force", "--port", "19874", "--no-scan")
	if rWebForce.code != 0 || !gotOpts.WebEnabled || gotOpts.Port != 19874 {
		t.Fatalf("web --force failed: res=%+v opts=%+v", rWebForce, gotOpts)
	}

	// 4. `stop` when stopped -> exit 1
	if r := runCLI("stop"); r.code != 1 {
		t.Fatalf("stop when stopped should exit 1, got: %+v", r)
	}
}
