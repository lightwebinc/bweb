// Package sitetest builds bweb's transactions for tests: real keys, real
// signatures, each transaction mined in a block of its own against a stub
// header source. Nothing here is for real use.
package sitetest

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/pushdrop"

	"github.com/lightwebinc/bweb/siterec"
)

// Chain is a stub header source: each transaction mined in a block of its
// own beside a fixed sibling, as bcommon's testchain does.
type Chain struct {
	height uint32
	roots  map[uint32]chainhash.Hash
}

func newChain() *Chain { return &Chain{height: 900_000, roots: map[uint32]chainhash.Hash{}} }

// IsValidRootForHeight implements chaintracker.ChainTracker.
func (c *Chain) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, h uint32) (bool, error) {
	r, ok := c.roots[h]
	return ok && r == *root, nil
}

// CurrentHeight implements chaintracker.ChainTracker.
func (c *Chain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

// Mine gives tx a proof in a block of its own at the next height.
func (c *Chain) Mine(tx *transaction.Transaction) {
	c.height++
	txid := tx.TxID()
	sibling := chainhash.Hash(bytes.Repeat([]byte{0x33}, 32))
	isTxid := true
	tx.MerklePath = transaction.NewMerklePath(c.height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: &sibling},
		{Offset: 1, Hash: txid, Txid: &isTxid},
	}})
	root, err := tx.MerklePath.ComputeRoot(txid)
	if err != nil {
		panic(err)
	}
	c.roots[c.height] = *root
}

// Party is a key and its wallet.
type Party struct {
	W  wallet.Interface
	ID []byte
}

// NewParty is the key of the scalar b repeated.
func NewParty(t testing.TB, b byte) Party {
	t.Helper()
	k, _ := ec.PrivateKeyFromBytes(bytes.Repeat([]byte{b}, 32))
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	return Party{W: w, ID: k.PubKey().Compressed()}
}

// Lock is d's PushDrop of fields under p's key.
func Lock(t testing.TB, p Party, d pushdrop.Derivation, fields [][]byte, sign bool) *script.Script {
	t.Helper()
	s, err := d.Lock(context.Background(), p.W, "bweb.test", fields, sign)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Coin is an input from nowhere: admission never reads a fee input.
func Coin(b byte) *transaction.TransactionInput {
	id := chainhash.Hash(bytes.Repeat([]byte{b}, 32))
	return &transaction.TransactionInput{SourceTXID: &id, SourceTxOutIndex: 0, SequenceNumber: transaction.MaxTxInSequenceNum,
		UnlockingScript: &script.Script{}}
}

// Spend is an input spending parent's output vout.
func Spend(parent *transaction.Transaction, vout uint32) *transaction.TransactionInput {
	return &transaction.TransactionInput{SourceTXID: parent.TxID(), SourceTxOutIndex: vout, SequenceNumber: transaction.MaxTxInSequenceNum,
		UnlockingScript: &script.Script{}}
}

// Rig is one site: its owner, a server, an auditor, the owner's site
// chain tree and the site id its first output names.
type Rig struct {
	T                      testing.TB
	C                      *Chain
	Owner, Server, Auditor Party
	Tree                   *transaction.Transaction
	Site                   [32]byte
}

// NewRig is a site whose chain tree is mined.
func NewRig(t testing.TB) *Rig {
	r := &Rig{T: t, C: newChain(), Owner: NewParty(t, 7), Server: NewParty(t, 5), Auditor: NewParty(t, 9)}
	r.Tree = transaction.NewTransaction()
	r.Tree.AddInput(Coin(1))
	r.Tree.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: Lock(t, r.Owner, siterec.SiteChainDerivation, [][]byte{siterec.TagFunding}, false)})
	r.C.Mine(r.Tree)
	r.Site = siterec.SiteID(r.Owner.ID, [32]byte(*r.Tree.TxID()), 0)
	return r
}

// Host is admission's view of the rig's site.
func (r *Rig) Host() siterec.Host { return siterec.Host{Site: r.Site, Headers: r.C} }

// SiteRecord is a site record of the rig's site at seq.
func (r *Rig) SiteRecord(seq uint64, prev [32]byte) *siterec.Site {
	return &siterec.Site{Site: r.Site, Bucket: "docs_kqjfmxqhtp", Owner: r.Owner.ID, BucketID: [32]byte{2}, Seq: seq, Prev: prev,
		Hosts: []string{"docs.example.com"}, Index: "index.html", Public: true, Created: 1795549580,
		OriginTxid: [32]byte(*r.Tree.TxID()), OriginVout: 0}
}

// Terms is terms of the rig's site.
func (r *Rig) Terms() *siterec.Terms {
	return &siterec.Terms{Site: r.Site, Vout: 0, Satoshis: 30000, T: 2, K: 3, Term: 7 * 24 * 3600, Deadline: 1008, CheckC: 16,
		FirstByte: 2000, Created: 1795549580, Owner: r.Owner.ID}
}

// Ad is an advertisement of the rig's server for the rig's site, expiring
// in a day from now.
func (r *Rig) Ad(now time.Time) *siterec.Advertisement {
	return &siterec.Advertisement{Host: r.Server.ID, Site: r.Site, URL: "https://192.0.2.10:8443", Location: "LAX", Country: "US",
		Expiry: uint64(now.Add(24 * time.Hour).Unix())} //nolint:gosec // a clock after 1970
}

// Outcome is a passing outcome by the rig's auditor.
func (r *Rig) Outcome() *siterec.Outcome {
	return &siterec.Outcome{Site: r.Site, AdTxid: [32]byte{6}, AdVout: 0, Token: [32]byte{8}, Samples: 16, Passed: 16, Pass: true,
		At: 1795549580, Auditor: r.Auditor.ID}
}

// Token mints a site token spending parent's output vout: the
// transaction and its token BEEF.
func (r *Rig) Token(s *siterec.Site, parent *transaction.Transaction, vout uint32) (*transaction.Transaction, []byte) {
	rec, err := s.Encode()
	if err != nil {
		r.T.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInput(Spend(parent, vout))
	tx.AddInput(Coin(2))
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: Lock(r.T, r.Owner, siterec.SiteDerivation, [][]byte{siterec.TagSite, rec}, true)})
	r.C.Mine(tx)
	beef, err := chaintoken.TokenBEEF(tx, parent)
	if err != nil {
		r.T.Fatal(err)
	}
	return tx, beef
}

// Alone is tx's BEEF with its own proof.
func Alone(t testing.TB, tx *transaction.Transaction) []byte {
	t.Helper()
	b, err := tx.BEEF()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TermsTx mints terms beside a hosting output under hostingKey.
func (r *Rig) TermsTx(tm *siterec.Terms, hostingKey Party) (*transaction.Transaction, []byte) {
	rec, err := tm.Encode()
	if err != nil {
		r.T.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInput(Coin(3))
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: tm.Satoshis, LockingScript: Lock(r.T, hostingKey, siterec.HostingDerivation, [][]byte{siterec.TagHosting}, false)})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: Lock(r.T, r.Owner, siterec.TermsDerivation, [][]byte{siterec.TagTerms, rec}, true)})
	r.C.Mine(tx)
	return tx, Alone(r.T, tx)
}

// AdTx mints the server's advertisements in one transaction, spending
// the inputs given.
func (r *Rig) AdTx(inputs []*transaction.TransactionInput, ads ...*siterec.Advertisement) (*transaction.Transaction, []byte) {
	tx := transaction.NewTransaction()
	tx.AddInput(Coin(4))
	for _, in := range inputs {
		tx.AddInput(in)
	}
	for _, a := range ads {
		rec, err := a.Encode()
		if err != nil {
			r.T.Fatal(err)
		}
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: Lock(r.T, r.Server, siterec.ServeDerivation, [][]byte{siterec.TagServe, rec}, true)})
	}
	r.C.Mine(tx)
	return tx, Alone(r.T, tx)
}

var outcomeParams = carrier.Params{Derivation: siterec.OutcomeDerivation, FundingTag: siterec.TagFunding,
	ValidatePayload: func(p []byte) error { _, err := siterec.DecodeOutcome(p); return err }}

// OutcomeTx mints an outcome carrier by the auditor and its BEEF.
func (r *Rig) OutcomeTx(o *siterec.Outcome) []byte {
	ctx := context.Background()
	fl, err := carrier.FundingLock(ctx, r.Auditor.W, "bweb.test", outcomeParams)
	if err != nil {
		r.T.Fatal(err)
	}
	tree := transaction.NewTransaction()
	tree.AddInput(Coin(5))
	tree.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: fl})
	r.C.Mine(tree)
	rec, err := o.Encode()
	if err != nil {
		r.T.Fatal(err)
	}
	tx, err := carrier.Mint(ctx, r.Auditor.W, "bweb.test", outcomeParams, rec, tree, 0)
	if err != nil {
		r.T.Fatal(err)
	}
	b, err := tx.BEEF()
	if err != nil {
		r.T.Fatal(err)
	}
	return b
}

// Forget drops a block's root, so a proof in it no longer verifies.
func (c *Chain) Forget(height uint32) { delete(c.roots, height) }
