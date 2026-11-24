package siterec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/pushdrop"
)

// The transaction refusals (docs/spec.md section 8), beside the record
// refusals. A transaction is refused for the first rule it breaks.
var (
	ErrShape      = errors.New("siterec: transaction has the wrong shape")
	ErrBEEF       = chaintoken.ErrBEEF
	ErrMineable   = errors.New("siterec: carrier is mineable")
	ErrUnlock     = errors.New("siterec: unlocking script is not one canonical signature push")
	ErrLock       = errors.New("siterec: output script is not the canonical one for its key")
	ErrFieldSig   = errors.New("siterec: field signature is not strict or does not verify")
	ErrFunding    = errors.New("siterec: carrier does not spend a funding output of its key, or does not carry its value")
	ErrUnmined    = errors.New("siterec: proof does not verify against the host's headers")
	ErrTokenInput = errors.New("siterec: token does not spend its predecessor, or its site chain tree at seq 0")
	ErrSiteID     = errors.New("siterec: site is not the site id of the outpoint the first token spends")
	ErrSite       = errors.New("siterec: record is not for this topic's site")
	ErrHosting    = errors.New("siterec: terms do not name a hosting output of their owner in their own transaction")
	ErrTooMany    = errors.New("siterec: too many advertisements in one transaction")
	ErrNotBweb    = errors.New("siterec: transaction is not for this topic")
	ErrHostConfig = errors.New("siterec: host configuration or previous coins out of range")
)

// Bounds on what a host admits.
const (
	MaxTokenBEEF   = 196608 // a site token and its parent
	MaxMinedBEEF   = 65536  // a mined terms or advertisement transaction alone
	MaxCarrierBEEF = 81920  // an outcome carrier and its funding tree
	MaxAdsPerTx    = 64
	DefaultMaxBEEF = 262144
)

// Kind is what an admitted transaction is to the topic.
type Kind string

// The kinds.
const (
	KindSite    Kind = "site"
	KindTerms   Kind = "terms"
	KindAds     Kind = "advertisements"
	KindOutcome Kind = "outcome"
)

// Kinds lists them, for a host's metrics.
var Kinds = []Kind{KindSite, KindTerms, KindAds, KindOutcome}

// Host is what admission needs beyond the submission: the topic's site, a
// chain tracker over the host's headers and its BEEF bound (zero is the
// floor, DefaultMaxBEEF). Nothing the topic holds is here: no rule reads
// another record, so a refusal never depends on what arrived first.
type Host struct {
	Site    [32]byte
	Headers chaintracker.ChainTracker
	MaxBEEF int
}

// Admission is what a host admits from one transaction.
type Admission struct {
	Kind    Kind
	Txid    [32]byte
	Outputs []int
	Retain  []int
	// Site, Spends (the outpoint the token spends) and, past seq 0, the
	// predecessor's output index in Spends' transaction, for a site token.
	Site   *Site
	Spends transaction.Outpoint
	// Terms and its output index, for terms; the hosting output is
	// Terms.Vout.
	Terms     *Terms
	TermsVout int
	// Ads by output index, for advertisements.
	Ads map[int]*Advertisement
	// Outcome and the funding outpoint, for an outcome.
	Outcome *Outcome
	Funding transaction.Outpoint
}

// Admit applies the rules to one submission: the BEEF as it arrived, and
// held, the indices of its inputs that spend an output the topic holds.
// held decides only what is retained (every one of them), never a verdict.
// SPV of the BEEF is the engine's and is assumed to have run.
func Admit(ctx context.Context, beef []byte, held []int, h Host) (*Admission, error) {
	bound := h.MaxBEEF
	if bound == 0 {
		bound = DefaultMaxBEEF
	}
	if bound < DefaultMaxBEEF {
		return nil, fmt.Errorf("%w: a BEEF bound of %d is below %d", ErrHostConfig, bound, DefaultMaxBEEF)
	}
	w, err := chaintoken.ReadWire(beef, bound)
	if err != nil {
		return nil, err
	}
	for _, e := range w.Entries {
		if e.Tx == nil {
			continue
		}
		for _, o := range e.Tx.Outputs {
			if o != nil && o.Satoshis > MaxSafe {
				return nil, fmt.Errorf("%w: an output of %d satoshis", ErrBEEF, o.Satoshis)
			}
		}
	}
	tx := w.SubjectTx()
	retain, err := retained(tx, held)
	if err != nil {
		return nil, err
	}
	a, err := decide(ctx, w, tx, len(beef), h)
	if err != nil {
		return nil, err
	}
	a.Retain = retain
	return a, nil
}

func retained(tx *transaction.Transaction, held []int) ([]int, error) {
	seen := map[int]bool{}
	out := []int{}
	for _, i := range held {
		if i < 0 || i >= len(tx.Inputs) {
			return nil, fmt.Errorf("%w: previous coin names input %d of %d", ErrHostConfig, i, len(tx.Inputs))
		}
		if !seen[i] {
			seen[i] = true
			out = append(out, i)
		}
	}
	sort.Ints(out)
	return out, nil
}

// decide classifies every output and applies the rules of the one kind
// they claim. A transaction claims one kind: a site token, terms, an
// outcome, or advertisements (one or more).
func decide(ctx context.Context, w *chaintoken.Wire, tx *transaction.Transaction, size int, h Host) (*Admission, error) {
	a := &Admission{Txid: [32]byte(*tx.TxID())}
	counts := map[Claim][]int{}
	for i, o := range tx.Outputs {
		if o == nil || o.LockingScript == nil {
			continue
		}
		if c := Classify(*o.LockingScript); c != ClaimNone && c != ClaimFunding {
			counts[c] = append(counts[c], i)
		}
	}
	kinds := 0
	for _, c := range []Claim{ClaimSite, ClaimTerms, ClaimAd, ClaimOutcome} {
		if len(counts[c]) > 0 {
			kinds++
		}
	}
	if kinds > 1 {
		return nil, fmt.Errorf("%w: outputs claim more than one kind", ErrShape)
	}
	switch {
	case len(counts[ClaimSite]) > 0:
		if len(counts[ClaimSite]) > 1 {
			return nil, fmt.Errorf("%w: %d site tokens", ErrShape, len(counts[ClaimSite]))
		}
		at := counts[ClaimSite][0]
		if err := a.checkSite(ctx, w, tx, at, size, h); err != nil {
			return nil, err
		}
		a.Kind, a.Outputs = KindSite, []int{at}
		return a, nil
	case len(counts[ClaimTerms]) > 0:
		if len(counts[ClaimTerms]) > 1 {
			return nil, fmt.Errorf("%w: %d terms records", ErrShape, len(counts[ClaimTerms]))
		}
		return a, a.checkTerms(ctx, w, tx, counts[ClaimTerms][0], size, h)
	case len(counts[ClaimAd]) > 0:
		return a, a.checkAds(ctx, w, tx, counts[ClaimAd], size, h)
	case len(counts[ClaimOutcome]) > 0:
		return a, a.checkOutcome(w, tx, size, h)
	}
	return nil, ErrNotBweb
}

// checkSite is a site token's rules: shape, BEEF, record, site, lock,
// signature, mined, and the input it spends.
func (a *Admission) checkSite(ctx context.Context, w *chaintoken.Wire, tx *transaction.Transaction, at, size int, h Host) error {
	out := tx.Outputs[at]
	to, ok := chaintoken.ReadOutput(out, uint32(at), 2) //nolint:gosec // bounded by the transaction's outputs
	if !ok {
		return fmt.Errorf("%w: a site token is two fields, a signature and 1 satoshi", ErrShape)
	}
	parent, err := w.Token(tx)
	if err != nil {
		return err
	}
	if size > MaxTokenBEEF {
		return fmt.Errorf("%w: a token's BEEF of %d bytes", ErrBEEF, size)
	}
	s, err := DecodeSite(to.Fields[1])
	if err != nil {
		return err
	}
	if s.Site != h.Site {
		return ErrSite
	}
	key := mustLockingKey(SiteDerivation, s.Owner)
	if !to.LockedTo(*out.LockingScript, key) {
		return ErrLock
	}
	if !to.SignedBy(key) {
		return ErrFieldSig
	}
	if !chaintoken.Mined(ctx, tx, h.Headers) || !chaintoken.Mined(ctx, parent.Tx, h.Headers) {
		return ErrUnmined
	}
	ptxid := [32]byte(parent.Txid)
	spends := chaintoken.Spends(tx, parent)
	a.Site = s
	if s.Seq == 0 {
		if len(spends) != 1 {
			return fmt.Errorf("%w: seq 0 has %d inputs spending its parent, want one", ErrTokenInput, len(spends))
		}
		sp := spends[0]
		if !bytes.Equal(*sp.Output.LockingScript, FundingScript(mustLockingKey(SiteChainDerivation, s.Owner))) {
			return fmt.Errorf("%w: seq 0 does not spend a site chain output of the owner", ErrTokenInput)
		}
		if s.OriginTxid != ptxid || s.OriginVout != sp.Vout {
			return ErrSiteID
		}
		a.Spends = transaction.Outpoint{Txid: parent.Txid, Index: sp.Vout}
		return nil
	}
	var pred *Site
	var predVout uint32
	tokens := 0
	for _, sp := range spends {
		if Classify(*sp.Output.LockingScript) != ClaimSite {
			continue
		}
		tokens++
		if p, err := readSiteOutput(sp.Output, sp.Vout); err == nil {
			pred, predVout = p, sp.Vout
		}
	}
	if ptxid != s.Prev || tokens != 1 || pred == nil || !SameChain(pred, s) {
		return fmt.Errorf("%w: the parent's token at seq - 1 is not spent exactly once", ErrTokenInput)
	}
	a.Spends = transaction.Outpoint{Txid: parent.Txid, Index: predVout}
	return nil
}

// readSiteOutput is the well-formed reading of one site token output.
func readSiteOutput(o *transaction.TransactionOutput, vout uint32) (*Site, error) {
	to, ok := chaintoken.ReadOutput(o, vout, 2)
	if !ok {
		return nil, ErrShape
	}
	s, err := DecodeSite(to.Fields[1])
	if err != nil {
		return nil, err
	}
	key := mustLockingKey(SiteDerivation, s.Owner)
	if !to.LockedTo(*o.LockingScript, key) || !to.SignedBy(key) {
		return nil, ErrLock
	}
	return s, nil
}

// ReadSite reads the one site token a stored transaction holds, well
// formed, without its parent: how an index reads a token it admitted.
func ReadSite(tx *transaction.Transaction) (*Site, int, error) {
	at := -1
	for i, o := range tx.Outputs {
		if o != nil && o.LockingScript != nil && Classify(*o.LockingScript) == ClaimSite {
			if at >= 0 {
				return nil, 0, fmt.Errorf("%w: two site tokens", ErrShape)
			}
			at = i
		}
	}
	if at < 0 {
		return nil, 0, ErrNotBweb
	}
	s, err := readSiteOutput(tx.Outputs[at], uint32(at)) //nolint:gosec // bounded by the transaction's outputs
	return s, at, err
}

// readTagged reads a tagged record output: two fields (tag, record), a
// signature, 1 satoshi, locked to and signed by derive(key, d).
func readTagged(o *transaction.TransactionOutput, vout uint32, d pushdrop.Derivation, owner func(rec []byte) ([]byte, error)) ([]byte, error) {
	to, ok := chaintoken.ReadOutput(o, vout, 2)
	if !ok {
		return nil, fmt.Errorf("%w: a record output is two fields, a signature and 1 satoshi", ErrShape)
	}
	id, err := owner(to.Fields[1])
	if err != nil {
		return nil, err
	}
	key := mustLockingKey(d, id)
	if !to.LockedTo(*o.LockingScript, key) {
		return nil, ErrLock
	}
	if !to.SignedBy(key) {
		return nil, ErrFieldSig
	}
	return to.Fields[1], nil
}

// mined is the rules every mined record transaction shares: alone with its
// own minimal path, within the bound, proven against the headers.
func mined(ctx context.Context, w *chaintoken.Wire, tx *transaction.Transaction, size int, h Host) error {
	if err := w.Alone(tx); err != nil {
		return err
	}
	if size > MaxMinedBEEF {
		return fmt.Errorf("%w: a mined record's BEEF of %d bytes", ErrBEEF, size)
	}
	if !chaintoken.Mined(ctx, tx, h.Headers) {
		return ErrUnmined
	}
	return nil
}

// checkTerms is a terms transaction's rules: the record, its site, its
// lock and signature under its owner, the hosting output it names in the
// same transaction, mined. Both outputs are admitted.
func (a *Admission) checkTerms(ctx context.Context, w *chaintoken.Wire, tx *transaction.Transaction, at, size int, h Host) error {
	var t *Terms
	if _, err := readTagged(tx.Outputs[at], uint32(at), TermsDerivation, func(rec []byte) ([]byte, error) { //nolint:gosec // bounded
		var err error
		if t, err = DecodeTerms(rec); err != nil {
			return nil, err
		}
		if t.Site != h.Site {
			return nil, ErrSite
		}
		return t.Owner, nil
	}); err != nil {
		return err
	}
	if uint64(t.Vout) >= uint64(len(tx.Outputs)) || int(t.Vout) == at {
		return fmt.Errorf("%w: the hosting output is not in this transaction", ErrHosting)
	}
	ho := tx.Outputs[t.Vout]
	if ho == nil || ho.LockingScript == nil || !bytes.Equal(*ho.LockingScript, HostingScript(mustLockingKey(HostingDerivation, t.Owner))) {
		return ErrHosting
	}
	if ho.Satoshis != t.Satoshis {
		return fmt.Errorf("%w: it holds %d satoshis, the terms say %d", ErrHosting, ho.Satoshis, t.Satoshis)
	}
	if err := mined(ctx, w, tx, size, h); err != nil {
		return err
	}
	a.Kind, a.Terms, a.TermsVout = KindTerms, t, at
	a.Outputs = []int{int(t.Vout), at}
	sort.Ints(a.Outputs)
	return nil
}

// checkAds is an advertisement transaction's rules: each advertisement
// well formed under its host's key; this topic admits those for its site
// (a host may advertise many sites in one transaction), at least one;
// mined.
func (a *Admission) checkAds(ctx context.Context, w *chaintoken.Wire, tx *transaction.Transaction, at []int, size int, h Host) error {
	if len(at) > MaxAdsPerTx {
		return fmt.Errorf("%w: %d", ErrTooMany, len(at))
	}
	ads := map[int]*Advertisement{}
	var outputs []int
	for _, i := range at {
		var ad *Advertisement
		if _, err := readTagged(tx.Outputs[i], uint32(i), ServeDerivation, func(rec []byte) ([]byte, error) { //nolint:gosec // bounded
			var err error
			if ad, err = DecodeAdvertisement(rec); err != nil {
				return nil, err
			}
			return ad.Host, nil
		}); err != nil {
			return err
		}
		if ad.Site == h.Site {
			ads[i] = ad
			outputs = append(outputs, i)
		}
	}
	if len(outputs) == 0 {
		return ErrSite
	}
	if err := mined(ctx, w, tx, size, h); err != nil {
		return err
	}
	a.Kind, a.Ads, a.Outputs = KindAds, ads, outputs
	return nil
}

// checkOutcome is an outcome carrier's rules, bstore's carrier rules with
// bweb's record: one input and one output; the carrier and its funding
// tree; the record and its site; not mineable; one canonical signature
// push; the one-field PushDrop under derive(auditor, "outcome") and its
// signature; funded by the auditor's outcome tree with the value carried.
func (a *Admission) checkOutcome(w *chaintoken.Wire, tx *transaction.Transaction, size int, h Host) error {
	if len(tx.Inputs) != 1 || len(tx.Outputs) != 1 {
		return fmt.Errorf("%w: %d inputs, %d outputs", ErrShape, len(tx.Inputs), len(tx.Outputs))
	}
	in, out := tx.Inputs[0], tx.Outputs[0]
	tree, err := w.Carrier(tx)
	if err != nil {
		return err
	}
	if size > MaxCarrierBEEF {
		return fmt.Errorf("%w: a carrier's BEEF of %d bytes", ErrBEEF, size)
	}
	rec, _ := pushdrop.FirstPush(*out.LockingScript)
	o, err := DecodeOutcome(rec)
	if err != nil {
		return err
	}
	if o.Site != h.Site {
		return ErrSite
	}
	if tx.LockTime < carrier.LockTime || in.SequenceNumber == transaction.MaxTxInSequenceNum {
		return ErrMineable
	}
	if err := carrier.CheckUnlocking(tx); err != nil {
		return fmt.Errorf("%w: %v", ErrUnlock, err)
	}
	key := mustLockingKey(OutcomeDerivation, o.Auditor)
	fields, _ := pushdrop.Fields(*out.LockingScript)
	if len(fields) != 2 || !bytes.Equal(*out.LockingScript, pushdrop.Script(key, [][]byte{rec}, fields[1])) {
		return ErrLock
	}
	if !chaintoken.VerifyField(key, rec, fields[1]) {
		return ErrFieldSig
	}
	if int(in.SourceTxOutIndex) >= len(tree.Tx.Outputs) {
		return fmt.Errorf("%w: the funding tree has no such output", ErrFunding)
	}
	src := tree.Tx.Outputs[in.SourceTxOutIndex]
	if src == nil || src.LockingScript == nil || !bytes.Equal(*src.LockingScript, FundingScript(key)) {
		return ErrFunding
	}
	if src.Satoshis != out.Satoshis {
		return fmt.Errorf("%w: output %d of input %d", ErrFunding, out.Satoshis, src.Satoshis)
	}
	a.Kind, a.Outcome, a.Outputs = KindOutcome, o, []int{0}
	a.Funding = transaction.Outpoint{Txid: tree.Txid, Index: in.SourceTxOutIndex}
	return nil
}
