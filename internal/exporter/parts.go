// Package exporter implements standardized session extraction, content
// projection, structural outlining, inline truncation, and multi-format export
// (Markdown, plain text, JSON, JSONL, self-contained HTML, and Outline).
//
// All core selection, projection, outline, and render functions operate
// directly on model.SessionMeta and []model.MessageRecord with zero dependency
// on internal/index or internal/reader.
package exporter

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Format identifies a supported export rendering format.
type Format string

const (
	FormatAuto     Format = "auto"
	FormatMarkdown Format = "markdown"
	FormatText     Format = "text"
	FormatJSON     Format = "json"
	FormatJSONL    Format = "jsonl"
	FormatHTML     Format = "html"
	FormatOutline  Format = "outline"
)

// Sentinel errors returned by part/format/selection validation.
var (
	ErrInvalidPart           = errors.New("invalid part")
	ErrEmptyParts            = errors.New("at least one content part must be selected")
	ErrInvalidFormat         = errors.New("invalid format")
	ErrAroundMessageNotFound = errors.New("around_message_id does not belong to this session")
)

// AllParts lists all canonical content part names in display order.
var AllParts = []string{
	"text",
	"thinking",
	"tools",
	"tool_inputs",
	"tool_outputs",
	"tool_previews",
	"raw",
}

// PartPresets maps preset names and aliases to canonical content part sets.
var PartPresets = map[string][]string{
	"dialogue":   {"text"},
	"chat":       {"text"},
	"clean":      {"text"},
	"text_only":  {"text"},
	"compact":    {"text", "tools"},
	"standard":   {"text", "thinking", "tools", "tool_previews"},
	"full":       {"text", "thinking", "tools", "tool_inputs", "tool_outputs"},
	"tools_only": {"tools", "tool_inputs", "tool_outputs"},
	"tools-only": {"tools", "tool_inputs", "tool_outputs"},
	"commands":   {"tools", "tool_inputs", "tool_outputs"},
	"all":        {"text", "thinking", "tools", "tool_inputs", "tool_outputs", "raw"},
}

var partAliases = map[string]string{
	"text":          "text",
	"body":          "text",
	"content":       "text",
	"thinking":      "thinking",
	"reasoning":     "thinking",
	"think":         "thinking",
	"tools":         "tools",
	"tool":          "tools",
	"tool_calls":    "tools",
	"tool_inputs":   "tool_inputs",
	"tool_input":    "tool_inputs",
	"inputs":        "tool_inputs",
	"args":          "tool_inputs",
	"tool_outputs":  "tool_outputs",
	"tool_output":   "tool_outputs",
	"outputs":       "tool_outputs",
	"results":       "tool_outputs",
	"tool_previews": "tool_previews",
	"tool_preview":  "tool_previews",
	"previews":      "tool_previews",
	"raw":           "raw",
}

// FormatAliases maps user-facing format names/extensions to canonical Formats.
var FormatAliases = map[string]Format{
	"markdown": FormatMarkdown,
	"md":       FormatMarkdown,
	"text":     FormatText,
	"txt":      FormatText,
	"plain":    FormatText,
	"json":     FormatJSON,
	"jsonl":    FormatJSONL,
	"ndjson":   FormatJSONL,
	"html":     FormatHTML,
	"htm":      FormatHTML,
	"outline":  FormatOutline,
	"toc":      FormatOutline,
	"summary":  FormatOutline,
}

var presetFormatShorthands = map[string]bool{
	"dialogue":   true,
	"compact":    true,
	"standard":   true,
	"full":       true,
	"tools_only": true,
}

// FormatMIME maps canonical Formats to HTTP Content-Type headers.
var FormatMIME = map[Format]string{
	FormatMarkdown: "text/markdown; charset=utf-8",
	FormatText:     "text/plain; charset=utf-8",
	FormatJSON:     "application/json; charset=utf-8",
	FormatJSONL:    "application/x-ndjson; charset=utf-8",
	FormatHTML:     "text/html; charset=utf-8",
	FormatOutline:  "text/markdown; charset=utf-8",
}

// FormatExt maps canonical Formats to default filename extensions.
var FormatExt = map[Format]string{
	FormatMarkdown: ".md",
	FormatText:     ".txt",
	FormatJSON:     ".json",
	FormatJSONL:    ".jsonl",
	FormatHTML:     ".html",
	FormatOutline:  ".md",
}

var extToFormat = map[string]Format{
	".md":       FormatMarkdown,
	".markdown": FormatMarkdown,
	".txt":      FormatText,
	".log":      FormatText,
	".json":     FormatJSON,
	".jsonl":    FormatJSONL,
	".ndjson":   FormatJSONL,
	".html":     FormatHTML,
	".htm":      FormatHTML,
}

// ParseParts resolves a comma-separated part spec or preset into canonical
// ordered part names. Supports presets (dialogue, compact, standard, full,
// tools_only, all), individual parts, and +/- modifiers (e.g. "standard,-thinking").
func ParseParts(spec string, defaultPreset ...string) ([]string, error) {
	if strings.TrimSpace(spec) == "" {
		return ParsePartsSlice(nil, defaultPreset...)
	}
	return ParsePartsSlice([]string{spec}, defaultPreset...)
}

// ParsePartsSlice resolves one or more part specs into canonical ordered part names.
func ParsePartsSlice(specs []string, defaultPreset ...string) ([]string, error) {
	def := "compact"
	if len(defaultPreset) > 0 && strings.TrimSpace(defaultPreset[0]) != "" {
		def = strings.TrimSpace(defaultPreset[0])
	}

	var tokens []string
	for _, item := range specs {
		for _, tok := range strings.Split(item, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				tokens = append(tokens, t)
			}
		}
	}
	if len(tokens) == 0 {
		tokens = []string{def}
	}

	selected := make(map[string]bool)
	if strings.HasPrefix(tokens[0], "+") || strings.HasPrefix(tokens[0], "-") {
		for _, p := range PartPresets[def] {
			selected[p] = true
		}
	}

	for _, raw := range tokens {
		op := "add"
		key := strings.ToLower(raw)
		if strings.HasPrefix(key, "-") {
			op = "remove"
			key = strings.TrimSpace(key[1:])
		} else if strings.HasPrefix(key, "+") {
			op = "add"
			key = strings.TrimSpace(key[1:])
		}

		var targets []string
		if preset, ok := PartPresets[key]; ok {
			targets = preset
		} else if alias, ok := partAliases[key]; ok {
			targets = []string{alias}
		} else {
			valid := append(append([]string(nil), AllParts...), "dialogue", "compact", "standard", "full", "tools_only", "all")
			return nil, fmt.Errorf("%w %q; expected one of: %s", ErrInvalidPart, raw, strings.Join(valid, ", "))
		}

		if op == "remove" {
			for _, t := range targets {
				delete(selected, t)
			}
		} else {
			for _, t := range targets {
				selected[t] = true
			}
		}
	}

	if len(selected) == 0 {
		return nil, ErrEmptyParts
	}

	// tool_inputs / tool_outputs / tool_previews imply tool headers.
	if selected["tool_inputs"] || selected["tool_outputs"] || selected["tool_previews"] {
		selected["tools"] = true
	}
	// full tool_outputs supersedes redundant tool_previews.
	if selected["tool_outputs"] {
		delete(selected, "tool_previews")
	}

	out := make([]string, 0, len(selected))
	for _, p := range AllParts {
		if selected[p] {
			out = append(out, p)
		}
	}
	return out, nil
}

// ResolveFormat resolves a format alias or infers the format from outputPath
// when format is "" or "auto".
func ResolveFormat(format, outputPath string) (Format, error) {
	key := strings.ToLower(strings.TrimSpace(format))
	if key == "" || key == "auto" {
		if strings.TrimSpace(outputPath) != "" {
			ext := strings.ToLower(filepath.Ext(strings.TrimSpace(outputPath)))
			if f, ok := extToFormat[ext]; ok {
				return f, nil
			}
		}
		return FormatMarkdown, nil
	}
	resolved, ok := FormatAliases[key]
	if !ok {
		return "", fmt.Errorf("%w %q; expected one of: markdown (md), text (txt), json, jsonl, html, outline", ErrInvalidFormat, format)
	}
	return resolved, nil
}

// NormalizeFormat is an alias for ResolveFormat matching Python's normalize_format.
func NormalizeFormat(format, outputPath string) (Format, error) {
	return ResolveFormat(format, outputPath)
}

// ResolveFormatAndParts resolves format (including parts-preset shorthands like
// format="dialogue") and parts together.
func ResolveFormatAndParts(format, parts string, partsList []string, outputPath string) (Format, []string, error) {
	key := strings.ToLower(strings.TrimSpace(format))
	effFormat := format
	effParts := parts
	effList := partsList
	if presetFormatShorthands[key] {
		if strings.TrimSpace(effParts) == "" && len(effList) == 0 {
			effParts = key
		}
		effFormat = "auto"
	}
	resolvedFmt, err := ResolveFormat(effFormat, outputPath)
	if err != nil {
		return "", nil, err
	}
	if resolvedFmt == FormatOutline {
		return FormatOutline, []string{"outline"}, nil
	}
	var resolvedParts []string
	if len(effList) > 0 {
		resolvedParts, err = ParsePartsSlice(effList, "compact")
	} else {
		resolvedParts, err = ParseParts(effParts, "compact")
	}
	if err != nil {
		return "", nil, err
	}
	return resolvedFmt, resolvedParts, nil
}
