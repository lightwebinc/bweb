package module

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/guard"
	bmodule "github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bcommon/replay"

	"github.com/lightwebinc/bweb/siterec"
)

// Ordered replay (bcommon module.Replayer): how this host repairs a gap on
// a site's topic from a sibling host. A bweb topic is never synchronized as
// unspent outputs (docs/spec.md section 8): a site token is admitted only
// in the BEEF of the token and its parent, and a host stores a token alone
// with its proof, so the replayer assembles each token's BEEF itself. The
// questions are ls_bweb's own, asked of the peer's ls_bweb; everything
// answered is admitted here through the host's ordinary path, so every
// rule of section 8 holds.
//
// A walk is four phases, each finished before the next reads the index:
//
//  1. tokens: the peer's tokens of the site (tokens), by seq. Each one this
//     host's topic has not applied is answered in the BEEF of the token and
//     its parent with minimal paths, held to section 8 before it is
//     answered, after its predecessor. The parent is the token at seq - 1:
//     read from this host's storage, or taken from the peer's answer and
//     answered first, or, when the peer's index no longer lists it (an
//     index is rebuilt from the unspent rows at startup), asked for by its
//     outpoint (token), back to a token this host holds. A first token's
//     parent is the site's chain tree, which no host keeps: it comes from
//     the chain source (BWEB_ASSET_URL or BWEB_CHAIN);
//  2. terms: the peer's open terms of the site (terms);
//  3. advertisements: the peer's unspent, unexpired advertisements (ads);
//  4. outcomes: the peer's outcomes (outcomes).
//
// A mined record of phases 2 and 3 is answered alone with its own minimal
// proof, an outcome as the peer answered it (the carrier and its funding
// tree); each is held to section 8 first.
//
// A token whose parent cannot be had is counted as a gap and not answered;
// the tokens above it still are, each in its BEEF with the parent the peer
// gave, since a host admits a token on its own bytes (it is how the
// publisher's own fill hands a host the latest token alone). A token
// answered earlier in the walk that the host did not admit stops what is
// built on it until the next walk.
//
// What no question leads to is not replayed: a token below what the peer
// answers, a first token when no chain source serves its chain tree with a
// proof, terms that closed, an advertisement that was spent or expired, and
// what an answer leaves out past its 1,000 outputs.

// KindsReplayed are the kinds a walk answers objects as.
var KindsReplayed = []string{replay.KindToken, string(siterec.KindTerms), string(siterec.KindAds), string(siterec.KindOutcome)}

// Bounds of a walk back from the peer's tokens to one this host holds: the
// predecessors asked for one by one are kept in the cursor until the walk
// ends, at most this many and this many bytes of BEEF.
const (
	MaxReplayBack      = 4096
	MaxReplayBackBytes = 16 << 20
)

// MaxReplayTrees bounds the chain trees one call reads from the chain
// source. A site has one; the rest is room for a peer that lists more first
// tokens than the site has.
const MaxReplayTrees = 4

var _ bmodule.Replayer = (*Service)(nil)

// replayCursor is a walk's position: the walk's own, and the predecessors
// the peer answered one by one (token), so a walk back that spans calls
// asks for none twice.
type replayCursor struct {
	walk  *replay.Cursor
	back  map[chainhash.Hash]*replay.Output
	bytes int
	// none are the predecessors the peer was asked for and did not answer:
	// a later call does not spend a question on one again.
	none map[transaction.Outpoint]bool
}

// Replay implements bcommon module.Replayer for tm_bweb_ topics.
func (s *Service) Replay(ctx context.Context, r *bmodule.ReplayRequest) (*bmodule.ReplayAnswer, error) {
	if r == nil {
		return nil, bmodule.ErrNoReplay
	}
	site, ok := s.topics[r.Topic]
	if !ok {
		return nil, bmodule.ErrNoReplay
	}
	s.mu.Lock()
	storage := s.storage
	s.mu.Unlock()
	if storage == nil {
		return nil, errors.New("ls_bweb: the index is not restored yet")
	}
	cur, _ := r.Cursor.(*replayCursor)
	if cur == nil {
		cur = &replayCursor{back: map[chainhash.Hash]*replay.Output{}, none: map[transaction.Outpoint]bool{}}
	}
	req := *r
	req.Cursor = cur.walk
	w := replay.New(&req)
	w.MaxBEEF = s.maxBEEF
	id := hex.EncodeToString(site[:])
	one := func(context.Context, *replay.Walk) ([]string, error) { return []string{id}, nil }
	a, err := w.Run(ctx,
		replay.Phase{Name: "tokens", Items: one, Do: func(ctx context.Context, w *replay.Walk, _ string, _ *string) (bool, error) {
			return s.replayTokens(ctx, w, cur, storage, site)
		}},
		s.replayRecords("terms", KindTerms, siterec.KindTerms, site, one),
		s.replayRecords("advertisements", KindAds, siterec.KindAds, site, one),
		s.replayRecords("outcomes", KindOutcomes, siterec.KindOutcome, site, one))
	if err != nil {
		return nil, err
	}
	if c, ok := a.Cursor.(*replay.Cursor); ok && c != nil {
		cur.walk = c
		a.Cursor = cur
	}
	return a, nil
}

// check holds an assembled submission to the admission rules of the site's
// topic, as its manager will, so a peer's bad answer is not submitted. A
// service with no headers leaves it to the host's admission.
func (s *Service) check(ctx context.Context, site [32]byte, beef []byte, want siterec.Kind) error {
	if s.headers == nil {
		return nil
	}
	a, err := siterec.Admit(ctx, beef, nil, siterec.Host{Site: site, Headers: s.headers, MaxBEEF: s.maxBEEF})
	if err != nil {
		return fmt.Errorf("%s: %w", siterec.Reason(err), err)
	}
	if a.Kind != want {
		return fmt.Errorf("it would be admitted as %s", a.Kind)
	}
	return nil
}

// holds reports whether the index holds a row at op.
func (s *Service) holds(op transaction.Outpoint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[op] != nil
}

// ---- phase 1: tokens

// peerToken is a token the peer answered.
type peerToken struct {
	out *replay.Output
	rec *siterec.Site
}

// tokenWalk is one call's work on a site's chain.
type tokenWalk struct {
	s       *Service
	w       *replay.Walk
	cur     *replayCursor
	storage bmodule.RestoreStorage
	site    [32]byte
	id      string
	name    string
	byTxid  map[chainhash.Hash]*peerToken
	// gapped are tokens counted as a gap in this call, blocked those that
	// nothing may be built on in this walk.
	gapped, blocked map[chainhash.Hash]bool
	// progress is whether the call answered an object or learned of a
	// predecessor (the token, or that the peer answers none): a call the
	// bound stopped with neither cannot go on.
	progress bool
	// trees are the chain trees this call read, nil for one that could not
	// be: the chain source is asked once a tree and for MaxReplayTrees a
	// call, whatever a peer lists.
	trees map[chainhash.Hash]*transaction.Transaction
}

// read reads a peer's output as a token of the walk's site; nil when it is
// none.
func (c *tokenWalk) read(o *replay.Output) *peerToken {
	t, at, err := siterec.ReadSite(o.Tx)
	if err != nil || uint32(at) != o.Vout || t.Site != c.site { //nolint:gosec // bounded by the transaction's outputs
		return nil
	}
	return &peerToken{out: o, rec: t}
}

// replayTokens repairs the site's chain from the peer's tokens. done is
// false when the call's bound stopped it; the next call asks again and
// finds what the host admitted meanwhile.
func (s *Service) replayTokens(ctx context.Context, w *replay.Walk, cur *replayCursor, storage bmodule.RestoreStorage, site [32]byte) (bool, error) {
	c := &tokenWalk{s: s, w: w, cur: cur, storage: storage, site: site, id: hex.EncodeToString(site[:]),
		byTxid: map[chainhash.Hash]*peerToken{}, gapped: map[chainhash.Hash]bool{}, blocked: map[chainhash.Hash]bool{},
		trees: map[chainhash.Hash]*transaction.Transaction{}}
	c.name = "site " + c.id[:12]
	outs, err := w.Ask(ctx, siterec.LookupService, map[string]string{"kind": KindTokens, "site": c.id})
	if err != nil {
		return false, err
	}
	for _, o := range cur.back {
		if t := c.read(o); t != nil {
			c.byTxid[o.Txid] = t
		}
	}
	var listed []*peerToken
	for _, o := range outs {
		if t := c.read(o); t != nil && c.byTxid[o.Txid] == nil {
			c.byTxid[o.Txid] = t
			listed = append(listed, t)
		}
	}
	if len(outs) >= MaxAnswer {
		w.Note(fmt.Sprintf("%s: the peer answered %d tokens, the most one answer lists; any above them are not replayed", c.name, len(outs)))
	}
	sort.Slice(listed, func(i, j int) bool {
		if listed[i].rec.Seq != listed[j].rec.Seq {
			return listed[i].rec.Seq < listed[j].rec.Seq
		}
		return listed[i].out.Txid.String() < listed[j].out.Txid.String()
	})
	for _, t := range listed {
		if _, err := c.token(ctx, t, 0); err != nil {
			if errors.Is(err, replay.ErrBudget) && !c.progress {
				// One question a call is the tokens question alone: the
				// walk back can never ask for a predecessor.
				w.Gap(fmt.Sprintf("%s: the call's bound leaves no question to ask for a predecessor of token %s (seq %d)", c.name, t.out.Txid, t.rec.Seq))
				return true, nil
			}
			return false, err
		}
	}
	return true, nil
}

// gap counts a token the walk cannot answer, once a call.
func (c *tokenWalk) gap(txid chainhash.Hash, note string) {
	if !c.gapped[txid] {
		c.gapped[txid] = true
		c.w.Gap(note)
	}
}

// applied reports whether the host's topic applied txid.
func (c *tokenWalk) applied(ctx context.Context, txid chainhash.Hash) (bool, error) {
	r := c.w.Request()
	if r.Applied == nil {
		return false, nil
	}
	ok, err := r.Applied(ctx, txid)
	if err != nil {
		return false, fmt.Errorf("ls_bweb: is %s applied: %w", txid, err)
	}
	return ok, nil
}

// token answers one of the peer's tokens if the walk wants it, its
// predecessor first when the host does not hold it. ok is false when
// nothing may be built on the token in this walk: it, or a token below it,
// was answered earlier and the host did not admit it.
func (c *tokenWalk) token(ctx context.Context, t *peerToken, depth int) (ok bool, err error) {
	txid := t.out.Txid
	switch {
	case c.blocked[txid]:
		return false, nil
	case c.gapped[txid], c.w.SentNow(txid):
		return true, nil
	case c.w.Sent(txid):
		// Answered earlier in this walk: admitted since, or the host did
		// not admit it and nothing built on it is answered in this walk.
		held, err := c.applied(ctx, txid)
		if err != nil || held {
			return held, err
		}
		c.blocked[txid] = true
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) was offered and is not held; what is built on it waits for the next walk", c.name, txid, t.rec.Seq))
		return false, nil
	}
	if c.s.holds(transaction.Outpoint{Txid: txid, Index: t.out.Vout}) {
		return true, nil
	}
	want, err := c.w.Wanted(ctx, txid)
	if err != nil || !want {
		return err == nil, err
	}
	parent, after, state, err := c.parent(ctx, t, depth)
	if err != nil {
		return false, err
	}
	switch state {
	case parentBlocked:
		c.blocked[txid] = true
		return false, nil
	case parentMissing:
		return true, nil
	}
	beef, err := replay.TokenBEEF(t.out.Tx, parent)
	if err != nil {
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d): its BEEF: %v", c.name, txid, t.rec.Seq, err))
		return true, nil
	}
	if err := c.s.check(ctx, c.site, beef, siterec.KindSite); err != nil {
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) as assembled breaks the rules here: %v", c.name, txid, t.rec.Seq, err))
		return true, nil
	}
	if err := c.w.Emit(bmodule.ReplayObject{Txid: txid, BEEF: beef, Kind: replay.KindToken, After: after}); err != nil {
		return false, err
	}
	c.progress = true
	return true, nil
}

// What parent found.
const (
	parentFound   = iota // the parent's transaction, with its proof
	parentMissing        // none can be had: the token is a gap, counted
	parentBlocked        // offered earlier in the walk and not held
)

// parent finds the transaction a token's BEEF carries beside it, answering
// the predecessor first when the host does not hold it (after then names
// it).
func (c *tokenWalk) parent(ctx context.Context, t *peerToken, depth int) (parent *transaction.Transaction, after []chainhash.Hash, state int, err error) {
	txid := t.out.Txid
	if t.rec.Seq == 0 {
		tree, err := c.tree(ctx, chainhash.Hash(t.rec.OriginTxid))
		if err != nil {
			c.gap(txid, fmt.Sprintf("%s: the first token %s: its parent, the chain tree %s: %v", c.name, txid, chainhash.Hash(t.rec.OriginTxid), err))
			return nil, nil, parentMissing, nil
		}
		return tree, nil, parentFound, nil
	}
	prev := chainhash.Hash(t.rec.Prev)
	var spends []transaction.Outpoint
	for _, in := range t.out.Tx.Inputs {
		if in.SourceTXID != nil && *in.SourceTXID == prev {
			spends = append(spends, transaction.Outpoint{Txid: prev, Index: in.SourceTxOutIndex})
		}
	}
	for _, op := range spends {
		local, err := c.s.storedToken(ctx, c.storage, c.site, op)
		if err != nil {
			return nil, nil, 0, err
		}
		if local != nil {
			if lt, _, err := siterec.ReadSite(local); err != nil || !siterec.SameChain(lt, t.rec) {
				c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) spends %s, which this host holds and is not its chain's token at seq %d", c.name, txid, t.rec.Seq, prev, t.rec.Seq-1))
				return nil, nil, parentMissing, nil
			}
			return local, nil, parentFound, nil
		}
	}
	pp := c.byTxid[prev]
	if pp == nil {
		if pp, err = c.ask(ctx, t, spends); err != nil {
			return nil, nil, 0, err
		}
	}
	if pp == nil {
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) spends %s, which the peer does not answer", c.name, txid, t.rec.Seq, prev))
		return nil, nil, parentMissing, nil
	}
	if pp.rec.Seq+1 != t.rec.Seq || !siterec.SameChain(pp.rec, t.rec) {
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) spends %s, which is not its chain's token at seq %d", c.name, txid, t.rec.Seq, prev, t.rec.Seq-1))
		return nil, nil, parentMissing, nil
	}
	if depth >= MaxReplayBack {
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) is %d tokens above what the host holds; the next walk goes on", c.name, txid, t.rec.Seq, depth))
		return nil, nil, parentMissing, nil
	}
	ok, err := c.token(ctx, pp, depth+1)
	if err != nil {
		return nil, nil, 0, err
	}
	if !ok {
		c.gap(txid, fmt.Sprintf("%s: token %s (seq %d) is built on %s, which was offered and is not held; it waits for the next walk", c.name, txid, t.rec.Seq, prev))
		return nil, nil, parentBlocked, nil
	}
	if c.w.SentNow(prev) {
		after = []chainhash.Hash{prev}
	}
	return pp.out.Tx, after, parentFound, nil
}

// ask asks the peer for a token's predecessor by its outpoint (token): one
// the peer's tokens answer does not list. What it answers is kept in the
// cursor, within its bounds.
func (c *tokenWalk) ask(ctx context.Context, t *peerToken, spends []transaction.Outpoint) (*peerToken, error) {
	for _, op := range spends {
		if c.cur.none[op] {
			continue
		}
		outs, err := c.w.Ask(ctx, siterec.LookupService, map[string]string{"kind": KindToken, "site": c.id, "token": op.String()})
		if err != nil {
			return nil, err
		}
		for _, o := range outs {
			pt := c.read(o)
			if pt == nil || o.Txid != op.Txid || pt.rec.Seq+1 != t.rec.Seq {
				continue
			}
			if len(c.cur.back) >= MaxReplayBack || c.cur.bytes+len(o.BEEF) > MaxReplayBackBytes {
				c.w.Note(fmt.Sprintf("%s: the walk back from the peer's tokens reached its bound at seq %d", c.name, pt.rec.Seq))
				return nil, nil
			}
			c.cur.back[o.Txid] = o
			c.cur.bytes += len(o.BEEF)
			c.byTxid[o.Txid] = pt
			c.progress = true
			return pt, nil
		}
		if len(c.cur.none) < MaxReplayBack {
			c.cur.none[op] = true
			c.progress = true
		}
	}
	return nil, nil
}

// tree reads a site's chain tree from the chain source, with its proof,
// held to the txid asked for.
func (c *tokenWalk) tree(ctx context.Context, txid chainhash.Hash) (*transaction.Transaction, error) {
	src := c.s.Trees
	if src == nil {
		return nil, errors.New("no chain source is configured, and no host keeps a chain tree")
	}
	if tx, read := c.trees[txid]; read {
		if tx == nil {
			return nil, errors.New("the chain source did not give it earlier in this call")
		}
		return tx, nil
	}
	if len(c.trees) >= MaxReplayTrees {
		return nil, fmt.Errorf("the call read %d chain trees, the most one call reads", MaxReplayTrees)
	}
	c.trees[txid] = nil
	tx, err := c.readTree(ctx, src, txid)
	if err != nil {
		return nil, err
	}
	c.trees[txid] = tx
	return tx, nil
}

func (c *tokenWalk) readTree(ctx context.Context, src replay.TreeSource, txid chainhash.Hash) (*transaction.Transaction, error) {
	raw, err := src.TxRaw(ctx, txid.String())
	if err != nil {
		return nil, err
	}
	tx, err := guard.ParseTransaction(raw, guard.DefaultBound)
	if err != nil {
		return nil, err
	}
	if *tx.TxID() != txid {
		return nil, fmt.Errorf("the chain source answered transaction %s", tx.TxID())
	}
	mp, _, err := src.Proof(ctx, txid.String())
	if err != nil {
		return nil, fmt.Errorf("its proof: %w", err)
	}
	if mp == nil {
		return nil, errors.New("the chain source gives no proof")
	}
	tx.MerklePath = mp
	return tx, nil
}

// ---- phases 2 to 4: terms, advertisements, outcomes

// replayRecords is the phase of one question whose every transaction the
// host's topic has not applied is answered: a mined one alone with its own
// minimal proof, a carrier as the peer answered it, each held to the
// admission rules first.
func (s *Service) replayRecords(name, question string, kind siterec.Kind, site [32]byte, items func(context.Context, *replay.Walk) ([]string, error)) replay.Phase {
	return replay.Phase{Name: name, Items: items,
		Do: func(ctx context.Context, w *replay.Walk, id string, _ *string) (bool, error) {
			outs, err := w.Ask(ctx, siterec.LookupService, map[string]string{"kind": question, "site": id})
			if err != nil {
				return false, err
			}
			seen := map[chainhash.Hash]bool{}
			for _, o := range outs {
				if seen[o.Txid] {
					continue
				}
				seen[o.Txid] = true
				if s.holds(transaction.Outpoint{Txid: o.Txid, Index: o.Vout}) {
					continue
				}
				want, err := w.Wanted(ctx, o.Txid)
				if err != nil {
					return false, err
				}
				if !want {
					continue
				}
				beef := o.BEEF
				if o.Tx.MerklePath != nil {
					if beef, err = aloneBEEF(o.Tx); err != nil {
						w.Gap(fmt.Sprintf("site %s: %s %s: its BEEF: %v", id[:12], kind, o.Txid, err))
						continue
					}
				}
				if err := s.check(ctx, site, beef, kind); err != nil {
					w.Gap(fmt.Sprintf("site %s: %s %s as the peer answered it breaks the rules here: %v", id[:12], kind, o.Txid, err))
					continue
				}
				if err := w.Emit(bmodule.ReplayObject{Txid: o.Txid, BEEF: beef, Kind: string(kind)}); err != nil {
					return false, err
				}
			}
			return true, nil
		}}
}

// aloneBEEF is a mined transaction's BEEF as a host admits terms and
// advertisements: the transaction alone with its own minimal proof. tx is
// not changed.
func aloneBEEF(tx *transaction.Transaction) ([]byte, error) {
	txid := *tx.TxID()
	c := tx.ShallowClone()
	c.MerklePath = tx.MerklePath
	if !chaintoken.MinimalPath(tx.MerklePath, txid) {
		mp, err := chaintoken.Minimal(tx.MerklePath, txid)
		if err != nil {
			return nil, err
		}
		c.MerklePath = mp
	}
	return c.BEEF()
}
