package module

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/lightwebinc/bcommon/chaintoken"
	bmodule "github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bcommon/pushdrop"
	"github.com/lightwebinc/bcommon/replay"

	"github.com/lightwebinc/bweb/siterec"
)

// MaxAnswer bounds the outputs one answer lists.
const MaxAnswer = 1000

// maxStored bounds a stored BEEF the index reads back: the engine stored
// it, so this only stops a corrupt row.
const maxStored = 16 << 20

// maxHops bounds a walk back through an advertisement's renewals.
const maxHops = 64

// row is one admitted output.
type row struct {
	op      transaction.Outpoint
	site    [32]byte
	claim   siterec.Claim
	height  uint32 // 0 while unmined (an outcome)
	spent   bool
	spentBy *chainhash.Hash

	token   *siterec.Site
	terms   *siterec.Terms
	hosting transaction.Outpoint // a terms row's hosting output
	ad      *siterec.Advertisement
	first   transaction.Outpoint // an advertisement's first in its renewals
	firstAt uint32               // and that one's block
	renewed *transaction.Outpoint
	inputs  []transaction.Outpoint // an advertisement's transaction's inputs
	outcome *siterec.Outcome
}

// Service is ls_bweb: every site this host carries, indexed from what its
// topics admit, rebuilt from the host's rows at startup (Restore).
type Service struct {
	host bmodule.Host
	now  func() time.Time

	// Tip is the header source's height, which tells terms past their
	// deadline from open ones; nil (or an answer that fails) filters none.
	// It is read at most every tipEvery.
	Tip        func(context.Context) (uint32, error)
	tipMu      sync.Mutex
	tipAt      time.Time // last read, answered or not
	tipH       uint32    // last height answered
	refreshing bool      // a read in flight: others take tipH meanwhile

	// topics are the sites this service answers for, by topic name: a
	// topic carries only a prefix of its site's id (siterec.TopicIDHex),
	// so the full id comes from the sites the module mounts.
	topics map[string][32]byte

	// Trees is the chain source a replay reads a site's chain tree from,
	// the parent of its first token, which no host keeps (replay.go); nil
	// when the host has none.
	Trees replay.TreeSource
	// headers and maxBEEF are the topic managers', for a replay to hold
	// what it assembles to the admission rules before it answers it.
	headers chaintracker.ChainTracker
	maxBEEF int

	mu      sync.Mutex
	rows    map[transaction.Outpoint]*row
	bySite  map[[32]byte]map[transaction.Outpoint]*row
	storage bmodule.RestoreStorage
}

var (
	_ bmodule.LookupService = (*Service)(nil)
	_ bmodule.SpendListener = (*Service)(nil)
	_ bmodule.Restorer      = (*Service)(nil)
)

// NewService is an empty index. now is the clock an advertisement's expiry
// is read against; nil is time.Now.
func NewService(host bmodule.Host, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{host: host, now: now, topics: map[string][32]byte{}, rows: map[transaction.Outpoint]*row{}, bySite: map[[32]byte]map[transaction.Outpoint]*row{}}
}

// Counts is what the index holds, by claim.
func (s *Service) Counts() map[siterec.Claim]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[siterec.Claim]int{}
	for _, r := range s.rows {
		out[r.claim]++
	}
	return out
}

// Sites is how many sites the index holds a row of.
func (s *Service) Sites() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bySite)
}

// AdmissionMode implements module.LookupService: the whole transaction,
// since an advertisement's renewal is read from its inputs.
func (*Service) AdmissionMode() bmodule.AdmissionMode { return bmodule.AdmitWholeTx }

// SpendNotificationMode implements module.LookupService.
func (*Service) SpendNotificationMode() bmodule.SpendNotificationMode { return bmodule.SpendTxid }

// OutputAdmittedByTopic implements module.LookupService. What a topic
// manager admitted is indexed; an output the index cannot read (which the
// manager would not have admitted) is logged and left out, never an error
// that would fail the engine's admission.
func (s *Service) OutputAdmittedByTopic(ctx context.Context, p *bmodule.OutputAdmittedByTopic) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.index(ctx, p.Outpoint, p.Topic, p.AtomicBEEF, false); err != nil {
		s.host.Log("ls_bweb could not index an admitted output", map[string]any{"outpoint": p.Outpoint.String(), "topic": p.Topic, "err": err.Error()})
	}
	return nil
}

// OutputSpent implements module.SpendListener.
func (s *Service) OutputSpent(_ context.Context, p *bmodule.OutputSpent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.rows[p.Outpoint]; r != nil {
		r.spent, r.spentBy = true, p.SpendingTxid
	}
	return nil
}

// OutputEvicted implements module.LookupService.
func (s *Service) OutputEvicted(_ context.Context, op *transaction.Outpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rows[*op]
	if r == nil {
		return nil
	}
	delete(s.rows, *op)
	if m := s.bySite[r.site]; m != nil {
		delete(m, *op)
		if len(m) == 0 {
			delete(s.bySite, r.site)
		}
	}
	return nil
}

// Restore implements module.Restorer: the index from the host's unspent
// rows, oldest block first, so a renewal finds the advertisement it
// renews. A renewal whose predecessor is spent (and so not among the rows)
// reads it through storage.
func (s *Service) Restore(ctx context.Context, outputs []bmodule.Output, storage bmodule.RestoreStorage) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storage = storage
	sorted := append([]bmodule.Output(nil), outputs...)
	sort.SliceStable(sorted, func(i, j int) bool { return height(sorted[i].BlockHeight) < height(sorted[j].BlockHeight) })
	n := 0
	for _, o := range sorted {
		if o.Beef == nil {
			continue
		}
		if err := s.index(ctx, o.Outpoint, o.Topic, o.Beef, o.Spent); err != nil {
			s.host.Log("ls_bweb could not restore a row", map[string]any{"outpoint": o.Outpoint.String(), "topic": o.Topic, "err": err.Error()})
			continue
		}
		n++
	}
	s.relink()
	return n, nil
}

// relink links every renewal the index holds both ends of, once every row
// is in: a renewal restored before its predecessor (the same block) found
// it only through storage. Each takes its chain's first sight, walked back
// through the index, at most maxHops. The caller holds s.mu.
func (s *Service) relink() {
	for _, r := range s.rows {
		if p := s.heldPredecessor(r); p != nil {
			op := r.op
			p.renewed = &op
		}
	}
	for _, r := range s.rows {
		if r.ad == nil {
			continue
		}
		cur := r
		for hop := 0; hop < maxHops; hop++ {
			p := s.heldPredecessor(cur)
			if p == nil {
				break
			}
			cur = p
		}
		if cur != r {
			r.first, r.firstAt = cur.first, cur.firstAt
		}
	}
}

// heldPredecessor is the advertisement the index holds that r renews.
func (s *Service) heldPredecessor(r *row) *row {
	if r.ad == nil {
		return nil
	}
	for _, in := range r.inputs {
		if p := s.rows[in]; p != nil && p.ad != nil && p.site == r.site && bytes.Equal(p.ad.Host, r.ad.Host) && p.ad.Expiry < r.ad.Expiry {
			return p
		}
	}
	return nil
}

// height orders unmined rows (an outcome's 0) after every mined one.
func height(h uint32) uint64 {
	if h == 0 {
		return 1 << 32
	}
	return uint64(h)
}

// index reads one admitted output and files it. The caller holds s.mu.
func (s *Service) index(ctx context.Context, op transaction.Outpoint, topic string, beef []byte, spent bool) error {
	site, ok := s.topics[topic]
	if !ok {
		return fmt.Errorf("not the topic of a site this service answers for: %s", topic)
	}
	if old := s.rows[op]; old != nil {
		// Admitted again (two submissions raced past the engine's duplicate
		// check): the same bytes, so the row stands, and a spend it was
		// told of is never forgotten.
		old.spent = old.spent || spent
		return nil
	}
	tx, err := chaintoken.Stored(beef, maxStored)
	if err != nil {
		return err
	}
	if *tx.TxID() != op.Txid || int(op.Index) >= len(tx.Outputs) || tx.Outputs[op.Index].LockingScript == nil {
		return errors.New("the BEEF's subject is not the outpoint's transaction")
	}
	r := &row{op: op, site: site, spent: spent}
	if tx.MerklePath != nil {
		r.height = tx.MerklePath.BlockHeight
	}
	o := tx.Outputs[op.Index]
	r.claim = siterec.Classify(*o.LockingScript)
	switch r.claim {
	case siterec.ClaimSite:
		t, at, err := siterec.ReadSite(tx)
		if err != nil {
			return err
		}
		if uint32(at) != op.Index { //nolint:gosec // bounded by the transaction's outputs
			return errors.New("the site token is another output")
		}
		r.token = t
	case siterec.ClaimTerms:
		rec, err := recordOf(*o.LockingScript, 2)
		if err != nil {
			return err
		}
		if r.terms, err = siterec.DecodeTerms(rec); err != nil {
			return err
		}
		r.hosting = transaction.Outpoint{Txid: op.Txid, Index: r.terms.Vout}
	case siterec.ClaimHosting:
	case siterec.ClaimAd:
		rec, err := recordOf(*o.LockingScript, 2)
		if err != nil {
			return err
		}
		if r.ad, err = siterec.DecodeAdvertisement(rec); err != nil {
			return err
		}
		r.first, r.firstAt = op, r.height
		for _, in := range tx.Inputs {
			r.inputs = append(r.inputs, transaction.Outpoint{Txid: *in.SourceTXID, Index: in.SourceTxOutIndex})
		}
		s.renews(ctx, r, tx, topic)
	case siterec.ClaimOutcome:
		rec, err := recordOf(*o.LockingScript, 1)
		if err != nil {
			return err
		}
		if r.outcome, err = siterec.DecodeOutcome(rec); err != nil {
			return err
		}
	default:
		return fmt.Errorf("an output that claims %q", r.claim)
	}
	s.rows[op] = r
	m := s.bySite[site]
	if m == nil {
		m = map[transaction.Outpoint]*row{}
		s.bySite[site] = m
	}
	m[op] = r
	return nil
}

// recordOf is the record of a record output: the second push of a tagged
// one (fields 2), the first of a carrier (fields 1).
func recordOf(s []byte, fields int) ([]byte, error) {
	f, ok := pushdrop.Fields(s)
	if !ok || len(f) != fields+1 {
		return nil, errors.New("not a record output")
	}
	return f[fields-1], nil
}

// renews finds the advertisement r renews among the outputs its
// transaction's inputs spend: one of the same host and site with an earlier
// expiry (bstore's renewal rule). r keeps that one's first sight. The
// caller holds s.mu.
func (s *Service) renews(ctx context.Context, r *row, tx *transaction.Transaction, topic string) {
	if p := s.predecessor(ctx, r, tx, topic, 0); p != nil {
		if s.rows[p.op] == p {
			op := r.op
			p.renewed = &op
		}
		r.first, r.firstAt = p.first, p.firstAt
	}
}

// predecessor is the advertisement r renews: one the index holds, else one
// read through the host's storage (a spent one, after a restore), whose own
// first sight is found the same way, at most maxHops back.
func (s *Service) predecessor(ctx context.Context, r *row, tx *transaction.Transaction, topic string, hops int) *row {
	for _, in := range tx.Inputs {
		prev := transaction.Outpoint{Txid: *in.SourceTXID, Index: in.SourceTxOutIndex}
		p := s.rows[prev]
		if p == nil && hops < maxHops {
			p = s.storedAd(ctx, prev, topic, hops+1)
		}
		if p != nil && p.ad != nil && p.site == r.site && bytes.Equal(p.ad.Host, r.ad.Host) && p.ad.Expiry < r.ad.Expiry {
			return p
		}
	}
	return nil
}

// storedAd reads an advertisement the index does not hold through the
// host's storage, with its first sight.
func (s *Service) storedAd(ctx context.Context, op transaction.Outpoint, topic string, hops int) *row {
	if s.storage == nil {
		return nil
	}
	o, err := s.storage.FindOutput(ctx, &op, topic)
	if err != nil || o == nil || o.Beef == nil {
		return nil
	}
	tx, err := chaintoken.Stored(o.Beef, maxStored)
	if err != nil || *tx.TxID() != op.Txid || int(op.Index) >= len(tx.Outputs) || tx.Outputs[op.Index].LockingScript == nil {
		return nil
	}
	rec, err := recordOf(*tx.Outputs[op.Index].LockingScript, 2)
	if err != nil {
		return nil
	}
	ad, err := siterec.DecodeAdvertisement(rec)
	if err != nil {
		return nil
	}
	r := &row{op: op, claim: siterec.ClaimAd, ad: ad, spent: true, first: op}
	r.site = s.topics[topic]
	if tx.MerklePath != nil {
		r.height = tx.MerklePath.BlockHeight
	}
	r.firstAt = r.height
	if p := s.predecessor(ctx, r, tx, topic, hops); p != nil {
		r.first, r.firstAt = p.first, p.firstAt
	}
	return r
}

// Query is a question to ls_bweb, as JSON. Kind is one of the Kinds; Site
// is a site id in lower-case hex; Host a host name; Ad and Token an
// outpoint as "<txid>.<vout>".
type Query struct {
	Kind  string `json:"kind"`
	Site  string `json:"site,omitempty"`
	Host  string `json:"host,omitempty"`
	Ad    string `json:"ad,omitempty"`
	Token string `json:"token,omitempty"`
}

// The kinds of question.
const (
	KindSite     = "site"     // the site's latest token, unspent; nothing once closed
	KindTokens   = "tokens"   // every token the host holds of the site, by seq
	KindHost     = "host"     // the latest token of each public site that names the host
	KindTerms    = "terms"    // terms of the site's owner whose hosting output is unspent
	KindAds      = "ads"      // unspent advertisements for the site, not expired
	KindOutcomes = "outcomes" // outcomes for the site, newest first; of one advertisement with Ad
	KindAdChain  = "ad-chain" // freeform: an advertisement's first sight and renewal
	KindToken    = "token"    // the site's token at the outpoint Token, spent or not
)

// Kinds lists every kind, for documentation and metrics.
var Kinds = []string{KindSite, KindTokens, KindHost, KindTerms, KindAds, KindOutcomes, KindAdChain, KindToken}

// AdChain is the ad-chain answer: what a proof cannot show, the first
// advertisement of a renewal chain (whose block ranks the chain in a race)
// and whether this one is spent or renewed.
type AdChain struct {
	Ad          string `json:"ad"`
	First       string `json:"first"`
	FirstHeight uint32 `json:"firstHeight"`
	Height      uint32 `json:"height"`
	Spent       bool   `json:"spent"`
	RenewedBy   string `json:"renewedBy,omitempty"`
}

func parseOutpoint(s string) (transaction.Outpoint, error) {
	txid, vout, ok := strings.Cut(s, ".")
	if !ok {
		return transaction.Outpoint{}, errors.New("ls_bweb: an outpoint is <txid>.<vout>")
	}
	h, err := chainhash.NewHashFromHex(txid)
	if err != nil || len(txid) != 64 {
		return transaction.Outpoint{}, errors.New("ls_bweb: an outpoint's txid is 64 hex digits")
	}
	v, err := strconv.ParseUint(vout, 10, 32)
	if err != nil {
		return transaction.Outpoint{}, errors.New("ls_bweb: an outpoint's index is a decimal uint32")
	}
	return transaction.Outpoint{Txid: *h, Index: uint32(v)}, nil
}

func parseSite(s string) ([32]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 || strings.ToLower(s) != s {
		return [32]byte{}, errors.New("ls_bweb: a site is 64 lower-case hex digits")
	}
	return [32]byte(b), nil
}

// Lookup implements module.LookupService. Every kind but ad-chain is a
// formula answer, outpoints the engine hydrates with their proofs.
func (s *Service) Lookup(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	if q == nil || q.Service != siterec.LookupService {
		return nil, fmt.Errorf("ls_bweb: not a question for %s", siterec.LookupService)
	}
	var query Query
	dec := json.NewDecoder(bytes.NewReader(q.Query))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&query); err != nil {
		return nil, fmt.Errorf("ls_bweb: the query is not {kind, site, host, ad, token}: %w", err)
	}
	var tip uint32
	if query.Kind == KindTerms {
		tip = s.height(ctx) // before s.mu: it may ask the header source
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host != nil {
		s.host.Metrics().Inc("bweb_lookups_total", map[string]string{"kind": query.Kind}, 1)
	}
	if query.Kind == KindAdChain {
		op, err := parseOutpoint(query.Ad)
		if err != nil {
			return nil, err
		}
		r := s.rows[op]
		if r == nil || r.ad == nil {
			return &lookup.LookupAnswer{Type: lookup.AnswerTypeFreeform, Result: nil}, nil
		}
		ac := AdChain{Ad: op.String(), First: r.first.String(), FirstHeight: r.firstAt, Height: r.height, Spent: r.spent}
		if r.renewed != nil {
			ac.RenewedBy = r.renewed.String()
		}
		return &lookup.LookupAnswer{Type: lookup.AnswerTypeFreeform, Result: ac}, nil
	}
	if query.Kind == KindToken {
		site, err := parseSite(query.Site)
		if err != nil {
			return nil, err
		}
		op, err := parseOutpoint(query.Token)
		if err != nil {
			return nil, err
		}
		ans := &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: []lookup.LookupFormula{}}
		if s.holdsToken(ctx, site, op) {
			ans.Formulas = append(ans.Formulas, lookup.LookupFormula{Outpoint: &op})
		}
		return ans, nil
	}
	var rows []*row
	switch query.Kind {
	case KindHost:
		if !siterec.ValidHost(query.Host) {
			return nil, errors.New("ls_bweb: host is not a lower-case DNS name")
		}
		for site := range s.bySite {
			if t := s.latest(site); t != nil && t.token.Public && contains(t.token.Hosts, query.Host) {
				rows = append(rows, t)
			}
		}
		sort.Slice(rows, func(i, j int) bool { return less(rows[i], rows[j]) })
	case KindSite, KindTokens, KindTerms, KindAds, KindOutcomes:
		site, err := parseSite(query.Site)
		if err != nil {
			return nil, err
		}
		rows, err = s.answer(query, site, tip)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("ls_bweb: kind is one of %s", strings.Join(Kinds, ", "))
	}
	if len(rows) > MaxAnswer {
		rows = rows[:MaxAnswer]
	}
	ans := &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: make([]lookup.LookupFormula, 0, len(rows))}
	for _, r := range rows {
		op := r.op
		ans.Formulas = append(ans.Formulas, lookup.LookupFormula{Outpoint: &op})
	}
	return ans, nil
}

// tipEvery is how often the header source's height is read for terms.
const tipEvery = 10 * time.Second

// height is the header source's height, read at most every tipEvery
// whether it answers or not, by one lookup at a time: the others take the
// last height answered meanwhile, so a header source that hangs costs one
// lookup a wait and never queues the rest. 0 when none has answered, which
// filters no terms.
func (s *Service) height(ctx context.Context) uint32 {
	if s.Tip == nil {
		return 0
	}
	s.tipMu.Lock()
	if s.refreshing || (!s.tipAt.IsZero() && s.now().Sub(s.tipAt) < tipEvery) {
		h := s.tipH
		s.tipMu.Unlock()
		return h
	}
	s.refreshing = true
	s.tipMu.Unlock()
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	h, err := s.Tip(tctx)
	cancel()
	s.tipMu.Lock()
	defer s.tipMu.Unlock()
	s.refreshing, s.tipAt = false, s.now()
	if err == nil {
		s.tipH = h
	}
	return s.tipH
}

// answer is the rows of a question about one site, tip the chain's height
// (0 unknown). The caller holds s.mu.
func (s *Service) answer(q Query, site [32]byte, tip uint32) ([]*row, error) {
	var rows []*row
	m := s.bySite[site]
	switch q.Kind {
	case KindSite:
		if t := s.latest(site); t != nil {
			rows = append(rows, t)
		}
	case KindTokens:
		for _, r := range m {
			if r.token != nil {
				rows = append(rows, r)
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].token.Seq < rows[j].token.Seq })
	case KindTerms:
		owner := s.owner(site)
		for _, r := range m {
			if r.terms == nil || owner == nil || !bytes.Equal(r.terms.Owner, owner) {
				continue
			}
			if h := s.rows[r.hosting]; h == nil || h.spent {
				continue
			}
			// At its deadline the race is over whatever its hosting output
			// shows here: no run settles it any more and the owner may
			// reclaim it (the race client's rule), and a settlement or
			// reclaim carries no record a host admits, so this is how a
			// host stops answering a closed race at all.
			if tip > 0 && r.height > 0 && uint64(tip) >= uint64(r.height)+uint64(r.terms.Deadline) {
				continue
			}
			rows = append(rows, r)
		}
		sort.Slice(rows, func(i, j int) bool { return less(rows[i], rows[j]) })
	case KindAds:
		now := uint64(s.now().Unix()) //nolint:gosec // a clock after 1970
		for _, r := range m {
			if r.ad != nil && !r.spent && r.ad.Expiry > now {
				rows = append(rows, r)
			}
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].firstAt != rows[j].firstAt {
				return rows[i].firstAt < rows[j].firstAt
			}
			return less(rows[i], rows[j])
		})
	case KindOutcomes:
		var of *transaction.Outpoint
		if q.Ad != "" {
			op, err := parseOutpoint(q.Ad)
			if err != nil {
				return nil, err
			}
			of = &op
		}
		for _, r := range m {
			if r.outcome == nil || (of != nil && (r.outcome.AdTxid != [32]byte(of.Txid) || r.outcome.AdVout != of.Index)) {
				continue
			}
			rows = append(rows, r)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].outcome.At != rows[j].outcome.At {
				return rows[i].outcome.At > rows[j].outcome.At
			}
			return less(rows[i], rows[j])
		})
	}
	return rows, nil
}

// holdsToken reports whether the host holds a token of site at op: one
// the index holds, else one read through the host's storage, since the
// index is rebuilt from the unspent rows at startup and a token its
// successor spent is then only there. The caller holds s.mu, which is
// let go for the read of storage: a question any client may ask does not
// hold admission and every other lookup behind a storage round trip.
func (s *Service) holdsToken(ctx context.Context, site [32]byte, op transaction.Outpoint) bool {
	if r := s.rows[op]; r != nil {
		return r.token != nil && r.site == site
	}
	storage := s.storage
	s.mu.Unlock()
	tx, err := s.storedToken(ctx, storage, site, op)
	s.mu.Lock()
	return err == nil && tx != nil
}

// storedToken reads the token of site at op through storage, as the engine
// stores it (alone, with its proof); nil, nil when storage holds none
// there. It reads nothing s.mu guards.
func (s *Service) storedToken(ctx context.Context, storage bmodule.RestoreStorage, site [32]byte, op transaction.Outpoint) (*transaction.Transaction, error) {
	topic := siterec.Topic(site)
	if mounted, ok := s.topics[topic]; !ok || mounted != site || storage == nil {
		return nil, nil
	}
	o, err := storage.FindOutput(ctx, &op, topic)
	if err != nil || o == nil || o.Beef == nil {
		return nil, err
	}
	tx, err := chaintoken.Stored(o.Beef, maxStored)
	if err != nil || *tx.TxID() != op.Txid {
		return nil, nil
	}
	t, at, err := siterec.ReadSite(tx)
	if err != nil || uint32(at) != op.Index || t.Site != site { //nolint:gosec // bounded by the transaction's outputs
		return nil, nil
	}
	return tx, nil
}

// latest is the site's unspent token of the highest seq: its settings. A
// site whose every token is spent is closed and has none. The caller holds
// s.mu.
func (s *Service) latest(site [32]byte) *row {
	var best *row
	for _, r := range s.bySite[site] {
		if r.token != nil && !r.spent && (best == nil || r.token.Seq > best.token.Seq) {
			best = r
		}
	}
	return best
}

// owner is the site's owner key, from any token the host holds: every
// token of a chain names the same owner (siterec.SameChain).
func (s *Service) owner(site [32]byte) []byte {
	for _, r := range s.bySite[site] {
		if r.token != nil {
			return r.token.Owner
		}
	}
	return nil
}

// less orders rows by block, then outpoint: the same on every host.
func less(a, b *row) bool {
	if a.height != b.height {
		return height(a.height) < height(b.height)
	}
	if c := bytes.Compare(a.op.Txid[:], b.op.Txid[:]); c != 0 {
		return c < 0
	}
	return a.op.Index < b.op.Index
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}

// GetDocumentation implements module.LookupService.
func (*Service) GetDocumentation() string {
	return strings.Join([]string{
		"# " + siterec.LookupService,
		"",
		"Answers every bweb site this host carries. A query is JSON `{kind, site, host, ad, token}`:",
		"`site` (the latest unspent token), `tokens`, `host` (the latest token of each public site",
		"naming the host; a name in a site record is a claim, not ownership), `terms` (the owner's,",
		"hosting output unspent), `ads` (unspent, not expired, by first sight), `outcomes` (newest",
		"first; of one advertisement with `ad`), `token` (the site's token at the outpoint `token`,",
		"spent or not), each answered as outputs with their proofs; and `ad-chain`, freeform: an",
		"advertisement's first sight and renewal.",
	}, "\n")
}

// GetMetaData implements module.LookupService.
func (*Service) GetMetaData() *overlay.MetaData {
	return &overlay.MetaData{Name: siterec.LookupService, Description: "bweb sites: settings, hosting terms, serving advertisements, outcomes."}
}
