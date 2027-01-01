package model_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/tokenize"
)

// TestSQLiteCGOFTS5VacuumAndBackup verifies all SQLite capabilities required
// by sessiondex with github.com/mattn/go-sqlite3 + -tags sqlite_fts5:
//   - Bundled SQLite version
//   - FTS5 with content='', contentless_delete=1, tokenize='unicode61', DELETE, bm25()
//   - VACUUM INTO
//   - *sqlite3.SQLiteConn.Backup(...)
func TestSQLiteCGOFTS5VacuumAndBackup(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	vacuumPath := filepath.Join(dir, "vacuum.db")
	backupPath := filepath.Join(dir, "backup.db")

	srcDB, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		t.Fatalf("open src db: %v", err)
	}
	defer srcDB.Close()

	// 1. Report bundled SQLite version.
	var sqliteVersion string
	if err := srcDB.QueryRow("SELECT sqlite_version()").Scan(&sqliteVersion); err != nil {
		t.Fatalf("SELECT sqlite_version(): %v", err)
	}
	t.Logf("bundled SQLite version: %s", sqliteVersion)

	// 2. Verify FTS5 with content='', contentless_delete=1, tokenize='unicode61' + DELETE + bm25().
	_, err = srcDB.Exec(`
		CREATE TABLE docs (id INTEGER PRIMARY KEY, body TEXT NOT NULL);
		CREATE VIRTUAL TABLE docs_fts USING fts5(
			text, reasoning, tools, outputs,
			content='',
			contentless_delete=1,
			tokenize='unicode61'
		);
	`)
	if err != nil {
		t.Fatalf("create FTS5 contentless_delete table: %v", err)
	}

	insertDoc := func(id int64, body string) {
		t.Helper()
		if _, err := srcDB.Exec("INSERT INTO docs(id, body) VALUES(?, ?)", id, body); err != nil {
			t.Fatalf("insert doc %d: %v", id, err)
		}
		if _, err := srcDB.Exec(
			"INSERT INTO docs_fts(rowid, text, reasoning, tools, outputs) VALUES(?, ?, '', '', '')",
			id, tokenize.IndexText(body),
		); err != nil {
			t.Fatalf("insert docs_fts %d: %v", id, err)
		}
	}
	insertDoc(1, "帮我优化 ch011 模块的启动速度")
	insertDoc(2, "fix login timeout in ch011 worker")

	q, err := tokenize.FTSQuery("ch011 启动")
	if err != nil {
		t.Fatalf("FTSQuery: %v", err)
	}

	var matchedID int64
	var score float64
	if err := srcDB.QueryRow(
		"SELECT rowid, bm25(docs_fts) FROM docs_fts WHERE docs_fts MATCH ? ORDER BY bm25(docs_fts)",
		q,
	).Scan(&matchedID, &score); err != nil {
		t.Fatalf("FTS5 MATCH + bm25(): %v", err)
	}
	if matchedID != 1 {
		t.Fatalf("matched rowid = %d, want 1", matchedID)
	}
	t.Logf("FTS5 match rowid=%d bm25=%.6f", matchedID, score)

	// Delete rowid=1 directly from contentless_delete=1 FTS5 table.
	if _, err := srcDB.Exec("DELETE FROM docs_fts WHERE rowid = ?", 1); err != nil {
		t.Fatalf("DELETE on contentless_delete=1 FTS5 table failed: %v", err)
	}
	var remaining int
	if err := srcDB.QueryRow("SELECT COUNT(*) FROM docs_fts WHERE docs_fts MATCH ?", q).Scan(&remaining); err != nil {
		t.Fatalf("post-delete FTS5 query failed: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 matches after contentless_delete DELETE, got %d", remaining)
	}

	// Verify rowid=2 still matches.
	q2, _ := tokenize.FTSQuery("ch011 login")
	if err := srcDB.QueryRow("SELECT rowid FROM docs_fts WHERE docs_fts MATCH ?", q2).Scan(&matchedID); err != nil {
		t.Fatalf("match rowid=2 after delete: %v", err)
	}
	if matchedID != 2 {
		t.Fatalf("matched rowid = %d, want 2", matchedID)
	}

	// 3. Verify VACUUM INTO.
	if _, err := srcDB.Exec("VACUUM INTO ?", vacuumPath); err != nil {
		t.Fatalf("VACUUM INTO failed: %v", err)
	}
	vacDB, err := sql.Open("sqlite3", vacuumPath)
	if err != nil {
		t.Fatalf("open vacuum db: %v", err)
	}
	defer vacDB.Close()

	var vacMatched int64
	if err := vacDB.QueryRow("SELECT rowid FROM docs_fts WHERE docs_fts MATCH ?", q2).Scan(&vacMatched); err != nil {
		t.Fatalf("query vacuumed FTS5 db: %v", err)
	}
	if vacMatched != 2 {
		t.Fatalf("vacuumed FTS5 matched = %d, want 2", vacMatched)
	}

	// 4. Verify *sqlite3.SQLiteConn.Backup(...).
	dstDB, err := sql.Open("sqlite3", backupPath)
	if err != nil {
		t.Fatalf("open backup db: %v", err)
	}
	defer dstDB.Close()

	ctx := context.Background()
	srcConn, err := srcDB.Conn(ctx)
	if err != nil {
		t.Fatalf("srcDB.Conn: %v", err)
	}
	defer srcConn.Close()

	dstConn, err := dstDB.Conn(ctx)
	if err != nil {
		t.Fatalf("dstDB.Conn: %v", err)
	}
	defer dstConn.Close()

	err = srcConn.Raw(func(srcDriver any) error {
		sConn, ok := srcDriver.(*sqlite3.SQLiteConn)
		if !ok {
			t.Fatalf("src driver conn is %T, want *sqlite3.SQLiteConn", srcDriver)
		}
		return dstConn.Raw(func(dstDriver any) error {
			dConn, ok := dstDriver.(*sqlite3.SQLiteConn)
			if !ok {
				t.Fatalf("dst driver conn is %T, want *sqlite3.SQLiteConn", dstDriver)
			}
			bk, err := dConn.Backup("main", sConn, "main")
			if err != nil {
				return err
			}
			defer bk.Finish()
			done, err := bk.Step(-1)
			if err != nil {
				return err
			}
			if !done {
				t.Fatalf("Backup.Step(-1) returned done=false (remaining=%d)", bk.Remaining())
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("SQLiteConn.Backup failed: %v", err)
	}

	var bkCount int
	if err := dstDB.QueryRow("SELECT COUNT(*) FROM docs").Scan(&bkCount); err != nil {
		t.Fatalf("query backed up db: %v", err)
	}
	if bkCount != 2 {
		t.Fatalf("backed up docs count = %d, want 2", bkCount)
	}
	var bkMatched int64
	if err := dstDB.QueryRow("SELECT rowid FROM docs_fts WHERE docs_fts MATCH ?", q2).Scan(&bkMatched); err != nil {
		t.Fatalf("query backed up FTS5 db: %v", err)
	}
	if bkMatched != 2 {
		t.Fatalf("backed up FTS5 matched = %d, want 2", bkMatched)
	}
}
