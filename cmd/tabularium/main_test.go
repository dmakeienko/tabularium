package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := run(args, &out, &errb)
	return out.String(), errb.String(), err
}

func TestCheckConfig(t *testing.T) {
	out, _, err := runCLI(t, "-check-config", filepath.Join("..", "..", "examples", "demo.yaml"))
	if err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("%q %v", out, err)
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("rules:\n  - {name: x, match: '('}\nclusterz: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "-check-config", bad); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("invalid config must fail: %v", err)
	}
}

func TestVersionAndSchema(t *testing.T) {
	if out, _, err := runCLI(t, "-version"); err != nil || !strings.HasPrefix(out, "tabularium ") {
		t.Fatalf("%q %v", out, err)
	}
	if out, _, err := runCLI(t, "-print-schema"); err != nil || !strings.Contains(out, `"additionalProperties": false`) {
		t.Fatalf("schema: %v", err)
	}
}

func TestBadFlags(t *testing.T) {
	if _, _, err := runCLI(t, "-log-level", "loud", "-config", "x"); err == nil {
		t.Error("bad log level must fail")
	}
	if _, _, err := runCLI(t, "-log-format", "xml", "-config", "x"); err == nil {
		t.Error("bad log format must fail")
	}
	if _, _, err := runCLI(t, "-config", filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing config must fail")
	}
}
