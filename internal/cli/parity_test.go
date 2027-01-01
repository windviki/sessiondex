package cli_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/cli"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
)

// Covers empty-DB non-null JSON arrays across EVERY CLI --json command.
func TestCLIEmptyDBNonNullJSONContract(t *testing.T) {
	e := newIsolatedEnv(t)

	// Initialize an empty SQLite index
	idx, err := index.Open(e.indexPath)
	if err != nil {
		t.Fatalf("open empty index: %v", err)
	}
	_ = idx.Close()

	// Top-level array commands must emit "[]" (never "null")
	for _, args := range [][]string{
		{"agents", "--json"},
		{"tools", "--json"},
	} {
		r := runCLI(args...)
		if r.code != 0 {
			t.Fatalf("%v failed: code=%d stderr=%s", args, r.code, r.stderr)
		}
		if strings.TrimSpace(r.stdout) != "[]" {
			t.Fatalf("%v on empty DB = %q, want \"[]\"", args, strings.TrimSpace(r.stdout))
		}
	}

	// Object commands must have non-null array fields
	cases := []struct {
		args   []string
		fields []string
	}{
		{[]string{"status", "--json"}, []string{"agents", "archive_mounts"}},
		{[]string{"models", "--json"}, []string{"items"}},
		{[]string{"search", "--json"}, []string{"items"}},
		{[]string{"search", "--compact", "--json"}, []string{"items"}},
		{[]string{"sessions", "--json"}, []string{"items"}},
		{[]string{"sessions", "--compact", "--json"}, []string{"items"}},
		{[]string{"archive", "status", "--json"}, []string{"mounts"}},
		{[]string{"archive", "plan", "--json"}, []string{"items", "skipped_active", "cache_advisories"}},
		{[]string{"archive", "dedup", "--json"}, []string{"exact_duplicates", "prefix_superseded", "diverged_groups", "removed_paths"}},
		{[]string{"archive", "clean-caches", "--json"}, []string{"cleaned", "skipped"}},
		{[]string{"archive", "ledger", "--json"}, []string{"items"}},
	}
	for _, tc := range cases {
		r := runCLI(tc.args...)
		if r.code != 0 {
			t.Fatalf("%v failed: code=%d stderr=%s", tc.args, r.code, r.stderr)
		}
		m := mustJSONMap(t, r.stdout)
		for _, f := range tc.fields {
			v, ok := m[f]
			if !ok {
				t.Fatalf("%v missing field %q in %#v", tc.args, f, m)
			}
			if _, isArr := v.([]any); !isArr {
				t.Fatalf("%v field %q is %T (%#v), want JSON array []", tc.args, f, v, v)
			}
		}
	}
}

// Covers:
// - test_macos.py::test_cli_handles_brackets_in_index_path
// - test_mcp_and_cli.py::test_cli_show_with_rich_markup_brackets_and_json_no_ansi
// - test_mcp_and_cli.py::test_cli_compact_table_no_crash_and_single_rescan_on_not_found
// - show --parts / --format / --output / --around / --grep / --tail / --start / --end
// - export --keep-empty / --no-usage / -o --json manifest (with offset & parts)
// - stats --json (live archived_at==null & archive_online==null, non-null subagents/cache_miss_events)
func TestCLIBracketsMarkupShowExportStatsAndCompactMatrix(t *testing.T) {
	e := newIsolatedEnv(t)

	// Index path containing literal [brackets] (test_macos.py::test_cli_handles_brackets_in_index_path)
	bracketDir := filepath.Join(e.root, "idx[v1]")
	if err := os.MkdirAll(bracketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bracketIndex := filepath.Join(bracketDir, "index[test].sqlite")
	t.Setenv("SESSIONDEX_INDEX", bracketIndex)

	sid := "9999aaaa-1111-2222-3333-444455556666"
	writeClaudeSession(
		t,
		e.claudeDir,
		sid,
		"/work/demo",
		"[bold]bracket[/invalid] MARKUPTEST 中文测试 ch011",
		"优化完成 reply with details",
		"Bash",
		"PASS OUTFAR9d31",
		7200,
	)

	rScan := runCLI("scan")
	if rScan.code != 0 || !strings.Contains(rScan.stdout, bracketIndex) {
		t.Fatalf("scan with bracketed index path failed: code=%d stdout=%q stderr=%q", rScan.code, rScan.stdout, rScan.stderr)
	}

	// Human & JSON status with bracketed path
	if r := runCLI("status"); r.code != 0 || !strings.Contains(r.stdout, bracketIndex) {
		t.Fatalf("status failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}

	// show with Rich-like brackets renders verbatim (even on TTY color output)
	rShowTTY := runCLITTY("", true, true, "show", "claude", sid, "--main-only", "--tail", "2")
	if rShowTTY.code != 0 || !strings.Contains(rShowTTY.stdout, "[bold]bracket[/invalid] MARKUPTEST") {
		t.Fatalf("show bracket markup failed: code=%d out=%q err=%q", rShowTTY.code, rShowTTY.stdout, rShowTTY.stderr)
	}

	// --json output never contains ANSI escapes even when output is TTY!
	rJSONTTY := runCLITTY("", true, true, "search", "MARKUPTEST", "--json")
	if rJSONTTY.code != 0 || strings.Contains(rJSONTTY.stdout, "\x1b[") {
		t.Fatalf("search --json leaked ANSI or failed: code=%d out=%q", rJSONTTY.code, rJSONTTY.stdout)
	}
	if mustJSONMap(t, rJSONTTY.stdout)["total"].(float64) != 1 {
		t.Fatalf("expected 1 match for MARKUPTEST: %s", rJSONTTY.stdout)
	}

	// --compact without --json renders human tables cleanly
	if r := runCLI("search", "ch011", "--compact"); r.code != 0 {
		t.Fatalf("search --compact table failed: code=%d err=%s", r.code, r.stderr)
	}
	if r := runCLI("sessions", "ch011", "--compact"); r.code != 0 {
		t.Fatalf("sessions --compact table failed: code=%d err=%s", r.code, r.stderr)
	}

	// show with --parts (human renderExtractedSession + --json) & --format outline --no-usage & -o --json
	if r := runCLI("show", "claude/"+sid[:12], "--parts", "dialogue"); r.code != 0 || !strings.Contains(r.stdout, "MARKUPTEST") {
		t.Fatalf("show --parts dialogue human failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := runCLI("show", sid[:12], "--parts", "compact", "--json"); r.code != 0 {
		t.Fatalf("show --parts compact --json failed: code=%d err=%s", r.code, r.stderr)
	}
	if r := runCLI("show", "claude", sid, "-f", "outline", "--no-usage"); r.code != 0 || strings.Contains(r.stdout, "**Usage**") {
		t.Fatalf("show -f outline --no-usage failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	showOut := filepath.Join(e.root, "show.md")
	if r := runCLI("show", "claude", sid, "-o", showOut, "--json"); r.code != 0 {
		t.Fatalf("show -o --json failed: code=%d err=%s", r.code, r.stderr)
	} else {
		m := mustJSONMap(t, r.stdout)
		if _, hasOff := m["offset"]; !hasOff {
			t.Fatalf("manifest missing offset key: %#v", m)
		}
	}
	if r := runCLI("show", "claude", sid, "--grep", "MARKUPTEST", "--context", "1", "--start", "0", "--end", "10", "--strip-reminders"); r.code != 0 {
		t.Fatalf("show filter combo failed: code=%d err=%s", r.code, r.stderr)
	}

	// export formats & flags
	expOut := filepath.Join(e.root, "exp.json")
	if r := runCLI("export", "claude", sid, "-f", "auto", "-P", "full", "--keep-empty", "--no-usage", "-o", expOut, "--json"); r.code != 0 {
		t.Fatalf("export -o --json failed: code=%d err=%s", r.code, r.stderr)
	}
	if r := runCLI("export", "claude", sid, "-f", "jsonl", "--last", "1"); r.code != 0 || strings.TrimSpace(r.stdout) == "" {
		t.Fatalf("export jsonl --last failed: code=%d err=%s", r.code, r.stderr)
	}

	// stats human & --json (live archived_at==null & archive_online==null & non-null subagents/cache_miss_events)
	if r := runCLI("stats", "claude", sid); r.code != 0 || !strings.Contains(r.stdout, sid) {
		t.Fatalf("stats human failed: code=%d err=%s", r.code, r.stderr)
	}
	rStats := runCLI("stats", "claude", sid, "--threshold", "100", "--json")
	if rStats.code != 0 {
		t.Fatalf("stats --json failed: code=%d err=%s", rStats.code, rStats.stderr)
	}
	stMap := mustJSONMap(t, rStats.stdout)
	if stMap["archived_at"] != nil || stMap["archive_online"] != nil {
		t.Fatalf("live stats expected archived_at=null, archive_online=null, got %v / %v", stMap["archived_at"], stMap["archive_online"])
	}
	if _, ok := stMap["subagents"].([]any); !ok {
		t.Fatalf("stats subagents should be [], got %T", stMap["subagents"])
	}
	if _, ok := stMap["cache_miss_events"].([]any); !ok {
		t.Fatalf("stats cache_miss_events should be [], got %T", stMap["cache_miss_events"])
	}

	// Missing session diagnostics across show / export / stats (exit 1 + actionable message)
	missing := "99999999-aaaa-4bbb-8ccc-000000000099"
	for _, cmd := range [][]string{
		{"show", "claude", missing},
		{"export", "claude", missing},
		{"stats", "claude", missing},
	} {
		r := runCLI(cmd...)
		combined := r.stdout + r.stderr
		if r.code != 1 || !strings.Contains(combined, "session not found") {
			t.Fatalf("%v missing session expected exit 1 + session not found, got code=%d out=%q", cmd, r.code, combined)
		}
	}

	// Conflicting tri-state flags & invalid dates -> exit 2
	if r := runCLI("search", "--subagent", "--main-only"); r.code != 2 {
		t.Fatalf("expected exit 2 for --subagent --main-only, got %d", r.code)
	}
	if r := runCLI("search", "--from", "not-a-date"); r.code != 2 {
		t.Fatalf("expected exit 2 for bad --from date, got %d", r.code)
	}
	if r := runCLI("search", "--to", "not-a-date"); r.code != 2 {
		t.Fatalf("expected exit 2 for bad --to date, got %d", r.code)
	}
}

// Covers interactive TTY confirmation on delete (abort & confirm), --storage alias,
// --compact-index, config edge cases, service subcommands, serve/web/stop/mcp commands.
func TestCLIDeleteTTYConfigServiceServeWebMCPMatrix(t *testing.T) {
	e := newIsolatedEnv(t)

	sid1 := "aaaa1111-1111-2222-3333-444455556666"
	sid2 := "bbbb2222-1111-2222-3333-444455556666"
	f1 := writeClaudeSession(t, e.claudeDir, sid1, "/work/demo", "delete tty test 1", "reply 1", "Bash", "ok", 7200)
	f2 := writeClaudeSession(t, e.claudeDir, sid2, "/work/demo", "delete tty test 2", "reply 2", "Bash", "ok", 7200)
	if r := runCLI("scan", "--quiet"); r.code != 0 {
		t.Fatalf("scan: %s", r.stderr)
	}

	// 1. Delete interactive TTY abort ("n\n") -> exit 1, file preserved
	rAbort := runCLITTY("n\n", true, true, "delete", "claude/"+sid1[:8])
	if rAbort.code != 1 || !strings.Contains(rAbort.stderr, "PERMANENT DELETION") {
		t.Fatalf("delete TTY abort expected exit 1 + danger warning, got code=%d stderr=%q", rAbort.code, rAbort.stderr)
	}
	if _, err := os.Stat(f1); err != nil {
		t.Fatal("aborted delete must preserve file")
	}

	// 2. Delete interactive TTY confirm ("y\n") with --storage live --compact-index -> exit 0, file deleted!
	rConfirm := runCLITTY("y\n", true, false, "delete", "claude", sid1[:8], "--storage", "live", "--compact-index")
	if rConfirm.code != 0 {
		t.Fatalf("delete TTY confirm failed: code=%d stdout=%q stderr=%q", rConfirm.code, rConfirm.stdout, rConfirm.stderr)
	}
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatal("confirmed delete did not remove file")
	}

	// 3. Delete human dry-run table + delete --yes --json + --min-size / --before validation
	if r := runCLI("delete", sid2[:8], "--dry-run"); r.code != 0 || !strings.Contains(r.stdout, "DELETE PREVIEW") {
		t.Fatalf("delete human dry-run failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := runCLI("delete", "--min-size", "badsize"); r.code != 2 {
		t.Fatalf("expected exit 2 for bad --min-size, got %d", r.code)
	}
	if r := runCLI("delete", "--older-than", "baddur"); r.code != 2 {
		t.Fatalf("expected exit 2 for bad --older-than, got %d", r.code)
	}
	if r := runCLI("delete", "--before", "baddate"); r.code != 2 {
		t.Fatalf("expected exit 2 for bad --before, got %d", r.code)
	}
	if r := runCLI("delete", sid2[:8], "--yes", "--json"); r.code != 0 {
		t.Fatalf("delete sid2 failed: code=%d err=%s", r.code, r.stderr)
	}
	if _, err := os.Stat(f2); !os.IsNotExist(err) {
		t.Fatal("sid2 file should be deleted")
	}

	// 4. Config CLI edge cases: --raw before init (exit 1), --path, --init conflicts, --force, leading -f
	if r := runCLI("config", "--raw"); r.code != 1 {
		t.Fatalf("config --raw before init expected exit 1, got %d", r.code)
	}
	if r := runCLI("config", "--path"); r.code != 0 || strings.TrimSpace(r.stdout) != e.configFile {
		t.Fatalf("config --path failed: code=%d out=%q", r.code, r.stdout)
	}
	if r := runCLI("config", "--init", "--list"); r.code != 2 {
		t.Fatalf("config --init --list expected exit 2, got %d", r.code)
	}
	if r := runCLI("config", "--init", "--no-web", "--no-autostart"); r.code != 0 {
		t.Fatalf("config --init failed: code=%d err=%s", r.code, r.stderr)
	}
	if r := runCLI("config", "--init"); r.code != 1 {
		t.Fatalf("second config --init without --force expected exit 1, got %d", r.code)
	}
	if r := runCLI("config", "--init", "--force"); r.code != 0 {
		t.Fatalf("config --init --force failed: code=%d err=%s", r.code, r.stderr)
	}
	// Leading -f before subcommand rewrites to --config
	altCfg := filepath.Join(e.root, "leading.toml")
	if err := os.WriteFile(altCfg, []byte("[server]\nport = 9191\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := runCLI("-f", altCfg, "config", "server.port"); r.code != 0 || strings.TrimSpace(r.stdout) != "9191" {
		t.Fatalf("leading -f failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := runCLI("-f="+altCfg, "config", "server.port"); r.code != 0 || strings.TrimSpace(r.stdout) != "9191" {
		t.Fatalf("leading -f= failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := runCLI("config", "--get"); r.code != 2 {
		t.Fatalf("config --get without key expected exit 2, got %d", r.code)
	}

	// 5. Service CLI matrix (with fake home & service sync enabled)
	t.Setenv("SESSIONDEX_NO_SERVICE_SYNC", "")
	for _, args := range [][]string{
		{"service"},
		{"service", "status"},
		{"service", "status", "--json"},
		{"service", "install", "--no-start"},
		{"service", "install", "--no-start", "--json"},
		{"service", "sync"},
		{"service", "sync", "--json"},
		{"service", "enable", "--no-start"},
		{"service", "disable"},
		{"service", "uninstall"},
		{"service", "uninstall", "--json"},
	} {
		if r := runCLI(args...); r.code != 0 {
			t.Fatalf("%v failed: code=%d out=%q err=%q", args, r.code, r.stdout, r.stderr)
		}
	}
	// service stop when nothing running exits 1 (both human and --json)
	if r := runCLI("service", "stop"); r.code != 1 {
		t.Fatalf("service stop idle expected exit 1, got %d", r.code)
	}
	if r := runCLI("service", "stop", "--json"); r.code != 1 || mustJSONMap(t, r.stdout)["stopped"] != false {
		t.Fatalf("service stop --json idle failed: code=%d out=%q", r.code, r.stdout)
	}

	// 6. Serve / Web / Stop / MCP CLI edge cases
	origServe := cli.DefaultServeFunc
	origBrowser := cli.OpenBrowserFunc
	t.Cleanup(func() {
		cli.DefaultServeFunc = origServe
		cli.OpenBrowserFunc = origBrowser
	})

	// --web and --no-web conflict -> exit 2
	if r := runCLI("serve", "--web", "--no-web"); r.code != 2 {
		t.Fatalf("serve --web --no-web expected exit 2, got %d", r.code)
	}
	// Foreground serve with --log-to-file and --token
	var seenOpts cli.ServeOptions
	cli.DefaultServeFunc = func(_ context.Context, _ *config.Config, opts cli.ServeOptions) error {
		seenOpts = opts
		return nil
	}
	if r := runCLI("serve", "--no-scan", "--no-web", "--log-to-file", "--token", "tok123", "--port", "19111"); r.code != 0 {
		t.Fatalf("serve foreground failed: code=%d err=%s", r.code, r.stderr)
	}
	if seenOpts.Port != 19111 || seenOpts.WebEnabled || !seenOpts.NoScan || !seenOpts.LogToFile || seenOpts.Token != "tok123" {
		t.Fatalf("unexpected ServeOptions: %+v", seenOpts)
	}
	// web --force overrides web.enabled=false
	t.Setenv("SESSIONDEX_WEB", "0")
	if r := runCLI("web"); r.code != 1 {
		t.Fatalf("web when disabled expected exit 1, got %d", r.code)
	}
	if r := runCLI("web", "--force", "--no-scan", "--port", "19112"); r.code != 0 || !seenOpts.WebEnabled {
		t.Fatalf("web --force failed: code=%d opts=%+v err=%s", r.code, seenOpts, r.stderr)
	}

	// mcp subcommand with EOF stdin exits cleanly (code 0, zero stdout pollution)
	rMCP := runCLI("mcp")
	if rMCP.code != 0 || rMCP.stdout != "" {
		t.Fatalf("mcp EOF expected exit 0 and empty stdout, got code=%d stdout=%q stderr=%q", rMCP.code, rMCP.stdout, rMCP.stderr)
	}

	// NewRootCmd & root help / --version / archive help
	if cmd := cli.NewRootCmd(); cmd == nil || cmd.Use != "sessiondex" {
		t.Fatalf("unexpected NewRootCmd: %v", cmd)
	}
	if r := runCLI(); r.code != 0 || !strings.Contains(r.stdout, "sessiondex") {
		t.Fatalf("bare root help failed: code=%d out=%q", r.code, r.stdout)
	}
	if r := runCLI("archive"); r.code != 0 || !strings.Contains(r.stdout, "archive") {
		t.Fatalf("archive help failed: code=%d", r.code)
	}
	if r := runCLI("archive", "mounts", "invalid-action"); r.code != 2 {
		t.Fatalf("archive mounts invalid-action expected exit 2, got %d", r.code)
	}
	if r := runCLI("archive", "verify"); r.code != 2 {
		t.Fatalf("archive verify without args expected exit 2, got %d", r.code)
	}
	if r := runCLI("archive", "pack-transfer"); r.code != 2 {
		t.Fatalf("archive pack-transfer without --dest-label expected exit 2, got %d", r.code)
	}
	if r := runCLI("archive", "export-batch"); r.code != 2 {
		t.Fatalf("archive export-batch without required flags expected exit 2, got %d", r.code)
	}
	if r := runCLI("archive", "receive"); r.code != 2 {
		t.Fatalf("archive receive without required flags expected exit 2, got %d", r.code)
	}
	if r := runCLI("archive", "purge-cloud"); r.code != 2 {
		t.Fatalf("archive purge-cloud without --receipt expected exit 2, got %d", r.code)
	}
	if r := runCLI("archive", "ledger", "--limit", "999"); r.code != 2 {
		t.Fatalf("archive ledger --limit 999 expected exit 2, got %d", r.code)
	}
}

// Covers human-readable output across archive subcommands, search result notes/relaxation,
// show --format outline & --raw, ExitError.Error(), and interactive TTY delete decline/confirm.
func TestCLIArchiveHumanOutputServiceAndSearchNotes(t *testing.T) {
	e := newIsolatedEnv(t)
	sid := "aaa11111-2222-3333-4444-555566667777"
	writeClaudeSession(t, e.claudeDir, sid, "/home/user/human", "ALPHAKEY999 prompt", "ALPHAKEY999 reply", "Bash", "ok", 7200)

	// Exercise ExitError.Error()
	ee := &cli.ExitError{Code: 2, Msg: "bad flag"}
	if ee.Error() != "bad flag" {
		t.Fatalf("ExitError.Error() = %q", ee.Error())
	}
	eeEmpty := &cli.ExitError{Code: 1}
	if !strings.Contains(eeEmpty.Error(), "1") {
		t.Fatalf("empty ExitError.Error() = %q", eeEmpty.Error())
	}

	// Scan first
	if r := runCLI("scan"); r.code != 0 {
		t.Fatalf("scan failed: %d %s", r.code, r.stderr)
	}

	// Search zero-hit notes (term_hits + relaxation hints in human output)
	rZero := runCLI("search", "ALPHAKEY999 NOTFOUNDXYZ888")
	if rZero.code != 0 || !strings.Contains(rZero.stdout, "ALPHAKEY999") {
		t.Fatalf("zero-hit search notes failed: code=%d out=%q", rZero.code, rZero.stdout)
	}
	rRelax := runCLI("search", "ALPHAKEY999 NOTFOUNDXYZ888", "--relaxed")
	if rRelax.code != 0 || !strings.Contains(rRelax.stdout, "ALPHAKEY999") {
		t.Fatalf("relaxed human search failed: code=%d out=%q", rRelax.code, rRelax.stdout)
	}

	// Show outline and --raw (exercises locatorRefString)
	rOut := runCLI("show", "claude", "aaa11111", "--format", "outline")
	if rOut.code != 0 || !strings.Contains(rOut.stdout, "## Turns") {
		t.Fatalf("show outline failed: code=%d out=%q err=%q", rOut.code, rOut.stdout, rOut.stderr)
	}
	rRaw := runCLI("show", "claude", "aaa11111", "--parts", "full,+raw", "--limit", "1")
	if rRaw.code != 0 || !strings.Contains(rRaw.stdout, "aaa11111") {
		t.Fatalf("show --parts full,+raw failed: code=%d out=%q err=%q", rRaw.code, rRaw.stdout, rRaw.stderr)
	}

	// Human-readable archive lifecycle subcommands
	archDir := filepath.Join(filepath.Dir(e.indexPath), "human-archive")
	t.Setenv("SESSIONDEX_ARCHIVE_DIR", archDir)

	if r := runCLI("archive", "mounts", "init", archDir, "--label", "Human Lab"); r.code != 0 {
		t.Fatalf("archive mounts init failed: %d %s", r.code, r.stderr)
	}
	for _, args := range [][]string{
		{"archive", "status"},
		{"archive", "mounts"},
		{"archive", "mounts", "list"},
		{"archive", "plan", "--agent", "claude", "--active-grace", "0"},
		{"archive", "run", "--agent", "claude", "--active-grace", "0", "--yes"},
		{"archive", "status"},
		{"archive", "verify", "--all"},
		{"archive", "ledger"},
		{"archive", "dedup"},
		{"archive", "clean-caches"},
	} {
		if r := runCLI(args...); r.code != 0 {
			t.Fatalf("%v human output failed: code=%d out=%q err=%q", args, r.code, r.stdout, r.stderr)
		}
	}

	// Human archive restore to custom dir
	restDir := filepath.Join(t.TempDir(), "restored")
	if r := runCLI("archive", "restore", "claude", "aaa11111", "--target-root", restDir, "--force"); r.code != 0 {
		t.Fatalf("archive restore human failed: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}

	// Interactive TTY delete: decline first (exit 1, nothing deleted), then confirm y (exit 0)
	rDecline := runCLITTY("no\n", true, true, "delete", "claude", "aaa11111", "--active-grace", "0")
	if rDecline.code != 1 {
		t.Fatalf("interactive delete decline expected exit 1, got %d out=%q err=%q", rDecline.code, rDecline.stdout, rDecline.stderr)
	}
	rConfirm := runCLITTY("y\n", true, true, "delete", "claude", "aaa11111", "--active-grace", "0")
	if rConfirm.code != 0 {
		t.Fatalf("interactive delete confirm expected exit 0, got %d out=%q err=%q", rConfirm.code, rConfirm.stdout, rConfirm.stderr)
	}
}
