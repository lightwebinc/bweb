package siterec_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bweb/internal/sitetest"
	"github.com/lightwebinc/bweb/siterec"
)

func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	if err == nil || siterec.Reason(err) != reason {
		t.Fatalf("got %v (%s), want %s", err, siterec.Reason(err), reason)
	}
}

// A site's chain: seq 0 from its tree, seq 1 from seq 0, each admitted on
// its own bytes; a token for another site, a seq 0 from another tree, and
// a skipped seq are refused.
func TestAdmitSiteChain(t *testing.T) {
	r := sitetest.NewRig(t)
	ctx := context.Background()
	tok0, beef0 := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	a, err := siterec.Admit(ctx, beef0, nil, r.Host())
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != siterec.KindSite || a.Site.Seq != 0 || len(a.Outputs) != 1 || a.Outputs[0] != 0 || a.Spends.Txid != *r.Tree.TxID() {
		t.Fatalf("seq 0: %+v", a)
	}
	_, beef1 := r.Token(r.SiteRecord(1, [32]byte(*tok0.TxID())), tok0, 0)
	a, err = siterec.Admit(ctx, beef1, []int{0}, r.Host())
	if err != nil {
		t.Fatal(err)
	}
	if a.Site.Seq != 1 || len(a.Retain) != 1 || a.Retain[0] != 0 {
		t.Fatalf("seq 1: %+v", a)
	}

	other := r.Host()
	other.Site[0] ^= 1
	_, err = siterec.Admit(ctx, beef0, nil, other)
	wantReason(t, err, "site")

	_, skip := r.Token(r.SiteRecord(2, [32]byte(*tok0.TxID())), tok0, 0)
	_, err = siterec.Admit(ctx, skip, nil, r.Host())
	wantReason(t, err, "token-input")

	// A tree output of another key is not this owner's chain.
	stranger := sitetest.NewParty(t, 11)
	tree2 := transaction.NewTransaction()
	tree2.AddInput(sitetest.Coin(6))
	tree2.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: sitetest.Lock(t, stranger, siterec.SiteChainDerivation, [][]byte{siterec.TagFunding}, false)})
	r.C.Mine(tree2)
	_, beef := r.Token(r.SiteRecord(0, [32]byte{}), tree2, 0)
	_, err = siterec.Admit(ctx, beef, nil, r.Host())
	wantReason(t, err, "token-input")

	// Unmined: the headers do not hold the token's block.
	tok, beef := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	r.C.Forget(tok.MerklePath.BlockHeight)
	_, err = siterec.Admit(ctx, beef, nil, r.Host())
	wantReason(t, err, "unmined")
}

// A token signed by a key that is not the record's owner is refused: the
// site key is the bucket owner's, checked locally.
func TestAdmitSiteOwnerOnly(t *testing.T) {
	r := sitetest.NewRig(t)
	s := r.SiteRecord(0, [32]byte{})
	// The record names another key (and the site id that key's chain would
	// have); the token is locked by the rig's owner.
	s.Owner = r.Server.ID
	s.Site = siterec.SiteID(s.Owner, s.OriginTxid, s.OriginVout)
	host := r.Host()
	host.Site = s.Site
	_, beef := r.Token(s, r.Tree, 0)
	_, err := siterec.Admit(context.Background(), beef, nil, host)
	wantReason(t, err, "lock")
}

func TestAdmitTerms(t *testing.T) {
	r := sitetest.NewRig(t)
	ctx := context.Background()
	tm := r.Terms()
	_, beef := r.TermsTx(tm, r.Owner)
	a, err := siterec.Admit(ctx, beef, nil, r.Host())
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != siterec.KindTerms || a.TermsVout != 1 || len(a.Outputs) != 2 || a.Terms.Satoshis != tm.Satoshis {
		t.Fatalf("%+v", a)
	}
	// A hosting output under another key, a value that differs, an index
	// that is the record's own output.
	_, beef = r.TermsTx(tm, r.Server)
	_, err = siterec.Admit(ctx, beef, nil, r.Host())
	wantReason(t, err, "hosting")
	short := *tm
	short.Satoshis--
	tx, _ := r.TermsTx(tm, r.Owner)
	tx.Outputs[0].Satoshis = short.Satoshis
	tx.MerklePath = nil
	r.C.Mine(tx)
	_, err = siterec.Admit(ctx, sitetest.Alone(t, tx), nil, r.Host())
	wantReason(t, err, "hosting")
	self := *tm
	self.Vout = 1
	_, beef = r.TermsTx(&self, r.Owner)
	_, err = siterec.Admit(ctx, beef, nil, r.Host())
	wantReason(t, err, "hosting")
}

func TestAdmitAds(t *testing.T) {
	r := sitetest.NewRig(t)
	ctx := context.Background()
	mine := r.Ad(time.Now())
	theirs := r.Ad(time.Now())
	theirs.Site = [32]byte{0x42}
	_, beef := r.AdTx(nil, theirs, mine)
	a, err := siterec.Admit(ctx, beef, nil, r.Host())
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != siterec.KindAds || len(a.Outputs) != 1 || a.Outputs[0] != 1 || a.Ads[1] == nil {
		t.Fatalf("%+v", a)
	}
	_, beef = r.AdTx(nil, theirs)
	_, err = siterec.Admit(ctx, beef, nil, r.Host())
	wantReason(t, err, "site")
	// An advertisement naming a host key it is not locked to.
	forged := r.Ad(time.Now())
	forged.Host = r.Owner.ID
	_, beef = r.AdTx(nil, forged)
	_, err = siterec.Admit(ctx, beef, nil, r.Host())
	wantReason(t, err, "lock")
}

func TestAdmitOutcome(t *testing.T) {
	r := sitetest.NewRig(t)
	ctx := context.Background()
	o := r.Outcome()
	a, err := siterec.Admit(ctx, r.OutcomeTx(o), nil, r.Host())
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != siterec.KindOutcome || a.Outcome.Samples != 16 {
		t.Fatalf("%+v", a)
	}
	o.Auditor = r.Server.ID
	_, err = siterec.Admit(ctx, r.OutcomeTx(o), nil, r.Host())
	wantReason(t, err, "lock")
}

// Mixing kinds, and nothing of bweb's, are refused; previous coins out of
// range are the host's error.
func TestAdmitShape(t *testing.T) {
	r := sitetest.NewRig(t)
	ctx := context.Background()
	tm := r.Terms()
	tx, _ := r.TermsTx(tm, r.Owner)
	a := r.Ad(time.Now())
	rec, _ := a.Encode()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: sitetest.Lock(t, r.Server, siterec.ServeDerivation, [][]byte{siterec.TagServe, rec}, true)})
	tx.MerklePath = nil
	r.C.Mine(tx)
	_, err := siterec.Admit(ctx, sitetest.Alone(t, tx), nil, r.Host())
	wantReason(t, err, "shape")

	plain := transaction.NewTransaction()
	plain.AddInput(sitetest.Coin(8))
	plain.AddOutput(&transaction.TransactionOutput{Satoshis: 5, LockingScript: &script.Script{script.OpTRUE}})
	r.C.Mine(plain)
	_, err = siterec.Admit(ctx, sitetest.Alone(t, plain), nil, r.Host())
	wantReason(t, err, "not-bweb")
	_, err = siterec.Admit(ctx, sitetest.Alone(t, plain), []int{3}, r.Host())
	if !errors.Is(err, siterec.ErrHostConfig) {
		t.Fatal(err)
	}
}
