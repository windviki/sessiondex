package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/archive/collectors"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/scanner"
)

type batchSessionRef struct {
	Agent     string
	SessionID string
}

func parseBatchSessionRefs(body map[string]any) ([]batchSessionRef, error) {
	rawList, ok := body["sessions"].([]any)
	if !ok || len(rawList) == 0 {
		return nil, errors.New("sessions must be a non-empty list of {agent, session_id}")
	}
	if len(rawList) > 500 {
		return nil, errors.New("batch limited to at most 500 sessions per request")
	}
	refs := make([]batchSessionRef, 0, len(rawList))
	for _, entry := range rawList {
		switch e := entry.(type) {
		case map[string]any:
			sid := strings.TrimSpace(fmt.Sprint(e["session_id"]))
			if e["session_id"] == nil || sid == "" {
				return nil, errors.New("each session entry requires non-empty session_id")
			}
			ag := ""
			if e["agent"] != nil {
				ag = strings.ToLower(strings.TrimSpace(fmt.Sprint(e["agent"])))
			}
			refs = append(refs, batchSessionRef{Agent: ag, SessionID: sid})
		case string:
			rawS := strings.TrimSpace(e)
			if rawS == "" {
				return nil, errors.New("invalid session reference in sessions list")
			}
			if idx := strings.IndexByte(rawS, '/'); idx >= 0 {
				refs = append(refs, batchSessionRef{
					Agent:     strings.ToLower(strings.TrimSpace(rawS[:idx])),
					SessionID: strings.TrimSpace(rawS[idx+1:]),
				})
			} else {
				refs = append(refs, batchSessionRef{SessionID: rawS})
			}
		default:
			return nil, errors.New("invalid session reference in sessions list")
		}
	}
	return refs, nil
}

func enrichArchivePlanItem(it collectors.ArchivePlanItem, resolvedSID string) map[string]any {
	m := structToMap(it)
	ensureNonNilSliceField(m, "session_ids")
	treeCount := len(it.SessionIDs)
	if treeCount == 0 {
		treeCount = 1
	}
	m["tree_count"] = treeCount
	if resolvedSID != "" {
		m["is_child_lookup"] = resolvedSID != it.RootSessionID
	}
	return m
}

func normalizeDeletePlanItem(it collectors.DeletePlanItem) collectors.DeletePlanItem {
	if it.SessionIDs == nil {
		it.SessionIDs = []string{}
	}
	if it.ArchiveBundles == nil {
		it.ArchiveBundles = []collectors.ArchivedBundleRef{}
	}
	for i := range it.ArchiveBundles {
		if it.ArchiveBundles[i].SessionIDs == nil {
			it.ArchiveBundles[i].SessionIDs = []string{}
		}
	}
	return it
}

// -- Single-Session Archive Plan & Run ----------------------------------------

func (s *Server) handleSessionArchivePlan(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	q := r.URL.Query()

	var body map[string]any
	if r.Method == http.MethodPost {
		var status int
		var err error
		body, status, err = decodeOptionalJSONObject(r)
		if err != nil {
			writeError(w, status, err.Error())
			return
		}
	}

	incAG, err := parseOptBoolQuery(q, "include_antigravity_db")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incOC, err := parseOptBoolQuery(q, "include_opencode_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incKimi, err := parseOptBoolQuery(q, "include_kimi_server_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	activeGrace, err := parseIntQuery(q, "active_grace", 300, intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if body != nil {
		if incAG == nil {
			if v, err := parseOptBoolField(body, "include_antigravity_db"); err != nil {
				writeError(w, http.StatusUnprocessableEntity, err.Error())
				return
			} else {
				incAG = v
			}
		}
		if incOC == nil {
			if v, err := parseOptBoolField(body, "include_opencode_events"); err != nil {
				writeError(w, http.StatusUnprocessableEntity, err.Error())
				return
			} else {
				incOC = v
			}
		}
		if incKimi == nil {
			if v, err := parseOptBoolField(body, "include_kimi_server_events"); err != nil {
				writeError(w, http.StatusUnprocessableEntity, err.Error())
				return
			} else {
				incKimi = v
			}
		}
		if _, has := body["active_grace"]; has && !q.Has("active_grace") {
			if v, err := parseActiveGraceField(body, 300); err != nil {
				writeError(w, http.StatusUnprocessableEntity, err.Error())
				return
			} else {
				activeGrace = v
			}
		}
	}

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	row, err := reqIdx.ResolveSession(agent, sessionID)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID
	defaults := s.archiveDefaultsMap()
	isSQLite := resolvedAgent == "zcode" || resolvedAgent == "opencode"
	sqliteNote := sqliteNoteFor([]string{resolvedAgent}, "archive")

	if row.Storage == "archive" {
		writeJSON(w, http.StatusOK, map[string]any{
			"agent":            resolvedAgent,
			"session_id":       resolvedSID,
			"already_archived": true,
			"eligible":         false,
			"active_reason":    "",
			"item":             nil,
			"archive_dir":      s.cfg.EffectiveArchiveDir(),
			"defaults":         defaults,
			"is_sqlite_agent":  isSQLite,
			"sqlite_note":      sqliteNote,
		})
		return
	}

	opts := s.buildArchiveOptions(incAG, incOC, incKimi, activeGrace, false)
	incCaches := false
	plan, err := collectors.PlanArchive(reqIdx, s.cfg, collectors.PlanArchiveOptions{
		Agents:        []string{resolvedAgent},
		SessionIDs:    []string{resolvedSID},
		IncludeCaches: &incCaches,
		Archive:       opts,
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if len(plan.SkippedActive) > 0 {
		it := plan.SkippedActive[0]
		writeJSON(w, http.StatusOK, map[string]any{
			"agent":            resolvedAgent,
			"session_id":       resolvedSID,
			"already_archived": false,
			"eligible":         false,
			"active_reason":    it.ActiveReason,
			"item":             enrichArchivePlanItem(it, resolvedSID),
			"archive_dir":      s.cfg.EffectiveArchiveDir(),
			"defaults":         defaults,
			"is_sqlite_agent":  isSQLite,
			"sqlite_note":      sqliteNote,
		})
		return
	}
	if len(plan.Items) == 0 {
		writeError(w, http.StatusNotFound, fmt.Sprintf("live source files for %s/%s were not found on disk", resolvedAgent, resolvedSID))
		return
	}

	it := plan.Items[0]
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":            resolvedAgent,
		"session_id":       resolvedSID,
		"already_archived": false,
		"eligible":         true,
		"active_reason":    "",
		"item":             enrichArchivePlanItem(it, resolvedSID),
		"archive_dir":      s.cfg.EffectiveArchiveDir(),
		"defaults":         defaults,
		"is_sqlite_agent":  isSQLite,
		"sqlite_note":      sqliteNote,
	})
}

func (s *Server) handleSessionArchive(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	payload, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	purgeSource := parseBoolField(payload, "purge_source", false)
	forceOnlineSQLite := parseBoolField(payload, "force_online_sqlite", false)
	activeGrace, err := parseActiveGraceField(payload, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incAG, err := parseOptBoolField(payload, "include_antigravity_db")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incOC, err := parseOptBoolField(payload, "include_opencode_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incKimi, err := parseOptBoolField(payload, "include_kimi_server_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	opts := s.buildArchiveOptions(incAG, incOC, incKimi, activeGrace, forceOnlineSQLite)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	row, err := reqIdx.ResolveSession(agent, sessionID)
	_ = reqIdx.Close()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID
	if row.Storage == "archive" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail":     fmt.Sprintf("session %s/%s is already archived", resolvedAgent, resolvedSID),
			"error":      "already_archived",
			"agent":      resolvedAgent,
			"session_id": resolvedSID,
		})
		return
	}

	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}

	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	workIdx, err := s.openIndex()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer workIdx.Close()

	incCaches := false
	plan, err := collectors.PlanArchive(workIdx, s.cfg, collectors.PlanArchiveOptions{
		Agents:        []string{resolvedAgent},
		SessionIDs:    []string{resolvedSID},
		IncludeCaches: &incCaches,
		Archive:       opts,
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if len(plan.SkippedActive) > 0 {
		it := plan.SkippedActive[0]
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail":        fmt.Sprintf("session is currently active or locked: %s", it.ActiveReason),
			"error":         "session_active",
			"active_reason": it.ActiveReason,
			"item":          enrichArchivePlanItem(it, ""),
		})
		return
	}
	if len(plan.Items) == 0 {
		writeError(w, http.StatusNotFound, fmt.Sprintf("live source files for %s/%s were not found on disk", resolvedAgent, resolvedSID))
		return
	}

	res, err := collectors.RunArchive(workIdx, s.cfg, collectors.RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: s.cfg.EffectiveArchiveDir(),
		PurgeSource: purgeSource,
		Archive:     opts,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if res.ArchivedCount <= 0 {
		if len(res.SkippedActive) > 0 {
			reason := res.SkippedActive[0].Reason
			if reason == "" {
				reason = "session became active"
			}
			writeJSON(w, http.StatusConflict, map[string]any{
				"detail":        fmt.Sprintf("session is currently active or locked: %s", reason),
				"error":         "session_active",
				"active_reason": reason,
			})
			return
		}
		errMsg := "archive failed"
		if len(res.Failed) > 0 && res.Failed[0].Error != "" {
			errMsg = res.Failed[0].Error
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("archive failed: %s", errMsg))
		return
	}

	didPurge := purgeSource && res.PurgedCount > 0
	if _, err := scanner.Scan(workIdx, s.cfg, scanner.ScanOptions{
		Ctx:         r.Context(),
		Only:        []string{resolvedAgent},
		Prune:       didPurge,
		ArchiveOnly: !didPurge,
	}); err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ts, err := workIdx.LastScanTS(); err == nil && ts > 0 {
		v := ts
		lastMS = &v
	}

	arc := res.Archived[0]
	sids := arc.SessionIDs
	if len(sids) == 0 {
		sids = []string{resolvedSID}
	}
	rootSID := arc.RootSessionID
	if rootSID == "" {
		rootSID = resolvedSID
	}
	srcB := res.TotalSourceBytes
	bunB := res.TotalBundleBytes
	savedB := srcB - bunB
	if savedB < 0 {
		savedB = 0
	}
	savedPct := 0.0
	if srcB > 0 {
		savedPct = round1((float64(savedB) / float64(srcB)) * 100.0)
	}
	purgeSkipped := res.PurgeSkipped
	if purgeSkipped == nil {
		purgeSkipped = []collectors.PurgeSkipItem{}
	}
	purgeDetails := res.PurgeDetails
	if purgeDetails == nil {
		purgeDetails = map[string]*collectors.PurgeAgentResult{}
	}
	failed := res.Failed
	if failed == nil {
		failed = []collectors.ArchiveFailureItem{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"agent":           resolvedAgent,
		"session_id":      resolvedSID,
		"root_session_id": rootSID,
		"session_ids":     sids,
		"tree_count":      len(sids),
		"batch_id":        res.BatchID,
		"archive_id":      arc.ArchiveID,
		"mount_id":        res.MountID,
		"relpath":         arc.Relpath,
		"archive_root":    res.ArchiveRoot,
		"source_bytes":    srcB,
		"bundle_bytes":    bunB,
		"saved_bytes":     savedB,
		"saved_pct":       savedPct,
		"purge_source":    purgeSource,
		"purged_count":    res.PurgedCount,
		"purge_skipped":   purgeSkipped,
		"purge_details":   purgeDetails,
		"failed":          failed,
		"storage":         "archive",
	})
}

// -- Single-Session Delete Plan & Delete --------------------------------------

func (s *Server) handleSessionDeletePlan(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	q := r.URL.Query()

	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		scope = "all"
	}
	activeGrace, err := parseIntQuery(q, "active_grace", 300, intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if r.Method == http.MethodPost {
		body, status, err := decodeOptionalJSONObject(r)
		if err != nil {
			writeError(w, status, err.Error())
			return
		}
		if rawScope, ok := body["scope"]; ok && rawScope != nil && !q.Has("scope") {
			scope = strings.TrimSpace(fmt.Sprint(rawScope))
		}
		if _, ok := body["active_grace"]; ok && !q.Has("active_grace") {
			if g, err := parseActiveGraceField(body, 300); err != nil {
				writeError(w, http.StatusUnprocessableEntity, err.Error())
				return
			} else {
				activeGrace = g
			}
		}
	}

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	row, err := reqIdx.ResolveSession(agent, sessionID)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID
	opts := s.buildArchiveOptions(nil, nil, nil, activeGrace, false)

	dp, err := collectors.PlanDelete(reqIdx, s.cfg, collectors.DeleteOptions{
		Agents:     []string{resolvedAgent},
		SessionIDs: []string{resolvedSID},
		Scope:      scope,
		Archive:    opts,
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	isSQLite := resolvedAgent == "zcode" || resolvedAgent == "opencode"
	sqliteNote := sqliteNoteFor([]string{resolvedAgent}, "delete")

	if len(dp.SkippedActive) > 0 {
		it := normalizeDeletePlanItem(dp.SkippedActive[0])
		var offMount any
		if it.ArchiveOffline {
			offMount = map[string]any{
				"mount_id":  it.OfflineMountID,
				"label":     it.OfflineMountLabel,
				"root_path": it.OfflineMountPath,
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"agent":            resolvedAgent,
			"session_id":       resolvedSID,
			"scope":            dp.Scope,
			"eligible":         false,
			"active_reason":    it.ActiveReason,
			"archive_offline":  it.ArchiveOffline,
			"offline_mount":    offMount,
			"stale_index_only": it.StaleIndexOnly,
			"has_live":         it.HasLive,
			"live_bytes":       it.LiveBytes,
			"has_archive":      it.HasArchive,
			"archive_bytes":    it.ArchiveBytes,
			"total_bytes":      it.TotalBytes,
			"is_sqlite_agent":  isSQLite,
			"sqlite_note":      sqliteNote,
			"item":             it,
		})
		return
	}

	if len(dp.OfflineBlocked) > 0 {
		it := normalizeDeletePlanItem(dp.OfflineBlocked[0])
		writeJSON(w, http.StatusOK, map[string]any{
			"agent":           resolvedAgent,
			"session_id":      resolvedSID,
			"scope":           dp.Scope,
			"eligible":        false,
			"active_reason":   "",
			"archive_offline": true,
			"offline_mount": map[string]any{
				"mount_id":  it.OfflineMountID,
				"label":     it.OfflineMountLabel,
				"root_path": it.OfflineMountPath,
			},
			"stale_index_only": false,
			"has_live":         it.HasLive,
			"live_bytes":       it.LiveBytes,
			"has_archive":      true,
			"archive_bytes":    it.ArchiveBytes,
			"total_bytes":      it.TotalBytes,
			"is_sqlite_agent":  isSQLite,
			"sqlite_note":      sqliteNote,
			"item":             it,
		})
		return
	}

	if len(dp.Items) == 0 {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no matching %s storage found for %s/%s", dp.Scope, resolvedAgent, resolvedSID))
		return
	}

	it := normalizeDeletePlanItem(dp.Items[0])
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":            resolvedAgent,
		"session_id":       resolvedSID,
		"scope":            dp.Scope,
		"eligible":         true,
		"active_reason":    "",
		"archive_offline":  false,
		"offline_mount":    nil,
		"stale_index_only": it.StaleIndexOnly,
		"has_live":         it.HasLive,
		"live_bytes":       it.LiveBytes,
		"has_archive":      it.HasArchive,
		"archive_bytes":    it.ArchiveBytes,
		"total_bytes":      dp.TotalBytes,
		"is_sqlite_agent":  isSQLite,
		"sqlite_note":      sqliteNote,
		"item":             it,
	})
}

func (s *Server) executeSingleDelete(
	w http.ResponseWriter,
	r *http.Request,
	agent, sessionID, scope string,
	forceOnlineSQLite bool,
	activeGrace int,
	compactIndex bool,
) {
	opts := s.buildArchiveOptions(nil, nil, nil, activeGrace, forceOnlineSQLite)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	row, err := reqIdx.ResolveSession(agent, sessionID)
	_ = reqIdx.Close()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID

	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}

	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	workIdx, err := s.openIndex()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer workIdx.Close()

	dp, err := collectors.PlanDelete(workIdx, s.cfg, collectors.DeleteOptions{
		Agents:     []string{resolvedAgent},
		SessionIDs: []string{resolvedSID},
		Scope:      scope,
		Archive:    opts,
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if len(dp.SkippedActive) > 0 {
		it := normalizeDeletePlanItem(dp.SkippedActive[0])
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail":        fmt.Sprintf("session is currently active or locked: %s", it.ActiveReason),
			"error":         "session_active",
			"active_reason": it.ActiveReason,
			"item":          it,
		})
		return
	}
	if len(dp.OfflineBlocked) > 0 {
		it := normalizeDeletePlanItem(dp.OfflineBlocked[0])
		writeOfflineError(w, &model.ArchiveOfflineError{
			MountID:  it.OfflineMountID,
			Label:    it.OfflineMountLabel,
			RootPath: it.OfflineMountPath,
			Relpath:  row.ArchiveRelpath,
		}, workIdx)
		return
	}
	if len(dp.Items) == 0 {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no matching %s storage found for %s/%s", dp.Scope, resolvedAgent, resolvedSID))
		return
	}

	res, err := collectors.DeleteSessions(workIdx, s.cfg, collectors.DeleteOptions{
		Plan:    dp,
		Scope:   dp.Scope,
		Archive: opts,
	})
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, workIdx)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if res.DeletedCount <= 0 {
		if len(res.SkippedActive) > 0 {
			reason := res.SkippedActive[0].Reason
			if reason == "" {
				reason = "session is currently active or locked"
			}
			writeJSON(w, http.StatusConflict, map[string]any{
				"detail":        fmt.Sprintf("session is currently active or locked: %s", reason),
				"error":         "session_active",
				"active_reason": reason,
			})
			return
		}
		errMsg := "delete failed"
		if len(res.Errors) > 0 && res.Errors[0].Error != "" {
			errMsg = res.Errors[0].Error
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("delete failed: %s", errMsg))
		return
	}

	compacted := false
	if compactIndex {
		if _, err := scanner.Scan(workIdx, s.cfg, scanner.ScanOptions{Ctx: r.Context(), Full: true}); err != nil {
			jobErr = err.Error()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		compacted = true
	}
	if ts, err := workIdx.LastScanTS(); err == nil && ts > 0 {
		v := ts
		lastMS = &v
	}

	rec := res.Deleted[0]
	sids := rec.SessionIDs
	if len(sids) == 0 {
		sids = []string{resolvedSID}
	}
	rootSID := rec.RootSessionID
	if rootSID == "" {
		rootSID = resolvedSID
	}
	treeCount := rec.TreeCount
	if treeCount <= 0 {
		treeCount = len(sids)
	}
	surv := rec.SurvivingStorage
	if surv == "" {
		surv = "none"
	}
	delBundles := rec.DeletedBundles
	if delBundles == nil {
		delBundles = []string{}
	}
	liveDetails := res.LiveDetails
	if liveDetails == nil {
		liveDetails = map[string]*collectors.PurgeAgentResult{}
	}
	effScope := res.Scope
	if effScope == "" {
		effScope = scope
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                        true,
		"agent":                     resolvedAgent,
		"session_id":                resolvedSID,
		"root_session_id":           rootSID,
		"session_ids":               sids,
		"tree_count":                treeCount,
		"scope":                     effScope,
		"live_deleted":              rec.LiveDeleted,
		"archive_deleted":           rec.ArchiveDeleted,
		"stale_index_pruned":        rec.StaleIndexPruned,
		"surviving_storage":         surv,
		"reclaimed_live_bytes":      res.ReclaimedLiveBytes,
		"reclaimed_archive_bytes":   res.ReclaimedArchiveBytes,
		"reclaimed_bytes":           res.ReclaimedBytes,
		"deleted_bundles":           delBundles,
		"live_details":              liveDetails,
		"compacted_index":           compacted,
		"compact_index_recommended": res.CompactIndexRecommended,
	})
}

func (s *Server) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	q := r.URL.Query()

	payload, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	effScope := "all"
	if q.Has("scope") && strings.TrimSpace(q.Get("scope")) != "" {
		effScope = strings.TrimSpace(q.Get("scope"))
	} else if v, ok := payload["scope"]; ok && v != nil {
		effScope = strings.TrimSpace(fmt.Sprint(v))
	}

	effForce := parseBoolField(payload, "force_online_sqlite", false)
	if qForce, err := parseOptBoolQuery(q, "force_online_sqlite"); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	} else if qForce != nil {
		effForce = *qForce
	}

	effGrace, err := parseActiveGraceField(payload, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if qGrace, err := parseOptIntQuery(q, "active_grace", intBound(0), nil); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	} else if qGrace != nil {
		effGrace = *qGrace
	}

	effCompact := parseBoolField(payload, "compact_index", false)
	if qCompact, err := parseOptBoolQuery(q, "compact_index"); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	} else if qCompact != nil {
		effCompact = *qCompact
	}

	s.executeSingleDelete(w, r, agent, sessionID, effScope, effForce, effGrace, effCompact)
}

func (s *Server) handleSessionDeletePost(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	payload, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	effScope := "all"
	if v, ok := payload["scope"]; ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
		effScope = strings.TrimSpace(fmt.Sprint(v))
	}
	effForce := parseBoolField(payload, "force_online_sqlite", false)
	effGrace, err := parseActiveGraceField(payload, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	effCompact := parseBoolField(payload, "compact_index", false)

	s.executeSingleDelete(w, r, agent, sessionID, effScope, effForce, effGrace, effCompact)
}

// -- Verify & Restore ---------------------------------------------------------

func (s *Server) resolveArchivedBundle(row *index.SessionRow) (bundlePath, mountID, relpath string, err error) {
	mountID = row.ArchiveMount
	relpath = row.ArchiveRelpath
	mounts := s.cfg.ResolvedArchiveMounts()
	mountsByID := make(map[string]model.ArchiveMount, len(mounts))
	for _, m := range mounts {
		mountsByID[m.MountID] = m
	}
	bundlePath, err = archive.ResolveBundlePath(mountID, relpath, mountsByID)
	return bundlePath, mountID, relpath, err
}

func (s *Server) handleSessionVerify(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	payload, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	deep := parseBoolField(payload, "deep", true)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	row, err := reqIdx.ResolveSession(agent, sessionID)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID
	if row.Storage != "archive" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail": fmt.Sprintf("session %s/%s is live (not archived)", resolvedAgent, resolvedSID),
			"error":  "not_archived",
		})
		return
	}

	bundlePath, mountID, relpath, err := s.resolveArchivedBundle(row)
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, reqIdx)
			return
		}
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	info, err := archive.VerifyBundle(bundlePath, deep)
	if err != nil {
		var corruptErr *model.ArchiveCorruptError
		var verifyErr *model.ArchiveVerificationError
		if errors.As(err, &corruptErr) || errors.As(err, &verifyErr) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"ok":         false,
				"error":      "archive_corrupt",
				"detail":     err.Error(),
				"agent":      resolvedAgent,
				"session_id": resolvedSID,
			})
			return
		}
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	manifest := info.Manifest
	if manifest == nil {
		manifest, _ = archive.ReadManifest(bundlePath)
	}
	restorable := true
	if manifest != nil {
		restorable = manifest.RawSummary.Restorable
	}
	rootSID := info.RootSessionID
	if rootSID == "" {
		rootSID = resolvedSID
	}
	sessCount := info.SessionCount
	if sessCount <= 0 {
		sessCount = 1
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"agent":           resolvedAgent,
		"session_id":      resolvedSID,
		"root_session_id": rootSID,
		"archive_id":      info.ArchiveID,
		"mount_id":        mountID,
		"relpath":         relpath,
		"deep":            deep,
		"bundle_sha256":   info.BundleSHA256,
		"bundle_bytes":    info.BundleBytes,
		"session_count":   sessCount,
		"member_count":    info.MemberCount,
		"restorable":      restorable,
	})
}

func (s *Server) handleSessionRestorePlan(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	row, err := reqIdx.ResolveSession(agent, sessionID)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID
	if row.Storage != "archive" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail": fmt.Sprintf("session %s/%s is already live", resolvedAgent, resolvedSID),
			"error":  "not_archived",
		})
		return
	}

	plan, err := collectors.PlanRestore(reqIdx, s.cfg, resolvedAgent, resolvedSID, collectors.RestoreOptions{
		Archive: s.buildArchiveOptions(nil, nil, nil, 300, false),
	})
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, reqIdx)
			return
		}
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	sids := plan.SessionIDs
	if len(sids) == 0 {
		sids = []string{plan.RootSessionID}
	}
	warnings := plan.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":               plan.Agent,
		"session_id":          plan.SessionID,
		"root_session_id":     plan.RootSessionID,
		"session_ids":         sids,
		"tree_count":          len(sids),
		"archive_id":          plan.ArchiveID,
		"mount_id":            plan.MountID,
		"relpath":             plan.Relpath,
		"bundle_bytes":        plan.BundleBytes,
		"restorable":          plan.Restorable,
		"include_native_db":   plan.IncludeNativeDB,
		"has_live":            plan.HasLive,
		"default_target_root": plan.DefaultTargetRoot,
		"warnings":            warnings,
	})
}

func (s *Server) handleSessionRestore(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	payload, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	force := parseBoolField(payload, "force", false)
	targetRoot := ""
	if rawTarget, ok := payload["target_root"]; ok && rawTarget != nil {
		targetRoot = normalizeTargetRoot(fmt.Sprint(rawTarget))
	}

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	row, err := reqIdx.ResolveSession(agent, sessionID)
	_ = reqIdx.Close()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	resolvedAgent := row.Agent
	resolvedSID := row.SessionID
	if row.Storage != "archive" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail": fmt.Sprintf("session %s/%s is already live (not archived)", resolvedAgent, resolvedSID),
			"error":  "not_archived",
		})
		return
	}

	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}

	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	workIdx, err := s.openIndex()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer workIdx.Close()

	bundlePath, mountID, relpath, err := s.resolveArchivedBundle(row)
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, workIdx)
			return
		}
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	res, err := collectors.RestoreBundleFile(s.cfg, bundlePath, collectors.RestoreOptions{
		TargetRoot: targetRoot,
		Force:      force,
		Archive:    s.buildArchiveOptions(nil, nil, nil, 300, false),
	})
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, workIdx)
			return
		}
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			writeJSON(w, http.StatusConflict, map[string]any{
				"detail": err.Error(),
				"error":  "target_exists",
			})
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if targetRoot == "" {
		if _, err := scanner.Scan(workIdx, s.cfg, scanner.ScanOptions{
			Ctx:  r.Context(),
			Only: []string{resolvedAgent},
		}); err != nil {
			jobErr = err.Error()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if ts, err := workIdx.LastScanTS(); err == nil && ts > 0 {
			v := ts
			lastMS = &v
		}
	}

	out := structToMap(res)
	ensureNonNilSliceField(out, "restored_paths")
	out["ok"] = true
	out["agent"] = resolvedAgent
	out["session_id"] = resolvedSID
	out["mount_id"] = mountID
	out["relpath"] = relpath
	out["force"] = force
	writeJSON(w, http.StatusOK, out)
}

// -- Batch Archive & Batch Delete ---------------------------------------------

func (s *Server) handleBatchArchivePlan(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeRequiredJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	refs, err := parseBatchSessionRefs(body)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incAG, err := parseOptBoolField(body, "include_antigravity_db")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incOC, err := parseOptBoolField(body, "include_opencode_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incKimi, err := parseOptBoolField(body, "include_kimi_server_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	activeGrace, err := parseActiveGraceField(body, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	opts := s.buildArchiveOptions(incAG, incOC, incKimi, activeGrace, false)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	liveByAgent := make(map[string][]string)
	alreadyArchived := make([]map[string]any, 0)
	notFound := make([]map[string]any, 0)
	seenResolved := make(map[[2]string]bool)

	for _, ref := range refs {
		row, err := reqIdx.ResolveSession(ref.Agent, ref.SessionID)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if row == nil {
			notFound = append(notFound, map[string]any{"agent": ref.Agent, "session_id": ref.SessionID})
			continue
		}
		key := [2]string{row.Agent, row.SessionID}
		if seenResolved[key] {
			continue
		}
		seenResolved[key] = true
		if row.Storage == "archive" {
			alreadyArchived = append(alreadyArchived, map[string]any{
				"agent":      row.Agent,
				"session_id": row.SessionID,
				"title":      row.Title,
			})
		} else {
			liveByAgent[row.Agent] = append(liveByAgent[row.Agent], row.SessionID)
		}
	}

	sortedAgents := make([]string, 0, len(liveByAgent))
	for ag := range liveByAgent {
		sortedAgents = append(sortedAgents, ag)
	}
	sort.Strings(sortedAgents)

	eligibleItems := make([]map[string]any, 0)
	skippedActive := make([]map[string]any, 0)
	seenRoots := make(map[[2]string]bool)
	var totalEst, skippedBytes int64
	sessionCount := 0
	agentSet := make(map[string]bool)
	incCaches := false

	for _, ag := range sortedAgents {
		p, err := collectors.PlanArchive(reqIdx, s.cfg, collectors.PlanArchiveOptions{
			Agents:        []string{ag},
			SessionIDs:    liveByAgent[ag],
			IncludeCaches: &incCaches,
			Archive:       opts,
		})
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		for _, it := range p.Items {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			tc := len(it.SessionIDs)
			if tc == 0 {
				tc = 1
			}
			eligibleItems = append(eligibleItems, enrichArchivePlanItem(it, ""))
			totalEst += it.EstimatedBytes
			sessionCount += tc
			agentSet[it.Agent] = true
		}
		for _, it := range p.SkippedActive {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			skippedActive = append(skippedActive, enrichArchivePlanItem(it, ""))
			skippedBytes += it.EstimatedBytes
		}
	}

	agentsPresent := make([]string, 0, len(agentSet))
	for ag := range agentSet {
		agentsPresent = append(agentsPresent, ag)
	}
	sort.Strings(agentsPresent)

	writeJSON(w, http.StatusOK, map[string]any{
		"items":                 eligibleItems,
		"skipped_active":        skippedActive,
		"already_archived":      alreadyArchived,
		"not_found":             notFound,
		"tree_count":            len(eligibleItems),
		"session_count":         sessionCount,
		"total_estimated_bytes": totalEst,
		"skipped_bytes":         skippedBytes,
		"agents":                agentsPresent,
		"has_sqlite_agent":      hasSQLiteAgent(agentsPresent),
		"sqlite_note":           sqliteNoteFor(agentsPresent, "archive"),
		"archive_dir":           s.cfg.EffectiveArchiveDir(),
		"defaults":              s.archiveDefaultsMap(),
	})
}

func (s *Server) handleBatchArchive(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeRequiredJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	refs, err := parseBatchSessionRefs(body)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	purgeSource := parseBoolField(body, "purge_source", false)
	forceOnlineSQLite := parseBoolField(body, "force_online_sqlite", false)
	incAG, err := parseOptBoolField(body, "include_antigravity_db")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incOC, err := parseOptBoolField(body, "include_opencode_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	incKimi, err := parseOptBoolField(body, "include_kimi_server_events")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	activeGrace, err := parseActiveGraceField(body, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	opts := s.buildArchiveOptions(incAG, incOC, incKimi, activeGrace, forceOnlineSQLite)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	liveByAgent := make(map[string][]string)
	alreadyArchived := make([]map[string]any, 0)
	notFound := make([]map[string]any, 0)
	seenResolved := make(map[[2]string]bool)

	for _, ref := range refs {
		row, err := reqIdx.ResolveSession(ref.Agent, ref.SessionID)
		if err != nil {
			_ = reqIdx.Close()
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if row == nil {
			notFound = append(notFound, map[string]any{"agent": ref.Agent, "session_id": ref.SessionID})
			continue
		}
		key := [2]string{row.Agent, row.SessionID}
		if seenResolved[key] {
			continue
		}
		seenResolved[key] = true
		if row.Storage == "archive" {
			alreadyArchived = append(alreadyArchived, map[string]any{"agent": row.Agent, "session_id": row.SessionID})
		} else {
			liveByAgent[row.Agent] = append(liveByAgent[row.Agent], row.SessionID)
		}
	}
	_ = reqIdx.Close()

	if len(liveByAgent) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"batch_id":         "",
			"archived_count":   0,
			"purged_count":     0,
			"archived":         []any{},
			"skipped_active":   []any{},
			"already_archived": alreadyArchived,
			"not_found":        notFound,
			"purge_skipped":    []any{},
			"failed":           []any{},
			"source_bytes":     0,
			"bundle_bytes":     0,
			"saved_bytes":      0,
			"saved_pct":        0.0,
		})
		return
	}

	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}
	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	workIdx, err := s.openIndex()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer workIdx.Close()

	sortedAgents := make([]string, 0, len(liveByAgent))
	for ag := range liveByAgent {
		sortedAgents = append(sortedAgents, ag)
	}
	sort.Strings(sortedAgents)

	combinedItems := make([]collectors.ArchivePlanItem, 0)
	combinedSkipped := make([]collectors.ArchivePlanItem, 0)
	seenRoots := make(map[[2]string]bool)
	var totEst, totSkipped int64
	incCaches := false

	for _, ag := range sortedAgents {
		p, err := collectors.PlanArchive(workIdx, s.cfg, collectors.PlanArchiveOptions{
			Agents:        []string{ag},
			SessionIDs:    liveByAgent[ag],
			IncludeCaches: &incCaches,
			Archive:       opts,
		})
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		for _, it := range p.Items {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			combinedItems = append(combinedItems, it)
			totEst += it.EstimatedBytes
		}
		for _, it := range p.SkippedActive {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			combinedSkipped = append(combinedSkipped, it)
			totSkipped += it.EstimatedBytes
		}
	}

	combinedPlan := &collectors.ArchivePlanResult{
		Items:               combinedItems,
		SkippedActive:       combinedSkipped,
		CacheAdvisories:     []collectors.CacheAdvisory{},
		TotalEstimatedBytes: totEst,
		SkippedBytes:        totSkipped,
	}

	res, err := collectors.RunArchive(workIdx, s.cfg, collectors.RunArchiveOptions{
		Plan:        combinedPlan,
		ArchiveRoot: s.cfg.EffectiveArchiveDir(),
		PurgeSource: purgeSource,
		Archive:     opts,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	touchedSet := make(map[string]bool)
	for _, a := range res.Archived {
		if a.Agent != "" {
			touchedSet[a.Agent] = true
		}
	}
	touchedAgents := make([]string, 0, len(touchedSet))
	for ag := range touchedSet {
		touchedAgents = append(touchedAgents, ag)
	}
	sort.Strings(touchedAgents)

	didPurge := purgeSource && res.PurgedCount > 0
	if len(touchedAgents) > 0 {
		if _, err := scanner.Scan(workIdx, s.cfg, scanner.ScanOptions{
			Ctx:         r.Context(),
			Only:        touchedAgents,
			Prune:       didPurge,
			ArchiveOnly: !didPurge,
		}); err != nil {
			jobErr = err.Error()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if ts, err := workIdx.LastScanTS(); err == nil && ts > 0 {
			v := ts
			lastMS = &v
		}
	}

	srcB := res.TotalSourceBytes
	bunB := res.TotalBundleBytes
	savedB := srcB - bunB
	if savedB < 0 {
		savedB = 0
	}
	savedPct := 0.0
	if srcB > 0 {
		savedPct = round1((float64(savedB) / float64(srcB)) * 100.0)
	}

	allSkipped := make([]collectors.ArchiveSkipItem, 0, len(combinedSkipped)+len(res.SkippedActive))
	for _, it := range combinedSkipped {
		allSkipped = append(allSkipped, collectors.ArchiveSkipItem{
			Agent:         it.Agent,
			RootSessionID: it.RootSessionID,
			Reason:        it.ActiveReason,
		})
	}
	allSkipped = append(allSkipped, res.SkippedActive...)

	archivedOut := res.Archived
	if archivedOut == nil {
		archivedOut = []collectors.ArchivedRecord{}
	}
	purgeSkipped := res.PurgeSkipped
	if purgeSkipped == nil {
		purgeSkipped = []collectors.PurgeSkipItem{}
	}
	failed := res.Failed
	if failed == nil {
		failed = []collectors.ArchiveFailureItem{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"batch_id":         res.BatchID,
		"archive_root":     res.ArchiveRoot,
		"archived_count":   res.ArchivedCount,
		"purged_count":     res.PurgedCount,
		"archived":         archivedOut,
		"skipped_active":   allSkipped,
		"already_archived": alreadyArchived,
		"not_found":        notFound,
		"purge_source":     purgeSource,
		"purge_skipped":    purgeSkipped,
		"failed":           failed,
		"source_bytes":     srcB,
		"bundle_bytes":     bunB,
		"saved_bytes":      savedB,
		"saved_pct":        savedPct,
	})
}

func (s *Server) handleBatchDeletePlan(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeRequiredJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	refs, err := parseBatchSessionRefs(body)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	scope := "all"
	if v, ok := body["scope"]; ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
		scope = strings.TrimSpace(fmt.Sprint(v))
	}
	activeGrace, err := parseActiveGraceField(body, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	opts := s.buildArchiveOptions(nil, nil, nil, activeGrace, false)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	byAgent := make(map[string][]string)
	notFound := make([]map[string]any, 0)
	seenResolved := make(map[[2]string]bool)

	for _, ref := range refs {
		row, err := reqIdx.ResolveSession(ref.Agent, ref.SessionID)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if row == nil {
			notFound = append(notFound, map[string]any{"agent": ref.Agent, "session_id": ref.SessionID})
			continue
		}
		key := [2]string{row.Agent, row.SessionID}
		if seenResolved[key] {
			continue
		}
		seenResolved[key] = true
		byAgent[row.Agent] = append(byAgent[row.Agent], row.SessionID)
	}

	sortedAgents := make([]string, 0, len(byAgent))
	for ag := range byAgent {
		sortedAgents = append(sortedAgents, ag)
	}
	sort.Strings(sortedAgents)

	itemsOut := make([]collectors.DeletePlanItem, 0)
	skippedOut := make([]collectors.DeletePlanItem, 0)
	offlineOut := make([]collectors.DeletePlanItem, 0)
	seenRoots := make(map[[2]string]bool)
	var totLive, totArch, skippedB int64
	effScope := "all"

	for _, ag := range sortedAgents {
		dp, err := collectors.PlanDelete(reqIdx, s.cfg, collectors.DeleteOptions{
			Agents:     []string{ag},
			SessionIDs: byAgent[ag],
			Scope:      scope,
			Archive:    opts,
		})
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		effScope = dp.Scope
		for _, it := range dp.Items {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			itemsOut = append(itemsOut, normalizeDeletePlanItem(it))
			if (effScope == "all" || effScope == "live") && it.HasLive {
				totLive += it.LiveBytes
			}
			if (effScope == "all" || effScope == "archive") && it.HasArchive {
				totArch += it.ArchiveBytes
			}
		}
		for _, it := range dp.SkippedActive {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			skippedOut = append(skippedOut, normalizeDeletePlanItem(it))
			if effScope == "live" {
				skippedB += it.LiveBytes
			} else {
				skippedB += it.TotalBytes
			}
		}
		for _, it := range dp.OfflineBlocked {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			offlineOut = append(offlineOut, normalizeDeletePlanItem(it))
		}
	}

	sessionCount := 0
	hasDual := false
	hasLive := false
	hasArchive := false
	liveAgentSet := make(map[string]bool)
	for _, it := range itemsOut {
		tc := it.TreeCount
		if tc <= 0 {
			tc = 1
		}
		sessionCount += tc
		if it.HasLive {
			hasLive = true
			liveAgentSet[it.Agent] = true
		}
		if it.HasArchive {
			hasArchive = true
		}
		if it.HasLive && it.HasArchive {
			hasDual = true
		}
	}
	agentsPresent := make([]string, 0, len(liveAgentSet))
	for ag := range liveAgentSet {
		agentsPresent = append(agentsPresent, ag)
	}
	sort.Strings(agentsPresent)

	writeJSON(w, http.StatusOK, map[string]any{
		"scope":               effScope,
		"items":               itemsOut,
		"skipped_active":      skippedOut,
		"offline_blocked":     offlineOut,
		"not_found":           notFound,
		"tree_count":          len(itemsOut),
		"session_count":       sessionCount,
		"total_live_bytes":    totLive,
		"total_archive_bytes": totArch,
		"total_bytes":         totLive + totArch,
		"skipped_bytes":       skippedB,
		"has_dual_resident":   hasDual,
		"has_live":            hasLive,
		"has_archive":         hasArchive,
		"has_sqlite_agent":    hasSQLiteAgent(agentsPresent),
		"sqlite_note":         sqliteNoteFor(agentsPresent, "delete"),
	})
}

func (s *Server) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeRequiredJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	refs, err := parseBatchSessionRefs(body)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	scope := "all"
	if v, ok := body["scope"]; ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
		scope = strings.TrimSpace(fmt.Sprint(v))
	}
	forceOnlineSQLite := parseBoolField(body, "force_online_sqlite", false)
	compactIndex := parseBoolField(body, "compact_index", false)
	activeGrace, err := parseActiveGraceField(body, 300)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	opts := s.buildArchiveOptions(nil, nil, nil, activeGrace, forceOnlineSQLite)

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byAgent := make(map[string][]string)
	notFound := make([]map[string]any, 0)
	seenResolved := make(map[[2]string]bool)

	for _, ref := range refs {
		row, err := reqIdx.ResolveSession(ref.Agent, ref.SessionID)
		if err != nil {
			_ = reqIdx.Close()
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if row == nil {
			notFound = append(notFound, map[string]any{"agent": ref.Agent, "session_id": ref.SessionID})
			continue
		}
		key := [2]string{row.Agent, row.SessionID}
		if seenResolved[key] {
			continue
		}
		seenResolved[key] = true
		byAgent[row.Agent] = append(byAgent[row.Agent], row.SessionID)
	}
	_ = reqIdx.Close()

	if len(byAgent) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                      true,
			"scope":                   scope,
			"deleted_count":           0,
			"live_deleted_count":      0,
			"archive_deleted_count":   0,
			"stale_pruned_count":      0,
			"deleted":                 []any{},
			"reclaimed_live_bytes":    0,
			"reclaimed_archive_bytes": 0,
			"reclaimed_bytes":         0,
			"skipped_active":          []any{},
			"offline_blocked":         []any{},
			"not_found":               notFound,
			"errors":                  []any{},
			"compacted_index":         false,
		})
		return
	}

	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}
	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	workIdx, err := s.openIndex()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer workIdx.Close()

	sortedAgents := make([]string, 0, len(byAgent))
	for ag := range byAgent {
		sortedAgents = append(sortedAgents, ag)
	}
	sort.Strings(sortedAgents)

	combinedItems := make([]collectors.DeletePlanItem, 0)
	combinedSkipped := make([]collectors.DeletePlanItem, 0)
	combinedOffline := make([]collectors.DeletePlanItem, 0)
	seenRoots := make(map[[2]string]bool)
	effScope := "all"

	for _, ag := range sortedAgents {
		dp, err := collectors.PlanDelete(workIdx, s.cfg, collectors.DeleteOptions{
			Agents:     []string{ag},
			SessionIDs: byAgent[ag],
			Scope:      scope,
			Archive:    opts,
		})
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		effScope = dp.Scope
		for _, it := range dp.Items {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			combinedItems = append(combinedItems, it)
		}
		for _, it := range dp.SkippedActive {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			combinedSkipped = append(combinedSkipped, it)
		}
		for _, it := range dp.OfflineBlocked {
			rk := [2]string{it.Agent, it.RootSessionID}
			if seenRoots[rk] {
				continue
			}
			seenRoots[rk] = true
			combinedOffline = append(combinedOffline, it)
		}
	}

	var totLive, totArch, totAll, totSkip int64
	for _, it := range combinedItems {
		if it.HasLive {
			totLive += it.LiveBytes
		}
		if it.HasArchive {
			totArch += it.ArchiveBytes
		}
		totAll += it.TotalBytes
	}
	for _, it := range combinedSkipped {
		totSkip += it.TotalBytes
	}

	mergedPlan := &collectors.DeletePlanResult{
		Scope:             effScope,
		Items:             combinedItems,
		SkippedActive:     combinedSkipped,
		OfflineBlocked:    combinedOffline,
		TotalLiveBytes:    totLive,
		TotalArchiveBytes: totArch,
		TotalBytes:        totAll,
		SkippedBytes:      totSkip,
	}

	res, err := collectors.DeleteSessions(workIdx, s.cfg, collectors.DeleteOptions{
		Plan:    mergedPlan,
		Scope:   effScope,
		Archive: opts,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	compacted := false
	if compactIndex && res.DeletedCount > 0 {
		if _, err := scanner.Scan(workIdx, s.cfg, scanner.ScanOptions{Ctx: r.Context(), Full: true}); err != nil {
			jobErr = err.Error()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		compacted = true
	}
	if ts, err := workIdx.LastScanTS(); err == nil && ts > 0 {
		v := ts
		lastMS = &v
	}

	out := structToMap(res)
	ensureNonNilSliceField(out, "deleted")
	ensureNonNilSliceField(out, "skipped_active")
	ensureNonNilSliceField(out, "offline_blocked")
	ensureNonNilSliceField(out, "errors")
	ensureNonNilMapField(out, "live_details")
	out["ok"] = true
	out["not_found"] = notFound
	out["compacted_index"] = compacted
	writeJSON(w, http.StatusOK, out)
}

// -- Maintenance Endpoints ----------------------------------------------------

func (s *Server) handleMaintenanceCaches(w http.ResponseWriter, r *http.Request) {
	agents := splitCSV(r.URL.Query().Get("agent"))
	advisories, err := collectors.ScanCaches(s.cfg, agents...)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	items := make([]map[string]any, 0, len(advisories))
	var totalBytes, safeBytes int64
	archiverCache := make(map[string]collectors.AgentArchiver)

	for _, adv := range advisories {
		arch, ok := archiverCache[adv.Agent]
		if !ok {
			a, err := collectors.GetArchiver(s.cfg, adv.Agent)
			if err != nil {
				writeError(w, http.StatusUnprocessableEntity, err.Error())
				return
			}
			arch = a
			archiverCache[adv.Agent] = arch
		}
		unsafeReason := arch.CheckCacheSafe(adv)
		safeNow := unsafeReason == ""
		totalBytes += adv.Bytes
		if safeNow {
			safeBytes += adv.Bytes
		}
		m := structToMap(adv)
		m["safe_now"] = safeNow
		m["unsafe_reason"] = unsafeReason
		items = append(items, m)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"count":       len(items),
		"total_bytes": totalBytes,
		"safe_bytes":  safeBytes,
	})
}

func (s *Server) handleMaintenanceCleanCaches(w http.ResponseWriter, r *http.Request) {
	payload, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	var ids []string
	if rawIDs, ok := payload["ids"]; ok && rawIDs != nil {
		list, ok := rawIDs.([]any)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "ids must be a list of strings")
			return
		}
		for _, item := range list {
			ids = append(ids, fmt.Sprint(item))
		}
	}

	var agents []string
	if rawAgents, ok := payload["agents"]; ok && rawAgents != nil {
		list, ok := rawAgents.([]any)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "agents must be a list of strings")
			return
		}
		for _, item := range list {
			agents = append(agents, fmt.Sprint(item))
		}
	}

	dryRun := parseBoolField(payload, "dry_run", false)
	res, err := collectors.CleanCaches(s.cfg, collectors.CleanCachesOptions{
		Agents: agents,
		IDs:    ids,
		DryRun: collectors.BoolPtr(dryRun),
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	out := structToMap(res)
	ensureNonNilSliceField(out, "cleaned")
	ensureNonNilSliceField(out, "skipped")
	out["ok"] = true
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMaintenanceDedupPreview(w http.ResponseWriter, r *http.Request) {
	res, err := archive.DedupBundles(s.cfg.ResolvedArchiveMounts(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := structToMap(res)
	ensureNonNilSliceField(out, "exact_duplicates")
	ensureNonNilSliceField(out, "prefix_superseded")
	ensureNonNilSliceField(out, "diverged_groups")
	ensureNonNilSliceField(out, "removed_paths")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMaintenanceDedupApply(w http.ResponseWriter, r *http.Request) {
	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}
	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	res, err := archive.DedupBundles(s.cfg.ResolvedArchiveMounts(), true)
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := structToMap(res)
	ensureNonNilSliceField(out, "exact_duplicates")
	ensureNonNilSliceField(out, "prefix_superseded")
	ensureNonNilSliceField(out, "diverged_groups")
	ensureNonNilSliceField(out, "removed_paths")
	if res.RemovedCount > 0 {
		scanIdx, err := s.openIndex()
		if err != nil {
			jobErr = err.Error()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		scanStats, err := scanner.Scan(scanIdx, s.cfg, scanner.ScanOptions{
			Ctx:         r.Context(),
			Prune:       true,
			ArchiveOnly: true,
		})
		if err == nil {
			if ts, tsErr := scanIdx.LastScanTS(); tsErr == nil && ts > 0 {
				v := ts
				lastMS = &v
			}
			out["scan"] = scanStats.ToMap()
		}
		_ = scanIdx.Close()
		if err != nil {
			jobErr = err.Error()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	out["ok"] = true
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMaintenanceLedger(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseIntQuery(q, "limit", 100, intBound(1), intBound(500))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	wantEvents := make(map[string]bool)
	for _, ev := range splitCSV(q.Get("event")) {
		wantEvents[ev] = true
	}
	wantAgents := make(map[string]bool)
	for _, ag := range splitCSV(q.Get("agent")) {
		wantAgents[strings.ToLower(ag)] = true
	}

	allEvents := make([]map[string]any, 0)
	byEvent := make(map[string]int)

	for _, root := range s.cfg.AllArchiveRoots() {
		events, err := archive.ReadLedger(root)
		if err != nil {
			continue
		}
		for _, ev := range events {
			evType := "unknown"
			if raw, ok := ev["event"]; ok && raw != nil && fmt.Sprint(raw) != "" {
				evType = fmt.Sprint(raw)
			}
			byEvent[evType]++
			if len(wantEvents) > 0 && !wantEvents[evType] {
				continue
			}
			evAg := ""
			if raw, ok := ev["agent"]; ok && raw != nil {
				evAg = strings.ToLower(fmt.Sprint(raw))
			}
			if len(wantAgents) > 0 && !wantAgents[evAg] {
				continue
			}
			copied := make(map[string]any, len(ev)+1)
			for k, v := range ev {
				copied[k] = v
			}
			copied["mount_root"] = root
			allEvents = append(allEvents, copied)
		}
	}

	sort.Slice(allEvents, func(i, j int) bool {
		return ledgerEventTS(allEvents[i]) > ledgerEventTS(allEvents[j])
	})

	items := allEvents
	if len(items) > limit {
		items = items[:limit]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"total":    len(allEvents),
		"by_event": byEvent,
		"items":    items,
	})
}

func ledgerEventTS(ev map[string]any) int64 {
	raw, ok := ev["ts"]
	if !ok || raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	default:
		return 0
	}
}

func (s *Server) handleMaintenanceCompactIndex(w http.ResponseWriter, r *http.Request) {
	if !s.tryStartJob() {
		writeError(w, http.StatusConflict, "a scan or archive job is already running; retry shortly")
		return
	}
	var lastMS *int64
	var jobErr string
	defer func() {
		s.finishJob(lastMS, jobErr)
	}()

	sizeBefore := s.indexDiskBytes()
	scanIdx, err := s.openIndex()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("index compaction failed: %v", err))
		return
	}
	stats, err := scanner.Scan(scanIdx, s.cfg, scanner.ScanOptions{
		Ctx:  r.Context(),
		Full: true,
	})
	if err == nil {
		if ts, tsErr := scanIdx.LastScanTS(); tsErr == nil && ts > 0 {
			v := ts
			lastMS = &v
		}
	}
	_ = scanIdx.Close()
	if err != nil {
		jobErr = err.Error()
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("index compaction failed: %v", err))
		return
	}

	sizeAfter := s.indexDiskBytes()
	reclaimed := sizeBefore - sizeAfter
	if reclaimed < 0 {
		reclaimed = 0
	}

	out := stats.ToMap()
	out["ok"] = true
	out["size_before"] = sizeBefore
	out["size_after"] = sizeAfter
	out["reclaimed_bytes"] = reclaimed
	writeJSON(w, http.StatusOK, out)
}

// Keep unused index import satisfied cleanly.
var _ *index.SessionRow
