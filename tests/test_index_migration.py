"""Index schema migration: an older index is wiped before SCHEMA runs.

Regression: SCHEMA creates idx_messages_model; against a v2 messages table
without the model column the CREATE INDEX failed before the version check
could drop the old tables.
"""
import sqlite3

from sessiondex.index import Index, SCHEMA_VERSION


def test_v2_index_without_model_column_is_rebuilt(tmp_path):
    db = tmp_path / "index.sqlite"
    conn = sqlite3.connect(db)
    conn.executescript(
        """
        CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
        INSERT INTO meta VALUES('schema_version', '2');
        CREATE TABLE sessions(id INTEGER PRIMARY KEY, agent TEXT, session_id TEXT);
        INSERT INTO sessions VALUES(1, 'zcode', 's1');
        CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT, model TEXT);
        """
    )
    # simulate a v2 messages table: no model column
    conn.execute("ALTER TABLE messages RENAME TO messages_old")
    conn.execute("CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT)")
    conn.commit()
    conn.close()

    idx = Index(db)
    try:
        assert idx.get_meta("schema_version") == str(SCHEMA_VERSION)
        cols = {r["name"] for r in idx.conn.execute("PRAGMA table_info(messages)")}
        assert "model" in cols
        assert idx.conn.execute("SELECT COUNT(*) FROM sessions").fetchone()[0] == 0
    finally:
        idx.close()


def test_v5_index_is_rebuilt_to_v6_with_archive_tables(tmp_path):
    assert SCHEMA_VERSION == 6
    db = tmp_path / "index_v5.sqlite"
    conn = sqlite3.connect(db)
    conn.executescript(
        """
        CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
        INSERT INTO meta VALUES('schema_version', '5');
        CREATE TABLE sessions(id INTEGER PRIMARY KEY, agent TEXT, session_id TEXT);
        INSERT INTO sessions VALUES(1, 'claude', 'legacy-v5');
        CREATE TABLE sources(
          path TEXT PRIMARY KEY, agent TEXT, session_key TEXT,
          size INTEGER, mtime_ns INTEGER, state TEXT
        );
        CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT, model TEXT);
        """
    )
    conn.commit()
    conn.close()

    idx = Index(db)
    try:
        assert idx.rebuilt_on_open is True
        assert idx.get_meta("schema_version") == str(SCHEMA_VERSION)
        sess_cols = {r["name"] for r in idx.conn.execute("PRAGMA table_info(sessions)")}
        assert {"storage", "archive_mount", "archive_relpath", "archived_at", "source_host", "root_session_id", "content_sha256"} <= sess_cols
        src_cols = {r["name"] for r in idx.conn.execute("PRAGMA table_info(sources)")}
        assert {"storage", "mount_id"} <= src_cols
        tables = {
            r["name"]
            for r in idx.conn.execute("SELECT name FROM sqlite_master WHERE type='table'")
        }
        assert "archive_mounts" in tables
        assert idx.conn.execute("SELECT COUNT(*) FROM sessions").fetchone()[0] == 0
    finally:
        idx.close()
