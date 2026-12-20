package host

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

func (r *rig) publisher() (*Publisher, *Host) {
	r.t.Helper()
	c := web.PublisherConfig{HostConfig: r.cfg, Engines: []string{r.engURL}}
	c.URL, c.Location, c.Country, c.Subdivision, c.Advertise, c.TermSeconds, c.RenewBeforeSeconds = "", "", "", "", "", 0, 0
	h, err := OpenPublisher(c)
	if err != nil {
		r.t.Fatal(err)
	}
	p, err := NewPublisher(context.Background(), h, c)
	if err != nil {
		r.t.Fatal(err)
	}
	p.Now = func() time.Time { return r.now }
	p.Logf = func(f string, args ...any) { r.logs = append(r.logs, fmt.Sprintf(f, args...)) }
	p.Wait, p.Poll = 5*time.Second, 20*time.Millisecond
	return p, h
}

var docs = Settings{Bucket: "docs_kqjfmxqhtp", BucketID: strings.Repeat("02", 32), Hosts: []string{"www.example.com", "docs.example.com"},
	Index: "index.html", Error: "404.html", Public: true,
	Headers: []web.HeaderRule{{Prefix: "/assets/", Set: map[string]string{"Cache-Control": "max-age=3600", "X-Content-Type-Options": "nosniff"}}}}

// tokenAt reads the site token the engine answers.
func (r *rig) tokenAt(site string) *siterec.Site {
	r.t.Helper()
	r.eng.mu.Lock()
	b := r.eng.tokens[site]
	r.eng.mu.Unlock()
	raw, err := base64.StdEncoding.DecodeString(b)
	if err != nil || len(raw) == 0 {
		r.t.Fatalf("the engine holds no token of %s", site)
	}
	tx, err := transaction.NewTransactionFromBEEF(raw)
	if err != nil {
		r.t.Fatal(err)
	}
	rec, _, err := siterec.ReadSite(tx)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec
}

// A site minted and updated on a chain that checks scripts, taken by an
// engine that applies the admission rules: its id is fixed by the chain
// output its first token spends, each token says what was asked, and an
// update is the next token of the same chain.
func TestSiteMintAndUpdate(t *testing.T) {
	r := newRig(t)
	p, h := r.publisher()
	defer h.Close()
	ctx := context.Background()
	coins, _ := h.Balance()

	site, err := p.Mint(ctx, docs)
	if err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	st, _ := p.Site(site)
	owner, _ := hex.DecodeString(h.Identity())
	tree, _ := chainHash(st.Tree.Txid)
	if want := siterec.SiteID(owner, tree, 0); site != hex.EncodeToString(want[:]) {
		t.Fatalf("site id %s is not the id of its chain output", site)
	}
	if st.Token == nil || st.Token.BumpHex == "" || st.Seq != 0 || st.Next != nil || st.Want != nil || len(st.Taken) != 1 || st.Token.Coin != nil || st.Tree.Coin != nil {
		t.Fatalf("after mint: %+v", st)
	}
	rec := r.tokenAt(site)
	if rec.Seq != 0 || rec.Bucket != "docs_kqjfmxqhtp" || rec.Version != 2 || len(rec.Hosts) != 0 || len(rec.Names) != 2 || !rec.Answers("docs.example.com") || !rec.Answers("www.example.com") || rec.Index != "index.html" ||
		rec.Error != "404.html" || !rec.Public || len(rec.Headers) != 1 || len(rec.Headers[0].Set) != 2 || rec.Headers[0].Set[0].Name != "Cache-Control" {
		t.Fatalf("the first token says %+v", rec)
	}
	// A mint leaves one coin more: the first token's change, from the
	// chain output that paid for it. Every satoshi but the fees and the
	// token's own is back.
	coins++
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d, want %d", after, coins)
	}

	next := docs
	next.Hosts, next.Index, next.Public = []string{"docs.example.org"}, "start.html", false
	if err := p.Update(ctx, site, next); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	st, _ = p.Site(site)
	if st.Seq != 1 || st.Settings.Index != "start.html" || len(st.Taken) != 1 {
		t.Fatalf("after update: %+v", st)
	}
	rec = r.tokenAt(site)
	prev, _ := chainHash(st.Parent.Txid)
	if rec.Seq != 1 || rec.Prev != prev || len(rec.Names) != 1 || !rec.Answers("docs.example.org") || rec.Index != "start.html" || rec.Public {
		t.Fatalf("the second token says %+v", rec)
	}
	if got := r.eng.kinds; len(got) != 2 || got[0] != siterec.KindSite || got[1] != siterec.KindSite {
		t.Fatalf("the engine admitted %v", got)
	}
	r.unspent(h)

	// A site keeps its bucket: another one is refused before anything is
	// built, as a host would refuse the token.
	other := next
	other.Bucket = "other_qwhzmxktpv"
	if err := p.Update(ctx, site, other); err == nil || !strings.Contains(err.Error(), "keeps its bucket") {
		t.Fatalf("another bucket: %v", err)
	}
	other = next
	other.BucketID = strings.Repeat("03", 32)
	if err := p.Update(ctx, site, other); err == nil {
		t.Fatal("another bucket id was not refused")
	}

	// A second site from the same wallet. The first left a coin of change
	// smaller than a chain output, which is the payer's first choice by
	// size and cannot pay for one: it is passed over.
	second := docs
	second.Hosts = []string{"second.example.com"}
	site2, err := p.Mint(ctx, second)
	if err != nil || site2 == site {
		t.Fatalf("a second mint: %q %v (logs %v)", site2, err, r.logs)
	}
	if st2, _ := p.Site(site2); st2.Token == nil || len(st2.Taken) != 1 {
		t.Fatalf("the second site: %+v", st2)
	}
	coins++

	// Settings a record refuses are refused before anything is built.
	bad := docs
	bad.Hosts = []string{"Not A Host"}
	if err := p.Update(ctx, site, bad); err == nil {
		t.Fatal("a bad host name was not refused")
	}
	if st2, _ := p.Site(site); st2.Seq != 1 || st2.Want != nil || st2.Next != nil {
		t.Fatalf("a refused update left %+v", st2)
	}
	if _, err := p.Mint(ctx, bad); err == nil || len(p.Sites()) != 2 {
		t.Fatalf("a bad mint: %v, sites %v", err, p.Sites())
	}
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d after the refusals, were %d", after, coins)
	}
}

// A command stopped at any point is finished by the next: the engine down
// when the token mined, and the chain slow when the token was sent.
func TestSiteResumes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p, h := r.publisher()
	coins, _ := h.Balance()

	// The engine is down: the site is minted, and says what is left to do.
	r.eng.fail = true
	site, err := p.Mint(ctx, docs)
	if err == nil || !strings.Contains(err.Error(), "bweb site publish") {
		t.Fatalf("with the engine down: %v", err)
	}
	if st, _ := p.Site(site); st.Token == nil || st.Token.BumpHex == "" || len(st.Taken) != 0 {
		t.Fatalf("with the engine down: %+v", st)
	}
	h.Close()
	r.eng.fail = false
	p, h = r.publisher()
	if err := p.Advance(ctx, site); err != nil {
		t.Fatal(err)
	}
	if st, _ := p.Site(site); len(st.Taken) != 1 {
		t.Fatalf("after the engine came back: %+v", st)
	}

	// The chain holds the update: built, recorded with its coin, unmined.
	r.chain.SetHold(true)
	p.Wait = 300 * time.Millisecond
	next := docs
	next.Index = "start.html"
	if err := p.Update(ctx, site, next); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the chain holding: %v", err)
	}
	pend, _ := p.Site(site)
	if pend.Next == nil || pend.Next.Coin == nil || pend.Seq != 0 || pend.NextSettings.Index != "start.html" {
		t.Fatalf("with the chain holding: %+v", pend)
	}
	h.Close()

	// A new process finishes that same token, and builds no second one.
	r.chain.SetHold(false)
	r.chain.Mine()
	p, h = r.publisher()
	defer h.Close()
	if err := p.Advance(ctx, site); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	done, _ := p.Site(site)
	if done.Token.Txid != pend.Next.Txid || done.Seq != 1 || done.Next != nil || len(done.Taken) != 1 || done.Settings.Index != "start.html" {
		t.Fatalf("after the restart: %+v", done)
	}
	if rec := r.tokenAt(site); rec.Seq != 1 || rec.Index != "start.html" {
		t.Fatalf("the engine holds %+v", rec)
	}
	if after, _ := h.Balance(); after != coins+1 {
		t.Fatalf("wallet outputs %d, want %d (one more for the mint)", after, coins+1)
	}
	r.unspent(h)
}

// A publisher over another identity's file keeps its own coin and signs as
// that identity: what a bucket owner's site needs.
func TestPublisherIdentityFile(t *testing.T) {
	r := newRig(t)
	owner := t.TempDir()
	id, err := Init(owner)
	if err != nil {
		t.Fatal(err)
	}
	c := web.PublisherConfig{HostConfig: r.cfg, IdentityFile: WalletDir(owner) + "/identity.json", Engines: []string{r.engURL}}
	c.Data = t.TempDir() + "/pub"
	c.URL, c.Location, c.Country, c.Subdivision, c.Advertise, c.TermSeconds, c.RenewBeforeSeconds = "", "", "", "", "", 0, 0
	h, err := OpenPublisher(c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.Identity() != id {
		t.Fatalf("identity %s, want the file's %s", h.Identity(), id)
	}
	if n, _ := h.Balance(); n != 0 {
		t.Fatalf("a new publisher holds %d coins", n)
	}
	if _, err := NewPublisher(context.Background(), h, c); err != nil {
		t.Fatal(err)
	}
}

// A first token the network refuses, because the site's chain output was
// spent some other way, leaves the site with what was asked for: the next
// command builds the token again and says why it cannot be.
func TestSiteFirstTokenRefused(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p, h := r.publisher()
	defer h.Close()
	// The chain output is sent and no block comes: the mint stops there.
	r.chain.SetHold(true)
	p.Wait = 300 * time.Millisecond
	site, err := p.Mint(ctx, docs)
	if site == "" || err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the chain holding: %q %v", site, err)
	}
	r.chain.SetHold(false)
	r.chain.Mine()
	st, _ := p.Site(site)
	if !r.chain.Mined(st.Tree.Txid) {
		t.Fatal("the chain output did not mine")
	}
	// Its output is spent by another transaction of the owner's key.
	ptx, _ := transaction.NewTransactionFromHex(st.Tree.RawHex)
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(ptx, 0, siterec.SiteChainDerivation.Unlocker(ctx, h.Wallet, h.Wallet.Originator))
	lock, _ := h.Wallet.Signer().FundScript()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: lock})
	if err := tx.Sign(); err != nil {
		t.Fatal(err)
	}
	if err := r.chain.Send(tx); err != nil {
		t.Fatal(err)
	}
	r.chain.Mine()

	p.Wait = 5 * time.Second
	for i := 0; i < 2; i++ {
		err = p.Advance(ctx, site)
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("pass %d: %v (logs %v)", i, err, r.logs)
		}
		st, _ = p.Site(site)
		if st.Want == nil || st.Next != nil || st.Token != nil || st.Want.Index != "index.html" {
			t.Fatalf("pass %d: the site lost what was asked for: %+v", i, st)
		}
	}
	r.unspent(h)
}

// A site whose record is as long as a record may be is minted and updated:
// its chain output holds the first token's fee, and a later token's coin
// is chosen for it.
func TestSiteLargeRecord(t *testing.T) {
	r := newRig(t)
	p, h := r.publisher()
	defer h.Close()
	ctx := context.Background()
	big := docs
	big.Headers = nil
	for i := 0; i < siterec.MaxRules; i++ {
		big.Headers = append(big.Headers, web.HeaderRule{Prefix: fmt.Sprintf("/section-%02d/", i),
			Set: map[string]string{"Content-Security-Policy": strings.Repeat("a", 400), "X-Frame-Options": "DENY"}})
	}
	site, err := p.Mint(ctx, big)
	if err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	st, _ := p.Site(site)
	raw, _ := hex.DecodeString(st.Token.RawHex)
	if len(raw) < 10000 {
		t.Fatalf("the token is %d bytes: not a large record", len(raw))
	}
	big.Index = "start.html"
	if err := p.Update(ctx, site, big); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	if rec := r.tokenAt(site); rec.Seq != 1 || len(rec.Headers) != siterec.MaxRules {
		t.Fatalf("the engine holds seq %d with %d rules", rec.Seq, len(rec.Headers))
	}
	r.unspent(h)
}

// An engine that took the latest token and no longer answers it (it lost
// its state, or the site's topic changed) is sent it again by the next
// publish; one that answers it is not.
func TestPublishResendsWhatTheEngineLost(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p, h := r.publisher()
	defer h.Close()
	site, err := p.Mint(ctx, docs)
	if err != nil {
		t.Fatal(err)
	}
	sent := len(r.took())
	if err := p.Advance(ctx, site); err != nil || len(r.took()) != sent {
		t.Fatalf("an engine that answers the token was sent it again: %v, %d submissions", err, len(r.took())-sent)
	}
	r.eng.tokens[site] = "" // the engine lost it
	if err := p.Advance(ctx, site); err != nil {
		t.Fatal(err)
	}
	if len(r.took()) != sent+1 {
		t.Fatalf("not sent again: %d submissions after the loss", len(r.took())-sent)
	}
	if st, _ := p.Site(site); len(st.Taken) != 1 {
		t.Fatalf("taken after the resend: %v", st.Taken)
	}
}
