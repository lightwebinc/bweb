package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/publish"
	paidrace "github.com/lightwebinc/bcommon/race"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"
)

// The hosting race, the publisher's side (docs/spec.md section 7). A
// publisher opens a race for a site by minting hosting terms beside a
// hosting output; servers advertise; the publisher's client finds their
// advertisements at its engines, ranks them, challenges each in rank order
// with ordinary reads, publishes what each challenge found, and, once K
// have passed, spends the hosting output to them by rank in one
// transaction. A hosting output nobody was paid from is reclaimed after
// its deadline.
//
// Every transaction is written to races.json with the coin it spends
// before it is sent, as a site's tokens are, and a command stopped at any
// point is finished by running it again.

// Race states.
const (
	RaceOpen      = "open"      // terms out, the hosting output unspent
	RaceSettled   = "settled"   // the hosting output paid out by rank
	RaceClosed    = "closed"    // closed with fewer than t passing: nothing is paid; reclaim after the deadline
	RaceReclaimed = "reclaimed" // the hosting output back in the wallet
	RaceSpent     = "spent"     // the hosting output spent by a transaction this race did not make
)

// Candidate statuses.
const (
	CandPassed = "passed"
	CandFailed = "failed"
)

// Offer is what a publisher offers for one term of a site.
type Offer struct {
	Satoshis  uint64 // the bounty, paid out whole
	T, K      uint64 // servers that must pass before any is paid; servers paid
	Term      uint64 // seconds a paid server stays advertised and serving
	Deadline  uint64 // blocks after the hosting output mines when it may be reclaimed
	CheckC    uint64 // reads in a serving challenge
	FirstByte uint64 // the most milliseconds a read's first byte may take
}

// Cand is one server in a race: a host key and its advertisement.
type Cand struct {
	Host string `json:"host"`
	// Ad is the advertisement challenged, or to be; FirstAd the first of
	// its renewals, whose outpoint breaks a tie, and First that one's
	// block, which ranks the server.
	Ad      string `json:"ad"`
	FirstAd string `json:"firstAd"`
	First   uint32 `json:"first"`
	URL     string `json:"url"`
	Expiry  uint64 `json:"expiry"`
	// Status is empty until its challenge is decided.
	Status  string `json:"status,omitempty"`
	Samples int    `json:"samples,omitempty"`
	Passed  int    `json:"passed,omitempty"`
	Why     string `json:"why,omitempty"`
	At      int64  `json:"at,omitempty"`
	// Outcome is the outcome record published for the challenge, and the
	// engines that took it.
	Outcome      string   `json:"outcome,omitempty"`
	OutcomeTaken []string `json:"outcomeTaken,omitempty"`
}

// Payee is one rank of a settlement.
type Payee struct {
	Rank     int    `json:"rank"`
	Host     string `json:"host"`
	Satoshis uint64 `json:"satoshis"`
	Vout     uint32 `json:"vout"`
	// URL is where its remittance goes: the address of the advertisement
	// it passed at. Remitted is set once the server took it; RemitRefused
	// says why it is not sent again; RemitTries and RemitError are the
	// sends that reached no answer.
	URL          string `json:"url,omitempty"`
	Remitted     bool   `json:"remitted,omitempty"`
	RemitRefused string `json:"remitRefused,omitempty"`
	RemitTries   int    `json:"remitTries,omitempty"`
	RemitError   string `json:"remitError,omitempty"`
}

// Settlement is the transaction that pays a race out.
type Settlement struct {
	Tx     *Tx     `json:"tx"`
	Payees []Payee `json:"payees"`
	// Dropped are hosts that passed and whose advertisement was canceled
	// before settlement.
	Dropped []string `json:"dropped,omitempty"`
}

// Dropped is one transaction a race built, sent and gave up: a settlement
// or a reclaim. The coin it names went back to the wallet when it was
// dropped, and is taken out of it again if the transaction turns out to
// have mined.
type Dropped struct {
	Settlement *Settlement `json:"settlement,omitempty"`
	Reclaim    *Tx         `json:"reclaim,omitempty"`
}

// tx is the transaction of a dropped entry.
func (d Dropped) tx() *Tx {
	if d.Settlement != nil {
		return d.Settlement.Tx
	}
	return d.Reclaim
}

// maxDropped is how many dropped transactions a race keeps, the oldest
// forgotten first. One forgotten that mines after all is not known as the
// race's own: the race ends as spent.
const maxDropped = 8

// Race is one race as its publisher holds it. Its id is its terms
// transaction's id; the hosting output is that transaction's output 0 and
// the terms record its output 1.
type Race struct {
	Site      string `json:"site"`
	Terms     *Tx    `json:"terms"`
	Satoshis  uint64 `json:"satoshis"`
	T         uint64 `json:"t"`
	K         uint64 `json:"k"`
	Term      uint64 `json:"term"`
	Deadline  uint64 `json:"deadline"`
	CheckC    uint64 `json:"checkC"`
	FirstByte uint64 `json:"firstByte"`
	Created   uint64 `json:"created"`
	// Taken are the engines that hold the terms.
	Taken []string `json:"taken,omitempty"`
	// Tree is the funding tree outcome records are minted from, an output
	// each: TreeOutputs of them, TreeUsed spent.
	Tree        *Tx    `json:"tree,omitempty"`
	TreeOutputs uint32 `json:"treeOutputs,omitempty"`
	TreeUsed    uint32 `json:"treeUsed,omitempty"`

	Cands      []*Cand     `json:"cands,omitempty"`
	Settlement *Settlement `json:"settlement,omitempty"`
	Reclaim    *Tx         `json:"reclaim,omitempty"`
	// Dropped are the settlements and the reclaims the network refused
	// while the hosting output read unspent, the last maxDropped of them.
	// One that mines later, as built or re-encoded, is known by it
	// (spentBy).
	Dropped []Dropped `json:"dropped,omitempty"`
	State   string    `json:"state"`
	Note    string    `json:"note,omitempty"`
	// Settled is when the publisher saw the settlement mined, Unix
	// seconds: the paid servers' term runs from it. Audits are the
	// challenges of the paid servers during it (audit.go).
	Settled int64   `json:"settled,omitempty"`
	Audits  []Audit `json:"audits,omitempty"`
}

// The outputs of a terms transaction.
const (
	hostingVout = 0
	termsVout   = 1
)

// PassedCount is how many candidates passed.
func (r *Race) PassedCount() int {
	n := 0
	for _, c := range r.Cands {
		if c.Status == CandPassed {
			n++
		}
	}
	return n
}

type raceFile struct {
	Identity string           `json:"identity"`
	Races    map[string]*Race `json:"races"`
}

func racesPath(data string) string { return filepath.Join(data, "races.json") }

// outcomeParams are the carrier rules of an outcome record (docs/spec.md
// section 6).
var outcomeParams = carrier.Params{Derivation: siterec.OutcomeDerivation, FundingTag: siterec.TagFunding,
	ValidatePayload: func(p []byte) error { _, err := siterec.DecodeOutcome(p); return err }}

// Racer runs a publisher's races over its sites.
type Racer struct {
	*Publisher
	// Ref is the store a challenge reads the site's content from: the
	// publisher's own bstore gateway.
	Ref challenge.Reference
	// Private allows challenging a server at a loopback or private
	// address.
	Private bool
	// Outcomes has each challenge's outcome record published. Off, a
	// race needs no funding tree.
	Outcomes bool
	// MaxChallenges is how many servers one run challenges at most; zero
	// is 3K + 8.
	MaxChallenges int
	// Resolve answers the addresses a host name resolves to; nil is the
	// system's resolver.
	Resolve func(ctx context.Context, host string) ([]string, error)

	rf *raceFile
}

// NewRacer is a racer over a publisher.
func NewRacer(p *Publisher, ref challenge.Reference) (*Racer, error) {
	rf := &raceFile{Identity: p.h.Identity(), Races: map[string]*Race{}}
	raw, err := os.ReadFile(racesPath(p.data))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(raw, rf); err != nil {
			return nil, fmt.Errorf("%s: %w", racesPath(p.data), err)
		}
		if rf.Identity != p.h.Identity() {
			return nil, fmt.Errorf("%s belongs to identity %s, not this wallet's %s", racesPath(p.data), rf.Identity, p.h.Identity())
		}
		if rf.Races == nil {
			rf.Races = map[string]*Race{}
		}
	}
	return &Racer{Publisher: p, Ref: ref, Outcomes: true, rf: rf}, nil
}

func (r *Racer) saveRaces() error {
	raw, err := json.MarshalIndent(r.rf, "", "  ")
	if err != nil {
		return err
	}
	tmp := racesPath(r.data) + ".tmp"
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
	if err := os.Rename(tmp, racesPath(r.data)); err != nil {
		return err
	}
	// The rename is durable once its directory is: a race's terms are
	// what a settlement or a reclaim spends.
	d, err := os.Open(r.data)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// Races are the ids of the races held, oldest first.
func (r *Racer) Races() []string {
	out := make([]string, 0, len(r.rf.Races))
	for id := range r.rf.Races {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := r.rf.Races[out[i]], r.rf.Races[out[j]]
		if a.Created != b.Created {
			return a.Created < b.Created
		}
		return out[i] < out[j]
	})
	return out
}

// Race is a copy of one race.
func (r *Racer) Race(id string) (Race, bool) {
	rc, ok := r.rf.Races[id]
	if !ok {
		return Race{}, false
	}
	return *rc, true
}

// OpenRace is the id of the site's race that is still open, if any.
func (r *Racer) OpenRace(site string) (string, bool) {
	for _, id := range r.Races() {
		if rc := r.rf.Races[id]; rc.Site == site && rc.State == RaceOpen {
			return id, true
		}
	}
	return "", false
}

// Open opens a race for a site: mints its terms beside a hosting output of
// the bounty, waits for their block, and hands them to the engines. It
// returns the race's id as soon as it is fixed.
func (r *Racer) Open(ctx context.Context, site string, o Offer) (string, error) {
	st, ok := r.st.Sites[site]
	if !ok || st.Token == nil {
		return "", fmt.Errorf("no site %s with a mined token in %s", site, sitesPath(r.data))
	}
	if id, ok := r.OpenRace(site); ok {
		return "", fmt.Errorf("site %s has a race open, %s: bweb race run finishes it (one race a site at a time)", site, id)
	}
	sid, err := hex.DecodeString(site)
	if err != nil || len(sid) != 32 {
		return "", errors.New("not a site id")
	}
	owner, err := hex.DecodeString(r.h.Identity())
	if err != nil {
		return "", err
	}
	rec := &siterec.Terms{Site: [32]byte(sid), Vout: hostingVout, Satoshis: o.Satoshis, T: o.T, K: o.K, Term: o.Term,
		Deadline: o.Deadline, CheckC: o.CheckC, FirstByte: o.FirstByte, Created: uint64(r.Now().Unix()), Owner: owner} //nolint:gosec // a clock after 1970
	raw, err := rec.Encode()
	if err != nil {
		return "", err
	}
	w := r.h.Wallet
	hosting, err := siterec.HostingDerivation.Lock(ctx, w, w.Originator, [][]byte{siterec.TagHosting}, false)
	if err != nil {
		return "", err
	}
	terms, err := siterec.TermsDerivation.Lock(ctx, w, w.Originator, [][]byte{siterec.TagTerms, raw}, true)
	if err != nil {
		return "", err
	}
	change, err := w.Signer().FundScript()
	if err != nil {
		return "", err
	}
	outs := []*transaction.TransactionOutput{{Satoshis: o.Satoshis, LockingScript: hosting}, {Satoshis: 1, LockingScript: terms}}
	tx, coin, err := r.build(ctx, o.Satoshis+1, len(raw), func(fee mint.Input) (*transaction.Transaction, error) {
		return mint.Spend(nil, outs, &fee, change, r.fees)
	})
	if err != nil {
		return "", err
	}
	// What a host would admit, checked before anything is sent.
	if _, at, err := siterec.ReadTerms(tx); err != nil || at != termsVout {
		r.giveBack(coin)
		return "", fmt.Errorf("the terms built would not be admitted: %v", err)
	}
	id := tx.TxID().String()
	rc := &Race{Site: site, Terms: &Tx{Txid: id, RawHex: hex.EncodeToString(tx.Bytes()), Coin: coin}, Satoshis: o.Satoshis, T: o.T, K: o.K,
		Term: o.Term, Deadline: o.Deadline, CheckC: o.CheckC, FirstByte: o.FirstByte, Created: rec.Created, State: RaceOpen}
	r.rf.Races[id] = rc
	if err := r.saveRaces(); err != nil {
		delete(r.rf.Races, id)
		r.giveBack(coin)
		return "", fmt.Errorf("state: %w", err)
	}
	r.Logf("race %s: terms built for site %s: %d satoshis to the first %d of at least %d", id, site, o.Satoshis, o.K, o.T)
	return id, r.advanceTerms(ctx, id, rc)
}

// errGone is a race whose terms were refused by the network: it is
// forgotten.
var errGone = errors.New("the race is forgotten")

// advanceTerms carries a race's terms as far as they go: mined, then at
// every engine.
func (r *Racer) advanceTerms(ctx context.Context, id string, rc *Race) error {
	if rc.Terms.BumpHex == "" {
		tx, err := r.rebuild(ctx, rc.Terms, nil)
		if err != nil {
			return err
		}
		mp, height, what, err := r.settle(ctx, "hosting terms", tx)
		switch what {
		case refusedForGood:
			if rerr := r.returnCoin(ctx, id, rc.Terms.Coin); rerr != nil {
				return fmt.Errorf("the terms %s were refused (%w): %w", id, err, rerr)
			}
			delete(r.rf.Races, id)
			if serr := r.saveRaces(); serr != nil {
				return fmt.Errorf("state: %w", serr)
			}
			return fmt.Errorf("the terms %s were refused: %w: %w", id, errGone, err)
		case pending:
			return fmt.Errorf("the terms %s are not mined yet (bweb race run takes it up again): %w", id, err)
		}
		rc.Terms.BumpHex, rc.Terms.Height, rc.Terms.Coin = funding.BumpHex(mp), height, nil
		if err := r.saveRaces(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		r.Logf("race %s: terms mined at height %d; reclaimable from height %d", id, height, uint64(height)+rc.Deadline)
	}
	if rc.State != RaceOpen {
		return nil
	}
	tx, err := funding.Rebuild(rc.Terms.RawHex, rc.Terms.BumpHex, "")
	if err != nil {
		return err
	}
	beef, err := tx.BEEF()
	if err != nil {
		return err
	}
	var missing []string
	for _, e := range r.engines {
		if contains(rc.Taken, e) {
			continue
		}
		if err := r.submitRecord(ctx, e, rc.Site, "terms", id, beef); err != nil {
			missing = append(missing, fmt.Sprintf("%s: %v", e, err))
			continue
		}
		rc.Taken = append(rc.Taken, e)
		r.Logf("race %s: terms taken by %s", id, e)
	}
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if len(rc.Taken) == 0 {
		return fmt.Errorf("the terms %s are mined and no engine has taken them (bweb race run sends them again):\n  %s", id, strings.Join(missing, "\n  "))
	}
	for _, m := range missing {
		r.Logf("race %s: terms not taken by %s", id, m)
	}
	return nil
}

// submitRecord hands a record's BEEF to an engine on the site's topic. An
// engine holds it when it admits it, or admits nothing and lists it under
// kind.
func (r *Racer) submitRecord(ctx context.Context, engine, site, kind, txid string, beef []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := (&publish.Facade{Base: engine}).Submit(ctx, siteTopic(site), beef)
	if err != nil {
		return err
	}
	if len(res.Admitted) > 0 {
		return nil
	}
	outs, err := r.ask(ctx, engine, siterec.LookupService, map[string]string{"kind": kind, "site": site})
	if err != nil {
		return fmt.Errorf("it admitted nothing, and asking for the site's %s: %w", kind, err)
	}
	for _, o := range outs {
		if t, err := transaction.NewTransactionFromBEEF(o.Beef); err == nil && t.TxID().String() == txid {
			return nil
		}
	}
	return errors.New("it admitted nothing and does not list it (does it carry the site's topic?)")
}

// ask is one lookup question at one engine, answered as outputs.
func (r *Racer) ask(ctx context.Context, engine, service string, query map[string]string) ([]lookup.Output, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	answers, err := lookup.Query(ctx, nil, engine, lookup.Question{Service: service, Query: query})
	if err != nil || len(answers) == 0 {
		return nil, err
	}
	return answers[0].Answer.Outputs, nil
}

// maxRenewals bounds the renewals followed back from an advertisement to
// the first of its chain. A chain longer than that is ranked by the oldest
// advertisement reached, which can only rank its server later.
const maxRenewals = 400

// firstSight follows an advertisement back through its renewals to the
// first of its chain, by the chain's own word: a renewal spends the
// advertisement it renews, so the one before is an output one of its
// inputs spends, an advertisement of the same host for the same site with
// an earlier expiry. It answers that first advertisement and its block,
// proven against the client's headers. Nothing an engine says is used: an
// engine is anyone's, and first sight decides who is paid. A chain source
// that does not answer part way leaves the oldest advertisement proven so
// far.
func (r *Racer) firstSight(ctx context.Context, tx *transaction.Transaction, vout uint32, ad *siterec.Advertisement) (string, uint32) {
	first, height := fmt.Sprintf("%s.%d", tx.TxID(), vout), tx.MerklePath.BlockHeight
	cur, curAd := tx, ad
	for hop := 0; hop < maxRenewals && ctx.Err() == nil; hop++ {
		var prev *transaction.Transaction
		var prevAd *siterec.Advertisement
		var prevVout uint32
		for _, in := range cur.Inputs {
			if in.SourceTXID == nil {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			raw, err := r.h.View.Chain.TxRaw(cctx, in.SourceTXID.String())
			cancel()
			if err != nil {
				continue
			}
			ptx, err := transaction.NewTransactionFromBytes(raw)
			if err != nil || ptx.TxID().String() != in.SourceTXID.String() {
				continue
			}
			p, err := siterec.ReadAd(ptx, in.SourceTxOutIndex)
			if err != nil || !bytes.Equal(p.Host, curAd.Host) || p.Site != curAd.Site || p.Expiry >= curAd.Expiry {
				continue
			}
			prev, prevAd, prevVout = ptx, p, in.SourceTxOutIndex
			break
		}
		if prev == nil {
			break
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		mp, h, err := r.h.View.Chain.Proof(cctx, prev.TxID().String())
		cancel()
		if err != nil || mp == nil || h == 0 || h > height {
			break
		}
		first, height = fmt.Sprintf("%s.%d", prev.TxID(), prevVout), h
		cur, curAd = prev, prevAd
	}
	return first, height
}

// seen is an advertisement an engine answered, proven and read.
type seen struct {
	host    string
	ad      string
	url     string
	expiry  uint64
	firstAd string
	first   uint32
}

// discover asks every engine for the site's advertisements and keeps the
// ones that prove themselves: mined under the publisher's own headers,
// well formed, signed by their host, for this site, not expired. An
// advertisement is published only at its host's own engine, so every
// engine is asked and what they answer is merged, one advertisement a
// host: the one that expires last.
func (r *Racer) discover(ctx context.Context, rc *Race) (map[string]*seen, error) {
	sid, _ := hex.DecodeString(rc.Site)
	now := uint64(r.Now().Unix()) //nolint:gosec // a clock after 1970
	found := map[string]*seen{}
	answered := 0
	var errs []string
	for _, e := range r.engines {
		outs, err := r.ask(ctx, e, siterec.LookupService, map[string]string{"kind": "ads", "site": rc.Site})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", e, err))
			continue
		}
		answered++
		for _, o := range outs {
			tx, err := transaction.NewTransactionFromBEEF(o.Beef)
			if err != nil {
				continue
			}
			if ok, err := chaintoken.MinedCheck(ctx, tx, r.h.View.Headers); err != nil {
				return nil, fmt.Errorf("the headers, asked about advertisement %s: %w", tx.TxID(), err)
			} else if !ok {
				r.Logf("race: %s answered advertisement %s with no proof that holds; passed over", e, tx.TxID())
				continue
			}
			ad, err := siterec.ReadAd(tx, o.OutputIndex)
			if err != nil || !bytes.Equal(ad.Site[:], sid) || ad.Expiry <= now {
				continue
			}
			s := &seen{host: hex.EncodeToString(ad.Host), ad: fmt.Sprintf("%s.%d", tx.TxID(), o.OutputIndex), url: ad.URL,
				expiry: ad.Expiry, first: tx.MerklePath.BlockHeight}
			// A renewal keeps the first sight of the advertisement its
			// chain began with, read from the chain itself.
			s.firstAd, s.first = r.firstSight(ctx, tx, o.OutputIndex, ad)
			if cur := found[s.host]; cur == nil || s.expiry > cur.expiry || (s.expiry == cur.expiry && s.first < cur.first) {
				found[s.host] = s
			}
		}
	}
	if answered == 0 {
		return nil, fmt.Errorf("no engine answered the site's advertisements:\n  %s", strings.Join(errs, "\n  "))
	}
	return found, nil
}

// commitment is the race's commitment C.
func (r *Race) commitment() ([32]byte, error) {
	h, err := chainHash(r.Terms.Txid)
	if err != nil {
		return [32]byte{}, err
	}
	return siterec.TermsCommitment(h, termsVout), nil
}

// parseAd reads "<txid>.<vout>" into a txid in hash byte order and an
// index.
func parseAd(s string) ([32]byte, uint32, error) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 {
		return [32]byte{}, 0, fmt.Errorf("advertisement %q is not txid.vout", s)
	}
	h, err := chainHash(s[:i])
	if err != nil {
		return [32]byte{}, 0, err
	}
	var v uint32
	if _, err := fmt.Sscanf(s[i+1:], "%d", &v); err != nil {
		return [32]byte{}, 0, fmt.Errorf("advertisement %q is not txid.vout", s)
	}
	return h, v, nil
}

// ranked is the race's candidates in rank order (docs/spec.md section 7):
// by first sight, ties to the lower tie key over the first advertisement's
// outpoint and the race's commitment, a host once.
func (r *Racer) ranked(rc *Race, live map[string]bool) ([]*Cand, []paidrace.Candidate, error) {
	c, err := rc.commitment()
	if err != nil {
		return nil, nil, err
	}
	by := map[*paidrace.Ad]*Cand{}
	var cands []paidrace.Candidate
	for _, x := range rc.Cands {
		txid, vout, err := parseAd(x.FirstAd)
		if err != nil {
			return nil, nil, err
		}
		host, err := hex.DecodeString(x.Host)
		if err != nil {
			return nil, nil, err
		}
		ad := &paidrace.Ad{Txid: txid, Vout: vout, Advertiser: host, Spent: live != nil && !live[x.Host]}
		by[ad] = x
		cands = append(cands, paidrace.Candidate{Ad: ad, FirstSeen: uint64(x.First), Passed: x.Status == CandPassed})
	}
	sc := paidrace.Rank(c, cands)
	out := make([]*Cand, 0, len(sc))
	for _, x := range sc {
		out = append(out, by[x.Ad])
	}
	return out, sc, nil
}

// failedLast reports a host that failed in the site's last race before
// this one: its challenge, or its audits during that race's term (the
// latest failed, or at least half did). A publisher's client skips such a
// server for a term (docs/spec.md section 7).
func (r *Racer) failedLast(id string, rc *Race, host string) bool {
	var last *Race
	for _, oid := range r.Races() {
		o := r.rf.Races[oid]
		if oid == id || o.Site != rc.Site || o.Created > rc.Created || (o.Created == rc.Created && oid >= id) {
			continue
		}
		last = o
	}
	if last == nil {
		return false
	}
	if auditFailed(last, host) {
		return true
	}
	for _, c := range last.Cands {
		if c.Host == host {
			return c.Status == CandFailed
		}
	}
	return false
}

// RunOptions steer one run of a race.
type RunOptions struct {
	// Close settles with the servers that have passed, if at least t
	// have, and otherwise closes the race with nothing paid.
	Close bool
	// Retry challenges again the servers that failed, in this race or the
	// site's last.
	Retry bool
}

// ErrLapsed is a race whose deadline came before it settled.
var ErrLapsed = errors.New("the race's deadline has come: bweb race reclaim takes the bounty back")

// ErrOpen is a race a run left open: fewer than K servers have passed.
var ErrOpen = errors.New("the race is open")

// Run carries a race as far as it goes now: its terms mined and at the
// engines; the servers that advertise found, ranked and challenged in rank
// order until K have passed, each challenge's outcome published; and, once
// K have passed (or, closing, at least t), the settlement built, mined and
// recorded. It answers ErrOpen when the race stays open.
func (r *Racer) Run(ctx context.Context, id string, o RunOptions) error {
	rc, ok := r.rf.Races[id]
	if !ok {
		return fmt.Errorf("no race %s in %s", id, racesPath(r.data))
	}
	if err := r.advanceTerms(ctx, id, rc); err != nil {
		return err
	}
	if rc.Settlement != nil {
		if err := r.finishSettlement(ctx, id, rc); err != nil {
			return err
		}
		r.remit(ctx, id, rc)
		return nil
	}
	if rc.State != RaceOpen {
		return nil
	}
	if rc.Reclaim != nil {
		// A reclaim on its way spends the hosting output a settlement
		// would: the two are never both built.
		return fmt.Errorf("race %s is being reclaimed by %s: bweb race reclaim finishes it", id, rc.Reclaim.Txid)
	}
	r.readTip(ctx)
	if r.tip == 0 {
		return errors.New("the chain did not say its height; the race waits")
	}
	if uint64(r.tip) >= uint64(rc.Terms.Height)+rc.Deadline {
		return ErrLapsed
	}
	found, err := r.discover(ctx, rc)
	if err != nil {
		return err
	}
	byHost := map[string]*Cand{}
	for _, c := range rc.Cands {
		byHost[c.Host] = c
	}
	live := map[string]bool{}
	for host, s := range found {
		live[host] = true
		c := byHost[host]
		if c == nil {
			c = &Cand{Host: host, FirstAd: s.firstAd, First: s.first}
			rc.Cands = append(rc.Cands, c)
			byHost[host] = c
		}
		if _, _, err := parseAd(c.FirstAd); err != nil || s.first < c.First {
			c.First, c.FirstAd = s.first, s.firstAd
		}
		if c.Status == "" || (o.Retry && c.Status == CandFailed) {
			// The advertisement a challenge reads at is the server's
			// latest.
			c.Ad, c.URL, c.Expiry = s.ad, s.url, s.expiry
		}
	}
	sort.Slice(rc.Cands, func(i, j int) bool { return rc.Cands[i].Host < rc.Cands[j].Host })
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	order, _, err := r.ranked(rc, nil)
	if err != nil {
		return err
	}
	var ch *challenge.Challenge
	var token [32]byte
	// One address, one server: a host whose advertised URL is dialed at
	// an address and port a host ranked before it is dialed at is reading
	// someone else's work, and is not challenged there. A copy can only
	// come after what it copies, so the server that was there first keeps
	// its place.
	dialed := map[string]string{}
	challenged := 0
	for _, c := range order {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if uint64(rc.PassedCount()) >= rc.K {
			break
		}
		if !live[c.Host] {
			continue
		}
		keys := r.dialKeys(ctx, c.URL)
		first := ""
		for _, k := range keys {
			if h, taken := dialed[k]; taken && h != c.Host {
				first = h
				break
			}
		}
		if first != "" {
			if c.Status != CandFailed {
				c.Status, c.Samples, c.Passed, c.At = CandFailed, 0, 0, r.Now().Unix()
				c.Why = "advertises the address of server " + short(first) + ", which ranks before it"
				r.Logf("race %s: server %s %s", id, short(c.Host), c.Why)
			}
			continue
		}
		for _, k := range keys {
			dialed[k] = c.Host
		}
		if c.Status == CandPassed || (c.Status == CandFailed && !o.Retry) {
			continue
		}
		if c.Status == "" && !o.Retry && r.failedLast(id, rc, c.Host) {
			c.Why = "failed in the site's last race, its challenge or an audit during the term: skipped for this one (-retry challenges it)"
			r.Logf("race %s: server %s %s", id, short(c.Host), c.Why)
			continue
		}
		// A run challenges a bounded number of servers, so advertisements
		// made only to be challenged cannot hold one run past the race's
		// deadline: the next run takes up where this one stopped.
		limit := r.MaxChallenges
		if limit <= 0 {
			limit = challengesPerRun(rc.K)
		}
		if challenged >= limit {
			r.Logf("race %s: %d servers challenged in this run; run it again for the rest", id, challenged)
			break
		}
		challenged++
		if ch == nil {
			if ch, err = r.challenge(ctx, rc); err != nil {
				return err
			}
			if r.Outcomes {
				if token, err = r.bucketToken(ctx, rc); err != nil {
					return err
				}
				if err := r.ensureTree(ctx, id, rc); err != nil {
					return err
				}
			}
		}
		res, err := ch.Run(ctx, c.URL)
		if err != nil {
			return fmt.Errorf("challenging %s at %s: %w", short(c.Host), c.URL, err)
		}
		if len(res.Unread) > 0 {
			r.Logf("race %s: the store lists and could not serve %d object(s), not sampled (the first: %s)", id, len(res.Unread), res.Unread[0])
		}
		c.Samples, c.Passed, c.At, c.Why, c.Outcome, c.OutcomeTaken = res.Samples, res.Passed, r.Now().Unix(), "", "", nil
		c.Status = CandFailed
		if res.Pass() {
			c.Status = CandPassed
		} else if len(res.Failures) > 0 {
			c.Why = res.Failures[0]
		}
		if err := r.saveRaces(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		r.Logf("race %s: server %s at %s %s: %d of %d reads passed%s", id, short(c.Host), c.URL, c.Status, c.Passed, c.Samples, why(c.Why))
		if r.Outcomes {
			if err := r.publishOutcome(ctx, id, rc, c, token); err != nil {
				r.Logf("race %s: the outcome for %s was not published: %v", id, short(c.Host), err)
			}
		}
	}
	passed := rc.PassedCount()
	switch {
	case uint64(passed) >= rc.K, o.Close && uint64(passed) >= rc.T:
		return r.settleRace(ctx, id, rc, found)
	case o.Close:
		rc.State = RaceClosed
		rc.Note = fmt.Sprintf("closed with %d passing, fewer than t = %d: nothing is paid", passed, rc.T)
		if err := r.saveRaces(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		r.Logf("race %s: %s; the bounty is reclaimable from height %d", id, rc.Note, uint64(rc.Terms.Height)+rc.Deadline)
		return nil
	}
	return fmt.Errorf("%w: %d of K = %d have passed, of %d advertising (run it again, or -close settles with at least t = %d)",
		ErrOpen, passed, rc.K, len(found), rc.T)
}

// challengesPerRun is how many servers one run challenges at most.
func challengesPerRun(k uint64) int { return int(3*k) + 8 } //nolint:gosec // K is at most 64

// dialKeys is what a URL is dialed at: each address its host resolves to,
// with its port (the scheme's own when the URL names none). A host that
// does not resolve is keyed by its name, lower case, and the port. Two
// spellings of one origin (a default port given or left out, a name and
// the address it resolves to) give a key in common.
func (r *Racer) dialKeys(ctx context.Context, raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return []string{strings.ToLower(raw)}
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[strings.ToLower(u.Scheme)]
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		return []string{net.JoinHostPort(ip.String(), port)}
	}
	resolve := r.Resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]string, error) {
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			out := make([]string, 0, len(addrs))
			for _, a := range addrs {
				out = append(out, a.IP.String())
			}
			return out, err
		}
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := resolve(rctx, host)
	if err != nil || len(ips) == 0 {
		return []string{net.JoinHostPort(host, port)}
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		if p := net.ParseIP(ip); p != nil {
			ip = p.String()
		}
		out = append(out, net.JoinHostPort(ip, port))
	}
	sort.Strings(out)
	return out
}

func why(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// challenge prepares the site's challenge from its settings and the
// race's terms.
func (r *Racer) challenge(ctx context.Context, rc *Race) (*challenge.Challenge, error) {
	st := r.st.Sites[rc.Site]
	if st == nil || st.Settings == nil {
		return nil, fmt.Errorf("site %s has no settings in %s", rc.Site, sitesPath(r.data))
	}
	if r.Ref == nil {
		return nil, errors.New("a challenge reads the site's content from the store: the configuration's store block names the publisher's gateway")
	}
	site := &siterec.Site{Bucket: st.Settings.Bucket, Hosts: st.Settings.Hosts, Index: st.Settings.Index, Error: st.Settings.Error}
	ch, err := challenge.New(r.Ref, site, int(rc.CheckC), time.Duration(rc.FirstByte)*time.Millisecond) //nolint:gosec // bounded by the record
	if err != nil {
		return nil, err
	}
	ch.Private = r.Private
	if err := ch.Prepare(ctx); err != nil {
		return nil, err
	}
	return ch, nil
}

// bucketToken is the txid of the bucket token an engine answers for the
// site's bucket: what an outcome says its samples were read against.
func (r *Racer) bucketToken(ctx context.Context, rc *Race) ([32]byte, error) {
	s := r.st.Sites[rc.Site].Settings
	var errs []string
	for _, e := range r.engines {
		outs, err := r.ask(ctx, e, storerec.LookupService, map[string]string{"bucket": s.Bucket, "owner": r.h.Identity(), "id": s.BucketID})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", e, err))
			continue
		}
		for _, o := range outs {
			if tx, err := transaction.NewTransactionFromBEEF(o.Beef); err == nil {
				return [32]byte(*tx.TxID()), nil
			}
		}
		errs = append(errs, e+": no token")
	}
	return [32]byte{}, fmt.Errorf("no engine answered the bucket's token, which an outcome names (bweb race run -outcomes=false runs without outcomes):\n  %s", strings.Join(errs, "\n  "))
}

// ensureTree mints the race's funding tree, an output for each outcome it
// may publish, and waits for its block.
func (r *Racer) ensureTree(ctx context.Context, id string, rc *Race) error {
	w := r.h.Wallet
	if rc.Tree != nil && rc.Tree.BumpHex != "" && rc.TreeUsed >= rc.TreeOutputs {
		// Used up (by audits during the term): every output is spent by an
		// outcome already published, and a new tree takes its place.
		rc.Tree, rc.TreeOutputs, rc.TreeUsed = nil, 0, 0
	}
	if rc.Tree == nil {
		lock, err := carrier.FundingLock(ctx, w, w.Originator, outcomeParams)
		if err != nil {
			return err
		}
		change, err := w.Signer().FundScript()
		if err != nil {
			return err
		}
		count := int(min(max(2*rc.K+2, 8), 64)) //nolint:gosec // bounded
		if rc.State == RaceSettled {
			// For audits, which run as long as the term does.
			count = 64
		}
		tx, coin, err := r.build(ctx, uint64(count), 40*count, func(fee mint.Input) (*transaction.Transaction, error) { //nolint:gosec // bounded
			return mint.FundingTree(lock, count, 1, fee, change, r.fees)
		})
		if err != nil {
			return err
		}
		rc.Tree, rc.TreeOutputs, rc.TreeUsed = &Tx{Txid: tx.TxID().String(), RawHex: hex.EncodeToString(tx.Bytes()), Coin: coin}, uint32(count), 0 //nolint:gosec // bounded
		if err := r.saveRaces(); err != nil {
			rc.Tree = nil
			r.giveBack(coin)
			return fmt.Errorf("state: %w", err)
		}
	}
	if rc.Tree.BumpHex != "" {
		return nil
	}
	tx, err := r.rebuild(ctx, rc.Tree, nil)
	if err != nil {
		return err
	}
	mp, height, what, err := r.settle(ctx, "outcome funding tree", tx)
	switch what {
	case refusedForGood:
		if rerr := r.returnCoin(ctx, rc.Tree.Txid, rc.Tree.Coin); rerr != nil {
			return fmt.Errorf("the outcome funding tree %s was refused (%w): %w", rc.Tree.Txid, err, rerr)
		}
		rc.Tree, rc.TreeOutputs = nil, 0
		if serr := r.saveRaces(); serr != nil {
			return fmt.Errorf("state: %w", serr)
		}
		return fmt.Errorf("the outcome funding tree was refused; run the race again: %w", err)
	case pending:
		return fmt.Errorf("the outcome funding tree %s is not mined yet (run the race again): %w", rc.Tree.Txid, err)
	}
	rc.Tree.BumpHex, rc.Tree.Height, rc.Tree.Coin = funding.BumpHex(mp), height, nil
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	r.Logf("race %s: outcome funding tree %s mined, %d outputs", id, rc.Tree.Txid, rc.TreeOutputs)
	return nil
}

// publishOutcome mints the outcome record of a candidate's challenge, an
// unmined carrier spending one output of the race's tree, and hands it to
// the engines.
func (r *Racer) publishOutcome(ctx context.Context, id string, rc *Race, c *Cand, token [32]byte) error {
	if c.Samples == 0 {
		return nil
	}
	txid, taken, err := r.outcome(ctx, id, rc, c.Ad, c.Samples, c.Passed, c.Status == CandPassed, c.At, token, func(txid string) { c.Outcome = txid })
	c.OutcomeTaken = taken
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if err != nil {
		return err
	}
	r.Logf("race %s: outcome %s published at %d engine(s)", id, txid, len(taken))
	return nil
}

// outcome mints an outcome record, an unmined carrier spending one output
// of the race's tree, and hands it to the engines. minted is told the
// carrier's id before it is sent, so the state names it.
func (r *Racer) outcome(ctx context.Context, id string, rc *Race, ad string, samples, passed int, pass bool, at int64, token [32]byte, minted func(string)) (string, []string, error) {
	if rc.Tree == nil || rc.Tree.BumpHex == "" || rc.TreeUsed >= rc.TreeOutputs {
		// Used up, or not there yet: another, mined before it is used.
		if err := r.ensureTree(ctx, id, rc); err != nil {
			return "", nil, fmt.Errorf("the race's outcome funding tree: %w", err)
		}
	}
	sid, _ := hex.DecodeString(rc.Site)
	adTxid, adVout, err := parseAd(ad)
	if err != nil {
		return "", nil, err
	}
	auditor, err := hex.DecodeString(r.h.Identity())
	if err != nil {
		return "", nil, err
	}
	rec := &siterec.Outcome{Site: [32]byte(sid), AdTxid: adTxid, AdVout: adVout, Token: token, Samples: uint64(samples), Passed: uint64(passed), //nolint:gosec // counts
		Pass: pass, At: uint64(at), Auditor: auditor} //nolint:gosec // a clock after 1970
	raw, err := rec.Encode()
	if err != nil {
		return "", nil, err
	}
	tree, err := funding.Rebuild(rc.Tree.RawHex, rc.Tree.BumpHex, "")
	if err != nil {
		return "", nil, err
	}
	w := r.h.Wallet
	vout := rc.TreeUsed
	tx, err := carrier.Mint(ctx, w, w.Originator, outcomeParams, raw, tree, vout)
	if err != nil {
		return "", nil, err
	}
	// The output is used once the carrier exists, whoever takes it.
	rc.TreeUsed++
	txid := tx.TxID().String()
	minted(txid)
	if err := r.saveRaces(); err != nil {
		return txid, nil, fmt.Errorf("state: %w", err)
	}
	beef, err := tx.BEEF()
	if err != nil {
		return txid, nil, err
	}
	var errs, taken []string
	for _, e := range r.engines {
		if err := r.submitRecord(ctx, e, rc.Site, "outcomes", txid, beef); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", e, err))
			continue
		}
		taken = append(taken, e)
	}
	if len(taken) == 0 {
		return txid, nil, fmt.Errorf("no engine took outcome %s:\n  %s", txid, strings.Join(errs, "\n  "))
	}
	return txid, taken, nil
}

// settleRace decides the settlement and builds it: the servers that
// passed, by rank, the first K whose advertisement is still unspent by the
// chain's own word; nothing unless at least t remain. The hosting output
// and a wallet coin go in; one output a paid rank comes out, each locked
// to the key BRC-29 derives for its host under the publisher's key (prefix
// the base64 of the race's commitment, suffix the base64 of the two-byte
// rank), and the coin's change.
func (r *Racer) settleRace(ctx context.Context, id string, rc *Race, found map[string]*seen) error {
	// A server is paid only while it still advertises: the advertisement
	// the engines list for it now (its latest, a renewal included) is
	// unspent by the chain's own word. A spend is a cancel.
	live := map[string]bool{}
	for _, c := range rc.Cands {
		cur := found[c.Host]
		if c.Status != CandPassed || cur == nil {
			continue
		}
		txid, vout, err := parseAdDisplay(cur.ad)
		if err != nil {
			return err
		}
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		by, err := r.h.View.Chain.Spender(sctx, txid, vout)
		cancel()
		if err != nil {
			return fmt.Errorf("whether advertisement %s is spent (the race settles once the chain says): %w", cur.ad, err)
		}
		live[c.Host] = by == ""
	}
	_, cands, err := r.ranked(rc, live)
	if err != nil {
		return err
	}
	c, err := rc.commitment()
	if err != nil {
		return err
	}
	s := paidrace.Settle(c, rc.Satoshis, int(rc.T), int(rc.K), cands) //nolint:gosec // bounded by the record
	var dropped []string
	for _, d := range s.Dropped {
		dropped = append(dropped, hex.EncodeToString(d))
	}
	if !s.Settled {
		return fmt.Errorf("%w: fewer than t = %d of the servers that passed still advertise (%d dropped); it settles when more pass, or is reclaimed after its deadline", ErrOpen, rc.T, len(dropped))
	}
	// The hosting output, by the chain's own word: a settlement is not
	// built on an output the chain shows spent. A chain that does not say
	// (hostingSpentBy) holds nothing back: the network's answer to the
	// settlement decides.
	if spent, known := r.hostingSpentBy(ctx, id); known && spent != "" {
		if err := r.spentBy(ctx, id, rc, spent, nil); err != nil {
			return err
		}
		// A settlement dropped earlier had mined after all.
		r.remit(ctx, id, rc)
		return nil
	}
	w := r.h.Wallet
	terms, err := funding.Rebuild(rc.Terms.RawHex, rc.Terms.BumpHex, "")
	if err != nil {
		return err
	}
	if len(terms.Outputs) <= hostingVout || terms.Outputs[hostingVout].Satoshis != rc.Satoshis {
		return errors.New("the hosting output recorded is not the terms transaction's")
	}
	change, err := w.Signer().FundScript()
	if err != nil {
		return err
	}
	spend := mint.Input{Tx: terms, Vout: hostingVout, Unlocker: siterec.HostingDerivation.Unlocker(ctx, w, w.Originator)}
	var st *paidrace.Settled
	tx, coin, err := r.build(ctx, 0, 34*len(s.Payees), func(fee mint.Input) (*transaction.Transaction, error) {
		var berr error
		if st, berr = paidrace.SettlementTx(ctx, w.Signer(), spend, s, fee, change, r.fees); berr != nil {
			return nil, berr
		}
		return st.Tx, nil
	})
	if err != nil {
		return err
	}
	payees := make([]Payee, 0, len(s.Payees))
	for i, py := range s.Payees {
		host := hex.EncodeToString(py.Advertiser)
		payees = append(payees, Payee{Rank: py.Rank, Host: host, Satoshis: py.Satoshis, Vout: st.Vouts[i], URL: candURL(rc, host)})
	}
	rc.Settlement = &Settlement{Tx: &Tx{Txid: tx.TxID().String(), RawHex: hex.EncodeToString(tx.Bytes()), Coin: coin}, Payees: payees, Dropped: dropped}
	if err := r.saveRaces(); err != nil {
		rc.Settlement = nil
		r.giveBack(coin)
		return fmt.Errorf("state: %w", err)
	}
	r.Logf("race %s: settlement %s built: %d rank(s) paid", id, rc.Settlement.Tx.Txid, len(payees))
	if err := r.finishSettlement(ctx, id, rc); err != nil {
		return err
	}
	r.remit(ctx, id, rc)
	return nil
}

// parseAdDisplay splits "<txid>.<vout>".
func parseAdDisplay(s string) (string, uint32, error) {
	_, v, err := parseAd(s)
	if err != nil {
		return "", 0, err
	}
	return s[:strings.LastIndexByte(s, '.')], v, nil
}

// hostingSpentBy asks the chain which transaction spends a race's hosting
// output. known is false when the chain did not say: the view has no spend
// source, or the source did not answer, or answered something that is
// neither "unspent" nor a spender (nodeapi.ErrSpendUnknown, which every
// error of Spender is). by is empty with known true only when the chain
// shows the output unspent.
//
// Nothing that cannot be undone is decided on an answer that is not known:
// no race ends as spent, and no recorded transaction is dropped.
func (r *Racer) hostingSpentBy(ctx context.Context, id string) (by string, known bool) {
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	by, err := r.h.View.Chain.Spender(sctx, id, hostingVout)
	if err != nil {
		return "", false
	}
	return by, true
}

// chainTx reads a transaction someone else made from the chain, by the
// bounded parser, and holds the answer to the id asked for.
func (r *Racer) chainTx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := r.h.View.Chain.TxRaw(cctx, txid)
	if err != nil {
		return nil, err
	}
	tx, err := guard.ParseTransaction(raw, len(raw))
	if err != nil || !strings.EqualFold(tx.TxID().String(), txid) {
		return nil, fmt.Errorf("the chain answered other bytes for %s", txid)
	}
	return tx, nil
}

// endSpent ends a race whose hosting output a transaction this race did
// not make has spent: nothing is left to pay from or to reclaim.
func (r *Racer) endSpent(id string, rc *Race, by string) error {
	rc.State, rc.Note = RaceSpent, "the hosting output is spent by "+by+", which this race did not make"
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	r.Logf("race %s: %s", id, rc.Note)
	return fmt.Errorf("race %s: %s", id, rc.Note)
}

// errUndecided is a refused transaction whose fate the chain has not said:
// it stays on record, and the command is run again.
var errUndecided = errors.New("what became of it is not known yet")

// rival says what took the hosting output from rec, a recorded transaction
// the network refused for good. An empty by is the chain showing the
// output unspent: rec is dropped. Otherwise other is the spender, and same
// says it is rec re-encoded (the same outpoints spent, the same outputs
// made, another id). An error wraps errUndecided: the chain did not say
// who spent the output, names rec itself, or did not serve the spender.
func (r *Racer) rival(ctx context.Context, id string, rec *Tx, tx *transaction.Transaction) (by string, other *transaction.Transaction, same bool, err error) {
	by, known := r.hostingSpentBy(ctx, id)
	switch {
	case !known:
		return "", nil, false, fmt.Errorf("%w: the chain does not say whether the hosting output is spent (host.chain must be a source that answers who spent an output)", errUndecided)
	case by == "":
		return "", nil, false, nil
	case strings.EqualFold(by, rec.Txid):
		return "", nil, false, fmt.Errorf("%w: the chain shows the hosting output spent by %s itself", errUndecided, rec.Txid)
	}
	other, oerr := r.chainTx(ctx, by)
	if oerr != nil {
		return "", nil, false, fmt.Errorf("%w: its hosting output is spent by %s, which the chain did not serve: %w", errUndecided, by, oerr)
	}
	return by, other, paidrace.SameEffect(tx, other), nil
}

// adopt records other, which the chain holds under the id by, in place of
// rec, the same transaction as this race sent it, and answers its proof.
// Its change is the wallet's, as rec's would have been.
func (r *Racer) adopt(ctx context.Context, rec *Tx, by string, other *transaction.Transaction) (*transaction.MerklePath, uint32, error) {
	rec.Txid, rec.RawHex = by, hex.EncodeToString(other.Bytes())
	if err := r.saveRaces(); err != nil {
		return nil, 0, fmt.Errorf("state: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	mp, height, err := r.h.View.Chain.Proof(pctx, by)
	cancel()
	if err != nil || mp == nil {
		return nil, 0, fmt.Errorf("%s is not mined yet (run the command again)", by)
	}
	r.newPayer().Change(other, height, mp)
	return mp, height, nil
}

// spentBy decides a race with no transaction on record whose hosting
// output the chain shows spent by the transaction by (other, when the
// caller already read it). A settlement or a reclaim this race dropped,
// mined after all as built or under another id, is taken back as the
// race's own and finished; anything else ends the race as spent. It
// answers nil only when the race ended settled or reclaimed. Every path
// that finds the hosting output spent by something other than the
// transaction on record ends here.
func (r *Racer) spentBy(ctx context.Context, id string, rc *Race, by string, other *transaction.Transaction) error {
	if len(rc.Dropped) == 0 {
		return r.endSpent(id, rc, by)
	}
	if other == nil {
		var err error
		if other, err = r.chainTx(ctx, by); err != nil {
			return fmt.Errorf("race %s: its hosting output is spent by %s, which the chain did not serve (run the command again): %w", id, by, err)
		}
	}
	for i, d := range rc.Dropped {
		rec := d.tx()
		tx, err := transaction.NewTransactionFromHex(rec.RawHex)
		if err != nil || (!strings.EqualFold(by, rec.Txid) && !paidrace.SameEffect(tx, other)) {
			continue
		}
		// The coin it took went back to the wallet at the drop, and the
		// chain has spent it. A transaction built since may hold it: then
		// it is not in the wallet to take out.
		if rec.Coin != nil {
			if _, err := r.h.Wallet.Pool.Remove(*rec.Coin); err != nil {
				r.Logf("race %s: taking the spent coin %s:%d out of the wallet: %v", id, rec.Coin.TxID, rec.Coin.Vout, err)
			}
		}
		rc.Dropped = append(rc.Dropped[:i:i], rc.Dropped[i+1:]...)
		if d.Settlement != nil {
			r.Logf("race %s: settlement %s, dropped earlier, mined as %s: adopted", id, rec.Txid, by)
			rc.Settlement, rc.Reclaim = d.Settlement, nil
			mp, height, err := r.adopt(ctx, rec, by, other)
			if err != nil {
				return err
			}
			return r.settled(id, rc, mp, height)
		}
		r.Logf("race %s: reclaim %s, dropped earlier, mined as %s: adopted", id, rec.Txid, by)
		rc.Reclaim, rc.Settlement = d.Reclaim, nil
		_, height, err := r.adopt(ctx, rec, by, other)
		if err != nil {
			return err
		}
		return r.reclaimed(id, rc, height)
	}
	return r.endSpent(id, rc, by)
}

// drop gives up a recorded transaction the network refused while the
// hosting output reads unspent: its coin goes back to the wallet, and the
// transaction is kept in case it mines after all. A race keeps the last
// maxDropped; the note says when an older one was forgotten.
func (r *Racer) drop(ctx context.Context, rc *Race, d Dropped) error {
	rec, what := d.tx(), "a reclaim"
	if d.Settlement != nil {
		what = "a settlement"
	}
	if err := r.returnCoin(ctx, rec.Txid, rec.Coin); err != nil {
		return err
	}
	rc.Dropped = append(rc.Dropped, d)
	rc.Note = what + " was refused by the network and dropped"
	if n := len(rc.Dropped) - maxDropped; n > 0 {
		for _, old := range rc.Dropped[:n] {
			rc.Note += fmt.Sprintf("; the dropped transaction %s is no longer kept (a race keeps %d)", old.tx().Txid, maxDropped)
		}
		rc.Dropped = append([]Dropped(nil), rc.Dropped[n:]...)
	}
	return nil
}

// finishSettlement sends a recorded settlement and waits for its block.
func (r *Racer) finishSettlement(ctx context.Context, id string, rc *Race) error {
	s := rc.Settlement
	if s.Tx.BumpHex != "" {
		return nil
	}
	tx, err := r.rebuild(ctx, s.Tx, rc.Terms)
	if err != nil {
		return err
	}
	mp, height, what, err := r.settle(ctx, "race settlement", tx)
	switch what {
	case refusedForGood:
		// Refused because the hosting output went to another transaction?
		// That one is either this settlement as a miner re-encoded it,
		// which is adopted as what was sent, or a different transaction,
		// which ends the race as spent. With the output unspent the
		// settlement is dropped and built again. A chain that does not
		// say leaves the settlement on record.
		by, other, same, rerr := r.rival(ctx, id, s.Tx, tx)
		switch {
		case rerr != nil:
			return fmt.Errorf("settlement %s was refused (%w), and %w (run the race again)", s.Tx.Txid, err, rerr)
		case by == "":
			refused := s.Tx.Txid
			if derr := r.drop(ctx, rc, Dropped{Settlement: s}); derr != nil {
				return fmt.Errorf("settlement %s was refused (%w): %w", refused, err, derr)
			}
			rc.Settlement = nil
			if serr := r.saveRaces(); serr != nil {
				return fmt.Errorf("state: %w", serr)
			}
			return fmt.Errorf("settlement %s was refused and is dropped; run the race again: %w", refused, err)
		case !same:
			if rerr := r.returnCoin(ctx, s.Tx.Txid, s.Tx.Coin); rerr != nil {
				return fmt.Errorf("settlement %s was refused (%w): %w", s.Tx.Txid, err, rerr)
			}
			// The spender may be a transaction this race dropped earlier:
			// then it is the race's own, and the race is finished by it.
			rc.Settlement = nil
			return r.spentBy(ctx, id, rc, by, other)
		}
		r.Logf("race %s: settlement %s mined re-encoded as %s: adopted", id, s.Tx.Txid, by)
		if mp, height, err = r.adopt(ctx, s.Tx, by, other); err != nil {
			return fmt.Errorf("settlement %w", err)
		}
	case pending:
		return fmt.Errorf("settlement %s is not mined yet (run the race again): %w", s.Tx.Txid, err)
	}
	return r.settled(id, rc, mp, height)
}

// settled records a race's settlement as mined.
func (r *Racer) settled(id string, rc *Race, mp *transaction.MerklePath, height uint32) error {
	s := rc.Settlement
	s.Tx.BumpHex, s.Tx.Height, s.Tx.Coin = funding.BumpHex(mp), height, nil
	rc.State, rc.Note, rc.Settled = RaceSettled, "", r.Now().Unix()
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	for _, py := range s.Payees {
		r.Logf("race %s: rank %d, server %s: %d satoshis, output %s.%d", id, py.Rank, short(py.Host), py.Satoshis, s.Tx.Txid, py.Vout)
	}
	r.Logf("race %s: settled at height %d", id, height)
	return nil
}

// reclaimed records a race's reclaim as mined.
func (r *Racer) reclaimed(id string, rc *Race, height uint32) error {
	rc.Reclaim.Height, rc.Reclaim.Coin = height, nil
	rc.State, rc.Note = RaceReclaimed, ""
	if err := r.saveRaces(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	r.Logf("race %s: %d satoshis reclaimed by %s at height %d", id, rc.Satoshis, rc.Reclaim.Txid, height)
	return nil
}

// ErrBeforeDeadline is a reclaim asked for before the race's deadline.
var ErrBeforeDeadline = errors.New("the race's deadline has not come; a bounty is reclaimed only after it")

// Reclaim spends a race's hosting output back to the wallet, once its
// deadline has come and nothing was paid from it.
func (r *Racer) Reclaim(ctx context.Context, id string) error {
	rc, ok := r.rf.Races[id]
	if !ok {
		return fmt.Errorf("no race %s in %s", id, racesPath(r.data))
	}
	again := false
	switch {
	case rc.State == RaceReclaimed:
		return nil
	case rc.State == RaceSpent && rc.Reclaim == nil:
		// The spend that ended the race may have left the chain again (a
		// reorganization): an output the chain now shows unspent is
		// reclaimed. The race pays nobody either way.
		if by, known := r.hostingSpentBy(ctx, id); !known || by != "" {
			return fmt.Errorf("race %s: %s", id, rc.Note)
		}
		// The race stays spent until the deadline check below has passed.
		again = true
	case rc.State == RaceSettled || rc.Settlement != nil:
		return fmt.Errorf("race %s has a settlement, %s: bweb race run finishes it", id, rc.Settlement.Tx.Txid)
	case rc.Terms.BumpHex == "":
		return fmt.Errorf("race %s: its terms are not mined yet", id)
	}
	if rc.Reclaim == nil {
		r.readTip(ctx)
		at := uint64(rc.Terms.Height) + rc.Deadline
		if r.tip == 0 || uint64(r.tip) < at {
			return fmt.Errorf("%w: height %d, reclaimable from %d", ErrBeforeDeadline, r.tip, at)
		}
		if again {
			r.Logf("race %s: read spent, and the chain shows its hosting output unspent: closed, to be reclaimed", id)
			rc.State, rc.Note = RaceClosed, "read spent, then unspent by the chain: closed"
			if err := r.saveRaces(); err != nil {
				return fmt.Errorf("state: %w", err)
			}
		}
		if spent, known := r.hostingSpentBy(ctx, id); known && spent != "" {
			return r.spentBy(ctx, id, rc, spent, nil)
		}
		w := r.h.Wallet
		terms, err := funding.Rebuild(rc.Terms.RawHex, rc.Terms.BumpHex, "")
		if err != nil {
			return err
		}
		change, err := w.Signer().FundScript()
		if err != nil {
			return err
		}
		spend := mint.Input{Tx: terms, Vout: hostingVout, Unlocker: siterec.HostingDerivation.Unlocker(ctx, w, w.Originator)}
		// The hosting output pays its own fee when it can, so a reclaim
		// holds no wallet coin for a block; one too small for its fee
		// takes a coin.
		var coin *bwallet.Output
		tx, err := paidrace.ReclaimTx(spend, nil, change, r.fees)
		if errors.Is(err, mint.ErrInsufficient) {
			tx, coin, err = r.build(ctx, 0, 34, func(fee mint.Input) (*transaction.Transaction, error) {
				return paidrace.ReclaimTx(spend, &fee, change, r.fees)
			})
		}
		if err != nil {
			return err
		}
		rc.Reclaim = &Tx{Txid: tx.TxID().String(), RawHex: hex.EncodeToString(tx.Bytes()), Coin: coin}
		if err := r.saveRaces(); err != nil {
			rc.Reclaim = nil
			r.giveBack(coin)
			return fmt.Errorf("state: %w", err)
		}
	}
	tx, err := r.rebuild(ctx, rc.Reclaim, rc.Terms)
	if err != nil {
		return err
	}
	_, height, what, err := r.settle(ctx, "race reclaim", tx)
	switch what {
	case refusedForGood:
		// As a refused settlement: a reclaim that mined re-encoded is this
		// reclaim, one spent elsewhere ends the race, one whose output
		// reads unspent is dropped, and a chain that does not say leaves
		// it on record.
		rec := rc.Reclaim
		by, other, same, rerr := r.rival(ctx, id, rec, tx)
		switch {
		case rerr != nil:
			return fmt.Errorf("reclaim %s was refused (%w), and %w (run the command again)", rec.Txid, err, rerr)
		case by == "":
			if derr := r.drop(ctx, rc, Dropped{Reclaim: rec}); derr != nil {
				return fmt.Errorf("reclaim %s was refused (%w): %w", rec.Txid, err, derr)
			}
			rc.Reclaim = nil
			if serr := r.saveRaces(); serr != nil {
				return fmt.Errorf("state: %w", serr)
			}
			return fmt.Errorf("reclaim %s was refused and is dropped: %w", rec.Txid, err)
		case !same:
			if rerr := r.returnCoin(ctx, rec.Txid, rec.Coin); rerr != nil {
				return fmt.Errorf("reclaim %s was refused (%w): %w", rec.Txid, err, rerr)
			}
			rc.Reclaim = nil
			return r.spentBy(ctx, id, rc, by, other)
		}
		r.Logf("race %s: reclaim %s mined re-encoded as %s: adopted", id, rec.Txid, by)
		if _, height, err = r.adopt(ctx, rec, by, other); err != nil {
			return fmt.Errorf("reclaim %w", err)
		}
	case pending:
		return fmt.Errorf("reclaim %s is not mined yet (run the command again): %w", rc.Reclaim.Txid, err)
	}
	return r.reclaimed(id, rc, height)
}
