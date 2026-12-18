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
	"github.com/lightwebinc/bcommon/nodeapi"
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

// ErrNativeHeaders is a header source with no header fields (a bare URL, an
// overlay bridge's /v1): the reader reads a block's hash by height, which
// such a source does not serve, so every organization read would fail.
var ErrNativeHeaders = errors.New("borgread: the header source serves no header fields (a bare URL); borg organizations need one that does, such as chaintracks:URL, arcade:URL (bheaderd's chaintracks), bhs:URL or woc:<network>")

// ErrSpendTip is a spend backend that cannot report its own best block: a
// reader needs every "unspent" answer to name the block it is as of, read
// from the backend that answered it.
var ErrSpendTip = errors.New("borgread: the chain view's spend backend cannot report its best block; borg organizations need a node's spend view (asset:URL, or spend=asset:URL in the chain list)")

// CheckSpec refuses a chain specification a borg reader cannot use: a
// native header source, or a spend backend other than a node's.
func CheckSpec(s chaincfg.Spec) error {
	hs, _ := s.HeadersSpec()
	kind, _, _, err := headers.Parse(hs)
	if err != nil {
		return err
	}
	if kind == headers.Native {
		return ErrNativeHeaders
	}
	cs, _ := s.ChainSpec()
	chain, err := nodeapi.ParseChain(cs, nodeapi.ChainOptions{Headers: &headers.Client{}})
	if err != nil {
		return err
	}
	if _, err := spendTip(chain); err != nil {
		return err
	}
	return nil
}

// spendTip is the best block of the backend that answers spends.
func spendTip(chain *nodeapi.Sources) (nodespend.Tip, error) {
	if a, ok := chain.Spends.(*nodeapi.Asset); ok {
		return nodespend.AssetTip(a), nil
	}
	return nil, ErrSpendTip
}

// New is a reader of hall's organizations over v and hosts. Every spend
// answer carries its spender's bytes and proof (nodespend.Source with Tx
// and Proofs), and an "unspent" names the block it is as of: the best
// header of the node that answered it.
func New(v *chaincfg.View, hall string, hosts []string, timeout time.Duration) (*reader.Reader, error) {
	if v == nil || v.Headers == nil || v.Chain == nil {
		return nil, ErrNoView
	}
	if v.Headers.Kind == headers.Native {
		return nil, ErrNativeHeaders
	}
	tip, err := spendTip(v.Chain)
	if err != nil {
		return nil, err
	}
	hs, err := hostclient.Hosts(hall, hosts, hostclient.Options{HTTP: &hostset.Client{HTTP: &http.Client{Timeout: timeout}}})
	if err != nil {
		return nil, err
	}
	return &reader.Reader{
		Hosts:   hs,
		Spends:  &nodespend.Source{Spends: v.Chain, Tip: tip, Tx: v.Chain, Proofs: v.Chain},
		Headers: Headers{v.Headers},
	}, nil
}
