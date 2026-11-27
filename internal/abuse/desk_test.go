package abuse

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func report(t *testing.T, k *ec.PrivateKey, target string, created int64) []byte {
	t.Helper()
	r := &Report{Version: 1, Target: target, Category: "spam", Action: "refuse", Created: created}
	if err := r.Sign(k); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	return b
}

// The review's cases: an entry appended to a list that does not end its
// last line gets a line of its own; the same report signed again is the
// same report; reporters not recognized are bounded by the queue; a second
// act on a decided report changes nothing.
func TestDeskEdges(t *testing.T) {
	op, _ := ec.NewPrivateKey()
	trusted, _ := ec.NewPrivateKey()
	stranger, _ := ec.NewPrivateKey()
	dir := t.TempDir()
	deny := filepath.Join(dir, "deny")
	if err := os.WriteFile(deny, []byte("site:old_qzkxwlrmbn  # no newline"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &Desk{Dir: filepath.Join(dir, "desk"), DenyFile: deny, Key: op, MaxQueue: 2,
		Recognized: map[string]bool{hex.EncodeToString(trusted.PubKey().Compressed()): true}}
	now := time.Now().Unix()
	if st, _, err := d.Take(report(t, trusted, "site:new_qzkxwlrmbn", now)); err != nil || st != "applied" {
		t.Fatalf("%s %v", st, err)
	}
	raw, _ := os.ReadFile(deny)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "site:old_qzkxwlrmbn") || !strings.HasPrefix(lines[1], "site:new_qzkxwlrmbn") {
		t.Fatalf("deny list %q", raw)
	}
	// Signed twice (ECDSA here is deterministic or not: either way the id
	// is the report's, not the signature's).
	if st, _, err := d.Take(report(t, trusted, "site:new_qzkxwlrmbn", now)); err != nil || st != "known" {
		t.Fatalf("the same report again: %s %v", st, err)
	}
	// The queue bound for strangers.
	var first string
	for i := range 2 {
		st, id, err := d.Take(report(t, stranger, "host:spam"+string(rune('a'+i))+".example", now))
		if err != nil || st != "queued" {
			t.Fatalf("%d: %s %v", i, st, err)
		}
		if i == 0 {
			first = id
		}
	}
	if _, _, err := d.Take(report(t, stranger, "host:spamc.example", now)); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("past the bound: %v", err)
	}
	if st, _, err := d.Take(report(t, trusted, "site:other_qzkxwlrmbn", now)); err != nil || st != "applied" {
		t.Fatalf("a recognized reporter at the bound: %s %v", st, err)
	}
	// Acting twice: the second finds nothing queued and writes nothing.
	if _, err := d.Act(first, false, ""); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(deny)
	n, _ := d.Log()
	if _, err := d.Act(first, false, ""); err == nil {
		t.Fatal("a decided report was decided again")
	}
	after, _ := os.ReadFile(deny)
	m, _ := d.Log()
	if string(before) != string(after) || len(n) != len(m) {
		t.Fatal("a second act changed the list or the log")
	}
}
