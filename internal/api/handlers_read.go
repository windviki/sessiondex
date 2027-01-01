package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
	"github.com/windviki/sessiondex/internal/service"
	"github.com/windviki/sessiondex/internal/web"
)

func (s *Server) handleWebIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(web.IndexHTML)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	st, err := s.idx.Stats()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.mu.Lock()
	scanning := s.scanning
	lastErr := s.lastScanError
	autostart := s.live.autostart
	s.mu.Unlock()

	out := structToMap(st)
	ensureNonNilSliceField(out, "agents")
	ensureNonNilSliceField(out, "archive_mounts")
	out["version"] = model.Version
	out["scanning"] = scanning
	if lastErr != "" {
		out["last_scan_error"] = lastErr
	}
	out["web_enabled"] = s.cfg.WebEnabled
	out["auth_required"] = s.cfg.Token != ""
	out["autostart_enabled"] = autostart
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) configPayload() (map[string]any, error) {
	target := s.cfgFileTarget()
	info, err := config.InspectConfig(target, false)
	if err != nil {
		return nil, err
	}
	effCfg := s.cfg
	if fi, statErr := os.Stat(target); statErr == nil && !fi.IsDir() {
		if loaded, loadErr := config.Load(target); loadErr == nil {
			effCfg = loaded
		}
	}
	svcStatus := service.AutostartStatus(effCfg, service.Options{})
	lv := s.snapshotLive()

	out := structToMap(info)
	out["service_status"] = svcStatus
	out["runtime"] = map[string]any{
		"host":                 s.cfg.Host,
		"port":                 s.cfg.Port,
		"web_enabled":          s.cfg.WebEnabled,
		"scan_interval":        s.cfg.ScanInterval,
		"auth_required":        s.cfg.Token != "",
		"cache_miss_threshold": lv.cacheMissThreshold,
		"autostart":            lv.autostart,
	}
	return out, nil
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	payload, err := s.configPayload()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeRequiredJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	updates := make(map[string]any)
	var unsetKeys []string

	if rawKey, hasKey := body["key"]; hasKey {
		k, ok := rawKey.(string)
		if !ok || strings.TrimSpace(k) == "" {
			writeError(w, http.StatusUnprocessableEntity, "key must be a non-empty string")
			return
		}
		if parseBoolField(body, "unset", false) {
			unsetKeys = append(unsetKeys, k)
		} else if val, hasVal := body["value"]; hasVal {
			updates[k] = normalizeJSONValue(val)
		} else {
			writeError(w, http.StatusUnprocessableEntity, "provide 'value' or 'unset': true with 'key'")
			return
		}
	}

	if rawUpdates, ok := body["updates"]; ok && rawUpdates != nil {
		upMap, ok := rawUpdates.(map[string]any)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "'updates' must be a JSON object")
			return
		}
		for k, v := range upMap {
			updates[k] = normalizeJSONValue(v)
		}
	}

	if rawUnset, ok := body["unset"]; ok && rawUnset != nil {
		if list, isList := rawUnset.([]any); isList {
			for _, item := range list {
				k, ok := item.(string)
				if !ok || strings.TrimSpace(k) == "" {
					writeError(w, http.StatusUnprocessableEntity, "'unset' items must be non-empty strings")
					return
				}
				unsetKeys = append(unsetKeys, k)
			}
		}
	}

	if len(updates) == 0 && len(unsetKeys) == 0 {
		writeError(w, http.StatusUnprocessableEntity, "no config updates or unset keys provided")
		return
	}

	target := s.cfgFileTarget()
	res, err := config.UpdateConfigValues(updates, unsetKeys, target)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	freshCfg, err := config.Load(target)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	s.mu.Lock()
	s.live.cacheMissThreshold = freshCfg.CacheMissThreshold
	s.live.autostart = freshCfg.Autostart
	s.live.includeAntigravityDB = freshCfg.ArchiveIncludeAntigravityDB
	s.live.includeOpenCodeEvents = freshCfg.ArchiveIncludeOpenCodeEvents
	s.live.includeKimiServerEvent = freshCfg.ArchiveIncludeKimiServerEvents
	s.live.compressionLevel = freshCfg.ArchiveCompressionLevel
	s.live.frameTargetKB = freshCfg.ArchiveFrameTargetKB
	s.mu.Unlock()

	var syncRes any
	if res.AutostartTouched && s.canSyncService() {
		// Never pass Stop: true from the live HTTP handler so we don't kill ourselves mid-response.
		if sr, err := service.Sync(freshCfg, service.Options{Start: false, Stop: false}); err == nil {
			syncRes = sr
		}
	}

	payload, err := s.configPayload()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	updatedOut := res.Updated
	if updatedOut == nil {
		updatedOut = []string{}
	}
	unsetOut := res.Unset
	if unsetOut == nil {
		unsetOut = []string{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"config_path":       res.ConfigPath,
		"updated":           updatedOut,
		"unset":             unsetOut,
		"restart_required":  res.RestartRequired,
		"autostart_touched": res.AutostartTouched,
		"service_sync":      syncRes,
		"config":            payload,
	})
}

func normalizeJSONValue(v any) any {
	num, ok := v.(json.Number)
	if !ok {
		return v
	}
	if i, err := num.Int64(); err == nil {
		return int(i)
	}
	if f, err := num.Float64(); err == nil {
		return f
	}
	return num.String()
}

func (s *Server) handleServiceSync(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeOptionalJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	target := s.cfgFileTarget()
	if autostartVal, ok := body["autostart"]; ok {
		if _, err := config.UpdateConfigValues(
			map[string]any{"service.autostart": normalizeJSONValue(autostartVal)},
			nil,
			target,
		); err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}

	freshCfg := s.cfg
	if fi, err := os.Stat(target); err == nil && !fi.IsDir() {
		if loaded, err := config.Load(target); err == nil {
			freshCfg = loaded
		}
	}

	s.mu.Lock()
	s.live.autostart = freshCfg.Autostart
	s.mu.Unlock()

	var syncRes any
	if s.canSyncService() {
		sr, err := service.Sync(freshCfg, service.Options{Start: false, Stop: false})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		syncRes = sr
	} else {
		st := service.AutostartStatus(freshCfg, service.Options{})
		m := structToMap(st)
		m["action"] = "skipped"
		m["note"] = "service sync disabled in test environment"
		syncRes = m
	}

	cfgPayload, err := s.configPayload()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"service_sync": syncRes,
		"config":       cfgPayload,
	})
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	full, err := parseBoolQuery(q, "full", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	prune, err := parseBoolQuery(q, "prune", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	archiveOnly, err := parseBoolQuery(q, "archive_only", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	wait, err := parseBoolQuery(q, "wait", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	only := splitCSV(q.Get("agent"))

	scanOpts := scanner.ScanOptions{
		Full:        full,
		Prune:       prune,
		Only:        only,
		ArchiveOnly: archiveOnly,
	}

	if wait {
		if !s.tryStartJob() {
			writeError(w, http.StatusConflict, "a scan is already running")
			return
		}
		stats, err := s.runScanLocked(r.Context(), scanOpts)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, stats.ToMap())
		return
	}

	// Async scan (wait=false): mark scanning=true synchronously before spawning.
	var lastMS any
	if ts, err := s.idx.LastScanTS(); err == nil && ts > 0 {
		lastMS = ts
	}

	s.mu.Lock()
	if s.scanning || s.closed {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"started":         false,
			"already_running": true,
			"last_scan":       lastMS,
		})
		return
	}
	s.scanning = true
	s.lastScanError = ""
	s.bgWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.bgWG.Done()
		_, _ = s.runScanLocked(s.bgCtx, scanOpts)
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"started":         true,
		"already_running": false,
		"last_scan":       lastMS,
	})
}

func (s *Server) handleArchives(w http.ResponseWriter, r *http.Request) {
	st, err := s.idx.Stats()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	mounts := mergeArchiveMounts(s.cfg, s.idx)
	writeJSON(w, http.StatusOK, map[string]any{
		"archive_dir":       s.cfg.EffectiveArchiveDir(),
		"mounts":            mounts,
		"archived_sessions": st.ArchivedSessions,
		"live_sessions":     st.LiveSessions,
		"config":            s.archiveDefaultsMap(),
	})
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	storage := r.URL.Query().Get("storage")
	res, err := search.ListAgents(s.idx, storage)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if res == nil {
		res = []index.AgentStats{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := search.ListTools(s.idx, q.Get("agent"), q.Get("storage"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if res == nil {
		res = []index.ToolCount{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tsFrom, err := parseDateQuery(q, "date_from", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsTo, err := parseDateQuery(q, "date_to", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	res, err := search.ListModels(s.idx, search.ListModelsOptions{
		Agents:  splitCSV(q.Get("agent")),
		Cwd:     q.Get("cwd"),
		TSFrom:  tsFrom,
		TSTo:    tsTo,
		Storage: q.Get("storage"),
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if res == nil {
		res = []index.ModelStat{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleWorkspaces(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	subagent, err := parseOptBoolQuery(q, "subagent")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsFrom, err := parseDateQuery(q, "date_from", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsTo, err := parseDateQuery(q, "date_to", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	limit, err := parseIntQuery(q, "limit", 200, intBound(1), intBound(1000))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	res, err := search.ListWorkspaces(s.idx, search.WorkspaceOptions{
		Agents:   splitCSV(q.Get("agent")),
		Subagent: subagent,
		TSFrom:   tsFrom,
		TSTo:     tsTo,
		Storage:  q.Get("storage"),
		Limit:    limit,
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if res == nil {
		res = []search.WorkspaceStat{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleInsights(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days, err := parseIntQuery(q, "days", 90, intBound(7), intBound(365))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	res, err := search.GetInsights(s.idx, search.InsightsOptions{
		Agents:  splitCSV(q.Get("agent")),
		Cwd:     q.Get("cwd"),
		Days:    days,
		Storage: q.Get("storage"),
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if res != nil {
		if res.Activity == nil {
			res.Activity = []search.ActivityDay{}
		}
		if res.Agents == nil {
			res.Agents = []index.AgentStats{}
		}
		if res.Models == nil {
			res.Models = []index.ModelStat{}
		}
		if res.Tools == nil {
			res.Tools = []index.ToolCount{}
		}
		if res.Workspaces == nil {
			res.Workspaces = []search.WorkspaceStat{}
		}
		if res.TopCacheMissSessions == nil {
			res.TopCacheMissSessions = []search.CacheMissSessionSummary{}
		}
		if res.Keywords == nil {
			res.Keywords = []search.KeywordCount{}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	role := strings.TrimSpace(q.Get("role"))
	if role != "" && role != "user" && role != "assistant" {
		writeError(w, http.StatusUnprocessableEntity, "role must be 'user' or 'assistant'")
		return
	}
	order := strings.TrimSpace(q.Get("order"))
	if order == "" {
		order = "bm25"
	}
	if order != "bm25" && order != "ts" {
		writeError(w, http.StatusUnprocessableEntity, "order must be 'bm25' or 'ts'")
		return
	}
	tsFrom, err := parseDateQuery(q, "date_from", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsTo, err := parseDateQuery(q, "date_to", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	subagent, err := parseOptBoolQuery(q, "subagent")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	limit, err := parseIntQuery(q, "limit", 50, intBound(1), intBound(500))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	offset, err := parseIntQuery(q, "offset", 0, intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	compact, err := parseBoolQuery(q, "compact", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	relaxed, err := parseBoolQuery(q, "relaxed", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	excludeInjected, err := parseBoolQuery(q, "exclude_injected", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	var roles []string
	if role != "" {
		roles = []string{role}
	}

	res, err := search.SearchMessages(s.idx, search.SearchOptions{
		Query:           q.Get("q"),
		Agents:          splitCSV(q.Get("agent")),
		Roles:           roles,
		TSFrom:          tsFrom,
		TSTo:            tsTo,
		Tools:           splitCSV(q.Get("tool")),
		Models:          splitCSV(q.Get("model")),
		Fields:          splitCSV(q.Get("fields")),
		Cwd:             q.Get("cwd"),
		SessionID:       q.Get("session"),
		Subagent:        subagent,
		Storage:         q.Get("storage"),
		Order:           order,
		Prefer:          splitCSV(q.Get("prefer")),
		Limit:           limit,
		Offset:          offset,
		Compact:         compact,
		Fallback:        relaxed,
		ExcludeInjected: excludeInjected,
		ContextText:     reader.ContextTextFunc(s.cfg),
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	role := strings.TrimSpace(q.Get("role"))
	if role != "" && role != "user" && role != "assistant" {
		writeError(w, http.StatusUnprocessableEntity, "role must be 'user' or 'assistant'")
		return
	}
	order := strings.TrimSpace(q.Get("order"))
	if order != "" && order != "bm25" && order != "ts" && order != "tokens" && order != "misses" && order != "cost" {
		writeError(w, http.StatusUnprocessableEntity, "order must be one of bm25, ts, tokens, misses, cost")
		return
	}
	tsFrom, err := parseDateQuery(q, "date_from", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsTo, err := parseDateQuery(q, "date_to", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	cwdExact, err := parseBoolQuery(q, "cwd_exact", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	subagent, err := parseOptBoolQuery(q, "subagent")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	limit, err := parseIntQuery(q, "limit", 50, intBound(1), intBound(500))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	offset, err := parseIntQuery(q, "offset", 0, intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	compact, err := parseBoolQuery(q, "compact", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	relaxed, err := parseBoolQuery(q, "relaxed", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	excludeInjected, err := parseBoolQuery(q, "exclude_injected", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	var roles []string
	if role != "" {
		roles = []string{role}
	}

	res, err := search.SearchSessions(s.idx, search.SearchOptions{
		Query:           q.Get("q"),
		Agents:          splitCSV(q.Get("agent")),
		Roles:           roles,
		TSFrom:          tsFrom,
		TSTo:            tsTo,
		Tools:           splitCSV(q.Get("tool")),
		Cwd:             q.Get("cwd"),
		CwdExact:        cwdExact,
		SessionID:       q.Get("session"),
		Subagent:        subagent,
		Models:          splitCSV(q.Get("model")),
		Fields:          splitCSV(q.Get("fields")),
		Storage:         q.Get("storage"),
		Order:           order,
		Prefer:          splitCSV(q.Get("prefer")),
		Limit:           limit,
		Offset:          offset,
		Compact:         compact,
		Fallback:        relaxed,
		ExcludeInjected: excludeInjected,
		ContextText:     reader.ContextTextFunc(s.cfg),
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSessionDetail(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	row, err := s.idx.ResolveSession(agent, sessionID)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	matches, err := search.SearchSessions(s.idx, search.SearchOptions{
		Agents:      []string{row.Agent},
		SessionID:   row.SessionID,
		Limit:       1,
		ContextText: reader.ContextTextFunc(s.cfg),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	lv := s.snapshotLive()
	stats, err := s.idx.SessionUsageBreakdown(row.ID, lv.cacheMissThreshold)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if stats != nil {
		if stats.Subagents == nil {
			stats.Subagents = []index.SubagentBreakdown{}
		}
		if stats.CacheMissEvents == nil {
			stats.CacheMissEvents = []index.CacheMissEvent{}
		}
	}

	detail := structToMap(row)
	delete(detail, "id")
	ensureNonNilSliceField(detail, "sources")
	for k, v := range archiveSessionMeta(s.idx, row) {
		detail[k] = v
	}
	var matched any
	if matches != nil && len(matches.Items) > 0 {
		matched = matches.Items[0]
	}
	detail["matched"] = matched
	detail["stats"] = stats
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleSessionStats(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")

	thresholdParam, err := parseOptIntQuery(r.URL.Query(), "threshold", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	row, err := s.idx.ResolveSession(agent, sessionID)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if row == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	lv := s.snapshotLive()
	threshold := lv.cacheMissThreshold
	if thresholdParam != nil {
		threshold = *thresholdParam
	}

	stats, err := s.idx.SessionUsageBreakdown(row.ID, threshold)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if stats != nil {
		if stats.Subagents == nil {
			stats.Subagents = []index.SubagentBreakdown{}
		}
		if stats.CacheMissEvents == nil {
			stats.CacheMissEvents = []index.CacheMissEvent{}
		}
	}

	models := make([]string, 0)
	for _, m := range strings.Split(row.Models, ",") {
		if v := strings.TrimSpace(m); v != "" {
			models = append(models, v)
		}
	}

	out := map[string]any{
		"agent":             row.Agent,
		"session_id":        row.SessionID,
		"title":             row.Title,
		"cwd":               row.Cwd,
		"subagent":          row.Subagent,
		"parent_session_id": row.ParentSessionID,
		"msg_count":         row.MsgCount,
		"models":            models,
	}
	for k, v := range archiveSessionMeta(s.idx, row) {
		out[k] = v
	}
	for k, v := range structToMap(stats) {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSessionOutline(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	q := r.URL.Query()

	stripReminders, err := parseBoolQuery(q, "strip_reminders", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	previewChars, err := parseIntQuery(q, "preview_chars", 160, intBound(20), intBound(500))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	includeUsage, err := parseBoolQuery(q, "include_usage", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	effCfg := s.liveConfig()
	thresh := effCfg.CacheMissThreshold
	res, err := reader.ExportSession(reqIdx, effCfg, agent, sessionID, exporter.Options{
		Format:             "outline",
		StripReminders:     stripReminders,
		PreviewChars:       previewChars,
		IncludeUsage:       &includeUsage,
		CacheMissThreshold: &thresh,
	})
	if err != nil {
		handleSessionLookupErr(w, err, reqIdx)
		return
	}
	if res == nil || res.Outline == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}
	if res.Outline.Subagents == nil {
		res.Outline.Subagents = []exporter.OutlineSubagent{}
	}
	if res.Outline.Turns == nil {
		res.Outline.Turns = []exporter.OutlineTurn{}
	}
	if res.Outline.Session.Models == nil {
		res.Outline.Session.Models = []string{}
	}
	if res.Outline.RoleCounts == nil {
		res.Outline.RoleCounts = map[string]int{}
	}
	if res.Outline.ToolCounts == nil {
		res.Outline.ToolCounts = map[string]int{}
	}
	writeJSON(w, http.StatusOK, res.Outline)
}

func (s *Server) handleSessionMessages(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	q := r.URL.Query()

	role := strings.TrimSpace(q.Get("role"))
	if role != "" && role != "user" && role != "assistant" {
		writeError(w, http.StatusUnprocessableEntity, "role must be 'user' or 'assistant'")
		return
	}
	subagent, err := parseOptBoolQuery(q, "subagent")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsFrom, err := parseDateQuery(q, "date_from", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsTo, err := parseDateQuery(q, "date_to", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	around, err := parseOptInt64Query(q, "around")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	contextN, err := parseIntQuery(q, "context", 3, intBound(0), intBound(100))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	startIdx, err := parseOptIntQuery(q, "start", nil, nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	endIdx, err := parseOptIntQuery(q, "end", nil, nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tailN, err := parseOptIntQuery(q, "tail", intBound(1), intBound(1000))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	limitVal, err := parseIntQuery(q, "limit", 50, intBound(1), intBound(1000))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	offset, err := parseIntQuery(q, "offset", 0, intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	maxText, err := parseOptIntQuery(q, "max_text_chars", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	maxThinking, err := parseOptIntQuery(q, "max_thinking_chars", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	maxToolOut, err := parseOptIntQuery(q, "max_tool_output_chars", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	stripReminders, err := parseBoolQuery(q, "strip_reminders", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	includeRaw, err := parseBoolQuery(q, "raw", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	grep := q.Get("grep")
	parts := strings.TrimSpace(q.Get("parts"))
	effCtx := 0
	if around != nil || grep != "" {
		effCtx = contextN
	}
	var effLimit *int
	if tailN == nil {
		lv := limitVal
		effLimit = &lv
	}

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	maxTextVal, maxThinkingVal, maxToolOutVal := 0, 0, 0
	if maxText != nil {
		maxTextVal = *maxText
	}
	if maxThinking != nil {
		maxThinkingVal = *maxThinking
	}
	if maxToolOut != nil {
		maxToolOutVal = *maxToolOut
	}

	if parts != "" {
		effParts := parts
		if includeRaw {
			effParts = effParts + ",+raw"
		}
		effCfg := s.liveConfig()
		thresh := effCfg.CacheMissThreshold
		incUsage := true
		res, err := reader.ExportSession(reqIdx, effCfg, agent, sessionID, exporter.Options{
			Format:             "json",
			Parts:              effParts,
			Role:               role,
			Subagent:           subagent,
			Tools:              splitCSV(q.Get("tool")),
			TSFrom:             tsFrom,
			TSTo:               tsTo,
			Grep:               grep,
			AroundMessageID:    around,
			Context:            effCtx,
			Start:              startIdx,
			End:                endIdx,
			Tail:               tailN,
			Offset:             offset,
			Limit:              effLimit,
			MaxText:            maxTextVal,
			MaxThinking:        maxThinkingVal,
			MaxToolOutput:      maxToolOutVal,
			StripReminders:     stripReminders,
			IncludeUsage:       &incUsage,
			CacheMissThreshold: &thresh,
		})
		if err != nil {
			handleSessionLookupErr(w, err, reqIdx)
			return
		}
		if res == nil || res.Data == nil {
			writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
			return
		}
		if res.Data.Parts == nil {
			res.Data.Parts = []string{}
		}
		if res.Data.Messages == nil {
			res.Data.Messages = []exporter.ProjectedMessage{}
		}
		if res.Data.Session.Models == nil {
			res.Data.Session.Models = []string{}
		}
		writeJSON(w, http.StatusOK, res.Data)
		return
	}

	res, err := reader.ReadSessionMessages(reqIdx, s.cfg, agent, sessionID, reader.ReadSessionOptions{
		Role:               role,
		Subagent:           subagent,
		Tools:              splitCSV(q.Get("tool")),
		TSFrom:             tsFrom,
		TSTo:               tsTo,
		Grep:               grep,
		AroundMessageID:    around,
		Context:            effCtx,
		Start:              startIdx,
		End:                endIdx,
		Tail:               tailN,
		Offset:             offset,
		Limit:              effLimit,
		IncludeRaw:         includeRaw,
		MaxTextChars:       maxTextVal,
		MaxThinkingChars:   maxThinkingVal,
		MaxToolOutputChars: maxToolOutVal,
		StripReminders:     stripReminders,
	})
	if err != nil {
		handleSessionLookupErr(w, err, reqIdx)
		return
	}
	if res == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}
	payload := res.ToMap()
	ensureNonNilSliceField(payload, "messages")
	if sessObj, ok := payload["session"].(map[string]any); ok {
		if st, _ := sessObj["storage"].(string); st != "archive" {
			sessObj["archived_at"] = nil
			sessObj["archive_online"] = nil
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleSessionExport(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	q := r.URL.Query()

	format := strings.TrimSpace(q.Get("format"))
	if format == "" {
		format = "markdown"
	}
	role := strings.TrimSpace(q.Get("role"))
	if role != "" && role != "user" && role != "assistant" {
		writeError(w, http.StatusUnprocessableEntity, "role must be 'user' or 'assistant'")
		return
	}
	subagent, err := parseOptBoolQuery(q, "subagent")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsFrom, err := parseDateQuery(q, "date_from", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tsTo, err := parseDateQuery(q, "date_to", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	around, err := parseOptInt64Query(q, "around")
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	contextOpt, err := parseOptIntQuery(q, "context", intBound(0), intBound(100))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	startIdx, err := parseOptIntQuery(q, "start", nil, nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	endIdx, err := parseOptIntQuery(q, "end", nil, nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	tailN, err := parseOptIntQuery(q, "tail", intBound(1), intBound(5000))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	limitOpt, err := parseOptIntQuery(q, "limit", intBound(1), intBound(5000))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	offset, err := parseIntQuery(q, "offset", 0, intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	maxText, err := parseOptIntQuery(q, "max_text_chars", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	maxThinking, err := parseOptIntQuery(q, "max_thinking_chars", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	maxToolOut, err := parseOptIntQuery(q, "max_tool_output_chars", intBound(0), nil)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	stripReminders, err := parseBoolQuery(q, "strip_reminders", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	keepEmpty, err := parseBoolQuery(q, "keep_empty", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	includeUsage, err := parseBoolQuery(q, "include_usage", true)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	download, err := parseBoolQuery(q, "download", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	effCtx := 0
	if contextOpt != nil {
		effCtx = *contextOpt
	} else if around != nil {
		effCtx = 3
	}
	var skipEmpty *bool
	if keepEmpty {
		f := false
		skipEmpty = &f
	}

	maxTextVal, maxThinkingVal, maxToolOutVal := 0, 0, 0
	if maxText != nil {
		maxTextVal = *maxText
	}
	if maxThinking != nil {
		maxThinkingVal = *maxThinking
	}
	if maxToolOut != nil {
		maxToolOutVal = *maxToolOut
	}

	reqIdx, err := s.openIndex()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer reqIdx.Close()

	effCfg := s.liveConfig()
	thresh := effCfg.CacheMissThreshold
	res, err := reader.ExportSession(reqIdx, effCfg, agent, sessionID, exporter.Options{
		Format:             format,
		Parts:              q.Get("parts"),
		Role:               role,
		Subagent:           subagent,
		Tools:              splitCSV(q.Get("tool")),
		TSFrom:             tsFrom,
		TSTo:               tsTo,
		Grep:               q.Get("grep"),
		AroundMessageID:    around,
		Context:            effCtx,
		Start:              startIdx,
		End:                endIdx,
		Tail:               tailN,
		Offset:             offset,
		Limit:              limitOpt,
		MaxText:            maxTextVal,
		MaxThinking:        maxThinkingVal,
		MaxToolOutput:      maxToolOutVal,
		StripReminders:     stripReminders,
		SkipEmpty:          skipEmpty,
		IncludeUsage:       &includeUsage,
		CacheMissThreshold: &thresh,
	})
	if err != nil {
		handleSessionLookupErr(w, err, reqIdx)
		return
	}
	if res == nil {
		writeNotFoundOrRelocated(w, s.cfg, agent, sessionID)
		return
	}

	w.Header().Set("Content-Type", res.MIMEType)
	w.Header().Set("X-Sessiondex-Agent", res.Agent)
	w.Header().Set("X-Sessiondex-Session", res.SessionID)
	w.Header().Set("X-Sessiondex-Total", strconv.Itoa(res.Total))
	w.Header().Set("X-Sessiondex-Returned", strconv.Itoa(res.Returned))
	if download {
		ext := formatExtension(string(res.Format))
		safeID := sanitizeFilenamePart(res.SessionID)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s%s"`, res.Agent, safeID, ext))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(res.Content))
}

func (s *Server) handleSessionArtifacts(w http.ResponseWriter, r *http.Request) {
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

	if row.Storage != "archive" {
		writeJSON(w, http.StatusOK, map[string]any{
			"agent":      row.Agent,
			"session_id": row.SessionID,
			"storage":    "live",
			"artifacts":  []any{},
		})
		return
	}

	meta := row.ToSessionMeta()
	prov := archive.NewArchiveProvider(s.cfg.ResolvedArchiveMounts())
	rawItems, err := prov.ListArtifacts(meta)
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

	artifacts := make([]map[string]any, 0, len(rawItems))
	for _, it := range rawItems {
		m := structToMap(it)
		mime := it.MimeType
		if mime == "" {
			mime = "application/octet-stream"
		}
		m["mime"] = mime
		artifacts = append(artifacts, m)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"agent":      row.Agent,
		"session_id": row.SessionID,
		"storage":    "archive",
		"artifacts":  artifacts,
	})
}

func (s *Server) handleSessionArtifactContent(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	sessionID := r.PathValue("session_id")
	wildcardKey := r.PathValue("key")

	download, err := parseBoolQuery(r.URL.Query(), "download", false)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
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
	if row.Storage != "archive" {
		writeError(w, http.StatusNotFound, "session is not archived")
		return
	}

	effKey := extractArtifactKey(r)
	if effKey == "" {
		effKey = wildcardKey
	}

	meta := row.ToSessionMeta()
	prov := archive.NewArchiveProvider(s.cfg.ResolvedArchiveMounts())
	const maxArtifactBytes = 20_000_000

	data, mime, err := prov.ReadArtifact(meta, effKey, maxArtifactBytes)
	if err != nil && effKey != wildcardKey && (os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) || strings.Contains(strings.ToLower(err.Error()), "not found")) {
		if d2, m2, err2 := prov.ReadArtifact(meta, wildcardKey, maxArtifactBytes); err2 == nil {
			data, mime, err = d2, m2, nil
			effKey = wildcardKey
		}
	}
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, reqIdx)
			return
		}
		lower := strings.ToLower(err.Error())
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) || strings.Contains(lower, "not found") {
			writeError(w, http.StatusNotFound, fmt.Sprintf("artifact not found: %v", err))
			return
		}
		if strings.Contains(lower, "exceeds") || strings.Contains(lower, "invalid") || strings.Contains(lower, "unsafe") || strings.Contains(lower, "traversal") {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if mime == "" {
		mime = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", artifactContentDisposition(effKey, mime, download))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleMessageRaw(w http.ResponseWriter, r *http.Request) {
	msgIDStr := r.PathValue("msg_id")
	msgID, err := strconv.ParseInt(msgIDStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "msg_id must be an integer")
		return
	}

	mrow, err := s.idx.GetMessage(msgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mrow == nil {
		writeError(w, http.StatusNotFound, "message not found")
		return
	}
	if mrow.Locator.Kind == "" && mrow.Locator.Path == "" && mrow.Locator.DB == "" && mrow.Locator.MountID == "" {
		writeError(w, http.StatusInternalServerError, "corrupt message locator")
		return
	}

	raw, err := reader.ReadRaw(s.cfg, mrow.Agent, mrow.Locator)
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, s.idx)
			return
		}
		writeError(w, http.StatusNotFound, fmt.Sprintf("cannot read original record: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, raw)
}

func (s *Server) handleMessageRead(w http.ResponseWriter, r *http.Request) {
	body, status, err := decodeRequiredJSONObject(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	agent, _ := body["agent"].(string)
	locRaw, ok := body["locator"].(map[string]any)
	if strings.TrimSpace(agent) == "" || !ok || locRaw == nil {
		writeError(w, http.StatusUnprocessableEntity, "body must include agent and locator")
		return
	}

	locBytes, err := json.Marshal(locRaw)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid locator object")
		return
	}
	var loc model.Locator
	if err := json.Unmarshal(locBytes, &loc); err != nil {
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("invalid locator: %v", err))
		return
	}

	raw, err := reader.ReadRaw(s.cfg, agent, loc)
	if err != nil {
		var offErr *model.ArchiveOfflineError
		if errors.As(err, &offErr) {
			writeOfflineError(w, offErr, s.idx)
			return
		}
		writeError(w, http.StatusNotFound, fmt.Sprintf("cannot read original record: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, raw)
}

// Keep unused context import check clean when future handlers use context.
var _ = context.Background
