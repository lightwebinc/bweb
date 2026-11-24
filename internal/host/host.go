// Package host is a web node's own side of the chain: the wallet that pays
// for what the node publishes, and the chain view it is funded and settled
// through. The wallet is bcommon's embedded wallet and the chain settings
// are bstore's, so a node's operator funds and inspects it as a bstore
// provider's.
package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bstore/chaincfg"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// Profile is the wallet's profile: the fund key under bweb's protocol, key
// id fund, counterparty self, and the basket its coin is listed under.
// Changing it strands the coin a wallet holds.
var Profile = bwallet.Profile{
	FundProtocol:   siterec.Protocol,
	FundKeyID:      siterec.KeyFund,
	FundBasket:     "bweb fund",
	Version:        "bweb-host-1",
	LegacyPoolFile: "bweb-host-pool.json", // no earlier name: never exists
}

// Originator is the name the wallet is asked under.
const Originator = "bweb"

// ErrNoHost is a configuration with no host block.
var ErrNoHost = errors.New("the configuration has no host block (host.data)")

// WalletDir is the wallet's directory under a data directory.
func WalletDir(data string) string { return filepath.Join(data, "wallet") }

// Init creates a host's wallet under data and returns its identity key. It
// refuses a directory that holds one.
func Init(data string) (string, error) {
	if data == "" {
		return "", errors.New("a data directory is required")
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		return "", err
	}
	w, err := bwallet.Create(WalletDir(data), Profile)
	if err != nil {
		return "", err
	}
	return w.Signer().IdentityHex(), nil
}

// Host is an opened host: its wallet and its view of the chain.
type Host struct {
	Wallet  *bwallet.Embedded
	View    *chaincfg.View
	Mainnet bool
}

// Open opens the wallet a configuration names and builds its chain view.
// It reaches nothing.
func Open(c web.HostConfig) (*Host, error) {
	if c.Data == "" {
		return nil, ErrNoHost
	}
	w, err := bwallet.Open(WalletDir(c.Data), Profile)
	if err != nil {
		return nil, fmt.Errorf("wallet (run bweb init first): %w", err)
	}
	mainnet := c.Network == "main"
	w.Mainnet = mainnet
	w.Originator = Originator
	v, err := chaincfg.Open(c.Spec())
	if err != nil {
		return nil, err
	}
	return &Host{Wallet: w, View: v, Mainnet: mainnet}, nil
}

// Identity is the host's identity key, hex: what its advertisements name.
func (h *Host) Identity() string { return h.Wallet.Signer().IdentityHex() }

// Address is where coin is sent to fund the host.
func (h *Host) Address() (string, error) { return h.Wallet.Signer().FundAddress(h.Mainnet) }

// Balance is the wallet's coin: how many outputs, and their sum.
func (h *Host) Balance() (outputs int, satoshis uint64) {
	return h.Wallet.Pool.Count(), h.Wallet.Pool.Balance()
}

// FundTxid takes a mined payment to the fund address into the wallet, by
// its transaction id: fetched with its proof, the proof checked against
// the headers.
func (h *Host) FundTxid(ctx context.Context, txid string) (chaincfg.Funded, error) {
	return h.View.FundTxid(ctx, h.Wallet.Signer(), h.Wallet.Pool, txid)
}

// FundBEEF takes a payment handed over as BEEF, as a wallet answers one.
// An unmined payment waits in the wallet until it mines, unless
// refuseUnmined.
func (h *Host) FundBEEF(ctx context.Context, beef []byte, refuseUnmined bool) (chaincfg.Funded, error) {
	return h.View.FundBEEF(ctx, h.Wallet.Signer(), h.Wallet.Pool, beef, refuseUnmined)
}

// FundCoinbase mines blocks to the fund address and takes their coinbase:
// only on a regtest chain the operator runs (settle rpc:URL, chain
// asset:URL).
func (h *Host) FundCoinbase(ctx context.Context, blocks int) (int, error) {
	if h.View.RPC == nil || h.View.Asset == nil || blocks < 1 {
		return 0, errors.New("coinbase funding is for a regtest chain you run: settle rpc:<url>, chain asset:<url> and at least one block")
	}
	n, _, err := bwallet.FundFromCoinbase(ctx, h.Wallet.Signer(), h.Wallet.Pool, h.View.RPC, h.View.Asset, blocks, 50)
	return n, err
}
