package collectors

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
)

// TestHelperLockProcess is invoked as a subprocess by tests that verify
// cross-process OS flock and open-FD detection without external interpreters.
func TestHelperLockProcess(t *testing.T) {
	mode := os.Getenv("SDX_TEST_HELPER_MODE")
	target := os.Getenv("SDX_TEST_HELPER_TARGET")
	if mode == "" || target == "" {
		return
	}
	switch mode {
	case "flock":
		lk, err := TryNonBlockingFileLock(target, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "flock failed: %v\n", err)
			os.Exit(2)
		}
		defer lk.Unlock()
		fmt.Println("LOCKED")
		_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
		os.Exit(0)
	case "openfd":
		f, err := os.Open(target)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open failed: %v\n", err)
			os.Exit(2)
		}
		defer f.Close()
		fmt.Println("OPENED")
		_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
		os.Exit(0)
	}
}

type helperProc struct {
	cmd   *exec.Cmd
	stdin *os.File
}

func spawnHelperProcess(t *testing.T, mode, target, readyToken string) *helperProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperLockProcess$")
	cmd.Env = append(os.Environ(),
		"SDX_TEST_HELPER_MODE="+mode,
		"SDX_TEST_HELPER_TARGET="+target,
	)
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stdin: %v", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("pipe stdout: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		t.Fatalf("start helper (%s): %v", mode, err)
	}
	_ = stdinR.Close()
	_ = stdoutW.Close()

	lineCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdoutR)
		if sc.Scan() {
			lineCh <- sc.Text()
		} else {
			lineCh <- ""
		}
		_ = stdoutR.Close()
	}()

	select {
	case line := <-lineCh:
		if line != readyToken {
			_ = stdinW.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("helper %s ready token=%q want %q (stderr=%s)", mode, line, readyToken, stderrBuf.String())
		}
	case <-time.After(10 * time.Second):
		_ = stdinW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper %s timed out waiting for %q (stderr=%s)", mode, readyToken, stderrBuf.String())
	}

	return &helperProc{cmd: cmd, stdin: stdinW}
}

func (h *helperProc) Stop() {
	if h == nil {
		return
	}
	if h.stdin != nil {
		_, _ = h.stdin.WriteString("done\n")
		_ = h.stdin.Close()
		h.stdin = nil
	}
	done := make(chan error, 1)
	go func() { done <- h.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
		<-done
	}
}

func TestSafetyPrimitivesLocksPIDAndOpenFDs(t *testing.T) {
	if !PIDIsAlive(os.Getpid()) {
		t.Fatalf("expected current PID %d to be alive", os.Getpid())
	}
	if PIDIsAlive(0) || PIDIsAlive(-1) || PIDIsAlive(999999999) {
		t.Fatalf("expected invalid/non-existent PIDs to be not alive")
	}

	dir := t.TempDir()
	lockFile := filepath.Join(dir, "test.lock")

	// Missing file with create=false returns os.ErrNotExist.
	if _, err := TryNonBlockingFileLock(lockFile, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("TryNonBlockingFileLock missing file err=%v, want os.ErrNotExist", err)
	}
	if IsFileLockHeld(lockFile) {
		t.Fatalf("IsFileLockHeld on missing file = true, want false")
	}

	// Cross-process flock detection.
	hp := spawnHelperProcess(t, "flock", lockFile, "LOCKED")
	if !IsFileLockHeld(lockFile) {
		hp.Stop()
		t.Fatalf("expected IsFileLockHeld=true while subprocess holds flock")
	}
	if lk, err := TryNonBlockingFileLock(lockFile, false); !errors.Is(err, ErrFileLocked) || lk != nil {
		if lk != nil {
			_ = lk.Unlock()
		}
		hp.Stop()
		t.Fatalf("expected ErrFileLocked while subprocess holds flock, got lk=%v err=%v", lk, err)
	}
	hp.Stop()

	if IsFileLockHeld(lockFile) {
		t.Fatalf("expected IsFileLockHeld=false after subprocess exited")
	}
	lk, err := TryNonBlockingFileLock(lockFile, false)
	if err != nil || lk == nil {
		t.Fatalf("expected lock acquisition after subprocess exited, got lk=%v err=%v", lk, err)
	}
	if err := lk.Unlock(); err != nil {
		t.Fatalf("unlock failed: %v", err)
	}

	// Open FD detection on Linux.
	if runtime.GOOS == "linux" {
		target := filepath.Join(dir, "held.db")
		if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
			t.Fatalf("write target: %v", err)
		}
		if holders := CheckOpenFDsForPaths([]string{target}); len(holders) != 0 {
			t.Fatalf("expected 0 open FD holders initially, got %v", holders)
		}
		fdProc := spawnHelperProcess(t, "openfd", target, "OPENED")
		holders := CheckOpenFDsForPaths([]string{target})
		wantPID := fdProc.cmd.Process.Pid
		fdProc.Stop()

		found := false
		for _, h := range holders {
			if h.PID == wantPID {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected CheckOpenFDsForPaths to find pid=%d, got %v", wantPID, holders)
		}
		if after := CheckOpenFDsForPaths([]string{target}); len(after) != 0 {
			t.Fatalf("expected 0 holders after close, got %v", after)
		}
	}
}

func TestFilesystemHelpersSafeRmtreeFingerprintsAndCollect(t *testing.T) {
	dir := t.TempDir()

	// Fingerprints + drift + JSON round-trip.
	f1 := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(f1, []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp1, ok := PathFingerprint(f1)
	if !ok {
		t.Fatal("PathFingerprint failed")
	}
	rawFP, err := json.Marshal(fp1)
	if err != nil {
		t.Fatal(err)
	}
	var fpDecoded Fingerprint
	if err := json.Unmarshal(rawFP, &fpDecoded); err != nil || fpDecoded != fp1 {
		t.Fatalf("Fingerprint JSON roundtrip got %+v err=%v, want %+v", fpDecoded, err, fp1)
	}
	if reason := VerifyFingerprintsUnchanged(map[string]Fingerprint{f1: fp1}); reason != "" {
		t.Fatalf("expected empty drift reason, got %q", reason)
	}
	if err := os.WriteFile(f1, []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if reason := VerifyFingerprintsUnchanged(map[string]Fingerprint{f1: fp1}); reason == "" {
		t.Fatalf("expected drift reason after modifying file")
	}

	// Recent mtime / ts helpers.
	nowNS := time.Now().UnixNano()
	if !IsRecentMTimeAt(nowNS-10*int64(time.Second), 300, nowNS) {
		t.Fatal("expected 10s ago to be recent within 300s")
	}
	if IsRecentMTimeAt(nowNS-400*int64(time.Second), 300, nowNS) {
		t.Fatal("expected 400s ago to not be recent within 300s")
	}
	if IsRecentMTimeAt(nowNS-1*int64(time.Second), 0, nowNS) {
		t.Fatal("expected grace=0 to disable recent check")
	}
	nowMS := time.Now().UnixMilli()
	if !IsRecentTSMsAt(nowMS-5000, 60, nowMS) || IsRecentTSMsAt(nowMS-120000, 60, nowMS) {
		t.Fatal("IsRecentTSMsAt boundary check failed")
	}

	// SafeRmtree: read-only files inside read-only directory AND external symlink protection.
	outsideDir := filepath.Join(dir, "outside-keep")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "precious.txt")
	if err := os.WriteFile(outsideFile, []byte("do-not-delete"), 0o644); err != nil {
		t.Fatal(err)
	}

	roTree := filepath.Join(dir, "ro-tree")
	roSub := filepath.Join(roTree, "nested")
	if err := os.MkdirAll(roSub, 0o755); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(roSub, "readonly.txt")
	if err := os.WriteFile(roFile, []byte("locked"), 0o444); err != nil {
		t.Fatal(err)
	}
	symLink := filepath.Join(roTree, "ext-link")
	if err := os.Symlink(outsideDir, symLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSub, 0o555); err != nil {
		t.Fatal(err)
	}

	// CollectDirEntries captures symlink as SymlinkTarget without following it, and media as "media".
	mediaImg := filepath.Join(roTree, "shot.png")
	if err := os.WriteFile(mediaImg, []byte{0x89, 'P', 'N', 'G'}, 0o644); err != nil {
		t.Fatal(err)
	}
	entries := CollectDirEntries(roTree, "pref", "sidecar", nil)
	byRel := make(map[string]archive.RawEntry, len(entries))
	for _, e := range entries {
		byRel[e.Relpath] = e
	}
	if symEnt, ok := byRel["pref/ext-link"]; !ok || symEnt.SymlinkTarget == nil || *symEnt.SymlinkTarget != outsideDir {
		t.Fatalf("expected symlink metadata entry, got %+v", symEnt)
	}
	if _, leaked := byRel["pref/ext-link/precious.txt"]; leaked {
		t.Fatalf("CollectDirEntries followed symlink outside root!")
	}
	if imgEnt, ok := byRel["pref/shot.png"]; !ok || imgEnt.Category != "media" {
		t.Fatalf("expected .png auto-categorized to media, got %+v", imgEnt)
	}

	// SafeRmtree must delete ro-tree cleanly AND leave outsideDir/precious.txt untouched!
	if err := SafeRmtree(roTree); err != nil {
		t.Fatalf("SafeRmtree failed on read-only tree: %v", err)
	}
	if pathExistsAny(roTree) {
		t.Fatalf("roTree still exists after SafeRmtree")
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "do-not-delete" {
		t.Fatalf("SafeRmtree damaged symlink target outside root! err=%v data=%q", err, string(data))
	}

	// SafeUnlink refuses directories and deletes read-only files.
	if SafeUnlink(outsideDir) {
		t.Fatalf("SafeUnlink should return false on a directory")
	}
	roSingle := filepath.Join(dir, "single-ro.txt")
	if err := os.WriteFile(roSingle, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if !SafeUnlink(roSingle) || pathExistsAny(roSingle) {
		t.Fatalf("SafeUnlink failed to delete read-only file")
	}

	// CopyRestoredFile respects force=false vs force=true.
	srcCopy := filepath.Join(dir, "src.txt")
	dstCopy := filepath.Join(dir, "dst.txt")
	_ = os.WriteFile(srcCopy, []byte("v1"), 0o644)
	if err := CopyRestoredFile(srcCopy, dstCopy, false); err != nil {
		t.Fatalf("first CopyRestoredFile failed: %v", err)
	}
	_ = os.WriteFile(srcCopy, []byte("v2"), 0o644)
	if err := CopyRestoredFile(srcCopy, dstCopy, false); !errors.Is(err, model.ErrArchive) {
		t.Fatalf("expected ErrArchive conflict on force=false, got %v", err)
	}
	if err := CopyRestoredFile(srcCopy, dstCopy, true); err != nil {
		t.Fatalf("CopyRestoredFile force=true failed: %v", err)
	}
	if got, _ := os.ReadFile(dstCopy); string(got) != "v2" {
		t.Fatalf("CopyRestoredFile force=true content=%q want v2", string(got))
	}
}

func TestRegistryPluggableHook(t *testing.T) {
	agents := RegisteredAgents()
	want := map[string]bool{"claude": false, "qoder": false, "kimi": false, "dsh": false}
	for _, a := range agents {
		if _, ok := want[a]; ok {
			want[a] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("expected %q to be registered via init(), got %v", k, agents)
		}
	}
	cfg := &config.Config{}
	if _, err := GetArchiver(cfg, "nonexistent-agent-xyz"); err == nil {
		t.Fatalf("expected error for unknown agent")
	}
	archivers, err := AllArchivers(cfg, "claude", "dsh")
	if err != nil || len(archivers) != 2 || archivers[0].Agent() != "claude" || archivers[1].Agent() != "dsh" {
		t.Fatalf("AllArchivers(claude, dsh) got %v err=%v", archivers, err)
	}
}

func TestSQLiteHelpersBackupDDLDumpInsertAndCompact(t *testing.T) {
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "source.sqlite")
	cacheDir := filepath.Join(dir, "cache")

	// 1. Create a WAL-mode database with FKs, BLOBs, large int64, and uncommitted WAL rows.
	db, err := OpenSQLiteReadWrite(srcDB, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA foreign_keys = ON;
		CREATE TABLE parent (
			id TEXT PRIMARY KEY,
			ts INTEGER NOT NULL,
			score REAL,
			note TEXT,
			raw_blob BLOB
		);
		CREATE TABLE child (
			id TEXT PRIMARY KEY,
			parent_id TEXT NOT NULL REFERENCES parent(id) ON DELETE CASCADE,
			payload TEXT
		);
		CREATE INDEX idx_child_parent ON child(parent_id);
	`)
	if err != nil {
		t.Fatal(err)
	}

	blobData := []byte{0x00, 0x0a, 0x0b, 0xff, 'r', 'a', 'w'}
	largeTS := int64(1700000000123)
	if _, err := db.Exec(
		"INSERT INTO parent(id, ts, score, note, raw_blob) VALUES(?, ?, ?, ?, ?)",
		"p1", largeTS, 3.14, "keep me", blobData,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		"INSERT INTO child(id, parent_id, payload) VALUES(?, ?, ?)",
		"c1", "p1", "child-payload",
	); err != nil {
		t.Fatal(err)
	}
	// Insert bloat rows then delete them to test VACUUM INTO compaction.
	bigText := string(bytes.Repeat([]byte("A"), 4096))
	for i := 0; i < 60; i++ {
		pid := fmt.Sprintf("bloat_%d", i)
		if _, err := db.Exec("INSERT INTO parent(id, ts, note) VALUES(?, ?, ?)", pid, largeTS, bigText); err != nil {
			t.Fatal(err)
		}
	}
	// Keep DB open with WAL active while running BackupSQLiteToFile!
	walPath := srcDB + "-wal"
	if !isRegularFile(walPath) {
		t.Logf("note: -wal sidecar not present before backup (checkpointed)")
	}

	// 2. Test BackupSQLiteToFile merges WAL cleanly without touching source directory.
	backupDB := filepath.Join(dir, "backup", "merged.sqlite")
	if err := BackupSQLiteToFile(srcDB, backupDB); err != nil {
		t.Fatalf("BackupSQLiteToFile failed: %v", err)
	}
	// Verify backup contains WAL rows and passes integrity check.
	bkConn, err := OpenSQLiteReadonly(backupDB, cacheDir)
	if err != nil {
		t.Fatalf("OpenSQLiteReadonly(backup): %v", err)
	}
	var bkCount int
	if err := bkConn.QueryRow("SELECT COUNT(*) FROM parent").Scan(&bkCount); err != nil {
		t.Fatal(err)
	}
	if bkCount != 61 {
		t.Fatalf("backup parent row count = %d, want 61", bkCount)
	}

	// 3. Test SQLiteTableExists, SQLiteTableColumns, SQLiteDumpDDL, SQLiteDumpTableJSONL.
	if !SQLiteTableExists(bkConn, "parent") || SQLiteTableExists(bkConn, "nonexistent") {
		t.Fatalf("SQLiteTableExists mismatch")
	}
	cols, err := SQLiteTableColumns(bkConn, "parent")
	if err != nil || len(cols) != 5 {
		t.Fatalf("SQLiteTableColumns = %v err=%v", cols, err)
	}
	ddlBytes, err := SQLiteDumpDDL(bkConn, []string{"parent", "child"})
	if err != nil || !bytes.Contains(ddlBytes, []byte("idx_child_parent")) {
		t.Fatalf("SQLiteDumpDDL missing expected index: %s err=%v", string(ddlBytes), err)
	}
	pJSONL, pCnt, err := SQLiteDumpTableJSONL(bkConn, "parent", "id = ?", "p1")
	if err != nil || pCnt != 1 {
		t.Fatalf("SQLiteDumpTableJSONL parent cnt=%d err=%v", pCnt, err)
	}
	cJSONL, cCnt, err := SQLiteDumpTableJSONL(bkConn, "child", "parent_id = ?", "p1")
	if err != nil || cCnt != 1 {
		t.Fatalf("SQLiteDumpTableJSONL child cnt=%d err=%v", cCnt, err)
	}
	_ = bkConn.Close()

	// 4. Test SQLiteApplyDDL + SQLiteInsertJSONLRows lossless round-trip (BLOB + int64 + FK).
	restoredDB := filepath.Join(dir, "restored.sqlite")
	rConn, err := OpenSQLiteReadWrite(restoredDB, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if err := SQLiteApplyDDL(rConn, ddlBytes); err != nil {
		t.Fatalf("SQLiteApplyDDL failed: %v", err)
	}
	// Idempotent re-apply must succeed cleanly.
	if err := SQLiteApplyDDL(rConn, ddlBytes); err != nil {
		t.Fatalf("second SQLiteApplyDDL failed: %v", err)
	}
	if _, err := rConn.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatal(err)
	}
	n1, err := SQLiteInsertJSONLRows(rConn, "parent", pJSONL, &SQLiteInsertOptions{Force: false})
	if err != nil || n1 != 1 {
		t.Fatalf("SQLiteInsertJSONLRows parent n=%d err=%v", n1, err)
	}
	n2, err := SQLiteInsertJSONLRows(rConn, "child", cJSONL, &SQLiteInsertOptions{Force: false})
	if err != nil || n2 != 1 {
		t.Fatalf("SQLiteInsertJSONLRows child n=%d err=%v", n2, err)
	}
	var gotTS int64
	var gotScore float64
	var gotNote string
	var gotBlob []byte
	if err := rConn.QueryRow("SELECT ts, score, note, raw_blob FROM parent WHERE id = 'p1'").Scan(
		&gotTS, &gotScore, &gotNote, &gotBlob,
	); err != nil {
		t.Fatal(err)
	}
	if gotTS != largeTS || gotScore != 3.14 || gotNote != "keep me" || !bytes.Equal(gotBlob, blobData) {
		t.Fatalf("restored row mismatch: ts=%d score=%v note=%q blob=%x", gotTS, gotScore, gotNote, gotBlob)
	}
	_ = rConn.Close()

	// 5. Delete bloat rows, close srcDB, and test SQLiteCompactInto!
	if _, err := db.Exec("DELETE FROM parent WHERE id LIKE 'bloat_%'"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// On Linux, open-FD holder MUST block compaction unless ForceOnline=true.
	if runtime.GOOS == "linux" {
		fdProc := spawnHelperProcess(t, "openfd", srcDB, "OPENED")
		_, cerr := SQLiteCompactInto(srcDB, nil)
		if !errors.Is(cerr, model.ErrArchiveActiveSession) {
			fdProc.Stop()
			t.Fatalf("expected ErrArchiveActiveSession when open FD held, got %v", cerr)
		}
		resOnline, cerr := SQLiteCompactInto(srcDB, &SQLiteCompactOptions{ForceOnline: true})
		fdProc.Stop()
		if cerr != nil || resOnline.Compacted {
			t.Fatalf("expected ForceOnline to skip inode swap safely, got res=%+v err=%v", resOnline, cerr)
		}
	}

	// Offline compaction succeeds, reclaims bytes, preserves data, and re-enables WAL!
	cmpRes, err := SQLiteCompactInto(srcDB, nil)
	if err != nil {
		t.Fatalf("SQLiteCompactInto offline failed: %v", err)
	}
	if !cmpRes.Compacted {
		t.Fatalf("expected Compacted=true, got %+v", cmpRes)
	}
	if cmpRes.BytesAfter >= cmpRes.BytesBefore {
		t.Fatalf("expected size shrink after compacting bloat: before=%d after=%d", cmpRes.BytesBefore, cmpRes.BytesAfter)
	}
	chkDB, err := OpenSQLiteReadonly(srcDB, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer chkDB.Close()
	var jm string
	if err := chkDB.QueryRow("PRAGMA journal_mode").Scan(&jm); err != nil {
		t.Fatal(err)
	}
	if jm != "wal" {
		t.Fatalf("journal_mode after compact = %q, want wal", jm)
	}
	var pRemain int
	if err := chkDB.QueryRow("SELECT COUNT(*) FROM parent").Scan(&pRemain); err != nil || pRemain != 1 {
		t.Fatalf("remaining parent rows=%d err=%v, want 1", pRemain, err)
	}
}
