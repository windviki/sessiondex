package archive

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

// Compile-time check that ArchiveProvider implements provider.Provider.
var _ provider.Provider = (*ArchiveProvider)(nil)

// ArchiveProvider is a read-only provider.Provider adapter over one or more
// configured `.sdx` (`sdx/1`) archive mounts. It reads only Layer 1 canonical
// frames (via format.go's O(1) section reader + 64 MiB LRU cache).
type ArchiveProvider struct {
	mounts     []model.ArchiveMount
	mountsByID map[string]model.ArchiveMount
	onlyAgents map[string]struct{}
	root       string
}

// NewArchiveProvider constructs an ArchiveProvider over mounts, optionally
// restricting Discover() to onlyAgents.
func NewArchiveProvider(mounts []model.ArchiveMount, onlyAgents ...string) *ArchiveProvider {
	cp := make([]model.ArchiveMount, len(mounts))
	copy(cp, mounts)
	byID := make(map[string]model.ArchiveMount, len(cp))
	for _, m := range cp {
		byID[m.MountID] = m
	}
	var only map[string]struct{}
	for _, a := range onlyAgents {
		if v := strings.ToLower(strings.TrimSpace(a)); v != "" {
			if only == nil {
				only = make(map[string]struct{})
			}
			only[v] = struct{}{}
		}
	}
	root := ""
	if len(cp) > 0 {
		root = cp[0].RootPath
	}
	return &ArchiveProvider{
		mounts:     cp,
		mountsByID: byID,
		onlyAgents: only,
		root:       root,
	}
}

func (p *ArchiveProvider) Name() string         { return "archive" }
func (p *ArchiveProvider) Kind() string         { return "sdx" }
func (p *ArchiveProvider) SupportsAppend() bool { return false }

// Mounts returns a copy of the provider's configured archive mounts.
func (p *ArchiveProvider) Mounts() []model.ArchiveMount {
	out := make([]model.ArchiveMount, len(p.mounts))
	copy(out, p.mounts)
	return out
}

// HasStorage reports whether at least one configured archive mount is online
// and backed by an existing directory.
func (p *ArchiveProvider) HasStorage() bool {
	for _, m := range p.mounts {
		if !m.Online || m.RootPath == "" {
			continue
		}
		if fi, err := os.Stat(m.RootPath); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

func (p *ArchiveProvider) resolveSource(src string) (mountID, relpath, bundlePath string, err error) {
	if strings.HasPrefix(src, SDXURIPrefix) {
		mid, rel, parseErr := ParseSDXURI(src)
		if parseErr != nil {
			return "", "", "", parseErr
		}
		bp, resErr := ResolveBundlePath(mid, rel, p.mountsByID)
		if resErr != nil {
			return "", "", "", resErr
		}
		return mid, rel, bp, nil
	}
	return "", filepath.Base(src), src, nil
}

func (p *ArchiveProvider) resolveSessionBundle(session model.SessionMeta) (mountID, relpath, bundlePath string, err error) {
	if session.ArchiveMount != "" && session.ArchiveRelpath != "" {
		normRel, normErr := SafeRelPath(session.ArchiveRelpath)
		if normErr != nil {
			return "", "", "", normErr
		}
		bp, resErr := ResolveBundlePath(session.ArchiveMount, normRel, p.mountsByID)
		if resErr != nil {
			return "", "", "", resErr
		}
		return session.ArchiveMount, normRel, bp, nil
	}

	cands := make([]string, 0, 1+len(session.Sources))
	if session.FilePath != "" {
		cands = append(cands, session.FilePath)
	}
	cands = append(cands, session.Sources...)
	for _, cand := range cands {
		if strings.HasPrefix(cand, SDXURIPrefix) {
			mid, rel, parseErr := ParseSDXURI(cand)
			if parseErr != nil {
				continue
			}
			bp, resErr := ResolveBundlePath(mid, rel, p.mountsByID)
			if resErr != nil {
				return "", "", "", resErr
			}
			return mid, rel, bp, nil
		}
	}

	if session.FilePath != "" {
		if fi, statErr := os.Stat(session.FilePath); statErr == nil && !fi.IsDir() {
			return "", filepath.Base(session.FilePath), session.FilePath, nil
		}
	}

	rel := session.ArchiveRelpath
	if rel == "" {
		rel = session.FilePath
	}
	return "", "", "", model.NewArchiveOfflineError(session.ArchiveMount, session.ArchiveMount, "", rel, "")
}

func (p *ArchiveProvider) resolveLocatorBundle(loc model.Locator) (string, error) {
	if loc.MountID != "" && loc.Relpath != "" {
		return ResolveBundlePath(loc.MountID, loc.Relpath, p.mountsByID)
	}
	if loc.Path != "" {
		if strings.HasPrefix(loc.Path, SDXURIPrefix) {
			mid, rel, err := ParseSDXURI(loc.Path)
			if err != nil {
				return "", err
			}
			return ResolveBundlePath(mid, rel, p.mountsByID)
		}
		return loc.Path, nil
	}
	return "", model.NewArchiveOfflineError(loc.MountID, loc.MountID, "", loc.Relpath, "")
}

// Discover walks all online archive mounts for `*.sdx` bundles, reading root
// `manifest.json` in O(1) without touching Layer 2 raw members.
func (p *ArchiveProvider) Discover() ([]model.SessionMeta, error) {
	var discovered []model.SessionMeta

	for _, mount := range p.mounts {
		if !mount.Online || mount.RootPath == "" {
			continue
		}
		sentinel := filepath.Join(mount.RootPath, SentinelFilename)
		if fi, err := os.Stat(sentinel); err != nil || fi.IsDir() {
			continue
		}

		var bundlePaths []string
		_ = filepath.WalkDir(mount.RootPath, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if path != mount.RootPath && (name == ".staging" || name == "transfers") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), ".sdx") {
				bundlePaths = append(bundlePaths, path)
			}
			return nil
		})
		sort.Strings(bundlePaths)

		for _, bundlePath := range bundlePaths {
			relOS, err := filepath.Rel(mount.RootPath, bundlePath)
			if err != nil {
				continue
			}
			relpath, err := SafeRelPath(filepath.ToSlash(relOS))
			if err != nil {
				continue
			}
			manifest, err := ReadManifest(bundlePath)
			if err != nil || manifest.Schema != SDXSchema {
				continue
			}
			agent := strings.ToLower(strings.TrimSpace(manifest.Agent))
			if agent == "" {
				continue
			}
			if len(p.onlyAgents) > 0 {
				if _, ok := p.onlyAgents[agent]; !ok {
					continue
				}
			}

			uri, err := MakeSDXURI(mount.MountID, relpath)
			if err != nil {
				continue
			}
			for _, s := range manifest.Sessions {
				if s.SessionID == "" {
					continue
				}
				discovered = append(discovered, model.SessionMeta{
					Agent:           agent,
					SessionID:       s.SessionID,
					Title:           s.Title,
					Cwd:             s.Cwd,
					FilePath:        uri,
					FirstTS:         s.FirstTS,
					LastTS:          s.LastTS,
					Subagent:        s.Subagent,
					ParentSessionID: s.ParentSessionID,
					Sources:         []string{uri},
					Storage:         "archive",
					ArchiveMount:    mount.MountID,
					ArchiveRelpath:  relpath,
					ArchivedAt:      manifest.ArchivedAt,
					SourceHost:      manifest.SourceHost,
					RootSessionID:   manifest.RootSessionID,
					ContentSHA256:   s.CanonicalSHA256,
				})
			}
		}
	}

	return discovered, nil
}

// SourceFingerprint returns (size, mtimeNS) for an sdx:// URI or direct bundle path.
func (p *ArchiveProvider) SourceFingerprint(src string) (int64, int64, error) {
	_, _, bundlePath, err := p.resolveSource(src)
	if err != nil {
		return 0, 0, err
	}
	st, err := os.Stat(bundlePath)
	if err != nil {
		return 0, 0, err
	}
	return st.Size(), st.ModTime().UnixNano(), nil
}

// ScanSource scans ALL sessions inside a `.sdx` bundle in a single pass.
func (p *ArchiveProvider) ScanSource(
	src string,
	session *model.SessionMeta,
	_ map[string]any,
	emit func(model.MessageRecord) error,
) (map[string]any, error) {
	mountID, relpath, bundlePath, err := p.resolveSource(src)
	if err != nil {
		return nil, err
	}
	manifest, err := ReadManifest(bundlePath)
	if err != nil {
		return nil, err
	}
	agent := strings.ToLower(strings.TrimSpace(manifest.Agent))
	if agent == "" && session != nil {
		agent = session.Agent
	}

	opts := &ReadMessagesOptions{
		Agent:   agent,
		MountID: mountID,
		Relpath: relpath,
	}
	for _, s := range manifest.Sessions {
		if err := IterCanonicalMessages(bundlePath, s.Idx, opts, func(rec model.MessageRecord, _ map[string]any) error {
			return emit(rec)
		}); err != nil {
			return nil, err
		}
	}

	return map[string]any{
		"schema":                SDXSchema,
		"archive_id":            manifest.ArchiveID,
		"sessions":              len(manifest.Sessions),
		"canonical_tree_sha256": manifest.CanonicalTreeSHA256,
	}, nil
}

// IterMessages reads every canonical message of session from its `.sdx` bundle.
// Returns *model.ArchiveOfflineError if the session's archive mount is offline.
func (p *ArchiveProvider) IterMessages(session model.SessionMeta, includeRaw bool) ([]provider.MessageWithRaw, error) {
	mountID, relpath, bundlePath, err := p.resolveSessionBundle(session)
	if err != nil {
		return nil, err
	}
	manifest, err := ReadManifest(bundlePath)
	if err != nil {
		return nil, err
	}
	targetIdx := -1
	for _, s := range manifest.Sessions {
		if s.SessionID == session.SessionID {
			targetIdx = s.Idx
			break
		}
	}
	if targetIdx < 0 {
		return nil, nil
	}
	agent := strings.ToLower(strings.TrimSpace(manifest.Agent))
	if agent == "" {
		agent = session.Agent
	}
	opts := &ReadMessagesOptions{
		Agent:   agent,
		MountID: mountID,
		Relpath: relpath,
	}

	var out []provider.MessageWithRaw
	if err := IterCanonicalMessages(bundlePath, targetIdx, opts, func(rec model.MessageRecord, raw map[string]any) error {
		item := provider.MessageWithRaw{Record: rec}
		if includeRaw {
			item.Raw = raw
		}
		out = append(out, item)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// ReadRaw performs an O(1) read of the canonical message dict addressed by loc.
// Returns *model.ArchiveOfflineError if the mount is offline.
func (p *ArchiveProvider) ReadRaw(loc model.Locator) (map[string]any, error) {
	bundlePath, err := p.resolveLocatorBundle(loc)
	if err != nil {
		return nil, err
	}
	obj, err := ReadCanonicalLine(bundlePath, loc.SessionIdx, loc.Frame, loc.LineInFrame)
	if err == nil {
		if loc.Seq > 0 {
			if gotSeq, ok := anyToInt64(obj["seq"]); ok && int(gotSeq) == loc.Seq {
				return obj, nil
			}
			// Frame/line coordinates were omitted (zero-valued) or stale; fall back to seq lookup.
			bySeq, seqErr := ReadCanonicalBySeq(bundlePath, loc.SessionIdx, loc.Seq)
			if seqErr == nil {
				return bySeq, nil
			}
			return nil, fmt.Errorf("read canonical record (session_idx=%d frame=%d line=%d seq=%d): %w",
				loc.SessionIdx, loc.Frame, loc.LineInFrame, loc.Seq, seqErr)
		}
		return obj, nil
	}
	// Fallback: look up frame by seq if line/frame index wasn't populated.
	if bySeq, seqErr := ReadCanonicalBySeq(bundlePath, loc.SessionIdx, loc.Seq); seqErr == nil {
		return bySeq, nil
	}
	return nil, fmt.Errorf("read canonical record (session_idx=%d frame=%d line=%d seq=%d): %w",
		loc.SessionIdx, loc.Frame, loc.LineInFrame, loc.Seq, err)
}

// ReadContextText performs an O(1) snippet text reconstruction from Layer 1.
// Degrades gracefully to "" if the mount is offline or the bundle is missing.
func (p *ArchiveProvider) ReadContextText(loc model.Locator, maxChars ...int) string {
	limit := 200_000
	if len(maxChars) > 0 && maxChars[0] > 0 {
		limit = maxChars[0]
	}
	bundlePath, err := p.resolveLocatorBundle(loc)
	if err != nil {
		return ""
	}
	text, err := ReadContextTextByLocator(bundlePath, loc, limit)
	if err != nil {
		return ""
	}
	return text
}

// ListArtifacts lists Layer 2 raw artifacts stored in session's `.sdx` bundle.
func (p *ArchiveProvider) ListArtifacts(session model.SessionMeta) ([]ArtifactInfo, error) {
	_, _, bundlePath, err := p.resolveSessionBundle(session)
	if err != nil {
		return nil, err
	}
	return ListArtifacts(bundlePath)
}

// ReadArtifact reads a single Layer 2 raw artifact from session's `.sdx` bundle.
func (p *ArchiveProvider) ReadArtifact(session model.SessionMeta, artifactKey string, maxBytes int64) ([]byte, string, error) {
	_, _, bundlePath, err := p.resolveSessionBundle(session)
	if err != nil {
		return nil, "", err
	}
	return ReadArtifact(bundlePath, artifactKey, maxBytes)
}
