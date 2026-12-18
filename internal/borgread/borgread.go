// Package borgread makes the borg reader bweb decides with: the chain
// view's header source as the reader's own headers, its sources as the
// spend source, and the organization's hosts, two or more independent
// ones, as the hosts the reader asks.
package borgread

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/lightwebinc/bcommon/chaincfg"
	"github.com/lightwebinc/bcommon/headers"
	"github.com/lightwebinc/bcommon/hostset"
	"github.com/lightwebinc/borg/hostclient"
	"github.com/lightwebinc/borg/nodespend"
	"github.com/lightwebinc/borg/reader"
)

// Headers is a header client as the reader's own header chain: a block's
// hash by height is read with HeaderAt, which checks the header's work.
type Headers struct {
	*headers.Client
}

var _ reader.Headers = Headers{}

// HashAt is the hash of the block at height.
func (h Headers) HashAt(ctx context.Context, height uint32) (chainhash.Hash, error) {
	hd, err := h.HeaderAt(ctx, height)
	if err != nil {
		return chainhash.Hash{}, err
	}
	return hd.Hash, nil
}

// ErrNoView is a chain view without the header source or chain sources a
// reader needs.
var ErrNoView = errors.New("borgread: the chain view needs a header source and chain sources")

// New is a reader of hall's organizations over v and hosts. Every spend
// answer carries its spender's bytes and proof (nodespend.Source with Tx
// and Proofs), and an "unspent" names the block it is as of: the node's
// best header when the view names a node, else the header source's tip.
func New(v *chaincfg.View, hall string, hosts []string, timeout time.Duration) (*reader.Reader, error) {
	if v == nil || v.Headers == nil || v.Chain == nil {
		return nil, ErrNoView
	}
	hs, err := hostclient.Hosts(hall, hosts, hostclient.Options{HTTP: &hostset.Client{HTTP: &http.Client{Timeout: timeout}}})
	if err != nil {
		return nil, err
	}
	tip := nodespend.Tip(headerTip(v.Headers))
	if v.Asset != nil {
		tip = nodespend.AssetTip(v.Asset)
	}
	return &reader.Reader{
		Hosts:   hs,
		Spends:  &nodespend.Source{Spends: v.Chain, Tip: tip, Tx: v.Chain, Proofs: v.Chain},
		Headers: Headers{v.Headers},
	}, nil
}

func headerTip(c *headers.Client) nodespend.TipFunc {
	return func(ctx context.Context) (chainhash.Hash, uint32, error) {
		n, err := c.CurrentHeight(ctx)
		if err != nil {
			return chainhash.Hash{}, 0, err
		}
		hd, err := c.HeaderAt(ctx, n)
		if err != nil {
			return chainhash.Hash{}, 0, err
		}
		return hd.Hash, n, nil
	}
}
