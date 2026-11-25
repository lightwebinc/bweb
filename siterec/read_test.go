package siterec_test

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/lightwebinc/bweb/internal/sitetest"
	"github.com/lightwebinc/bweb/siterec"
)

// A race's commitment names its terms output and nothing else, and the
// readers a race client uses accept exactly what admission accepts.
func TestTermsCommitmentAndReaders(t *testing.T) {
	var txid [32]byte
	for i := range txid {
		txid[i] = byte(i)
	}
	c := siterec.TermsCommitment(txid, 1)
	if got := hex.EncodeToString(c[:]); got != "1997deffa54505f99e00d047dfc2854e0f5161be2a6c0dc509f3011edf111069" {
		t.Fatalf("commitment %s", got)
	}
	if siterec.TermsCommitment(txid, 2) == c {
		t.Fatal("the output index is not in the commitment")
	}
	r := sitetest.NewRig(t)
	tm := r.Terms()
	tx, _ := r.TermsTx(tm, r.Owner)
	got, at, err := siterec.ReadTerms(tx)
	if err != nil || at != 1 || got.Satoshis != tm.Satoshis || got.Vout != 0 {
		t.Fatalf("terms: %+v at %d: %v", got, at, err)
	}
	// A hosting output under another key is not the owner's.
	other, _ := r.TermsTx(tm, r.Server)
	if _, _, err := siterec.ReadTerms(other); !errors.Is(err, siterec.ErrHosting) {
		t.Fatalf("another key's hosting output: %v", err)
	}
	adTx, _ := r.AdTx(nil, r.Ad(time.Unix(1_800_000_000, 0)))
	ad, err := siterec.ReadAd(adTx, 0)
	if err != nil || ad.Site != r.Site {
		t.Fatalf("advertisement: %+v %v", ad, err)
	}
	if _, err := siterec.ReadAd(adTx, 9); err == nil {
		t.Fatal("an output that is not there was read")
	}
	if _, err := siterec.ReadAd(tx, 1); err == nil {
		t.Fatal("a terms output was read as an advertisement")
	}
	if _, _, err := siterec.ReadTerms(adTx); err == nil {
		t.Fatal("an advertisement was read as terms")
	}
}
