package index

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

// dbExecutor abstracts *sql.DB and *sql.Tx so core SQL helpers work seamlessly
// both standalone and inside batched scan transactions.
type dbExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Index is the concurrency-safe SQLite FTS5 index data-access layer.
//
// Concurrency model:
//   - Concurrent read queries acquire rwmu.RLock() and execute against readDB
//     (WAL snapshot pool with up to 4 concurrent connections and query_only=ON).
//   - Write operations acquire rwmu.RLock() followed by wmu.Lock() and execute
//     against writeDB (single serialized writer connection, preventing SQLITE_BUSY).
//   - Exclusive maintenance operations (Compact, Rebuild, Close) acquire
//     rwmu.Lock(), draining active readers and writers cleanly before VACUUM
//     or schema reset.
type Index struct {
	path          string
	cfg           openConfig
	writeDB       *sql.DB
	readDB        *sql.DB
	rebuiltOnOpen bool

	rwmu sync.RWMutex
	wmu  sync.Mutex

	cacheMu         sync.RWMutex
	sessionRowCache map[sessionCacheKey]int64
}

type sessionCacheKey struct {
	agent     string
	sessionID string
}

// Open opens (or creates and initializes) a sessiondex SQLite FTS5 index at path.
func Open(path string, opts ...Option) (*Index, error) {
	cfg := defaultOpenConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	isMemory := path == ":memory:" || strings.HasPrefix(path, "file::memory:")
	if !cfg.readOnly && !isMemory {
		dir := filepath.Dir(path)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create index dir %s: %w", dir, err)
			}
		}
	}

	idx := &Index{
		path:            path,
		cfg:             cfg,
		sessionRowCache: make(map[sessionCacheKey]int64),
	}

	if cfg.readOnly {
		dsn := sqliteDSN(path, true, cfg.busyTimeoutMs)
		rdb, err := sql.Open("sqlite3", dsn)
		if err != nil {
			return nil, fmt.Errorf("open read-only index %s: %w", path, err)
		}
		if isMemory {
			rdb.SetMaxOpenConns(1)
		} else {
			rdb.SetMaxOpenConns(4)
		}
		if err := rdb.Ping(); err != nil {
			_ = rdb.Close()
			return nil, fmt.Errorf("ping read-only index %s: %w", path, err)
		}
		idx.readDB = rdb
		return idx, nil
	}

	wDSN := sqliteDSN(path, false, cfg.busyTimeoutMs)
	wdb, err := sql.Open("sqlite3", wDSN)
	if err != nil {
		return nil, fmt.Errorf("open index %s: %w", path, err)
	}
	wdb.SetMaxOpenConns(1)
	if err := wdb.Ping(); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("ping index %s: %w", path, err)
	}

	if err := applyWritePragmas(wdb, isMemory, cfg.busyTimeoutMs); err != nil {
		_ = wdb.Close()
		return nil, err
	}

	// Schema migration must run before SchemaSQL: CREATE INDEX on a column
	// added by a newer version would fail against an older table.
	if _, err := wdb.Exec("CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("init meta table: %w", err)
	}

	idx.writeDB = wdb
	rebuilt, err := idx.checkSchemaVersionLocked()
	if err != nil {
		_ = wdb.Close()
		return nil, err
	}
	idx.rebuiltOnOpen = rebuilt

	if _, err := wdb.Exec(SchemaSQL); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("apply index schema: %w", err)
	}

	toolsIndexed, err := getMetaExec(wdb, "tools_indexed", "")
	if err != nil {
		_ = wdb.Close()
		return nil, err
	}
	if toolsIndexed == "" {
		var one int
		err := wdb.QueryRow("SELECT 1 FROM messages LIMIT 1").Scan(&one)
		if err == sql.ErrNoRows {
			if err := setMetaExec(wdb, "tools_indexed", "1"); err != nil {
				_ = wdb.Close()
				return nil, err
			}
		} else if err != nil {
			_ = wdb.Close()
			return nil, fmt.Errorf("check messages emptiness: %w", err)
		}
	}

	if isMemory {
		idx.readDB = wdb
	} else {
		rDSN := sqliteDSN(path, true, cfg.busyTimeoutMs)
		rdb, err := sql.Open("sqlite3", rDSN)
		if err != nil {
			_ = wdb.Close()
			return nil, fmt.Errorf("open index reader pool %s: %w", path, err)
		}
		rdb.SetMaxOpenConns(4)
		if err := rdb.Ping(); err != nil {
			_ = rdb.Close()
			_ = wdb.Close()
			return nil, fmt.Errorf("ping index reader pool %s: %w", path, err)
		}
		idx.readDB = rdb
	}

	return idx, nil
}

func sqliteDSN(path string, readOnly bool, busyTimeoutMs int) string {
	if path == ":memory:" || strings.HasPrefix(path, "file::memory:") {
		if busyTimeoutMs <= 0 {
			busyTimeoutMs = 5000
		}
		return fmt.Sprintf("file::memory:?_busy_timeout=%d&_temp_store=MEMORY", busyTimeoutMs)
	}
	if busyTimeoutMs <= 0 {
		busyTimeoutMs = 5000
	}
	slashed := filepath.ToSlash(path)
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(slashed)
	if readOnly {
		return fmt.Sprintf("file:%s?mode=ro&_query_only=1&_busy_timeout=%d&_temp_store=MEMORY", escaped, busyTimeoutMs)
	}
	return fmt.Sprintf("file:%s?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=%d&_temp_store=MEMORY", escaped, busyTimeoutMs)
}

func applyWritePragmas(db *sql.DB, isMemory bool, busyTimeoutMs int) error {
	pragmas := []string{
		fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeoutMs),
		"PRAGMA temp_store=MEMORY",
	}
	if !isMemory {
		pragmas = append([]string{
			"PRAGMA journal_mode=WAL",
			"PRAGMA synchronous=NORMAL",
		}, pragmas...)
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return fmt.Errorf("exec %s: %w", p, err)
		}
	}
	return nil
}

func (idx *Index) checkSchemaVersionLocked() (bool, error) {
	version, err := getMetaExec(idx.writeDB, "schema_version", "0")
	if err != nil {
		return false, err
	}
	want := strconv.Itoa(SchemaVersion)
	if version == want {
		return false, nil
	}

	var hadContent bool
	var count int
	if err := idx.writeDB.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err == nil && count > 0 {
		hadContent = true
	}

	if version != "0" || hadContent {
		if _, err := idx.writeDB.Exec(dropAllTablesSQL); err != nil {
			return false, fmt.Errorf("drop legacy schema tables: %w", err)
		}
		idx.reclaimSpaceLocked()
		if _, err := idx.writeDB.Exec(SchemaSQL); err != nil {
			return false, fmt.Errorf("recreate schema after migration: %w", err)
		}
		if err := setMetaExec(idx.writeDB, "tools_indexed", "1"); err != nil {
			return false, err
		}
	}
	if err := setMetaExec(idx.writeDB, "schema_version", want); err != nil {
		return false, err
	}
	return hadContent, nil
}

func (idx *Index) reclaimSpaceLocked() {
	if idx.writeDB == nil {
		return
	}
	_, _ = idx.writeDB.Exec("VACUUM")
	_, _ = idx.writeDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
}

// Path returns the filesystem path (or ":memory:") of the index database.
func (idx *Index) Path() string {
	return idx.path
}

// RebuiltOnOpen reports whether opening the index wiped a pre-existing older schema.
func (idx *Index) RebuiltOnOpen() bool {
	return idx.rebuiltOnOpen
}

// Conn returns the primary *sql.DB (the read-write handle, or the read-only
// handle when opened with WithReadOnly(true)).
func (idx *Index) Conn() *sql.DB {
	if idx.writeDB != nil {
		return idx.writeDB
	}
	return idx.readDB
}

// ReadConn returns the concurrent WAL read-only *sql.DB pool (safe for
// concurrent SELECT / FTS5 MATCH queries alongside background scans).
func (idx *Index) ReadConn() *sql.DB {
	return idx.readDB
}

// Close cleanly closes both read and write SQLite pools.
func (idx *Index) Close() error {
	idx.rwmu.Lock()
	defer idx.rwmu.Unlock()

	var firstErr error
	if idx.readDB != nil && idx.readDB != idx.writeDB {
		if err := idx.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if idx.writeDB != nil {
		if err := idx.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	idx.readDB = nil
	idx.writeDB = nil
	return firstErr
}

// Compact reclaims freed pages and truncates the WAL journal (VACUUM + wal_checkpoint).
func (idx *Index) Compact() error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.Lock()
	defer idx.rwmu.Unlock()

	if _, err := idx.writeDB.Exec("VACUUM"); err != nil {
		return fmt.Errorf("VACUUM: %w", err)
	}
	if _, err := idx.writeDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("wal_checkpoint(TRUNCATE): %w", err)
	}
	return nil
}

// Rebuild drops all index tables, reclaims disk space, and recreates an empty v7 schema.
func (idx *Index) Rebuild() error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.Lock()
	defer idx.rwmu.Unlock()

	if _, err := idx.writeDB.Exec(dropAllTablesSQL); err != nil {
		return fmt.Errorf("drop tables during rebuild: %w", err)
	}
	idx.reclaimSpaceLocked()
	if _, err := idx.writeDB.Exec(SchemaSQL); err != nil {
		return fmt.Errorf("recreate schema during rebuild: %w", err)
	}
	if err := setMetaExec(idx.writeDB, "schema_version", strconv.Itoa(SchemaVersion)); err != nil {
		return err
	}
	if err := setMetaExec(idx.writeDB, "tools_indexed", "1"); err != nil {
		return err
	}
	idx.clearSessionCache()
	return nil
}

// -- Meta & tool index helpers ------------------------------------------------

func getMetaExec(exec dbExecutor, key, defaultVal string) (string, error) {
	var val string
	err := exec.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&val)
	if err == sql.ErrNoRows {
		return defaultVal, nil
	}
	if err != nil {
		return defaultVal, fmt.Errorf("get meta %q: %w", key, err)
	}
	return val, nil
}

func setMetaExec(exec dbExecutor, key, value string) error {
	_, err := exec.Exec(
		"INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, value,
	)
	if err != nil {
		return fmt.Errorf("set meta %q: %w", key, err)
	}
	return nil
}

// GetMeta reads a key from the meta table, returning defaultVal if absent.
func (idx *Index) GetMeta(key, defaultVal string) (string, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	return getMetaExec(idx.readDB, key, defaultVal)
}

// SetMeta upserts a key/value pair into the meta table.
func (idx *Index) SetMeta(key, value string) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return setMetaExec(idx.writeDB, key, value)
}

// ToolsIndexed reports whether the auxiliary message_tools lookup table is populated.
func (idx *Index) ToolsIndexed() (bool, error) {
	v, err := idx.GetMeta("tools_indexed", "0")
	return v == "1", err
}

// BackfillMessageTools rebuilds message_tools in-place from messages.tools JSON.
func (idx *Index) BackfillMessageTools() (int64, error) {
	if idx.cfg.readOnly {
		return 0, ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM message_tools"); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`
		INSERT INTO message_tools(message_id, agent, tool_name, tool_lower)
		SELECT m.id, m.agent, json_extract(je.value, '$.name'),
		       lower(json_extract(je.value, '$.name'))
		FROM messages m, json_each(m.tools) je
		WHERE m.tools <> '[]'
		  AND json_extract(je.value, '$.name') IS NOT NULL
		  AND json_extract(je.value, '$.name') <> ''
	`)
	if err != nil {
		return 0, fmt.Errorf("backfill message_tools: %w", err)
	}
	if err := setMetaExec(tx, "tools_indexed", "1"); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// MarkScan records the current UTC epoch millisecond timestamp as last_scan.
func (idx *Index) MarkScan() error {
	return idx.SetMeta("last_scan", strconv.FormatInt(time.Now().UnixMilli(), 10))
}

// LastScanTS returns the epoch millisecond timestamp of the last recorded scan (0 if never scanned).
func (idx *Index) LastScanTS() (int64, error) {
	raw, err := idx.GetMeta("last_scan", "0")
	if err != nil || raw == "" {
		return 0, err
	}
	v, parseErr := strconv.ParseInt(raw, 10, 64)
	if parseErr != nil {
		return 0, nil
	}
	return v, nil
}

// -- Effective cap resolution -------------------------------------------------

func (idx *Index) effectiveTextCap(override int) int {
	if override > 0 {
		return override
	}
	if idx.cfg.storeExcerptCap > 0 {
		return idx.cfg.storeExcerptCap
	}
	if idx.cfg.textCap > 0 {
		return idx.cfg.textCap
	}
	return model.EffectiveTextCap()
}

func (idx *Index) effectiveReasoningCap(textCapOverride int) int {
	base := idx.cfg.reasoningCap
	if base <= 0 {
		base = model.EffectiveReasoningCap()
	}
	if textCapOverride > 0 {
		return min(base, textCapOverride)
	}
	if idx.cfg.storeExcerptCap > 0 {
		return min(base, idx.cfg.storeExcerptCap)
	}
	return base
}

func (idx *Index) effectiveToolInputCap() int {
	if idx.cfg.toolInputCap > 0 {
		return idx.cfg.toolInputCap
	}
	return model.EffectiveToolInputSummaryCap()
}

func (idx *Index) effectiveToolOutputCap(override int) int {
	if override > 0 {
		return override
	}
	if idx.cfg.indexToolOutputCap > 0 {
		return idx.cfg.indexToolOutputCap
	}
	if idx.cfg.toolOutputCapSet {
		return idx.cfg.toolOutputCap
	}
	return model.EffectiveToolOutputIndexCap()
}

func (idx *Index) effectiveToolOutputPreviewCap(effToolOutputCap int) int {
	base := idx.cfg.toolOutputPreviewCap
	if base <= 0 {
		base = model.EffectiveToolOutputPreviewCap()
	}
	if effToolOutputCap > 0 {
		return min(base, effToolOutputCap)
	}
	return base
}

func (idx *Index) effectiveCacheMissThreshold(override ...int) int {
	if len(override) > 0 {
		return override[0]
	}
	if idx.cfg.cacheMissSet {
		return idx.cfg.cacheMissThreshold
	}
	return model.EffectiveLargeCacheMissTokens()
}

// -- Session row cache helpers ------------------------------------------------

func (idx *Index) cachedSessionRow(agent, sessionID string) (int64, bool) {
	idx.cacheMu.RLock()
	id, ok := idx.sessionRowCache[sessionCacheKey{agent: agent, sessionID: sessionID}]
	idx.cacheMu.RUnlock()
	return id, ok
}

func (idx *Index) setCachedSessionRow(agent, sessionID string, id int64) {
	idx.cacheMu.Lock()
	idx.sessionRowCache[sessionCacheKey{agent: agent, sessionID: sessionID}] = id
	idx.cacheMu.Unlock()
}

func (idx *Index) evictCachedSessions(agent string, sessionIDs []string) {
	idx.cacheMu.Lock()
	if len(sessionIDs) == 0 {
		for k := range idx.sessionRowCache {
			if k.agent == agent {
				delete(idx.sessionRowCache, k)
			}
		}
	} else {
		for _, sid := range sessionIDs {
			delete(idx.sessionRowCache, sessionCacheKey{agent: agent, sessionID: sid})
		}
	}
	idx.cacheMu.Unlock()
}

func (idx *Index) clearSessionCache() {
	idx.cacheMu.Lock()
	idx.sessionRowCache = make(map[sessionCacheKey]int64)
	idx.cacheMu.Unlock()
}

// -- Batched transaction helper -----------------------------------------------

// Tx wraps an active write transaction against Index for high-throughput batch
// indexing (e.g., scanning a large JSONL file or SQLite provider in one commit).
type Tx struct {
	idx    *Index
	tx     *sql.Tx
	closed bool
}

// BeginTx starts an exclusive write transaction on Index. Callers must call
// Commit or Rollback to release the write lock.
func (idx *Index) BeginTx(ctx context.Context) (*Tx, error) {
	if idx.cfg.readOnly {
		return nil, ErrReadOnly
	}
	idx.rwmu.RLock()
	idx.wmu.Lock()
	sqlTx, err := idx.writeDB.BeginTx(ctx, nil)
	if err != nil {
		idx.wmu.Unlock()
		idx.rwmu.RUnlock()
		return nil, err
	}
	return &Tx{idx: idx, tx: sqlTx}, nil
}

// WithTx executes fn inside a single write transaction, committing on nil error
// and rolling back on error or panic.
func (idx *Index) WithTx(ctx context.Context, fn func(*Tx) error) (err error) {
	tx, err := idx.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback()
			panic(r)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Commit commits the transaction and releases the write lock.
func (t *Tx) Commit() error {
	if t.closed {
		return nil
	}
	t.closed = true
	err := t.tx.Commit()
	t.idx.wmu.Unlock()
	t.idx.rwmu.RUnlock()
	return err
}

// Rollback aborts the transaction and releases the write lock.
func (t *Tx) Rollback() error {
	if t.closed {
		return nil
	}
	t.closed = true
	err := t.tx.Rollback()
	t.idx.wmu.Unlock()
	t.idx.rwmu.RUnlock()
	return err
}

// SQLTx returns the underlying *sql.Tx for advanced callers.
func (t *Tx) SQLTx() *sql.Tx {
	return t.tx
}

// SetMeta upserts a meta key within the transaction.
func (t *Tx) SetMeta(key, value string) error {
	return setMetaExec(t.tx, key, value)
}

// MarkScan records the current UTC millisecond timestamp as last_scan within the transaction.
func (t *Tx) MarkScan() error {
	return setMetaExec(t.tx, "last_scan", strconv.FormatInt(time.Now().UnixMilli(), 10))
}
