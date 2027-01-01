package model

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Supported Locator.Kind values across all providers and archive bundles.
const (
	LocatorKindJSONL         = "jsonl"
	LocatorKindJSONLZst      = "jsonl_zst"
	LocatorKindSQLite        = "sqlite"
	LocatorKindCopilotChat   = "copilot_chat"
	LocatorKindCopilotEvents = "copilot_events"
	LocatorKindSDX           = "sdx"
)

// Locator addresses the original raw record for a normalized MessageRecord so
// full content can be read on demand from live agent storage or .sdx archives.
type Locator struct {
	Kind string `json:"kind,omitempty"`

	// jsonl, jsonl_zst, copilot_events, copilot_chat
	Path string `json:"path,omitempty"`
	Line int    `json:"line,omitempty"`

	// sqlite (zcode, opencode)
	Agent     string `json:"agent,omitempty"`
	DB        string `json:"db,omitempty"`
	MessageID string `json:"message_id,omitempty"`

	// copilot_chat
	RequestIndex int    `json:"request_index,omitempty"`
	Role         string `json:"role,omitempty"`

	// sdx (.sdx lossless archive bundle)
	MountID     string `json:"mount_id,omitempty"`
	Relpath     string `json:"relpath,omitempty"`
	SessionIdx  int    `json:"session_idx,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	Seq         int    `json:"seq,omitempty"`
	Frame       int    `json:"frame,omitempty"`
	LineInFrame int    `json:"line_in_frame,omitempty"`

	// Extra preserves any additional unrecognized JSON keys for forward compatibility.
	Extra map[string]any `json:"-"`
}

// NewJSONLLocator constructs a "jsonl" locator.
func NewJSONLLocator(path string, line int) Locator {
	return Locator{Kind: LocatorKindJSONL, Path: path, Line: line}
}

// NewJSONLZstLocator constructs a "jsonl_zst" locator (used by dsh).
func NewJSONLZstLocator(path string, line int) Locator {
	return Locator{Kind: LocatorKindJSONLZst, Path: path, Line: line}
}

// NewSQLiteLocator constructs a "sqlite" locator (used by zcode and opencode).
func NewSQLiteLocator(agent, db, messageID string) Locator {
	return Locator{Kind: LocatorKindSQLite, Agent: agent, DB: db, MessageID: messageID}
}

// NewCopilotChatLocator constructs a "copilot_chat" locator.
func NewCopilotChatLocator(path string, line, requestIndex int, role string) Locator {
	return Locator{
		Kind:         LocatorKindCopilotChat,
		Path:         path,
		Line:         line,
		RequestIndex: requestIndex,
		Role:         role,
	}
}

// NewCopilotEventsLocator constructs a "copilot_events" locator.
func NewCopilotEventsLocator(path string, line int) Locator {
	return Locator{Kind: LocatorKindCopilotEvents, Path: path, Line: line}
}

// NewSDXLocator constructs an "sdx" archive bundle locator.
func NewSDXLocator(mountID, relpath string, sessionIdx int, sessionID string, seq, frame, lineInFrame int) Locator {
	return Locator{
		Kind:        LocatorKindSDX,
		MountID:     mountID,
		Relpath:     relpath,
		SessionIdx:  sessionIdx,
		SessionID:   sessionID,
		Seq:         seq,
		Frame:       frame,
		LineInFrame: lineInFrame,
	}
}

// IsEmpty reports whether the locator has no kind and no extra fields.
func (l Locator) IsEmpty() bool {
	return l.Kind == "" && len(l.Extra) == 0
}

// ToMap converts the locator into the exact JSON map shape produced by Python
// providers (preserving valid zero values such as request_index=0 and seq=0
// without leaking fields belonging to other locator kinds).
func (l Locator) ToMap() map[string]any {
	out := make(map[string]any, 8)
	for k, v := range l.Extra {
		out[k] = v
	}
	if l.Kind == "" {
		return out
	}
	out["kind"] = l.Kind
	switch l.Kind {
	case LocatorKindJSONL, LocatorKindJSONLZst, LocatorKindCopilotEvents:
		out["path"] = l.Path
		out["line"] = l.Line
	case LocatorKindSQLite:
		out["agent"] = l.Agent
		out["db"] = l.DB
		out["message_id"] = l.MessageID
	case LocatorKindCopilotChat:
		out["path"] = l.Path
		out["line"] = l.Line
		out["request_index"] = l.RequestIndex
		out["role"] = l.Role
	case LocatorKindSDX:
		out["mount_id"] = l.MountID
		out["relpath"] = l.Relpath
		out["session_idx"] = l.SessionIdx
		out["session_id"] = l.SessionID
		out["seq"] = l.Seq
		out["frame"] = l.Frame
		out["line_in_frame"] = l.LineInFrame
	default:
		if l.Path != "" {
			out["path"] = l.Path
		}
		if l.Line != 0 {
			out["line"] = l.Line
		}
		if l.Agent != "" {
			out["agent"] = l.Agent
		}
		if l.DB != "" {
			out["db"] = l.DB
		}
		if l.MessageID != "" {
			out["message_id"] = l.MessageID
		}
		if l.RequestIndex != 0 {
			out["request_index"] = l.RequestIndex
		}
		if l.Role != "" {
			out["role"] = l.Role
		}
		if l.MountID != "" {
			out["mount_id"] = l.MountID
		}
		if l.Relpath != "" {
			out["relpath"] = l.Relpath
		}
		if l.SessionIdx != 0 {
			out["session_idx"] = l.SessionIdx
		}
		if l.SessionID != "" {
			out["session_id"] = l.SessionID
		}
		if l.Seq != 0 {
			out["seq"] = l.Seq
		}
		if l.Frame != 0 {
			out["frame"] = l.Frame
		}
		if l.LineInFrame != 0 {
			out["line_in_frame"] = l.LineInFrame
		}
	}
	return out
}

// MarshalJSON encodes the locator using its kind-specific canonical field set.
func (l Locator) MarshalJSON() ([]byte, error) {
	return json.Marshal(l.ToMap())
}

// UnmarshalJSON decodes a locator JSON object into typed fields plus Extra.
func (l *Locator) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*l = Locator{}
	if len(raw) == 0 {
		return nil
	}
	for k, v := range raw {
		switch k {
		case "kind":
			l.Kind = anyToString(v)
		case "path":
			l.Path = anyToString(v)
		case "line":
			l.Line = anyToInt(v)
		case "agent":
			l.Agent = anyToString(v)
		case "db":
			l.DB = anyToString(v)
		case "message_id":
			l.MessageID = anyToString(v)
		case "request_index":
			l.RequestIndex = anyToInt(v)
		case "role":
			l.Role = anyToString(v)
		case "mount_id":
			l.MountID = anyToString(v)
		case "relpath":
			l.Relpath = anyToString(v)
		case "session_idx":
			l.SessionIdx = anyToInt(v)
		case "session_id":
			l.SessionID = anyToString(v)
		case "seq":
			l.Seq = anyToInt(v)
		case "frame":
			l.Frame = anyToInt(v)
		case "line_in_frame":
			l.LineInFrame = anyToInt(v)
		default:
			if l.Extra == nil {
				l.Extra = make(map[string]any)
			}
			l.Extra[k] = v
		}
	}
	return nil
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func anyToInt(v any) int {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	default:
		return 0
	}
}
