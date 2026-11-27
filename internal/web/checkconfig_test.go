package web

import (
	"os"
	"path/filepath"
	"testing"
)

// The check block: a loopback listen only, its bounds, and what the
// checker reads through (the engine, the gateway's S3 face, a header
// source). A checker's file needs no top-level listen.
func TestCheckConfig(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const engine = `"engine":{"url":"http://127.0.0.1:8280"},`
	const s3 = `"store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"}`
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"checker":                    {`{"check":{"listen":"127.0.0.1:9180","network":"main"},` + engine + s3 + `}`, true},
		"ipv6 loopback":              {`{"check":{"listen":"[::1]:9180","network":"main"},` + engine + s3 + `}`, true},
		"with a server":              {`{"listen":"127.0.0.1:8480","check":{"listen":"127.0.0.1:9180","network":"main"},` + engine + s3 + `}`, true},
		"token":                      {`{"check":{"listen":"127.0.0.1:9180","network":"main","token_file":"` + token + `"},` + engine + s3 + `}`, true},
		"private ranges":             {`{"check":{"listen":"127.0.0.1:9180","network":"main","private":["10.0.0.0/8","fd00::/8"]},` + engine + s3 + `}`, true},
		"all addresses":              {`{"check":{"listen":":9180","network":"main"},` + engine + s3 + `}`, false},
		"a public address":           {`{"check":{"listen":"192.0.2.1:9180","network":"main"},` + engine + s3 + `}`, false},
		"a name":                     {`{"check":{"listen":"localhost:9180","network":"main"},` + engine + s3 + `}`, false},
		"same as listen":             {`{"listen":"127.0.0.1:9180","check":{"listen":"127.0.0.1:9180","network":"main"},` + engine + s3 + `}`, false},
		"listen takes every address": {`{"listen":":9180","check":{"listen":"127.0.0.1:9180","network":"main"},` + engine + s3 + `}`, false},
		"metrics spelled otherwise":  {`{"metrics_listen":"[::ffff:127.0.0.1]:9180","check":{"listen":"127.0.0.1:9180","network":"main"},` + engine + s3 + `}`, false},
		"empty token":                {`{"check":{"listen":"127.0.0.1:9180","network":"main","token_file":"` + empty + `"},` + engine + s3 + `}`, false},
		"cache over 60":              {`{"check":{"listen":"127.0.0.1:9180","network":"main","cache_seconds":61},` + engine + s3 + `}`, false},
		"bad range":                  {`{"check":{"listen":"127.0.0.1:9180","network":"main","private":["10.0.0.0"]},` + engine + s3 + `}`, false},
		"no engine":                  {`{"check":{"listen":"127.0.0.1:9180","network":"main"},` + s3 + `}`, false},
		"no header source":           {`{"check":{"listen":"127.0.0.1:9180","network":"regtest"},` + engine + s3 + `}`, false},
		"gateway in-process":         {`{"check":{"listen":"127.0.0.1:9180","network":"main"},` + engine + `"store":{"gateway":"/etc/bstore/s3.json"}}`, false},
		"settings, no listen":        {`{"listen":"127.0.0.1:8480","check":{"cache_seconds":30},` + engine + s3 + `}`, false},
	} {
		p := filepath.Join(t.TempDir(), "bweb.json")
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(p)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", name, err)
		}
		if !tc.ok {
			continue
		}
		k := c.Check
		if k.CacheSeconds != 60 || k.MaxChecks != 8 || k.MaxAddrs != 16 || k.MaxServers != 64 || k.Samples != 3 || k.FirstByteMS != 2000 || c.Engine.AskTTLSeconds != 600 {
			t.Fatalf("%s: defaults %+v", name, k)
		}
		if name == "token" && k.Token() != "tok" {
			t.Fatalf("token %q", k.Token())
		}
		if name == "private ranges" && len(k.PrivateNets()) != 2 {
			t.Fatalf("ranges %v", k.PrivateNets())
		}
	}
}
