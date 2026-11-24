package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := hostCmd(context.Background(), args, &out)
	return out.String(), err
}

// init creates a wallet once; address reads it back with the same identity
// and a regtest address; the commands refuse what they cannot do.
func TestHostCommands(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	out, err := run(t, "init", "-data", data)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^identity (0[23][0-9a-f]{64})\n$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("init printed %q", out)
	}
	if _, err := run(t, "init", "-data", data); err == nil {
		t.Fatal("init over a wallet was not refused")
	}
	if st, err := os.Stat(data); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("data directory: %v %v", st, err)
	}

	cfg := filepath.Join(dir, "bweb.json")
	write := func(host string) {
		body := `{"listen":":8480","store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"}` + host + `}`
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`,"host":{"data":"` + data + `","network":"regtest","chain":"asset:http://127.0.0.1:1","settle":"rpc:http://127.0.0.1:1","headers":"http://127.0.0.1:1"}`)
	out, err = run(t, "address", "-config", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "identity "+m[1]+"\n") || !regexp.MustCompile(`fund address [mn][1-9A-HJ-NP-Za-km-z]{25,34}\n`).MatchString(out) ||
		!strings.Contains(out, "wallet 0 output(s), 0 satoshis\n") {
		t.Fatalf("address printed %q", out)
	}

	for name, args := range map[string][]string{
		"fund with nothing":    {"fund", "-config", cfg},
		"fund with two":        {"fund", "-config", cfg, "-txid", strings.Repeat("ab", 32), "-blocks", "1"},
		"fund negative blocks": {"fund", "-config", cfg, "-blocks", "-1"},
		"fund a bad txid":      {"fund", "-config", cfg, "-txid", "nope"},
		"address, no config":   {"address"},
		"init, no data":        {"init"},
		"a stray argument":     {"address", "-config", cfg, "extra"},
		"an unknown flag":      {"address", "-nope"},
	} {
		if _, err := run(t, args...); err == nil {
			t.Fatalf("%s: not refused", name)
		}
	}

	// One process at a time holds the data directory.
	held, err := host.Open(web.HostConfig{Data: data, Network: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "address", "-config", cfg); !errors.Is(err, host.ErrInUse) {
		t.Fatalf("a second opener: %v", err)
	}
	held.Close()
	if _, err := run(t, "address", "-config", cfg); err != nil {
		t.Fatalf("after the holder closed: %v", err)
	}
	if st, err := os.Stat(filepath.Join(data, "wallet", "identity.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("identity file: %v %v", st, err)
	}
	if out, err := run(t, "help"); err != nil || !strings.Contains(out, "bweb init") {
		t.Fatalf("help: %q %v", out, err)
	}
	if out, err := run(t, "version"); err != nil || !strings.HasPrefix(out, "bweb ") {
		t.Fatalf("version: %q %v", out, err)
	}

	// A configuration with no host block has no wallet to open.
	write(``)
	if _, err := run(t, "address", "-config", cfg); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("no host block: %v", err)
	}
	// Host settings without a data directory are refused at load.
	for _, h := range []string{`"network":"main"`, `"arcade_key":"k"`, `"fee":{}`, `"rpc_user":"u"`} {
		write(`,"host":{` + h + `}`)
		if _, err := run(t, "address", "-config", cfg); err == nil {
			t.Fatalf("host {%s} without data was not refused", h)
		}
	}
	// A regtest chain that names no backends is refused at load.
	write(`,"host":{"data":"` + data + `","network":"regtest"}`)
	if _, err := run(t, "address", "-config", cfg); err == nil {
		t.Fatal("a regtest host with no chain was not refused")
	}
	// Mainnet needs nothing more than the network.
	write(`,"host":{"data":"` + data + `","network":"main"}`)
	if out, err := run(t, "address", "-config", cfg); err != nil || !regexp.MustCompile(`fund address 1`).MatchString(out) {
		t.Fatalf("mainnet address: %q %v", out, err)
	}
}
