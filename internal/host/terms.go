package host

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/chaintoken"
	paidrace "github.com/lightwebinc/bcommon/race"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// A node's own hosting terms (docs/spec.md section 7): what it asks to
// serve a site for one term. They are published at web.TermsPath, as a
// provider publishes its terms, and with host.advertise "terms" they are
// applied: a site is advertised only while an open race of the site's
// owner meets them. A race meets them when its terms are deep enough, the
// site is no larger than the largest the node takes, and the race's
// lowest paid rank gets at least the node's price for the site and term.

// gib is the bytes in a GiB.
const gib = 1 << 30

// Price is what a node asks, in satoshis, to serve a site of size bytes for
// term seconds: per_gib_day for each GiB and day, rounded up, and never
// less than minimum. A price past the largest satoshi count is that count.
func Price(t *web.TermsConfig, size, term uint64) uint64 {
	p := new(big.Int).SetUint64(t.PerGiBDay)
	p.Mul(p, new(big.Int).SetUint64(size))
	p.Mul(p, new(big.Int).SetUint64(term))
	den := big.NewInt(gib * 86400)
	p.Add(p, new(big.Int).Sub(den, big.NewInt(1)))
	p.Quo(p, den)
	if !p.IsUint64() {
		return math.MaxUint64
	}
	return max(p.Uint64(), t.Minimum)
}

// lowestPaid is what a race's lowest paid rank gets.
func lowestPaid(t *siterec.Terms) uint64 {
	pays := paidrace.Payouts(t.Satoshis, int(t.K)) //nolint:gosec // K is 1 to 64
	if len(pays) == 0 {
		return 0
	}
	return pays[len(pays)-1]
}

// sizes keeps each site's size, as the node's store lists it, for a while:
// listing a large bucket is not free, and a site's size moves slowly.
type sizes struct {
	mu   sync.Mutex
	seen map[string]sized
}

type sized struct {
	bytes  uint64
	at     time.Time // when bytes was listed; zero for none yet
	failed time.Time // when a listing last failed
	err    error
}

const (
	// sizeFor is how long a site's size is kept; staleFor how long a
	// size is used past that while listings fail; failFor how long a
	// failed listing is not tried again.
	sizeFor  = 10 * time.Minute
	staleFor = time.Hour
	failFor  = time.Minute
	// sizeWait bounds one listing of a site.
	sizeWait = 2 * time.Minute
)

// siteBytes is a site's size, from SiteBytes, kept for sizeFor. A listing
// that fails is not tried again for failFor, and the last size listed
// stands for staleFor meanwhile.
func (a *Advertiser) siteBytes(ctx context.Context, site string) (uint64, error) {
	if a.SiteBytes == nil {
		return 0, fmt.Errorf("this node cannot list its store")
	}
	now := a.Now()
	a.size.mu.Lock()
	s := a.size.seen[site]
	a.size.mu.Unlock()
	if !s.at.IsZero() && now.Sub(s.at) < sizeFor {
		return s.bytes, nil
	}
	stale := func(err error) (uint64, error) {
		if !s.at.IsZero() && now.Sub(s.at) < staleFor {
			return s.bytes, nil
		}
		return 0, err
	}
	if !s.failed.IsZero() && now.Sub(s.failed) < failFor {
		return stale(s.err)
	}
	lctx, cancel := context.WithTimeout(ctx, sizeWait)
	n, err := a.SiteBytes(lctx, site)
	cancel()
	a.size.mu.Lock()
	defer a.size.mu.Unlock()
	if a.size.seen == nil {
		a.size.seen = map[string]sized{}
	}
	if err != nil {
		s.failed, s.err = now, err
		a.size.seen[site] = s
		return stale(err)
	}
	a.size.seen[site] = sized{bytes: n, at: now}
	return n, nil
}

// meets says whether a race's terms meet this node's, and when not, why.
// height is the block the terms mined in. A check that cannot be made
// now (the tip, the site's owner or its size not known) does not meet
// them: the next pass asks again.
func (a *Advertiser) meets(ctx context.Context, site string, t *siterec.Terms, height uint32) (bool, string) {
	c := a.cfg.Terms
	octx, cancel := context.WithTimeout(ctx, 5*time.Second)
	owner := a.siteOwner(octx, site)
	cancel()
	switch {
	case owner == nil:
		return false, "the site's owner is not known yet"
	case !bytes.Equal(owner, t.Owner):
		return false, "the terms are not the site owner's"
	case a.tip == 0:
		return false, "the chain's height is not known yet"
	case a.tip < height || a.tip-height+1 < c.MinDepth:
		return false, fmt.Sprintf("the terms are not yet %d block(s) deep", c.MinDepth)
	}
	var size uint64
	if c.PerGiBDay > 0 || c.LargestSite > 0 {
		n, err := a.siteBytes(ctx, site)
		if err != nil {
			return false, "the site's size is not known: " + err.Error()
		}
		size = n
	}
	if c.LargestSite > 0 && size > c.LargestSite {
		return false, fmt.Sprintf("the site holds %d bytes, more than the %d this node takes", size, c.LargestSite)
	}
	price, pays := Price(c, size, t.Term), lowestPaid(t)
	if pays < price {
		return false, fmt.Sprintf("its lowest paid rank gets %d satoshis; this node asks %d for this site and term", pays, price)
	}
	return true, ""
}

// openTerms reads what the engine answers for a site's terms and decides
// whether one of them is an open race this node advertises for.
func (a *Advertiser) openTerms(ctx context.Context, site string, outs []*transaction.Transaction) bool {
	why := ""
	for _, tx := range outs {
		t, _, err := siterec.ReadTerms(tx)
		if err != nil || tx.MerklePath == nil {
			continue
		}
		// The depth is read from the terms' own proof, held to this
		// node's headers, not from the engine's word.
		hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		ok, err := chaintoken.MinedCheck(hctx, tx, a.h.View.Headers)
		if err == nil && ok {
			var closed bool
			if closed, err = a.hostingSpent(hctx, tx.TxID().String(), t.Vout); err == nil && closed {
				ok = false
			} else {
				err = nil
			}
		}
		cancel()
		if err != nil || !ok {
			continue
		}
		ok, w := a.meets(ctx, site, t, tx.MerklePath.BlockHeight)
		if ok {
			return true
		}
		if why == "" {
			why = fmt.Sprintf("race %s: %s", tx.TxID(), w)
		}
	}
	if why != "" {
		a.say(site, "site %s: no open race meets this node's terms (%s); not advertised", site, why)
	}
	return false
}

// termsDoc is the document web.TermsPath answers: informative, as a
// provider's terms are. A race is judged when the node decides to
// advertise, not by this document.
func (a *Advertiser) termsDoc() map[string]any {
	doc := map[string]any{"service": "bweb", "terms": 1, "advertise": a.cfg.Advertise, "settle": web.SettlePath,
		"location": map[string]string{"location": a.cfg.Location, "country": a.cfg.Country, "subdivision": a.cfg.Subdivision}}
	if c := a.cfg.Terms; c != nil {
		doc["hosting"] = map[string]any{"minimum": c.Minimum, "perGiBDay": c.PerGiBDay, "largestSite": c.LargestSite, "minDepth": c.MinDepth}
	}
	return doc
}

// termsRoute is web.TermsPath.
func (a *Advertiser) termsRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "GET the terms", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "max-age=300")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(a.termsDoc())
}
