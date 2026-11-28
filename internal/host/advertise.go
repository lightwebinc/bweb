package host

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/producer"
	"github.com/lightwebinc/bcommon/publish"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// A serving advertisement (docs/spec.md section 4) is a mined output under
// the host's key, one per host and site. The advertisements due at one
// time share a transaction: it spends one coin of the wallet for its fee
// and, for each renewal, the advertisement renewed. The change returns to
// the wallet.
//
// Before a transaction reaches the settlement leg it is written to the
// state file with the coin it spends, so a restart finishes it: sends it
// again (a leg that knows it says so), waits for its block, takes the
// change, and publishes it. Once mined it is submitted, alone with its
// proof, to the site's topic at the node's engine.

// Ad is an advertisement the host minted.
type Ad struct {
	Txid   string `json:"txid"`
	Vout   uint32 `json:"vout"`
	RawHex string `json:"rawHex"`
	// BumpHex is its proof; empty until it mined.
	BumpHex string `json:"bumpHex,omitempty"`
	Height  uint32 `json:"height,omitempty"`
	Expiry  uint64 `json:"expiry"`
	// What it says, to tell when the configuration has moved on.
	URL         string `json:"url"`
	Location    string `json:"location"`
	Country     string `json:"country"`
	Subdivision string `json:"subdivision,omitempty"`
	// Published is whether the engine has taken it on the site's topic.
	Published bool `json:"published,omitempty"`
	// Coin is the wallet coin that pays its fee, kept until it mined: the
	// wallet gave it up when the transaction was built.
	Coin *bwallet.Output `json:"coin,omitempty"`
	// Renews is the advertisement it spends, kept until it mined.
	Renews *Ad `json:"renews,omitempty"`
}

func (a *Ad) says(c *web.HostConfig) bool {
	return a.URL == c.URL && a.Location == c.Location && a.Country == c.Country && a.Subdivision == c.Subdivision
}

// State is the host's state file, ads.json: the latest advertisement of
// each site, by site id in hex.
type State struct {
	Identity string         `json:"identity"`
	Ads      map[string]*Ad `json:"ads"`
	// Races are the open races of the sites advertised, by terms
	// transaction; Payouts what the host has been paid from races.
	// Finished are the races done with, paid or not, the newest last: an
	// engine may list one a while longer, and it is not taken up again.
	Races    map[string]*Watched `json:"races,omitempty"`
	Payouts  []Payout            `json:"payouts,omitempty"`
	Finished []string            `json:"finished,omitempty"`
	// Paid is when the last term a race paid this node for each site
	// ends, Unix seconds: kept apart from Payouts, which keeps only the
	// newest payments of all sites.
	Paid map[string]int64 `json:"paid,omitempty"`
}

func statePath(data string) string { return filepath.Join(data, "ads.json") }

func loadState(data, identity string) (*State, error) {
	st := &State{Identity: identity, Ads: map[string]*Ad{}}
	raw, err := os.ReadFile(statePath(data))
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, fmt.Errorf("%s: %w", statePath(data), err)
	}
	if st.Identity != identity {
		return nil, fmt.Errorf("%s belongs to identity %s, not this wallet's %s", statePath(data), st.Identity, identity)
	}
	if st.Ads == nil {
		st.Ads = map[string]*Ad{}
	}
	return st, nil
}

// save writes the state whole, synced, then renames it into place.
func (st *State) save(data string) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := statePath(data) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, statePath(data))
}

// Advertiser keeps the host's advertisements: one for each site Served
// answers, minted when there is none, renewed before it expires or when
// what the configuration says has changed, and published to the site's
// topic. A site that stops being served is not renewed; its advertisement
// runs out.
type Advertiser struct {
	ops
	cfg  web.HostConfig
	data string
	st   *State

	// Served answers the sites to advertise, ids in hex.
	Served func() []string
	// Engine is the node's engine: where hosting terms and advertisements
	// are asked about, and where an advertisement is published unless
	// Submit names another place (an overlay bridge's facade, which
	// carries it on the plane to the other engines).
	Engine string
	Submit string
	// Now is the clock; Tick how often the advertiser looks (default 15 s).
	Now  func() time.Time
	Tick time.Duration
	// Metrics, when set, counts what the advertiser does.
	Metrics *web.Metrics

	last map[string]string // the last line logged for a site
	// owners is each site's owner key, once proven; the settle route reads
	// it too.
	ownersMu sync.Mutex
	owners   map[string][]byte
	// remits bounds the remittances the settle route checks, by address;
	// taken is the ledger of payments taken into the wallet.
	remits *web.AddrLimit
	taken  *ledger

	// SiteBytes, when set, is a served site's size as the node's store
	// lists it: what host.terms prices by. size keeps each for a while.
	SiteBytes func(ctx context.Context, site string) (uint64, error)
	size      sizes

	// rechecked is the sites whose published advertisement this run has
	// found listed by the engine (or not, and published again).
	rechecked map[string]bool
}

// NewAdvertiser is an advertiser over an opened host. cfg.URL is set.
func NewAdvertiser(ctx context.Context, h *Host, cfg web.HostConfig, engine string, served func() []string) (*Advertiser, error) {
	if cfg.URL == "" {
		return nil, errors.New("host.url is required to advertise")
	}
	if engine == "" {
		return nil, errors.New("engine.url is required to advertise: an advertisement is published at the node's engine")
	}
	st, err := loadState(cfg.Data, h.Identity())
	if err != nil {
		return nil, err
	}
	a := &Advertiser{ops: newOps(ctx, h), cfg: cfg, data: cfg.Data, st: st, Served: served, Engine: engine,
		Now: time.Now, Tick: 15 * time.Second, last: map[string]string{},
		remits: web.NewAddrLimit(remitsPerMinute), taken: newLedger(cfg.Data, st.Payouts)}
	return a, nil
}

// Ads is a copy of the advertisements held, by site.
func (a *Advertiser) Ads() map[string]Ad {
	out := map[string]Ad{}
	for site, ad := range a.st.Ads {
		out[site] = *ad
	}
	return out
}

// Run looks at once and at every tick until ctx is done.
func (a *Advertiser) Run(ctx context.Context) {
	t := time.NewTicker(a.Tick)
	defer t.Stop()
	for {
		a.Pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// due is an advertisement to mint: a site's first, or prev's successor.
type due struct {
	site  string
	prev  *Ad
	until uint64
}

// Pass does what is due once: finishes what a previous run or pass left
// unmined, a transaction at a time, publishes what is mined and not yet
// taken, then mints every advertisement that is due in one transaction (in
// several past siterec.MaxAdsPerTx), so a node's sites take one block and
// one coin however many they are.
func (a *Advertiser) Pass(ctx context.Context) {
	a.readTip(ctx)
	a.Metrics.Wallet(a.h.Balance())
	sites := map[string]bool{}
	for _, s := range a.Served() {
		sites[s] = true
	}
	for s := range a.st.Ads {
		if !sites[s] {
			sites[s] = false // held, not served: finished, never renewed
		}
	}
	order := make([]string, 0, len(sites))
	for s := range sites {
		order = append(order, s)
	}
	sort.Strings(order)
	// A site whose transaction did not finish in this pass waits for the
	// next one, whatever became of it.
	wait := map[string]bool{}
	for _, g := range a.unmined() {
		if ctx.Err() != nil {
			return
		}
		if err := a.finish(ctx, g); err != nil && ctx.Err() == nil {
			for _, site := range g {
				wait[site] = true
				a.say(site, "site %s: %v", site, err)
			}
		}
	}
	var dues []due
	for _, site := range order {
		if ctx.Err() != nil {
			return
		}
		ad := a.st.Ads[site]
		if wait[site] || (ad != nil && ad.BumpHex == "") {
			continue
		}
		// Once a start: an advertisement marked published that its engine
		// no longer lists (the engine lost its state, or the site's topic
		// changed) is published again, not left until its renewal. One past
		// its expiry is no candidate anywhere, and is left alone.
		live := ad != nil && ad.Expiry > uint64(a.Now().Unix()) //nolint:gosec // a clock after 1970
		if live && ad.Published && !a.rechecked[site] {
			if held, err := a.adHeld(ctx, site, ad); err == nil {
				if a.rechecked == nil {
					a.rechecked = map[string]bool{}
				}
				a.rechecked[site] = true
				if !held {
					a.say(site, "site %s: advertisement %s is not listed by the engine; publishing it again", site, ad.Txid)
					ad.Published = false
				}
			}
		}
		if live && !ad.Published {
			// One the engine will not take is still renewed in its time.
			if err := a.publish(ctx, site, ad); err != nil && ctx.Err() == nil {
				a.say(site, "site %s: %v", site, err)
			}
		}
		if !sites[site] {
			continue
		}
		d, err := a.due(ctx, site, ad)
		if err != nil {
			if ctx.Err() == nil {
				a.say(site, "site %s: %v", site, err)
			}
			continue
		}
		if d != nil {
			dues = append(dues, *d)
		}
	}
	// Before anything is minted: a mint that cannot be paid for ends the
	// pass, and a payment waiting to be taken may be what pays for it.
	a.watch(ctx)
	for len(dues) > 0 && ctx.Err() == nil {
		n := min(len(dues), siterec.MaxAdsPerTx)
		minted, err := a.mint(ctx, dues[:n])
		if err != nil || minted == 0 {
			// Nothing could be built or paid for: the rest waits with it.
			if err != nil && ctx.Err() == nil {
				for _, d := range dues[:n] {
					a.say(d.site, "site %s: %v", d.site, err)
				}
			}
			return
		}
		dues = dues[minted:]
	}
}

// unmined is the sites of each transaction the state holds unmined, in the
// order of their outputs, the transactions in the order of their ids.
func (a *Advertiser) unmined() [][]string {
	by := map[string][]string{}
	for site, ad := range a.st.Ads {
		if ad.BumpHex == "" {
			by[ad.Txid] = append(by[ad.Txid], site)
		}
	}
	txids := make([]string, 0, len(by))
	for txid := range by {
		txids = append(txids, txid)
	}
	sort.Strings(txids)
	out := make([][]string, 0, len(txids))
	for _, txid := range txids {
		g := by[txid]
		sort.Slice(g, func(i, j int) bool { return a.st.Ads[g[i]].Vout < a.st.Ads[g[j]].Vout })
		out = append(out, g)
	}
	return out
}

// say logs a line for a site unless it is the last one logged for it.
func (a *Advertiser) say(site, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if a.last[site] != line {
		a.last[site] = line
		a.Logf("bweb: advertise: %s", line)
	}
}

// due is the advertisement site needs now, nil when the one held (ad, mined)
// still says what the configuration says and is not yet inside the renewal
// margin, or when nothing is to be advertised.
func (a *Advertiser) due(ctx context.Context, site string, ad *Ad) (*due, error) {
	now := uint64(a.Now().Unix())                                                         //nolint:gosec // a clock after 1970
	if ad != nil && ad.says(&a.cfg) && ad.Expiry > now+uint64(a.cfg.RenewBeforeSeconds) { //nolint:gosec // checked positive
		return nil, nil
	}
	// A term a race paid this node for runs on after the race is closed:
	// the node goes on advertising the site through it, so the publisher
	// can audit it.
	if a.cfg.Advertise == "terms" && a.paidThrough(site) <= int64(now) { //nolint:gosec // a clock after 1970
		open, err := a.termsOpen(ctx, site)
		if err != nil {
			return nil, fmt.Errorf("asking the engine for hosting terms: %w", err)
		}
		if !open {
			if ad == nil || ad.Expiry <= now {
				a.say(site, "site %s: no hosting terms open; not advertised", site)
			}
			return nil, nil
		}
	}
	return &due{site: site, prev: ad, until: now + uint64(a.cfg.TermSeconds)}, nil //nolint:gosec // checked positive
}

// termsOpen asks the engine whether the site has hosting terms open, and
// holds each answer to the host's own chain view. An engine never learns
// that a race settled or was reclaimed (a payment carries no bweb record,
// spec section 8), so terms it answers may be closed: terms whose hosting
// output the chain shows spent by a mined transaction are not open. With
// host.terms set, each race is held to the node's own terms (openTerms),
// and one that cannot be checked now is not open. Without them, terms the
// chain cannot answer for, or an answer that does not read as terms,
// count as open, as the engine's word did before: a host that cannot ask
// goes on advertising rather than dropping out of a race.
func (a *Advertiser) termsOpen(ctx context.Context, site string) (bool, error) {
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	answers, err := lookup.Query(qctx, nil, a.Engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "terms", "site": site}})
	cancel()
	if err != nil {
		return false, err
	}
	if len(answers) == 0 {
		return false, nil
	}
	if a.cfg.Terms != nil {
		// The node's own terms decide, each race held to them; each step
		// is bounded on its own, the site's size longest.
		var txs []*transaction.Transaction
		for _, o := range answers[0].Answer.Outputs {
			if tx, err := transaction.NewTransactionFromBEEF(o.Beef); err == nil {
				txs = append(txs, tx)
			}
		}
		return a.openTerms(ctx, site, txs), nil
	}
	ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, o := range answers[0].Answer.Outputs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			return true, nil
		}
		t, _, err := siterec.ReadTerms(tx)
		if err != nil {
			return true, nil
		}
		if closed, err := a.hostingSpent(ctx, tx.TxID().String(), t.Vout); err != nil || !closed {
			return true, nil
		}
	}
	return false, nil
}

// hostingSpent reports whether a mined transaction spent a hosting output:
// the race it funded settled or was reclaimed. A spend not mined yet is
// not known, and an error.
func (a *Advertiser) hostingSpent(ctx context.Context, txid string, vout uint32) (bool, error) {
	if a.h.View == nil || a.h.View.Chain == nil {
		return false, errors.New("no chain view")
	}
	by, err := a.h.View.Chain.Spender(ctx, txid, vout)
	if err != nil || by == "" {
		return false, err
	}
	if mp, _, err := a.h.View.Chain.Proof(ctx, by); err != nil || mp == nil {
		return false, fmt.Errorf("spent by %s, which has not mined", by)
	}
	return true, nil
}

// item is one advertisement of a transaction being built.
type item struct {
	due
	lock *script.Script
	prev *mint.Input
	size int // what it adds to the transaction, roughly
}

// prepare builds what one advertisement puts in a transaction: its output's
// lock and, for a renewal, the input that spends the advertisement renewed.
// A renewal spends what it renews, so it is its successor and keeps its
// first sight. One that has run out is renewed all the same: its output is
// still the host's to spend. parents holds each transaction renewed from,
// so two advertisements of one transaction share it.
func (a *Advertiser) prepare(ctx context.Context, d due, host []byte, parents map[string]*transaction.Transaction) (*item, error) {
	id, err := hex.DecodeString(d.site)
	if err != nil || len(id) != 32 {
		return nil, fmt.Errorf("not a site id")
	}
	w := a.h.Wallet
	rec, err := (&siterec.Advertisement{Host: host, Site: [32]byte(id), URL: a.cfg.URL, Location: a.cfg.Location,
		Country: a.cfg.Country, Subdivision: a.cfg.Subdivision, Expiry: d.until}).Encode()
	if err != nil {
		return nil, fmt.Errorf("advertisement: %w", err)
	}
	lock, err := siterec.ServeDerivation.Lock(ctx, w, w.Originator, [][]byte{siterec.TagServe, rec}, true)
	if err != nil {
		return nil, fmt.Errorf("advertisement: %w", err)
	}
	it := &item{due: d, lock: lock, size: len(rec) + 150}
	if d.prev != nil {
		ptx := parents[d.prev.Txid]
		if ptx == nil {
			if ptx, err = funding.Rebuild(d.prev.RawHex, d.prev.BumpHex, ""); err != nil {
				return nil, fmt.Errorf("the advertisement to renew: %w", err)
			}
			parents[d.prev.Txid] = ptx
		}
		it.prev = &mint.Input{Tx: ptx, Vout: d.prev.Vout, Unlocker: siterec.ServeDerivation.Unlocker(ctx, w, w.Originator)}
		it.size += 200
	}
	return it, nil
}

// adsTx builds and signs a transaction of advertisements: the outputs
// renewed are spent first, in the order of their successors, then the coin
// that pays; the advertisements are the first outputs, one satoshi each,
// then the change. Change below the dust threshold is left to the fee.
func adsTx(items []*item, coin mint.Input, change *script.Script, fees mint.Fees) (*transaction.Transaction, error) {
	fee, err := fees.For(0)
	if err != nil {
		return nil, err
	}
	dust := fees.Dust
	if dust == 0 {
		dust = fees.Floor
	}
	spendable := func(in *mint.Input) bool {
		return in != nil && in.Tx != nil && in.Unlocker != nil && int(in.Vout) < len(in.Tx.Outputs) && in.Tx.Outputs[in.Vout] != nil
	}
	if !spendable(&coin) {
		return nil, errors.New("the coin that pays is not an output of its transaction")
	}
	for _, it := range items {
		if it.prev != nil && !spendable(it.prev) {
			return nil, fmt.Errorf("site %s: the advertisement to renew is not an output of its transaction", it.site)
		}
	}
	for pass := 0; pass < 6; pass++ {
		tx := transaction.NewTransaction()
		var in uint64
		for _, it := range items {
			if it.prev != nil {
				tx.AddInputFromTx(it.prev.Tx, it.prev.Vout, it.prev.Unlocker)
				in += it.prev.Tx.Outputs[it.prev.Vout].Satoshis
			}
		}
		tx.AddInputFromTx(coin.Tx, coin.Vout, coin.Unlocker)
		in += coin.Tx.Outputs[coin.Vout].Satoshis
		for _, it := range items {
			tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: it.lock})
		}
		out := uint64(len(items))
		if in < out+fee {
			return nil, &mint.InsufficientError{Inputs: in, Outputs: out, Fee: fee}
		}
		if rest := in - out - fee; rest >= dust {
			tx.AddOutput(&transaction.TransactionOutput{Satoshis: rest, LockingScript: change})
		}
		if err := tx.Sign(); err != nil {
			return nil, err
		}
		need, err := fees.For(tx.Size())
		if err != nil {
			return nil, err
		}
		if need <= fee {
			return tx, nil
		}
		// A signature can grow by a byte or two between passes.
		if fee, err = fees.For(tx.Size() + 2*len(tx.Inputs)); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("the fee did not settle")
}

// mint builds one transaction for the advertisements due, as many of them
// from the first as a coin of the wallet pays for, records it, and carries
// it through. It answers how many of batch it took up: those are minted or
// were said to be unmintable; the rest are still due.
func (a *Advertiser) mint(ctx context.Context, batch []due) (int, error) {
	signer := a.h.Wallet.Signer()
	host, err := hex.DecodeString(signer.IdentityHex())
	if err != nil {
		return 0, err
	}
	parents := map[string]*transaction.Transaction{}
	var items []*item
	for _, d := range batch {
		it, err := a.prepare(ctx, d, host, parents)
		if err != nil {
			a.say(d.site, "site %s: %v", d.site, err)
			continue
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return len(batch), nil
	}
	change, err := signer.FundScript()
	if err != nil {
		return 0, err
	}
	// From here to the save below the wallet has given up a coin that no
	// file names yet. A stop in between leaves the coin on the chain and
	// out of the wallet: bweb fund -txid with its transaction takes it
	// back. Everything slow is done before the coin is taken.
	//
	// A wallet whose coins are too small for them all pays for the first
	// half, and so on down to one: the rest are due again at the next pass.
	payer := a.newPayer()
	var fee mint.Input
	for {
		size := 0
		for _, it := range items {
			size += it.size
		}
		need := uint64(len(items)) + a.room(size)
		if fee, err = payer.TakeAtLeast(ctx, need); err == nil {
			break
		}
		var none *producer.NoCoinError
		if !errors.As(err, &none) {
			return 0, err
		}
		if len(items) == 1 {
			return 0, a.noCoin(none, need, err)
		}
		items = items[:len(items)/2]
	}
	// What was taken up of the batch: through the last item kept.
	taken := len(batch)
	if last := items[len(items)-1].site; last != batch[len(batch)-1].site {
		for i, d := range batch {
			if d.site == last {
				taken = i + 1
			}
		}
	}
	tx, err := adsTx(items, fee, change, a.fees)
	if err != nil {
		payer.GiveBack()
		return 0, fmt.Errorf("advertisement transaction: %w", err)
	}
	coin, ok := payer.Reserved(fee)
	if !ok {
		payer.GiveBack()
		return 0, errors.New("the wallet did not say which coin it gave")
	}
	// On disk before it is sent: the wallet has given the coin up.
	txid, raw := tx.TxID().String(), hex.EncodeToString(tx.Bytes())
	group := make([]string, len(items))
	for i, it := range items {
		c := coin
		a.st.Ads[it.site] = &Ad{Txid: txid, Vout: uint32(i), RawHex: raw, Expiry: it.until, //nolint:gosec // at most MaxAdsPerTx
			URL: a.cfg.URL, Location: a.cfg.Location, Country: a.cfg.Country, Subdivision: a.cfg.Subdivision, Renews: it.due.prev, Coin: &c}
		group[i] = it.site
	}
	if err := a.st.save(a.data); err != nil {
		for _, it := range items {
			if it.due.prev != nil {
				a.st.Ads[it.site] = it.due.prev
			} else {
				delete(a.st.Ads, it.site)
			}
		}
		payer.GiveBack()
		return 0, fmt.Errorf("state: %w", err)
	}
	for _, it := range items {
		what := "advertisement"
		if it.due.prev != nil {
			what = "renewal"
		}
		a.Metrics.Ad("minted")
		a.say(it.site, "site %s: %s %s:%d minted, expiry %d", it.site, what, txid, a.st.Ads[it.site].Vout, it.until)
	}
	if err := a.settle(ctx, group, tx); err != nil && ctx.Err() == nil {
		for _, site := range group {
			a.say(site, "site %s: %v", site, err)
		}
	}
	return taken, nil
}

// finish carries a transaction a previous pass or run left unmined: rebuilt
// with what it spends, sent again and waited for. group is the sites the
// state still holds of it, in the order of their outputs. Each input is
// given its source by the output it spends, so a group that has lost sites
// (drop settles each on its own) is rebuilt as well as a whole one.
func (a *Advertiser) finish(ctx context.Context, group []string) error {
	first := a.st.Ads[group[0]]
	tx, err := transaction.NewTransactionFromHex(first.RawHex)
	if err != nil {
		return fmt.Errorf("advertisement %s in the state: %w", first.Txid, err)
	}
	input := func(txid string, vout uint32) *transaction.TransactionInput {
		for _, in := range tx.Inputs {
			if in.SourceTXID != nil && in.SourceTXID.String() == txid && in.SourceTxOutIndex == vout {
				return in
			}
		}
		return nil
	}
	parents := map[string]*transaction.Transaction{}
	for _, site := range group {
		prev := a.st.Ads[site].Renews
		if prev == nil {
			continue
		}
		in := input(prev.Txid, prev.Vout)
		if in == nil {
			return fmt.Errorf("advertisement %s in the state does not spend the one it renews for site %s", first.Txid, site)
		}
		ptx := parents[prev.Txid]
		if ptx == nil {
			if ptx, err = funding.Rebuild(prev.RawHex, prev.BumpHex, ""); err != nil {
				return fmt.Errorf("the advertisement %s renews: %w", first.Txid, err)
			}
			parents[prev.Txid] = ptx
		}
		in.SourceTransaction = ptx
	}
	if first.Coin != nil {
		if in := input(first.Coin.TxID, first.Coin.Vout); in != nil {
			ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
			ptx, err := a.newPayer().Parent(ctx2, *first.Coin)
			cancel()
			if err != nil {
				return fmt.Errorf("the coin advertisement %s spends: %w", first.Txid, err)
			}
			in.SourceTransaction = ptx
		}
	}
	return a.settle(ctx, group, tx)
}

// settle carries a transaction of advertisements through: sent, waited for,
// its change taken, each advertisement published. One the network will
// never mine is dropped; one not mined yet stays in the state for the next
// pass. An advertisement the engine does not take is said, not an error:
// it is mined, and a later pass publishes it.
func (a *Advertiser) settle(ctx context.Context, group []string, tx *transaction.Transaction) error {
	txid := a.st.Ads[group[0]].Txid
	mp, height, what, err := a.ops.settle(ctx, "advertisement", tx)
	switch what {
	case refusedForGood:
		if derr := a.drop(ctx, group); derr != nil {
			return fmt.Errorf("advertisement %s was refused (%w) and is kept until the chain answers: %w", txid, err, derr)
		}
		return fmt.Errorf("advertisement %s was refused and is dropped: %w", txid, err)
	case pending:
		return fmt.Errorf("advertisement %s is not mined yet: %w", txid, err)
	}
	bump := funding.BumpHex(mp)
	for _, site := range group {
		ad := a.st.Ads[site]
		ad.BumpHex, ad.Height, ad.Coin, ad.Renews = bump, height, nil, nil
	}
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	for _, site := range group {
		a.Metrics.Ad("mined")
		a.say(site, "site %s: advertisement %s mined at height %d", site, txid, height)
		if err := a.submit(ctx, site, a.st.Ads[site]); err != nil && ctx.Err() == nil {
			a.say(site, "site %s: %v", site, err)
		}
	}
	// One write for them all. A stop before it publishes again, and an
	// engine that holds an advertisement says so.
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	return nil
}

// drop forgets a transaction of advertisements that will never mine. Its
// coin returns to the wallet when the chain shows it unspent, and is
// forgotten when a mined transaction spent it. Each advertisement it
// renewed stands again when that one's output is unspent; when a mined
// transaction spent it, the site has none and the next pass mints afresh.
//
// Each site is settled on what the chain says of its own advertisement. A
// site the chain does not answer for, or whose advertisement is spent by a
// transaction not yet mined, keeps its place in the dropped transaction
// and is asked about again at the next pass; the other sites do not wait
// for it. A coin the chain does not answer for changes nothing for anyone:
// the state must go on naming it.
func (a *Advertiser) drop(ctx context.Context, group []string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second+time.Duration(len(group))*2*time.Second)
	defer cancel()
	first := a.st.Ads[group[0]]
	stands := map[string]*Ad{}
	var unknown []string
	var why error
	for _, site := range group {
		prev := a.st.Ads[site].Renews
		if prev == nil {
			continue
		}
		spent, err := a.spent(ctx, first.Txid, prev.Txid, prev.Vout)
		switch {
		case err != nil:
			unknown = append(unknown, site)
			why = fmt.Errorf("the advertisement it renews for site %s: %w", site, err)
		case !spent:
			stands[site] = prev
		}
	}
	// Now the coin, then the state. Returning a coin twice changes
	// nothing, and the sites kept go on naming it.
	if err := a.returnCoin(ctx, first.Txid, first.Coin); err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, site := range unknown {
		kept[site] = true
	}
	for _, site := range group {
		if kept[site] {
			continue
		}
		a.Metrics.Ad("dropped")
		if prev := stands[site]; prev != nil {
			a.st.Ads[site] = prev
		} else {
			delete(a.st.Ads, site)
		}
	}
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%d of its %d site(s) wait for the chain: %w", len(unknown), len(group), why)
	}
	return nil
}

// adHeld asks the engine whether it holds the advertisement.
func (a *Advertiser) adHeld(ctx context.Context, site string, ad *Ad) (bool, error) {
	answers, err := lookup.Query(ctx, nil, a.Engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "ads", "site": site}})
	if err != nil || len(answers) == 0 {
		return false, err
	}
	for _, o := range answers[0].Answer.Outputs {
		if tx, err := transaction.NewTransactionFromBEEF(o.Beef); err == nil && tx.TxID().String() == ad.Txid && o.OutputIndex == ad.Vout {
			return true, nil
		}
	}
	return false, nil
}

// publish submits a mined advertisement and records that the engine took
// it.
func (a *Advertiser) publish(ctx context.Context, site string, ad *Ad) error {
	if err := a.submit(ctx, site, ad); err != nil {
		return err
	}
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	return nil
}

// submit submits a mined advertisement, with its transaction's proof, to
// the site's topic at the engine, and marks it published. An engine that
// holds it already says so. The caller saves the state.
func (a *Advertiser) submit(ctx context.Context, site string, ad *Ad) error {
	tx, err := funding.Rebuild(ad.RawHex, ad.BumpHex, "")
	if err != nil {
		return err
	}
	beef, err := tx.BEEF()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	to := a.Engine
	if a.Submit != "" {
		to = a.Submit
	}
	res, err := (&publish.Facade{Base: to}).Submit(ctx, siteTopic(site), beef)
	if err != nil {
		return fmt.Errorf("publishing advertisement %s: %w", ad.Txid, err)
	}
	// An engine that admits nothing answers as it does for an object it
	// holds already, and as it does for a topic it does not carry: only
	// one that lists the advertisement holds it.
	if len(res.Admitted) == 0 {
		held, err := a.adHeld(ctx, site, ad)
		if err != nil {
			return fmt.Errorf("publishing advertisement %s: the engine admitted nothing, and asking whether it holds it: %w", ad.Txid, err)
		}
		if !held {
			return fmt.Errorf("publishing advertisement %s: the engine admitted nothing and does not list it (is the site in the engine's BWEB_SITES?)", ad.Txid)
		}
	}
	ad.Published = true
	a.Metrics.Ad("published")
	a.say(site, "site %s: advertisement %s published, expiry %d", site, ad.Txid, ad.Expiry)
	return nil
}
