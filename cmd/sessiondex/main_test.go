package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/model"
)

func TestMainBinaryVersionAndHelp(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "sessiondex")
	build := exec.Command("go", "build", "-tags", "sqlite_fts5", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=1")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	fakeHome := t.TempDir()
	env := append(os.Environ(),
		"SESSIONDEX_FAKE_HOME="+fakeHome,
		"SESSIONDEX_CONFIG="+filepath.Join(fakeHome, "config.toml"),
		"SESSIONDEX_CACHE_DIR="+filepath.Join(fakeHome, "cache"),
		"SESSIONDEX_INDEX="+filepath.Join(fakeHome, "cache", "index.sqlite"),
		"SESSIONDEX_NO_SERVICE_SYNC=1",
	)

	cmd := exec.Command(bin, "version")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sessiondex version failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "sessiondex "+model.Version) {
		t.Fatalf("unexpected version output: %q", string(out))
	}

	// Ensure version did not touch or create the index file.
	if _, err := os.Stat(filepath.Join(fakeHome, "cache", "index.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("version must not open or create index.sqlite")
	}

	// Verify `sessiondex mcp` speaks clean JSON-RPC over stdio with zero banner pollution.
	mcpCmd := exec.Command(bin, "mcp")
	mcpCmd.Env = env
	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}` + "\n"
	mcpCmd.Stdin = strings.NewReader(initReq)
	mcpOut, err := mcpCmd.Output()
	if err != nil {
		t.Fatalf("sessiondex mcp stdio failed: %v\nstdout=%s", err, string(mcpOut))
	}
	trimmed := strings.TrimSpace(string(mcpOut))
	if !strings.HasPrefix(trimmed, "{") || !strings.Contains(trimmed, `"serverInfo"`) || !strings.Contains(trimmed, `"sessiondex"`) {
		t.Fatalf("expected clean JSON-RPC initialize response on stdout with zero banner, got: %q", trimmed)
	}
}
