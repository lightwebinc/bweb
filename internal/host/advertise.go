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
	h     *Host
	cfg   web.HostConfig
	data  string
	st    *State
	payer *producer.Payer
	fees  mint.Fees

	// Served answers the sites to advertise, ids in hex.
	Served func() []string
	// Engine is the node's engine: where an advertisement is published
	// and hosting terms are asked about.
	Engine string
	// Now is the clock; Tick how often the advertiser looks (default 15 s).
	Now  func() time.Time
	Tick time.Duration
	Logf func(string, ...any)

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
	signer := h.Wallet.Signer()
	a := &Advertiser{h: h, cfg: cfg, data: cfg.Data, st: st, fees: h.View.Fees(ctx), Served: served, Engine: engine,
		Now: time.Now, Tick: 15 * time.Second, Logf: func(string, ...any) {}, last: map[string]string{}}
	a.payer = &producer.Payer{Pool: h.Wallet.Pool, Keys: map[string]*bwallet.Signer{signer.IdentityHex(): signer},
		Settler: h.View.Settler, Chain: h.View.Chain, Fees: a.fees, Poll: time.Second,
		Note: func(f string, args ...any) { a.Logf("bweb: wallet: "+f, args...) }}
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

// Pass does what is due once, a site at a time: finishes what a previous
// run or pass left unmined or unpublished, then mints or renews.
func (a *Advertiser) Pass(ctx context.Context) {
	if tip, err := a.h.View.Tip.CurrentHeight(ctx); err == nil {
		a.payer.Tip = tip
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
		if err := a.publish(ctx, site, ad); err != nil {
			return fmt.Errorf("publishing advertisement %s: %w", ad.Txid, err)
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
	fee, err := a.payer.Take(ctx)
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
		a.payer.GiveBack()
		return err
	}
	tx, err := mint.Transition(lock, 1, prevIn, fee, change, a.fees)
	if err != nil {
		a.payer.GiveBack()
		return fmt.Errorf("advertisement transaction: %w", err)
	}
	ad := &Ad{Txid: tx.TxID().String(), Vout: 0, RawHex: hex.EncodeToString(tx.Bytes()), Expiry: until,
		URL: a.cfg.URL, Location: a.cfg.Location, Country: a.cfg.Country, Subdivision: a.cfg.Subdivision, Renews: prev}
	if coin, ok := a.payer.Reserved(fee); ok {
		ad.Coin = &coin
	}
	// On disk before it is sent: the wallet has given the coin up.
	a.st.Ads[site] = ad
	if err := a.st.save(a.data); err != nil {
		a.st.Ads[site] = prev
		if prev == nil {
			delete(a.st.Ads, site)
		}
		a.payer.GiveBack()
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
		ptx, err := a.payer.Parent(ctx2, *ad.Coin)
		cancel()
		if err != nil {
			return fmt.Errorf("the coin advertisement %s spends: %w", ad.Txid, err)
		}
		tx.Inputs[at].SourceTransaction = ptx
	}
	return a.settle(ctx, site, ad, tx)
}

// settle puts tx on the settlement leg, waits for its block, takes its
// change into the wallet and publishes it. A wait that runs out leaves the
// advertisement in the state for the next pass. One the network refuses is
// forgotten: the advertisement it renewed, if any, stands again.
func (a *Advertiser) settle(ctx context.Context, site string, ad *Ad, tx *transaction.Transaction) error {
	mp, height, err := a.payer.SettleAndWait(ctx, "advertisement", tx)
	if err != nil {
		if errors.Is(err, producer.ErrRefused) {
			a.payer.GiveBack()
			if ad.Renews != nil {
				a.st.Ads[site] = ad.Renews
			} else {
				delete(a.st.Ads, site)
			}
			if serr := a.st.save(a.data); serr != nil {
				return fmt.Errorf("advertisement %s refused: %w; state: %w", ad.Txid, err, serr)
			}
			return fmt.Errorf("advertisement %s was refused and is dropped: %w", ad.Txid, err)
		}
		return fmt.Errorf("advertisement %s is not mined yet: %w", ad.Txid, err)
	}
	a.payer.Change(tx, height, mp)
	ad.BumpHex, ad.Height, ad.Coin, ad.Renews = funding.BumpHex(mp), height, nil, nil
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	a.say(site, "site %s: advertisement %s mined at height %d", site, ad.Txid, height)
	if err := a.publish(ctx, site, ad); err != nil {
		return fmt.Errorf("publishing advertisement %s: %w", ad.Txid, err)
	}
	return nil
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
	_, err = (&publish.Facade{Base: a.Engine}).Submit(ctx, siterec.TopicPrefix+site, beef)
	if err != nil {
		return err
	}
	ad.Published = true
	if err := a.st.save(a.data); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	a.say(site, "site %s: advertisement %s published, expiry %d", site, ad.Txid, ad.Expiry)
	return nil
}
