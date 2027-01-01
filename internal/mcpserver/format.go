// Package mcpserver exposes sessiondex as Model Context Protocol (MCP) tools
// over stdio (`sessiondex mcp`) and Streamable HTTP (mounted at `/mcp` in
// `sessiondex serve`) using the official Go MCP SDK.
package mcpserver

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

// Instructions is the exact MCP server instruction text sent to clients during
// initialization (matching src/sessiondex/mcp_server.py _INSTRUCTIONS).
const Instructions = "Search, read, and export local AI coding-agent session histories " +
	"(claude/zcode/kimi/dsh/qoder/opencode/antigravity/copilot).\n" +
	"Typical flow: search_sessions (or list_sessions to locate a conversation) -> " +
	"read_session. When the user gives a session id, pass it straight to read_session " +
	"(omit agent; an id that is not indexed yet triggers one automatic rescan). " +
	"For a long session start with read_session(format='outline'), then read just the " +
	"turns you need with start=/end=, around_message_id=, or tail=.\n" +
	"Zero-hit searches report per-term term_hits and the index age; call refresh_index " +
	"when the hint says the index is stale (it returns within seconds). ensure_service " +
	"is only for the Web UI / HTTP API / background auto-scanning - the search and read " +
	"tools work without it."

// HiddenAliases maps legacy tool names to their canonical target so older
// skills remain callable via tools/call without polluting tools/list.
var HiddenAliases = map[string]string{
	"export_session":       "read_session",
	"get_session_messages": "read_session",
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func marshalIndentNoEscape(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// FormatJSON formats agent-facing JSON with exact parity to Python mcp_server._dumps:
//   - Payloads <= 1800 runes stay compact on one line.
//   - Larger objects carrying a non-empty list (preferring "items", else the
//     longest list value) emit one row per line so line-truncating MCP clients
//     keep whole rows while preserving a single valid JSON document.
//   - HTML characters (<, >, &) are NOT escaped.
func FormatJSON(obj any) string {
	inlineBytes, err := marshalNoEscape(obj)
	if err != nil {
		b, _ := marshalNoEscape(map[string]string{"error": err.Error()})
		return string(b)
	}
	inline := string(inlineBytes)
	if len([]rune(inline)) <= 1800 {
		return inline
	}

	// Normalize structs/custom-marshaled values into generic map/slice for
	// deterministic one-row-per-line formatting.
	var generic any
	if err := json.Unmarshal(inlineBytes, &generic); err != nil {
		return inline
	}

	switch val := generic.(type) {
	case map[string]any:
		var listKeys []string
		for k, v := range val {
			if arr, ok := v.([]any); ok && len(arr) > 0 {
				listKeys = append(listKeys, k)
			}
		}
		if len(listKeys) > 0 {
			sort.Strings(listKeys)
			chosen := ""
			for _, k := range listKeys {
				if k == "items" {
					chosen = "items"
					break
				}
			}
			if chosen == "" {
				bestLen := -1
				for _, k := range listKeys {
					b, _ := marshalNoEscape(val[k])
					if len(b) > bestLen {
						bestLen = len(b)
						chosen = k
					}
				}
			}

			head := make(map[string]any, len(val)-1)
			for k, v := range val {
				if k != chosen {
					head[k] = v
				}
			}
			headBytes, _ := marshalNoEscape(head)
			prefix := string(headBytes)
			if len(prefix) > 0 && prefix[len(prefix)-1] == '}' {
				prefix = prefix[:len(prefix)-1]
			}
			sep := ", "
			if strings.HasSuffix(prefix, "{") {
				sep = ""
			}
			arr := val[chosen].([]any)
			rows := make([]string, len(arr))
			for i, item := range arr {
				rb, _ := marshalNoEscape(item)
				rows[i] = string(rb)
			}
			keyBytes, _ := marshalNoEscape(chosen)
			return prefix + sep + string(keyBytes) + ": [\n" + strings.Join(rows, ",\n") + "\n]}"
		}
	case []any:
		if len(val) > 0 {
			rows := make([]string, len(val))
			for i, item := range val {
				rb, _ := marshalNoEscape(item)
				rows[i] = string(rb)
			}
			return "[\n" + strings.Join(rows, ",\n") + "\n]"
		}
	default:
		_ = reflect.TypeOf(generic)
	}

	indented, err := marshalIndentNoEscape(generic, " ")
	if err != nil {
		return inline
	}
	return string(indented)
}
