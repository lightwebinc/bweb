package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/producer"
	"github.com/lightwebinc/bcommon/publish"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// A site is a chain of tokens under its bucket owner's key (docs/spec.md
// sections 2 and 8). Its first token spends one output of the owner's site
// chain key, in a mined transaction made for it, and that outpoint with
// the owner's key fixes the site's id. Each later token spends the one
// before it. A token is submitted to an engine in a BEEF with its parent,
// both mined.
//
// Every transaction is written to sites.json with the coin it spends
// before it is sent, as an advertisement is, and a command stopped at any
// point is finished by running it again.

// chainOutputSats is the least a site's chain output holds: the first
// token's satoshi and its fee, with room (more for a large record: see
// Mint). The first token spends that output and nothing else of its
// transaction (admission wants exactly one input from it), so it cannot
// take a wallet coin that is that transaction's change.
const chainOutputSats = 1000

// recordBytes is about how long a site record of these settings is: what
// its chain output is sized for before the record itself can be made (it
// names the output).
func recordBytes(s *Settings) int {
	n := 300 + len(s.Bucket) + len(s.Index) + len(s.Error)
	n += 36 * len(s.Hosts)
	for _, r := range s.Redirects {
		n += 48 + len(r.Prefix) + len(r.Target)
	}
	for _, r := range s.Headers {
		n += len(r.Prefix) + len(r.Suffix) + 8
		for name, v := range r.Set {
			n += len(name) + len(v) + 6
		}
	}
	return n
}

// Tx is a transaction of a site's chain.
type Tx struct {
	Txid    string          `json:"txid"`
	RawHex  string          `json:"rawHex"`
	BumpHex string          `json:"bumpHex,omitempty"`
	Height  uint32          `json:"height,omitempty"`
	Coin    *bwallet.Output `json:"coin,omitempty"` // the wallet coin it spends, until it mined
}

// Settings are a site's settings as its owner gives them.
type Settings struct {
	Bucket   string           `json:"bucket"`    // the bstore bucket's name
	BucketID string           `json:"bucket_id"` // its id, hex
	Hosts    []string         `json:"hosts"`
	Index    string           `json:"index"`
	Error    string           `json:"error,omitempty"`
	Public   bool             `json:"public"`
	Headers  []web.HeaderRule `json:"headers,omitempty"`
	// Redirects are the site's redirect rules, in order (docs/spec.md
	// section 2.1). The record carries a rule's name as its hash.
	Redirects []Redirect `json:"redirects,omitempty"`
}

// Redirect is one redirect rule as its owner gives it: a name the site
// answers to, or "" for any, a path prefix, a target and a status.
type Redirect struct {
	Name   string `json:"name,omitempty"`
	Prefix string `json:"prefix"`
	Target string `json:"target"`
	Status int    `json:"status"`
}

// SiteState is one site's chain as its owner holds it.
type SiteState struct {
	// Tree is the transaction whose output 0 the first token spends.
	Tree *Tx `json:"tree"`
	// Token is the latest mined token, Parent the transaction it spends
	// (the tree at seq 0), Seq its sequence number and Settings what it says.
	Token    *Tx       `json:"token,omitempty"`
	Parent   *Tx       `json:"parent,omitempty"`
	Seq      uint64    `json:"seq"`
	Settings *Settings `json:"settings,omitempty"`
	// Next is a token built and not yet mined, NextSettings what it says.
	Next         *Tx       `json:"next,omitempty"`
	NextSettings *Settings `json:"nextSettings,omitempty"`
	// Want is settings asked for that no token has been built for yet.
	Want *Settings `json:"want,omitempty"`
	// Taken are the engines that hold the latest token.
	Taken []string `json:"taken,omitempty"`
}

type siteFile struct {
	Identity string                `json:"identity"`
	Sites    map[string]*SiteState `json:"sites"`
}

// Publisher mints and updates the sites of one owner.
type Publisher struct {
	ops
	data    string
	engines []string
	st      *siteFile
	// Now is the clock a record's created time is read from.
	Now func() time.Time
}

func sitesPath(data string) string { return filepath.Join(data, "sites.json") }

// NewPublisher is a publisher over an opened wallet.
func NewPublisher(ctx context.Context, h *Host, c web.PublisherConfig) (*Publisher, error) {
	st := &siteFile{Identity: h.Identity(), Sites: map[string]*SiteState{}}
	raw, err := os.ReadFile(sitesPath(c.Data))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(raw, st); err != nil {
			return nil, fmt.Errorf("%s: %w", sitesPath(c.Data), err)
		}
		if st.Identity != h.Identity() {
			return nil, fmt.Errorf("%s belongs to identity %s, not this wallet's %s", sitesPath(c.Data), st.Identity, h.Identity())
		}
		if st.Sites == nil {
			st.Sites = map[string]*SiteState{}
		}
	}
	p := &Publisher{ops: newOps(ctx, h), data: c.Data, engines: c.Engines, st: st, Now: time.Now}
	p.Wait = 10 * time.Minute // a command waits for its block
	return p, nil
}

func (p *Publisher) save() error {
	raw, err := json.MarshalIndent(p.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := sitesPath(p.data) + ".tmp"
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
	return os.Rename(tmp, sitesPath(p.data))
}

// Sites are the ids of the sites held, sorted.
func (p *Publisher) Sites() []string {
	out := make([]string, 0, len(p.st.Sites))
	for s := range p.st.Sites {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Site is a copy of one site's state.
func (p *Publisher) Site(site string) (SiteState, bool) {
	s, ok := p.st.Sites[site]
	if !ok {
		return SiteState{}, false
	}
	return *s, true
}

// record is the site record of settings at seq, spending prev (nil at
// seq 0), and its check.
func (p *Publisher) record(site string, s *Settings, st *SiteState, seq uint64, prev *Tx) (*siterec.Site, error) {
	id, err := hex.DecodeString(site)
	if err != nil || len(id) != 32 {
		return nil, errors.New("not a site id")
	}
	owner, err := hex.DecodeString(p.h.Identity())
	if err != nil {
		return nil, err
	}
	bid, err := hex.DecodeString(s.BucketID)
	if err != nil || len(bid) != 32 {
		return nil, errors.New("the bucket id is 64 hex digits")
	}
	if _, ok := storerec.S3Name(s.Bucket); !ok {
		return nil, fmt.Errorf("bucket %s has no S3 name, so no web node could read it", s.Bucket)
	}
	// A site is one bucket's for good: every token of a chain names the
	// bucket its first one did, and a host refuses one that does not.
	if st.Settings != nil && (s.Bucket != st.Settings.Bucket || !strings.EqualFold(s.BucketID, st.Settings.BucketID)) {
		return nil, fmt.Errorf("a site keeps its bucket: this one is %s (%s); another bucket is another site, minted with bweb site mint", st.Settings.Bucket, st.Settings.BucketID)
	}
	tree, err := chainHash(st.Tree.Txid)
	if err != nil {
		return nil, err
	}
	// Version 2: the record holds each name as its hash under the site id,
	// so a site's topic does not list the domains it answers to.
	rec := &siterec.Site{Site: [32]byte(id), Bucket: s.Bucket, Owner: owner, BucketID: [32]byte(bid), Seq: seq,
		Version: 2, Index: s.Index, Error: s.Error, Public: s.Public,
		Created: uint64(p.Now().Unix()), OriginTxid: tree, OriginVout: 0} //nolint:gosec // a clock after 1970
	for _, h := range s.Hosts {
		if !siterec.ValidHost(h) {
			return nil, fmt.Errorf("%w: %q", siterec.ErrHost, h)
		}
		rec.Names = append(rec.Names, siterec.NameHash(rec.Site, h))
	}
	sort.Slice(rec.Names, func(i, j int) bool { return bytes.Compare(rec.Names[i][:], rec.Names[j][:]) < 0 })
	for _, r := range s.Redirects {
		red := siterec.Redirect{Prefix: r.Prefix, Target: r.Target, Status: r.Status}
		if r.Name != "" {
			if !slices.Contains(s.Hosts, r.Name) {
				return nil, fmt.Errorf("redirect rule for %s: the site does not answer to that name", r.Name)
			}
			n := siterec.NameHash(rec.Site, r.Name)
			red.Name = &n
		}
		rec.Redirects = append(rec.Redirects, red)
	}
	if prev != nil {
		if rec.Prev, err = chainHash(prev.Txid); err != nil {
			return nil, err
		}
	}
	for _, r := range s.Headers {
		rule := siterec.Rule{Prefix: r.Prefix, Suffix: r.Suffix}
		for name, v := range r.Set {
			rule.Set = append(rule.Set, siterec.Header{Name: name, Value: v})
		}
		sort.Slice(rule.Set, func(i, j int) bool { return strings.ToLower(rule.Set[i].Name) < strings.ToLower(rule.Set[j].Name) })
		rec.Headers = append(rec.Headers, rule)
	}
	if _, err := rec.Encode(); err != nil {
		return nil, err
	}
	return rec, nil
}

// chainHash is a txid as a record carries it: hash byte order.
func chainHash(txid string) ([32]byte, error) {
	h, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return [32]byte{}, fmt.Errorf("txid %q: %w", txid, err)
	}
	return [32]byte(*h), nil
}

// Mint starts a new site with settings and carries it through: the chain
// output, the first token, the engines. It returns the site's id as soon
// as it is fixed, which is before anything is mined.
func (p *Publisher) Mint(ctx context.Context, s Settings) (string, error) {
	w := p.h.Wallet
	lock, err := siterec.SiteChainDerivation.Lock(ctx, w, w.Originator, [][]byte{siterec.TagFunding}, false)
	if err != nil {
		return "", err
	}
	// The chain output pays for the first token: its satoshi and its fee.
	holds := max(chainOutputSats, 1+p.room(recordBytes(&s)))
	tx, coin, err := p.build(ctx, holds, 0, func(fee mint.Input) (*transaction.Transaction, error) {
		change, err := w.Signer().FundScript()
		if err != nil {
			return nil, err
		}
		return mint.Transition(lock, holds, nil, fee, change, p.fees)
	})
	if err != nil {
		return "", err
	}
	owner, err := hex.DecodeString(p.h.Identity())
	if err != nil {
		p.giveBack(coin)
		return "", err
	}
	id := siterec.SiteID(owner, [32]byte(*tx.TxID()), 0)
	site := hex.EncodeToString(id[:])
	st := &SiteState{Tree: &Tx{Txid: tx.TxID().String(), RawHex: hex.EncodeToString(tx.Bytes()), Coin: coin}, Want: &s}
	// The settings are checked before anything is sent.
	if _, err := p.record(site, &s, st, 0, nil); err != nil {
		p.giveBack(coin)
		return "", err
	}
	p.st.Sites[site] = st
	if err := p.save(); err != nil {
		delete(p.st.Sites, site)
		p.giveBack(coin)
		return "", fmt.Errorf("state: %w", err)
	}
	p.Logf("site %s: chain output %s built", site, st.Tree.Txid)
	return site, p.Advance(ctx, site)
}

// Update asks for new settings for a site and carries them through.
func (p *Publisher) Update(ctx context.Context, site string, s Settings) error {
	st, ok := p.st.Sites[site]
	if !ok {
		return fmt.Errorf("no site %s in %s", site, sitesPath(p.data))
	}
	if st.Next != nil || st.Want != nil {
		// An engine that has not taken the earlier token does not hold the
		// next one back: only a token still unbuilt or unmined does.
		if err := p.Advance(ctx, site); err != nil && (st.Next != nil || st.Want != nil) {
			return fmt.Errorf("finishing what was started before: %w", err)
		}
	}
	if st.Token == nil {
		return fmt.Errorf("site %s has no token yet", site)
	}
	if _, err := p.record(site, &s, st, st.Seq+1, st.Token); err != nil {
		return err
	}
	st.Want = &s
	if err := p.save(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	return p.Advance(ctx, site)
}

// build takes a wallet coin that can pay for outputs of sats satoshis and
// the fee of a transaction carrying a record of n bytes, and builds the
// transaction it pays for. The coin is returned for the caller to record;
// until it is recorded a stop leaves it out of the wallet (bweb fund -txid
// takes it back).
func (p *Publisher) build(ctx context.Context, sats uint64, n int, mk func(fee mint.Input) (*transaction.Transaction, error)) (*transaction.Transaction, *bwallet.Output, error) {
	p.readTip(ctx)
	payer := p.newPayer()
	need := sats + p.room(n)
	fee, err := payer.TakeAtLeast(ctx, need)
	if err != nil {
		var none *producer.NoCoinError
		if errors.As(err, &none) {
			return nil, nil, p.noCoin(none, need, err)
		}
		return nil, nil, err
	}
	tx, err := mk(fee)
	if err != nil {
		payer.GiveBack()
		return nil, nil, err
	}
	coin, ok := payer.Reserved(fee)
	if !ok {
		payer.GiveBack()
		return nil, nil, errors.New("the wallet did not say which coin it gave")
	}
	return tx, &coin, nil
}

// giveBack returns a coin of a transaction that was built and never
// recorded or sent.
func (p *Publisher) giveBack(coin *bwallet.Output) {
	if coin != nil {
		_ = p.h.Wallet.Pool.Return(*coin)
	}
}

// Advance carries a site as far as it can go: the chain output mined, a
// wanted token built, a built token mined, the latest token at every
// engine. It is what a command stopped part way is finished by.
func (p *Publisher) Advance(ctx context.Context, site string) error {
	st, ok := p.st.Sites[site]
	if !ok {
		return fmt.Errorf("no site %s in %s", site, sitesPath(p.data))
	}
	if st.Tree.BumpHex == "" {
		tx, err := p.rebuild(ctx, st.Tree, nil)
		if err != nil {
			return err
		}
		mp, height, what, err := p.settle(ctx, "site chain output", tx)
		switch what {
		case refusedForGood:
			if rerr := p.returnCoin(ctx, st.Tree.Txid, st.Tree.Coin); rerr != nil {
				return fmt.Errorf("the chain output %s was refused (%w): %w", st.Tree.Txid, err, rerr)
			}
			delete(p.st.Sites, site)
			if serr := p.save(); serr != nil {
				return fmt.Errorf("state: %w", serr)
			}
			return fmt.Errorf("the chain output %s was refused, and site %s is forgotten: %w", st.Tree.Txid, site, err)
		case pending:
			return fmt.Errorf("the chain output %s is not mined yet (run the command again): %w", st.Tree.Txid, err)
		}
		st.Tree.BumpHex, st.Tree.Height, st.Tree.Coin = funding.BumpHex(mp), height, nil
		if err := p.save(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		p.Logf("site %s: chain output %s mined at height %d", site, st.Tree.Txid, height)
	}
	if st.Next == nil && st.Want != nil {
		if err := p.buildToken(ctx, site, st); err != nil {
			return err
		}
	}
	if st.Next != nil {
		prev := st.Token
		if prev == nil {
			prev = st.Tree
		}
		tx, err := p.rebuild(ctx, st.Next, prev)
		if err != nil {
			return err
		}
		mp, height, what, err := p.settle(ctx, "site token", tx)
		switch what {
		case refusedForGood:
			if rerr := p.returnCoin(ctx, st.Next.Txid, st.Next.Coin); rerr != nil {
				return fmt.Errorf("token %s was refused (%w): %w", st.Next.Txid, err, rerr)
			}
			dropped := st.Next.Txid
			if st.Token == nil {
				// The first token: what was asked for is kept, so the
				// next command builds it again. A site with no token and
				// nothing asked could not be finished by any command.
				st.Want = st.NextSettings
			}
			st.Next, st.NextSettings = nil, nil
			if serr := p.save(); serr != nil {
				return fmt.Errorf("state: %w", serr)
			}
			if st.Token == nil {
				return fmt.Errorf("the first token %s was refused and is dropped; bweb site publish builds it again (if its chain output %s was spent some other way, the site cannot be minted: mint another): %w", dropped, st.Tree.Txid, err)
			}
			return fmt.Errorf("token %s was refused and is dropped; the site stays at seq %d: %w", dropped, st.Seq, err)
		case pending:
			return fmt.Errorf("token %s is not mined yet (run the command again): %w", st.Next.Txid, err)
		}
		if st.Token != nil {
			st.Seq++
		}
		st.Parent = prev
		st.Token = st.Next
		st.Token.BumpHex, st.Token.Height, st.Token.Coin = funding.BumpHex(mp), height, nil
		st.Settings, st.Next, st.NextSettings, st.Taken = st.NextSettings, nil, nil, nil
		if err := p.save(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		p.Logf("site %s: token %s (seq %d) mined at height %d", site, st.Token.Txid, st.Seq, height)
	}
	if st.Token == nil {
		return nil
	}
	return p.submit(ctx, site, st)
}

// buildToken builds the token st.Want asks for and records it.
func (p *Publisher) buildToken(ctx context.Context, site string, st *SiteState) error {
	w := p.h.Wallet
	seq, prev, unlock := uint64(0), st.Tree, siterec.SiteChainDerivation
	if st.Token != nil {
		seq, prev, unlock = st.Seq+1, st.Token, siterec.SiteDerivation
	}
	var prevTok *Tx
	if st.Token != nil {
		prevTok = st.Token
	}
	rec, err := p.record(site, st.Want, st, seq, prevTok)
	if err != nil {
		return err
	}
	raw, err := rec.Encode()
	if err != nil {
		return err
	}
	lock, err := siterec.SiteDerivation.Lock(ctx, w, w.Originator, [][]byte{siterec.TagSite, raw}, true)
	if err != nil {
		return err
	}
	ptx, err := funding.Rebuild(prev.RawHex, prev.BumpHex, "")
	if err != nil {
		return fmt.Errorf("the transaction the token spends: %w", err)
	}
	change, err := w.Signer().FundScript()
	if err != nil {
		return err
	}
	spend := mint.Input{Tx: ptx, Vout: 0, Unlocker: unlock.Unlocker(ctx, w, w.Originator)}
	var tx *transaction.Transaction
	var coin *bwallet.Output
	if st.Token == nil {
		// The first token is paid for by the chain output it spends.
		tx, err = mint.Transition(lock, 1, nil, spend, change, p.fees)
	} else {
		tx, coin, err = p.build(ctx, 1, len(raw), func(fee mint.Input) (*transaction.Transaction, error) {
			return mint.Transition(lock, 1, &spend, fee, change, p.fees)
		})
	}
	if err != nil {
		return err
	}
	st.Next = &Tx{Txid: tx.TxID().String(), RawHex: hex.EncodeToString(tx.Bytes()), Coin: coin}
	st.NextSettings, st.Want = st.Want, nil
	if err := p.save(); err != nil {
		st.Want, st.Next, st.NextSettings = st.NextSettings, nil, nil
		p.giveBack(coin)
		return fmt.Errorf("state: %w", err)
	}
	p.Logf("site %s: token %s (seq %d) built", site, st.Next.Txid, seq)
	return nil
}

// rebuild is a recorded transaction with what it spends attached, for a
// leg that wants its inputs' sources: the transaction of the chain it
// spends first (none for the chain output itself), then its wallet coin.
func (p *Publisher) rebuild(ctx context.Context, t, spends *Tx) (*transaction.Transaction, error) {
	tx, err := transaction.NewTransactionFromHex(t.RawHex)
	if err != nil {
		return nil, fmt.Errorf("transaction %s in the state: %w", t.Txid, err)
	}
	at := 0
	if spends != nil {
		ptx, err := funding.Rebuild(spends.RawHex, spends.BumpHex, "")
		if err != nil {
			return nil, fmt.Errorf("what %s spends: %w", t.Txid, err)
		}
		tx.Inputs[at].SourceTransaction = ptx
		at++
	}
	if t.Coin != nil && at < len(tx.Inputs) {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		ptx, err := p.newPayer().Parent(cctx, *t.Coin)
		if err != nil {
			return nil, fmt.Errorf("the coin %s spends: %w", t.Txid, err)
		}
		tx.Inputs[at].SourceTransaction = ptx
	}
	return tx, nil
}

// submit hands the latest token, in a BEEF with its parent, to each engine
// that does not hold it yet. An engine holds it when it admits it, or
// admits nothing and answers it as the site's token.
func (p *Publisher) submit(ctx context.Context, site string, st *SiteState) error {
	tx, err := funding.Rebuild(st.Token.RawHex, st.Token.BumpHex, "")
	if err != nil {
		return err
	}
	parent, err := funding.Rebuild(st.Parent.RawHex, st.Parent.BumpHex, "")
	if err != nil {
		return err
	}
	beef, err := chaintoken.TokenBEEF(tx, parent)
	if err != nil {
		return err
	}
	var missing []string
	for _, e := range p.engines {
		if contains(st.Taken, e) {
			// Taken before: held to what the engine answers now, so an
			// engine that lost its state, or a site topic that changed,
			// is sent the token again. One that cannot be asked counts as
			// holding it, as before.
			if held, err := p.engineHolds(ctx, e, site, st.Token.Txid); err != nil || held {
				continue
			}
			st.Taken = slices.DeleteFunc(st.Taken, func(x string) bool { return x == e })
			p.Logf("site %s: %s no longer answers token %s; sending it again", site, e, st.Token.Txid)
		}
		if err := p.submitTo(ctx, e, site, st.Token.Txid, beef); err != nil {
			missing = append(missing, fmt.Sprintf("%s: %v", e, err))
			continue
		}
		st.Taken = append(st.Taken, e)
		p.Logf("site %s: token %s taken by %s", site, st.Token.Txid, e)
	}
	if err := p.save(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if len(missing) > 0 {
		return fmt.Errorf("token %s is mined and %d engine(s) have not taken it (bweb site publish sends it again):\n  %s",
			st.Token.Txid, len(missing), strings.Join(missing, "\n  "))
	}
	return nil
}

func (p *Publisher) submitTo(ctx context.Context, engine, site, txid string, beef []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := (&publish.Facade{Base: engine}).Submit(ctx, siteTopic(site), beef)
	if err != nil {
		return err
	}
	if len(res.Admitted) > 0 {
		return nil
	}
	held, err := p.engineHolds(ctx, engine, site, txid)
	if err != nil {
		return fmt.Errorf("it admitted nothing, and asking for the site: %w", err)
	}
	if held {
		return nil
	}
	return errors.New("it admitted nothing and does not answer the token (does it carry the site's topic?)")
}

// engineHolds reports whether engine answers txid as the site's token.
func (p *Publisher) engineHolds(ctx context.Context, engine, site, txid string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	answers, err := lookup.Query(ctx, nil, engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "site", "site": site}})
	if err != nil {
		return false, err
	}
	if len(answers) > 0 {
		for _, o := range answers[0].Answer.Outputs {
			if t, err := transaction.NewTransactionFromBEEF(o.Beef); err == nil && t.TxID().String() == txid {
				return true, nil
			}
		}
	}
	return false, nil
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}
