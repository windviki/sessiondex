package collectors

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

// BlobSentinelKey wraps base64-encoded SQLite BLOB values inside lossless JSONL dumps.
const BlobSentinelKey = "__sdx_blob_b64__"

// SQLiteQuerier is satisfied by *sql.DB, *sql.Tx, and *sql.Conn so SQLite
// inspection, DDL, dump, and insert helpers work both inside and outside transactions.
type SQLiteQuerier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// SQLiteInsertOptions configures SQLiteInsertJSONLRows.
type SQLiteInsertOptions struct {
	Force           bool
	IgnoreConflicts bool
	SortLess        func(a, b map[string]any) bool
}

// SQLiteCompactOptions configures SQLiteCompactInto.
type SQLiteCompactOptions struct {
	ReenableWAL  *bool // nil defaults to true
	CheckOpenFDs *bool // nil defaults to true
	ForceOnline  bool
}

// SQLiteCompactResult reports the outcome of SQLiteCompactInto.
type SQLiteCompactResult struct {
	Compacted      bool   `json:"compacted"`
	Reason         string `json:"reason,omitempty"`
	BytesBefore    int64  `json:"bytes_before"`
	BytesAfter     int64  `json:"bytes_after"`
	ReclaimedBytes int64  `json:"reclaimed_bytes"`
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func sqliteReadWriteDSN(dbPath string, busyTimeoutMs int) string {
	if busyTimeoutMs <= 0 {
		busyTimeoutMs = 5000
	}
	slashed := filepath.ToSlash(dbPath)
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(slashed)
	return fmt.Sprintf("file:%s?_busy_timeout=%d", escaped, busyTimeoutMs)
}

// EncodeSQLiteValue encodes a SQLite scalar or BLOB value for lossless JSON serialization.
func EncodeSQLiteValue(val any) any {
	switch v := val.(type) {
	case []byte:
		return map[string]any{BlobSentinelKey: base64.StdEncoding.EncodeToString(v)}
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	default:
		return val
	}
}

// DecodeSQLiteValue decodes a lossless JSON-encoded SQLite scalar or BLOB value.
func DecodeSQLiteValue(val any) any {
	switch v := val.(type) {
	case map[string]any:
		if len(v) == 1 {
			if raw, ok := v[BlobSentinelKey].(string); ok {
				if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil {
					return decoded
				}
			}
		}
		return v
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		if f, err := v.Float64(); err == nil {
			return f
		}
		return v.String()
	default:
		return val
	}
}

// OpenSQLiteReadonly opens any SQLite database strictly read-only via SQLite URI
// `mode=ro`. When read-only probing fails (e.g. a stale WAL needing recovery)
// and cacheDir is non-empty, it falls back to a recovered snapshot inside cacheDir
// without ever mutating dbPath or creating files in its parent directory.
func OpenSQLiteReadonly(dbPath, cacheDir string) (*sql.DB, error) {
	uri := provider.SQLiteReadonlyURI(dbPath)
	db, err := sql.Open("sqlite3", uri)
	if err == nil {
		db.SetMaxOpenConns(1)
		if _, pErr := db.Exec("PRAGMA busy_timeout=3000"); pErr == nil {
			var cnt int
			if qErr := db.QueryRow("SELECT count(*) FROM sqlite_master").Scan(&cnt); qErr == nil {
				return db, nil
			} else {
				err = qErr
			}
		} else {
			err = pErr
		}
		_ = db.Close()
	}
	if cacheDir != "" {
		return provider.OpenSnapshot(dbPath, cacheDir)
	}
	return nil, err
}

// OpenSQLiteReadWrite opens dbPath read-write with a single serialized connection
// and PRAGMA busy_timeout configured.
func OpenSQLiteReadWrite(dbPath string, busyTimeoutMs int) (*sql.DB, error) {
	if busyTimeoutMs <= 0 {
		busyTimeoutMs = 10000
	}
	db, err := sql.Open("sqlite3", sqliteReadWriteDSN(dbPath, busyTimeoutMs))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeoutMs)); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// BackupSQLiteToFile safely backs up srcDB (cleanly merging any `-wal` sidecar)
// into dstDB using mattn/go-sqlite3's native `*sqlite3.SQLiteConn.Backup` API,
// then verifies `PRAGMA integrity_check` on dstDB.
//
// Never mutates or creates files next to srcDB.
func BackupSQLiteToFile(srcDBPath, dstDBPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstDBPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(dstDBPath)

	runBackup := func(srcDB *sql.DB) error {
		dstDB, err := OpenSQLiteReadWrite(dstDBPath, 5000)
		if err != nil {
			return err
		}
		defer dstDB.Close()

		ctx := context.Background()
		srcConn, err := srcDB.Conn(ctx)
		if err != nil {
			return err
		}
		defer srcConn.Close()

		dstConn, err := dstDB.Conn(ctx)
		if err != nil {
			return err
		}
		defer dstConn.Close()

		err = srcConn.Raw(func(srcDriver any) error {
			sConn, ok := srcDriver.(*sqlite3.SQLiteConn)
			if !ok {
				return fmt.Errorf("unexpected sqlite source driver conn %T", srcDriver)
			}
			return dstConn.Raw(func(dstDriver any) error {
				dConn, ok := dstDriver.(*sqlite3.SQLiteConn)
				if !ok {
					return fmt.Errorf("unexpected sqlite dest driver conn %T", dstDriver)
				}
				bk, err := dConn.Backup("main", sConn, "main")
				if err != nil {
					return err
				}
				done, stepErr := bk.Step(-1)
				finErr := bk.Finish()
				if stepErr != nil {
					return stepErr
				}
				if finErr != nil {
					return finErr
				}
				if !done {
					return model.NewArchiveVerificationError(
						fmt.Sprintf("SQLite backup incomplete for %s", srcDBPath),
					)
				}
				return nil
			})
		})
		_ = srcConn.Close()
		if err != nil {
			_ = dstConn.Close()
			return err
		}

		var chk string
		chkErr := dstConn.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&chk)
		_ = dstConn.Close()
		if chkErr != nil {
			return model.NewArchiveVerificationError(
				fmt.Sprintf("SQLite backup integrity_check error for %s: %v", srcDBPath, chkErr), chkErr,
			)
		}
		if !strings.EqualFold(strings.TrimSpace(chk), "ok") {
			return model.NewArchiveVerificationError(
				fmt.Sprintf("SQLite backup integrity_check failed for %s: %s", srcDBPath, chk),
			)
		}
		return nil
	}

	// Fast path: atomic online read-only backup directly via SQLite URI.
	if srcDB, err := OpenSQLiteReadonly(srcDBPath, ""); err == nil {
		bErr := runBackup(srcDB)
		_ = srcDB.Close()
		if bErr == nil {
			return nil
		}
		_ = os.Remove(dstDBPath)
	}

	// Fallback: copy db + wal (+ shm) into an isolated temp dir so SQLite can
	// recover a stale WAL without touching the live source directory.
	tmpDir, err := os.MkdirTemp("", "sdx-sqlbackup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	base := filepath.Base(srcDBPath)
	staged := filepath.Join(tmpDir, base)
	if err := copyRawFile(srcDBPath, staged); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		side := srcDBPath + suffix
		if isRegularFile(side) {
			if err := copyRawFile(side, filepath.Join(tmpDir, base+suffix)); err != nil {
				return err
			}
		}
	}

	recDB, err := OpenSQLiteReadWrite(staged, 5000)
	if err != nil {
		return err
	}
	defer recDB.Close()
	if err := runBackup(recDB); err != nil {
		_ = os.Remove(dstDBPath)
		return err
	}
	return nil
}

func copyRawFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// SQLiteTableExists reports whether a table or view named table exists.
func SQLiteTableExists(q SQLiteQuerier, table string) bool {
	var one int
	err := q.QueryRow(
		"SELECT 1 FROM sqlite_master WHERE type IN ('table', 'view') AND name = ?",
		table,
	).Scan(&one)
	return err == nil
}

// SQLiteTableColumns returns the ordered column names of table.
func SQLiteTableColumns(q SQLiteQuerier, table string) ([]string, error) {
	rows, err := q.Query("PRAGMA table_info(" + quoteSQLiteIdent(table) + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

type sqliteDDLEntry struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	TblName string `json:"tbl_name"`
	SQL     string `json:"sql"`
}

type sqliteDDLDoc struct {
	DDL []sqliteDDLEntry `json:"ddl"`
}

// SQLiteDumpDDL dumps SQLite DDL statements (tables, indexes, triggers) as
// UTF-8 indented JSON. When tables is nil, all non-internal objects are dumped;
// when non-nil, only objects whose tbl_name is in tables are included.
func SQLiteDumpDDL(q SQLiteQuerier, tables []string) ([]byte, error) {
	rows, err := q.Query(
		"SELECT type, name, tbl_name, sql FROM sqlite_master " +
			"WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' " +
			"ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 WHEN 'trigger' THEN 2 ELSE 3 END, name",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var wanted map[string]struct{}
	if tables != nil {
		wanted = make(map[string]struct{}, len(tables))
		for _, t := range tables {
			wanted[t] = struct{}{}
		}
	}

	items := make([]sqliteDDLEntry, 0)
	for rows.Next() {
		var etype, name string
		var tblName, stmt sql.NullString
		if err := rows.Scan(&etype, &name, &tblName, &stmt); err != nil {
			return nil, err
		}
		if wanted != nil {
			if _, ok := wanted[tblName.String]; !ok {
				continue
			}
		}
		items = append(items, sqliteDDLEntry{
			Type:    etype,
			Name:    name,
			TblName: tblName.String,
			SQL:     stmt.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(sqliteDDLDoc{DDL: items}); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// SQLiteApplyDDL executes DDL statements dumped by SQLiteDumpDDL for objects
// that do not yet exist in the target database.
func SQLiteApplyDDL(q SQLiteQuerier, ddlBytes []byte) error {
	if len(bytes.TrimSpace(ddlBytes)) == 0 {
		return nil
	}
	var doc sqliteDDLDoc
	if err := json.Unmarshal(ddlBytes, &doc); err != nil {
		return nil
	}
	for _, entry := range doc.DDL {
		if entry.Name == "" || entry.SQL == "" {
			continue
		}
		var one int
		err := q.QueryRow(
			"SELECT 1 FROM sqlite_master WHERE type = ? AND name = ?",
			entry.Type, entry.Name,
		).Scan(&one)
		if err == nil {
			continue
		}
		// Best-effort execution matching Python (tolerates benign cross-version differences).
		_, _ = q.Exec(entry.SQL)
	}
	return nil
}

// SQLiteDumpTableJSONL dumps rows from table (optionally filtered by whereSQL)
// as UTF-8 JSONL with lossless base64 BLOB encoding.
func SQLiteDumpTableJSONL(q SQLiteQuerier, table, whereSQL string, params ...any) ([]byte, int, error) {
	if !SQLiteTableExists(q, table) {
		return nil, 0, nil
	}
	query := "SELECT * FROM " + quoteSQLiteIdent(table)
	if strings.TrimSpace(whereSQL) != "" {
		query += " WHERE " + whereSQL
	}
	rows, err := q.Query(query, params...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, 0, err
	}

	var buf bytes.Buffer
	count := 0
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	for rows.Next() {
		for i := range vals {
			vals[i] = nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, 0, err
		}
		obj := make(map[string]any, len(cols))
		for i, col := range cols {
			// Copy byte slices because database/sql drivers may reuse scan buffers.
			if b, ok := vals[i].([]byte); ok {
				cp := make([]byte, len(b))
				copy(cp, b)
				obj[col] = EncodeSQLiteValue(cp)
			} else {
				obj[col] = EncodeSQLiteValue(vals[i])
			}
		}
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(obj); err != nil {
			return nil, 0, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), count, nil
}

// SQLiteInsertJSONLRows inserts JSONL rows dumped by SQLiteDumpTableJSONL into
// table, projecting each object onto existing target columns and decoding
// lossless BLOB sentinels.
func SQLiteInsertJSONLRows(q SQLiteQuerier, table string, jsonlBytes []byte, opts *SQLiteInsertOptions) (int, error) {
	if len(bytes.TrimSpace(jsonlBytes)) == 0 || !SQLiteTableExists(q, table) {
		return 0, nil
	}
	var opt SQLiteInsertOptions
	if opts != nil {
		opt = *opts
	}
	existingColsList, err := SQLiteTableColumns(q, table)
	if err != nil {
		return 0, err
	}
	existingCols := make(map[string]bool, len(existingColsList))
	for _, c := range existingColsList {
		existingCols[c] = true
	}

	var rows []map[string]any
	for _, rawLine := range bytes.Split(jsonlBytes, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil {
			return 0, err
		}
		if obj != nil {
			rows = append(rows, obj)
		}
	}
	if len(rows) == 0 {
		return 0, nil
	}
	if opt.SortLess != nil {
		sort.SliceStable(rows, func(i, j int) bool {
			return opt.SortLess(rows[i], rows[j])
		})
	}

	verb := "INSERT"
	if opt.Force {
		verb = "INSERT OR REPLACE"
	} else if opt.IgnoreConflicts {
		verb = "INSERT OR IGNORE"
	}
	quotedTable := quoteSQLiteIdent(table)

	inserted := 0
	for _, obj := range rows {
		cols := make([]string, 0, len(obj))
		for c := range obj {
			if existingCols[c] {
				cols = append(cols, c)
			}
		}
		if len(cols) == 0 {
			continue
		}
		sort.Strings(cols)
		quotedCols := make([]string, len(cols))
		phs := make([]string, len(cols))
		args := make([]any, len(cols))
		for i, c := range cols {
			quotedCols[i] = quoteSQLiteIdent(c)
			phs[i] = "?"
			args[i] = DecodeSQLiteValue(obj[c])
		}
		stmt := fmt.Sprintf(
			"%s INTO %s (%s) VALUES (%s)",
			verb, quotedTable, strings.Join(quotedCols, ", "), strings.Join(phs, ", "),
		)
		if _, err := q.Exec(stmt, args...); err != nil {
			return inserted, err
		}
		inserted++
	}
	return inserted, nil
}

// SQLiteCompactInto compacts dbPath offline via `VACUUM INTO` -> `PRAGMA integrity_check`
// + `PRAGMA foreign_key_check` -> atomic rename swap -> optional WAL re-enable.
//
// Refuses compaction with *model.ArchiveActiveSessionError if another live process
// holds an open FD on dbPath, -wal, or -shm (unless ForceOnline is set, in which
// case it performs a safe PASSIVE WAL checkpoint and skips the inode swap).
func SQLiteCompactInto(dbPath string, opts *SQLiteCompactOptions) (*SQLiteCompactResult, error) {
	reenableWAL := true
	checkFDs := true
	forceOnline := false
	if opts != nil {
		if opts.ReenableWAL != nil {
			reenableWAL = *opts.ReenableWAL
		}
		if opts.CheckOpenFDs != nil {
			checkFDs = *opts.CheckOpenFDs
		}
		forceOnline = opts.ForceOnline
	}

	walPath := dbPath + "-wal"
	shmPath := dbPath + "-shm"
	measureBytes := func() int64 {
		var total int64
		for _, p := range []string{dbPath, walPath, shmPath} {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				total += st.Size()
			}
		}
		return total
	}
	bytesBefore := measureBytes()

	if checkFDs {
		holders := CheckOpenFDsForPaths([]string{dbPath, walPath, shmPath})
		if len(holders) > 0 {
			if forceOnline {
				// Never swap inode while live writers hold the old FD!
				if conn, err := OpenSQLiteReadWrite(dbPath, 10000); err == nil {
					_, _ = conn.Exec("PRAGMA wal_checkpoint(PASSIVE)")
					_ = conn.Close()
				}
				bytesAfter := measureBytes()
				reclaimed := bytesBefore - bytesAfter
				if reclaimed < 0 {
					reclaimed = 0
				}
				return &SQLiteCompactResult{
					Compacted:      false,
					Reason:         fmt.Sprintf("open FDs held by %v; skipped file swap under force_online", holders),
					BytesBefore:    bytesBefore,
					BytesAfter:     bytesAfter,
					ReclaimedBytes: reclaimed,
				}, nil
			}
			return nil, model.NewArchiveActiveSessionError(
				fmt.Sprintf("refusing SQLite compaction of %s: live process holds open FD (%v)", dbPath, holders),
			)
		}
	}

	compactTmp := fmt.Sprintf("%s.compact.%d.tmp", dbPath, os.Getpid())
	_ = os.Remove(compactTmp)
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(compactTmp)
		}
	}()

	srcConn, err := OpenSQLiteReadWrite(dbPath, 10000)
	if err != nil {
		return nil, err
	}
	_, vacErr := srcConn.Exec("VACUUM INTO ?", compactTmp)
	_ = srcConn.Close()
	if vacErr != nil {
		return nil, vacErr
	}

	// Independently verify compacted database before touching live DB.
	chkConn, err := OpenSQLiteReadWrite(compactTmp, 10000)
	if err != nil {
		return nil, err
	}
	icRows, err := chkConn.Query("PRAGMA integrity_check")
	if err != nil {
		_ = chkConn.Close()
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("compacted SQLite integrity_check query failed for %s: %v", dbPath, err), err,
		)
	}
	var icResults []string
	for icRows.Next() {
		var s string
		if err := icRows.Scan(&s); err == nil {
			icResults = append(icResults, s)
		}
	}
	_ = icRows.Close()
	if len(icResults) != 1 || !strings.EqualFold(strings.TrimSpace(icResults[0]), "ok") {
		_ = chkConn.Close()
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("compacted SQLite integrity_check failed for %s: %v", dbPath, icResults),
		)
	}

	fkRows, err := chkConn.Query("PRAGMA foreign_key_check")
	if err != nil {
		_ = chkConn.Close()
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("compacted SQLite foreign_key_check query failed for %s: %v", dbPath, err), err,
		)
	}
	fkViolations := 0
	for fkRows.Next() {
		fkViolations++
	}
	_ = fkRows.Close()
	_ = chkConn.Close()
	if fkViolations > 0 {
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("compacted SQLite foreign_key_check failed for %s (%d violations)", dbPath, fkViolations),
		)
	}

	// Remove old WAL/SHM before atomic swap so the compacted DB never replays stale WAL.
	_ = os.Remove(walPath)
	_ = os.Remove(shmPath)

	if err := os.Rename(compactTmp, dbPath); err != nil {
		return nil, err
	}
	cleanupTmp = false

	if reenableWAL {
		if wConn, err := OpenSQLiteReadWrite(dbPath, 10000); err == nil {
			_, _ = wConn.Exec("PRAGMA journal_mode = WAL")
			_ = wConn.Close()
		}
	}

	bytesAfter := measureBytes()
	reclaimed := bytesBefore - bytesAfter
	if reclaimed < 0 {
		reclaimed = 0
	}
	return &SQLiteCompactResult{
		Compacted:      true,
		BytesBefore:    bytesBefore,
		BytesAfter:     bytesAfter,
		ReclaimedBytes: reclaimed,
	}, nil
}
