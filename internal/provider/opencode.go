package provider

// OpenCodeProvider reads OpenCode SQLite sessions
// (~/.local/share/opencode/opencode.db).
type OpenCodeProvider struct {
	SQLiteProvider
}

// NewOpenCodeProvider constructs an OpenCode provider pointing at dbPath (or
// the default OpenCode database path when empty).
func NewOpenCodeProvider(dbPath, cacheDir string, opts ...Options) *OpenCodeProvider {
	if dbPath == "" {
		var o Options
		if len(opts) > 0 {
			o = opts[0]
		}
		dbPath = DefaultProviderPaths(o)["opencode"]
	}
	return &OpenCodeProvider{
		SQLiteProvider: SQLiteProvider{
			agent:    "opencode",
			dbPath:   dbPath,
			cacheDir: cacheDir,
			isSubagentFn: func(row sqliteSessionRow) bool {
				return row.parentID != ""
			},
		},
	}
}
