package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// A race's settlement pays each server by an output it can find on its own
// (payout.go). The remittance is the message that tells it at once
// (docs/spec.md section 7): once the settlement has mined, the publisher's
// client sends each payee a BRC-29 remittance, unicast to web.SettlePath at
// the address of the advertisement it was paid for. A node takes one only
// when everything in it follows from the race it names, and the scan of the
// spend stays: a payee that missed its remittance still finds its output.

// Remittance is a BRC-29 remittance for one rank of a race's settlement.
// Transaction is the settlement and Terms the race's terms transaction,
// each as Atomic BEEF with its proof, in standard base64.
type Remittance struct {
	Site              string `json:"site"`
	Race              string `json:"race"`
	Rank              int    `json:"rank"`
	Transaction       string `json:"transaction"`
	Terms             string `json:"terms"`
	OutputIndex       uint32 `json:"outputIndex"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}

// MaxRemittance bounds a remittance on the wire: a settlement pays at most
// 64 ranks, and each transaction comes with one proof.
const MaxRemittance = 256 << 10

// maxRemitBEEF bounds each transaction of a remittance.
const maxRemitBEEF = 128 << 10

// remitsPerMinute bounds the remittances a node checks, from everyone: a
// race sends a node one, so a few a minute is more than its races send.
const remitsPerMinute = 120

// remitError is a remittance not taken now: Code 202 when its settlement
// cannot be checked against this node's headers yet, 503 when what checks
// it did not answer. Any other error refuses it.
type remitError struct {
	Code int
	Msg  string
}

func (e *remitError) Error() string { return e.Msg }

// limiter bounds events a minute.
type limiter struct {
	mu    sync.Mutex
	start time.Time
	n     int
}

func (l *limiter) take(now time.Time, per int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.start) >= time.Minute || now.Before(l.start) {
		l.start, l.n = now, 0
	}
	if l.n >= per {
		return false
	}
	l.n++
	return true
}

// Routes answers the host's own routes on the node's server
// (web.Server.Host): the settle route.
func (a *Advertiser) Routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != web.SettlePath {
			http.NotFound(w, r)
			return
		}
		a.settleRoute(w, r)
	})
}

// settleRoute is web.SettlePath: 200 once the payment is in the wallet
// (200 again for the same payment), 202 for a settlement this node cannot
// check yet, 400 for a remittance that does not follow from its race, 429
// past the node's bound, 503 when what checks it did not answer.
func (a *Advertiser) settleRoute(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v map[string]any, retry string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reply(http.StatusMethodNotAllowed, map[string]any{"error": "POST a remittance"}, "")
		return
	}
	if !a.remits.take(a.Now(), remitsPerMinute) {
		a.Metrics.Remit("limited")
		reply(http.StatusTooManyRequests, map[string]any{"error": "too many remittances; try again later"}, "60")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxRemittance+1))
	if err != nil || len(raw) > MaxRemittance {
		a.Metrics.Remit("refused")
		reply(http.StatusRequestEntityTooLarge, map[string]any{"error": fmt.Sprintf("a remittance is at most %d bytes", MaxRemittance)}, "")
		return
	}
	var rm Remittance
	if err := json.Unmarshal(raw, &rm); err != nil {
		a.Metrics.Remit("refused")
		reply(http.StatusBadRequest, map[string]any{"error": "the body is not a remittance"}, "")
		return
	}
	p, err := a.TakeRemittance(r.Context(), &rm)
	var re *remitError
	switch {
	case err == nil:
		a.Metrics.Remit("taken")
		reply(http.StatusOK, map[string]any{"accepted": true, "txid": p.Txid, "outputIndex": p.Vout, "satoshis": p.Satoshis, "rank": p.Rank}, "")
	case errors.As(err, &re) && re.Code == http.StatusAccepted:
		a.Metrics.Remit("held")
		reply(http.StatusAccepted, map[string]any{"accepted": false, "held": true, "description": re.Msg}, "60")
	case errors.As(err, &re):
		a.Metrics.Remit("busy")
		reply(http.StatusServiceUnavailable, map[string]any{"error": re.Msg}, "30")
	default:
		a.Metrics.Remit("refused")
		reply(http.StatusBadRequest, map[string]any{"error": err.Error()}, "")
	}
}

// TakeRemittance checks a remittance and takes its payment into the
// wallet. It is taken only when everything it says follows from the race
// it names: the terms transaction is the race, names the site, is signed by
// the sender, who is the site's owner, and is mined under this node's
// headers; the prefix is base64 of the race's commitment and the suffix
// base64 of the rank, 1 to the race's K; the settlement spends the race's
// hosting output, the named output pays the key BRC-29 derives for this
// node with them, and it is mined under this node's headers. A payment
// taken is noted for the next pass, which records it and finishes the
// race; the same payment sent again is taken again and counted once.
func (a *Advertiser) TakeRemittance(ctx context.Context, rm *Remittance) (*Payout, error) {
	bad := func(format string, args ...any) (*Payout, error) { return nil, fmt.Errorf(format, args...) }
	site, race := strings.ToLower(rm.Site), strings.ToLower(rm.Race)
	if !isHex32(site) || !isHex32(race) {
		return bad("site and race are 64 hex digits each")
	}
	ttx, err := remitTx(rm.Terms)
	if err != nil {
		return bad("terms: %v", err)
	}
	if ttx.TxID().String() != race {
		return bad("the terms transaction is not race %s", race)
	}
	t, at, err := siterec.ReadTerms(ttx)
	if err != nil {
		return bad("the terms transaction holds no terms: %v", err)
	}
	if hex.EncodeToString(t.Site[:]) != site {
		return bad("the terms are another site's")
	}
	owner := hex.EncodeToString(t.Owner)
	if strings.ToLower(rm.SenderIdentityKey) != owner {
		return bad("the sender is not the terms' owner")
	}
	if rm.Rank < 1 || uint64(rm.Rank) > t.K {
		return bad("the rank is not 1 to the race's K = %d", t.K)
	}
	c := siterec.TermsCommitment([32]byte(*ttx.TxID()), at)
	prefix, suffix := storerec.DerivationPrefix(c), storerec.DerivationSuffix(rm.Rank)
	if rm.DerivationPrefix != prefix {
		return bad("the derivation prefix is not base64 of the race's commitment")
	}
	if rm.DerivationSuffix != suffix {
		return bad("the derivation suffix is not base64 of the rank")
	}
	stx, err := remitTx(rm.Transaction)
	if err != nil {
		return bad("transaction: %v", err)
	}
	if !spends(stx, race, t.Vout) {
		return bad("the transaction does not spend the race's hosting output")
	}
	if int(rm.OutputIndex) >= len(stx.Outputs) || stx.Outputs[rm.OutputIndex] == nil || stx.Outputs[rm.OutputIndex].LockingScript == nil {
		return bad("the transaction has no output %d", rm.OutputIndex)
	}
	// The key: what BRC-29 derives for this node from the sender, the
	// prefix and the suffix.
	signer := a.h.Wallet.Signer()
	d := &bwallet.Derivation{SecurityLevel: int(bwallet.PaymentProtocol.SecurityLevel), Protocol: bwallet.PaymentProtocol.Protocol,
		KeyID: bwallet.PaymentKeyID(prefix, suffix), CounterpartyHex: owner, OwnerHex: signer.IdentityHex()}
	want, err := signer.DerivedScript(ctx, d)
	if err != nil {
		return nil, &remitError{http.StatusServiceUnavailable, "deriving this node's key: " + err.Error()}
	}
	out := stx.Outputs[rm.OutputIndex]
	if out.LockingScript.String() != want.String() {
		return bad("output %d does not pay the key BRC-29 derives for this node", rm.OutputIndex)
	}
	// The proofs, against this node's own headers.
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if ok, err := chaintoken.MinedCheck(hctx, ttx, a.h.View.Headers); err != nil {
		return nil, &remitError{http.StatusServiceUnavailable, "this node's headers did not answer: " + err.Error()}
	} else if !ok {
		return bad("the terms transaction does not verify against this node's headers")
	}
	if stx.MerklePath == nil {
		return nil, &remitError{http.StatusAccepted, "the settlement has no proof: send it again once it has mined"}
	}
	if ok, err := chaintoken.MinedCheck(hctx, stx, a.h.View.Headers); err != nil {
		return nil, &remitError{http.StatusServiceUnavailable, "this node's headers did not answer: " + err.Error()}
	} else if !ok {
		// A block this node has no header for yet is not a bad proof.
		if tip, terr := a.h.View.Headers.CurrentHeight(hctx); terr == nil && stx.MerklePath.BlockHeight > tip {
			return nil, &remitError{http.StatusAccepted, "the settlement's block is past this node's headers: send it again shortly"}
		}
		return bad("the settlement does not verify against this node's headers")
	}
	// Terms are the site owner's or nobody's, as the watch takes them.
	so := a.siteOwner(hctx, site)
	if so == nil {
		return nil, &remitError{http.StatusServiceUnavailable, "the engine did not answer the site's owner"}
	}
	if !bytes.Equal(so, t.Owner) {
		return bad("the terms are not the site owner's")
	}
	txid := stx.TxID().String()
	o := bwallet.Output{TxID: txid, Vout: rm.OutputIndex, Satoshis: out.Satoshis, LockingScript: want.String(), Raw: stx.Hex(), Derivation: d,
		Height: stx.MerklePath.BlockHeight, Bump: funding.BumpHex(stx.MerklePath)}
	// The wallet first (it holds an outpoint once), then the note.
	if _, err := a.h.Wallet.Pool.Add(o); err != nil {
		return nil, &remitError{http.StatusServiceUnavailable, "the wallet: " + err.Error()}
	}
	p := &Payout{Site: site, Race: race, Txid: txid, Vout: rm.OutputIndex, Rank: rm.Rank, Satoshis: out.Satoshis, Height: o.Height}
	if err := writeNote(a.data, p); err != nil {
		return nil, &remitError{http.StatusServiceUnavailable, "noting the payment: " + err.Error()}
	}
	a.Logf("bweb: site %s: paid %d satoshis at rank %d by race %s (%s.%d), remitted", site, p.Satoshis, p.Rank, race, txid, p.Vout)
	return p, nil
}

// remitTx reads one transaction of a remittance: standard base64 of an
// Atomic BEEF, read by the bounded parser, its subject with its proof.
func remitTx(b64 string) (*transaction.Transaction, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil {
		return nil, errors.New("not standard base64")
	}
	if len(raw) > maxRemitBEEF {
		return nil, fmt.Errorf("more than %d bytes", maxRemitBEEF)
	}
	_, tx, _, err := guard.ParseBEEF(raw, maxRemitBEEF)
	if err != nil {
		return nil, fmt.Errorf("not BEEF: %w", err)
	}
	if tx == nil {
		return nil, errors.New("the BEEF names no subject transaction")
	}
	return tx, nil
}

func isHex32(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32
}

// spends reports whether tx spends txid's output vout.
func spends(tx *transaction.Transaction, txid string, vout uint32) bool {
	for _, in := range tx.Inputs {
		if in.SourceTXID != nil && in.SourceTXID.String() == txid && in.SourceTxOutIndex == vout {
			return true
		}
	}
	return false
}

// The notes of payments the settle route took, one a payment, until a pass
// records them: the route runs beside the advertiser and never writes its
// state.
func remitsDir(data string) string { return filepath.Join(data, "remits") }

func writeNote(data string, p *Payout) error {
	dir := remitsDir(data)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".note-*")
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, fmt.Sprintf("%s.%d.json", p.Txid, p.Vout)))
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// takeRemitted records the payments the settle route took since the last
// pass: each one's payout, once, and its race finished with. A note is
// removed once the state that records it is written.
func (a *Advertiser) takeRemitted() {
	dir := remitsDir(a.data)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var done []string
	changed := false
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		done = append(done, name)
		var p Payout
		if json.Unmarshal(raw, &p) != nil || p.Txid == "" || p.Race == "" {
			continue
		}
		if !a.paid(p.Txid, p.Vout) {
			a.addPayout(p)
			changed = true
		}
		changed = a.finishRace(p.Race) || changed
	}
	if changed {
		if err := a.st.save(a.data); err != nil {
			a.Logf("bweb: state: %v", err)
			return
		}
	}
	for _, name := range done {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// paid reports a payment the state records.
func (a *Advertiser) paid(txid string, vout uint32) bool {
	return slices.ContainsFunc(a.st.Payouts, func(p Payout) bool { return p.Txid == txid && p.Vout == vout })
}

func (a *Advertiser) addPayout(p Payout) {
	a.st.Payouts = append(a.st.Payouts, p)
	if len(a.st.Payouts) > maxWatched {
		a.st.Payouts = a.st.Payouts[len(a.st.Payouts)-maxWatched:]
	}
}

// finishRace moves a race to the finished ones, watched or not yet, so an
// engine that lists it a while longer does not have it taken up again.
func (a *Advertiser) finishRace(id string) bool {
	if _, ok := a.st.Races[id]; ok {
		delete(a.st.Races, id)
	} else if slices.Contains(a.st.Finished, id) {
		return false
	}
	a.st.Finished = append(a.st.Finished, id)
	if len(a.st.Finished) > 4*maxWatched {
		a.st.Finished = a.st.Finished[len(a.st.Finished)-4*maxWatched:]
	}
	return true
}

// maxRemitTries is how many times a remittance that reaches no answer is
// sent before it is left to the payee's own scan of the spend.
const maxRemitTries = 12

// remit sends each payee of a mined settlement its remittance, unicast to
// the settle route at the address it passed at. A payee that took it, or
// refused it, is not sent it again; one that did not answer, or held it,
// is sent it at the next run, up to maxRemitTries. A payee never reached
// still finds its payment from the spend.
func (r *Racer) remit(ctx context.Context, id string, rc *Race) {
	s := rc.Settlement
	if s == nil || s.Tx.BumpHex == "" {
		return
	}
	var due []*Payee
	for i := range s.Payees {
		if py := &s.Payees[i]; !py.Remitted && py.RemitRefused == "" {
			due = append(due, py)
		}
	}
	if len(due) == 0 {
		return
	}
	base, err := r.remittance(id, rc)
	if err != nil {
		r.Logf("race %s: no remittance can be built: %v", id, err)
		return
	}
	client := challenge.NewClient(r.Private)
	for _, py := range due {
		if ctx.Err() != nil {
			break
		}
		url := py.URL
		if url == "" {
			// A race settled before payees kept their address.
			url = candURL(rc, py.Host)
		}
		if url == "" {
			py.RemitRefused = "no address is recorded for the server"
			continue
		}
		rm := base
		rm.Rank, rm.OutputIndex, rm.DerivationSuffix = py.Rank, py.Vout, storerec.DerivationSuffix(py.Rank)
		code, msg, err := postRemittance(ctx, client, url, &rm)
		switch {
		case err != nil:
			py.RemitTries, py.RemitError = py.RemitTries+1, err.Error()
		case code == http.StatusOK:
			py.Remitted, py.RemitError = true, ""
		case code == http.StatusAccepted || code == http.StatusTooManyRequests || code >= 500:
			py.RemitTries, py.RemitError = py.RemitTries+1, fmt.Sprintf("%d: %s", code, msg)
		default:
			py.RemitRefused = fmt.Sprintf("%d: %s", code, msg)
		}
		if !py.Remitted && py.RemitRefused == "" && py.RemitTries >= maxRemitTries {
			py.RemitRefused = fmt.Sprintf("no answer in %d tries (%s); the server finds its payment from the spend", py.RemitTries, py.RemitError)
		}
		switch {
		case py.Remitted:
			r.Logf("race %s: rank %d, server %s took its remittance", id, py.Rank, short(py.Host))
		case py.RemitRefused != "":
			r.Logf("race %s: rank %d, server %s: remittance not sent again: %s", id, py.Rank, short(py.Host), py.RemitRefused)
		default:
			r.Logf("race %s: rank %d, server %s: remittance to be sent again (%s)", id, py.Rank, short(py.Host), py.RemitError)
		}
	}
	if err := r.saveRaces(); err != nil {
		r.Logf("race %s: state: %v", id, err)
	}
}

// candURL is the URL of a candidate's challenged advertisement, by host.
func candURL(rc *Race, host string) string {
	for _, c := range rc.Cands {
		if c.Host == host {
			return c.URL
		}
	}
	return ""
}

// remittance is what every payee's remittance of a race shares.
func (r *Racer) remittance(id string, rc *Race) (Remittance, error) {
	s, err := funding.Rebuild(rc.Settlement.Tx.RawHex, rc.Settlement.Tx.BumpHex, "")
	if err != nil {
		return Remittance{}, err
	}
	sb, err := s.AtomicBEEF(false)
	if err != nil {
		return Remittance{}, err
	}
	t, err := funding.Rebuild(rc.Terms.RawHex, rc.Terms.BumpHex, "")
	if err != nil {
		return Remittance{}, err
	}
	tb, err := t.AtomicBEEF(false)
	if err != nil {
		return Remittance{}, err
	}
	c, err := rc.commitment()
	if err != nil {
		return Remittance{}, err
	}
	return Remittance{Site: rc.Site, Race: id, Transaction: base64.StdEncoding.EncodeToString(sb), Terms: base64.StdEncoding.EncodeToString(tb),
		DerivationPrefix: storerec.DerivationPrefix(c), SenderIdentityKey: r.h.Identity()}, nil
}

// postRemittance sends one remittance and answers the status and what the
// answer says.
func postRemittance(ctx context.Context, client *http.Client, base string, rm *Remittance) (int, string, error) {
	body, err := json.Marshal(rm)
	if err != nil {
		return 0, "", err
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodPost, strings.TrimRight(base, "/")+web.SettlePath, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	var ans struct {
		Error       string `json:"error"`
		Description string `json:"description"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &ans) == nil {
		msg = ans.Error + ans.Description
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return res.StatusCode, msg, nil
}
