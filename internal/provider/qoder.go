package provider

// QoderProvider reads Qoder JSONL transcripts under ~/.qoder-cn/projects,
// including flat, nested, and cross-worktree subagent transcripts.
type QoderProvider struct {
	ClaudeStyleProvider
}

// NewQoderProvider constructs a Qoder provider rooted at root (or the default
// Qoder storage path when root is empty).
func NewQoderProvider(root string, opts ...Options) *QoderProvider {
	if root == "" {
		var o Options
		if len(opts) > 0 {
			o = opts[0]
		}
		root = DefaultProviderPaths(o)["qoder"]
	}
	return &QoderProvider{
		ClaudeStyleProvider: ClaudeStyleProvider{
			agent:            "qoder",
			root:             root,
			includeSubagents: true,
		},
	}
}
