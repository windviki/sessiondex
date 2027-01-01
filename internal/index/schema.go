// Package index implements the SQLite FTS5 search index layer for sessiondex
// using github.com/mattn/go-sqlite3 (CGO, -tags sqlite_fts5).
//
// Schema v7 upgrades messages_fts to use SQLite 3.55's contentless_delete=1
// option alongside content='' and tokenize='unicode61', allowing message
// deletions and source re-parses to cleanly delete inverted-index postings
// without accumulating orphan entries while still keeping the index contentless.
package index

import (
	"fmt"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/windviki/sessiondex/internal/model"
)

// SchemaVersion is bumped on incompatible index schema changes; opening an
// older index safely wipes and compacts it for clean rebuild.
const SchemaVersion = 7

// SDXURIPrefix is the logical URI prefix for archive-backed source paths.
const SDXURIPrefix = "sdx://"

// SentinelFilename is the marker file present in online .sdx archive mount roots.
const SentinelFilename = ".sessiondex-archive.json"

// SchemaSQL defines the full v7 SQLite schema for sessiondex.
const SchemaSQL = `
CREATE TABLE IF NOT EXISTS meta(
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions(
  id INTEGER PRIMARY KEY,
  agent TEXT NOT NULL,
  session_id TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  cwd TEXT NOT NULL DEFAULT '',
  file_path TEXT NOT NULL DEFAULT '',
  sources TEXT NOT NULL DEFAULT '[]',
  subagent INTEGER NOT NULL DEFAULT 0,
  parent_session_id TEXT NOT NULL DEFAULT '',
  first_ts INTEGER NOT NULL DEFAULT 0,
  last_ts INTEGER NOT NULL DEFAULT 0,
  msg_count INTEGER NOT NULL DEFAULT 0,
  models TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  fresh_input_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL,
  large_cache_misses INTEGER NOT NULL DEFAULT 0,
  large_cache_miss_tokens INTEGER NOT NULL DEFAULT 0,
  storage TEXT NOT NULL DEFAULT 'live',
  archive_mount TEXT NOT NULL DEFAULT '',
  archive_relpath TEXT NOT NULL DEFAULT '',
  archived_at INTEGER NOT NULL DEFAULT 0,
  source_host TEXT NOT NULL DEFAULT '',
  root_session_id TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  UNIQUE(agent, session_id)
);
CREATE INDEX IF NOT EXISTS idx_sessions_agent ON sessions(agent, last_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_cwd ON sessions(cwd);
CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(agent, parent_session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_storage ON sessions(storage, last_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_mount ON sessions(archive_mount);
CREATE INDEX IF NOT EXISTS idx_sessions_root ON sessions(agent, root_session_id);
CREATE TABLE IF NOT EXISTS sources(
  path TEXT PRIMARY KEY,
  agent TEXT NOT NULL,
  session_key TEXT NOT NULL,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  state TEXT NOT NULL DEFAULT '{}',
  storage TEXT NOT NULL DEFAULT 'live',
  mount_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS archive_mounts(
  mount_id TEXT PRIMARY KEY,
  label TEXT NOT NULL DEFAULT '',
  root_path TEXT NOT NULL,
  removable INTEGER NOT NULL DEFAULT 0,
  online INTEGER NOT NULL DEFAULT 1,
  last_seen_ts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  agent TEXT NOT NULL,
  session_rowid INTEGER NOT NULL,
  src TEXT NOT NULL,
  msg_key TEXT NOT NULL UNIQUE,
  role TEXT NOT NULL,
  ts_ms INTEGER NOT NULL,
  subagent INTEGER NOT NULL DEFAULT 0,
  subagent_id TEXT NOT NULL DEFAULT '',
  tools TEXT NOT NULL DEFAULT '[]',
  locator TEXT NOT NULL DEFAULT '{}',
  model TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  fresh_input_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL,
  snippet TEXT NOT NULL DEFAULT '',
  text TEXT NOT NULL DEFAULT '',
  reasoning TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_rowid);
CREATE INDEX IF NOT EXISTS idx_messages_src ON messages(src);
CREATE INDEX IF NOT EXISTS idx_messages_agent_ts ON messages(agent, ts_ms);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(ts_ms);
CREATE INDEX IF NOT EXISTS idx_messages_model ON messages(model);
CREATE TABLE IF NOT EXISTS message_tools(
  message_id INTEGER NOT NULL,
  agent TEXT NOT NULL,
  tool_name TEXT NOT NULL,
  tool_lower TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_message_tools_msg ON message_tools(message_id);
CREATE INDEX IF NOT EXISTS idx_message_tools_lower ON message_tools(tool_lower, message_id);
CREATE INDEX IF NOT EXISTS idx_message_tools_agent ON message_tools(agent, tool_name);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  text, reasoning, tools, outputs,
  content='',
  contentless_delete=1,
  tokenize='unicode61'
);
`

const dropAllTablesSQL = `
DROP TABLE IF EXISTS messages_fts;
DROP TABLE IF EXISTS message_tools;
DROP TABLE IF EXISTS messages;
DROP TABLE IF EXISTS sources;
DROP TABLE IF EXISTS archive_mounts;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS meta;
`

// MessageKey returns the unique per-message key used in the messages table
// (matching Python index.message_key).
func MessageKey(rec model.MessageRecord) string {
	return rec.MessageKey()
}

// NormalizeArchiveRelpath normalizes and validates an archive-internal relative
// POSIX NFC path, rejecting NUL bytes, absolute paths, Windows drive prefixes,
// empty paths, and parent traversals ('..').
func NormalizeArchiveRelpath(relpath string) (string, error) {
	if relpath == "" {
		return "", fmt.Errorf("archive relative path must be a non-empty string")
	}
	if strings.ContainsRune(relpath, '\x00') {
		return "", fmt.Errorf("NUL byte rejected in archive path: %q", relpath)
	}
	if strings.HasPrefix(relpath, "/") || strings.HasPrefix(relpath, `\`) {
		return "", fmt.Errorf("absolute path rejected in archive: %q", relpath)
	}
	if len(relpath) >= 2 && isASCIIAlpha(relpath[0]) && relpath[1] == ':' {
		return "", fmt.Errorf("drive-qualified path rejected in archive: %q", relpath)
	}
	replaced := strings.ReplaceAll(relpath, `\`, "/")
	normalized := norm.NFC.String(replaced)
	var parts []string
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", fmt.Errorf("parent traversal ('..') rejected in archive path: %q", relpath)
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("archive path resolves to empty: %q", relpath)
	}
	return strings.Join(parts, "/"), nil
}

// MakeSDXURI builds a logical mount-relative source URI "sdx://<mount_id>/<relpath>".
func MakeSDXURI(mountID, relpath string) (string, error) {
	if mountID == "" {
		return "", fmt.Errorf("mount_id must be non-empty")
	}
	normRel, err := NormalizeArchiveRelpath(relpath)
	if err != nil {
		return "", err
	}
	return SDXURIPrefix + mountID + "/" + normRel, nil
}

// ParseSDXURI parses "sdx://<mount_id>/<relpath>" into (mountID, relpath).
func ParseSDXURI(uri string) (string, string, error) {
	if !strings.HasPrefix(uri, SDXURIPrefix) {
		return "", "", fmt.Errorf("not an sdx:// URI: %q", uri)
	}
	rest := uri[len(SDXURIPrefix):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash == len(rest)-1 {
		return "", "", fmt.Errorf("malformed sdx:// URI: %q", uri)
	}
	mountID := rest[:slash]
	relpath, err := NormalizeArchiveRelpath(rest[slash+1:])
	if err != nil {
		return "", "", err
	}
	return mountID, relpath, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func normalizeStorageFilter(storage string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(storage))
	switch s {
	case "", "all", "*":
		return "", nil
	case "live":
		return "live", nil
	case "archive", "archived":
		return "archive", nil
	default:
		return "", fmt.Errorf("invalid storage filter %q; expected all, live, or archive", storage)
	}
}
