package archive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/model"
)

const interopPythonBin = "/home/coder/sessiondex/.venv/bin/python"

func repoSrcPath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// internal/archive -> ../../src/sessiondex/archive/format.py
	src := filepath.Clean(filepath.Join(wd, "..", "..", "src"))
	sentinel := filepath.Join(src, "sessiondex", "archive", "format.py")
	if fi, err := os.Stat(sentinel); err != nil || fi.IsDir() {
		t.Skipf("python reference package not found at %s", sentinel)
	}
	return src
}

func runPythonHelper(t *testing.T, script string, args ...string) string {
	t.Helper()
	if _, err := os.Stat(interopPythonBin); err != nil {
		t.Skipf("skipping Python interop test: %s not found", interopPythonBin)
	}
	srcDir := repoSrcPath(t)
	cmdArgs := append([]string{"-c", script}, args...)
	cmd := exec.Command(interopPythonBin, cmdArgs...)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+srcDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python interop script failed: %v\noutput:\n%s", err, string(out))
	}
	return string(out)
}

func TestPythonToGoAndGoToPythonBidirectionalInterop(t *testing.T) {
	if _, err := os.Stat(interopPythonBin); err != nil {
		t.Skipf("skipping Python interop test: %s not found", interopPythonBin)
	}
	_ = repoSrcPath(t)
	ClearFrameCache()
	tmp := t.TempDir()

	// -----------------------------------------------------------------------
	// (a) Python writes a multi-frame .sdx bundle + transfer manifest -> Go reads & verifies!
	// -----------------------------------------------------------------------
	pyArchRoot := filepath.Join(tmp, "py_archive")
	pyOutJSON := runPythonHelper(t, `
import json, os, sys
from pathlib import Path
from sessiondex.archive.format import CanonicalSessionInput, RawEntry, write_bundle
from sessiondex.archive.mounts import ensure_archive_root
from sessiondex.archive.transfer import pack_transfer
from sessiondex.model import MessageRecord, SessionMeta, ToolCall, UsageStats

root = Path(sys.argv[1])
ensure_archive_root(root, label="py-host", mount_id="py-m1")

msgs = []
raw_refs = []
extras = []
for i in range(18):
    big = f"[PY_TOOL_{i:02d}] " + (f"py-chunk-{i:02d}-0123456789abcdef " * 600)
    is_asst = (i % 2 == 1)
    msgs.append(MessageRecord(
        agent="claude",
        session_id="interop-root-001",
        ts_ms=1767139200000 + i * 1000,
        role="assistant" if is_asst else "user",
        text=f"Python turn {i} <tag>&中文 café",
        reasoning=f"py thinking {i}" if is_asst else "",
        tools=[ToolCall(
            name="run_command",
            call_id=f"py_call_{i}",
            input_summary=f"echo {i}",
            input={"cmd": f"echo {i}", "n": i},
            output=big,
            is_error=(i == 5),
        )] if is_asst else [],
        cwd="/tmp/cafe\u0301",
        model="claude-opus-4-6",
        usage=UsageStats(
            input_tokens=1000 + i,
            fresh_input_tokens=200,
            cache_read_tokens=800 + i,
            cache_write_tokens=50,
            output_tokens=120,
            reasoning_tokens=30,
            cost_usd=0.0042,
        ) if is_asst else None,
        tool_results=[{"call_id": f"py_call_{i}", "ok": True}] if is_asst else [],
    ))
    raw_refs.append({"member": "raw/transcripts.tar.zst", "entry": "session.jsonl", "line": i + 1})
    extras.append({"step": i})

sub = CanonicalSessionInput(
    meta=SessionMeta(
        agent="claude",
        session_id="interop-sub-002",
        title="Subagent session",
        cwd="/tmp/sub",
        first_ts=1767139200000,
        last_ts=1767139201000,
        subagent=True,
        parent_session_id="interop-root-001",
    ),
    messages=[
        MessageRecord(
            agent="claude",
            session_id="interop-sub-002",
            ts_ms=1767139200000,
            role="user",
            text="sub hello",
            cwd="/tmp/sub",
            subagent=True,
        )
    ],
)

png_bytes = b"\x89PNG\r\n\x1a\n" + bytes(range(256)) * 4
db_bytes = b"SQLite format 3\x00" + b"DBDATA" * 512
transcript = "\n".join(json.dumps({"line": i + 1, "v": f"L{i}"}) for i in range(18)).encode("utf-8")

res = write_bundle(
    root,
    "claude",
    [
        CanonicalSessionInput(
            meta=SessionMeta(
                agent="claude",
                session_id="interop-root-001",
                title="Python Interop Root",
                cwd="/tmp/cafe\u0301",
                first_ts=1767139200000,
                last_ts=1767139217000,
            ),
            messages=msgs,
            raw_refs=raw_refs,
            extra_per_msg=extras,
        ),
        sub,
    ],
    [
        RawEntry(relpath="session.jsonl", data=transcript, category="transcript"),
        RawEntry(relpath="notes/cafe\u0301.md", data=b"# Hello from Python\n", category="sidecar"),
        RawEntry(relpath="state/app.db", data=db_bytes, category="native_db"),
        RawEntry(relpath="media/img.png", data=png_bytes, category="media"),
        RawEntry(relpath="media/img_dup.png", data=png_bytes, category="sidecar"),
        RawEntry(relpath="debug/link", symlink_target="../other.log", category="sidecar"),
    ],
    source_host="py-box",
    include_native_db=True,
    restore_spec={"origin": "python", "v": 1},
    frame_target_kb=64,
)

packed = pack_transfer(root, dest_label="go-pc")
print(json.dumps({
    "path": str(res.path),
    "relpath": res.relpath,
    "bundle_sha256": res.bundle_sha256,
    "canonical_tree_sha256": res.canonical_tree_sha256,
    "s0_canonical_sha256": res.manifest["sessions"][0]["canonical_sha256"],
    "s1_canonical_sha256": res.manifest["sessions"][1]["canonical_sha256"],
    "manifest_path": packed["manifest_path"],
}))
`, pyArchRoot)

	var pyRes struct {
		Path                string `json:"path"`
		Relpath             string `json:"relpath"`
		BundleSHA256        string `json:"bundle_sha256"`
		CanonicalTreeSHA256 string `json:"canonical_tree_sha256"`
		S0CanonicalSHA256   string `json:"s0_canonical_sha256"`
		S1CanonicalSHA256   string `json:"s1_canonical_sha256"`
		ManifestPath        string `json:"manifest_path"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(pyOutJSON)), &pyRes); err != nil {
		t.Fatalf("failed parsing python output %q: %v", pyOutJSON, err)
	}

	// Verify Python's bundle in Go (deep=true)
	vGo, err := VerifyBundle(pyRes.Path, true)
	if err != nil || !vGo.OK {
		t.Fatalf("Go VerifyBundle failed on Python .sdx: %v", err)
	}
	if vGo.BundleSHA256 != pyRes.BundleSHA256 {
		t.Fatalf("bundle SHA mismatch: go=%s py=%s", vGo.BundleSHA256, pyRes.BundleSHA256)
	}
	if vGo.CanonicalTreeSHA256 != pyRes.CanonicalTreeSHA256 {
		t.Fatalf("canonical_tree_sha256 mismatch: go=%s py=%s", vGo.CanonicalTreeSHA256, pyRes.CanonicalTreeSHA256)
	}
	if vGo.SessionCount != 2 {
		t.Fatalf("SessionCount=%d want 2", vGo.SessionCount)
	}

	// Verify Go ReadManifest, ReadRawManifest, ReadFramesIndex, ReadCanonicalMessages, ReadCanonicalFrame, ReadArtifact
	manGo, err := ReadManifest(pyRes.Path)
	if err != nil || manGo.Agent != "claude" || manGo.RootSessionID != "interop-root-001" {
		t.Fatalf("Go ReadManifest failed on Python .sdx: %+v err=%v", manGo, err)
	}
	framesGo, err := ReadFramesIndex(pyRes.Path, 0)
	if err != nil || len(framesGo) < 3 {
		t.Fatalf("Go ReadFramesIndex expected >=3 frames from Python .sdx, got %d err=%v", len(framesGo), err)
	}
	msgsGo, err := ReadCanonicalMessages(pyRes.Path, 0, &ReadMessagesOptions{MountID: "py-m1", Relpath: pyRes.Relpath})
	if err != nil || len(msgsGo) != 18 {
		t.Fatalf("Go ReadCanonicalMessages on Python .sdx: len=%d err=%v", len(msgsGo), err)
	}
	if msgsGo[5].Record.Text != "Python turn 5 <tag>&中文 café" {
		t.Fatalf("msg 5 text mismatch: %q", msgsGo[5].Record.Text)
	}
	if len(msgsGo[5].Record.Tools) != 1 || !msgsGo[5].Record.Tools[0].IsError || !strings.HasPrefix(msgsGo[5].Record.Tools[0].Output, "[PY_TOOL_05]") {
		t.Fatalf("msg 5 tool mismatch: %+v", msgsGo[5].Record.Tools)
	}
	if msgsGo[5].Record.Usage == nil || msgsGo[5].Record.Usage.InputTokens != 1005 || msgsGo[5].Record.Usage.CostUSD == nil || *msgsGo[5].Record.Usage.CostUSD != 0.0042 {
		t.Fatalf("msg 5 usage mismatch: %+v", msgsGo[5].Record.Usage)
	}

	// O(1) ReadCanonicalFrame & ReadCanonicalLine on last message
	lastLoc := msgsGo[17].Record.Locator
	frameLines, err := ReadCanonicalFrame(pyRes.Path, 0, lastLoc.Frame)
	if err != nil || len(frameLines) == 0 {
		t.Fatalf("Go ReadCanonicalFrame failed on Python .sdx: %v", err)
	}
	line17, err := ReadCanonicalLine(pyRes.Path, 0, lastLoc.Frame, lastLoc.LineInFrame)
	if err != nil || anyToString(line17["text"]) != "Python turn 17 <tag>&中文 café" {
		t.Fatalf("Go ReadCanonicalLine(17) mismatch: %+v err=%v", line17, err)
	}
	ctx17, err := ReadContextTextByLocator(pyRes.Path, lastLoc, 100_000)
	if err != nil || !strings.Contains(ctx17, "[PY_TOOL_17]") {
		t.Fatalf("Go ReadContextTextByLocator(17) failed: err=%v", err)
	}

	// ReadArtifact & ListArtifacts & ExtractRawEntries on Python's bundle
	artsGo, err := ListArtifacts(pyRes.Path)
	if err != nil || len(artsGo) != 5 {
		t.Fatalf("Go ListArtifacts expected 5 (excluding symlink), got %d err=%v", len(artsGo), err)
	}
	mdBytes, mdMime, err := ReadArtifact(pyRes.Path, "notes/cafe\u0301.md", 0)
	if err != nil || string(mdBytes) != "# Hello from Python\n" || !strings.HasPrefix(mdMime, "text/markdown") {
		t.Fatalf("Go ReadArtifact sidecar failed: %q mime=%q err=%v", string(mdBytes), mdMime, err)
	}
	rawL10, err := ReadRawMemberEntry(pyRes.Path, "raw/transcripts.tar.zst", "session.jsonl", 10)
	if err != nil {
		t.Fatalf("Go ReadRawMemberEntry failed: %v", err)
	}
	if m10, ok := rawL10.(map[string]any); !ok || anyToString(m10["v"]) != "L9" {
		t.Fatalf("unexpected raw line 10: %#v", rawL10)
	}
	extGo, err := ExtractRawEntries(pyRes.Path, filepath.Join(tmp, "go_extracted_py"))
	if err != nil || extGo.ExtractedCount != 5 || len(extGo.SymlinksSkipped) != 1 {
		t.Fatalf("Go ExtractRawEntries on Python .sdx failed: %+v err=%v", extGo, err)
	}

	// Go verifies & installs Python's transfer manifest!
	goRecvRoot := filepath.Join(tmp, "go_received_from_py")
	goReceipt, err := VerifyAndInstallBatch(goRecvRoot, pyRes.ManifestPath, pyArchRoot, nil)
	if err != nil || !goReceipt.AllVerified || goReceipt.VerifiedCount != 1 {
		t.Fatalf("Go VerifyAndInstallBatch failed on Python transfer manifest: %+v err=%v", goReceipt, err)
	}

	// -----------------------------------------------------------------------
	// (b) Go writes the EXACT same canonical session + raw entries -> verify
	//     BIT-FOR-BIT canonical_sha256 & canonical_tree_sha256 parity AND
	//     invoke Python verify_bundle + read_canonical_messages + purge_cloud(dry_run=True)!
	// -----------------------------------------------------------------------
	goArchRoot := filepath.Join(tmp, "go_archive")
	if _, err := EnsureArchiveRoot(goArchRoot, &MountOptions{Label: "go-host", MountID: "go-m1"}); err != nil {
		t.Fatal(err)
	}

	goMsgs := make([]model.MessageRecord, 18)
	goRawRefs := make([]map[string]any, 18)
	goExtras := make([]map[string]any, 18)
	for i := 0; i < 18; i++ {
		big := fmt.Sprintf("[PY_TOOL_%02d] ", i) + strings.Repeat(fmt.Sprintf("py-chunk-%02d-0123456789abcdef ", i), 600)
		isAsst := i%2 == 1
		role := "user"
		reasoning := ""
		var tools []model.ToolCall
		var usage *model.UsageStats
		var toolResults []map[string]any
		if isAsst {
			role = "assistant"
			reasoning = fmt.Sprintf("py thinking %d", i)
			tools = []model.ToolCall{{
				Name:         "run_command",
				CallID:       fmt.Sprintf("py_call_%d", i),
				InputSummary: fmt.Sprintf("echo %d", i),
				Input:        map[string]any{"cmd": fmt.Sprintf("echo %d", i), "n": i},
				Output:       big,
				IsError:      i == 5,
			}}
			usage = &model.UsageStats{
				InputTokens:      1000 + i,
				FreshInputTokens: 200,
				CacheReadTokens:  800 + i,
				CacheWriteTokens: 50,
				OutputTokens:     120,
				ReasoningTokens:  30,
				CostUSD:          float64Ptr(0.0042),
			}
			toolResults = []map[string]any{{"call_id": fmt.Sprintf("py_call_%d", i), "ok": true}}
		}
		goMsgs[i] = model.MessageRecord{
			Agent:       "claude",
			SessionID:   "interop-root-001",
			TSMs:        1767139200000 + int64(i)*1000,
			Role:        role,
			Text:        fmt.Sprintf("Python turn %d <tag>&中文 café", i),
			Reasoning:   reasoning,
			Tools:       tools,
			ToolResults: toolResults,
			Cwd:         "/tmp/cafe\u0301",
			Model:       "claude-opus-4-6",
			Usage:       usage,
		}
		goRawRefs[i] = map[string]any{"member": "raw/transcripts.tar.zst", "entry": "session.jsonl", "line": i + 1}
		goExtras[i] = map[string]any{"step": i}
	}

	goSub := CanonicalSessionInput{
		Meta: model.SessionMeta{
			Agent:           "claude",
			SessionID:       "interop-sub-002",
			Title:           "Subagent session",
			Cwd:             "/tmp/sub",
			FirstTS:         1767139200000,
			LastTS:          1767139201000,
			Subagent:        true,
			ParentSessionID: "interop-root-001",
		},
		Messages: []model.MessageRecord{{
			Agent:     "claude",
			SessionID: "interop-sub-002",
			TSMs:      1767139200000,
			Role:      "user",
			Text:      "sub hello",
			Cwd:       "/tmp/sub",
			Subagent:  true,
		}},
	}

	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat(func() []byte {
		b := make([]byte, 256)
		for i := range b {
			b[i] = byte(i)
		}
		return b
	}(), 4)...)
	dbBytes := append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte("DBDATA"), 512)...)
	var tLines []string
	for i := 0; i < 18; i++ {
		tLines = append(tLines, fmt.Sprintf(`{"line": %d, "v": "L%d"}`, i+1, i))
	}
	transcriptBytes := []byte(strings.Join(tLines, "\n"))

	goRes, err := WriteBundle(
		goArchRoot,
		"claude",
		[]CanonicalSessionInput{
			{
				Meta: model.SessionMeta{
					Agent:     "claude",
					SessionID: "interop-root-001",
					Title:     "Go Interop Root",
					Cwd:       "/tmp/cafe\u0301",
					FirstTS:   1767139200000,
					LastTS:    1767139217000,
				},
				Messages:    goMsgs,
				RawRefs:     goRawRefs,
				ExtraPerMsg: goExtras,
			},
			goSub,
		},
		[]RawEntry{
			{Relpath: "session.jsonl", Data: transcriptBytes, Category: "transcript"},
			{Relpath: "notes/cafe\u0301.md", Data: []byte("# Hello from Go\n"), Category: "sidecar"},
			{Relpath: "state/app.db", Data: dbBytes, Category: "native_db"},
			{Relpath: "media/img.png", Data: pngBytes, Category: "media"},
			{Relpath: "media/img_dup.png", Data: pngBytes, Category: "sidecar"},
			{Relpath: "debug/link", SymlinkTarget: strPtr("../other.log"), Category: "sidecar"},
		},
		&WriteBundleOptions{
			SourceHost:      "go-box",
			IncludeNativeDB: true,
			RestoreSpec:     map[string]any{"origin": "go", "v": 1},
			FrameTargetKB:   64,
		},
	)
	if err != nil {
		t.Fatalf("Go WriteBundle failed: %v", err)
	}

	// BIT-FOR-BIT canonical SHA-256 & relpath parity between Python and Go!
	if goRes.Manifest.Sessions[0].CanonicalSHA256 != pyRes.S0CanonicalSHA256 {
		t.Fatalf("Session 0 canonical_sha256 mismatch between Go and Python!\ngo=%s\npy=%s",
			goRes.Manifest.Sessions[0].CanonicalSHA256, pyRes.S0CanonicalSHA256)
	}
	if goRes.Manifest.Sessions[1].CanonicalSHA256 != pyRes.S1CanonicalSHA256 {
		t.Fatalf("Session 1 canonical_sha256 mismatch between Go and Python!\ngo=%s\npy=%s",
			goRes.Manifest.Sessions[1].CanonicalSHA256, pyRes.S1CanonicalSHA256)
	}
	if goRes.CanonicalTreeSHA256 != pyRes.CanonicalTreeSHA256 {
		t.Fatalf("canonical_tree_sha256 mismatch between Go and Python!\ngo=%s\npy=%s",
			goRes.CanonicalTreeSHA256, pyRes.CanonicalTreeSHA256)
	}
	if goRes.Relpath != pyRes.Relpath {
		t.Fatalf("bundle relpath mismatch between Go and Python!\ngo=%s\npy=%s",
			goRes.Relpath, pyRes.Relpath)
	}

	// Also pack a transfer manifest & export tar chunks in Go -> have Python receive & verify!
	goPacked, err := PackTransferManifest(goArchRoot, PackTransferOptions{DestLabel: "py-pc"})
	if err != nil {
		t.Fatal(err)
	}
	goExportDir := filepath.Join(tmp, "go_exported_tar")
	if _, err := ExportBatchTarChunks(goArchRoot, goPacked.ManifestPath, goExportDir, 1.0); err != nil {
		t.Fatal(err)
	}

	pyVerifyOut := runPythonHelper(t, `
import json, sys
from pathlib import Path
from sessiondex.archive.format import (
    extract_raw_tree,
    iter_canonical_messages,
    list_bundle_artifacts,
    read_bundle_artifact,
    read_canonical_line,
    read_manifest,
    read_raw_member_entry,
    verify_bundle,
)
from sessiondex.archive.transfer import purge_cloud, receive_batch

go_bundle = Path(sys.argv[1])
go_manifest_path = Path(sys.argv[2])
go_export_dir = Path(sys.argv[3])
go_arch_root = Path(sys.argv[4])
py_dest_root = Path(sys.argv[5])
py_extract_dir = Path(sys.argv[6])
py_receipt_from_go = Path(sys.argv[7])
py_arch_root = Path(sys.argv[8])

# 1. Deep verify Go-written .sdx bundle in Python!
v = verify_bundle(go_bundle, deep=True)
assert v["ok"] is True
assert v["session_count"] == 2

# 2. Stream canonical messages & O(1) frame-seek read in Python!
streamed = list(iter_canonical_messages(go_bundle, 0))
assert len(streamed) == 18
rec5, raw5 = streamed[5]
assert rec5.text == "Python turn 5 <tag>&中文 café"
assert rec5.tools[0].is_error is True
assert rec5.tools[0].output.startswith("[PY_TOOL_05]")
assert rec5.usage is not None and rec5.usage.input_tokens == 1005
assert rec5.usage.cost_usd == 0.0042

# O(1) seek last message in Python
loc17 = streamed[17][0].locator
got17 = read_canonical_line(go_bundle, 0, loc17["frame"], loc17["line_in_frame"])
assert got17["seq"] == 17
assert got17["text"] == "Python turn 17 <tag>&中文 café"

# Subagent session
sub_msgs = list(iter_canonical_messages(go_bundle, 1))
assert len(sub_msgs) == 1 and sub_msgs[0][0].text == "sub hello"

# 3. Raw artifacts & extraction in Python
arts = list_bundle_artifacts(go_bundle)
assert len(arts) == 5
md_data, md_mime = read_bundle_artifact(go_bundle, "notes/cafe\u0301.md")
assert md_data == b"# Hello from Go\n"
raw10 = read_raw_member_entry(go_bundle, "raw/transcripts.tar.zst", "session.jsonl", line=10)
assert raw10["v"] == "L9"
ext = extract_raw_tree(go_bundle, py_extract_dir)
assert ext["extracted_count"] == 5
assert len(ext["symlinks_skipped"]) == 1

# 4. Python receive_batch from Go's manifest + Go's tar chunks!
rec = receive_batch(py_dest_root, go_manifest_path, go_export_dir)
assert rec["all_verified"] is True and rec["verified_count"] == 1

# 5. Python purge_cloud(dry_run=True) accepts Go-generated receipt for Python's archive!
dry = purge_cloud(py_arch_root, py_receipt_from_go, dry_run=True)
assert dry["purged_count"] == 1

print(json.dumps({
    "py_verified_go_bundle": True,
    "py_streamed_msgs": len(streamed),
    "py_received_go_tar": rec["verified_count"],
    "py_accepted_go_receipt": dry["purged_count"],
}))
`,
		goRes.Path,
		goPacked.ManifestPath,
		goExportDir,
		goArchRoot,
		filepath.Join(tmp, "py_received_from_go"),
		filepath.Join(tmp, "py_extracted_go"),
		goReceipt.ReceiptPath,
		pyArchRoot,
	)

	if !strings.Contains(pyVerifyOut, `"py_verified_go_bundle": true`) {
		t.Fatalf("unexpected Python verification output: %s", pyVerifyOut)
	}
}
