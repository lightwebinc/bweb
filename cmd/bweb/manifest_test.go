package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// manifest write and check need -name, and write replaces its file whole.
func TestManifestCmd(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "bindings.txt")
	rec := `_overlay.example.com. 300 IN TXT "v=overlay1 service=tm_example url=https://api.example.com"` + "\n"
	if err := os.WriteFile(in, []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "manifest.json")
	for _, verb := range []string{"write", "check"} {
		if err := manifestCmd(context.Background(), []string{"manifest", verb, "-bindings", in, "-out", out}, io.Discard); err == nil || !strings.Contains(err.Error(), "-name") {
			t.Fatalf("%s with no -name: %v", verb, err)
		}
	}
	if err := manifestCmd(context.Background(), []string{"manifest", "write", "-bindings", in, "-name", "example.com", "-out", out}, io.Discard); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("%v %v", fi, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".bweb-manifest-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	var sb strings.Builder
	if err := manifestCmd(context.Background(), []string{"manifest", "check", "-bindings", in, "-name", "example.com", "-file", out}, &sb); err != nil || !strings.HasPrefix(sb.String(), "PASS") {
		t.Fatalf("%q %v", sb.String(), err)
	}
}
