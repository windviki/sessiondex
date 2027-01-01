package provider

// ClaudeProvider reads Claude Code JSONL transcripts under ~/.claude/projects.
type ClaudeProvider struct {
	ClaudeStyleProvider
}

// NewClaudeProvider constructs a Claude Code provider rooted at root (or the
// default Claude storage path when root is empty).
func NewClaudeProvider(root string, opts ...Options) *ClaudeProvider {
	if root == "" {
		var o Options
		if len(opts) > 0 {
			o = opts[0]
		}
		root = DefaultProviderPaths(o)["claude"]
	}
	return &ClaudeProvider{
		ClaudeStyleProvider: ClaudeStyleProvider{
			agent:            "claude",
			root:             root,
			includeSubagents: true,
		},
	}
}
