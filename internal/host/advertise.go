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
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/producer"
	"github.com/lightwebinc/bcommon/publish"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// A serving advertisement (docs/spec.md section 4) is a mined output under
// the host's key, one per host and site, in a transaction of its own that
// spends one coin of the wallet for its fee and, for a renewal, the
// advertisement it renews. The change returns to the wallet.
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
	h    *Host
	cfg  web.HostConfig
	data string
	st   *State
	fees mint.Fees
	tip  uint32

	// Served answers the sites to advertise, ids in hex.
	Served func() []string
	// Engine is the node's engine: where an advertisement is published
	// and hosting terms are asked about.
	Engine string
	// Now is the clock; Tick how often the advertiser looks (default 15 s).
	Now  func() time.Time
	Tick time.Duration
	Logf func(string, ...any)
	// Wait is how long a pass waits for one block (default settleWait) and
	// Poll how often it asks (default a second).
	Wait, Poll time.Duration

	last map[string]string // the last line logged for a site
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
	a := &Advertiser{h: h, cfg: cfg, data: cfg.Data, st: st, fees: h.View.Fees(ctx), Served: served, Engine: engine,
		Now: time.Now, Tick: 15 * time.Second, Logf: func(string, ...any) {}, Wait: settleWait, Poll: time.Second, last: map[string]string{}}
	return a, nil
}

// newPayer is a payer for one transaction. A Payer remembers every coin it
// took, and its GiveBack returns them all, spent ones included: one that
// outlived a transaction would hand the wallet back coins the chain has
// spent.
func (a *Advertiser) newPayer() *producer.Payer {
	signer := a.h.Wallet.Signer()
	return &producer.Payer{Pool: a.h.Wallet.Pool, Keys: map[string]*bwallet.Signer{signer.IdentityHex(): signer},
		Settler: a.h.View.Settler, Chain: a.h.View.Chain, Fees: a.fees, Tip: a.tip, Timeout: a.Wait, Poll: a.Poll,
		Note: func(f string, args ...any) { a.Logf("bweb: wallet: "+f, args...) }}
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

// Pass does what is due once, a site at a time: finishes what a previous
// run or pass left unmined or unpublished, then mints or renews.
func (a *Advertiser) Pass(ctx context.Context) {
	if tip, err := a.h.View.Tip.CurrentHeight(ctx); err == nil {
		a.tip = tip
	}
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
	for _, site := range order {
		if ctx.Err() != nil {
			return
		}
		if err := a.site(ctx, site, sites[site]); err != nil && ctx.Err() == nil {
			a.say(site, "site %s: %v", site, err)
		}
	}
}

// say logs a line for a site unless it is the last one logged for it.
func (a *Advertiser) say(site, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if a.last[site] != line {
		a.last[site] = line
		a.Logf("bweb: advertise: %s", line)
	}
}

func (a *Advertiser) site(ctx context.Context, site string, served bool) error {
	ad := a.st.Ads[site]
	if ad != nil && ad.BumpHex == "" {
		if err := a.finish(ctx, site, ad); err != nil {
			return err
		}
		ad = a.st.Ads[site]
	}
	if ad != nil && !ad.Published {
		// One the engine will not take is still renewed in its time.
		if err := a.publish(ctx, site, ad); err != nil && ctx.Err() == nil {
			a.say(site, "site %s: %v", site, err)
		}
	}
	if !served {
		return nil
	}
	now := uint64(a.Now().Unix())                                                         //nolint:gosec // a clock after 1970
	if ad != nil && ad.says(&a.cfg) && ad.Expiry > now+uint64(a.cfg.RenewBeforeSeconds) { //nolint:gosec // checked positive
		return nil
	}
	if a.cfg.Advertise == "terms" {
		open, err := a.termsOpen(ctx, site)
		if err != nil {
			return fmt.Errorf("asking the engine for hosting terms: %w", err)
		}
		if !open {
			if ad == nil || ad.Expiry <= now {
				a.say(site, "site %s: no hosting terms open; not advertised", site)
			}
			return nil
		}
	}
	return a.mint(ctx, site, ad, now+uint64(a.cfg.TermSeconds)) //nolint:gosec // checked positive
}

// termsOpen asks the engine whether the site has hosting terms open.
func (a *Advertiser) termsOpen(ctx context.Context, site string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	answers, err := lookup.Query(ctx, nil, a.Engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "terms", "site": site}})
	if err != nil {
		return false, err
	}
	return len(answers) > 0 && len(answers[0].Answer.Outputs) > 0, nil
}

// mint builds an advertisement of site through until, renewing prev when
// it is live, records it, and carries it through.
func (a *Advertiser) mint(ctx context.Context, site string, prev *Ad, until uint64) error {
	id, err := hex.DecodeString(site)
	if err != nil || len(id) != 32 {
		return fmt.Errorf("not a site id")
	}
	w, signer := a.h.Wallet, a.h.Wallet.Signer()
	host, err := hex.DecodeString(signer.IdentityHex())
	if err != nil {
		return err
	}
	rec, err := (&siterec.Advertisement{Host: host, Site: [32]byte(id), URL: a.cfg.URL, Location: a.cfg.Location,
		Country: a.cfg.Country, Subdivision: a.cfg.Subdivision, Expiry: until}).Encode()
	if err != nil {
		return fmt.Errorf("advertisement: %w", err)
	}
	lock, err := siterec.ServeDerivation.Lock(ctx, w, w.Originator, [][]byte{siterec.TagServe, rec}, true)
	if err != nil {
		return fmt.Errorf("advertisement: %w", err)
	}
	// A renewal spends the advertisement it renews, so it is its successor
	// and keeps its first sight. One that has run out is renewed all the
	// same: its output is still the host's to spend.
	var prevIn *mint.Input
	if prev != nil {
		ptx, err := funding.Rebuild(prev.RawHex, prev.BumpHex, "")
		if err != nil {
			return fmt.Errorf("the advertisement to renew: %w", err)
		}
		prevIn = &mint.Input{Tx: ptx, Vout: prev.Vout, Unlocker: siterec.ServeDerivation.Unlocker(ctx, w, w.Originator)}
	}
	// From here to the save below the wallet has given up a coin that no
	// file names yet. A stop in between leaves the coin on the chain and
	// out of the wallet: bweb fund -txid with its transaction takes it
	// back. Everything slow is done before the coin is taken.
	payer := a.newPayer()
	fee, err := payer.Take(ctx)
	if err != nil {
		var none *producer.NoCoinError
		if errors.As(err, &none) {
			addr, _ := a.h.Address()
			return fmt.Errorf("the wallet has no coin to pay for an advertisement (pay %s, then bweb fund): %w", addr, err)
		}
		return err
	}
	change, err := signer.FundScript()
	if err != nil {
		payer.GiveBack()
		return err
	}
	tx, err := mint.Transition(lock, 1, prevIn, fee, change, a.fees)
	if err != nil {
		payer.GiveBack()
		return fmt.Errorf("advertisement transaction: %w", err)
	}
	ad := &Ad{Txid: tx.TxID().String(), Vout: 0, RawHex: hex.EncodeToString(tx.Bytes()), Expiry: until,
		URL: a.cfg.URL, Location: a.cfg.Location, Country: a.cfg.Country, Subdivision: a.cfg.Subdivision, Renews: prev}
	coin, ok := payer.Reserved(fee)
	if !ok {
		payer.GiveBack()
		return errors.New("the wallet did not say which coin it gave")
	}
	ad.Coin = &coin
	// On disk before it is sent: the wallet has given the coin up.
	a.st.Ads[site] = ad
	if err := a.st.save(a.data); err != nil {
		a.st.Ads[site] = prev
		if prev == nil {
			delete(a.st.Ads, site)
		}
		payer.GiveBack()
		return fmt.Errorf("state: %w", err)
	}
	what := "advertisement"
	if prev != nil {
		what = "renewal"
	}
	a.say(site, "site %s: %s %s minted, expiry %d", site, what, ad.Txid, until)
	return a.settle(ctx, site, ad, tx)
}

// finish carries an advertisement a previous pass or run left unmined: the
// transaction rebuilt with what it spends, sent again and waited for.
func (a *Advertiser) finish(ctx context.Context, site string, ad *Ad) error {
	tx, err := transaction.NewTransactionFromHex(ad.RawHex)
	if err != nil {
		return fmt.Errorf("advertisement %s in the state: %w", ad.Txid, err)
	}
	// Each input's source, for a leg that wants it: the advertisement
	// renewed first when there is one, then the wallet coin.
	at := 0
	if ad.Renews != nil {
		ptx, err := funding.Rebuild(ad.Renews.RawHex, ad.Renews.BumpHex, "")
		if err != nil {
			return fmt.Errorf("the advertisement %s renews: %w", ad.Txid, err)
		}
		tx.Inputs[at].SourceTransaction = ptx
		at++
	}
	if ad.Coin != nil && at < len(tx.Inputs) {
		ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
		ptx, err := a.newPayer().Parent(ctx2, *ad.Coin)
		cancel()
		if err != nil {
			return fmt.Errorf("the coin advertisement %s spends: %w", ad.Txid, err)
		}
		tx.Inputs[at].SourceTransaction = ptx
	}
	return a.settle(ctx, site, ad, tx)
}

// settleWait is how long one pass waits for one advertisement's block.
// One that takes longer stays in the state and is taken up by the next
// pass, so a slow block holds the other sites back by no more than this.
const settleWait = time.Minute

// settle puts tx on the settlement leg, waits for its block, takes its
// change into the wallet and publishes it. Whatever the leg answers, the
// chain decides what happened: a transaction with a proof is mined; one
// with an input spent by another transaction, or that the leg says the
// network refused, will never mine and is dropped; anything else is left
// in the state for the next pass, which sends it again.
func (a *Advertiser) settle(ctx context.Context, site string, ad *Ad, tx *transaction.Transaction) error {
	payer := a.newPayer()
	mp, height, err := payer.SettleAndWait(ctx, "advertisement", tx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A leg may refuse a transaction it was sent before, though it
		// mined: ask the chain.
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		pmp, pheight, perr := a.h.View.Chain.Proof(pctx, ad.Txid)
		cancel()
		switch {
		case perr == nil && pmp != nil:
			mp, height = pmp, pheight
		case a.refused(ctx, tx, err):
			if derr := a.drop(ctx, site, ad); derr != nil {
				return fmt.Errorf("advertisement %s was refused (%w) and is kept until the chain answers: %w", ad.Txid, err, derr)
			}
			return fmt.Errorf("advertisement %s was refused and is dropped: %w", ad.Txid, err)
		default:
			return fmt.Errorf("advertisement %s is not mined yet: %w", ad.Txid, err)
		}
	}
	payer.Change(tx, height, mp)
	ad.BumpHex, ad.Height, ad.Coin, ad.Renews = funding.BumpHex(mp), height, nil, nil
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	a.say(site, "site %s: advertisement %s mined at height %d", site, ad.Txid, height)
	return a.publish(ctx, site, ad)
}

// refused reports a transaction that will never mine: the settlement leg
// or the wait said so, or the chain shows one of its inputs spent by
// another transaction.
func (a *Advertiser) refused(ctx context.Context, tx *transaction.Transaction, err error) bool {
	if errors.Is(err, producer.ErrRefused) || errors.Is(err, publish.ErrArcadeRefused) || errors.Is(err, nodeapi.ErrDoubleSpent) {
		return true
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return errors.Is(a.h.View.Chain.SpentElsewhere(sctx, tx), nodeapi.ErrDoubleSpent)
}

// drop forgets an advertisement that will never mine. Its coin returns to
// the wallet when the chain shows it unspent, and is forgotten when a mined
// transaction spent it. The advertisement it renewed stands again when
// that one's output is unspent; when a mined transaction spent it, the
// site has none and the next pass mints afresh. A chain that does not
// answer, or that shows either spent by a transaction not yet mined,
// changes nothing: the next pass asks again.
func (a *Advertiser) drop(ctx context.Context, site string, ad *Ad) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	returnCoin := false
	if ad.Coin != nil {
		spent, err := a.spent(ctx, ad, ad.Coin.TxID, ad.Coin.Vout)
		if err != nil {
			return fmt.Errorf("its coin %s:%d: %w", ad.Coin.TxID, ad.Coin.Vout, err)
		}
		returnCoin = !spent
	}
	prev := ad.Renews
	if prev != nil {
		spent, err := a.spent(ctx, ad, prev.Txid, prev.Vout)
		if err != nil {
			return fmt.Errorf("the advertisement it renews: %w", err)
		}
		if spent {
			prev = nil
		}
	}
	if returnCoin {
		if err := a.h.Wallet.Pool.Return(*ad.Coin); err != nil {
			return fmt.Errorf("returning its coin to the wallet: %w", err)
		}
	}
	if prev != nil {
		a.st.Ads[site] = prev
	} else {
		delete(a.st.Ads, site)
	}
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	return nil
}

// spent reports whether a mined transaction spent an output that the
// dropped advertisement ad spends. A spend by ad itself is none. A spend by
// another transaction that has not mined is not known yet, and an error.
func (a *Advertiser) spent(ctx context.Context, ad *Ad, txid string, vout uint32) (bool, error) {
	by, err := a.h.View.Chain.Spender(ctx, txid, vout)
	if err != nil {
		return false, fmt.Errorf("whether it is spent: %w", err)
	}
	if by == "" || by == ad.Txid {
		return false, nil
	}
	if mp, _, err := a.h.View.Chain.Proof(ctx, by); err != nil || mp == nil {
		return false, fmt.Errorf("spent by %s, which has not mined", by)
	}
	return true, nil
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

// publish submits a mined advertisement, alone with its proof, to the
// site's topic at the engine. An engine that holds it already says so.
func (a *Advertiser) publish(ctx context.Context, site string, ad *Ad) error {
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
	res, err := (&publish.Facade{Base: a.Engine}).Submit(ctx, siterec.TopicPrefix+site, beef)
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
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	a.say(site, "site %s: advertisement %s published, expiry %d", site, ad.Txid, ad.Expiry)
	return nil
}
