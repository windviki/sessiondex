package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/search"
)

var (
	markTagRe  = regexp.MustCompile(`</?mark>`)
	durationRe = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*(s|sec|secs|m|min|mins|h|hr|hrs|d|day|days|w|wk|wks|week|weeks|mo|month|months|y|yr|yrs|year|years)?\s*$`)
	sizeRe     = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*(b|k|kb|kib|m|mb|mib|g|gb|gib|t|tb|tib)?\s*$`)
)

// ParseDurationDays parses a human duration such as "30d", "12h", "2w", "90d", "6mo"
// into days (matching Python cli._parse_duration_days).
func ParseDurationDays(raw string) (float64, error) {
	m := durationRe.FindStringSubmatch(raw)
	if m == nil {
		return 0, fmt.Errorf("invalid duration %q; expected e.g. 30d, 12h, 2w, 90d, 6mo", raw)
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	unit := strings.ToLower(m[2])
	if unit == "" {
		unit = "d"
	}
	switch unit {
	case "s", "sec", "secs":
		return val / 86400.0, nil
	case "m", "min", "mins":
		return val / 1440.0, nil
	case "h", "hr", "hrs":
		return val / 24.0, nil
	case "d", "day", "days":
		return val, nil
	case "w", "wk", "wks", "week", "weeks":
		return val * 7.0, nil
	case "mo", "month", "months":
		return val * 30.0, nil
	case "y", "yr", "yrs", "year", "years":
		return val * 365.0, nil
	default:
		return 0, fmt.Errorf("unsupported duration unit in %q", raw)
	}
}

// ParseSizeBytes parses a human byte size such as "10M", "500K", "1.5G", "4096"
// into bytes (matching Python cli._parse_size_bytes).
func ParseSizeBytes(raw string) (int64, error) {
	m := sizeRe.FindStringSubmatch(raw)
	if m == nil {
		return 0, fmt.Errorf("invalid size %q; expected e.g. 500K, 10M, 1G, 4096", raw)
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", raw, err)
	}
	unit := strings.ToLower(m[2])
	if unit == "" {
		unit = "b"
	}
	var mult float64
	switch unit {
	case "b":
		mult = 1
	case "k", "kb", "kib":
		mult = 1024
	case "m", "mb", "mib":
		mult = 1024 * 1024
	case "g", "gb", "gib":
		mult = 1024 * 1024 * 1024
	case "t", "tb", "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("invalid size %q", raw)
	}
	return int64(val * mult), nil
}

// -- ANSI Styling & Output Helpers -------------------------------------------

func (a *App) useColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	if a.IsTTY == nil {
		return false
	}
	return a.IsTTY(w)
}

func (a *App) colorize(w io.Writer, code, s string) string {
	if !a.useColor(w) || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (a *App) styleOK(s string) string      { return a.colorize(a.Stdout, "32", s) }
func (a *App) styleWarnOut(s string) string { return a.colorize(a.Stdout, "33", s) }
func (a *App) styleDim(s string) string     { return a.colorize(a.Stdout, "2", s) }
func (a *App) styleBold(s string) string    { return a.colorize(a.Stdout, "1", s) }
func (a *App) styleCyan(s string) string    { return a.colorize(a.Stdout, "36", s) }
func (a *App) styleBlue(s string) string    { return a.colorize(a.Stdout, "34", s) }
func (a *App) styleMagenta(s string) string { return a.colorize(a.Stdout, "35", s) }
func (a *App) styleRedOut(s string) string  { return a.colorize(a.Stdout, "1;31", s) }

func (a *App) styleErr(s string) string     { return a.colorize(a.Stderr, "31", s) }
func (a *App) styleBoldErr(s string) string { return a.colorize(a.Stderr, "1;31", s) }
func (a *App) styleWarn(s string) string    { return a.colorize(a.Stderr, "33", s) }
func (a *App) styleDimErr(s string) string  { return a.colorize(a.Stderr, "2", s) }

func (a *App) outf(format string, args ...any) {
	fmt.Fprintf(a.Stdout, format, args...)
}

func (a *App) errf(format string, args ...any) {
	fmt.Fprintf(a.Stderr, format, args...)
}

// writeJSON emits clean UTF-8 indented JSON with SetEscapeHTML(false) so
// snippets containing `<mark>` are never mangled into `\u003cmark\u003e`.
func (a *App) writeJSON(v any) error {
	enc := json.NewEncoder(a.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// -- Value Formatting Helpers ------------------------------------------------

func fmtBytes(n int64) string {
	v := float64(n)
	if v < 0 {
		v = 0
	}
	if v < 1024 {
		return fmt.Sprintf("%d B", int64(v))
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	for _, u := range units {
		v /= 1024.0
		if v < 1024.0 || u == "TiB" {
			return fmt.Sprintf("%.1f %s", v, u)
		}
	}
	return fmt.Sprintf("%.1f TiB", v)
}

func fmtTSMs(tsMs int64) string {
	if tsMs <= 0 {
		return "-"
	}
	return time.UnixMilli(tsMs).In(time.Local).Format("2006-01-02 15:04")
}

func fmtISOPrefix(iso *string) string {
	if iso == nil || *iso == "" {
		return ""
	}
	s := *iso
	if len(s) > 19 {
		return s[:19]
	}
	return s
}

func fmtTok(n int) string {
	if n <= 0 {
		return "-"
	}
	if n >= 1_000_000 {
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000.0)
	}
	if n >= 10_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1_000.0)
	}
	if n >= 1_000 {
		return fmt.Sprintf("%.2fk", float64(n)/1_000.0)
	}
	return strconv.Itoa(n)
}

func fmtPct(rate *float64) string {
	if rate == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", (*rate)*100.0)
}

func fmtPctFloat(rate float64) string {
	return fmt.Sprintf("%.0f%%", rate*100.0)
}

func fmtCost(cost *float64) string {
	if cost == nil || *cost <= 0 {
		return "-"
	}
	if *cost < 1 {
		return fmt.Sprintf("$%.4f", *cost)
	}
	return fmt.Sprintf("$%.2f", *cost)
}

func fmtIntWithCommas(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func stripMark(s string) string {
	return markTagRe.ReplaceAllString(s, "")
}

func tailRunes(s string, maxLen int) string {
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	return string(rs[len(rs)-maxLen:])
}

func ellipsizeRunes(s string, maxLen int) string {
	if maxLen <= 0 {
		return s
	}
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	if maxLen == 1 {
		return "…"
	}
	return string(rs[:maxLen-1]) + "…"
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

// splitCSV flattens repeatable and comma-separated CLI flag values.
func splitCSV(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	var out []string
	for _, raw := range values {
		for _, item := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (a *App) parseDates(dateFrom, dateTo string) (*int64, *int64, error) {
	var tsFrom, tsTo *int64
	if strings.TrimSpace(dateFrom) != "" {
		v, err := search.ParseDate(dateFrom, false)
		if err != nil {
			a.errf("%s\n", a.styleErr(err.Error()))
			return nil, nil, exitErr(2)
		}
		tsFrom = v
	}
	if strings.TrimSpace(dateTo) != "" {
		v, err := search.ParseDate(dateTo, true)
		if err != nil {
			a.errf("%s\n", a.styleErr(err.Error()))
			return nil, nil, exitErr(2)
		}
		tsTo = v
	}
	return tsFrom, tsTo, nil
}

// triStateBool resolves paired flags such as --subagent/--main-only or --web/--no-web.
func triStateBool(cmd *cobra.Command, posName, negName string) (*bool, error) {
	posChanged := cmd.Flags().Changed(posName)
	negChanged := cmd.Flags().Changed(negName)
	if posChanged && negChanged {
		return nil, fmt.Errorf("cannot specify both --%s and --%s", posName, negName)
	}
	if posChanged {
		v, err := cmd.Flags().GetBool(posName)
		if err != nil {
			return nil, err
		}
		return &v, nil
	}
	if negChanged {
		v, err := cmd.Flags().GetBool(negName)
		if err != nil {
			return nil, err
		}
		inv := !v
		return &inv, nil
	}
	return nil, nil
}

// -- Clean Table & Panel Rendering -------------------------------------------

type colSpec struct {
	header string
	right  bool
	maxW   int
}

type termTable struct {
	title string
	cols  []colSpec
	rows  [][]string
}

func newTable(title string, cols ...colSpec) *termTable {
	return &termTable{title: title, cols: cols}
}

func (t *termTable) addRow(cells ...string) {
	row := make([]string, len(t.cols))
	for i := range t.cols {
		if i < len(cells) {
			row[i] = cells[i]
		}
	}
	t.rows = append(t.rows, row)
}

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func visibleLen(s string) int {
	plain := ansiEscapeRe.ReplaceAllString(s, "")
	return utf8.RuneCountInString(plain)
}

func padCell(s string, width int, right bool) string {
	vlen := visibleLen(s)
	if vlen >= width {
		return s
	}
	pad := strings.Repeat(" ", width-vlen)
	if right {
		return pad + s
	}
	return s + pad
}

func (t *termTable) render(a *App, w io.Writer) {
	if t.title != "" {
		fmt.Fprintf(w, "%s\n", a.colorize(w, "1", t.title))
	}
	if len(t.cols) == 0 {
		return
	}
	widths := make([]int, len(t.cols))
	for i, c := range t.cols {
		widths[i] = visibleLen(c.header)
	}
	for _, r := range t.rows {
		for i, cell := range r {
			vl := visibleLen(cell)
			if t.cols[i].maxW > 0 && vl > t.cols[i].maxW {
				vl = t.cols[i].maxW
			}
			if vl > widths[i] {
				widths[i] = vl
			}
		}
	}

	// Header row
	hdrParts := make([]string, len(t.cols))
	sepParts := make([]string, len(t.cols))
	for i, c := range t.cols {
		hdrParts[i] = a.colorize(w, "1", padCell(c.header, widths[i], c.right))
		sepParts[i] = strings.Repeat("-", widths[i])
	}
	fmt.Fprintf(w, "%s\n", strings.Join(hdrParts, "  "))
	fmt.Fprintf(w, "%s\n", a.colorize(w, "2", strings.Join(sepParts, "  ")))

	for _, r := range t.rows {
		parts := make([]string, len(t.cols))
		for i, c := range t.cols {
			cell := r[i]
			if c.maxW > 0 && visibleLen(cell) > c.maxW && !strings.Contains(cell, "\x1b[") {
				cell = ellipsizeRunes(cell, c.maxW)
			}
			parts[i] = padCell(cell, widths[i], c.right)
		}
		fmt.Fprintf(w, "%s\n", strings.Join(parts, "  "))
	}
}

// -- Interactive Confirmation & Archive Helpers ------------------------------

func (a *App) confirmDestructive(prompt string, yes bool) error {
	if yes {
		return nil
	}
	if a.Stdin == nil || a.IsStdinTTY == nil || !a.IsStdinTTY(a.Stdin) {
		a.errf("%s\n", a.styleErr("refusing destructive operation in non-interactive mode; re-run with --yes to confirm"))
		return exitErr(2)
	}
	a.errf("%s [y/N]: ", prompt)
	rd := bufio.NewReader(a.Stdin)
	line, err := rd.ReadString('\n')
	if err != nil && len(line) == 0 {
		a.errf("%s\n", a.styleWarn("aborted"))
		return exitErr(1)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		a.errf("%s\n", a.styleWarn("aborted"))
		return exitErr(1)
	}
	return nil
}

func (a *App) printOfflineError(exc *model.ArchiveOfflineError, idx *index.Index) {
	mountID := exc.MountID
	label := exc.Label
	rootPath := exc.RootPath
	if idx != nil && mountID != "" && (rootPath == "" || label == "" || label == mountID) {
		if mrow, err := idx.GetArchiveMount(mountID); err == nil && mrow != nil {
			if rootPath == "" && mrow.RootPath != "" {
				rootPath = mrow.RootPath
			}
			if (label == "" || label == mountID) && mrow.Label != "" {
				label = mrow.Label
			}
		}
	}
	desc := label
	if desc == "" {
		desc = mountID
	}
	if desc == "" {
		desc = "unknown"
	}
	midDisp := mountID
	if midDisp == "" {
		midDisp = "-"
	}
	pathDisp := rootPath
	if pathDisp == "" {
		pathDisp = "-"
	}
	a.errf("%s %s (mount_id=%s, path=%s)\n",
		a.styleErr("archive mount offline:"), desc, midDisp, pathDisp)
	a.errf("%s\n", a.styleWarn(exc.Error()))
}

func walkSDXBundles(root string) []string {
	var out []string
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return out
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == ".staging" || name == "transfers") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".sdx") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func normMountPath(p string) string {
	exp := config.ExpandPath(p)
	if abs, err := filepath.Abs(exp); err == nil {
		exp = abs
	}
	if eval, err := filepath.EvalSymlinks(exp); err == nil {
		return eval
	}
	return filepath.Clean(exp)
}

type archiveMountSummary struct {
	MountID     string `json:"mount_id"`
	Label       string `json:"label"`
	RootPath    string `json:"root_path"`
	Removable   bool   `json:"removable"`
	Primary     bool   `json:"primary"`
	Online      bool   `json:"online"`
	LastSeenTS  int64  `json:"last_seen_ts"`
	Sessions    int    `json:"sessions"`
	Bundles     int    `json:"bundles"`
	BundleBytes int64  `json:"bundle_bytes"`
}

func collectArchiveMountsSummary(cfg *config.Config, idx *index.Index) []archiveMountSummary {
	var dbMounts []index.ArchiveMountRow
	if idx != nil {
		if rows, err := idx.ListArchiveMounts(); err == nil {
			dbMounts = rows
		}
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
	rows := make([]archiveMountSummary, 0)

	for _, probed := range cfg.ResolvedArchiveMounts() {
		dbRow, hasDB := dbByID[probed.MountID]
		if !hasDB && !probed.Online {
			if cand, ok := dbByPath[normMountPath(probed.RootPath)]; ok && !seenDBIDs[cand.MountID] {
				dbRow = cand
				hasDB = true
			}
		}
		effID := probed.MountID
		if hasDB && !probed.Online {
			effID = dbRow.MountID
		}
		effLabel := probed.Label
		if !probed.Online && hasDB && dbRow.Label != "" {
			effLabel = dbRow.Label
		}
		if hasDB {
			seenDBIDs[dbRow.MountID] = true
		}

		bundlesCount := 0
		var bundleBytes int64
		if probed.Online {
			for _, bp := range walkSDXBundles(probed.RootPath) {
				bundlesCount++
				if st, err := os.Stat(bp); err == nil {
					bundleBytes += st.Size()
				}
			}
		}

		var lastSeen int64
		var sessCount int
		if hasDB {
			lastSeen = dbRow.LastSeenTS
			sessCount = dbRow.Sessions
		}
		rows = append(rows, archiveMountSummary{
			MountID:     effID,
			Label:       effLabel,
			RootPath:    probed.RootPath,
			Removable:   probed.Removable,
			Primary:     probed.Primary,
			Online:      probed.Online,
			LastSeenTS:  lastSeen,
			Sessions:    sessCount,
			Bundles:     bundlesCount,
			BundleBytes: bundleBytes,
		})
	}

	for _, dbRow := range dbMounts {
		if seenDBIDs[dbRow.MountID] {
			continue
		}
		rows = append(rows, archiveMountSummary{
			MountID:     dbRow.MountID,
			Label:       dbRow.Label,
			RootPath:    dbRow.RootPath,
			Removable:   dbRow.Removable,
			Primary:     false,
			Online:      false,
			LastSeenTS:  dbRow.LastSeenTS,
			Sessions:    dbRow.Sessions,
			Bundles:     0,
			BundleBytes: 0,
		})
	}

	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Primary != b.Primary {
			return a.Primary
		}
		if a.Online != b.Online {
			return a.Online
		}
		if a.Removable != b.Removable {
			return !a.Removable
		}
		return a.MountID < b.MountID
	})
	return rows
}

func cfgWithArchiveDir(cfg *config.Config, archiveDir string) *config.Config {
	if normMountPath(archiveDir) == normMountPath(cfg.EffectiveArchiveDir()) {
		return cfg
	}
	cp := cfg.Clone()
	cp.ArchiveDir = archiveDir
	return cp
}
