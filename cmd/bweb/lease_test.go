package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightwebinc/bcommon/homelock"

	"github.com/lightwebinc/bweb/internal/host"
)

// exitCode is the code an error carries, 0 when it carries none.
func exitCode(err error) int {
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return 0
}

// wantInData fails unless err is the refusal of a host_id read from a file
// inside the data directory: exit 2, naming the key and -host-id.
func wantInData(t *testing.T, what string, err error) {
	t.Helper()
	var e *host.IDInDataError
	if !errors.As(err, &e) || exitCode(err) != 2 || !strings.Contains(err.Error(), "host_id") || !strings.Contains(err.Error(), "-host-id") {
		t.Fatalf("%s: %v", what, err)
	}
}

// notInData fails when err is that refusal.
func notInData(t *testing.T, what string, err error) {
	t.Helper()
	var e *host.IDInDataError
	if errors.As(err, &e) {
		t.Fatalf("%s: %v", what, err)
	}
}

const storeBlock = `"listen":":8480","store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"}`

// writeFile writes body to path, its directory made first.
func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The publisher block's host_id is held to the same rule: race and site,
// which open the publisher's directory, refuse it from a file inside that
// directory, and take -host-id over it.
func TestHostIDInsideDataPublisher(t *testing.T) {
	data := filepath.Join(t.TempDir(), "pub")
	if _, err := run(t, "init", "-data", data); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(data, "bweb.json")
	writeFile(t, cfg, `{`+storeBlock+`,"publisher":{"data":"`+data+
		`","network":"regtest","chain":"asset:http://127.0.0.1:1","settle":"rpc:http://127.0.0.1:1","headers":"http://127.0.0.1:1","engines":["http://127.0.0.1:1"],"challenge_private":true,"host_id":"instance-a"}}`)
	_, err := run(t, "race", "show", "-config", cfg, "-take-lease")
	wantInData(t, "race", err)
	_, err = run(t, "site", "show", "-config", cfg, "-take-lease")
	wantInData(t, "site", err)
	_, err = run(t, "address", "-publisher", "-config", cfg, "-take-lease")
	wantInData(t, "address -publisher", err)

	if out, err := run(t, "race", "show", "-config", cfg, "-take-lease", "-host-id", "instance-a"); err != nil || out != "" {
		t.Fatalf("race -host-id over the file's host_id: %q %v", out, err)
	}
	// The lease race took is instance-a's: site opens the directory under
	// it and shows that the wallet holds no site.
	if out, err := run(t, "site", "show", "-config", cfg, "-host-id", "instance-a"); err != nil || out != "" {
		t.Fatalf("site -host-id over the file's host_id: %q %v", out, err)
	}
}

// Relative and symbolically linked paths are resolved before the data
// directory is compared: a file inside it by any name is refused, a file
// outside it by any name is not.
func TestHostIDPathsResolved(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if _, err := run(t, "init", "-data", "data"); err != nil { // a relative -data
		t.Fatal(err)
	}
	if err := os.Symlink("data", "link"); err != nil { // link -> data
		t.Fatal(err)
	}
	if err := os.Mkdir("out", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "out"), filepath.Join("data", "away")); err != nil { // data/away -> out
		t.Fatal(err)
	}
	block := func(data string) string {
		return `{` + storeBlock + `,"host":{"data":"` + data + `","network":"main","host_id":"instance-a"}}`
	}
	for _, c := range []struct {
		name, data, file string
		inside           bool
	}{
		{"relative -config inside", "data", "data/bweb.json", true},
		{"relative -config outside", "data", "bweb.json", false},
		{"-config through a link into the data directory", "data", "link/bweb.json", true},
		{"data through a link, -config inside", "link", "data/bweb.json", true},
		{"-config through a link out of the data directory", "data", "data/away/bweb.json", false},
		{"absolute -config outside, relative data", "data", filepath.Join(dir, "out", "abs.json"), false},
	} {
		writeFile(t, c.file, block(c.data))
		_, err := run(t, "address", "-config", c.file, "-take-lease")
		if c.inside {
			wantInData(t, c.name, err)
			if _, err := run(t, "address", "-config", c.file, "-take-lease", "-host-id", "instance-a"); err != nil {
				t.Fatalf("%s, -host-id over it: %v", c.name, err)
			}
		} else if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
}

// init takes -host-id: the lease it writes is that identity's alone.
func TestInitHostID(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if _, err := run(t, "init", "-data", data, "-host-id", "instance-a"); err != nil {
		t.Fatal(err)
	}
	if l, err := homelock.ReadLease(data); err != nil || l.HostID == "" {
		t.Fatalf("the lease init wrote: %+v %v", l, err)
	}
	cfg := filepath.Join(dir, "bweb.json")
	writeFile(t, cfg, `{`+storeBlock+`,"host":{"data":"`+data+`","network":"main"}}`)
	if _, err := run(t, "address", "-config", cfg); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("no host id on a lease init took under one: %v", err)
	}
	if _, err := run(t, "address", "-config", cfg, "-host-id", "instance-a"); err != nil {
		t.Fatal(err)
	}
}

// serveArgs runs serve with args as its command line, on a fresh flag set.
func serveArgs(t *testing.T, args ...string) int {
	t.Helper()
	oldArgs, oldFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = oldArgs, oldFlags })
	os.Args = append([]string{"bweb"}, args...)
	flag.CommandLine = flag.NewFlagSet("bweb", flag.ExitOnError)
	return serve()
}

// Serving exits 2, before it listens, on the lease flags with no host.url,
// and on a host_id read from a file inside the data directory it opens.
func TestServeExitTwo(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "bweb.json")
	writeFile(t, cfg, `{`+storeBlock+`}`)
	for _, f := range []string{"-take-lease", "-host-id=instance-a"} {
		if code := serveArgs(t, "-config", cfg, f); code != 2 {
			t.Fatalf("serve %s with no host.url: exit %d", f, code)
		}
	}

	data := filepath.Join(dir, "data")
	if _, err := run(t, "init", "-data", data); err != nil {
		t.Fatal(err)
	}
	inData := filepath.Join(data, "bweb.json")
	writeFile(t, inData, `{`+storeBlock+`,"engine":{"url":"http://127.0.0.1:1"},"host":{"data":"`+data+`","network":"main","url":"https://node.example","location":"LAX","country":"US","host_id":"instance-a"}}`)
	if code := serveArgs(t, "-config", inData, "-take-lease"); code != 2 {
		t.Fatalf("serve with host_id inside the data directory: exit %d", code)
	}
}

// A refused lock changes nothing in the directory: init does not set the
// mode of a directory another host holds, and a publisher with an
// identity_file does not make the wallet's directory in it.
func TestLockBeforeChanges(t *testing.T) {
	dir := t.TempDir()
	other := `{"v":1,"host":"other.example","since":"2026-01-01T00:00:00Z"}` + "\n"
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(data, 0o750); err != nil { // whatever the umask
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(data, homelock.LeaseFile), other)
	if _, err := run(t, "init", "-data", data); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("init on another host's lease: %v", err)
	}
	if st, err := os.Stat(data); err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("a refused init changed the mode: %v %v", st, err)
	}

	owner := filepath.Join(dir, "owner")
	if _, err := run(t, "init", "-data", owner); err != nil {
		t.Fatal(err)
	}
	pub := filepath.Join(dir, "pub")
	writeFile(t, filepath.Join(pub, homelock.LeaseFile), other)
	cfg := filepath.Join(dir, "bweb.json")
	writeFile(t, cfg, `{`+storeBlock+`,"publisher":{"data":"`+pub+`","network":"main","identity_file":"`+
		filepath.Join(host.WalletDir(owner), "identity.json")+`","engines":["http://127.0.0.1:1"]}}`)
	if _, err := run(t, "address", "-publisher", "-config", cfg); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("a publisher on another host's lease: %v", err)
	}
	if _, err := os.Stat(host.WalletDir(pub)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused open made the wallet's directory: %v", err)
	}
	if _, err := run(t, "address", "-publisher", "-config", cfg, "-take-lease"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(host.WalletDir(pub)); err != nil {
		t.Fatalf("the wallet's directory after the lock: %v", err)
	}
}
