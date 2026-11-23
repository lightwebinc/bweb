package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The configurations under examples/ are documentation: each must load as a
// server would load it. A secret file they name is replaced by one in a
// temporary directory, since /etc/bweb is not there in a test.
func TestExampleConfigurationsLoad(t *testing.T) {
	paths, err := filepath.Glob("../../examples/*/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) < 3 {
		t.Fatalf("found %d example configurations, want at least 3", len(paths))
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("example-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		t.Run(filepath.Base(filepath.Dir(p))+"/"+filepath.Base(p), func(t *testing.T) {
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("not JSON: %v", err)
			}
			if st, ok := m["store"].(map[string]any); ok {
				if _, ok := st["secret_file"]; ok {
					st["secret_file"] = secret
				}
			}
			out, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			tmp := filepath.Join(t.TempDir(), "bweb.json")
			if err := os.WriteFile(tmp, out, 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := LoadConfig(tmp)
			if err != nil {
				t.Fatalf("does not load: %v", err)
			}
			if len(c.Sites) == 0 {
				t.Fatal("an example with no site")
			}
		})
	}
}
