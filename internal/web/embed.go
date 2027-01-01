// Package web embeds the single-file local Web UI assets for sessiondex.
package web

import _ "embed"

// IndexHTML is the embedded single-file local Web UI HTML payload, copied
// byte-for-byte from src/sessiondex/web/index.html.
//
//go:embed index.html
var IndexHTML []byte

// IndexHTMLString returns the embedded Web UI HTML as a string.
func IndexHTMLString() string {
	return string(IndexHTML)
}
