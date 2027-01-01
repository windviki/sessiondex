package api

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/search"
)

const maxJSONBodyBytes = 4 << 20 // 4 MiB

var safeInlineMimes = map[string]bool{
	"text/plain":           true,
	"text/markdown":        true,
	"application/json":     true,
	"application/x-ndjson": true,
	"application/yaml":     true,
	"application/toml":     true,
	"application/pdf":      true,
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	default:
		return false
	}
}

func tokenMatches(r *http.Request, expected string) bool {
	cand := ""
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		cand = auth[len("Bearer "):]
	}
	if cand == "" {
		cand = r.Header.Get("X-Sessiondex-Token")
	}
	if cand == "" {
		cand = r.URL.Query().Get("token")
	}
	if cand == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cand), []byte(expected)) == 1
}

func normalizeHostPort(hostport, scheme string) string {
	hp := strings.ToLower(strings.TrimSpace(hostport))
	if hp == "" {
		return ""
	}
	var host, port string
	if strings.HasPrefix(hp, "[") {
		end := strings.IndexByte(hp, ']')
		if end == -1 {
			return strings.Trim(hp, "[]")
		}
		host = hp[1:end]
		rest := hp[end+1:]
		if strings.HasPrefix(rest, ":") {
			port = rest[1:]
		}
	} else if strings.Count(hp, ":") == 1 {
		idx := strings.IndexByte(hp, ':')
		host = hp[:idx]
		port = hp[idx+1:]
	} else {
		return hp
	}
	if port == "" || (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return host
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

func validOrigin(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	hostOnly := strings.ToLower(u.Hostname())
	if hostOnly == "127.0.0.1" || hostOnly == "localhost" || hostOnly == "::1" {
		return true
	}
	originHP := normalizeHostPort(u.Host, u.Scheme)

	allowed := make(map[string]bool, 2)
	if r.Host != "" {
		allowed[normalizeHostPort(r.Host, u.Scheme)] = true
	}
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		first := strings.TrimSpace(strings.Split(fwd, ",")[0])
		if first != "" {
			allowed[normalizeHostPort(first, u.Scheme)] = true
		}
	}
	return allowed[originHP]
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		http.Error(w, `{"detail":"failed to encode json response"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail})
}

func writeOfflineError(w http.ResponseWriter, exc *model.ArchiveOfflineError, idx *index.Index) {
	mountID := exc.MountID
	rootPath := exc.RootPath
	label := exc.Label
	detail := exc.Error()
	if idx != nil && mountID != "" && (rootPath == "" || label == "" || label == mountID) {
		if row, err := idx.GetArchiveMount(mountID); err == nil && row != nil {
			if rootPath == "" && row.RootPath != "" {
				rootPath = row.RootPath
			}
			if (label == "" || label == mountID) && row.Label != "" {
				label = row.Label
			}
			if rootPath != "" && !strings.Contains(detail, rootPath) {
				desc := label
				if desc == "" {
					desc = mountID
				}
				if desc == "" {
					desc = "unknown"
				}
				target := ""
				if exc.Relpath != "" {
					target = fmt.Sprintf(" (%s)", exc.Relpath)
				}
				detail = fmt.Sprintf(
					"Archive mount '%s' at %s is offline or unavailable%s. Attach/mount the archive volume and retry.",
					desc, rootPath, target,
				)
			}
		}
	}
	effLabel := label
	if effLabel == "" {
		effLabel = mountID
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"detail":    detail,
		"error":     "archive_offline",
		"mount_id":  mountID,
		"label":     effLabel,
		"root_path": rootPath,
		"relpath":   exc.Relpath,
	})
}

func ensureNonNilSliceField(m map[string]any, key string) {
	if m == nil {
		return
	}
	if v, ok := m[key]; !ok || v == nil {
		m[key] = []any{}
	}
}

func ensureNonNilMapField(m map[string]any, key string) {
	if m == nil {
		return
	}
	if v, ok := m[key]; !ok || v == nil {
		m[key] = map[string]any{}
	}
}

func writeRelocatedError(w http.ResponseWriter, exc *model.ArchiveRelocatedError) {
	msg := exc.Message
	if msg == "" {
		msg = exc.Error()
	}
	relocated := map[string]any{
		"agent":      exc.Agent,
		"session_id": exc.SessionID,
		"dest_label": exc.DestLabel,
		"mount_id":   exc.MountID,
		"moved_at":   exc.MovedAt,
		"message":    msg,
	}
	writeJSON(w, http.StatusGone, map[string]any{
		"detail":    msg,
		"error":     "session_relocated",
		"relocated": relocated,
	})
}

func writeNotFoundOrRelocated(w http.ResponseWriter, cfg *config.Config, agent, sessionID string) {
	if stub := reader.CheckRelocatedSession(cfg, agent, sessionID); stub != nil {
		exc := stub.ToError()
		msg := exc.Error()
		relocated := structToMap(stub)
		relocated["message"] = msg
		if _, ok := relocated["mount_id"]; !ok && exc.MountID != "" {
			relocated["mount_id"] = exc.MountID
		}
		writeJSON(w, http.StatusGone, map[string]any{
			"detail":    msg,
			"error":     "session_relocated",
			"relocated": relocated,
		})
		return
	}
	writeError(w, http.StatusNotFound, "session not found")
}

func handleSessionLookupErr(w http.ResponseWriter, err error, idx *index.Index) bool {
	if err == nil {
		return false
	}
	var offErr *model.ArchiveOfflineError
	if errors.As(err, &offErr) {
		writeOfflineError(w, offErr, idx)
		return true
	}
	var relErr *model.ArchiveRelocatedError
	if errors.As(err, &relErr) {
		writeRelocatedError(w, relErr)
		return true
	}
	if errors.Is(err, index.ErrAmbiguousSession) {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return true
	}
	writeError(w, http.StatusUnprocessableEntity, err.Error())
	return true
}

// decodeOptionalJSONObject reads an optional JSON object body.
// Returns (empty map, 0, nil) when body is empty.
// Returns (nil, 400, err) on invalid JSON syntax or (nil, 422, err) when JSON is not an object.
func decodeOptionalJSONObject(r *http.Request) (map[string]any, int, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return map[string]any{}, 0, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("failed to read request body: %w", err)
	}
	if len(raw) > maxJSONBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, errors.New("request body too large")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, 0, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err)
	}
	if val == nil {
		return map[string]any{}, 0, nil
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, http.StatusUnprocessableEntity, errors.New("body must be a JSON object")
	}
	return obj, 0, nil
}

func decodeRequiredJSONObject(r *http.Request) (map[string]any, int, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, http.StatusUnprocessableEntity, errors.New("body must be a JSON object")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("failed to read request body: %w", err)
	}
	if len(raw) > maxJSONBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, errors.New("request body too large")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, http.StatusUnprocessableEntity, errors.New("body must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err)
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, http.StatusUnprocessableEntity, errors.New("body must be a JSON object")
	}
	return obj, 0, nil
}

// -- Query and JSON payload parameter helpers ---------------------------------

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseBoolString(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value: %q", raw)
	}
}

func parseBoolQuery(q url.Values, key string, def bool) (bool, error) {
	if !q.Has(key) {
		return def, nil
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return def, nil
	}
	return parseBoolString(raw)
}

func parseOptBoolQuery(q url.Values, key string) (*bool, error) {
	if !q.Has(key) {
		return nil, nil
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return nil, nil
	}
	v, err := parseBoolString(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return &v, nil
}

func parseIntQuery(q url.Values, key string, def int, minVal, maxVal *int) (int, error) {
	if !q.Has(key) {
		return def, nil
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if minVal != nil && v < *minVal {
		return 0, fmt.Errorf("%s must be >= %d", key, *minVal)
	}
	if maxVal != nil && v > *maxVal {
		return 0, fmt.Errorf("%s must be <= %d", key, *maxVal)
	}
	return v, nil
}

func parseOptIntQuery(q url.Values, key string, minVal, maxVal *int) (*int, error) {
	if !q.Has(key) {
		return nil, nil
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer", key)
	}
	if minVal != nil && v < *minVal {
		return nil, fmt.Errorf("%s must be >= %d", key, *minVal)
	}
	if maxVal != nil && v > *maxVal {
		return nil, fmt.Errorf("%s must be <= %d", key, *maxVal)
	}
	return &v, nil
}

func parseOptInt64Query(q url.Values, key string) (*int64, error) {
	if !q.Has(key) {
		return nil, nil
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer", key)
	}
	return &v, nil
}

func parseDateQuery(q url.Values, key string, end bool) (*int64, error) {
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return nil, nil
	}
	v, err := search.ParseDate(raw, end)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func intBound(v int) *int { return &v }

func parseOptBoolField(payload map[string]any, key string) (*bool, error) {
	val, ok := payload[key]
	if !ok || val == nil {
		return nil, nil
	}
	b, ok := val.(bool)
	if !ok {
		return nil, fmt.Errorf("%s must be a boolean", key)
	}
	return &b, nil
}

func parseBoolField(payload map[string]any, key string, def bool) bool {
	val, ok := payload[key]
	if !ok || val == nil {
		return def
	}
	switch v := val.(type) {
	case bool:
		return v
	case json.Number:
		n, err := v.Int64()
		return err == nil && n != 0
	case float64:
		return v != 0
	case string:
		b, err := parseBoolString(v)
		if err == nil {
			return b
		}
		return v != ""
	default:
		return def
	}
}

func parseActiveGraceField(payload map[string]any, def int) (int, error) {
	val, ok := payload["active_grace"]
	if !ok || val == nil {
		return def, nil
	}
	switch v := val.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			if n < 0 {
				return 0, nil
			}
			return int(n), nil
		}
		if f, err := v.Float64(); err == nil {
			if f < 0 {
				return 0, nil
			}
			return int(f), nil
		}
		return 0, errors.New("active_grace must be a non-negative integer")
	case float64:
		if v < 0 {
			return 0, nil
		}
		return int(v), nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, errors.New("active_grace must be a non-negative integer")
		}
		if n < 0 {
			return 0, nil
		}
		return n, nil
	default:
		return 0, errors.New("active_grace must be a non-negative integer")
	}
}

// -- Domain / Response helpers ------------------------------------------------

func archiveSessionMeta(idx *index.Index, row *index.SessionRow) map[string]any {
	storage := row.Storage
	if storage == "" {
		storage = "live"
	}
	if storage != "archive" {
		return map[string]any{
			"storage":        "live",
			"archived_at":    nil,
			"source_host":    "",
			"archive_mount":  "",
			"archive_online": nil,
		}
	}
	var online any = true
	if idx != nil && row.ArchiveMount != "" {
		if m, err := idx.GetArchiveMount(row.ArchiveMount); err == nil && m != nil {
			online = m.Online
		}
	}
	var archivedAt any
	if row.ArchivedAt > 0 {
		archivedAt = row.ArchivedAt
	}
	return map[string]any{
		"storage":        "archive",
		"archived_at":    archivedAt,
		"source_host":    row.SourceHost,
		"archive_mount":  row.ArchiveMount,
		"archive_online": online,
	}
}

func mergeArchiveMounts(cfg *config.Config, idx *index.Index) []map[string]any {
	dbMounts, err := idx.ListArchiveMounts()
	if err != nil {
		dbMounts = nil
	}
	dbByID := make(map[string]index.ArchiveMountRow, len(dbMounts))
	dbByPath := make(map[string]index.ArchiveMountRow, len(dbMounts))
	for _, m := range dbMounts {
		dbByID[m.MountID] = m
		if m.RootPath != "" {
			dbByPath[normMountPath(m.RootPath)] = m
		}
	}

	seenDBIDs := make(map[string]bool)
	merged := make([]map[string]any, 0, len(dbMounts)+4)

	for _, probed := range cfg.ResolvedArchiveMounts() {
		var dbRow *index.ArchiveMountRow
		if r, ok := dbByID[probed.MountID]; ok {
			rr := r
			dbRow = &rr
		} else if !probed.Online {
			if cand, ok := dbByPath[normMountPath(probed.RootPath)]; ok && !seenDBIDs[cand.MountID] {
				cc := cand
				dbRow = &cc
			}
		}

		effID := probed.MountID
		if dbRow != nil && !probed.Online {
			effID = dbRow.MountID
		}
		effLabel := probed.Label
		if !probed.Online && dbRow != nil && dbRow.Label != "" {
			effLabel = dbRow.Label
		}
		var lastSeen int64
		var sessions int
		if dbRow != nil {
			seenDBIDs[dbRow.MountID] = true
			lastSeen = dbRow.LastSeenTS
			sessions = dbRow.Sessions
		}

		merged = append(merged, map[string]any{
			"mount_id":     effID,
			"label":        effLabel,
			"root_path":    probed.RootPath,
			"removable":    probed.Removable,
			"primary":      probed.Primary,
			"online":       probed.Online,
			"last_seen_ts": lastSeen,
			"sessions":     sessions,
		})
	}

	for _, dbRow := range dbMounts {
		if seenDBIDs[dbRow.MountID] {
			continue
		}
		merged = append(merged, map[string]any{
			"mount_id":     dbRow.MountID,
			"label":        dbRow.Label,
			"root_path":    dbRow.RootPath,
			"removable":    dbRow.Removable,
			"primary":      false,
			"online":       false,
			"last_seen_ts": dbRow.LastSeenTS,
			"sessions":     dbRow.Sessions,
		})
	}

	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		boolRank := func(v any, trueFirst bool) int {
			bv, _ := v.(bool)
			if trueFirst {
				if bv {
					return 0
				}
				return 1
			}
			if bv {
				return 1
			}
			return 0
		}
		if r1, r2 := boolRank(a["primary"], true), boolRank(b["primary"], true); r1 != r2 {
			return r1 < r2
		}
		if r1, r2 := boolRank(a["online"], true), boolRank(b["online"], true); r1 != r2 {
			return r1 < r2
		}
		if r1, r2 := boolRank(a["removable"], false), boolRank(b["removable"], false); r1 != r2 {
			return r1 < r2
		}
		return fmt.Sprint(a["mount_id"]) < fmt.Sprint(b["mount_id"])
	})
	return merged
}

func artifactContentDisposition(artifactKey, mime string, forceDownload bool) string {
	fname := path.Base(strings.ReplaceAll(artifactKey, "\\", "/"))
	if fname == "" || fname == "." || fname == "/" {
		fname = "artifact"
	}
	var sb strings.Builder
	for i := 0; i < len(fname); i++ {
		c := fname[i]
		if c >= 0x20 && c <= 0x7e && c != '"' && c != '\\' && c != '/' && c != ';' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('_')
		}
	}
	safeName := strings.TrimSpace(sb.String())
	if safeName == "" {
		safeName = "artifact"
	}
	mimeBase := strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	allowInline := !forceDownload && ((strings.HasPrefix(mimeBase, "image/") && mimeBase != "image/svg+xml") || safeInlineMimes[mimeBase])
	disp := "attachment"
	if allowInline {
		disp = "inline"
	}
	return fmt.Sprintf(`%s; filename="%s"`, disp, safeName)
}

func formatExtension(format string) string {
	switch strings.ToLower(format) {
	case "markdown", "md", "outline":
		return ".md"
	case "json":
		return ".json"
	case "jsonl":
		return ".jsonl"
	case "html":
		return ".html"
	default:
		return ".txt"
	}
}

func sanitizeFilenamePart(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func sqliteNoteFor(agents []string, action string) string {
	hasSQLite := false
	for _, a := range agents {
		if a == "zcode" || a == "opencode" {
			hasSQLite = true
			break
		}
	}
	if !hasSQLite {
		return ""
	}
	if action == "delete" {
		return "SQLite-backed agent (zcode/opencode): permanently deleting rows requires the " +
			"agent process to be stopped for full disk reclamation (VACUUM INTO). If the " +
			"agent is running, opt in to online row delete (deferred compaction)."
	}
	return "SQLite-backed agent: purging live rows requires the agent process to be stopped " +
		"for full disk reclamation (VACUUM INTO). If the agent is running, you can archive " +
		"without purging or opt in to online row delete (deferred compaction)."
}

func hasSQLiteAgent(agents []string) bool {
	for _, a := range agents {
		if a == "zcode" || a == "opencode" {
			return true
		}
	}
	return false
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func structToMap(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func extractArtifactKey(r *http.Request) string {
	rawPath := r.URL.RawPath
	if rawPath == "" {
		rawPath = r.URL.EscapedPath()
	}
	const marker = "/api/sessions/"
	if pos := strings.Index(rawPath, marker); pos >= 0 {
		rest := rawPath[pos+len(marker):]
		segs := strings.SplitN(rest, "/", 4)
		if len(segs) == 4 && segs[2] == "artifacts" && segs[3] != "" {
			if decoded, err := url.PathUnescape(segs[3]); err == nil {
				return decoded
			}
		}
	}
	return r.PathValue("key")
}

func normalizeTargetRoot(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	return filepath.Clean(config.ExpandPath(s))
}
