package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/model"
)

func upsertArchiveMountExec(exec dbExecutor, mount model.ArchiveMount) error {
	remInt := 0
	if mount.Removable {
		remInt = 1
	}
	onInt := 0
	if mount.Online {
		onInt = 1
	}
	lastSeen := mount.LastSeenTS
	if lastSeen == 0 && mount.Online {
		lastSeen = time.Now().UnixMilli()
	}
	_, err := exec.Exec(`
		INSERT INTO archive_mounts(mount_id, label, root_path, removable, online, last_seen_ts)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(mount_id) DO UPDATE SET
		  label=CASE WHEN excluded.label <> '' THEN excluded.label ELSE archive_mounts.label END,
		  root_path=CASE WHEN excluded.root_path <> '' THEN excluded.root_path ELSE archive_mounts.root_path END,
		  removable=excluded.removable,
		  online=excluded.online,
		  last_seen_ts=CASE WHEN excluded.online = 1 THEN excluded.last_seen_ts ELSE archive_mounts.last_seen_ts END`,
		mount.MountID, mount.Label, mount.RootPath, remInt, onInt, lastSeen,
	)
	return err
}

// UpsertArchiveMount inserts or updates a row in archive_mounts.
func (idx *Index) UpsertArchiveMount(mount model.ArchiveMount) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return upsertArchiveMountExec(idx.writeDB, mount)
}

// UpsertArchiveMount inserts or updates an archive mount within the transaction.
func (t *Tx) UpsertArchiveMount(mount model.ArchiveMount) error {
	return upsertArchiveMountExec(t.tx, mount)
}

func setMountOnlineExec(exec dbExecutor, mountID string, online bool) error {
	if online {
		_, err := exec.Exec(
			"UPDATE archive_mounts SET online=1, last_seen_ts=? WHERE mount_id=?",
			time.Now().UnixMilli(), mountID,
		)
		return err
	}
	_, err := exec.Exec("UPDATE archive_mounts SET online=0 WHERE mount_id=?", mountID)
	return err
}

// SetMountOnline updates the online flag (and last_seen_ts when online=true) for mountID.
func (idx *Index) SetMountOnline(mountID string, online bool) error {
	if idx.cfg.readOnly {
		return ErrReadOnly
	}
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()
	return setMountOnlineExec(idx.writeDB, mountID, online)
}

// SetMountOnline updates a mount's online flag within the transaction.
func (t *Tx) SetMountOnline(mountID string, online bool) error {
	return setMountOnlineExec(t.tx, mountID, online)
}

func listArchiveMountsExec(exec dbExecutor) ([]ArchiveMountRow, error) {
	rows, err := exec.Query(`
		SELECT am.mount_id, am.label, am.root_path, am.removable,
		       am.online, am.last_seen_ts,
		       COUNT(s.id) AS sessions
		FROM archive_mounts am
		LEFT JOIN sessions s
		  ON s.storage = 'archive' AND s.archive_mount = am.mount_id
		GROUP BY am.mount_id
		ORDER BY am.online DESC, am.removable ASC, am.mount_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ArchiveMountRow{}
	for rows.Next() {
		var r ArchiveMountRow
		var remInt, onInt int
		if err := rows.Scan(&r.MountID, &r.Label, &r.RootPath, &remInt, &onInt, &r.LastSeenTS, &r.Sessions); err != nil {
			return nil, err
		}
		r.Removable = remInt != 0
		r.Online = onInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListArchiveMounts returns all known archive mounts with online status and indexed session counts.
func (idx *Index) ListArchiveMounts() ([]ArchiveMountRow, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	return listArchiveMountsExec(idx.readDB)
}

// GetArchiveMount returns a single mount record by mountID, or (nil, nil) if absent.
func (idx *Index) GetArchiveMount(mountID string) (*ArchiveMountRow, error) {
	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()

	var r ArchiveMountRow
	var remInt, onInt int
	err := idx.readDB.QueryRow(`
		SELECT am.mount_id, am.label, am.root_path, am.removable,
		       am.online, am.last_seen_ts,
		       COUNT(s.id) AS sessions
		FROM archive_mounts am
		LEFT JOIN sessions s
		  ON s.storage = 'archive' AND s.archive_mount = am.mount_id
		WHERE am.mount_id = ?
		GROUP BY am.mount_id`,
		mountID,
	).Scan(&r.MountID, &r.Label, &r.RootPath, &remInt, &onInt, &r.LastSeenTS, &r.Sessions)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Removable = remInt != 0
	r.Online = onInt != 0
	return &r, nil
}

// RebindSessionToArchive performs zero-orphan in-place rebinding of an indexed
// live (or previously archived) session to a .sdx archive bundle, updating
// sessions metadata and messages.{src, locator, msg_key} while preserving
// messages.id and messages_fts.rowid.
//
// Returns (true, nil) if rebound in place, or (false, nil) if the session is
// missing or its indexed message count does not match params' frame map.
func (idx *Index) RebindSessionToArchive(agent, sessionID string, params RebindParams) (bool, error) {
	if idx.cfg.readOnly {
		return false, ErrReadOnly
	}
	normRel, err := NormalizeArchiveRelpath(params.ArchiveRelpath)
	if err != nil {
		return false, err
	}
	sdxURI, err := MakeSDXURI(params.ArchiveMount, normRel)
	if err != nil {
		return false, err
	}

	seqToFL := make(map[int][2]int)
	if len(params.SeqMap) > 0 {
		for seq, fl := range params.SeqMap {
			seqToFL[seq] = fl
		}
	} else {
		for fIdx, entry := range params.FrameEntries {
			if len(entry) < 2 {
				continue
			}
			startSeq, count := entry[0], entry[1]
			for offset := 0; offset < count; offset++ {
				seqToFL[startSeq+offset] = [2]int{fIdx, offset}
			}
		}
	}

	idx.rwmu.RLock()
	defer idx.rwmu.RUnlock()
	idx.wmu.Lock()
	defer idx.wmu.Unlock()

	tx, err := idx.writeDB.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	sess, err := getSessionExec(tx, agent, sessionID)
	if err != nil || sess == nil {
		return false, err
	}

	type msgRef struct {
		id     int64
		msgKey string
	}
	rows, err := tx.Query(
		"SELECT id, msg_key FROM messages WHERE session_rowid=? ORDER BY ts_ms ASC, id ASC",
		sess.ID,
	)
	if err != nil {
		return false, err
	}
	var msgRows []msgRef
	hasSDXKey := false
	for rows.Next() {
		var mr msgRef
		if err := rows.Scan(&mr.id, &mr.msgKey); err != nil {
			rows.Close()
			return false, err
		}
		if strings.HasPrefix(mr.msgKey, "sdx:") {
			hasSDXKey = true
		}
		msgRows = append(msgRows, mr)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}

	if len(msgRows) != len(seqToFL) {
		return false, nil
	}
	for i := range msgRows {
		if _, ok := seqToFL[i]; !ok {
			return false, nil
		}
	}

	rootSID := params.RootSessionID
	if rootSID == "" {
		rootSID = sessionID
	}
	sourcesJSON, err := json.Marshal([]string{sdxURI})
	if err != nil {
		return false, err
	}

	if _, err := tx.Exec(`
		UPDATE sessions SET
		  storage='archive',
		  file_path=?,
		  sources=?,
		  archive_mount=?,
		  archive_relpath=?,
		  archived_at=?,
		  source_host=?,
		  root_session_id=?,
		  content_sha256=?
		WHERE id=?`,
		sdxURI, string(sourcesJSON), params.ArchiveMount, normRel,
		params.ArchivedAt, params.SourceHost, rootSID, params.ContentSHA256, sess.ID,
	); err != nil {
		return false, fmt.Errorf("update session for archive rebind: %w", err)
	}

	if hasSDXKey {
		if _, err := tx.Exec(
			"UPDATE messages SET msg_key = '__rebind__' || id WHERE session_rowid=?",
			sess.ID,
		); err != nil {
			return false, err
		}
	}

	for seq, mr := range msgRows {
		fl := seqToFL[seq]
		newLoc := model.NewSDXLocator(
			params.ArchiveMount,
			normRel,
			params.SessionIdx,
			sessionID,
			seq,
			fl[0],
			fl[1],
		)
		locJSON, err := json.Marshal(newLoc)
		if err != nil {
			return false, err
		}
		newKey := fmt.Sprintf("sdx:%s:%s:%d", agent, sessionID, seq)
		if _, err := tx.Exec(
			"UPDATE messages SET src=?, locator=?, msg_key=? WHERE id=?",
			sdxURI, string(locJSON), newKey, mr.id,
		); err != nil {
			return false, fmt.Errorf("rebind message %d: %w", mr.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
