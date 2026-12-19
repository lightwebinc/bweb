package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/homelock"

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
	for _, h := range []string{`"network":"main"`, `"arcade_key":"k"`, `"fee":{}`, `"rpc_user":"u"`, `"host_id":"x"`} {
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

// bweb race refuses what it cannot do before it reaches anything, and
// shows an empty wallet's races as none.
func TestRaceCommand(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "pub")
	if _, err := run(t, "init", "-data", data); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "bweb.json")
	body := `{"listen":":8480","store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"},"publisher":{"data":"` + data +
		`","network":"regtest","chain":"asset:http://127.0.0.1:1","settle":"rpc:http://127.0.0.1:1","headers":"http://127.0.0.1:1","engines":["http://127.0.0.1:1"],"challenge_private":true}}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(t, "race", "help"); err != nil || !strings.Contains(out, "bweb race open") {
		t.Fatalf("help: %q %v", out, err)
	}
	if out, err := run(t, "help"); err != nil || !strings.Contains(out, "bweb race ...") {
		t.Fatalf("the usage does not name race: %q %v", out, err)
	}
	site := strings.Repeat("ab", 32)
	for name, args := range map[string][]string{
		"no config":         {"race", "show"},
		"unknown":           {"race", "pay", "-config", cfg},
		"open, no bounty":   {"race", "open", "-config", cfg, "-site", site},
		"open, no site":     {"race", "open", "-config", cfg, "-satoshis", "1000"},
		"open, not ours":    {"race", "open", "-config", cfg, "-site", site, "-satoshis", "1000"},
		"run, nothing open": {"race", "run", "-config", cfg, "-site", site},
		"run, no race":      {"race", "run", "-config", cfg},
		"run, unknown race": {"race", "run", "-config", cfg, "-race", site},
		"reclaim, no race":  {"race", "reclaim", "-config", cfg},
		"show, unknown":     {"race", "show", "-config", cfg, "-race", site},
		"stray argument":    {"race", "show", "-config", cfg, "extra"},
	} {
		if out, err := run(t, args...); err == nil {
			t.Errorf("%s was not refused: %q", name, out)
		}
	}
	if out, err := run(t, "race", "show", "-config", cfg); err != nil || out != "" {
		t.Fatalf("show with no races: %q %v", out, err)
	}

	// race opens the publisher's directory under the lease flags.
	other := `{"v":1,"host":"other.example","since":"2026-01-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(data, homelock.LeaseFile), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "race", "show", "-config", cfg); !errors.Is(err, homelock.ErrLeased) || !strings.Contains(err.Error(), "-take-lease") {
		t.Fatalf("race on another host's lease: %v", err)
	}
	if out, err := run(t, "race", "show", "-config", cfg, "-take-lease", "-host-id", "instance-a"); err != nil || out != "" {
		t.Fatalf("race -take-lease: %q %v", out, err)
	}
	if _, err := run(t, "race", "show", "-config", cfg, "-host-id", "instance-a"); err != nil {
		t.Fatalf("race -host-id: %v", err)
	}
	if _, err := run(t, "race", "show", "-config", cfg); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("race without the lease's host id: %v", err)
	}
}

// bweb check refuses a file without a check block, and otherwise answers
// on its loopback address until stopped: an engine that does not answer
// is a 503, a bad query a 400.
func TestCheckCommand(t *testing.T) {
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cfg := filepath.Join(dir, "check.json")
	body := `{"check":{"listen":"` + addr + `","network":"regtest","headers":"http://127.0.0.1:1"},"engine":{"url":"http://127.0.0.1:1"},` +
		`"store":{"endpoint":"http://127.0.0.1:1","access_key":"k","secret":"s"}}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "bweb.json")
	if err := os.WriteFile(plain, []byte(`{"listen":":8480","store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no config":      {"check"},
		"no check block": {"check", "-config", plain},
		"stray argument": {"check", "-config", cfg, "extra"},
	} {
		if out, err := run(t, args...); err == nil {
			t.Errorf("%s was not refused: %q", name, out)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- hostCmd(ctx, []string{"check", "-config", cfg}, io.Discard) }()
	site := strings.Repeat("ab", 32)
	get := func(q string) int {
		for range 100 {
			res, err := http.Get("http://" + addr + q)
			if err == nil {
				_ = res.Body.Close()
				return res.StatusCode
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("the checker did not answer")
		return 0
	}
	if code := get("/v1/check?site=" + site + "&addr=192.0.2.10&port=80"); code != http.StatusServiceUnavailable {
		t.Errorf("engine down: %d", code)
	}
	if code := get("/v1/check?site=" + site); code != http.StatusBadRequest {
		t.Errorf("no addr: %d", code)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestHomeLease: a data directory leased to another host is refused,
// naming that host and -take-lease; -take-lease moves the lease here; a
// lease taken under -host-id (or host_id) is that identity's alone.
func TestHomeLease(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if _, err := run(t, "init", "-data", data); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "bweb.json")
	write := func(hostID string) {
		body := `{"listen":":8480","store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"},"host":{"data":"` + data + `","network":"main"` + hostID + `}}`
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(``)
	other := `{"v":1,"host":"other.example","since":"2026-01-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(data, homelock.LeaseFile), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := func(args ...string) {
		t.Helper()
		_, err := run(t, args...)
		if !errors.Is(err, homelock.ErrLeased) || !strings.Contains(err.Error(), "-take-lease") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	refused("address", "-config", cfg)
	if _, err := run(t, "address", "-config", cfg); !strings.Contains(err.Error(), `"other.example"`) {
		t.Fatalf("the refusal does not name the holder: %v", err)
	}
	if _, err := run(t, "address", "-config", cfg, "-take-lease"); err != nil {
		t.Fatal(err)
	}
	if l, err := homelock.ReadLease(data); err != nil || l.Host == "other.example" {
		t.Fatalf("lease after -take-lease: %+v %v", l, err)
	}
	if _, err := run(t, "address", "-config", cfg); err != nil {
		t.Fatal(err)
	}

	if _, err := run(t, "address", "-config", cfg, "-take-lease", "-host-id", "instance-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "address", "-config", cfg, "-host-id", "instance-a"); err != nil {
		t.Fatal(err)
	}
	refused("address", "-config", cfg)
	refused("address", "-config", cfg, "-host-id", "instance-b")
	write(`,"host_id":"instance-a"`)
	if _, err := run(t, "address", "-config", cfg); err != nil {
		t.Fatalf("host_id from the file: %v", err)
	}
	refused("address", "-config", cfg, "-host-id", "instance-b")
}

// TestHostIDInsideData: a host_id read from a file inside the data
// directory is refused with exit 2, naming the key and -host-id; -host-id
// over it is accepted. (A file outside the directory: TestHomeLease.)
func TestHostIDInsideData(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if _, err := run(t, "init", "-data", data); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(data, "bweb.json")
	body := `{"listen":":8480","store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"},"host":{"data":"` + data + `","network":"main","host_id":"instance-a"}}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := run(t, "address", "-config", cfg, "-take-lease")
	var ec interface{ ExitCode() int }
	if !errors.As(err, &ec) || ec.ExitCode() != 2 || !strings.Contains(err.Error(), "host_id") || !strings.Contains(err.Error(), "-host-id") ||
		!strings.Contains(err.Error(), "no environment variable") {
		t.Fatalf("host_id from a file inside the data directory: %v", err)
	}
	if _, err := run(t, "address", "-config", cfg, "-take-lease", "-host-id", "instance-a"); err != nil {
		t.Fatalf("-host-id over the file's host_id: %v", err)
	}
}

// TestInitTakeLease: init honors -take-lease over another host's lease.
func TestInitTakeLease(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	other := `{"v":1,"host":"other.example","since":"2026-01-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(data, homelock.LeaseFile), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "init", "-data", data); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("init on another host's lease: %v", err)
	}
	if _, err := run(t, "init", "-data", data, "-take-lease"); err != nil {
		t.Fatalf("init -take-lease: %v", err)
	}
	if l, err := homelock.ReadLease(data); err != nil || l.Host == "other.example" {
		t.Fatalf("lease after init -take-lease: %+v %v", l, err)
	}
}

// TestServeLeaseFlags: serving refuses the lease flags when it opens no
// data directory (no host.url), and takes them when it does.
func TestServeLeaseFlags(t *testing.T) {
	fs := flag.NewFlagSet("bweb", flag.ContinueOnError)
	leaseFlags(fs)
	if err := fs.Parse([]string{"-take-lease"}); err != nil {
		t.Fatal(err)
	}
	if err := checkServeLease(&web.Config{}, leaseFlagsSet(fs)); err == nil {
		t.Fatal("-take-lease on a node with no host.url was not refused")
	}
	var c web.Config
	c.Host.URL = "https://node.example"
	if err := checkServeLease(&c, leaseFlagsSet(fs)); err != nil {
		t.Fatal(err)
	}
	var g web.Config
	g.Store.Gateway = "/etc/bstore/gateway.json"
	if err := checkServeLease(&g, leaseFlagsSet(fs)); err != nil {
		t.Fatalf("-take-lease on a node with a gateway in its process: %v", err)
	}
	none := flag.NewFlagSet("bweb", flag.ContinueOnError)
	leaseFlags(none)
	if err := checkServeLease(&web.Config{}, leaseFlagsSet(none)); err != nil {
		t.Fatal(err)
	}
}

// TestLeaseStore: serving, -host-id goes over store.host_id and
// -take-lease reaches the gateway in this process; with neither flag
// store.host_id stands.
func TestLeaseStore(t *testing.T) {
	fs := flag.NewFlagSet("bweb", flag.ContinueOnError)
	lease := leaseFlags(fs)
	if err := fs.Parse([]string{"-host-id", "web-1", "-take-lease"}); err != nil {
		t.Fatal(err)
	}
	c := web.StoreConfig{Gateway: "/g.json", HostID: "from-file"}
	leaseStore(&c, lease)
	if c.HostID != "web-1" || !c.TakeLease {
		t.Fatalf("with the flags: %+v", c)
	}
	none := flag.NewFlagSet("bweb", flag.ContinueOnError)
	lease = leaseFlags(none)
	if err := none.Parse(nil); err != nil {
		t.Fatal(err)
	}
	c = web.StoreConfig{Gateway: "/g.json", HostID: "from-file"}
	leaseStore(&c, lease)
	if c.HostID != "from-file" || c.TakeLease {
		t.Fatalf("without the flags: %+v", c)
	}
}
