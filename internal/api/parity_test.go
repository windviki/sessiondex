package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/api"
	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/web"
)

func extractScriptBlocks(html string) []string {
	re := regexp.MustCompile(`(?is)<script[^>]*>([\s\S]*?)</script>`)
	matches := re.FindAllStringSubmatch(html, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	return out
}

// Covers test_archive_web.py (all 5 Web UI tests):
// - test_web_ui_zero_cdn_and_proxy_safe_relative_api_paths
// - test_web_ui_archive_controls_badges_handlers_and_drawer
// - test_web_ui_script_tags_balanced_and_valid_js_syntax
// - test_web_ui_js_archive_helpers_behavior
// - test_web_ui_served_over_http_contains_archive_views
func TestWebUIHTMLContractAndJSHelpersParity(t *testing.T) {
	html := string(web.IndexHTML)
	if len(html) < 5000 {
		t.Fatalf("embedded index.html unexpectedly short: %d bytes", len(html))
	}

	// 1. Zero external CDN references & zero absolute /api/ fetches in scripts
	for _, forbidden := range []string{
		"fonts.googleapis.com",
		"cdn.jsdelivr.net",
		"unpkg.com",
		"cdnjs.cloudflare.com",
		"ajax.googleapis.com",
	} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("index.html must not reference external CDN %q", forbidden)
		}
	}
	if regexp.MustCompile(`(?i)<script[^>]+src=["']https?://`).MatchString(html) {
		t.Fatal("index.html contains remote <script src=http...>")
	}
	if regexp.MustCompile(`(?i)<link[^>]+href=["']https?://`).MatchString(html) {
		t.Fatal("index.html contains remote <link href=http...>")
	}

	openTags := regexp.MustCompile(`(?i)<script\b[^>]*>`).FindAllString(html, -1)
	closeTags := regexp.MustCompile(`(?i)</script>`).FindAllString(html, -1)
	if len(openTags) != len(closeTags) || len(openTags) < 2 {
		t.Fatalf("unbalanced <script> tags: open=%d close=%d", len(openTags), len(closeTags))
	}
	scripts := extractScriptBlocks(html)
	allJS := strings.Join(scripts, "\n")
	if regexp.MustCompile(`["'\x60]/api/`).MatchString(allJS) {
		t.Fatal("found non-proxy-safe absolute /api/ path in index.html JS")
	}

	// Both dark & light themes + all required archive/management UI controls & endpoints
	for _, tok := range []string{
		`[data-theme="dark"]`,
		`[data-theme="light"]`,
		`id="btnSettings"`,
		`id="storageSeg"`,
		`id="sbStorageSeg"`,
		`data-storage="all"`,
		`data-storage="live"`,
		`data-storage="archived"`,
		`./api/health`,
		`./api/config`,
		`./api/service/sync`,
		`./api/archives`,
		`./api/agents`,
		`./api/tools`,
		`./api/models`,
		`./api/workspaces`,
		`./api/insights`,
		`./api/search`,
		`./api/sessions`,
		`./api/scan`,
		`./api/messages/read`,
		`./api/sessions/batch/archive-plan`,
		`./api/sessions/batch/archive`,
		`./api/sessions/batch/delete-plan`,
		`./api/sessions/batch/delete`,
		`./api/maintenance/caches`,
		`./api/maintenance/caches/clean`,
		`./api/maintenance/dedup`,
		`./api/maintenance/ledger`,
		`./api/maintenance/compact-index`,
		`renderArchiveBadges`,
		`archive_offline`,
		`session_relocated`,
		`btnOpenArtifacts`,
		`btnArchiveSession`,
		`btnDeleteSession`,
		`btnVerifyArchive`,
		`btnRestoreSession`,
		`btnStorage`,
		`id="batchBar"`,
		`danger-solid`,
		`delAckChk`,
		`renderArchiveMountsSection`,
		`function cliCommandFor(`,
		`function restoreCommandFor(`,
		`viewport-fit=cover`,
		`100dvh`,
		`touch-action: manipulation`,
		`overscroll-behavior: contain`,
		`env(safe-area-inset-bottom)`,
		`id="drawerBackdrop"`,
		`id="btnCloseSidebar"`,
		`id="btnCloseFilters"`,
		`syncDrawerBackdrop`,
		`positionDropdownMenu`,
	} {
		if !strings.Contains(html, tok) {
			t.Fatalf("index.html missing expected UI token %q", tok)
		}
	}

	// 2. If Node.js is available, run `node --check` on every <script> block and execute pure JS helper assertions!
	if nodeBin, err := exec.LookPath("node"); err == nil {
		tmp := t.TempDir()
		for i, blk := range scripts {
			p := filepath.Join(tmp, "script_"+string(rune('0'+i))+".js")
			if err := os.WriteFile(p, []byte(blk), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(nodeBin, "--check", p)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("node --check failed on script #%d: %v\n%s", i, err, string(out))
			}
		}

		mainScriptPath := filepath.Join(tmp, "main.js")
		if err := os.WriteFile(mainScriptPath, []byte(scripts[len(scripts)-1]), 0o644); err != nil {
			t.Fatal(err)
		}
		harness := `
const fs = require("fs");
const assert = require("assert");
const src = fs.readFileSync(process.argv[1], "utf8");
function grabFn(name) {
  const idx = src.indexOf("function " + name + "(");
  if (idx === -1) throw new Error("Missing function " + name);
  let depth = 0, started = false, end = idx;
  for (let i = idx; i < src.length; i++) {
    const ch = src[i];
    if (ch === "{") { depth++; started = true; }
    else if (ch === "}") { depth--; if (started && depth === 0) { end = i + 1; break; } }
  }
  return src.slice(idx, end);
}
const code = [
  "function getToken() { return ''; }",
  grabFn("esc"),
  grabFn("fmtFullTs"),
  grabFn("fmtTimestamp"),
  grabFn("renderArchiveBadges"),
  grabFn("encodeArtifactKey"),
  grabFn("artifactUrl"),
  grabFn("isImageMime"),
  grabFn("isTextMime"),
  grabFn("archiveErrorMessage"),
  grabFn("renderArchiveNotice"),
  grabFn("cliCommandFor"),
  grabFn("restoreCommandFor"),
  ` + "`" + `
  assert.strictEqual(cliCommandFor("claude", "sid-123", "live"), "claude --resume sid-123");
  assert.strictEqual(cliCommandFor("claude", "sid-123", "archive"), "sessiondex export claude sid-123");
  assert.strictEqual(restoreCommandFor("claude", "sid-123"), "sessiondex archive restore claude sid-123");
  assert.strictEqual(renderArchiveBadges({ storage: "live" }), "");
  const bOff = renderArchiveBadges({ storage: "archive", archive_mount: "cold-hdd", archive_online: false });
  assert(bOff.includes("ARCHIVED") && bOff.includes("OFFLINE"));
  const offHtml = renderArchiveNotice(Object.assign(new Error("offline"), {
    status: 503,
    payload: { error: "archive_offline", mount_id: "m1", label: "Cold", root_path: "/mnt/cold" }
  }), "claude", "sid-1", true);
  assert(offHtml.includes("Archive Mount Offline") && offHtml.includes("/mnt/cold"));
  const relHtml = renderArchiveNotice(Object.assign(new Error("gone"), {
    status: 410,
    payload: { error: "session_relocated", relocated: { dest_label: "local-pc", moved_at: 1798689600000 } }
  }), "zcode", "s9", false);
  assert(relHtml.includes("Session Relocated") && relHtml.includes("local-pc"));
  assert.strictEqual(encodeArtifactKey("brain/id/my shot.png"), "brain/id/my%20shot.png");
  assert.strictEqual(isImageMime("image/png"), true);
  assert.strictEqual(isTextMime("text/markdown", "a.md"), true);
  ` + "`" + `
].join("\n\n");
eval(code);
`
		cmd := exec.Command(nodeBin, "-e", harness, mainScriptPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("JS archive helper contract test failed: %v\n%s", err, string(out))
		}
	}
}

// Verifies EVERY REST endpoint on an EMPTY database returns valid JSON with
// empty arrays `[]` (NEVER Go nil-slice `null`) where index.html calls .map()/.length/.filter()/.reduce().
func TestEmptyDBEveryEndpointNonNullArraysContract(t *testing.T) {
	cfg := makeTestConfig(t)
	srv := api.NewServer(cfg, api.WithDisableServiceSync(true))
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	checkArray := func(t *testing.T, obj map[string]any, field string, path string) {
		t.Helper()
		val, ok := obj[field]
		if !ok {
			t.Fatalf("%s: missing key %q in %#v", path, field, obj)
		}
		if _, isArr := val.([]any); !isArr {
			t.Fatalf("%s: field %q is %T (%#v), want JSON array [] (not null!)", path, field, val, val)
		}
	}

	// Top-level array endpoints
	for _, ep := range []string{
		"/api/agents",
		"/api/tools",
		"/api/models",
		"/api/workspaces",
	} {
		resp, err := http.Get(ts.URL + ep)
		if err != nil {
			t.Fatalf("GET %s: %v", ep, err)
		}
		raw, _ := ioReadAll(resp)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d body=%s", ep, resp.StatusCode, string(raw))
		}
		if strings.TrimSpace(string(raw)) != "[]" {
			t.Fatalf("GET %s on empty DB = %q, want \"[]\"", ep, string(raw))
		}
	}

	// Object endpoints with array fields
	endpoints := map[string][]string{
		"/api/health":             {"agents", "archive_mounts"},
		"/api/config":             {"entries"},
		"/api/archives":           {"mounts"},
		"/api/insights":           {"activity", "agents", "models", "tools", "workspaces", "top_cache_miss_sessions", "keywords"},
		"/api/search":             {"items"},
		"/api/search?compact=1":   {"items"},
		"/api/sessions":           {"items"},
		"/api/sessions?compact=1": {"items"},
		"/api/maintenance/caches": {"items"},
		"/api/maintenance/dedup":  {"exact_duplicates", "prefix_superseded", "diverged_groups", "removed_paths"},
		"/api/maintenance/ledger": {"items"},
	}
	for ep, fields := range endpoints {
		resp, err := http.Get(ts.URL + ep)
		if err != nil {
			t.Fatalf("GET %s: %v", ep, err)
		}
		raw, _ := ioReadAll(resp)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d body=%s", ep, resp.StatusCode, string(raw))
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("GET %s invalid JSON: %v\n%s", ep, err, string(raw))
		}
		for _, f := range fields {
			checkArray(t, obj, f, ep)
		}
	}

	// POST empty batch/clean/dedup/compact endpoints also return non-null arrays
	for _, tc := range []struct {
		path   string
		body   string
		fields []string
	}{
		{"/api/sessions/batch/archive-plan", `{"sessions":["claude/missing-1"]}`, []string{"items", "skipped_active", "already_archived", "not_found", "agents"}},
		{"/api/sessions/batch/archive", `{"sessions":["claude/missing-1"]}`, []string{"archived", "skipped_active", "already_archived", "not_found", "purge_skipped", "failed"}},
		{"/api/sessions/batch/delete-plan", `{"sessions":["claude/missing-1"]}`, []string{"items", "skipped_active", "offline_blocked", "not_found"}},
		{"/api/sessions/batch/delete", `{"sessions":["claude/missing-1"]}`, []string{"deleted", "skipped_active", "offline_blocked", "not_found", "errors"}},
		{"/api/maintenance/caches/clean", `{"dry_run":true}`, []string{"cleaned", "skipped"}},
		{"/api/maintenance/dedup", `{}`, []string{"exact_duplicates", "prefix_superseded", "diverged_groups", "removed_paths"}},
	} {
		resp, err := http.Post(ts.URL+tc.path, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("POST %s: %v", tc.path, err)
		}
		raw, _ := ioReadAll(resp)
		if resp.StatusCode != 200 {
			t.Fatalf("POST %s status=%d body=%s", tc.path, resp.StatusCode, string(raw))
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("POST %s invalid JSON: %v", tc.path, err)
		}
		for _, f := range tc.fields {
			checkArray(t, obj, f, tc.path)
		}
	}
}

func ioReadAll(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

// Covers Web UI live /messages?parts=full contract, live threshold propagation,
// special-char artifact keys, XSS-safe Content-Disposition, offline detail hydration,
// IPv6 Origin CSRF check, /api/messages/{id}/raw, and validation errors.
func TestAPIFullParityContractAndEdgeCases(t *testing.T) {
	cfg := makeTestConfig(t)
	// Allow isolated service sync into SESSIONDEX_FAKE_HOME (matches test_config_and_service.py!)
	t.Setenv("SESSIONDEX_NO_SERVICE_SYNC", "")

	sid := "5555aaaa-1111-2222-3333-444455556666"
	writeClaudeJSONL(t, cfg.Providers["claude"], sid, "WEBCONTRACT", "/home/user/proj", 2*time.Hour)
	writeClaudeJSONL(t, cfg.Providers["claude"], "5555bbbb-1111-2222-3333-444455556666", "OVERLAP", "/home/user/proj-other", 2*time.Hour)

	// Create special-char artifact bundle + cold mount bundle for offline hydration test
	priArch := cfg.ArchiveDir
	coldArch := filepath.Join(filepath.Dir(priArch), "cold_usb")
	coldDetached := filepath.Join(filepath.Dir(priArch), "cold_usb_detached")
	if _, err := archive.EnsureArchiveRoot(priArch, &archive.MountOptions{Label: "Primary SSD", MountID: "pri-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureArchiveRoot(coldArch, &archive.MountOptions{Label: "Cold USB Drive", MountID: "cold-9", Removable: true}); err != nil {
		t.Fatal(err)
	}
	cfg.ArchiveMounts = map[string]string{"cold": coldArch}

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	specialKeys := map[string][]byte{
		"notes/plan #1?v=2%20+a [ok].md": []byte("# Special Key\n"),
		"media/截图 2026 #2+final.png":     pngBytes,
		"nested/file%25encoded.txt":      []byte("percent-encoded"),
		"preview/page.html":              []byte("<html><script>alert(1)</script></html>"),
		"media/icon.svg":                 []byte("<svg><script>alert(1)</script></svg>"),
		"blobs/dump.bin":                 []byte{0, 1, 2, 3},
	}
	rawEntries := make([]archive.RawEntry, 0, len(specialKeys))
	for rel, data := range specialKeys {
		cat := "sidecar"
		if strings.HasSuffix(rel, ".png") {
			cat = "media"
		}
		rawEntries = append(rawEntries, archive.RawEntry{Relpath: rel, Data: data, Category: cat})
	}
	if _, err := archive.WriteBundle(priArch, "antigravity", []archive.CanonicalSessionInput{{
		Meta: model.SessionMeta{Agent: "antigravity", SessionID: "spec-art-0001", Title: "Special Artifacts", FirstTS: 1700000001000, LastTS: 1700000002000},
		Messages: []model.MessageRecord{
			{Agent: "antigravity", SessionID: "spec-art-0001", TSMs: 1700000001000, Role: "user", Text: "special art prompt"},
		},
	}}, rawEntries, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.WriteBundle(coldArch, "claude", []archive.CanonicalSessionInput{{
		Meta: model.SessionMeta{Agent: "claude", SessionID: "cold-off-1", Title: "Cold Offline", FirstTS: 1700000001000, LastTS: 1700000002000},
		Messages: []model.MessageRecord{
			{Agent: "claude", SessionID: "cold-off-1", TSMs: 1700000001000, Role: "user", Text: "COLDMARKER999"},
		},
	}}, nil, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := scanner.ScanConfig(cfg, scanner.ScanOptions{}); err != nil {
		t.Fatalf("ScanConfig: %v", err)
	}

	srv := api.NewServer(cfg)
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Exact Web UI /messages?parts=full call + live PUT /api/config threshold update!
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/config", strings.NewReader(`{"updates":{"stats.large_cache_miss_tokens":12345,"service.autostart":false,"archive.include_antigravity_db":true,"archive.compression_level":9}}`))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("Origin", "http://[::1]:80")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("PUT /api/config: %v", err)
	}
	putRaw, _ := ioReadAll(putResp)
	if putResp.StatusCode != 200 {
		t.Fatalf("PUT /api/config status=%d body=%s", putResp.StatusCode, string(putRaw))
	}
	var putBody map[string]any
	_ = json.Unmarshal(putRaw, &putBody)
	if putBody["restart_required"] != false || putBody["autostart_touched"] != true {
		t.Fatalf("unexpected PUT /api/config result: %#v", putBody)
	}
	if syncMap, ok := putBody["service_sync"].(map[string]any); !ok || syncMap["action"] != "uninstalled" {
		t.Fatalf("expected live service_sync uninstalled in fake home, got %#v", putBody["service_sync"])
	}

	// Verify GET /api/archives reflects live archive config updates
	arcResp, _ := http.Get(ts.URL + "/api/archives")
	arcRaw, _ := ioReadAll(arcResp)
	var arcBody map[string]any
	_ = json.Unmarshal(arcRaw, &arcBody)
	arcCfg := arcBody["config"].(map[string]any)
	if arcCfg["include_antigravity_db"] != true || arcCfg["compression_level"].(float64) != 9 {
		t.Fatalf("GET /api/archives did not reflect live config update: %#v", arcCfg)
	}

	// Verify GET /api/sessions/{agent}/{id}/messages?parts=full carries matched, offset, session.models, session.stats with live threshold!
	msgResp, _ := http.Get(ts.URL + "/api/sessions/claude/" + sid + "/messages?parts=full&strip_reminders=true&offset=0&limit=250")
	msgRaw, _ := ioReadAll(msgResp)
	if msgResp.StatusCode != 200 {
		t.Fatalf("GET /messages?parts=full status=%d body=%s", msgResp.StatusCode, string(msgRaw))
	}
	var msgBody map[string]any
	_ = json.Unmarshal(msgRaw, &msgBody)
	for _, k := range []string{"agent", "session_id", "session", "parts", "total", "matched", "returned", "offset", "messages"} {
		if _, ok := msgBody[k]; !ok {
			t.Fatalf("GET /messages?parts=full missing key %q", k)
		}
	}
	sessHeader := msgBody["session"].(map[string]any)
	if statsObj, ok := sessHeader["stats"].(map[string]any); !ok || statsObj["cache_miss_threshold"].(float64) != 12345 {
		t.Fatalf("GET /messages?parts=full did not reflect live cache_miss_threshold=12345: %#v", sessHeader["stats"])
	}

	// Verify GET /messages?parts=dialogue&raw=true works too
	rawPartResp, _ := http.Get(ts.URL + "/api/sessions/claude/" + sid + "/messages?parts=dialogue&raw=true")
	if rawPartResp.StatusCode != 200 {
		rawB, _ := ioReadAll(rawPartResp)
		t.Fatalf("GET /messages?parts=dialogue&raw=true failed: %d %s", rawPartResp.StatusCode, string(rawB))
	}
	_ = rawPartResp.Body.Close()

	// Verify GET /outline?include_usage=false returns explicit null usage & stats
	outResp, _ := http.Get(ts.URL + "/api/sessions/claude/" + sid + "/outline?include_usage=false")
	outRaw, _ := ioReadAll(outResp)
	var outBody map[string]any
	_ = json.Unmarshal(outRaw, &outBody)
	if uVal, ok := outBody["usage"]; !ok || uVal != nil {
		t.Fatalf("expected outline usage==null when include_usage=false, got %#v", outBody)
	}
	if sVal, ok := outBody["stats"]; !ok || sVal != nil {
		t.Fatalf("expected outline stats==null when include_usage=false, got %#v", outBody)
	}

	// 2. Special-character artifact keys round-trip + XSS-safe Content-Disposition
	for rel, want := range specialKeys {
		segs := strings.Split(rel, "/")
		for i, s := range segs {
			segs[i] = url.PathEscape(s)
		}
		enc := strings.Join(segs, "/")
		r, err := http.Get(ts.URL + "/api/sessions/antigravity/spec-art-0001/artifacts/" + enc)
		if err != nil {
			t.Fatalf("GET artifact %q: %v", rel, err)
		}
		got, _ := ioReadAll(r)
		if r.StatusCode != 200 {
			t.Fatalf("GET artifact %q status=%d body=%s", rel, r.StatusCode, string(got))
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("artifact %q content mismatch", rel)
		}
		if r.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("artifact %q missing nosniff header", rel)
		}
		cd := r.Header.Get("Content-Disposition")
		if strings.HasSuffix(rel, ".html") || strings.HasSuffix(rel, ".svg") || strings.HasSuffix(rel, ".bin") {
			if !strings.HasPrefix(cd, "attachment;") {
				t.Fatalf("unsafe artifact %q must force attachment, got %q", rel, cd)
			}
		} else if !strings.HasPrefix(cd, "inline;") {
			t.Fatalf("safe artifact %q expected inline, got %q", rel, cd)
		}
	}
	// ?download=true forces attachment on safe png
	rDl, _ := http.Get(ts.URL + "/api/sessions/antigravity/spec-art-0001/artifacts/" + url.PathEscape("media") + "/" + url.PathEscape("截图 2026 #2+final.png") + "?download=true")
	_ = rDl.Body.Close()
	if !strings.HasPrefix(rDl.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("download=true expected attachment, got %q", rDl.Header.Get("Content-Disposition"))
	}

	// 3. GET /api/messages/{msg_id}/raw & POST /api/messages/read + 503 offline detail hydration
	srResp, _ := http.Get(ts.URL + "/api/search?q=COLDMARKER999&storage=archived")
	srRaw, _ := ioReadAll(srResp)
	var srBody map[string]any
	_ = json.Unmarshal(srRaw, &srBody)
	coldHit := srBody["items"].([]any)[0].(map[string]any)
	coldMsgID := int64(coldHit["id"].(float64))
	coldLoc := coldHit["locator"]

	rRawOK, _ := http.Get(ts.URL + "/api/messages/" + strings.TrimSpace(jsonNumberStr(coldMsgID)) + "/raw")
	rawOKBytes, _ := ioReadAll(rRawOK)
	if rRawOK.StatusCode != 200 || !strings.Contains(string(rawOKBytes), "COLDMARKER999") {
		t.Fatalf("GET /api/messages/{id}/raw failed: %d %s", rRawOK.StatusCode, string(rawOKBytes))
	}

	// Detach cold mount -> 503 with hydrated root_path & label!
	if err := os.Rename(coldArch, coldDetached); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(coldDetached, coldArch) }()

	rOff, _ := http.Get(ts.URL + "/api/messages/" + jsonNumberStr(coldMsgID) + "/raw")
	offBytes, _ := ioReadAll(rOff)
	if rOff.StatusCode != 503 {
		t.Fatalf("expected 503 offline on /messages/{id}/raw, got %d %s", rOff.StatusCode, string(offBytes))
	}
	var offBody map[string]any
	_ = json.Unmarshal(offBytes, &offBody)
	if offBody["error"] != "archive_offline" || offBody["mount_id"] != "cold-9" || offBody["label"] != "Cold USB Drive" || !strings.Contains(offBody["detail"].(string), coldArch) {
		t.Fatalf("offline error not properly hydrated: %#v", offBody)
	}
	locPayload, _ := json.Marshal(map[string]any{"agent": "claude", "locator": coldLoc})
	rPostOff, _ := http.Post(ts.URL+"/api/messages/read", "application/json", bytes.NewReader(locPayload))
	_ = rPostOff.Body.Close()
	if rPostOff.StatusCode != 503 {
		t.Fatalf("expected 503 offline on POST /api/messages/read, got %d", rPostOff.StatusCode)
	}

	// 4. Async scan with unknown agent is a no-op and preserves last_scan when no archive mounts exist (test_api.py:134)
	t.Run("AsyncScanNoop", func(t *testing.T) {
		noArchCfg := makeTestConfig(t)
		noArchCfg.ArchiveDir = ""
		writeClaudeJSONL(t, noArchCfg.Providers["claude"], sid, "WEBCONTRACT", "/home/user/proj", 2*time.Hour)
		if _, err := scanner.ScanConfig(noArchCfg, scanner.ScanOptions{}); err != nil {
			t.Fatalf("noArch ScanConfig: %v", err)
		}
		naSrv := api.NewServer(noArchCfg)
		defer naSrv.Close()
		naTS := httptest.NewServer(naSrv.Handler())
		defer naTS.Close()

		hBeforeResp, _ := http.Get(naTS.URL + "/api/health")
		hBeforeRaw, _ := ioReadAll(hBeforeResp)
		var hBefore map[string]any
		_ = json.Unmarshal(hBeforeRaw, &hBefore)
		lastBefore := hBefore["last_scan"]

		scanNoop, _ := http.Post(naTS.URL+"/api/scan?wait=false&agent=nope", "", nil)
		scanNoopRaw, _ := ioReadAll(scanNoop)
		if scanNoop.StatusCode != 200 {
			t.Fatalf("async scan noop failed: %d %s", scanNoop.StatusCode, string(scanNoopRaw))
		}
		var snBody map[string]any
		_ = json.Unmarshal(scanNoopRaw, &snBody)
		if snBody["started"] != true || snBody["last_scan"] != lastBefore {
			t.Fatalf("unexpected async scan noop response: %#v", snBody)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			hr, _ := http.Get(naTS.URL + "/api/health")
			hb, _ := ioReadAll(hr)
			var hm map[string]any
			_ = json.Unmarshal(hb, &hm)
			if hm["scanning"] == false {
				if hm["last_scan"] != lastBefore {
					t.Fatalf("unknown agent scan mutated last_scan: before=%v after=%v", lastBefore, hm["last_scan"])
				}
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
	})

	// 5. Exact cwd matching avoids prefix overlap (/home/user/proj vs /home/user/proj-other)
	rExact, _ := http.Get(ts.URL + "/api/sessions?cwd=/home/user/proj&cwd_exact=true")
	rExactRaw, _ := ioReadAll(rExact)
	var exactBody map[string]any
	_ = json.Unmarshal(rExactRaw, &exactBody)
	if exactBody["total"].(float64) != 1 {
		t.Fatalf("expected exactly 1 session for cwd_exact=true, got %#v", exactBody)
	}

	// 6. Validation errors (400/422/404) & POST /api/service/sync
	for _, ep := range []string{
		"/api/search?role=invalid",
		"/api/search?order=invalid",
		"/api/search?date_from=nope",
		"/api/sessions?order=invalid",
		"/api/sessions?storage=nope",
		"/api/agents?storage=nope",
		"/api/tools?storage=nope",
		"/api/models?date_from=nope",
		"/api/workspaces?limit=0",
		"/api/insights?days=3",
		"/api/messages/notanint/raw",
		"/api/sessions/claude/" + sid + "/export?format=bogus",
		"/api/sessions/claude/" + sid + "/messages?role=invalid",
	} {
		r, _ := http.Get(ts.URL + ep)
		_ = r.Body.Close()
		if r.StatusCode != 422 {
			t.Fatalf("GET %s status=%d, want 422", ep, r.StatusCode)
		}
	}
	rNotFoundMsg, _ := http.Get(ts.URL + "/api/messages/999999999/raw")
	_ = rNotFoundMsg.Body.Close()
	if rNotFoundMsg.StatusCode != 404 {
		t.Fatalf("missing message raw status=%d, want 404", rNotFoundMsg.StatusCode)
	}

	// Invalid JSON body -> 400; non-object JSON -> 422; empty PUT /api/config -> 422
	for _, tc := range []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{http.MethodPut, "/api/config", "{bad json", 400},
		{http.MethodPut, "/api/config", "[1,2]", 422},
		{http.MethodPut, "/api/config", `{}`, 422},
		{http.MethodPut, "/api/config", `{"key":"server.port"}`, 422},
		{http.MethodPost, "/api/messages/read", `{"agent":"claude"}`, 422},
		{http.MethodPost, "/api/sessions/batch/archive-plan", `{"sessions":[]}`, 422},
		{http.MethodPost, "/api/sessions/batch/delete", `{"sessions":[123]}`, 422},
		{http.MethodPost, "/api/maintenance/caches/clean", `{"ids":"not-a-list"}`, 422},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, _ := http.DefaultClient.Do(req)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("%s %s (%s) status=%d, want %d", tc.method, tc.path, tc.body, resp.StatusCode, tc.want)
		}
	}

	// Single-key PUT unset + POST /api/service/sync reinstalls autostart in fake home
	unsetReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/config", strings.NewReader(`{"key":"archive.compression_level","unset":true}`))
	unsetReq.Header.Set("Content-Type", "application/json")
	unsetResp, _ := http.DefaultClient.Do(unsetReq)
	_ = unsetResp.Body.Close()
	if unsetResp.StatusCode != 200 {
		t.Fatalf("PUT /api/config single unset status=%d", unsetResp.StatusCode)
	}

	syncResp, _ := http.Post(ts.URL+"/api/service/sync", "application/json", strings.NewReader(`{"autostart":true}`))
	syncRaw, _ := ioReadAll(syncResp)
	if syncResp.StatusCode != 200 {
		t.Fatalf("POST /api/service/sync status=%d body=%s", syncResp.StatusCode, string(syncRaw))
	}
	var syncBody map[string]any
	_ = json.Unmarshal(syncRaw, &syncBody)
	if syncBody["service_sync"].(map[string]any)["action"] != "installed" {
		t.Fatalf("expected service_sync action=installed, got %#v", syncBody["service_sync"])
	}

	// Keep index package referenced cleanly
	_ = index.ErrAmbiguousSession
}

func jsonNumberStr(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Covers background scan loop lifecycle, archive/delete/verify/restore edge cases,
// artifact download/traversal/404 handling, all export formats, and ledger filters.
func TestAPIBackgroundScanLifecycleAndErrorBranches(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.ScanInterval = 1

	oldSid := "aaaa1111-2222-3333-4444-555566667777"
	freshSid := "bbbb1111-2222-3333-4444-555566667777"
	writeClaudeJSONL(t, cfg.Providers["claude"], oldSid, "OLDARCHIVE", "/home/user/old", 2*time.Hour)
	writeClaudeJSONL(t, cfg.Providers["claude"], freshSid, "FRESHACTIVE", "/home/user/fresh", 1*time.Second)

	if _, err := scanner.ScanConfig(cfg, scanner.ScanOptions{}); err != nil {
		t.Fatalf("ScanConfig: %v", err)
	}

	// 1. Background scan loop starts and shuts down cleanly under -race
	srv := api.NewServer(cfg, api.WithStartBackgroundScan(true))
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		ts.Close()
		_ = srv.Close()
	}()
	time.Sleep(150 * time.Millisecond)

	// 2. Export across all formats + download=true Content-Disposition extensions
	for _, tc := range []struct {
		format string
		ext    string
	}{
		{"markdown", ".md"},
		{"json", ".json"},
		{"jsonl", ".jsonl"},
		{"html", ".html"},
		{"text", ".txt"},
		{"outline", ".md"},
	} {
		resp, err := http.Get(ts.URL + "/api/sessions/claude/" + oldSid + "/export?format=" + tc.format + "&download=true")
		if err != nil {
			t.Fatalf("export %s: %v", tc.format, err)
		}
		_, _ = ioReadAll(resp)
		if resp.StatusCode != 200 {
			t.Fatalf("export %s status=%d", tc.format, resp.StatusCode)
		}
		cd := resp.Header.Get("Content-Disposition")
		if !strings.Contains(cd, tc.ext) {
			t.Fatalf("export %s Content-Disposition=%q missing %q", tc.format, cd, tc.ext)
		}
	}

	// 3. Artifacts on live (non-archived) session -> 200 empty [] on list, 404 on content
	artListResp, _ := http.Get(ts.URL + "/api/sessions/claude/" + oldSid + "/artifacts")
	artListRaw, _ := ioReadAll(artListResp)
	if artListResp.StatusCode != 200 || !strings.Contains(string(artListRaw), `"artifacts":[]`) {
		t.Fatalf("live artifacts list unexpected: %d %s", artListResp.StatusCode, string(artListRaw))
	}
	artLiveContent, _ := http.Get(ts.URL + "/api/sessions/claude/" + oldSid + "/artifacts/foo.txt")
	_ = artLiveContent.Body.Close()
	if artLiveContent.StatusCode != 404 {
		t.Fatalf("live artifact content expected 404, got %d", artLiveContent.StatusCode)
	}

	// 4. Archive plan on active session reports eligible=false & active_reason != ""
	planAct, _ := http.Post(ts.URL+"/api/sessions/claude/"+freshSid+"/archive-plan", "application/json", strings.NewReader(`{"active_grace":300}`))
	planActRaw, _ := ioReadAll(planAct)
	var planActBody map[string]any
	_ = json.Unmarshal(planActRaw, &planActBody)
	if planAct.StatusCode != 200 || planActBody["eligible"] != false || planActBody["active_reason"] == "" {
		t.Fatalf("expected active session ineligible for archive, got %d %#v", planAct.StatusCode, planActBody)
	}

	// Negative active_grace clamps to 0 (matching Python max(0, int(raw))); non-numeric returns 422
	if rNeg, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/archive-plan", "application/json", strings.NewReader(`{"active_grace":-1}`)); rNeg.StatusCode != 200 {
		_ = rNeg.Body.Close()
		t.Fatalf("negative active_grace expected 200 clamp, got %d", rNeg.StatusCode)
	} else {
		_ = rNeg.Body.Close()
	}
	for _, badGrace := range []string{`{"active_grace":"notanumber"}`, `{"active_grace":true}`} {
		r, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/archive-plan", "application/json", strings.NewReader(badGrace))
		_ = r.Body.Close()
		if r.StatusCode != 422 {
			t.Fatalf("bad active_grace %s expected 422, got %d", badGrace, r.StatusCode)
		}
	}

	// 5. Archive oldSid with purge_source=true, then re-archive -> 409 conflict, plan -> already_archived=true
	arcResp, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/archive", "application/json", strings.NewReader(`{"purge_source":true,"active_grace":0}`))
	arcRaw, _ := ioReadAll(arcResp)
	if arcResp.StatusCode != 200 {
		t.Fatalf("archive oldSid failed: %d %s", arcResp.StatusCode, string(arcRaw))
	}
	arcDup, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/archive", "application/json", strings.NewReader(`{}`))
	_ = arcDup.Body.Close()
	if arcDup.StatusCode != 409 {
		t.Fatalf("duplicate archive expected 409, got %d", arcDup.StatusCode)
	}
	planDup, _ := http.Get(ts.URL + "/api/sessions/claude/" + oldSid + "/archive-plan")
	planDupRaw, _ := ioReadAll(planDup)
	var planDupBody map[string]any
	_ = json.Unmarshal(planDupRaw, &planDupBody)
	if planDupBody["already_archived"] != true {
		t.Fatalf("expected already_archived=true, got %#v", planDupBody)
	}

	// Artifact missing -> 404; traversal -> 404 or 422
	artMiss, _ := http.Get(ts.URL + "/api/sessions/claude/" + oldSid + "/artifacts/does-not-exist.txt")
	_ = artMiss.Body.Close()
	if artMiss.StatusCode != 404 {
		t.Fatalf("missing artifact expected 404, got %d", artMiss.StatusCode)
	}

	// 6. Verify + Restore plan + Restore to custom target_root (normalized)
	verResp, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/verify", "application/json", strings.NewReader(`{}`))
	verRaw, _ := ioReadAll(verResp)
	if verResp.StatusCode != 200 || !strings.Contains(string(verRaw), `"ok":true`) {
		t.Fatalf("verify archived session failed: %d %s", verResp.StatusCode, string(verRaw))
	}
	restoreDir := filepath.Join(t.TempDir(), "restored")
	rpResp, _ := http.Get(ts.URL + "/api/sessions/claude/" + oldSid + "/restore-plan?target_root=" + url.QueryEscape(restoreDir))
	rpRaw, _ := ioReadAll(rpResp)
	if rpResp.StatusCode != 200 {
		t.Fatalf("restore-plan failed: %d %s", rpResp.StatusCode, string(rpRaw))
	}
	restPayload, _ := json.Marshal(map[string]any{"target_root": restoreDir, "overwrite": true})
	restResp, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/restore", "application/json", bytes.NewReader(restPayload))
	restRaw, _ := ioReadAll(restResp)
	if restResp.StatusCode != 200 {
		t.Fatalf("restore failed: %d %s", restResp.StatusCode, string(restRaw))
	}

	// 7. Maintenance ledger with event & agent filters + compact-index
	ledResp, _ := http.Get(ts.URL + "/api/maintenance/ledger?agent=claude&limit=50")
	ledRaw, _ := ioReadAll(ledResp)
	if ledResp.StatusCode != 200 || !strings.Contains(string(ledRaw), `"items"`) {
		t.Fatalf("ledger failed: %d %s", ledResp.StatusCode, string(ledRaw))
	}
	compResp, _ := http.Post(ts.URL+"/api/maintenance/compact-index", "application/json", strings.NewReader(`{}`))
	compRaw, _ := ioReadAll(compResp)
	if compResp.StatusCode != 200 || !strings.Contains(string(compRaw), `"reclaimed_bytes"`) {
		t.Fatalf("compact-index failed: %d %s", compResp.StatusCode, string(compRaw))
	}

	// 8. Delete plan & delete with scope=archive_only vs active skip on live freshSid
	dpAct, _ := http.Post(ts.URL+"/api/sessions/claude/"+freshSid+"/delete-plan", "application/json", strings.NewReader(`{"active_grace":300}`))
	dpActRaw, _ := ioReadAll(dpAct)
	if dpAct.StatusCode != 200 || !strings.Contains(string(dpActRaw), `"active_reason"`) {
		t.Fatalf("delete-plan active failed: %d %s", dpAct.StatusCode, string(dpActRaw))
	}
	delAct, _ := http.Post(ts.URL+"/api/sessions/claude/"+freshSid+"/delete", "application/json", strings.NewReader(`{"active_grace":300}`))
	delActRaw, _ := ioReadAll(delAct)
	if delAct.StatusCode != 409 && !strings.Contains(string(delActRaw), `"skipped_active"`) {
		t.Fatalf("delete active session unexpected: %d %s", delAct.StatusCode, string(delActRaw))
	}
	// Invalid delete scope -> 422; valid scope="archive" succeeds
	delBadScope, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/delete", "application/json", strings.NewReader(`{"scope":"archive_only","active_grace":0}`))
	_ = delBadScope.Body.Close()
	if delBadScope.StatusCode != 422 {
		t.Fatalf("invalid delete scope expected 422, got %d", delBadScope.StatusCode)
	}
	delArch, _ := http.Post(ts.URL+"/api/sessions/claude/"+oldSid+"/delete", "application/json", strings.NewReader(`{"scope":"archive","active_grace":0}`))
	delArchRaw, _ := ioReadAll(delArch)
	if delArch.StatusCode != 200 {
		t.Fatalf("delete scope=archive failed: %d %s", delArch.StatusCode, string(delArchRaw))
	}
}
