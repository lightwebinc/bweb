package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/borg/enforce"
	"github.com/lightwebinc/borg/reader"

	"github.com/lightwebinc/bweb/internal/delegate"
	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// siteAnchor is `bweb site anchor`: the owner's anchoring of a site's
// bucket with delegation through borg. Each delegate is decided afresh
// under bweb/write/<site> (receipts kept under the publisher's data), and
// bstore's anchor runs with every delegate not allowed held, so only the
// owner's entries and those of allowed delegates are applied. A delegate
// borg cannot decide for is held: it fails closed.
func siteAnchor(ctx context.Context, cfg *web.Config, h *host.Host, p *host.Publisher, site string, dry bool, out io.Writer) error {
	pc := cfg.Publisher
	if pc.Org == nil {
		return errors.New("site anchor needs publisher.org: the borg organization that grants delegates")
	}
	if pc.BstoreHome == "" {
		return errors.New("site anchor needs publisher.bstore_home: the owner's bstore home")
	}
	id, ok := siterec.ParseSiteID(site)
	if !ok {
		return errors.New("-site is a site id, 64 lower-case hex digits")
	}
	st, ok := p.Site(site)
	if !ok || st.Settings.Bucket == "" {
		return fmt.Errorf("site %s is not this publisher's, or names no bucket", site)
	}
	org, _ := hex.DecodeString(pc.Org.Key)
	timeout := 10 * time.Second
	chain := h.View.Chain
	e := &enforce.Enforcer{
		Reader: &reader.Client{Hosts: pc.Org.Hosts, Headers: h.View.Headers, Timeout: timeout, HTTP: &http.Client{Timeout: timeout}, Floor: &reader.MemFloor{},
			Source: reader.ProofFunc(func(ctx context.Context, txid string) (*transaction.MerklePath, error) {
				mp, _, err := chain.Proof(ctx, txid)
				return mp, err
			})},
		Spends:     reader.QuietSpends(chain),
		Wallet:     h.Wallet,
		Originator: "bweb",
		Hall:       pc.Org.Hall,
		Org:        org,
	}
	return anchorWith(ctx, e, pc, st.Settings.Bucket, id, dry, out)
}

// anchorWith decides each delegate with d and runs bstore's anchor for
// bucket, holding every delegate not allowed.
func anchorWith(ctx context.Context, d delegate.Decider, pc web.PublisherConfig, bucket string, id [32]byte, dry bool, out io.Writer) error {
	outcomes, err := delegate.Check(ctx, d, id, pc.Delegates, filepath.Join(pc.Data, "receipts"), time.Now())
	if err != nil {
		return err
	}
	for _, o := range outcomes {
		if o.Allow {
			fmt.Fprintf(out, "delegate %s: allowed %s (receipt %s)\n", short(o.Key), delegate.Permission(id), o.Receipt)
		} else {
			fmt.Fprintf(out, "delegate %s: held: %s\n", short(o.Key), o.Reason)
		}
	}
	bin := pc.Bstore
	if bin == "" {
		bin = "bstore"
	}
	args := []string{"-home", pc.BstoreHome, "-bucket", bucket, "anchor"}
	for _, k := range delegate.Held(outcomes) {
		if len(k) == 66 {
			args = append(args, "-hold-writer", k)
		}
	}
	if dry {
		args = append(args, "-dry-run")
	}
	fmt.Fprintf(out, "running %s %v\n", bin, args)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func short(k string) string {
	if len(k) > 16 {
		return k[:16]
	}
	return k
}
