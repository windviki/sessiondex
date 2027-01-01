package provider

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

func findMeta(t *testing.T, p Provider, sid string) model.SessionMeta {
	t.Helper()
	metas, err := p.Discover()
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	for _, m := range metas {
		if m.SessionID == sid {
			return m
		}
	}
	t.Fatalf("session %q not found in %+v", sid, metas)
	return model.SessionMeta{}
}

func TestAntigravityDiscoverMainAndJudge(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts, "antigravity")["antigravity"]
	metas, err := p.Discover()
	if err != nil || len(metas) != 2 {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	byID := map[string]model.SessionMeta{}
	for _, m := range metas {
		byID[m.SessionID] = m
	}
	main := byID[fx.antigravity["session_id"]]
	judge := byID[fx.antigravity["judge_id"]]
	if main.Title != "Coverage Review" || main.Cwd != "/home/user/agy-proj" || main.Subagent || main.FilePath != fx.antigravity["main"] {
		t.Fatalf("unexpected main meta: %+v", main)
	}
	if !judge.Subagent || judge.Title != "" || judge.ParentSessionID != fx.antigravity["session_id"] {
		t.Fatalf("unexpected judge meta: %+v", judge)
	}
}

func TestAntigravityWithoutOrUnreadableSummariesAndClippedFallback(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts, "antigravity")["antigravity"]

	// Remove summaries DB -> annotation title fallback, no cwd, judge not flagged subagent.
	if err := os.Remove(fx.antigravity["db"]); err != nil {
		t.Fatal(err)
	}
	main := findMeta(t, p, fx.antigravity["session_id"])
	judge := findMeta(t, p, fx.antigravity["judge_id"])
	if main.Title != "Coverage Review (annotation)" || main.Cwd != "" {
		t.Fatalf("unexpected main without summaries: %+v", main)
	}
	if judge.Subagent {
		t.Fatalf("expected judge.Subagent=false without summaries")
	}
	out, _ := scanCollect(t, p, fx.antigravity["sub"], &judge, nil)
	if len(out) != 1 || out[0].Role != "assistant" || out[0].Locator.Line != 3 {
		t.Fatalf("unexpected judge out without subagent flag: %+v", out)
	}

	// Unreadable summaries DB does not break discovery.
	if err := os.WriteFile(fx.antigravity["db"], []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	metas, err := p.Discover()
	if err != nil || len(metas) != 2 {
		t.Fatalf("expected 2 metas on corrupt summaries db, got %d (%v)", len(metas), err)
	}

	// Clipped transcript stands in when transcript_full.jsonl is missing.
	mainBytes, err := os.ReadFile(fx.antigravity["main"])
	if err != nil {
		t.Fatal(err)
	}
	clipped := filepath.Join(filepath.Dir(fx.antigravity["main"]), "transcript.jsonl")
	if err := os.WriteFile(clipped, mainBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fx.antigravity["main"]); err != nil {
		t.Fatal(err)
	}
	mainMeta := findMeta(t, p, fx.antigravity["session_id"])
	if mainMeta.FilePath != clipped {
		t.Fatalf("FilePath = %q, want %q", mainMeta.FilePath, clipped)
	}
	clippedOut, _ := scanCollect(t, p, clipped, &mainMeta, nil)
	if len(clippedOut) < 2 || !strings.Contains(clippedOut[1].Tools[1].Output, "AGYOUT7e2a") {
		t.Fatalf("unexpected clipped out: %+v", clippedOut)
	}
}

func TestAntigravityDeletedConversationSkipped(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts, "antigravity")["antigravity"]
	base := filepath.Dir(fx.antigravity["db"])

	// Delete judge's .db and drop it from conversation_summaries while leaving brain/ transcript.
	if err := os.Remove(filepath.Join(base, "conversations", fx.antigravity["judge_id"]+".db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fx.antigravity["db"]); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", fx.antigravity["db"])
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id text, title text, workspace_uris text, parent_conversation_id text)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?)`, fx.antigravity["session_id"], "Coverage Review", `["file:///home/user/agy-proj"]`, "")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	metas, err := p.Discover()
	if err != nil || len(metas) != 1 || metas[0].SessionID != fx.antigravity["session_id"] {
		t.Fatalf("expected only main session after judge deletion, got %+v %v", metas, err)
	}

	// Main still indexed when listed in summaries even if conversations/<id>.db is missing.
	if err := os.Remove(filepath.Join(base, "conversations", fx.antigravity["session_id"]+".db")); err != nil {
		t.Fatal(err)
	}
	metas, err = p.Discover()
	if err != nil || len(metas) != 1 || metas[0].SessionID != fx.antigravity["session_id"] {
		t.Fatalf("expected main session kept via summaries, got %+v %v", metas, err)
	}

	// Unreadable summaries -> keep both rather than lose sessions.
	if err := os.WriteFile(fx.antigravity["db"], []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	metas, err = p.Discover()
	if err != nil || len(metas) != 2 {
		t.Fatalf("expected 2 metas with unreadable summaries, got %d (%v)", len(metas), err)
	}
}

func TestAntigravityWorkspaceURIDecodingAndNoStorage(t *testing.T) {
	if metas, err := NewAntigravityProvider(filepath.Join(t.TempDir(), "nowhere"), "").Discover(); err != nil || len(metas) != 0 {
		t.Fatalf("expected empty discover for missing dir, got %+v %v", metas, err)
	}
	cases := []struct {
		raw  any
		want string
	}{
		{`["file:///home/user/a%20b/proj"]`, "/home/user/a b/proj"},
		{`["vscode-remote://ssh/x/home", "file:///home/user/proj#frag"]`, "/home/user/proj"},
		{`["/plain/path"]`, ""},
		{"not json", ""},
		{nil, ""},
		{`["file:///C:/work/My%20Project"]`, "C:/work/My Project"},
		{`["file://server/share/Project"]`, "//server/share/Project"},
	}
	for _, tc := range cases {
		if got := WorkspaceFromRaw(tc.raw); got != tc.want {
			t.Errorf("WorkspaceFromRaw(%v) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestAntigravityParseMainJudgeRawErrorAndRewind(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts, "antigravity")["antigravity"]

	// Main transcript.
	mainMeta := findMeta(t, p, fx.antigravity["session_id"])
	out, _ := scanCollect(t, p, fx.antigravity["main"], &mainMeta, nil)
	if len(out) != 3 || out[0].Role != "user" || out[0].Locator.Line != 1 ||
		out[1].Role != "assistant" || out[1].Locator.Line != 3 ||
		out[2].Role != "assistant" || out[2].Locator.Line != 6 {
		t.Fatalf("unexpected main out: %+v", out)
	}
	if out[0].Text != "统计 agycover 模块的测试覆盖率" || out[0].TSMs != ParseISOMS("2026-10-23T09:00:00Z") {
		t.Fatalf("unexpected user: %+v", out[0])
	}
	planner, final := out[1], out[2]
	if planner.Reasoning != "先看覆盖率报告" || planner.Model != "gemini-test-high" || len(planner.Tools) != 2 {
		t.Fatalf("unexpected planner: %+v", planner)
	}
	if planner.Tools[0].InputSummary != "/home/user/agy-proj/coverage.txt" || planner.Tools[1].InputSummary != "pytest agycover --cov" {
		t.Fatalf("unexpected tool summaries: %+v", planner.Tools)
	}
	if !strings.Contains(planner.Tools[0].Output, "AGYNEAR4b1c") || !strings.Contains(planner.Tools[1].Output, "AGYOUT7e2a") {
		t.Fatalf("unexpected tool outputs: %+v", planner.Tools)
	}
	if !strings.HasPrefix(final.Text, "覆盖率 61%") || len(final.Tools) != 0 {
		t.Fatalf("unexpected final: %+v", final)
	}

	// Judge transcript: delegated task is the user turn.
	judgeMeta := findMeta(t, p, fx.antigravity["judge_id"])
	jOut, _ := scanCollect(t, p, fx.antigravity["sub"], &judgeMeta, nil)
	if len(jOut) != 2 || jOut[0].Role != "user" || jOut[0].Locator.Line != 2 ||
		jOut[0].Text != "评审包：/home/user/agy-proj/packet.md；只写报告文件。" ||
		jOut[1].Tools[0].Output != "AGYJUDGE5d0a packet body" {
		t.Fatalf("unexpected judge out: %+v", jOut)
	}

	// Raw record round-trip + ErrNotFound.
	items, err := p.IterMessages(mainMeta, true)
	if err != nil || len(items) == 0 {
		t.Fatalf("IterMessages: %v", err)
	}
	if items[0].Raw["type"] != "USER_INPUT" {
		t.Fatalf("unexpected raw: %v", items[0].Raw)
	}
	rr, err := p.ReadRaw(items[0].Record.Locator)
	if err != nil || rr["type"] != "USER_INPUT" {
		t.Fatalf("ReadRaw: %v %v", rr, err)
	}
	badLoc := items[0].Record.Locator
	badLoc.Line = 999
	if _, err := p.ReadRaw(badLoc); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Error output on failed GENERIC step.
	tmp := t.TempDir()
	errPath := filepath.Join(tmp, "err_transcript.jsonl")
	rawLines, err := os.ReadFile(fx.antigravity["main"])
	if err != nil {
		t.Fatal(err)
	}
	split := strings.Split(strings.TrimRight(string(rawLines), "\n"), "\n")
	var l2, l3, l4 map[string]any
	_ = jsonUnmarshal(split[2], &l2)
	_ = jsonUnmarshal(split[3], &l3)
	_ = jsonUnmarshal(split[4], &l4)
	delete(l4, "content")
	l4["error"] = "file does not exist AGYERR6f4b"
	writeJSONL(t, errPath, []map[string]any{l2, l3, l4})
	loneMeta := model.SessionMeta{Agent: "antigravity", SessionID: fx.antigravity["session_id"], Cwd: "/home/user/agy-proj", FilePath: errPath, Sources: []string{errPath}}
	errOut, _ := scanCollect(t, p, errPath, &loneMeta, nil)
	if errOut[0].Tools[1].Output != "error: file does not exist AGYERR6f4b" || !errOut[0].Tools[1].IsError {
		t.Fatalf("unexpected error tool output: %+v", errOut[0].Tools[1])
	}

	// Mid-run rewind + partial trailing line.
	rewindPath := filepath.Join(tmp, "rewind_transcript.jsonl")
	writeJSONL(t, rewindPath, []map[string]any{l2})
	loneMeta.FilePath = rewindPath
	loneMeta.Sources = []string{rewindPath}
	rOut1, st := scanCollect(t, p, rewindPath, &loneMeta, nil)
	if len(rOut1) != 1 || rOut1[0].Tools[0].Output != "" || rOut1[0].Tools[1].Output != "" {
		t.Fatalf("unexpected mid-run out: %+v", rOut1)
	}
	if stateInt(st, "line") != 1 || stateInt(st, "rewind_line") != 1 {
		t.Fatalf("unexpected rewind state: %+v", st)
	}
	appendJSONL(t, rewindPath, []map[string]any{l3, l4})
	// Also append partial trailing line (no newline) — must wait.
	partial := `{"step_index":6,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\n继续 AGYTAIL8c2d\n</USER_REQUEST>"}`
	fh, err := os.OpenFile(rewindPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fh.WriteString(partial[:35])
	fh.Close()

	rOut2, st2 := scanCollect(t, p, rewindPath, &loneMeta, st)
	if len(rOut2) != 1 || rOut2[0].Locator.Line != 1 || !strings.Contains(rOut2[0].Tools[0].Output, "AGYNEAR4b1c") || !strings.Contains(rOut2[0].Tools[1].Output, "AGYERR6f4b") {
		t.Fatalf("unexpected replayed out: %+v", rOut2)
	}
	if _, hasRewind := st2["rewind_line"]; hasRewind || stateInt(st2, "line") != 3 {
		t.Fatalf("expected clean state at line 3, got %+v", st2)
	}

	// Finish partial trailing line.
	fh, err = os.OpenFile(rewindPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fh.WriteString(partial[35:] + "\n")
	fh.Close()
	rOut3, st3 := scanCollect(t, p, rewindPath, &loneMeta, st2)
	if len(rOut3) != 1 || rOut3[0].Text != "继续 AGYTAIL8c2d" || stateInt(st3, "line") != 4 {
		t.Fatalf("unexpected partial resume out: %+v %+v", rOut3, st3)
	}
}

func TestAntigravityDesktopDualRootDedupAndIsolation(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "fake-home")
	desktop := filepath.Join(fakeHome, ".gemini", "antigravity")
	convID := "desktop-conv-1"
	transcript := filepath.Join(desktop, "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o755); err != nil {
		t.Fatal(err)
	}
	bomLine := append([]byte{0xEF, 0xBB, 0xBF}, mustJSON(t, map[string]any{
		"type": "USER_INPUT", "created_at": "2026-10-23T09:00:00Z",
		"content": "<USER_REQUEST>\nDesktop prompt\n</USER_REQUEST>",
	})...)
	bomLine = append(bomLine, '\n')
	if err := os.WriteFile(transcript, bomLine, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(desktop, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(desktop, "conversations", convID+".db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"SESSIONDEX_FAKE_HOME": fakeHome}
	opts := Options{
		EnvLookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	}
	provs := BuildProviders(opts, "antigravity")
	if _, ok := provs["antigravity"]; !ok {
		t.Fatalf("expected antigravity discovered via desktop dir")
	}
	metas, err := provs["antigravity"].Discover()
	if err != nil || len(metas) != 1 || metas[0].SessionID != convID {
		t.Fatalf("unexpected desktop metas: %+v %v", metas, err)
	}
	raw, err := provs["antigravity"].ReadRaw(model.NewJSONLLocator(transcript, 1))
	if err != nil || raw["type"] != "USER_INPUT" {
		t.Fatalf("unexpected BOM ReadRaw: %v %v", raw, err)
	}

	// Duplicate convID across CLI + Desktop roots is deduplicated.
	cliTranscript := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(cliTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cliTranscript, bomLine, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fakeHome, ".gemini", "antigravity-cli", "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".gemini", "antigravity-cli", "conversations", convID+".db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	metas2, err := BuildProviders(opts, "antigravity")["antigravity"].Discover()
	if err != nil || len(metas2) != 1 {
		t.Fatalf("expected deduped 1 meta across dual roots, got %+v %v", metas2, err)
	}

	// SESSIONDEX_PROVIDERS_DIR isolates from ~/.gemini/antigravity.
	isolated := filepath.Join(tmp, "isolated-providers")
	if err := os.MkdirAll(filepath.Join(isolated, "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}
	env["SESSIONDEX_PROVIDERS_DIR"] = isolated
	isoMetas, err := BuildProviders(opts, "antigravity")["antigravity"].Discover()
	if err != nil || len(isoMetas) != 0 {
		t.Fatalf("expected 0 metas when isolated, got %+v %v", isoMetas, err)
	}
}

func jsonUnmarshal(s string, dst any) error {
	return jsonUnmarshalBytes([]byte(s), dst)
}

func jsonUnmarshalBytes(b []byte, dst any) error {
	return jsonUnmarshalRaw(b, dst)
}
