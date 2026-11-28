package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
)

const raceUsage = `bweb race open -config FILE -site ID -satoshis N [terms]
                                  open a hosting race for a site: mints its terms beside a
                                  hosting output of N satoshis; prints the race's id
bweb race run -config FILE [-race ID | -site ID] [-close] [-retry] [-outcomes=false]
                                  find the servers advertising the site, challenge them in rank
                                  order with ordinary reads, publish each outcome, and settle
                                  once K have passed. -close settles with those that have
                                  passed if at least t have, and otherwise closes the race unpaid
bweb race reclaim -config FILE -race ID
                                  take an unpaid bounty back, after the race's deadline
bweb race show -config FILE [-race ID]
                                  the races held, or one race

terms: -k 3          servers paid, by rank
       -t 1          servers that must pass before any is paid
       -term 86400   seconds a paid server stays advertised and serving
       -deadline 144 blocks after the terms mine when the bounty may be reclaimed
       -checks 8     reads in a serving challenge
       -first-byte 2000  the most milliseconds a read's first byte may take

The configuration's publisher block names the wallet and the engines, and its store block
the publisher's own bstore gateway, which a challenge reads the site's content from.`

// raceCmd runs bweb race.
func raceCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 || args[1] == "help" || args[1] == "-h" {
		fmt.Fprintln(out, raceUsage)
		return nil
	}
	cmd := args[1]
	fs := flag.NewFlagSet("race "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "the configuration file")
	site := fs.String("site", "", "the site id")
	race := fs.String("race", "", "the race id")
	sats := fs.Uint64("satoshis", 0, "the bounty")
	k := fs.Uint64("k", 3, "servers paid")
	t := fs.Uint64("t", 1, "servers that must pass")
	term := fs.Uint64("term", 86400, "the term, seconds")
	deadline := fs.Uint64("deadline", 144, "blocks until the bounty may be reclaimed")
	checks := fs.Uint64("checks", 8, "reads in a challenge")
	firstByte := fs.Uint64("first-byte", 2000, "the first-byte bound, milliseconds")
	closeIt := fs.Bool("close", false, "settle with those that passed, or close unpaid")
	retry := fs.Bool("retry", false, "challenge again the servers that failed")
	outcomes := fs.Bool("outcomes", true, "publish each challenge's outcome record")
	if err := fs.Parse(args[2:]); err != nil {
		return fmt.Errorf("%w\n%s", err, raceUsage)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), raceUsage)
	}
	switch cmd {
	case "open", "run", "reclaim", "show":
	default:
		return fmt.Errorf("unknown command race %s\n%s", cmd, raceUsage)
	}
	if *cfgPath == "" {
		return fmt.Errorf("race %s needs -config\n%s", cmd, raceUsage)
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Publisher.Data == "" {
		return errors.New("the configuration has no publisher block (publisher.data)")
	}
	h, err := host.OpenPublisher(cfg.Publisher)
	if err != nil {
		return err
	}
	defer h.Close()
	p, err := host.NewPublisher(ctx, h, cfg.Publisher)
	if err != nil {
		return err
	}
	p.Logf = func(f string, a ...any) { fmt.Fprintf(out, f+"\n", a...) }
	if cfg.Store.Endpoint == "" {
		return errors.New("bweb race reads the site's content from the publisher's gateway over S3: the store block needs endpoint, access_key and a secret")
	}
	store, err := web.NewS3Store(cfg.Store)
	if err != nil {
		return err
	}
	r, err := host.NewRacer(p, store)
	if err != nil {
		return err
	}
	r.Private, r.Outcomes = cfg.Publisher.ChallengePrivate, *outcomes
	// one names the race a command is about: -race, or the site's open one.
	one := func() (string, error) {
		if *race != "" {
			return *race, nil
		}
		if *site == "" {
			return "", fmt.Errorf("race %s needs -race or -site", cmd)
		}
		id, ok := r.OpenRace(*site)
		if !ok {
			return "", fmt.Errorf("site %s has no race open (bweb race show lists them)", *site)
		}
		return id, nil
	}
	switch cmd {
	case "open":
		if *site == "" || *sats == 0 {
			return errors.New("race open needs -site and -satoshis")
		}
		id, err := r.Open(ctx, *site, host.Offer{Satoshis: *sats, T: *t, K: *k, Term: *term, Deadline: *deadline, CheckC: *checks, FirstByte: *firstByte})
		if id != "" {
			fmt.Fprintln(out, "race", id)
		}
		return err
	case "run":
		if *site != "" {
			// The site's settled races first: a remittance held or not
			// answered is sent again.
			r.RemitPending(ctx, *site)
		}
		id, err := one()
		if err != nil {
			return err
		}
		return r.Run(ctx, id, host.RunOptions{Close: *closeIt, Retry: *retry})
	case "reclaim":
		if *race == "" {
			return errors.New("race reclaim needs -race")
		}
		return r.Reclaim(ctx, *race)
	}
	// show
	if *race == "" {
		for _, id := range r.Races() {
			rc, _ := r.Race(id)
			if *site != "" && rc.Site != *site {
				continue
			}
			fmt.Fprintf(out, "%s site %s %s: %d satoshis, %d of K = %d passed\n", id, rc.Site, rc.State, rc.Satoshis, rc.PassedCount(), rc.K)
		}
		return nil
	}
	rc, ok := r.Race(*race)
	if !ok {
		return fmt.Errorf("no race %q held", *race)
	}
	// The transactions' bytes are the state file's, not a reader's.
	view := map[string]any{"race": *race, "site": rc.Site, "state": rc.State, "note": rc.Note, "satoshis": rc.Satoshis, "t": rc.T, "k": rc.K,
		"term": rc.Term, "checks": rc.CheckC, "first_byte_ms": rc.FirstByte, "terms_height": rc.Terms.Height,
		"reclaimable_from_height": uint64(rc.Terms.Height) + rc.Deadline, "engines_holding_terms": rc.Taken, "servers": rc.Cands}
	if rc.Settlement != nil {
		view["settlement"] = rc.Settlement.Tx.Txid
		view["settlement_height"] = rc.Settlement.Tx.Height
		view["payees"] = rc.Settlement.Payees
		view["dropped"] = rc.Settlement.Dropped
	}
	if rc.Reclaim != nil {
		view["reclaim"] = rc.Reclaim.Txid
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(view)
}
