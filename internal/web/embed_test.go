package web

import (
	"bytes"
	"strings"
	"testing"
)

func TestIndexHTMLEmbedded(t *testing.T) {
	if len(IndexHTML) == 0 {
		t.Fatal("IndexHTML is empty")
	}
	s := IndexHTMLString()
	if s != string(IndexHTML) {
		t.Fatal("IndexHTMLString() does not match string(IndexHTML)")
	}
	if !bytes.HasPrefix(bytes.TrimSpace(IndexHTML), []byte("<!doctype html>")) &&
		!bytes.HasPrefix(bytes.TrimSpace(IndexHTML), []byte("<!DOCTYPE html>")) {
		t.Fatalf("unexpected HTML prefix: %q", s[:min(64, len(s))])
	}
	if !strings.Contains(s, "sessiondex") {
		t.Fatal("expected IndexHTML to reference sessiondex")
	}
}
