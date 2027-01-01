package collectors

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/windviki/sessiondex/internal/config"
)

// ArchiverFactory constructs an AgentArchiver bound to cfg.
type ArchiverFactory func(*config.Config) AgentArchiver

var (
	registryMu       sync.RWMutex
	archiverRegistry = make(map[string]ArchiverFactory)

	canonicalAgentOrder = []string{
		"claude",
		"qoder",
		"kimi",
		"dsh",
		"zcode",
		"opencode",
		"antigravity",
		"copilot",
	}
)

// RegisterArchiver registers a factory for agent (called from init() in each
// collector implementation file: jsonl_agents.go, sqlite_agents.go, ide_agents.go).
func RegisterArchiver(agent string, factory func(*config.Config) AgentArchiver) {
	key := strings.ToLower(strings.TrimSpace(agent))
	if key == "" || factory == nil {
		return
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	archiverRegistry[key] = factory
}

// RegisteredAgents returns all registered agent names in deterministic order.
func RegisteredAgents() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()

	seen := make(map[string]bool, len(archiverRegistry))
	out := make([]string, 0, len(archiverRegistry))
	for _, a := range canonicalAgentOrder {
		if _, ok := archiverRegistry[a]; ok {
			out = append(out, a)
			seen[a] = true
		}
	}
	var extras []string
	for k := range archiverRegistry {
		if !seen[k] {
			extras = append(extras, k)
		}
	}
	sort.Strings(extras)
	out = append(out, extras...)
	return out
}

// GetArchiver instantiates the registered AgentArchiver for agent.
func GetArchiver(cfg *config.Config, agent string) (AgentArchiver, error) {
	key := strings.ToLower(strings.TrimSpace(agent))
	registryMu.RLock()
	factory, ok := archiverRegistry[key]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown archiver agent: %q", agent)
	}
	return factory(cfg), nil
}

// AllArchivers instantiates all registered archivers (when agents is empty) or
// the specifically requested agents in order.
func AllArchivers(cfg *config.Config, agents ...string) ([]AgentArchiver, error) {
	if len(agents) == 0 {
		names := RegisteredAgents()
		out := make([]AgentArchiver, 0, len(names))
		for _, name := range names {
			a, err := GetArchiver(cfg, name)
			if err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		return out, nil
	}
	out := make([]AgentArchiver, 0, len(agents))
	seen := make(map[string]bool, len(agents))
	for _, raw := range agents {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		a, err := GetArchiver(cfg, key)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}
