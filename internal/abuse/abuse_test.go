package abuse

import (
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// A report verifies as signed and not once any field changes.
func TestReportSignature(t *testing.T) {
	k, _ := ec.NewPrivateKey()
	r := &Report{Version: 1, Target: "site:spam_qzkxwlrmbn", Category: "spam", Evidence: "case 7", Action: "refuse", Created: time.Now().Unix()}
	if err := r.Sign(k); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*Report){
		func(x *Report) { x.Target = "site:other_qzkxwlrmbn" },
		func(x *Report) { x.Evidence = "case 8" },
		func(x *Report) { x.Category = "malware" },
		func(x *Report) { x.Created-- },
	} {
		c := *r
		edit(&c)
		if c.Check(time.Now()) == nil {
			t.Fatalf("an edited report verified: %+v", c)
		}
	}
	for _, bad := range []string{"site", "kind:x", "sha256:zz", "owner:02ab", "host:a b"} {
		if _, _, err := ParseEntry(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}
