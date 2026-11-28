package host

import (
	"context"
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
	// Outcome is the outcome record published for it, and the engines
	// that took it.
	Outcome      string   `json:"outcome,omitempty"`
	OutcomeTaken []string `json:"outcomeTaken,omitempty"`
}

// maxAudits bounds the audits a race keeps, the oldest dropped first.
const maxAudits = 512

// ErrTermOver is an audit of a race whose term has run out.
var ErrTermOver = errors.New("the race's term is over: its servers are no longer audited")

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
		return fmt.Errorf("no race %s in %s", id, racesPath(r.data))
	}
	if rc.State != RaceSettled || rc.Settlement == nil || rc.Settlement.Tx.BumpHex == "" {
		return fmt.Errorf("race %s is not settled: only the servers a race paid are audited", id)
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
	}
	dialed := map[string]string{}
	for _, py := range rc.Settlement.Payees {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a := Audit{Host: py.Host, At: r.Now().Unix()}
		cur := found[py.Host]
		switch {
		case cur == nil:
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
				return fmt.Errorf("auditing %s at %s: %w", short(py.Host), cur.url, err)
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
			txid, taken, err := r.outcome(ctx, id, rc, a.Ad, a.Samples, a.Passed, a.Pass, a.At, token, func(txid string) { at.Outcome = txid })
			at.OutcomeTaken = taken
			if serr := r.saveRaces(); serr != nil {
				return fmt.Errorf("state: %w", serr)
			}
			if err != nil {
				// A tree used up here is replaced at the next run.
				r.Logf("race %s: the outcome of the audit of %s was not published: %v", id, short(py.Host), err)
				continue
			}
			r.Logf("race %s: outcome %s published at %d engine(s)", id, txid, len(taken))
		}
	}
	return nil
}
