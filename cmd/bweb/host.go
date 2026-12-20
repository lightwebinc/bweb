package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/lightwebinc/bcommon/chaincfg"

	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
)

const hostUsage = `bweb -config FILE                 serve
bweb init -data DIR               create the host's wallet; prints its identity key
bweb address -config FILE         the identity key, the fund address and the balance
bweb fund -config FILE -txid ID   take a mined payment to the fund address into the wallet
bweb fund -config FILE -beef FILE take a payment handed over as BEEF ("-" reads standard input)
bweb fund -config FILE -blocks N  mine N blocks to the fund address (a regtest chain you run)
                                  address and fund take -publisher for the publisher's wallet
bweb site ...                     mint and update a site's record (bweb site help)
bweb race ...                     open, run and settle a site's hosting race (bweb race help)
bweb check -config FILE           the loopback checker a renderer on this node asks (docs/check.md)
bweb abuse ...                    reports and the operator's desk (bweb abuse help)
bweb whois [-engine URL] [-json] [-pin HASH]... URL
                                  what is known of a URL a node serves: the site, the object's
                                  hash and root, and with an engine the site's owner, bucket,
                                  races and servers, and the deny entries that refuse it;
                                  -pin trusts no authority: the server's TLS key must hash
                                  to a pin (the bdns host record's key 10, TLSA 3 1 1)
bweb manifest write|check          /manifest.json from the domain's _overlay and _trust
                                  bindings, and a check of a stored or served one
bweb front digest|print|names|check
                                  the fixed front: its files' digests, the files, the names
                                  to certify, and a check of a front against bweb (docs/front.md)

` + leaseUsage

// leaseUsage is the help for the lease flags, which every command that
// opens a data directory takes.
const leaseUsage = `lease flags, on serving and on init, address, fund, site and race:
  -host-id ID     this host's identity for the data directory's lease, for a host
                  with no lasting identity of its own (a container); keep it the
                  same across restarts (key host_id in the host, publisher or store
                  block, in a file outside the data directory; there is no
                  environment variable). Serving, it is also the identity for the
                  leases of a gateway in this process (store.gateway)
  -take-lease     move the data directory's lease to this host: once, after
                  nothing on the host that holds it uses the directory; serving,
                  also the leases of a gateway in this process`

// leaseFlagsSet reports whether -take-lease or -host-id was given on fs.
func leaseFlagsSet(fs *flag.FlagSet) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == "take-lease" || f.Name == "host-id" })
	return set
}

// checkServeLease refuses the lease flags on a node that opens no data
// directory: no host.url and no gateway in this process (store.gateway).
// There is no lease for them to act on, and an operator who passed them
// meant something that would not happen.
func checkServeLease(c *web.Config, set bool) error {
	if set && c.Host.URL == "" && c.Store.Gateway == "" {
		return errors.New("-take-lease and -host-id act on the data directory a node advertises from (host.url) and on the homes of a gateway in this process (store.gateway); this configuration opens neither. Use them with bweb address, fund, site or race")
	}
	return nil
}

// leaseStore applies the lease flags to the gateway in this process:
// -host-id over store.host_id, and -take-lease to its identities' homes.
func leaseStore(c *web.StoreConfig, lease func(*web.HostConfig)) {
	h := web.HostConfig{HostID: c.HostID}
	lease(&h)
	c.HostID, c.TakeLease = h.HostID, h.TakeLease
}

// leaseFlags adds -take-lease and -host-id to fs. The returned function
// applies them to a block of the configuration: -host-id over its host_id.
func leaseFlags(fs *flag.FlagSet) func(*web.HostConfig) {
	take := fs.Bool("take-lease", false, "move the data directory's lease to this host")
	id := fs.String("host-id", "", "this host's identity for the data directory's lease")
	return func(c *web.HostConfig) {
		c.TakeLease = *take
		if *id != "" {
			c.HostID, c.HostIDFile = *id, ""
		}
	}
}

// hostCommands are the commands other than serving.
var hostCommands = map[string]bool{"init": true, "address": true, "fund": true, "site": true, "race": true, "check": true, "abuse": true, "whois": true, "front": true, "manifest": true, "help": true, "version": true}

// hostCmd runs one of hostCommands.
func hostCmd(ctx context.Context, args []string, out io.Writer) error {
	switch args[0] {
	case "help":
		_, _ = fmt.Fprintln(out, hostUsage)
		return nil
	case "version":
		_, _ = fmt.Fprintln(out, "bweb "+version)
		return nil
	case "site":
		return siteCmd(ctx, args, out)
	case "race":
		return raceCmd(ctx, args, out)
	case "check":
		return checkCmd(ctx, args, out)
	case "abuse":
		return abuseCmd(ctx, args, out)
	case "whois":
		return whoisCmd(ctx, args, out)
	case "front":
		return frontCmd(ctx, args, out)
	case "manifest":
		return manifestCmd(ctx, args, out)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	data := fs.String("data", "", "the host's data directory (init)")
	cfgPath := fs.String("config", "", "the configuration file")
	txid := fs.String("txid", "", "a mined payment to the fund address")
	beef := fs.String("beef", "", `a payment as BEEF, a file or "-"`)
	blocks := fs.Int("blocks", 0, "blocks to mine to the fund address (regtest)")
	refuse := fs.Bool("refuse-unmined", false, "refuse a BEEF payment that has not mined")
	publisher := fs.Bool("publisher", false, "the publisher's wallet (the publisher block), not the host's")
	lease := leaseFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w\n%s", err, hostUsage)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), hostUsage)
	}
	if args[0] == "init" {
		c := web.HostConfig{Data: *data}
		lease(&c)
		id, err := host.InitAs(c)
		if err != nil {
			return fmt.Errorf("init: %w", err)
		}
		_, _ = fmt.Fprintln(out, "identity", id)
		return nil
	}
	if *cfgPath == "" {
		return fmt.Errorf("%s needs -config\n%s", args[0], hostUsage)
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	lease(&cfg.Host)
	lease(&cfg.Publisher.HostConfig)
	var h *host.Host
	if *publisher {
		if cfg.Publisher.Data == "" {
			return errors.New("the configuration has no publisher block (publisher.data)")
		}
		h, err = host.OpenPublisher(cfg.Publisher)
	} else {
		h, err = host.Open(cfg.Host)
	}
	if err != nil {
		return err
	}
	defer h.Close()
	balance := func() {
		n, sats := h.Balance()
		_, _ = fmt.Fprintf(out, "wallet %d output(s), %d satoshis\n", n, sats)
	}
	if args[0] == "address" {
		addr, err := h.Address()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, "identity", h.Identity())
		_, _ = fmt.Fprintln(out, "fund address", addr)
		balance()
		return nil
	}
	set := 0
	for _, on := range []bool{*txid != "", *beef != "", *blocks != 0} {
		if on {
			set++
		}
	}
	if *blocks < 0 {
		return errors.New("fund: -blocks is a count of blocks, at least 1")
	}
	if set != 1 {
		return errors.New("fund needs one of -txid, -beef and -blocks\n" + hostUsage)
	}
	if *blocks != 0 {
		n, err := h.FundCoinbase(ctx, *blocks)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%d coinbase output(s) taken\n", n)
		balance()
		return nil
	}
	var res chaincfg.Funded
	if *txid != "" {
		res, err = h.FundTxid(ctx, *txid)
	} else {
		var raw []byte
		if raw, err = chaincfg.ReadBEEF(*beef, os.Stdin); err == nil {
			res, err = h.FundBEEF(ctx, raw, *refuse)
		}
	}
	if err != nil {
		return err
	}
	mined := fmt.Sprintf("mined at height %d", res.Height)
	if !res.Mined {
		mined = "not mined yet (held until it mines)"
	}
	_, _ = fmt.Fprintf(out, "%s %s: %d output(s) to the fund address, %d taken (%d satoshis), %d already held, %d spent\n",
		res.Txid, mined, res.Paying, res.Added, res.Satoshis, res.Held, res.Spent)
	balance()
	return nil
}
