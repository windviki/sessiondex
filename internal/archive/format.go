// Package archive implements the core `.sdx` (`sdx/1`) dual-layer lossless
// archive container format, mount registry/ledger, and bundle transfer/dedup
// primitives with bit-for-bit protocol interoperability with Python sessiondex.
package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/text/unicode/norm"

	"github.com/windviki/sessiondex/internal/model"
)

// Schema identifiers and URI constants.
const (
	SDXSchema    = "sdx/1"
	SDXRawSchema = "sdx-raw/1"
	SDXURIPrefix = "sdx://"

	defaultChunkSize          = 256 * 1024
	defaultFrameCacheMaxBytes = 64 * 1024 * 1024
	defaultFramesMetaMaxEntry = 512
	defaultArtifactMaxBytes   = 20_000_000
	defaultContextMaxChars    = 200_000
	defaultCompressionLevel   = 6
	defaultFrameTargetKB      = 1024
	zipUTF8Flag               = 0x800
	unixIFMTMask              = 0o170000
	unixIFLNK                 = 0o120000
)

// MediaExtensions lists file extensions treated as already-compressed media
// blobs and stored uncompressed in raw/media/ inside `.sdx` containers.
var MediaExtensions = map[string]struct{}{
	".png":   {},
	".jpg":   {},
	".jpeg":  {},
	".webp":  {},
	".gif":   {},
	".bmp":   {},
	".ico":   {},
	".mp4":   {},
	".webm":  {},
	".mov":   {},
	".mp3":   {},
	".wav":   {},
	".ogg":   {},
	".pdf":   {},
	".epub":  {},
	".zip":   {},
	".gz":    {},
	".zst":   {},
	".xz":    {},
	".7z":    {},
	".woff2": {},
}

var windowsReservedNames = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {},
	"COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {},
	"LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
}

var safeIDDisallowedRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

var extraMimeTypes = map[string]string{
	".md":       "text/markdown; charset=utf-8",
	".markdown": "text/markdown; charset=utf-8",
	".jsonl":    "application/x-ndjson; charset=utf-8",
	".ndjson":   "application/x-ndjson; charset=utf-8",
	".json":     "application/json; charset=utf-8",
	".yaml":     "application/yaml; charset=utf-8",
	".yml":      "application/yaml; charset=utf-8",
	".toml":     "application/toml; charset=utf-8",
	".log":      "text/plain; charset=utf-8",
	".txt":      "text/plain; charset=utf-8",
	".pbtxt":    "text/plain; charset=utf-8",
	".zst":      "application/zstd",
	".zstd":     "application/zstd",
	".webp":     "image/webp",
	".db":       "application/vnd.sqlite3",
	".sqlite":   "application/vnd.sqlite3",
	".sqlite3":  "application/vnd.sqlite3",
}

var fallbackMimeTypes = map[string]string{
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".bmp":   "image/bmp",
	".ico":   "image/vnd.microsoft.icon",
	".svg":   "image/svg+xml",
	".mp4":   "video/mp4",
	".webm":  "video/webm",
	".mov":   "video/quicktime",
	".mp3":   "audio/mpeg",
	".wav":   "audio/wav",
	".ogg":   "audio/ogg",
	".pdf":   "application/pdf",
	".epub":  "application/epub+zip",
	".zip":   "application/zip",
	".gz":    "application/gzip",
	".xz":    "application/x-xz",
	".7z":    "application/x-7z-compressed",
	".woff2": "font/woff2",
}

// ---------------------------------------------------------------------------
// Public Types
// ---------------------------------------------------------------------------

// RawEntry represents one verbatim file or symlink metadata record to embed in Layer 2.
type RawEntry struct {
	Relpath        string
	Data           []byte
	SrcPath        string
	Category       string // "transcript" | "sidecar" | "native_db" | "media"
	CodecUnwrapped string
	OriginalSHA256 string
	SymlinkTarget  *string
	MtimeNs        int64
	Extra          map[string]any
}

// CanonicalSessionInput provides one session (root or subagent) to pack into Layer 1.
type CanonicalSessionInput struct {
	Meta                model.SessionMeta
	Messages            []model.MessageRecord
	RawRefs             []map[string]any
	ExtraPerMsg         []map[string]any
	ForkedFromSessionID string
	SubagentKind        string
}

// WriteBundleOptions configures optional metadata and compression parameters for WriteBundle.
type WriteBundleOptions struct {
	SourceHost        string
	NativeArchived    bool
	OrphanSubagent    bool
	ExcludedRedundant []string
	IncludeNativeDB   bool
	Restorable        *bool
	RestoreSpec       map[string]any
	CompressionLevel  int
	FrameTargetKB     int
}

// BoolPtr is a convenience helper for optional *bool fields such as WriteBundleOptions.Restorable.
func BoolPtr(v bool) *bool { return &v }

// MemberDigest stores the SHA-256 hex digest and byte length of one ZIP member.
type MemberDigest struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// CanonicalUsage is the exact 7-field usage object stored in sdx/1 canonical
// records and manifest.json session entries.
type CanonicalUsage struct {
	CacheReadTokens  int      `json:"cache_read_tokens"`
	CacheWriteTokens int      `json:"cache_write_tokens"`
	CostUSD          *float64 `json:"cost_usd"`
	FreshInputTokens int      `json:"fresh_input_tokens"`
	InputTokens      int      `json:"input_tokens"`
	OutputTokens     int      `json:"output_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens"`
}

// ManifestSession describes one session entry in root manifest.json.
type ManifestSession struct {
	CanonicalMember     string         `json:"canonical_member"`
	CanonicalRawBytes   int64          `json:"canonical_raw_bytes"`
	CanonicalSHA256     string         `json:"canonical_sha256"`
	Cwd                 string         `json:"cwd"`
	FirstTS             int64          `json:"first_ts"`
	ForkedFromSessionID string         `json:"forked_from_session_id"`
	FramesMember        string         `json:"frames_member"`
	Idx                 int            `json:"idx"`
	LastTS              int64          `json:"last_ts"`
	Models              []string       `json:"models"`
	MsgCount            int            `json:"msg_count"`
	ParentSessionID     string         `json:"parent_session_id"`
	SessionID           string         `json:"session_id"`
	Subagent            bool           `json:"subagent"`
	SubagentKind        string         `json:"subagent_kind"`
	Title               string         `json:"title"`
	Usage               CanonicalUsage `json:"usage"`
}

// RawSummary summarizes Layer 2 raw artifacts inside root manifest.json.
type RawSummary struct {
	ExcludedRedundant    []string `json:"excluded_redundant"`
	FileCount            int      `json:"file_count"`
	IncludeNativeDB      bool     `json:"include_native_db"`
	ManifestMember       string   `json:"manifest_member"`
	RawUncompressedBytes int64    `json:"raw_uncompressed_bytes"`
	Restorable           bool     `json:"restorable"`
}

// BundleManifest is the root `manifest.json` (`sdx/1`) structure.
type BundleManifest struct {
	Agent               string                  `json:"agent"`
	ArchiveID           string                  `json:"archive_id"`
	ArchivedAt          int64                   `json:"archived_at"`
	ArchivedBy          string                  `json:"archived_by"`
	CanonicalTreeSHA256 string                  `json:"canonical_tree_sha256"`
	Members             map[string]MemberDigest `json:"members"`
	NativeArchived      bool                    `json:"native_archived"`
	OrphanSubagent      bool                    `json:"orphan_subagent"`
	RawSummary          RawSummary              `json:"raw_summary"`
	RootSessionID       string                  `json:"root_session_id"`
	Schema              string                  `json:"schema"`
	Sessions            []ManifestSession       `json:"sessions"`
	SourceHost          string                  `json:"source_host"`
	SourceOS            string                  `json:"source_os"`
}

// RawManifestEntry describes one raw file or symlink record inside `raw/manifest.json`.
type RawManifestEntry struct {
	Category       string         `json:"category"`
	CodecUnwrapped string         `json:"codec_unwrapped"`
	Extra          map[string]any `json:"extra"`
	MtimeNs        int64          `json:"mtime_ns"`
	OriginalSHA256 string         `json:"original_sha256"`
	Relpath        string         `json:"relpath"`
	SHA256         string         `json:"sha256"`
	Size           int64          `json:"size"`
	StoredMember   string         `json:"stored_member"`
	SymlinkTarget  *string        `json:"symlink_target"`
	TarPath        string         `json:"tar_path"`
}

// RawManifest is the `raw/manifest.json` (`sdx-raw/1`) structure.
type RawManifest struct {
	Agent         string             `json:"agent"`
	Entries       []RawManifestEntry `json:"entries"`
	RestoreSpec   map[string]any     `json:"restore_spec"`
	RootSessionID string             `json:"root_session_id"`
	Schema        string             `json:"schema"`
}

// FrameEntry represents one `[start_seq, count, byte_offset, comp_size]` tuple in `<idx>.frames.json`.
type FrameEntry struct {
	StartSeq   int
	Count      int
	ByteOffset int64
	CompSize   int64
}

// MarshalJSON encodes FrameEntry as a 4-element JSON array `[start_seq, count, byte_offset, comp_size]`.
func (f FrameEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal([4]int64{int64(f.StartSeq), int64(f.Count), f.ByteOffset, f.CompSize})
}

// UnmarshalJSON decodes a 4-element JSON array `[start_seq, count, byte_offset, comp_size]` into FrameEntry.
func (f *FrameEntry) UnmarshalJSON(data []byte) error {
	var arr []int64
	if err := json.Unmarshal(data, &arr); err != nil {
		return err
	}
	if len(arr) != 4 {
		return fmt.Errorf("frame entry must have 4 elements, got %d", len(arr))
	}
	f.StartSeq = int(arr[0])
	f.Count = int(arr[1])
	f.ByteOffset = arr[2]
	f.CompSize = arr[3]
	return nil
}

// BundleWriteResult is returned by WriteBundle after atomic publication.
type BundleWriteResult struct {
	Path                string
	Relpath             string
	ArchiveID           string
	BundleSHA256        string
	CanonicalTreeSHA256 string
	BundleBytes         int64
	Manifest            *BundleManifest
}

// VerifyResult is returned by VerifyBundle on success.
type VerifyResult struct {
	OK                  bool            `json:"ok"`
	Path                string          `json:"path"`
	BundleSHA256        string          `json:"bundle_sha256"`
	BundleBytes         int64           `json:"bundle_bytes"`
	Schema              string          `json:"schema"`
	ArchiveID           string          `json:"archive_id"`
	Agent               string          `json:"agent"`
	RootSessionID       string          `json:"root_session_id"`
	CanonicalTreeSHA256 string          `json:"canonical_tree_sha256"`
	SessionCount        int             `json:"session_count"`
	MemberCount         int             `json:"member_count"`
	Deep                bool            `json:"deep"`
	Manifest            *BundleManifest `json:"manifest"`
}

// CanonicalMessage pairs a deserialized MessageRecord with its raw canonical JSON map.
type CanonicalMessage struct {
	Record model.MessageRecord
	Raw    map[string]any
}

// ArtifactInfo describes one non-symlink artifact listed by ListArtifacts.
type ArtifactInfo struct {
	Key          string `json:"key"`
	Relpath      string `json:"relpath"`
	Category     string `json:"category"`
	StoredMember string `json:"stored_member"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	MimeType     string `json:"mime_type"`
}

// SkippedSymlink records a symlink metadata entry skipped during ExtractRawEntries.
type SkippedSymlink struct {
	Relpath       string `json:"relpath"`
	SymlinkTarget string `json:"symlink_target"`
	Category      string `json:"category"`
}

// ExtractResult is returned by ExtractRawEntries.
type ExtractResult struct {
	DestDir         string           `json:"dest_dir"`
	ExtractedFiles  []string         `json:"extracted_files"`
	ExtractedCount  int              `json:"extracted_count"`
	ExtractedBytes  int64            `json:"extracted_bytes"`
	SymlinksSkipped []SkippedSymlink `json:"symlinks_skipped"`
	RestoreSpec     map[string]any   `json:"restore_spec"`
	RawManifest     *RawManifest     `json:"raw_manifest"`
}

// ReadMessagesOptions configures optional locator metadata when streaming canonical messages.
type ReadMessagesOptions struct {
	Agent   string
	MountID string
	Relpath string
}

// ---------------------------------------------------------------------------
// Naming, Path Safety, MIME & Deterministic JSON Helpers
// ---------------------------------------------------------------------------

// IsWindowsReservedName reports whether a path segment's stem (before the first dot)
// matches a Windows reserved device name (CON, PRN, AUX, NUL, COM1-9, LPT1-9).
func IsWindowsReservedName(name string) bool {
	stem := name
	if idx := strings.IndexByte(stem, '.'); idx >= 0 {
		stem = stem[:idx]
	}
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	_, reserved := windowsReservedNames[stem]
	return reserved
}

// SanitizeID sanitizes an arbitrary identifier for safe cross-platform filenames.
// Guarantees ASCII-only [A-Za-z0-9._-], guards Windows reserved device names with
// an "s_" prefix, strips leading/trailing dots & underscores, bounds length to
// maxLen (defaulting to 48 when <= 0), and always returns a non-empty safe name.
func SanitizeID(rawID string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 48
	}
	effMax := maxLen
	if effMax < 4 {
		effMax = 4
	}
	rawStr := norm.NFC.String(rawID)
	cleaned := safeIDDisallowedRe.ReplaceAllString(rawStr, "_")
	cleaned = strings.Trim(cleaned, "._")
	if cleaned == "" {
		if rawStr != "" {
			sum := sha256.Sum256([]byte(rawStr))
			cleaned = "s_" + hex.EncodeToString(sum[:])[:8]
		} else {
			cleaned = "session"
		}
	}
	if len(cleaned) > effMax {
		cleaned = strings.TrimRight(cleaned[:effMax], ".")
		if cleaned == "" {
			cleaned = "session"[:min(len("session"), effMax)]
		}
	}
	if IsWindowsReservedName(cleaned) {
		cleaned = "s_" + cleaned
		if len(cleaned) > effMax {
			cleaned = strings.TrimRight(cleaned[:effMax], ".")
		}
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "session"[:min(len("session"), effMax)]
	}
	return cleaned
}

// SafeRelPath normalizes and strictly validates an archive-internal relative
// POSIX UTF-8 NFC path. It rejects empty paths, NUL bytes, absolute paths,
// Windows drive prefixes, parent traversals (".."), and Windows reserved device
// names in any path component.
func SafeRelPath(relpath string) (string, error) {
	if relpath == "" {
		return "", errors.New("archive relative path must be a non-empty string")
	}
	if strings.IndexByte(relpath, 0) >= 0 {
		return "", fmt.Errorf("NUL byte rejected in archive path: %q", relpath)
	}
	if strings.HasPrefix(relpath, "/") || strings.HasPrefix(relpath, `\`) {
		return "", fmt.Errorf("absolute path rejected in archive: %q", relpath)
	}
	if r, sz := utf8.DecodeRuneInString(relpath); unicode.IsLetter(r) && sz < len(relpath) && relpath[sz] == ':' {
		return "", fmt.Errorf("drive-qualified path rejected in archive: %q", relpath)
	}
	normalized := norm.NFC.String(strings.ReplaceAll(relpath, `\`, "/"))
	rawParts := strings.Split(normalized, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", fmt.Errorf("parent traversal ('..') rejected in archive path: %q", relpath)
		}
		if IsWindowsReservedName(seg) {
			return "", fmt.Errorf("Windows reserved name %q rejected in archive path: %q", seg, relpath)
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("archive path resolves to empty: %q", relpath)
	}
	return strings.Join(parts, "/"), nil
}

// BundleFilename computes the deterministic `.sdx` basename:
// `<YYYYMMDD>__<safe_root_id>__<hash8>.sdx`.
func BundleFilename(rootSessionID string, firstTS, archivedAt int64, canonicalTreeSHA256 string) string {
	tsMs := firstTS
	if tsMs <= 0 {
		tsMs = archivedAt
	}
	if tsMs <= 0 {
		tsMs = time.Now().UnixMilli()
	}
	dt := time.UnixMilli(tsMs).UTC()
	safeRoot := SanitizeID(rootSessionID, 48)
	h := strings.ToLower(canonicalTreeSHA256)
	if len(h) < 8 {
		h = (h + "00000000")[:8]
	} else {
		h = h[:8]
	}
	return fmt.Sprintf("%04d%02d%02d__%s__%s.sdx", dt.Year(), int(dt.Month()), dt.Day(), safeRoot, h)
}

// BundleRelpath computes the canonical relative bundle path within an archive root:
// `<agent>/<YYYY>/<MM>/<YYYYMMDD>__<safe_root_id>__<hash8>.sdx`.
func BundleRelpath(agent, rootSessionID string, firstTS, archivedAt int64, canonicalTreeSHA256 string) string {
	tsMs := firstTS
	if tsMs <= 0 {
		tsMs = archivedAt
	}
	if tsMs <= 0 {
		tsMs = time.Now().UnixMilli()
	}
	dt := time.UnixMilli(tsMs).UTC()
	agentClean := strings.ToLower(strings.TrimSpace(agent))
	if agentClean == "" {
		agentClean = "unknown"
	}
	safeAgent := SanitizeID(agentClean, 32)
	fname := BundleFilename(rootSessionID, tsMs, archivedAt, canonicalTreeSHA256)
	return fmt.Sprintf("%s/%04d/%02d/%s", safeAgent, dt.Year(), int(dt.Month()), fname)
}

// MakeSDXURI builds the logical mount-relative source URI `sdx://<mount_id>/<relpath>`.
func MakeSDXURI(mountID, relpath string) (string, error) {
	if mountID == "" || strings.Contains(mountID, "/") {
		return "", fmt.Errorf("invalid mount_id for sdx URI: %q", mountID)
	}
	normRel, err := SafeRelPath(relpath)
	if err != nil {
		return "", err
	}
	return SDXURIPrefix + mountID + "/" + normRel, nil
}

// ParseSDXURI parses `sdx://<mount_id>/<relpath>` into `(mountID, relpath)`.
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
	relpath, err := SafeRelPath(rest[slash+1:])
	if err != nil {
		return "", "", err
	}
	return mountID, relpath, nil
}

// MimeTypeForPath guesses the MIME type for a relative path, matching Python's
// `_guess_mime_type` overrides and media defaults.
func MimeTypeForPath(relpath string) string {
	ext := strings.ToLower(path.Ext(strings.ReplaceAll(relpath, `\`, "/")))
	if m, ok := extraMimeTypes[ext]; ok {
		return m
	}
	if m := mime.TypeByExtension(ext); m != "" {
		return m
	}
	if m, ok := fallbackMimeTypes[ext]; ok {
		return m
	}
	return "application/octet-stream"
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func uuidV7(tsMs int64) string {
	var b [16]byte
	ts := uint64(tsMs) & ((uint64(1) << 48) - 1)
	b[0] = byte(ts >> 40)
	b[1] = byte(ts >> 32)
	b[2] = byte(ts >> 24)
	b[3] = byte(ts >> 16)
	b[4] = byte(ts >> 8)
	b[5] = byte(ts)
	_, _ = rand.Read(b[6:])
	b[6] = (b[6] & 0x0F) | 0x70
	b[8] = (b[8] & 0x3F) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// marshalCanonicalJSON encodes v deterministically with sorted object keys at
// every nesting level and without HTML escaping, matching Python's
// `orjson.dumps(..., option=OPT_SORT_KEYS [| OPT_INDENT_2])`.
func marshalCanonicalJSON(v any, indent bool) ([]byte, error) {
	// Convert structs to generic map/slice graph with UseNumber so that ALL
	// object keys (including struct fields) are emitted in sorted key order.
	var generic any
	switch v.(type) {
	case map[string]any, []any:
		generic = v
	default:
		var tmp bytes.Buffer
		enc0 := json.NewEncoder(&tmp)
		enc0.SetEscapeHTML(false)
		if err := enc0.Encode(v); err != nil {
			return nil, err
		}
		dec := json.NewDecoder(&tmp)
		dec.UseNumber()
		if err := dec.Decode(&generic); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

func decodeJSONObjectUseNumber(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("JSON value is not an object")
	}
	return obj, nil
}

func sha256File(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyBuffer(h, f, make([]byte, defaultChunkSize))
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func sha256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type hashingWriter struct {
	w      io.Writer
	hasher hash.Hash
	n      int64
}

func newHashingWriter(w io.Writer) *hashingWriter {
	return &hashingWriter{
		w:      w,
		hasher: sha256.New(),
	}
}

func (hw *hashingWriter) Write(p []byte) (int, error) {
	n, err := hw.w.Write(p)
	if n > 0 {
		_, _ = hw.hasher.Write(p[:n])
		hw.n += int64(n)
	}
	return n, err
}

func (hw *hashingWriter) SumHex() string {
	return hex.EncodeToString(hw.hasher.Sum(nil))
}

// ---------------------------------------------------------------------------
// Zstd Helpers (shared stateless decoder for concurrent DecodeAll)
// ---------------------------------------------------------------------------

var (
	sharedZstdDecOnce sync.Once
	sharedZstdDec     *zstd.Decoder
	sharedZstdDecErr  error
)

func getSharedZstdDecoder() (*zstd.Decoder, error) {
	sharedZstdDecOnce.Do(func() {
		sharedZstdDec, sharedZstdDecErr = zstd.NewReader(nil)
	})
	return sharedZstdDec, sharedZstdDecErr
}

func decompressZstdBytes(data []byte) ([]byte, error) {
	dec, err := getSharedZstdDecoder()
	if err != nil {
		return nil, err
	}
	out, err := dec.DecodeAll(data, nil)
	if err == nil {
		return out, nil
	}
	// Fallback to streaming reader (handles frames without content size or multi-frame edge cases)
	sr, err2 := zstd.NewReader(bytes.NewReader(data))
	if err2 != nil {
		return nil, err
	}
	defer sr.Close()
	out2, err2 := io.ReadAll(sr)
	if err2 != nil {
		return nil, err2
	}
	return out2, nil
}

func newZstdFrameEncoder(level int) (*zstd.Encoder, error) {
	if level <= 0 {
		level = defaultCompressionLevel
	}
	return zstd.NewWriter(
		nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
		zstd.WithEncoderCRC(true),
		zstd.WithEncoderConcurrency(1),
	)
}

func newZstdStreamWriter(w io.Writer, level int) (*zstd.Encoder, error) {
	if level <= 0 {
		level = defaultCompressionLevel
	}
	return zstd.NewWriter(
		w,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
		zstd.WithEncoderCRC(true),
		zstd.WithEncoderConcurrency(1),
	)
}

// ---------------------------------------------------------------------------
// Thread-Safe 64 MiB Bounded LRU Frame Cache & Frames Index Cache
// ---------------------------------------------------------------------------

type frameCacheKey struct {
	path       string
	mtimeNs    int64
	sessionIdx int
	frame      int
}

type frameCacheItem struct {
	key     frameCacheKey
	lines   [][]byte
	rawSize int64
}

type framesMetaKey struct {
	path       string
	mtimeNs    int64
	sessionIdx int
}

type framesMetaItem struct {
	key    framesMetaKey
	frames []FrameEntry
}

type frameLRUCache struct {
	mu           sync.Mutex
	maxBytes     int64
	curBytes     int64
	frameList    *list.List
	frameMap     map[frameCacheKey]*list.Element
	metaList     *list.List
	metaMap      map[framesMetaKey]*list.Element
	metaMaxEntry int
}

func newFrameLRUCache(maxBytes int64, metaMax int) *frameLRUCache {
	return &frameLRUCache{
		maxBytes:     maxBytes,
		frameList:    list.New(),
		frameMap:     make(map[frameCacheKey]*list.Element),
		metaList:     list.New(),
		metaMap:      make(map[framesMetaKey]*list.Element),
		metaMaxEntry: metaMax,
	}
}

var globalFrameCache = newFrameLRUCache(defaultFrameCacheMaxBytes, defaultFramesMetaMaxEntry)

// ClearFrameCache empties the package-level canonical frame and frames-index LRU caches.
func ClearFrameCache() {
	globalFrameCache.clear()
}

// FrameCacheBytes returns the current byte footprint of the canonical frame LRU cache.
func FrameCacheBytes() int64 {
	globalFrameCache.mu.Lock()
	defer globalFrameCache.mu.Unlock()
	return globalFrameCache.curBytes
}

// SetFrameCacheMaxBytes configures the bounded byte capacity of the canonical
// frame LRU cache (evicting oldest entries if needed). Passing <= 0 restores
// the default 64 MiB limit.
func SetFrameCacheMaxBytes(maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = defaultFrameCacheMaxBytes
	}
	globalFrameCache.mu.Lock()
	defer globalFrameCache.mu.Unlock()
	globalFrameCache.maxBytes = maxBytes
	for globalFrameCache.curBytes > globalFrameCache.maxBytes && globalFrameCache.frameList.Len() > 0 {
		oldest := globalFrameCache.frameList.Back()
		if oldest == nil {
			break
		}
		item := oldest.Value.(*frameCacheItem)
		globalFrameCache.frameList.Remove(oldest)
		delete(globalFrameCache.frameMap, item.key)
		globalFrameCache.curBytes -= item.rawSize
	}
}

func (c *frameLRUCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frameList.Init()
	c.frameMap = make(map[frameCacheKey]*list.Element)
	c.curBytes = 0
	c.metaList.Init()
	c.metaMap = make(map[framesMetaKey]*list.Element)
}

func (c *frameLRUCache) getFrame(key frameCacheKey) ([][]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.frameMap[key]; ok {
		c.frameList.MoveToFront(elem)
		return elem.Value.(*frameCacheItem).lines, true
	}
	return nil, false
}

func (c *frameLRUCache) putFrame(key frameCacheKey, lines [][]byte, rawSize int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rawSize > c.maxBytes {
		return
	}
	if elem, ok := c.frameMap[key]; ok {
		old := elem.Value.(*frameCacheItem)
		c.curBytes -= old.rawSize
		c.frameList.Remove(elem)
		delete(c.frameMap, key)
	}
	for c.frameList.Len() > 0 && c.curBytes+rawSize > c.maxBytes {
		oldest := c.frameList.Back()
		if oldest == nil {
			break
		}
		item := oldest.Value.(*frameCacheItem)
		c.frameList.Remove(oldest)
		delete(c.frameMap, item.key)
		c.curBytes -= item.rawSize
	}
	elem := c.frameList.PushFront(&frameCacheItem{key: key, lines: lines, rawSize: rawSize})
	c.frameMap[key] = elem
	c.curBytes += rawSize
}

func (c *frameLRUCache) getMeta(key framesMetaKey) ([]FrameEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.metaMap[key]; ok {
		c.metaList.MoveToFront(elem)
		return elem.Value.(*framesMetaItem).frames, true
	}
	return nil, false
}

func (c *frameLRUCache) putMeta(key framesMetaKey, frames []FrameEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.metaMap[key]; ok {
		c.metaList.MoveToFront(elem)
		elem.Value.(*framesMetaItem).frames = frames
		return
	}
	elem := c.metaList.PushFront(&framesMetaItem{key: key, frames: frames})
	c.metaMap[key] = elem
	for c.metaList.Len() > c.metaMaxEntry {
		oldest := c.metaList.Back()
		if oldest == nil {
			break
		}
		item := oldest.Value.(*framesMetaItem)
		c.metaList.Remove(oldest)
		delete(c.metaMap, item.key)
	}
}

// ---------------------------------------------------------------------------
// Canonical Serialization / Deserialization
// ---------------------------------------------------------------------------

func serializeCanonicalMessage(seq int, rec model.MessageRecord, rawRef, extraIn map[string]any) ([]byte, error) {
	toolsOut := make([]map[string]any, 0, len(rec.Tools))
	for _, tc := range rec.Tools {
		tObj := map[string]any{
			"name":          tc.Name,
			"call_id":       tc.CallID,
			"input_summary": tc.InputSummary,
			"input":         tc.Input,
			"output":        tc.Output,
			"is_error":      tc.IsError,
		}
		if tc.ResultPreview != "" {
			tObj["result_preview"] = tc.ResultPreview
		}
		toolsOut = append(toolsOut, tObj)
	}

	var usageOut any
	if rec.Usage != nil && rec.Usage.HasData() {
		usageOut = map[string]any{
			"input_tokens":       rec.Usage.InputTokens,
			"fresh_input_tokens": rec.Usage.FreshInputTokens,
			"cache_read_tokens":  rec.Usage.CacheReadTokens,
			"cache_write_tokens": rec.Usage.CacheWriteTokens,
			"output_tokens":      rec.Usage.OutputTokens,
			"reasoning_tokens":   rec.Usage.ReasoningTokens,
			"cost_usd":           rec.Usage.CostUSD,
		}
	}

	extra := make(map[string]any, len(extraIn)+1)
	for k, v := range extraIn {
		extra[k] = v
	}
	if len(rec.ToolResults) > 0 {
		if _, exists := extra["tool_results"]; !exists {
			extra["tool_results"] = rec.ToolResults
		}
	}

	cwd := rec.Cwd
	if cwd != "" && !isASCII(cwd) {
		cwd = norm.NFC.String(cwd)
	}
	role := rec.Role
	if role == "" {
		role = "assistant"
	}

	var rawRefVal any
	if rawRef != nil {
		rawRefVal = rawRef
	}

	obj := map[string]any{
		"seq":         seq,
		"role":        role,
		"ts_ms":       rec.TSMs,
		"model":       rec.Model,
		"cwd":         cwd,
		"subagent":    rec.Subagent,
		"subagent_id": rec.SubagentID,
		"text":        rec.Text,
		"reasoning":   rec.Reasoning,
		"tools":       toolsOut,
		"usage":       usageOut,
		"raw_ref":     rawRefVal,
		"extra":       extra,
	}
	b, err := marshalCanonicalJSON(obj, false)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

func anyToInt64(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
		return 0, false
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case string:
		i, err := strconv.ParseInt(x, 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

func anyToFloat64Ptr(v any) *float64 {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return &f
		}
	case float64:
		f := x
		return &f
	case int:
		f := float64(x)
		return &f
	case int64:
		f := float64(x)
		return &f
	}
	return nil
}

func anyToBool(v any, def bool) bool {
	if v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

func deserializeCanonicalMessage(
	rawObj map[string]any,
	agent, sessionID, defaultCwd string,
	defaultSubagent bool,
	locator model.Locator,
) model.MessageRecord {
	tools := make([]model.ToolCall, 0)
	if rawTools, ok := rawObj["tools"].([]any); ok {
		for _, item := range rawTools {
			tMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			output := anyToString(tMap["output"])
			preview := anyToString(tMap["result_preview"])
			if preview == "" && output != "" {
				preview = model.Truncate(output, model.DefaultToolOutputPreviewCap)
			}
			tools = append(tools, model.ToolCall{
				Name:          anyToString(tMap["name"]),
				InputSummary:  anyToString(tMap["input_summary"]),
				ResultPreview: preview,
				Output:        output,
				Input:         tMap["input"],
				CallID:        anyToString(tMap["call_id"]),
				IsError:       anyToBool(tMap["is_error"], false),
			})
		}
	}

	var usage *model.UsageStats
	if uRaw, ok := rawObj["usage"].(map[string]any); ok {
		inTok, _ := anyToInt64(uRaw["input_tokens"])
		freshTok, _ := anyToInt64(uRaw["fresh_input_tokens"])
		cRead, _ := anyToInt64(uRaw["cache_read_tokens"])
		cWrite, _ := anyToInt64(uRaw["cache_write_tokens"])
		outTok, _ := anyToInt64(uRaw["output_tokens"])
		reasTok, _ := anyToInt64(uRaw["reasoning_tokens"])
		u := model.UsageStats{
			InputTokens:      int(inTok),
			FreshInputTokens: int(freshTok),
			CacheReadTokens:  int(cRead),
			CacheWriteTokens: int(cWrite),
			OutputTokens:     int(outTok),
			ReasoningTokens:  int(reasTok),
			CostUSD:          anyToFloat64Ptr(uRaw["cost_usd"]),
		}
		if u.HasData() {
			usage = &u
		}
	}

	var toolResults []map[string]any
	if extra, ok := rawObj["extra"].(map[string]any); ok {
		if rawTR, ok := extra["tool_results"].([]any); ok {
			toolResults = make([]map[string]any, 0, len(rawTR))
			for _, tr := range rawTR {
				if m, ok := tr.(map[string]any); ok {
					toolResults = append(toolResults, m)
				}
			}
		}
	}
	if toolResults == nil {
		toolResults = []map[string]any{}
	}

	role := anyToString(rawObj["role"])
	if role == "" {
		role = "assistant"
	}
	cwd := anyToString(rawObj["cwd"])
	if cwd == "" {
		cwd = defaultCwd
	}
	tsMs, _ := anyToInt64(rawObj["ts_ms"])

	return model.MessageRecord{
		Agent:       agent,
		SessionID:   sessionID,
		TSMs:        tsMs,
		Role:        role,
		Text:        anyToString(rawObj["text"]),
		Reasoning:   anyToString(rawObj["reasoning"]),
		Tools:       tools,
		ToolResults: toolResults,
		Locator:     locator,
		Subagent:    anyToBool(rawObj["subagent"], defaultSubagent),
		SubagentID:  anyToString(rawObj["subagent_id"]),
		Cwd:         cwd,
		Model:       anyToString(rawObj["model"]),
		Usage:       usage,
	}
}

func computeCanonicalTreeSHA256(sessions []ManifestSession) string {
	type pair struct {
		sid string
		sha string
	}
	pairs := make([]pair, len(sessions))
	for i, s := range sessions {
		pairs[i] = pair{sid: s.SessionID, sha: s.CanonicalSHA256}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].sid != pairs[j].sid {
			return pairs[i].sid < pairs[j].sid
		}
		return pairs[i].sha < pairs[j].sha
	})
	h := sha256.New()
	for _, p := range pairs {
		_, _ = h.Write([]byte(p.sid))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(p.sha))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---------------------------------------------------------------------------
// ZIP & Tar Writers
// ---------------------------------------------------------------------------

func makeZipHeader(arcname string, modTime time.Time) (*zip.FileHeader, error) {
	normName, err := SafeRelPath(arcname)
	if err != nil {
		return nil, err
	}
	t := modTime.UTC()
	if t.Year() < 1980 {
		t = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	} else if t.Year() > 2107 {
		t = time.Date(2107, 12, 31, 23, 59, 58, 0, time.UTC)
	}
	fh := &zip.FileHeader{
		Name:     normName,
		Method:   zip.Store,
		Modified: t,
		Flags:    zipUTF8Flag,
	}
	fh.SetMode(0o644)
	return fh, nil
}

func writeZipBytes(
	zw *zip.Writer,
	arcname string,
	data []byte,
	members map[string]MemberDigest,
	modTime time.Time,
) (string, int64, error) {
	fh, err := makeZipHeader(arcname, modTime)
	if err != nil {
		return "", 0, err
	}
	w, err := zw.CreateHeader(fh)
	if err != nil {
		return "", 0, err
	}
	if _, err := w.Write(data); err != nil {
		return "", 0, err
	}
	digest := sha256Bytes(data)
	size := int64(len(data))
	if members != nil {
		members[fh.Name] = MemberDigest{SHA256: digest, Bytes: size}
	}
	return digest, size, nil
}

type preparedRawItem struct {
	entry         RawEntry
	normRel       string
	data          []byte
	srcPath       string
	symlinkTarget *string
	mtimeNs       int64
}

func resolveRawEntry(entry RawEntry) (preparedRawItem, error) {
	normRel, err := SafeRelPath(entry.Relpath)
	if err != nil {
		return preparedRawItem{}, err
	}
	mtimeNs := entry.MtimeNs

	if entry.SymlinkTarget != nil {
		t := *entry.SymlinkTarget
		return preparedRawItem{
			entry:         entry,
			normRel:       normRel,
			symlinkTarget: &t,
			mtimeNs:       mtimeNs,
		}, nil
	}
	if entry.SrcPath != "" {
		fi, err := os.Lstat(entry.SrcPath)
		if err != nil {
			return preparedRawItem{}, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(entry.SrcPath)
			if err != nil {
				return preparedRawItem{}, err
			}
			if mtimeNs <= 0 {
				mtimeNs = fi.ModTime().UnixNano()
			}
			return preparedRawItem{
				entry:         entry,
				normRel:       normRel,
				symlinkTarget: &target,
				mtimeNs:       mtimeNs,
			}, nil
		}
		st, err := os.Stat(entry.SrcPath)
		if err != nil {
			return preparedRawItem{}, err
		}
		if mtimeNs <= 0 {
			mtimeNs = st.ModTime().UnixNano()
		}
		return preparedRawItem{
			entry:   entry,
			normRel: normRel,
			srcPath: entry.SrcPath,
			mtimeNs: mtimeNs,
		}, nil
	}
	if entry.Data != nil {
		return preparedRawItem{
			entry:   entry,
			normRel: normRel,
			data:    entry.Data,
			mtimeNs: mtimeNs,
		}, nil
	}
	return preparedRawItem{}, fmt.Errorf("RawEntry %q must specify Data, SrcPath, or SymlinkTarget", entry.Relpath)
}

type tarInputItem struct {
	normRel       string
	data          []byte
	srcPath       string
	mtimeNs       int64
	manifestEntry *RawManifestEntry
}

func writeTarZstMember(
	zw *zip.Writer,
	arcname string,
	items []tarInputItem,
	members map[string]MemberDigest,
	compressionLevel int,
	modTime time.Time,
) error {
	fh, err := makeZipHeader(arcname, modTime)
	if err != nil {
		return err
	}
	zipW, err := zw.CreateHeader(fh)
	if err != nil {
		return err
	}
	hw := newHashingWriter(zipW)
	zstW, err := newZstdStreamWriter(hw, compressionLevel)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zstW)
	buf := make([]byte, defaultChunkSize)

	for _, it := range items {
		var mtime time.Time
		if it.mtimeNs > 0 {
			mtime = time.Unix(it.mtimeNs/1_000_000_000, 0).UTC()
		} else {
			mtime = time.Unix(0, 0).UTC()
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     it.normRel,
			Mode:     0o644,
			Uid:      0,
			Gid:      0,
			Uname:    "",
			Gname:    "",
			ModTime:  mtime,
			Format:   tar.FormatPAX,
		}
		if it.data != nil {
			hdr.Size = int64(len(it.data))
			it.manifestEntry.Size = hdr.Size
			it.manifestEntry.SHA256 = sha256Bytes(it.data)
			if err := tw.WriteHeader(hdr); err != nil {
				_ = tw.Close()
				_ = zstW.Close()
				return err
			}
			if _, err := tw.Write(it.data); err != nil {
				_ = tw.Close()
				_ = zstW.Close()
				return err
			}
		} else {
			sha, size, err := sha256File(it.srcPath)
			if err != nil {
				_ = tw.Close()
				_ = zstW.Close()
				return err
			}
			hdr.Size = size
			it.manifestEntry.Size = size
			it.manifestEntry.SHA256 = sha
			if err := tw.WriteHeader(hdr); err != nil {
				_ = tw.Close()
				_ = zstW.Close()
				return err
			}
			f, err := os.Open(it.srcPath)
			if err != nil {
				_ = tw.Close()
				_ = zstW.Close()
				return err
			}
			_, copyErr := io.CopyBuffer(tw, f, buf)
			_ = f.Close()
			if copyErr != nil {
				_ = tw.Close()
				_ = zstW.Close()
				return copyErr
			}
		}
	}
	if err := tw.Close(); err != nil {
		_ = zstW.Close()
		return err
	}
	if err := zstW.Close(); err != nil {
		return err
	}
	members[fh.Name] = MemberDigest{SHA256: hw.SumHex(), Bytes: hw.n}
	return nil
}

// ---------------------------------------------------------------------------
// WriteBundle (Atomic Temp File + Fsync + Rename)
// ---------------------------------------------------------------------------

// WriteBundle atomically writes an immutable `.sdx` (`sdx/1`) dual-layer bundle
// into archiveRoot and returns the published bundle metadata.
func WriteBundle(
	archiveRoot string,
	agent string,
	sessions []CanonicalSessionInput,
	rawEntries []RawEntry,
	opts *WriteBundleOptions,
) (*BundleWriteResult, error) {
	if len(sessions) == 0 {
		return nil, errors.New("WriteBundle requires at least one CanonicalSessionInput")
	}

	var opt WriteBundleOptions
	if opts != nil {
		opt = *opts
	}
	restorable := true
	if opt.Restorable != nil {
		restorable = *opt.Restorable
	}
	compressionLevel := opt.CompressionLevel
	if compressionLevel <= 0 {
		compressionLevel = defaultCompressionLevel
	}
	frameTargetKB := opt.FrameTargetKB
	if frameTargetKB <= 0 {
		frameTargetKB = defaultFrameTargetKB
	}
	frameTargetBytes := frameTargetKB * 1024
	if frameTargetBytes < 1024 {
		frameTargetBytes = 1024
	}

	stagingDir := filepath.Join(archiveRoot, ".staging")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, err
	}

	archivedAt := time.Now().UnixMilli()
	modTime := time.UnixMilli(archivedAt).UTC()
	archiveID := uuidV7(archivedAt)
	effHost := opt.SourceHost
	if effHost == "" {
		effHost, _ = os.Hostname()
	}
	effAgent := strings.ToLower(strings.TrimSpace(agent))
	if effAgent == "" {
		effAgent = strings.ToLower(strings.TrimSpace(sessions[0].Meta.Agent))
	}
	rootSessionID := sessions[0].Meta.SessionID

	// Validate & deduplicate raw entries before touching disk.
	prepared := make([]preparedRawItem, 0, len(rawEntries))
	seenRel := make(map[string]int, len(rawEntries))
	for _, re := range rawEntries {
		item, err := resolveRawEntry(re)
		if err != nil {
			return nil, err
		}
		if prevIdx, exists := seenRel[item.normRel]; exists {
			prev := prepared[prevIdx]
			if prev.symlinkTarget != nil && item.symlinkTarget != nil && *prev.symlinkTarget == *item.symlinkTarget {
				continue
			}
			if prev.symlinkTarget == nil && item.symlinkTarget == nil {
				var prevSHA, curSHA string
				if prev.data != nil {
					prevSHA = sha256Bytes(prev.data)
				} else {
					prevSHA, _, err = sha256File(prev.srcPath)
					if err != nil {
						return nil, err
					}
				}
				if item.data != nil {
					curSHA = sha256Bytes(item.data)
				} else {
					curSHA, _, err = sha256File(item.srcPath)
					if err != nil {
						return nil, err
					}
				}
				if prevSHA == curSHA {
					continue
				}
			}
			return nil, fmt.Errorf("duplicate conflicting raw relpath: %q", item.normRel)
		}
		seenRel[item.normRel] = len(prepared)
		prepared = append(prepared, item)
	}

	tmpName := fmt.Sprintf("%s.tmp.%d.%s", SanitizeID(rootSessionID, 32), os.Getpid(), randHex(4))
	tmpPath := filepath.Join(stagingDir, tmpName)

	cleanupTmp := func() {
		_ = os.Remove(tmpPath)
	}

	frameEnc, err := newZstdFrameEncoder(compressionLevel)
	if err != nil {
		return nil, err
	}
	defer frameEnc.Close()

	outFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}

	zw := zip.NewWriter(outFile)
	members := make(map[string]MemberDigest)
	sessionEntries := make([]ManifestSession, 0, len(sessions))

	writeErr := func() error {
		// 1. Layer 1: Canonical framed JSONL.ZST + frames.json per session
		for idx, sIn := range sessions {
			meta := sIn.Meta
			msgs := sIn.Messages

			canonMember := fmt.Sprintf("canonical/s/%d.jsonl.zst", idx)
			framesMember := fmt.Sprintf("canonical/s/%d.frames.json", idx)
			framesIndex := make([]FrameEntry, 0)
			sessHasher := sha256.New()
			var canonRawBytes int64
			var usageAgg model.UsageStats
			modelsSet := make(map[string]struct{})
			minTS := meta.FirstTS
			maxTS := meta.LastTS

			fh, err := makeZipHeader(canonMember, modTime)
			if err != nil {
				return err
			}
			zipW, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			hw := newHashingWriter(zipW)

			var frameBuf bytes.Buffer
			frameStartSeq := 0
			frameCount := 0
			var curOffset int64

			flushFrame := func() error {
				comp := frameEnc.EncodeAll(frameBuf.Bytes(), nil)
				if _, err := hw.Write(comp); err != nil {
					return err
				}
				framesIndex = append(framesIndex, FrameEntry{
					StartSeq:   frameStartSeq,
					Count:      frameCount,
					ByteOffset: curOffset,
					CompSize:   int64(len(comp)),
				})
				curOffset += int64(len(comp))
				frameBuf.Reset()
				frameCount = 0
				return nil
			}

			for seq, rec := range msgs {
				var rawRef map[string]any
				if seq < len(sIn.RawRefs) {
					rawRef = sIn.RawRefs[seq]
				}
				var extraM map[string]any
				if seq < len(sIn.ExtraPerMsg) {
					extraM = sIn.ExtraPerMsg[seq]
				}
				lineBytes, err := serializeCanonicalMessage(seq, rec, rawRef, extraM)
				if err != nil {
					return err
				}
				_, _ = sessHasher.Write(lineBytes)
				canonRawBytes += int64(len(lineBytes))

				if rec.Model != "" {
					modelsSet[rec.Model] = struct{}{}
				}
				if rec.Usage != nil && rec.Usage.HasData() {
					usageAgg.Add(rec.Usage)
				}
				if rec.TSMs > 0 {
					if minTS <= 0 || rec.TSMs < minTS {
						minTS = rec.TSMs
					}
					if rec.TSMs > maxTS {
						maxTS = rec.TSMs
					}
				}

				if frameBuf.Len() > 0 && frameBuf.Len()+len(lineBytes) > frameTargetBytes {
					if err := flushFrame(); err != nil {
						return err
					}
					frameStartSeq = seq
				}
				_, _ = frameBuf.Write(lineBytes)
				frameCount++
			}

			if frameBuf.Len() > 0 {
				if err := flushFrame(); err != nil {
					return err
				}
			} else if len(msgs) == 0 {
				// Empty valid Zstd frame so external `zstd -d` succeeds cleanly.
				emptyFrame := frameEnc.EncodeAll(nil, nil)
				if _, err := hw.Write(emptyFrame); err != nil {
					return err
				}
			}

			members[canonMember] = MemberDigest{SHA256: hw.SumHex(), Bytes: hw.n}

			framesJSON, err := json.Marshal(framesIndex)
			if err != nil {
				return err
			}
			if _, _, err := writeZipBytes(zw, framesMember, framesJSON, members, modTime); err != nil {
				return err
			}

			metaCwd := meta.Cwd
			if metaCwd != "" && !isASCII(metaCwd) {
				metaCwd = norm.NFC.String(metaCwd)
			}
			models := make([]string, 0, len(modelsSet))
			for m := range modelsSet {
				models = append(models, m)
			}
			sort.Strings(models)

			sessionEntries = append(sessionEntries, ManifestSession{
				Idx:                 idx,
				SessionID:           meta.SessionID,
				ParentSessionID:     meta.ParentSessionID,
				ForkedFromSessionID: sIn.ForkedFromSessionID,
				Subagent:            meta.Subagent,
				SubagentKind:        sIn.SubagentKind,
				Title:               meta.Title,
				Cwd:                 metaCwd,
				FirstTS:             minTS,
				LastTS:              maxTS,
				MsgCount:            len(msgs),
				Models:              models,
				Usage: CanonicalUsage{
					InputTokens:      usageAgg.InputTokens,
					FreshInputTokens: usageAgg.FreshInputTokens,
					CacheReadTokens:  usageAgg.CacheReadTokens,
					CacheWriteTokens: usageAgg.CacheWriteTokens,
					OutputTokens:     usageAgg.OutputTokens,
					ReasoningTokens:  usageAgg.ReasoningTokens,
					CostUSD:          usageAgg.CostUSD,
				},
				CanonicalMember:   canonMember,
				FramesMember:      framesMember,
				CanonicalSHA256:   hex.EncodeToString(sessHasher.Sum(nil)),
				CanonicalRawBytes: canonRawBytes,
			})
		}

		// 2. Layer 2: Verbatim raw entries sorted deterministically by relpath
		sort.Slice(prepared, func(i, j int) bool {
			return prepared[i].normRel < prepared[j].normRel
		})

		rawManifestEntries := make([]RawManifestEntry, 0, len(prepared))
		type indexedTarRef struct {
			item preparedRawItem
			idx  int
		}
		var transcriptRefs, sidecarRefs, nativeDBRefs, mediaRefs []indexedTarRef

		for _, it := range prepared {
			cat := strings.ToLower(strings.TrimSpace(it.entry.Category))
			if cat == "" {
				cat = "sidecar"
			}
			switch cat {
			case "transcript", "sidecar", "native_db", "media":
			default:
				return fmt.Errorf("unsupported RawEntry category: %q", it.entry.Category)
			}
			extra := make(map[string]any, len(it.entry.Extra))
			for k, v := range it.entry.Extra {
				extra[k] = v
			}
			if it.symlinkTarget != nil {
				sym := *it.symlinkTarget
				rawManifestEntries = append(rawManifestEntries, RawManifestEntry{
					Relpath:        it.normRel,
					Category:       cat,
					StoredMember:   "",
					TarPath:        "",
					Size:           0,
					SHA256:         "",
					OriginalSHA256: it.entry.OriginalSHA256,
					CodecUnwrapped: it.entry.CodecUnwrapped,
					SymlinkTarget:  &sym,
					MtimeNs:        it.mtimeNs,
					Extra:          extra,
				})
				continue
			}

			// Automatically route already-compressed media from sidecar -> media
			ext := strings.ToLower(path.Ext(it.normRel))
			if cat == "sidecar" {
				if _, isMedia := MediaExtensions[ext]; isMedia {
					cat = "media"
				}
			}

			entryIdx := len(rawManifestEntries)
			mEntry := RawManifestEntry{
				Relpath:        it.normRel,
				Category:       cat,
				StoredMember:   "",
				TarPath:        "",
				Size:           0,
				SHA256:         "",
				OriginalSHA256: it.entry.OriginalSHA256,
				CodecUnwrapped: it.entry.CodecUnwrapped,
				SymlinkTarget:  nil,
				MtimeNs:        it.mtimeNs,
				Extra:          extra,
			}
			switch cat {
			case "transcript":
				mEntry.StoredMember = "raw/transcripts.tar.zst"
				mEntry.TarPath = it.normRel
				rawManifestEntries = append(rawManifestEntries, mEntry)
				transcriptRefs = append(transcriptRefs, indexedTarRef{item: it, idx: entryIdx})
			case "sidecar":
				mEntry.StoredMember = "raw/sidecars.tar.zst"
				mEntry.TarPath = it.normRel
				rawManifestEntries = append(rawManifestEntries, mEntry)
				sidecarRefs = append(sidecarRefs, indexedTarRef{item: it, idx: entryIdx})
			case "native_db":
				rawManifestEntries = append(rawManifestEntries, mEntry)
				nativeDBRefs = append(nativeDBRefs, indexedTarRef{item: it, idx: entryIdx})
			case "media":
				rawManifestEntries = append(rawManifestEntries, mEntry)
				mediaRefs = append(mediaRefs, indexedTarRef{item: it, idx: entryIdx})
			}
		}

		if len(transcriptRefs) > 0 {
			items := make([]tarInputItem, len(transcriptRefs))
			for i, ref := range transcriptRefs {
				items[i] = tarInputItem{
					normRel:       ref.item.normRel,
					data:          ref.item.data,
					srcPath:       ref.item.srcPath,
					mtimeNs:       ref.item.mtimeNs,
					manifestEntry: &rawManifestEntries[ref.idx],
				}
			}
			if err := writeTarZstMember(zw, "raw/transcripts.tar.zst", items, members, compressionLevel, modTime); err != nil {
				return err
			}
		}

		if len(sidecarRefs) > 0 {
			items := make([]tarInputItem, len(sidecarRefs))
			for i, ref := range sidecarRefs {
				items[i] = tarInputItem{
					normRel:       ref.item.normRel,
					data:          ref.item.data,
					srcPath:       ref.item.srcPath,
					mtimeNs:       ref.item.mtimeNs,
					manifestEntry: &rawManifestEntries[ref.idx],
				}
			}
			if err := writeTarZstMember(zw, "raw/sidecars.tar.zst", items, members, compressionLevel, modTime); err != nil {
				return err
			}
		}

		// Native DBs: single-frame Zstd under raw/native_db/<safe>.db.zst
		usedDBNames := make(map[string]struct{})
		copyBuf := make([]byte, defaultChunkSize)
		for _, ref := range nativeDBRefs {
			it := ref.item
			mEntry := &rawManifestEntries[ref.idx]
			base := path.Base(it.normRel)
			ext := strings.ToLower(path.Ext(base))
			baseStem := base
			if ext == ".db" || ext == ".sqlite" || ext == ".sqlite3" {
				baseStem = strings.TrimSuffix(base, path.Ext(base))
			}
			safeBase := SanitizeID(baseStem, 48)
			candidate := fmt.Sprintf("raw/native_db/%s.db.zst", safeBase)
			for counter := 1; ; counter++ {
				if _, used := usedDBNames[candidate]; !used {
					break
				}
				candidate = fmt.Sprintf("raw/native_db/%s_%d.db.zst", safeBase, counter)
			}
			usedDBNames[candidate] = struct{}{}
			mEntry.StoredMember = candidate

			fh, err := makeZipHeader(candidate, modTime)
			if err != nil {
				return err
			}
			zipW, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			hw := newHashingWriter(zipW)
			zstW, err := newZstdStreamWriter(hw, compressionLevel)
			if err != nil {
				return err
			}
			uncompH := sha256.New()
			var uncompSize int64
			if it.data != nil {
				_, _ = uncompH.Write(it.data)
				uncompSize = int64(len(it.data))
				if _, err := zstW.Write(it.data); err != nil {
					_ = zstW.Close()
					return err
				}
			} else {
				srcF, err := os.Open(it.srcPath)
				if err != nil {
					_ = zstW.Close()
					return err
				}
				mw := io.MultiWriter(zstW, uncompH)
				n, copyErr := io.CopyBuffer(mw, srcF, copyBuf)
				_ = srcF.Close()
				if copyErr != nil {
					_ = zstW.Close()
					return copyErr
				}
				uncompSize = n
			}
			if err := zstW.Close(); err != nil {
				return err
			}
			mEntry.Size = uncompSize
			mEntry.SHA256 = hex.EncodeToString(uncompH.Sum(nil))
			members[candidate] = MemberDigest{SHA256: hw.SumHex(), Bytes: hw.n}
		}

		// Media blobs: uncompressed ZIP_STORED deduplicated by full SHA-256
		writtenMediaBySHA := make(map[string]string)
		writtenMediaMembers := make(map[string]string)
		for _, ref := range mediaRefs {
			it := ref.item
			mEntry := &rawManifestEntries[ref.idx]
			var sha string
			var size int64
			if it.data != nil {
				sha = sha256Bytes(it.data)
				size = int64(len(it.data))
			} else {
				var err error
				sha, size, err = sha256File(it.srcPath)
				if err != nil {
					return err
				}
			}
			mEntry.SHA256 = sha
			mEntry.Size = size

			if existingMember, dup := writtenMediaBySHA[sha]; dup {
				mEntry.StoredMember = existingMember
				continue
			}

			safeName := SanitizeID(path.Base(it.normRel), 48)
			memberName := fmt.Sprintf("raw/media/%s__%s", sha[:16], safeName)
			for suffixIdx := 1; ; suffixIdx++ {
				if prevSHA, used := writtenMediaMembers[memberName]; !used || prevSHA == sha {
					break
				}
				memberName = fmt.Sprintf("raw/media/%s_%d__%s", sha[:16], suffixIdx, safeName)
			}
			mEntry.StoredMember = memberName

			fh, err := makeZipHeader(memberName, modTime)
			if err != nil {
				return err
			}
			zipW, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			hw := newHashingWriter(zipW)
			if it.data != nil {
				if _, err := hw.Write(it.data); err != nil {
					return err
				}
			} else {
				srcF, err := os.Open(it.srcPath)
				if err != nil {
					return err
				}
				_, copyErr := io.CopyBuffer(hw, srcF, copyBuf)
				_ = srcF.Close()
				if copyErr != nil {
					return copyErr
				}
			}
			members[memberName] = MemberDigest{SHA256: hw.SumHex(), Bytes: hw.n}
			writtenMediaMembers[memberName] = sha
			writtenMediaBySHA[sha] = memberName
		}

		restoreSpec := make(map[string]any, len(opt.RestoreSpec))
		for k, v := range opt.RestoreSpec {
			restoreSpec[k] = v
		}
		rawManifestObj := RawManifest{
			Schema:        SDXRawSchema,
			Agent:         effAgent,
			RootSessionID: rootSessionID,
			RestoreSpec:   restoreSpec,
			Entries:       rawManifestEntries,
		}
		rawManBytes, err := marshalCanonicalJSON(rawManifestObj, true)
		if err != nil {
			return err
		}
		if _, _, err := writeZipBytes(zw, "raw/manifest.json", rawManBytes, members, modTime); err != nil {
			return err
		}

		// 3. Root manifest.json
		canonicalTreeSHA := computeCanonicalTreeSHA256(sessionEntries)
		var rawUncompBytes int64
		for _, e := range rawManifestEntries {
			if e.SymlinkTarget == nil {
				rawUncompBytes += e.Size
			}
		}
		excluded := opt.ExcludedRedundant
		if excluded == nil {
			excluded = []string{}
		}
		sourceOS := runtime.GOOS
		if sourceOS == "windows" {
			sourceOS = "win32"
		}

		manifest := &BundleManifest{
			Schema:              SDXSchema,
			ArchiveID:           archiveID,
			ArchivedAt:          archivedAt,
			ArchivedBy:          "sessiondex/" + model.Version,
			SourceHost:          effHost,
			SourceOS:            sourceOS,
			Agent:               effAgent,
			RootSessionID:       rootSessionID,
			OrphanSubagent:      opt.OrphanSubagent,
			NativeArchived:      opt.NativeArchived,
			CanonicalTreeSHA256: canonicalTreeSHA,
			Sessions:            sessionEntries,
			RawSummary: RawSummary{
				ManifestMember:       "raw/manifest.json",
				FileCount:            len(rawManifestEntries),
				RawUncompressedBytes: rawUncompBytes,
				ExcludedRedundant:    excluded,
				IncludeNativeDB:      opt.IncludeNativeDB || len(nativeDBRefs) > 0,
				Restorable:           restorable,
			},
			Members: members,
		}
		manBytes, err := marshalCanonicalJSON(manifest, true)
		if err != nil {
			return err
		}
		if _, _, err := writeZipBytes(zw, "manifest.json", manBytes, nil, modTime); err != nil {
			return err
		}

		// Store manifest via outer closure? We'll return via variable below.
		return nil
	}()

	closeZipErr := zw.Close()
	syncErr := outFile.Sync()
	closeFileErr := outFile.Close()

	if writeErr != nil {
		cleanupTmp()
		return nil, writeErr
	}
	if closeZipErr != nil {
		cleanupTmp()
		return nil, closeZipErr
	}
	if syncErr != nil {
		cleanupTmp()
		return nil, syncErr
	}
	if closeFileErr != nil {
		cleanupTmp()
		return nil, closeFileErr
	}

	bundleSHA, bundleBytes, err := sha256File(tmpPath)
	if err != nil {
		cleanupTmp()
		return nil, err
	}

	// Read back parsed manifest from tmpPath? Faster: re-read manifest cleanly or construct above.
	manifest, err := ReadManifest(tmpPath)
	if err != nil {
		cleanupTmp()
		return nil, err
	}

	relpath := BundleRelpath(
		effAgent,
		rootSessionID,
		sessionEntries[0].FirstTS,
		archivedAt,
		manifest.CanonicalTreeSHA256,
	)
	destPath := filepath.Join(archiveRoot, filepath.FromSlash(relpath))
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		cleanupTmp()
		return nil, err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		cleanupTmp()
		return nil, err
	}
	fsyncDir(filepath.Dir(destPath))

	return &BundleWriteResult{
		Path:                destPath,
		Relpath:             relpath,
		ArchiveID:           archiveID,
		BundleSHA256:        bundleSHA,
		CanonicalTreeSHA256: manifest.CanonicalTreeSHA256,
		BundleBytes:         bundleBytes,
		Manifest:            manifest,
	}, nil
}

// ---------------------------------------------------------------------------
// Readers & Verification
// ---------------------------------------------------------------------------

func readZipMemberBytes(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			data, readErr := io.ReadAll(rc)
			closeErr := rc.Close()
			if readErr != nil {
				return nil, readErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			return data, nil
		}
	}
	return nil, os.ErrNotExist
}

func findZipMember(zr *zip.Reader, name string) *zip.File {
	for _, f := range zr.File {
		if f.Name == name {
			return f
		}
	}
	return nil
}

func assertSafeZipMember(f *zip.File) (string, error) {
	if f.Mode()&os.ModeSymlink != 0 || ((f.ExternalAttrs>>16)&unixIFMTMask) == unixIFLNK {
		return "", model.NewArchiveCorruptError(fmt.Sprintf("forbidden symlink member in .sdx ZIP: %q", f.Name))
	}
	normName, err := SafeRelPath(f.Name)
	if err != nil {
		return "", model.NewArchiveCorruptError(fmt.Sprintf("unsafe ZIP member path: %v", err), err)
	}
	if normName != f.Name {
		return "", model.NewArchiveCorruptError(fmt.Sprintf("non-normalized ZIP member path %q (expected %q)", f.Name, normName))
	}
	return normName, nil
}

// ReadManifest reads and parses the root `manifest.json` from a `.sdx` bundle in O(1).
func ReadManifest(bundlePath string) (*BundleManifest, error) {
	zr, err := zip.OpenReader(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read manifest.json from %s: %v", bundlePath, err), err)
	}
	defer zr.Close()

	raw, err := readZipMemberBytes(&zr.Reader, "manifest.json")
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read manifest.json from %s: %v", bundlePath, err), err)
	}
	if _, err := decodeJSONObjectUseNumber(raw); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed manifest.json in %s: %v", bundlePath, err), err)
	}
	var m BundleManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed manifest.json in %s: %v", bundlePath, err), err)
	}
	return &m, nil
}

// ReadRawManifest reads and parses `raw/manifest.json` from a `.sdx` bundle.
func ReadRawManifest(bundlePath string) (*RawManifest, error) {
	zr, err := zip.OpenReader(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read raw/manifest.json from %s: %v", bundlePath, err), err)
	}
	defer zr.Close()

	raw, err := readZipMemberBytes(&zr.Reader, "raw/manifest.json")
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read raw/manifest.json from %s: %v", bundlePath, err), err)
	}
	if _, err := decodeJSONObjectUseNumber(raw); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed raw/manifest.json in %s: %v", bundlePath, err), err)
	}
	var rm RawManifest
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed raw/manifest.json in %s: %v", bundlePath, err), err)
	}
	return &rm, nil
}

// ReadFramesIndex reads and parses `canonical/s/<sessionIdx>.frames.json`.
func ReadFramesIndex(bundlePath string, sessionIdx int) ([]FrameEntry, error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot stat bundle %s: %v", bundlePath, err), err)
	}
	metaKey := framesMetaKey{path: bundlePath, mtimeNs: st.ModTime().UnixNano(), sessionIdx: sessionIdx}
	if cached, ok := globalFrameCache.getMeta(metaKey); ok {
		out := make([]FrameEntry, len(cached))
		copy(out, cached)
		return out, nil
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("invalid ZIP container %s: %v", bundlePath, err), err)
	}
	frames, err := readFramesIndexFromZip(zr, bundlePath, sessionIdx)
	if err != nil {
		return nil, err
	}
	globalFrameCache.putMeta(metaKey, frames)
	out := make([]FrameEntry, len(frames))
	copy(out, frames)
	return out, nil
}

func readFramesIndexFromZip(zr *zip.Reader, bundlePath string, sessionIdx int) ([]FrameEntry, error) {
	framesMember := fmt.Sprintf("canonical/s/%d.frames.json", sessionIdx)
	raw, err := readZipMemberBytes(zr, framesMember)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("invalid or missing frames index %s in %s: %v", framesMember, bundlePath, err), err)
	}
	var frames []FrameEntry
	if err := json.Unmarshal(raw, &frames); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed frames index %s in %s: %v", framesMember, bundlePath, err), err)
	}
	if frames == nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("frames index %s in %s is not a list", framesMember, bundlePath))
	}
	return frames, nil
}

func readFrameCompressedBytes(ra io.ReaderAt, zf *zip.File, byteOffset, compSize int64) ([]byte, error) {
	if compSize < 0 || byteOffset < 0 {
		return nil, model.NewArchiveCorruptError("negative frame byte offset or size")
	}
	if zf.Method == zip.Store {
		dataOff, err := zf.DataOffset()
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot resolve ZIP data offset: %v", err), err)
		}
		sr := io.NewSectionReader(ra, dataOff+byteOffset, compSize)
		buf := make([]byte, compSize)
		if _, err := io.ReadFull(sr, buf); err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("truncated frame read: %v", err), err)
		}
		return buf, nil
	}
	// Fallback for non-Store ZIP members.
	rc, err := zf.Open()
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot open ZIP member: %v", err), err)
	}
	defer rc.Close()
	if byteOffset > 0 {
		if _, err := io.CopyN(io.Discard, rc, byteOffset); err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot seek ZIP member: %v", err), err)
		}
	}
	buf := make([]byte, compSize)
	if _, err := io.ReadFull(rc, buf); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("truncated frame read: %v", err), err)
	}
	return buf, nil
}

func splitJSONLines(raw []byte) [][]byte {
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{'\n'})
	// Strip single trailing empty element produced by terminating '\n'
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	lines := make([][]byte, 0, len(parts))
	for _, line := range parts {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		lines = append(lines, line)
	}
	return lines
}

// ReadCanonicalFrame performs an O(1) frame-seek read of `canonical/s/<sessionIdx>.jsonl.zst`
// at `frame`, backed by the thread-safe 64 MiB bounded LRU cache. It returns a
// defensive copy of the raw JSON line byte slices in that frame.
func ReadCanonicalFrame(bundlePath string, sessionIdx, frame int) ([][]byte, error) {
	lines, err := readCanonicalFrameCached(bundlePath, sessionIdx, frame)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(lines))
	for i, l := range lines {
		cp := make([]byte, len(l))
		copy(cp, l)
		out[i] = cp
	}
	return out, nil
}

func readCanonicalFrameCached(bundlePath string, sessionIdx, frame int) ([][]byte, error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	mtimeNs := st.ModTime().UnixNano()
	cKey := frameCacheKey{path: bundlePath, mtimeNs: mtimeNs, sessionIdx: sessionIdx, frame: frame}
	if cached, ok := globalFrameCache.getFrame(cKey); ok {
		return cached, nil
	}

	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("failed opening bundle %s: %v", bundlePath, err), err)
	}
	metaKey := framesMetaKey{path: bundlePath, mtimeNs: mtimeNs, sessionIdx: sessionIdx}
	frames, ok := globalFrameCache.getMeta(metaKey)
	if !ok {
		frames, err = readFramesIndexFromZip(zr, bundlePath, sessionIdx)
		if err != nil {
			return nil, err
		}
		globalFrameCache.putMeta(metaKey, frames)
	}
	if frame < 0 || frame >= len(frames) {
		return nil, fmt.Errorf("frame %d out of range (0..%d) for session %d", frame, len(frames)-1, sessionIdx)
	}
	fe := frames[frame]
	canonMember := fmt.Sprintf("canonical/s/%d.jsonl.zst", sessionIdx)
	zf := findZipMember(zr, canonMember)
	if zf == nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("missing member %q in %s", canonMember, bundlePath))
	}
	compData, err := readFrameCompressedBytes(f, zf, fe.ByteOffset, fe.CompSize)
	if err != nil {
		return nil, err
	}
	rawFrame, err := decompressZstdBytes(compData)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("failed decompressing frame %d in %s: %v", frame, bundlePath, err), err)
	}
	lines := splitJSONLines(rawFrame)
	globalFrameCache.putFrame(cKey, lines, int64(len(rawFrame)))
	return lines, nil
}

// ReadCanonicalLine performs an O(1) seek-and-parse of one canonical message
// record addressed by `(sessionIdx, frame, lineInFrame)`.
func ReadCanonicalLine(bundlePath string, sessionIdx, frame, lineInFrame int) (map[string]any, error) {
	lines, err := readCanonicalFrameCached(bundlePath, sessionIdx, frame)
	if err != nil {
		return nil, err
	}
	if lineInFrame < 0 || lineInFrame >= len(lines) {
		return nil, fmt.Errorf("line_in_frame %d out of range (0..%d) in frame %d", lineInFrame, len(lines)-1, frame)
	}
	obj, err := decodeJSONObjectUseNumber(lines[lineInFrame])
	if err != nil {
		return nil, model.NewArchiveCorruptError(
			fmt.Sprintf("malformed canonical JSON at session %d frame %d:%d: %v", sessionIdx, frame, lineInFrame, err),
			err,
		)
	}
	return obj, nil
}

// ReadCanonicalBySeq looks up a canonical message by its sequential `seq`
// using the cached frames index and O(1) frame seeking.
func ReadCanonicalBySeq(bundlePath string, sessionIdx, seq int) (map[string]any, error) {
	frames, err := ReadFramesIndex(bundlePath, sessionIdx)
	if err != nil {
		return nil, err
	}
	for fIdx, fe := range frames {
		if seq >= fe.StartSeq && seq < fe.StartSeq+fe.Count {
			return ReadCanonicalLine(bundlePath, sessionIdx, fIdx, seq-fe.StartSeq)
		}
	}
	return nil, fmt.Errorf("sequence %d not found in session %d of %s", seq, sessionIdx, bundlePath)
}

// ReadContextText reconstructs snippet text in O(1) from a canonical record
// addressed by `(sessionIdx, frame, lineInFrame)` (matching Python
// `ArchiveProvider.read_context_text`). If frame < 0, seq is used as fallback.
func ReadContextText(bundlePath string, sessionIdx, frame, lineInFrame, seq, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = defaultContextMaxChars
	}
	var obj map[string]any
	var err error
	if frame >= 0 && lineInFrame >= 0 {
		obj, err = ReadCanonicalLine(bundlePath, sessionIdx, frame, lineInFrame)
	} else {
		obj, err = ReadCanonicalBySeq(bundlePath, sessionIdx, seq)
	}
	if err != nil {
		return "", err
	}
	return formatCanonicalContextText(obj, maxChars), nil
}

// ReadContextTextByLocator reconstructs snippet text in O(1) using an `sdx` Locator.
func ReadContextTextByLocator(bundlePath string, loc model.Locator, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = defaultContextMaxChars
	}
	obj, err := ReadCanonicalLine(bundlePath, loc.SessionIdx, loc.Frame, loc.LineInFrame)
	if err == nil && loc.Seq > 0 {
		if gotSeq, ok := anyToInt64(obj["seq"]); !ok || int(gotSeq) != loc.Seq {
			obj, err = ReadCanonicalBySeq(bundlePath, loc.SessionIdx, loc.Seq)
		}
	}
	if err != nil {
		// Fallback to seq lookup if frame/line coordinates were omitted or stale
		obj, err = ReadCanonicalBySeq(bundlePath, loc.SessionIdx, loc.Seq)
		if err != nil {
			return "", err
		}
	}
	return formatCanonicalContextText(obj, maxChars), nil
}

func formatCanonicalContextText(obj map[string]any, maxChars int) string {
	var parts []string
	remaining := maxChars

	appendVal := func(val string) {
		if val == "" || remaining <= 0 {
			return
		}
		rc := utf8.RuneCountInString(val)
		if rc > remaining {
			parts = append(parts, model.Truncate(val, remaining))
			remaining = 0
		} else {
			parts = append(parts, val)
			remaining -= rc
		}
	}

	appendVal(anyToString(obj["text"]))
	appendVal(anyToString(obj["reasoning"]))
	if rawTools, ok := obj["tools"].([]any); ok {
		for _, item := range rawTools {
			if remaining <= 0 {
				break
			}
			tMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			appendVal(anyToString(tMap["name"]))
			appendVal(anyToString(tMap["input_summary"]))
			if tIn := tMap["input"]; tIn != nil {
				if s, ok := tIn.(string); ok {
					appendVal(s)
				} else if b, err := marshalCanonicalJSON(tIn, false); err == nil {
					appendVal(string(b))
				} else {
					appendVal(fmt.Sprint(tIn))
				}
			}
			appendVal(anyToString(tMap["output"]))
		}
	}
	return strings.Join(parts, "\n")
}

// ReadCanonicalMessages reads all canonical messages for `sessionIdx` from a
// `.sdx` bundle with mount-relative `sdx` locators populated.
func ReadCanonicalMessages(bundlePath string, sessionIdx int, opts *ReadMessagesOptions) ([]CanonicalMessage, error) {
	var out []CanonicalMessage
	err := IterCanonicalMessages(bundlePath, sessionIdx, opts, func(rec model.MessageRecord, raw map[string]any) error {
		out = append(out, CanonicalMessage{Record: rec, Raw: raw})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// IterCanonicalMessages streams canonical messages for `sessionIdx`, invoking fn
// for each message. Returning a non-nil error from fn stops iteration early.
func IterCanonicalMessages(
	bundlePath string,
	sessionIdx int,
	opts *ReadMessagesOptions,
	fn func(rec model.MessageRecord, raw map[string]any) error,
) error {
	var opt ReadMessagesOptions
	if opts != nil {
		opt = *opts
	}
	f, err := os.Open(bundlePath)
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot stat bundle %s: %v", bundlePath, err), err)
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}

	rawMan, err := readZipMemberBytes(zr, "manifest.json")
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot read manifest.json in %s: %v", bundlePath, err), err)
	}
	var manifest BundleManifest
	if err := json.Unmarshal(rawMan, &manifest); err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot parse manifest.json in %s: %v", bundlePath, err), err)
	}

	var sInfo *ManifestSession
	for i := range manifest.Sessions {
		if manifest.Sessions[i].Idx == sessionIdx {
			sInfo = &manifest.Sessions[i]
			break
		}
	}
	if sInfo == nil {
		return fmt.Errorf("session index %d not found in %s", sessionIdx, bundlePath)
	}

	effAgent := opt.Agent
	if effAgent == "" {
		effAgent = manifest.Agent
	}
	canonMember := sInfo.CanonicalMember
	if canonMember == "" {
		canonMember = fmt.Sprintf("canonical/s/%d.jsonl.zst", sessionIdx)
	}
	framesMember := sInfo.FramesMember
	if framesMember == "" {
		framesMember = fmt.Sprintf("canonical/s/%d.frames.json", sessionIdx)
	}

	rawFrames, err := readZipMemberBytes(zr, framesMember)
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot read %s in %s: %v", framesMember, bundlePath, err), err)
	}
	var frames []FrameEntry
	if err := json.Unmarshal(rawFrames, &frames); err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot parse %s in %s: %v", framesMember, bundlePath, err), err)
	}
	if len(frames) == 0 {
		return nil
	}

	zf := findZipMember(zr, canonMember)
	if zf == nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("missing canonical member %s in %s", canonMember, bundlePath))
	}

	for frameIdx, fe := range frames {
		compData, err := readFrameCompressedBytes(f, zf, fe.ByteOffset, fe.CompSize)
		if err != nil {
			return err
		}
		rawFrame, err := decompressZstdBytes(compData)
		if err != nil {
			return model.NewArchiveCorruptError(
				fmt.Sprintf("failed decompressing frame %d of %s in %s: %v", frameIdx, canonMember, bundlePath, err),
				err,
			)
		}
		lines := splitJSONLines(rawFrame)
		for lineIdx, lineB := range lines {
			if len(lineB) == 0 {
				continue
			}
			rawObj, err := decodeJSONObjectUseNumber(lineB)
			if err != nil {
				return model.NewArchiveCorruptError(
					fmt.Sprintf("invalid JSON at %s frame %d:%d: %v", canonMember, frameIdx, lineIdx, err),
					err,
				)
			}
			seq := fe.StartSeq + lineIdx
			if parsedSeq, ok := anyToInt64(rawObj["seq"]); ok {
				seq = int(parsedSeq)
			}
			loc := model.NewSDXLocator(
				opt.MountID,
				opt.Relpath,
				sessionIdx,
				sInfo.SessionID,
				seq,
				frameIdx,
				lineIdx,
			)
			rec := deserializeCanonicalMessage(rawObj, effAgent, sInfo.SessionID, sInfo.Cwd, sInfo.Subagent, loc)
			if err := fn(rec, rawObj); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// VerifyBundle (Full Independent SHA-256 + Deep Frame & Raw Verification)
// ---------------------------------------------------------------------------

// VerifyBundle independently opens and verifies a `.sdx` bundle's integrity.
// Shallow mode verifies ZIP safety (no symlinks, no traversal, no duplicates or
// unlisted members), `sdx/1` schema, and SHA-256 + byte size of every declared
// member. Deep mode additionally decompresses and validates every canonical
// Zstd frame, frames index, sequential seq, canonical_sha256,
// canonical_tree_sha256, raw/manifest.json, raw/*.tar.zst, raw/native_db/*.zst,
// and raw/media/*.
func VerifyBundle(bundlePath string, deep bool) (*VerifyResult, error) {
	fi, err := os.Stat(bundlePath)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("bundle file does not exist: %s", bundlePath), err)
	}
	bundleSHA, bundleBytes, err := sha256File(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read bundle %s: %v", bundlePath, err), err)
	}

	f, err := os.Open(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}
	defer f.Close()

	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("invalid ZIP container %s: %v", bundlePath, err), err)
	}

	seenNames := make(map[string]*zip.File, len(zr.File))
	for _, zf := range zr.File {
		normName, err := assertSafeZipMember(zf)
		if err != nil {
			return nil, err
		}
		if _, dup := seenNames[normName]; dup {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("duplicate ZIP member in %s: %q", bundlePath, normName))
		}
		seenNames[normName] = zf
	}

	manFile, hasManifest := seenNames["manifest.json"]
	if !hasManifest {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("missing manifest.json in %s", bundlePath))
	}
	rawManBytes, err := readZipFileAll(manFile)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read manifest.json in %s: %v", bundlePath, err), err)
	}
	rawManMap, err := decodeJSONObjectUseNumber(rawManBytes)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot parse manifest.json in %s: %v", bundlePath, err), err)
	}
	var manifest BundleManifest
	if err := json.Unmarshal(rawManBytes, &manifest); err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot parse manifest.json in %s: %v", bundlePath, err), err)
	}
	if manifest.Schema != SDXSchema {
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("unsupported schema %q in %s (expected %q)", manifest.Schema, bundlePath, SDXSchema),
		)
	}
	rawMembersObj, ok := rawManMap["members"].(map[string]any)
	if !ok {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("manifest['members'] missing or invalid in %s", bundlePath))
	}

	// Verify member set equality (no missing, no extra stealth members).
	actualNonManifest := make(map[string]struct{}, len(seenNames))
	for name := range seenNames {
		if name != "manifest.json" {
			actualNonManifest[name] = struct{}{}
		}
	}
	var missing, unexpected []string
	for name := range rawMembersObj {
		if _, ok := actualNonManifest[name]; !ok {
			missing = append(missing, name)
		}
	}
	for name := range actualNonManifest {
		if _, ok := rawMembersObj[name]; !ok {
			unexpected = append(unexpected, name)
		}
	}
	if len(missing) > 0 || len(unexpected) > 0 {
		sort.Strings(missing)
		sort.Strings(unexpected)
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("ZIP member mismatch in %s: missing=%v, unexpected=%v", bundlePath, missing, unexpected),
		)
	}

	// Verify byte size and SHA-256 of EVERY declared member.
	copyBuf := make([]byte, defaultChunkSize)
	for name, rawSpec := range rawMembersObj {
		specMap, ok := rawSpec.(map[string]any)
		if !ok {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("invalid member spec for %q in %s", name, bundlePath))
		}
		expSHA := anyToString(specMap["sha256"])
		expBytes, hasBytes := anyToInt64(specMap["bytes"])
		if !hasBytes {
			expBytes = -1
		}
		zf := seenNames[name]
		rc, err := zf.Open()
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("failed reading member %q in %s: %v", name, bundlePath, err), err)
		}
		h := sha256.New()
		actualBytes, readErr := io.CopyBuffer(h, rc, copyBuf)
		closeErr := rc.Close()
		if readErr != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("failed reading member %q in %s: %v", name, bundlePath, readErr), readErr)
		}
		if closeErr != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("failed closing member %q in %s: %v", name, bundlePath, closeErr), closeErr)
		}
		if actualBytes != expBytes {
			return nil, model.NewArchiveVerificationError(
				fmt.Sprintf("byte size mismatch for %q in %s: expected %d, got %d", name, bundlePath, expBytes, actualBytes),
			)
		}
		actualSHA := hex.EncodeToString(h.Sum(nil))
		if actualSHA != expSHA {
			return nil, model.NewArchiveVerificationError(
				fmt.Sprintf("SHA-256 mismatch for %q in %s: expected %s, got %s", name, bundlePath, expSHA, actualSHA),
			)
		}
	}

	if deep {
		rawSessions, ok := rawManMap["sessions"].([]any)
		if !ok || len(rawSessions) == 0 || len(manifest.Sessions) == 0 || len(rawSessions) != len(manifest.Sessions) {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("manifest['sessions'] empty or invalid in %s", bundlePath))
		}

		// Verify every canonical session stream and frame index.
		for sPos, sInfo := range manifest.Sessions {
			rawSessMap, ok := rawSessions[sPos].(map[string]any)
			if !ok {
				return nil, model.NewArchiveVerificationError(fmt.Sprintf("manifest['sessions'][%d] invalid in %s", sPos, bundlePath))
			}
			if mc, hasMC := anyToInt64(rawSessMap["msg_count"]); !hasMC || mc < 0 {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("missing or invalid msg_count for session %q in %s", sInfo.SessionID, bundlePath),
				)
			}
			if crb, hasCRB := anyToInt64(rawSessMap["canonical_raw_bytes"]); !hasCRB || crb < 0 {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("missing or invalid canonical_raw_bytes for session %q in %s", sInfo.SessionID, bundlePath),
				)
			}
			canonMember := sInfo.CanonicalMember
			framesMember := sInfo.FramesMember
			canonSpec, hasCanon := manifest.Members[canonMember]
			_, hasFrames := manifest.Members[framesMember]
			if !hasCanon || !hasFrames {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("missing canonical or frames member for session %q", sInfo.SessionID),
				)
			}
			framesBytes, err := readZipFileAll(seenNames[framesMember])
			if err != nil {
				return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read %q in %s: %v", framesMember, bundlePath, err), err)
			}
			var rawFrames []any
			if err := json.Unmarshal(framesBytes, &rawFrames); err != nil {
				return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed frames index %q in %s: %v", framesMember, bundlePath, err), err)
			}
			if rawFrames == nil {
				return nil, model.NewArchiveVerificationError(fmt.Sprintf("frames index %q is not a list", framesMember))
			}
			var frames []FrameEntry
			if err := json.Unmarshal(framesBytes, &frames); err != nil {
				return nil, model.NewArchiveVerificationError(fmt.Sprintf("malformed frame entries in %q: %v", framesMember, err), err)
			}

			canonZF := seenNames[canonMember]
			canonCompSize := canonSpec.Bytes
			sessHasher := sha256.New()
			var totalRawBytes int64
			totalLines := 0

			if sInfo.MsgCount == 0 {
				if len(frames) > 0 {
					return nil, model.NewArchiveVerificationError(
						fmt.Sprintf("session %q has msg_count=0 but non-empty frames", sInfo.SessionID),
					)
				}
				compData, err := readZipFileAll(canonZF)
				if err != nil {
					return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read empty session %q: %v", canonMember, err), err)
				}
				if len(compData) > 0 {
					rawData, err := decompressZstdBytes(compData)
					if err != nil {
						return nil, model.NewArchiveCorruptError(fmt.Sprintf("Zstd error in empty session %q: %v", canonMember, err), err)
					}
					if len(rawData) > 0 {
						return nil, model.NewArchiveVerificationError(
							fmt.Sprintf("expected 0 bytes for msg_count=0 in %q", canonMember),
						)
					}
				}
			} else {
				if len(frames) == 0 {
					return nil, model.NewArchiveVerificationError(
						fmt.Sprintf("session %q has msg_count=%d but empty frames", sInfo.SessionID, sInfo.MsgCount),
					)
				}
				expectedSeq := 0
				var expectedOffset int64
				for fIdx, fe := range frames {
					if fe.StartSeq != expectedSeq || fe.Count <= 0 {
						return nil, model.NewArchiveVerificationError(
							fmt.Sprintf("frame %d sequence gap in %q: expected start_seq=%d, got %d (count=%d)",
								fIdx, framesMember, expectedSeq, fe.StartSeq, fe.Count),
						)
					}
					if fe.ByteOffset != expectedOffset || fe.CompSize <= 0 || fe.ByteOffset+fe.CompSize > canonCompSize {
						return nil, model.NewArchiveVerificationError(
							fmt.Sprintf("frame %d byte range invalid in %q", fIdx, framesMember),
						)
					}
					frameComp, err := readFrameCompressedBytes(f, canonZF, fe.ByteOffset, fe.CompSize)
					if err != nil {
						return nil, err
					}
					frameRaw, err := decompressZstdBytes(frameComp)
					if err != nil {
						return nil, model.NewArchiveCorruptError(
							fmt.Sprintf("Zstd frame decompression failed in %q frame %d: %v", canonMember, fIdx, err),
							err,
						)
					}
					_, _ = sessHasher.Write(frameRaw)
					totalRawBytes += int64(len(frameRaw))
					lines := splitJSONLines(frameRaw)
					if len(lines) != fe.Count {
						return nil, model.NewArchiveVerificationError(
							fmt.Sprintf("frame %d line count mismatch in %q: expected %d, got %d",
								fIdx, canonMember, fe.Count, len(lines)),
						)
					}
					for lineI, lineB := range lines {
						recObj, err := decodeJSONObjectUseNumber(lineB)
						if err != nil {
							return nil, model.NewArchiveCorruptError(
								fmt.Sprintf("invalid JSON line in %q frame %d:%d: %v", canonMember, fIdx, lineI, err),
								err,
							)
						}
						gotSeq, ok := anyToInt64(recObj["seq"])
						if !ok || int(gotSeq) != fe.StartSeq+lineI {
							return nil, model.NewArchiveVerificationError(
								fmt.Sprintf("sequence mismatch at %q frame %d:%d", canonMember, fIdx, lineI),
							)
						}
					}
					totalLines += len(lines)
					expectedSeq += fe.Count
					expectedOffset += fe.CompSize
				}
				if expectedOffset != canonCompSize {
					return nil, model.NewArchiveVerificationError(
						fmt.Sprintf("frames do not cover full %q: %d != %d", canonMember, expectedOffset, canonCompSize),
					)
				}
			}

			if totalLines != sInfo.MsgCount {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("message count mismatch in %q: expected %d, got %d", canonMember, sInfo.MsgCount, totalLines),
				)
			}
			if totalRawBytes != sInfo.CanonicalRawBytes {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("canonical raw byte size mismatch in %q: expected %d, got %d",
						canonMember, sInfo.CanonicalRawBytes, totalRawBytes),
				)
			}
			if hex.EncodeToString(sessHasher.Sum(nil)) != sInfo.CanonicalSHA256 {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("canonical SHA-256 mismatch in %q", canonMember),
				)
			}
		}

		// Verify canonical_tree_sha256.
		recomputedTreeSHA := computeCanonicalTreeSHA256(manifest.Sessions)
		if recomputedTreeSHA != manifest.CanonicalTreeSHA256 {
			return nil, model.NewArchiveVerificationError(
				fmt.Sprintf("canonical_tree_sha256 mismatch in %s: expected %s, got %s",
					bundlePath, manifest.CanonicalTreeSHA256, recomputedTreeSHA),
			)
		}

		// Verify raw/manifest.json and raw payloads.
		rawManZF, hasRawMan := seenNames["raw/manifest.json"]
		if !hasRawMan {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("missing raw/manifest.json in %s", bundlePath))
		}
		rawRMBytes, err := readZipFileAll(rawManZF)
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot read raw/manifest.json in %s: %v", bundlePath, err), err)
		}
		rawRMMap, err := decodeJSONObjectUseNumber(rawRMBytes)
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed raw/manifest.json in %s: %v", bundlePath, err), err)
		}
		rawRMEntries, ok := rawRMMap["entries"].([]any)
		if !ok {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("invalid raw/manifest.json structure in %s", bundlePath))
		}
		var rawManifest RawManifest
		if err := json.Unmarshal(rawRMBytes, &rawManifest); err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("malformed raw/manifest.json in %s: %v", bundlePath, err), err)
		}
		if len(rawRMEntries) != len(rawManifest.Entries) {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("invalid raw/manifest.json entries length in %s", bundlePath))
		}

		expectedTarEntries := map[string]map[string]RawManifestEntry{
			"raw/transcripts.tar.zst": {},
			"raw/sidecars.tar.zst":    {},
		}
		expectedDBEntries := make(map[string]RawManifestEntry)
		expectedMediaEntries := make(map[string][]RawManifestEntry)

		for ePos, rEnt := range rawManifest.Entries {
			normRel, err := SafeRelPath(rEnt.Relpath)
			if err != nil {
				return nil, model.NewArchiveCorruptError(fmt.Sprintf("unsafe relpath in raw/manifest.json: %v", err), err)
			}
			if rEnt.SymlinkTarget != nil {
				if rEnt.StoredMember != "" {
					return nil, model.NewArchiveVerificationError(
						fmt.Sprintf("symlink entry %q must not reference stored_member", normRel),
					)
				}
				continue
			}
			rawEntMap, ok := rawRMEntries[ePos].(map[string]any)
			if !ok {
				return nil, model.NewArchiveVerificationError(fmt.Sprintf("invalid raw/manifest.json entry at %d in %s", ePos, bundlePath))
			}
			if sz, hasSize := anyToInt64(rawEntMap["size"]); !hasSize || sz < 0 {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("missing or invalid size for raw entry %q in %s", normRel, bundlePath),
				)
			}
			stored := rEnt.StoredMember
			if _, ok := manifest.Members[stored]; !ok {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("raw/manifest.json references missing member %q for %q", stored, normRel),
				)
			}
			if tarMap, isTar := expectedTarEntries[stored]; isTar {
				tarP := rEnt.TarPath
				if tarP == "" {
					tarP = normRel
				}
				tarMap[tarP] = rEnt
			} else if strings.HasPrefix(stored, "raw/native_db/") {
				expectedDBEntries[stored] = rEnt
			} else if strings.HasPrefix(stored, "raw/media/") {
				expectedMediaEntries[stored] = append(expectedMediaEntries[stored], rEnt)
			}
		}

		// Decompress & verify raw/*.tar.zst members.
		for _, tarMember := range []string{"raw/transcripts.tar.zst", "raw/sidecars.tar.zst"} {
			tarZF, exists := seenNames[tarMember]
			if !exists {
				continue
			}
			if err := verifyTarZstMember(tarZF, tarMember, bundlePath, expectedTarEntries[tarMember], copyBuf); err != nil {
				return nil, err
			}
		}

		// Decompress & verify raw/native_db/*.zst members.
		var dbMembers []string
		for m := range manifest.Members {
			if strings.HasPrefix(m, "raw/native_db/") {
				dbMembers = append(dbMembers, m)
			}
		}
		sort.Strings(dbMembers)
		for _, dbMember := range dbMembers {
			exp, ok := expectedDBEntries[dbMember]
			if !ok {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("unlisted native_db member %q in %s", dbMember, bundlePath),
				)
			}
			rc, err := seenNames[dbMember].Open()
			if err != nil {
				return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot open %q in %s: %v", dbMember, bundlePath, err), err)
			}
			zsr, err := zstd.NewReader(rc)
			if err != nil {
				_ = rc.Close()
				return nil, model.NewArchiveCorruptError(fmt.Sprintf("Zstd init failed for %q in %s: %v", dbMember, bundlePath, err), err)
			}
			h := sha256.New()
			sz, readErr := io.CopyBuffer(h, zsr, copyBuf)
			zsr.Close()
			_ = rc.Close()
			if readErr != nil {
				return nil, model.NewArchiveCorruptError(fmt.Sprintf("Zstd decompression failed for %q in %s: %v", dbMember, bundlePath, readErr), readErr)
			}
			if sz != exp.Size || hex.EncodeToString(h.Sum(nil)) != exp.SHA256 {
				return nil, model.NewArchiveVerificationError(
					fmt.Sprintf("native_db uncompressed integrity mismatch for %q in %s", dbMember, bundlePath),
				)
			}
		}

		// Cross-check raw/media/* against raw/manifest.json.
		for mediaMember, rList := range expectedMediaEntries {
			mSpec := manifest.Members[mediaMember]
			for _, rEnt := range rList {
				if rEnt.Size != mSpec.Bytes || rEnt.SHA256 != mSpec.SHA256 {
					return nil, model.NewArchiveVerificationError(
						fmt.Sprintf("media integrity mismatch between manifest and raw/manifest for %q", mediaMember),
					)
				}
			}
		}
	}

	return &VerifyResult{
		OK:                  true,
		Path:                bundlePath,
		BundleSHA256:        bundleSHA,
		BundleBytes:         bundleBytes,
		Schema:              manifest.Schema,
		ArchiveID:           manifest.ArchiveID,
		Agent:               manifest.Agent,
		RootSessionID:       manifest.RootSessionID,
		CanonicalTreeSHA256: manifest.CanonicalTreeSHA256,
		SessionCount:        len(manifest.Sessions),
		MemberCount:         len(manifest.Members),
		Deep:                deep,
		Manifest:            &manifest,
	}, nil
}

func readZipFileAll(zf *zip.File) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return data, nil
}

func isForbiddenTarType(tf byte) bool {
	switch tf {
	case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return true
	default:
		return false
	}
}

func verifyTarZstMember(
	zf *zip.File,
	tarMember, bundlePath string,
	expected map[string]RawManifestEntry,
	copyBuf []byte,
) error {
	rc, err := zf.Open()
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("cannot open %q in %s: %v", tarMember, bundlePath, err), err)
	}
	defer rc.Close()

	zsr, err := zstd.NewReader(rc)
	if err != nil {
		return model.NewArchiveCorruptError(fmt.Sprintf("Zstd init failed for %q in %s: %v", tarMember, bundlePath, err), err)
	}
	defer zsr.Close()

	tr := tar.NewReader(zsr)
	seenTar := make(map[string]struct{}, len(expected))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return model.NewArchiveCorruptError(fmt.Sprintf("failed decompressing/reading %q in %s: %v", tarMember, bundlePath, err), err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if isForbiddenTarType(hdr.Typeflag) {
			return model.NewArchiveCorruptError(fmt.Sprintf("forbidden non-regular tar entry %q in %q", hdr.Name, tarMember))
		}
		normName, err := SafeRelPath(hdr.Name)
		if err != nil {
			return model.NewArchiveCorruptError(fmt.Sprintf("unsafe tar member path in %q: %v", tarMember, err), err)
		}
		if _, dup := seenTar[normName]; dup {
			return model.NewArchiveCorruptError(fmt.Sprintf("duplicate tar member %q in %q", normName, tarMember))
		}
		seenTar[normName] = struct{}{}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		h := sha256.New()
		sz, err := io.CopyBuffer(h, tr, copyBuf)
		if err != nil {
			return model.NewArchiveCorruptError(fmt.Sprintf("failed reading tar entry %q in %q: %v", normName, tarMember, err), err)
		}
		exp, ok := expected[normName]
		if !ok {
			return model.NewArchiveVerificationError(fmt.Sprintf("unlisted tar member %q in %q", normName, tarMember))
		}
		if sz != exp.Size {
			return model.NewArchiveVerificationError(fmt.Sprintf("tar member size mismatch for %q in %q", normName, tarMember))
		}
		if hex.EncodeToString(h.Sum(nil)) != exp.SHA256 {
			return model.NewArchiveVerificationError(fmt.Sprintf("tar member SHA-256 mismatch for %q in %q", normName, tarMember))
		}
	}
	var missing []string
	for k := range expected {
		if _, ok := seenTar[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return model.NewArchiveVerificationError(fmt.Sprintf("missing tar entries in %q: %v", tarMember, missing))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Raw Layer Inspection, Artifact Access & Safe Extraction
// ---------------------------------------------------------------------------

func extractTarZstEntryBytes(zr *zip.Reader, tarMember, entryPath string, maxBytes int64) ([]byte, error) {
	target, err := SafeRelPath(entryPath)
	if err != nil {
		return nil, err
	}
	zf := findZipMember(zr, tarMember)
	if zf == nil {
		return nil, fmt.Errorf("tar member %q not found", tarMember)
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	zsr, err := zstd.NewReader(rc)
	if err != nil {
		return nil, err
	}
	defer zsr.Close()

	tr := tar.NewReader(zsr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("corrupt tar %q: %v", tarMember, err), err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if isForbiddenTarType(hdr.Typeflag) {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("forbidden non-regular tar entry %q in %q", hdr.Name, tarMember))
		}
		normName, err := SafeRelPath(hdr.Name)
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("unsafe tar entry path %q: %v", hdr.Name, err), err)
		}
		if normName == target {
			if maxBytes > 0 && hdr.Size > maxBytes {
				return nil, fmt.Errorf("entry %q (%d B) exceeds max_bytes (%d)", target, hdr.Size, maxBytes)
			}
			if maxBytes > 0 {
				limited := io.LimitReader(tr, maxBytes+1)
				data, err := io.ReadAll(limited)
				if err != nil {
					return nil, err
				}
				if int64(len(data)) > maxBytes {
					return nil, fmt.Errorf("entry %q exceeds max_bytes (%d)", target, maxBytes)
				}
				return data, nil
			}
			return io.ReadAll(tr)
		}
	}
	return nil, fmt.Errorf("%w: tar entry %q not found in %q", os.ErrNotExist, target, tarMember)
}

// ReadRawMemberEntry reads an entry from the raw layer of a `.sdx` bundle (for
// `raw_ref` lookups). Pass line <= 0 to return the whole entry, or line >= 1
// for a 1-indexed JSONL/text line.
func ReadRawMemberEntry(bundlePath, member, entryPath string, line int) (any, error) {
	normMember, err := SafeRelPath(member)
	if err != nil {
		return nil, err
	}
	zr, err := zip.OpenReader(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}
	defer zr.Close()

	var rawBytes []byte
	switch {
	case strings.HasSuffix(normMember, ".tar.zst"):
		if entryPath == "" {
			zf := findZipMember(&zr.Reader, normMember)
			if zf == nil {
				return nil, fmt.Errorf("%w: member %q not found", os.ErrNotExist, normMember)
			}
			rc, err := zf.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			zsr, err := zstd.NewReader(rc)
			if err != nil {
				return nil, err
			}
			defer zsr.Close()
			tr := tar.NewReader(zsr)
			var names []string
			for {
				hdr, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, err
				}
				if hdr.Typeflag == tar.TypeXGlobalHeader {
					continue
				}
				names = append(names, hdr.Name)
			}
			return names, nil
		}
		rawBytes, err = extractTarZstEntryBytes(&zr.Reader, normMember, entryPath, 0)
		if err != nil {
			return nil, err
		}
	case strings.HasSuffix(normMember, ".json"):
		data, err := readZipMemberBytes(&zr.Reader, normMember)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			return nil, err
		}
		return parsed, nil
	case strings.HasSuffix(normMember, ".zst"):
		comp, err := readZipMemberBytes(&zr.Reader, normMember)
		if err != nil {
			return nil, err
		}
		rawBytes, err = decompressZstdBytes(comp)
		if err != nil {
			return nil, err
		}
	default:
		return readZipMemberBytes(&zr.Reader, normMember)
	}

	if line >= 1 {
		lines := splitJSONLines(rawBytes)
		idx := line - 1
		if idx < 0 || idx >= len(lines) {
			return nil, fmt.Errorf("line %d out of range (1..%d)", line, len(lines))
		}
		targetLine := lines[idx]
		dec := json.NewDecoder(bytes.NewReader(targetLine))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			return parsed, nil
		}
		return string(targetLine), nil
	}

	if strings.HasSuffix(entryPath, ".json") {
		dec := json.NewDecoder(bytes.NewReader(rawBytes))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			return parsed, nil
		}
	}
	if utf8.Valid(rawBytes) {
		return string(rawBytes), nil
	}
	return rawBytes, nil
}

// ListArtifacts lists all non-symlink raw artifacts declared in `raw/manifest.json`.
func ListArtifacts(bundlePath string) ([]ArtifactInfo, error) {
	rm, err := ReadRawManifest(bundlePath)
	if err != nil {
		return nil, err
	}
	out := make([]ArtifactInfo, 0, len(rm.Entries))
	for _, entry := range rm.Entries {
		if entry.SymlinkTarget != nil {
			continue
		}
		cat := entry.Category
		if cat == "" {
			cat = "sidecar"
		}
		out = append(out, ArtifactInfo{
			Key:          entry.Relpath,
			Relpath:      entry.Relpath,
			Category:     cat,
			StoredMember: entry.StoredMember,
			Size:         entry.Size,
			SHA256:       entry.SHA256,
			MimeType:     MimeTypeForPath(entry.Relpath),
		})
	}
	return out, nil
}

// ReadArtifact reads a single raw artifact by relpath or stored_member key,
// returning `(bytes, mimeType, nil)`. If maxBytes <= 0, defaults to 20_000_000.
func ReadArtifact(bundlePath, artifactKey string, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = defaultArtifactMaxBytes
	}
	rm, err := ReadRawManifest(bundlePath)
	if err != nil {
		return nil, "", err
	}
	normKey, err := SafeRelPath(artifactKey)
	if err != nil {
		return nil, "", err
	}

	var matched *RawManifestEntry
	for i := range rm.Entries {
		if rm.Entries[i].Relpath == normKey || rm.Entries[i].StoredMember == normKey {
			matched = &rm.Entries[i]
			break
		}
	}
	if matched == nil {
		return nil, "", fmt.Errorf("%w: artifact %q not found in %s", os.ErrNotExist, artifactKey, bundlePath)
	}
	if matched.SymlinkTarget != nil {
		return nil, "", fmt.Errorf("artifact %q is a symlink metadata record", artifactKey)
	}
	if matched.Size > maxBytes {
		return nil, "", fmt.Errorf("artifact %q (%d B) exceeds max_bytes (%d)", artifactKey, matched.Size, maxBytes)
	}

	stored := matched.StoredMember
	relpath := matched.Relpath
	if relpath == "" {
		relpath = normKey
	}
	mimeType := MimeTypeForPath(relpath)

	zr, err := zip.OpenReader(bundlePath)
	if err != nil {
		return nil, "", model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}
	defer zr.Close()

	switch {
	case strings.HasSuffix(stored, ".tar.zst"):
		tarPath := matched.TarPath
		if tarPath == "" {
			tarPath = relpath
		}
		data, err := extractTarZstEntryBytes(&zr.Reader, stored, tarPath, maxBytes)
		if err != nil {
			return nil, "", err
		}
		return data, mimeType, nil

	case strings.HasPrefix(stored, "raw/native_db/") && strings.HasSuffix(stored, ".zst"):
		zf := findZipMember(&zr.Reader, stored)
		if zf == nil {
			return nil, "", model.NewArchiveCorruptError(fmt.Sprintf("missing native_db member %q in %s", stored, bundlePath))
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, "", err
		}
		defer rc.Close()
		zsr, err := zstd.NewReader(rc)
		if err != nil {
			return nil, "", err
		}
		defer zsr.Close()
		data, err := io.ReadAll(io.LimitReader(zsr, maxBytes+1))
		if err != nil {
			return nil, "", err
		}
		if int64(len(data)) > maxBytes {
			return nil, "", fmt.Errorf("artifact %q exceeds max_bytes (%d)", artifactKey, maxBytes)
		}
		return data, mimeType, nil

	default:
		zf := findZipMember(&zr.Reader, stored)
		if zf == nil {
			return nil, "", model.NewArchiveCorruptError(fmt.Sprintf("missing media member %q in %s", stored, bundlePath))
		}
		if int64(zf.UncompressedSize64) > maxBytes {
			return nil, "", fmt.Errorf("artifact %q (%d B) exceeds max_bytes (%d)", artifactKey, zf.UncompressedSize64, maxBytes)
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, "", err
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		if err != nil {
			return nil, "", err
		}
		if int64(len(data)) > maxBytes {
			return nil, "", fmt.Errorf("artifact %q exceeds max_bytes (%d)", artifactKey, maxBytes)
		}
		return data, mimeType, nil
	}
}

func safeExtractTarget(destRoot, relpath string) (string, error) {
	normRel, err := SafeRelPath(relpath)
	if err != nil {
		return "", model.NewArchiveCorruptError(fmt.Sprintf("unsafe extraction path: %v", err), err)
	}
	target := filepath.Clean(filepath.Join(destRoot, filepath.FromSlash(normRel)))
	rel, err := filepath.Rel(destRoot, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", model.NewArchiveCorruptError(fmt.Sprintf("path traversal blocked during extraction: %q -> %s", relpath, target))
	}
	return target, nil
}

// ExtractRawEntries safely extracts the Layer 2 raw tree into destDir, verifying
// SHA-256 of every extracted file against `raw/manifest.json` and refusing any
// symlink, hardlink, device, FIFO, or path traversal.
func ExtractRawEntries(bundlePath, destDir string) (*ExtractResult, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	destRoot, err := filepath.Abs(destDir)
	if err != nil {
		return nil, err
	}
	if eval, err := filepath.EvalSymlinks(destRoot); err == nil {
		destRoot = eval
	}

	rawManifest, err := ReadRawManifest(bundlePath)
	if err != nil {
		return nil, err
	}

	tarExpected := map[string]map[string]RawManifestEntry{
		"raw/transcripts.tar.zst": {},
		"raw/sidecars.tar.zst":    {},
	}
	var mediaEntries, dbEntries []RawManifestEntry
	symlinksSkipped := make([]SkippedSymlink, 0)

	for _, ent := range rawManifest.Entries {
		normRel, err := SafeRelPath(ent.Relpath)
		if err != nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("unsafe relpath in raw/manifest.json: %v", err), err)
		}
		if ent.SymlinkTarget != nil {
			symlinksSkipped = append(symlinksSkipped, SkippedSymlink{
				Relpath:       normRel,
				SymlinkTarget: *ent.SymlinkTarget,
				Category:      ent.Category,
			})
			continue
		}
		stored := ent.StoredMember
		if tarMap, isTar := tarExpected[stored]; isTar {
			tp := ent.TarPath
			if tp == "" {
				tp = normRel
			}
			tarMap[tp] = ent
		} else if strings.HasPrefix(stored, "raw/native_db/") {
			dbEntries = append(dbEntries, ent)
		} else if strings.HasPrefix(stored, "raw/media/") {
			mediaEntries = append(mediaEntries, ent)
		}
	}

	zr, err := zip.OpenReader(bundlePath)
	if err != nil {
		return nil, model.NewArchiveCorruptError(fmt.Sprintf("cannot open bundle %s: %v", bundlePath, err), err)
	}
	defer zr.Close()

	extractedFiles := make([]string, 0)
	var totalBytes int64
	copyBuf := make([]byte, defaultChunkSize)

	// 1. Extract tar.zst archives
	for _, tarMember := range []string{"raw/transcripts.tar.zst", "raw/sidecars.tar.zst"} {
		zf := findZipMember(&zr.Reader, tarMember)
		if zf == nil {
			continue
		}
		if err := func() error {
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			zsr, err := zstd.NewReader(rc)
			if err != nil {
				return model.NewArchiveCorruptError(fmt.Sprintf("corrupt zstd in %q: %v", tarMember, err), err)
			}
			defer zsr.Close()
			tr := tar.NewReader(zsr)
			for {
				hdr, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return model.NewArchiveCorruptError(fmt.Sprintf("corrupt tar in %q: %v", tarMember, err), err)
				}
				if hdr.Typeflag == tar.TypeXGlobalHeader {
					continue
				}
				if isForbiddenTarType(hdr.Typeflag) {
					return model.NewArchiveCorruptError(fmt.Sprintf("refusing to extract non-regular tar entry %q", hdr.Name))
				}
				if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
					continue
				}
				normName, err := SafeRelPath(hdr.Name)
				if err != nil {
					return model.NewArchiveCorruptError(fmt.Sprintf("unsafe tar path %q: %v", hdr.Name, err), err)
				}
				target, err := safeExtractTarget(destRoot, normName)
				if err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					return err
				}
				outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
				if err != nil {
					return err
				}
				h := sha256.New()
				sz, copyErr := io.CopyBuffer(io.MultiWriter(outF, h), tr, copyBuf)
				closeErr := outF.Close()
				if copyErr != nil {
					return copyErr
				}
				if closeErr != nil {
					return closeErr
				}
				if exp, ok := tarExpected[tarMember][normName]; ok && exp.SHA256 != "" {
					if hex.EncodeToString(h.Sum(nil)) != exp.SHA256 {
						return model.NewArchiveVerificationError(fmt.Sprintf("checksum mismatch extracting %q", normName))
					}
				}
				extractedFiles = append(extractedFiles, normName)
				totalBytes += sz
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	// 2. Extract media blobs back to their original relpaths
	for _, ent := range mediaEntries {
		normRel, err := SafeRelPath(ent.Relpath)
		if err != nil {
			return nil, model.NewArchiveCorruptError(err.Error(), err)
		}
		target, err := safeExtractTarget(destRoot, normRel)
		if err != nil {
			return nil, err
		}
		zf := findZipMember(&zr.Reader, ent.StoredMember)
		if zf == nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("missing media member %q", ent.StoredMember))
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		if err := func() error {
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			h := sha256.New()
			sz, copyErr := io.CopyBuffer(io.MultiWriter(outF, h), rc, copyBuf)
			closeErr := outF.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if ent.SHA256 != "" && hex.EncodeToString(h.Sum(nil)) != ent.SHA256 {
				return model.NewArchiveVerificationError(fmt.Sprintf("checksum mismatch extracting media %q", normRel))
			}
			extractedFiles = append(extractedFiles, normRel)
			totalBytes += sz
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	// 3. Extract native_db blobs back to their original relpaths
	for _, ent := range dbEntries {
		normRel, err := SafeRelPath(ent.Relpath)
		if err != nil {
			return nil, model.NewArchiveCorruptError(err.Error(), err)
		}
		target, err := safeExtractTarget(destRoot, normRel)
		if err != nil {
			return nil, err
		}
		zf := findZipMember(&zr.Reader, ent.StoredMember)
		if zf == nil {
			return nil, model.NewArchiveCorruptError(fmt.Sprintf("missing native_db member %q", ent.StoredMember))
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		if err := func() error {
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			zsr, err := zstd.NewReader(rc)
			if err != nil {
				return model.NewArchiveCorruptError(fmt.Sprintf("corrupt zstd in %q: %v", ent.StoredMember, err), err)
			}
			defer zsr.Close()
			outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			h := sha256.New()
			sz, copyErr := io.CopyBuffer(io.MultiWriter(outF, h), zsr, copyBuf)
			closeErr := outF.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if ent.SHA256 != "" && hex.EncodeToString(h.Sum(nil)) != ent.SHA256 {
				return model.NewArchiveVerificationError(fmt.Sprintf("checksum mismatch extracting native_db %q", normRel))
			}
			extractedFiles = append(extractedFiles, normRel)
			totalBytes += sz
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	sort.Strings(extractedFiles)
	restoreSpec := rawManifest.RestoreSpec
	if restoreSpec == nil {
		restoreSpec = map[string]any{}
	}
	return &ExtractResult{
		DestDir:         destRoot,
		ExtractedFiles:  extractedFiles,
		ExtractedCount:  len(extractedFiles),
		ExtractedBytes:  totalBytes,
		SymlinksSkipped: symlinksSkipped,
		RestoreSpec:     restoreSpec,
		RawManifest:     rawManifest,
	}, nil
}
