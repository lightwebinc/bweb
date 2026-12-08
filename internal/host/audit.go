package host

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
)

// Audits during the term (docs/spec.md section 7). A race pays a server
// once, when it first passes; the term is how long it is then expected to
// go on serving the site at the address it advertises. A publisher's
// client audits the servers a settled race paid while that term runs: the
// same challenge of ordinary reads, at the address each one advertises
// then, its outcome published as the race's were. A server that no longer
// advertises the site, or fails, is skipped by the site's next race.

// Audit is one challenge of a paid server during its term.
type Audit struct {
	Host string `json:"host"`
	// Ad and URL are the advertisement read at, when the server still
	// advertised the site.
	Ad      string `json:"ad,omitempty"`
	URL     string `json:"url,omitempty"`
	At      int64  `json:"at"`
	Samples int    `json:"samples"`
	Passed  int    `json:"passed"`
	Pass    bool   `json:"pass"`
	Why     string `json:"why,omitempty"`
	// Token is the bucket token its reads were proven against, hex;
	// Outcome the outcome record published for it, and the engines that
	// took it. One not published yet is published at the next run.
	Token        string   `json:"token,omitempty"`
	Outcome      string   `json:"outcome,omitempty"`
	OutcomeTaken []string `json:"outcomeTaken,omitempty"`
}

// maxAudits bounds the audits a race keeps, the oldest dropped first.
const maxAudits = 512

// ErrTermOver is an audit of a race whose term has run out.
var ErrTermOver = errors.New("the race's term is over: its servers are no longer audited")

// ErrNotAudited is an audit of a race that is not held or not settled:
// only the servers a race paid are audited.
var ErrNotAudited = errors.New("only a settled race's paid servers are audited")

// TermEnd is when a settled race's term runs out, Unix seconds: the term
// counted from the settlement, or, for a race settled before the client
// kept that, from the last pass it paid for. Zero for a race not settled.
func (rc *Race) TermEnd() int64 {
	if rc.State != RaceSettled || rc.Settlement == nil {
		return 0
	}
	start := rc.Settled
	if start == 0 {
		for _, c := range rc.Cands {
			if c.Status == CandPassed && c.At > start {
				start = c.At
			}
		}
	}
	return start + int64(rc.Term) //nolint:gosec // a term is at most 366 days
}

// TermRace is the site's newest settled race whose term still runs.
func (r *Racer) TermRace(site string) (string, bool) {
	ids := r.Races()
	now := r.Now().Unix()
	for i := len(ids) - 1; i >= 0; i-- {
		if rc := r.rf.Races[ids[i]]; rc.Site == site && rc.TermEnd() > now {
			return ids[i], true
		}
	}
	return "", false
}

// Audit challenges each server a settled race paid, once, while the race's
// term runs: at the address it advertises now, with the race's own reads
// and first-byte bound. A server that no longer advertises the site fails
// unread; one advertising an address a server paid at a better rank is
// dialed at fails unread, as in the race. Each challenge's outcome is
// published as the race's were. A challenge the publisher's own store
// could not judge records nothing.
func (r *Racer) Audit(ctx context.Context, id string) error {
	rc, ok := r.rf.Races[id]
	if !ok {
		return fmt.Errorf("%w: no race %s in %s", ErrNotAudited, id, racesPath(r.data))
	}
	if rc.State != RaceSettled || rc.Settlement == nil || rc.Settlement.Tx.BumpHex == "" {
		return fmt.Errorf("%w: race %s is %s", ErrNotAudited, id, rc.State)
	}
	if r.Now().Unix() >= rc.TermEnd() {
		return ErrTermOver
	}
	found, err := r.discover(ctx, rc)
	if err != nil {
		return err
	}
	ch, err := r.challenge(ctx, rc)
	if err != nil {
		return err
	}
	var token [32]byte
	if r.Outcomes {
		if token, err = r.bucketToken(ctx, rc); err != nil {
			return err
		}
		if err := r.ensureTree(ctx, id, rc); err != nil {
			return err
		}
		// What a run before this one recorded and did not publish.
		for i := range rc.Audits {
			if at := &rc.Audits[i]; at.Samples > 0 && at.Outcome == "" && at.Ad != "" {
				_ = r.publishAudit(ctx, id, rc, at)
			}
		}
	}
	dialed := map[string]string{}
	for _, py := range rc.Settlement.Payees {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a := Audit{Host: py.Host, At: r.Now().Unix(), Token: hex.EncodeToString(token[:])}
		cur := found[py.Host]
		switch cur {
		case nil:
			a.Why = "no longer advertises the site"
		default:
			a.Ad, a.URL = cur.ad, cur.url
			keys := r.dialKeys(ctx, cur.url)
			for _, k := range keys {
				if h, taken := dialed[k]; taken && h != py.Host {
					a.Why = "advertises the address of server " + short(h) + ", paid at a better rank"
					break
				}
			}
			if a.Why != "" {
				break
			}
			for _, k := range keys {
				dialed[k] = py.Host
			}
			res, err := ch.Run(ctx, cur.url)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// The publisher's own side failed (its store could not serve
				// what it drew): no verdict on this server, and the others
				// are audited all the same. A race stops here instead, since
				// passing over a server there could pay one ranked below it.
				r.Logf("race %s: audit of server %s: no verdict: %v", id, short(py.Host), err)
				continue
			}
			if res.Samples == 0 {
				r.Logf("race %s: audit of server %s: the publisher's store served nothing to sample; no verdict", id, short(py.Host))
				continue
			}
			a.Samples, a.Passed, a.Pass = res.Samples, res.Passed, res.Pass()
			if !a.Pass && len(res.Failures) > 0 {
				a.Why = res.Failures[0]
			}
		}
		rc.Audits = append(rc.Audits, a)
		if len(rc.Audits) > maxAudits {
			rc.Audits = rc.Audits[len(rc.Audits)-maxAudits:]
		}
		at := &rc.Audits[len(rc.Audits)-1]
		if err := r.saveRaces(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		verdict := "passed"
		if !a.Pass {
			verdict = "failed"
		}
		r.Logf("race %s: audit of server %s (rank %d) %s: %d of %d reads passed%s", id, short(py.Host), py.Rank, verdict, a.Passed, a.Samples, why(a.Why))
		if r.Outcomes && a.Samples > 0 {
			if err := r.publishAudit(ctx, id, rc, at); err != nil {
				return err
			}
		}
	}
	return nil
}

// publishAudit publishes an audit's outcome record. Only a state that
// cannot be written is an error: an outcome not published is said, and
// published at the next run.
func (r *Racer) publishAudit(ctx context.Context, id string, rc *Race, at *Audit) error {
	var token [32]byte
	if b, err := hex.DecodeString(at.Token); err == nil && len(b) == 32 {
		token = [32]byte(b)
	}
	txid, taken, err := r.outcome(ctx, id, rc, at.Ad, at.Samples, at.Passed, at.Pass, at.At, token, func(txid string) { at.Outcome = txid })
	at.OutcomeTaken = taken
	if serr := r.saveRaces(); serr != nil {
		return fmt.Errorf("state: %w", serr)
	}
	if err != nil {
		r.Logf("race %s: the outcome of the audit of %s at %d was not published: %v", id, short(at.Host), at.At, err)
		return nil
	}
	r.Logf("race %s: outcome %s published at %d engine(s)", id, txid, len(taken))
	return nil
}

// auditFailed reports a host whose audits of a race tell against it: its
// latest failed, or at least half of them did.
func auditFailed(rc *Race, host string) bool {
	n, failed, latest := 0, 0, true
	for _, a := range rc.Audits {
		if a.Host != host {
			continue
		}
		n++
		latest = a.Pass
		if !a.Pass {
			failed++
		}
	}
	return n > 0 && (!latest || 2*failed >= n)
}
