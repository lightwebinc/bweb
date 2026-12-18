package delegate

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lightwebinc/borg/enforce"
)

type fake struct {
	allow map[string]bool
	fail  map[string]bool
	asked []string
}

// signed is a verdict carrying a record and signature, as one the enforcer
// signed; the fake's bytes stand in for them.
func signed(allow bool, reason string) *enforce.Verdict {
	return &enforce.Verdict{Allow: allow, Reason: reason, Record: []byte{1}, Signature: []byte{2}}
}

func (f *fake) Allow(_ context.Context, subject []byte, perm string) (*enforce.Verdict, error) {
	k := hex.EncodeToString(subject)
	f.asked = append(f.asked, k+" "+perm)
	if f.fail[k] {
		// A read that cannot complete: a deny, with no record, and the error.
		return &enforce.Verdict{Reason: "unverified"}, errors.New("hosts did not answer")
	}
	if f.allow[k] {
		return signed(true, "allowed"), nil
	}
	return signed(false, "not-member"), nil
}

// Each delegate is decided afresh under the site's permission: allowed,
// denied, undecidable (held: fails closed) and not a key (held); receipts
// are kept for every decision borg signed.
func TestCheck(t *testing.T) {
	site := [32]byte{0xab}
	ok, no, down := "02"+strings.Repeat("11", 32), "03"+strings.Repeat("22", 32), "02"+strings.Repeat("33", 32)
	f := &fake{allow: map[string]bool{ok: true}, fail: map[string]bool{down: true}}
	dir := t.TempDir()
	out, err := Check(context.Background(), f, site, []string{strings.ToUpper(ok), no, down, "zz"}, dir, time.Unix(1795800000, 0))
	if err != nil {
		t.Fatal(err)
	}
	want := Permission(site)
	if want != "bweb/write/ab"+strings.Repeat("00", 31) || len(f.asked) != 3 || f.asked[0] != ok+" "+want {
		t.Fatalf("asked %v", f.asked)
	}
	if !out[0].Allow || out[1].Allow || out[1].Reason != "not-member" || out[2].Allow || !strings.Contains(out[2].Reason, "could not decide") || out[3].Allow {
		t.Fatalf("outcomes %+v", out)
	}
	if h := Held(out); !slices.Equal(h, []string{no, down, "zz"}) {
		t.Fatalf("held %v", h)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 2 || out[0].Receipt == "" || out[1].Receipt == "" || out[2].Receipt != "" {
		t.Fatalf("receipts %d %+v", len(files), out)
	}
	// A kept receipt is the signed record and its signature, in hex.
	raw, err := os.ReadFile(out[0].Receipt)
	if err != nil {
		t.Fatal(err)
	}
	var rf receiptFile
	if err := json.Unmarshal(raw, &rf); err != nil || rf.Record != "01" || rf.Signature != "02" {
		t.Fatalf("receipt file %s %v", raw, err)
	}
}
