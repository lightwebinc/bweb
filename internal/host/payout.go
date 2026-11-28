package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/siterec"
)

// A host is paid by a race's settlement (docs/spec.md section 7): one
// output, locked to the key BRC-29 derives for the host under the
// publisher's key, from the race's commitment and the host's rank. Every
// part of that derivation is public or the host's own, so a host needs no
// message to find its payment: it remembers the races open for the sites
// it advertises, watches each hosting output, and when one is spent looks
// in the spending transaction for the output of each rank it could hold.

// maxWatched bounds the races a host remembers.
const maxWatched = 256

// Watched is a race a host may be paid from.
type Watched struct {
	Site      string `json:"site"`
	Txid      string `json:"txid"` // the terms transaction
	Vout      uint32 `json:"vout"` // its hosting output
	TermsVout uint32 `json:"termsVout"`
	Owner     string `json:"owner"` // the publisher's key
	K         int    `json:"k"`
	Satoshis  uint64 `json:"satoshis"`
	Term      uint64 `json:"term,omitempty"`
	Seen      int64  `json:"seen"`
}

// Payout is a payment a host took from a race's settlement.
type Payout struct {
	Site     string `json:"site"`
	Race     string `json:"race"`
	Txid     string `json:"txid"`
	Vout     uint32 `json:"vout"`
	Rank     int    `json:"rank"`
	Satoshis uint64 `json:"satoshis"`
	Height   uint32 `json:"height"`
	// Until is when the term this payment bought ends, by this node's
	// clock: until then the node keeps advertising the site, whatever
	// races are open, so it stays a server the publisher can audit.
	Until int64 `json:"until,omitempty"`
}

// Payouts is a copy of the payments the host has taken.
func (a *Advertiser) Payouts() []Payout { return append([]Payout(nil), a.st.Payouts...) }

// watch remembers the races open for the sites the host advertises, and
// takes the host's payment from each one that has settled.
func (a *Advertiser) watch(ctx context.Context) {
	// What remittances paid first: a race they finished is not watched.
	a.takeRemitted()
	changed := false
	sites := make([]string, 0, len(a.st.Ads))
	for site, ad := range a.st.Ads {
		if ad.BumpHex != "" {
			sites = append(sites, site)
		}
	}
	sort.Strings(sites)
	for _, site := range sites {
		if ctx.Err() != nil {
			return
		}
		seen, err := a.remember(ctx, site)
		changed = changed || seen
		if err != nil {
			// An engine that does not answer is not asked for every
			// other site in the same pass.
			break
		}
	}
	ids := make([]string, 0, len(a.st.Races))
	for id := range a.st.Races {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		done, err := a.collect(ctx, a.st.Races[id])
		if err != nil {
			a.say("race "+id, "race %s: %v", id, err)
			continue
		}
		if done {
			a.finishRace(id)
			changed = true
		}
	}
	if changed {
		if err := a.st.save(a.data); err != nil {
			a.Logf("bweb: state: %v", err)
		}
	}
}

// remember asks the engine for a site's open terms and records each one
// that proves itself: mined under the host's own headers, well formed,
// signed by its owner, for this site.
func (a *Advertiser) remember(ctx context.Context, site string) (bool, error) {
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	answers, err := lookup.Query(qctx, nil, a.Engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "terms", "site": site}})
	if err != nil || len(answers) == 0 {
		return false, err
	}
	sid, _ := hex.DecodeString(site)
	changed := false
	var owner []byte
	for _, o := range answers[0].Answer.Outputs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		id := tx.TxID().String()
		if a.st.Races[id] != nil || slices.Contains(a.st.Finished, id) {
			continue
		}
		t, at, err := siterec.ReadTerms(tx)
		if err != nil || hex.EncodeToString(t.Site[:]) != hex.EncodeToString(sid) {
			continue
		}
		// Terms are the site owner's or nobody's: anyone can mint terms
		// that name a site, and a host watches only its owner's.
		if owner == nil {
			if owner = a.siteOwner(qctx, site); owner == nil {
				return changed, nil
			}
		}
		if !bytes.Equal(t.Owner, owner) {
			continue
		}
		if ok, err := chaintoken.MinedCheck(qctx, tx, a.h.View.Headers); err != nil || !ok {
			continue
		}
		if len(a.st.Races) >= maxWatched {
			a.forgetOldest()
		}
		if a.st.Races == nil {
			a.st.Races = map[string]*Watched{}
		}
		a.st.Races[id] = &Watched{Site: site, Txid: id, Vout: t.Vout, TermsVout: at, Owner: hex.EncodeToString(t.Owner),
			K: int(t.K), Satoshis: t.Satoshis, Term: t.Term, Seen: a.Now().Unix()} //nolint:gosec // bounded by the record
		a.Logf("bweb: site %s: race %s open: %d satoshis to the first %d of at least %d", site, id, t.Satoshis, t.K, t.T)
		changed = true
	}
	return changed, nil
}

// siteOwner is the key of a site's owner, read from the site's token as
// the engine answers it and held to the site's id: the id is a hash over
// the owner's key and the outpoint the chain began with, so a token that
// names another owner cannot carry this site's id. It is asked once a
// site. Nil when the engine does not answer one that holds.
func (a *Advertiser) siteOwner(ctx context.Context, site string) []byte {
	a.ownersMu.Lock()
	o := a.owners[site]
	a.ownersMu.Unlock()
	if o != nil {
		return o
	}
	answers, err := lookup.Query(ctx, nil, a.Engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "site", "site": site}})
	if err != nil || len(answers) == 0 {
		return nil
	}
	for _, o := range answers[0].Answer.Outputs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		rec, _, err := siterec.ReadSite(tx)
		if err != nil {
			continue
		}
		id := siterec.SiteID(rec.Owner, rec.OriginTxid, rec.OriginVout)
		if hex.EncodeToString(id[:]) != site || hex.EncodeToString(rec.Site[:]) != site {
			continue
		}
		a.ownersMu.Lock()
		if a.owners == nil {
			a.owners = map[string][]byte{}
		}
		a.owners[site] = rec.Owner
		a.ownersMu.Unlock()
		return rec.Owner
	}
	return nil
}

func (a *Advertiser) forgetOldest() {
	var oldest string
	for id, w := range a.st.Races {
		if oldest == "" || w.Seen < a.st.Races[oldest].Seen || (w.Seen == a.st.Races[oldest].Seen && id < oldest) {
			oldest = id
		}
	}
	delete(a.st.Races, oldest)
}

// collect looks at one remembered race. Its hosting output unspent, it
// waits. Spent, the spending transaction is read for an output locked to
// the key of each rank this host could hold; one found is taken into the
// wallet once its transaction has mined. It answers whether the race is
// finished with: paid, or spent with nothing for this host.
func (a *Advertiser) collect(ctx context.Context, w *Watched) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	by, err := a.h.View.Chain.Spender(cctx, w.Txid, w.Vout)
	if err != nil || by == "" {
		return false, nil //nolint:nilerr // a chain that does not answer is asked again
	}
	raw, err := a.h.View.Chain.TxRaw(cctx, by)
	if err != nil {
		return false, fmt.Errorf("the transaction that spends its hosting output, %s: %w", by, err)
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil || tx.TxID().String() != by {
		return false, fmt.Errorf("the chain answered other bytes for %s", by)
	}
	spends := false
	for _, in := range tx.Inputs {
		if in.SourceTXID != nil && in.SourceTXID.String() == w.Txid && in.SourceTxOutIndex == w.Vout {
			spends = true
		}
	}
	if !spends {
		return false, fmt.Errorf("%s does not spend its hosting output", by)
	}
	th, err := chainHash(w.Txid)
	if err != nil {
		return true, nil //nolint:nilerr // a record that cannot be read is dropped
	}
	c := siterec.TermsCommitment(th, w.TermsVout)
	signer := a.h.Wallet.Signer()
	var found *bwallet.Output
	rank := 0
	for k := 1; k <= w.K && found == nil; k++ {
		d := &bwallet.Derivation{SecurityLevel: int(bwallet.PaymentProtocol.SecurityLevel), Protocol: bwallet.PaymentProtocol.Protocol,
			KeyID: bwallet.PaymentKeyID(storerec.DerivationPrefix(c), storerec.DerivationSuffix(k)), CounterpartyHex: w.Owner, OwnerHex: signer.IdentityHex()}
		want, err := signer.DerivedScript(cctx, d)
		if err != nil {
			return false, err
		}
		for i, o := range tx.Outputs {
			if o != nil && o.LockingScript != nil && o.LockingScript.String() == want.String() {
				found = &bwallet.Output{TxID: by, Vout: uint32(i), Satoshis: o.Satoshis, LockingScript: want.String(), Raw: tx.Hex(), Derivation: d} //nolint:gosec // an output index
				rank = k
				break
			}
		}
	}
	mp, height, err := a.h.View.Chain.Proof(cctx, by)
	if err != nil || mp == nil {
		// Not mined yet: whether this host is paid is decided once it is.
		return false, nil //nolint:nilerr // asked again
	}
	if found == nil {
		a.Logf("bweb: site %s: race %s was spent by %s with no output for this host", w.Site, w.Txid, by)
		return true, nil
	}
	found.Height, found.Bump = height, funding.BumpHex(mp)
	// The wallet first, then the state: a stop between the two leaves the
	// race watched, and the next pass adds the same outpoint, which the
	// wallet holds once (bwallet.Pool.Add keys by outpoint), and records
	// the payment then.
	if _, err := a.h.Wallet.Pool.Add(*found); err != nil {
		return false, fmt.Errorf("taking its payment %s.%d into the wallet: %w", by, found.Vout, err)
	}
	// Kept, so a remittance for it sent later is not taken again.
	if err := a.taken.add(outpoint(by, found.Vout)); err != nil {
		return false, fmt.Errorf("the ledger of payments taken: %w", err)
	}
	if a.paid(by, found.Vout) {
		// A remittance took it first.
		return true, nil
	}
	a.addPayout(Payout{Site: w.Site, Race: w.Txid, Txid: by, Vout: found.Vout, Rank: rank, Satoshis: found.Satoshis, Height: height,
		Until: a.Now().Unix() + int64(w.Term)}) //nolint:gosec // a term is at most 366 days
	a.Logf("bweb: site %s: paid %d satoshis at rank %d by race %s (%s.%d)", w.Site, found.Satoshis, rank, w.Txid, by, found.Vout)
	return true, nil
}

// paidThrough is when the last term a race paid this node for the site
// ends, Unix seconds; zero when none did.
func (a *Advertiser) paidThrough(site string) int64 {
	until := a.st.Paid[site]
	for _, p := range a.st.Payouts {
		if p.Site == site && p.Until > until {
			until = p.Until
		}
	}
	return until
}
