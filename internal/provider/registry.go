package provider

import (
	"fmt"

	"github.com/windviki/sessiondex/internal/model"
)

// GetProvider builds a single provider adapter by canonical agent name
// regardless of whether its storage root currently exists on disk.
func GetProvider(opts Options, agent string) (Provider, error) {
	paths := DefaultProviderPaths(opts)
	cacheDir := opts.CacheDir
	if cacheDir != "" {
		cacheDir = opts.expandPath(cacheDir)
	}

	switch agent {
	case "claude":
		return NewClaudeProvider(paths["claude"], opts), nil
	case "zcode":
		return NewZCodeProvider(paths["zcode"], cacheDir, opts), nil
	case "kimi":
		return NewKimiProvider(paths["kimi"], opts), nil
	case "dsh":
		return NewDSHProvider(paths["dsh"], opts), nil
	case "qoder":
		return NewQoderProvider(paths["qoder"], opts), nil
	case "opencode":
		return NewOpenCodeProvider(paths["opencode"], cacheDir, opts), nil
	case "antigravity":
		return NewAntigravityProvider(paths["antigravity"], cacheDir, opts), nil
	case "copilot":
		return NewCopilotProvider(paths["copilot"], opts), nil
	default:
		return nil, fmt.Errorf("unknown agent: %s", agent)
	}
}

// BuildProviders instantiates providers for every supported agent whose storage
// exists on disk. If only is non-empty, only the named agents are considered.
func BuildProviders(opts Options, only ...string) map[string]Provider {
	var filter map[string]bool
	if len(only) > 0 {
		filter = make(map[string]bool, len(only))
		for _, a := range only {
			filter[a] = true
		}
	}

	out := make(map[string]Provider)
	for _, agent := range model.Agents {
		if filter != nil && !filter[agent] {
			continue
		}
		p, err := GetProvider(opts, agent)
		if err != nil {
			continue
		}
		if !p.HasStorage() {
			continue
		}
		out[agent] = p
	}
	return out
}
