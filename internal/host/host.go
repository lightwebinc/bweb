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
	"strings"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chaincfg"
	"github.com/lightwebinc/bcommon/homelock"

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
func Init(data string) (string, error) { return InitAs(web.HostConfig{Data: data}) }

// InitAs is Init under the lease settings of c (HostID, TakeLease), with
// the wallet created under c.Data.
func InitAs(c web.HostConfig) (string, error) {
	data := c.Data
	if data == "" {
		return "", errors.New("a data directory is required")
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		return "", err
	}
	unlock, err := lock(c)
	if err != nil {
		return "", err
	}
	defer unlock()
	// A directory that was there keeps its mode through MkdirAll.
	if err := os.Chmod(data, 0o700); err != nil {
		return "", err
	}
	w, err := bwallet.Create(WalletDir(data), Profile)
	if err != nil {
		return "", err
	}
	return w.Signer().IdentityHex(), nil
}

// ErrInUse is a data directory another bweb process holds open.
var ErrInUse = errors.New("the host's data directory is in use by another bweb process (a serving node, or another command); stop it first")

// lock takes the data directory for this process, before the wallet is
// read. The wallet's coin is one file written whole, so two processes that
// each hold it in memory would overwrite each other's coins: one process at
// a time opens it, on one host. The flock excludes the other processes on
// this host; the lease (bcommon homelock) names the host that uses the
// directory and refuses another until -take-lease.
func lock(c web.HostConfig) (unlock func(), err error) {
	if c.HostIDFile != "" && inside(c.HostIDFile, c.Data) {
		return nil, &IDInDataError{File: c.HostIDFile, Data: c.Data}
	}
	unlock, err = homelock.Lock(context.Background(), c.Data, homelock.Options{TakeLease: c.TakeLease, Override: "-take-lease", HostID: c.HostID})
	if errors.Is(err, homelock.ErrInUse) {
		return nil, ErrInUse
	}
	return unlock, err
}

// IDInDataError is a host_id read from a configuration file inside the
// data directory it is the identity for. Such a file moves with the
// directory, so the next host would take the lease as the same host.
type IDInDataError struct{ File, Data string }

func (e *IDInDataError) Error() string {
	return fmt.Sprintf("host_id is read from %s, which is inside the data directory %s: it would move with the directory, and the next host would hold the lease as this one. Keep the host_id key in a configuration file outside the data directory, or pass -host-id (bweb reads no environment variable for it)", e.File, e.Data)
}

// ExitCode is 2: a configuration error.
func (e *IDInDataError) ExitCode() int { return 2 }

// inside reports whether file lies under dir, symbolic links resolved.
func inside(file, dir string) bool {
	resolve := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return p
	}
	rel, err := filepath.Rel(resolve(dir), resolve(file))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Host is an opened host: its wallet and its view of the chain. It holds
// the data directory until Close.
type Host struct {
	Wallet  *bwallet.Embedded
	View    *chaincfg.View
	Mainnet bool
	unlock  func()
}

// Close releases the data directory.
func (h *Host) Close() { h.unlock() }

// Open opens the wallet a configuration names and builds its chain view.
// It reaches nothing.
func Open(c web.HostConfig) (*Host, error) { return open(c, "") }

// OpenPublisher opens a publisher's wallet: the identity bweb init made
// under its data directory, or, with identity_file, another identity (the
// bucket owner's) over coin kept under the data directory.
func OpenPublisher(c web.PublisherConfig) (*Host, error) { return open(c.HostConfig, c.IdentityFile) }

func open(c web.HostConfig, identityFile string) (*Host, error) {
	if c.Data == "" {
		return nil, ErrNoHost
	}
	if identityFile != "" {
		if _, err := os.Stat(identityFile); err != nil {
			return nil, fmt.Errorf("identity_file: %w", err)
		}
		if err := os.MkdirAll(c.Data, 0o700); err != nil {
			return nil, err
		}
	} else if _, err := os.Stat(WalletDir(c.Data)); err != nil {
		return nil, fmt.Errorf("wallet (run bweb init first): %w", err)
	}
	unlock, err := lock(c)
	if err != nil {
		return nil, err
	}
	if identityFile != "" {
		if err := os.MkdirAll(WalletDir(c.Data), 0o700); err != nil {
			unlock()
			return nil, err
		}
	}
	var w *bwallet.Embedded
	if identityFile != "" {
		var pool *bwallet.Pool
		if pool, err = bwallet.OpenPool(WalletDir(c.Data), Profile); err == nil {
			w, err = bwallet.OpenIdentity(identityFile, pool, Profile)
		}
	} else {
		w, err = bwallet.Open(WalletDir(c.Data), Profile)
	}
	if err != nil {
		unlock()
		if identityFile != "" {
			return nil, fmt.Errorf("identity_file %s: %w", identityFile, err)
		}
		return nil, fmt.Errorf("wallet (run bweb init first): %w", err)
	}
	mainnet := c.Network == "main"
	w.Mainnet = mainnet
	w.Originator = Originator
	v, err := chaincfg.Open(c.Spec())
	if err != nil {
		unlock()
		return nil, err
	}
	return &Host{Wallet: w, View: v, Mainnet: mainnet, unlock: unlock}, nil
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
