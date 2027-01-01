package provider

import "strings"

// ZCodeProvider reads ZCode SQLite sessions (~/.zcode/cli/db/db.sqlite).
type ZCodeProvider struct {
	SQLiteProvider
}

// NewZCodeProvider constructs a ZCode provider pointing at dbPath (or the
// default ZCode database path when empty).
func NewZCodeProvider(dbPath, cacheDir string, opts ...Options) *ZCodeProvider {
	if dbPath == "" {
		var o Options
		if len(opts) > 0 {
			o = opts[0]
		}
		dbPath = DefaultProviderPaths(o)["zcode"]
	}
	return &ZCodeProvider{
		SQLiteProvider: SQLiteProvider{
			agent:    "zcode",
			dbPath:   dbPath,
			cacheDir: cacheDir,
			isSubagentFn: func(row sqliteSessionRow) bool {
				if strings.HasPrefix(row.id, "sess_subagent") {
					return true
				}
				return row.taskType == "subagent_child"
			},
			sessionFilterSQL: func(cols map[string]bool) string {
				if cols["time_deleted"] {
					return "time_deleted IS NULL"
				}
				return ""
			},
		},
	}
}
