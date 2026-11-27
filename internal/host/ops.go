package host

import (
	"context"
	"errors"
	"fmt"
	"github.com/lightwebinc/bweb/siterec"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/producer"
	"github.com/lightwebinc/bcommon/publish"
)

// settleWait is how long one wait for a block lasts by default. A
// transaction that takes longer stays recorded and is taken up again.
const settleWait = time.Minute

// ops is what the advertiser and the publisher share: paying for a
// transaction from the wallet, and reading from the chain what became of
// one.
type ops struct {
	h    *Host
	fees mint.Fees
	tip  uint32
	// Wait is how long a wait for one block lasts (default settleWait) and
	// Poll how often it asks (default a second).
	Wait, Poll time.Duration
	Logf       func(string, ...any)
}

func newOps(ctx context.Context, h *Host) ops {
	return ops{h: h, fees: h.View.Fees(ctx), Wait: settleWait, Poll: time.Second, Logf: func(string, ...any) {}}
}

// readTip reads the chain's height, which says when a coinbase coin (a
// regtest chain's only) may be spent. A chain that does not answer leaves
// the last height read.
func (a *ops) readTip(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if tip, err := a.h.View.Tip.CurrentHeight(ctx); err == nil {
		a.tip = tip
	}
}

// feeRoom is the least a wallet coin must hold beyond the outputs it pays
// for. The payer's own choice is the smallest coin above the fee floor,
// which a coin of change a little over the floor satisfies and cannot pay
// with: asked for by size, such a coin is passed over. Nothing here merges
// the small coins it passes over; they stay in the wallet.
const feeRoom = 1000

// room is what a coin must hold beyond the outputs it pays for, for a
// transaction that carries a record of n bytes: twice its fee at the
// policy in force, and at least feeRoom.
func (a *ops) room(n int) uint64 {
	rate := a.fees.Rate
	if rate.Sats == 0 {
		rate = mint.Rate{Sats: a.fees.SatPerByte, Bytes: 1}
	}
	fee := a.fees.Floor
	if rate.Bytes > 0 {
		// The record, and a transaction's own inputs, outputs and
		// signatures around it.
		if f := ((uint64(n)+1000)*rate.Sats + rate.Bytes - 1) / rate.Bytes; f > fee { //nolint:gosec // a record's length
			fee = f
		}
	}
	return max(2*fee, feeRoom)
}

// noCoin words a wallet that could not give a coin of need satoshis: one
// whose coin is change not yet mined is told to wait, one with none to pay.
func (a *ops) noCoin(none *producer.NoCoinError, need uint64, err error) error {
	if none.Held > 0 {
		return fmt.Errorf("the wallet's coin of %d satoshis or more is change of %d transaction(s) not yet mined; it is spendable after their block: %w", need, none.Held, err)
	}
	addr, _ := a.h.Address()
	return fmt.Errorf("the wallet has no coin of %d satoshis or more (pay %s, then bweb fund): %w", need, addr, err)
}

// outcome is what became of a transaction put on the settlement leg.
type outcome int

const (
	pending        outcome = iota // not mined yet: send it again later
	mined                         // mined, and its change is in the wallet
	refusedForGood                // will never mine
)

// settle puts tx on the settlement leg and waits for its block. Whatever
// the leg answers, the chain decides: a transaction with a proof is mined;
// one with an input spent by another transaction, or that the leg says the
// network refused, will never mine; anything else is pending.
func (a *ops) settle(ctx context.Context, what string, tx *transaction.Transaction) (*transaction.MerklePath, uint32, outcome, error) {
	payer := a.newPayer()
	mp, height, err := payer.SettleAndWait(ctx, what, tx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, pending, ctx.Err()
		}
		// A leg may refuse a transaction it was sent before, though it
		// mined: ask the chain.
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		pmp, pheight, perr := a.h.View.Chain.Proof(pctx, tx.TxID().String())
		cancel()
		switch {
		case perr == nil && pmp != nil:
			mp, height = pmp, pheight
		case a.refused(ctx, tx, err):
			return nil, 0, refusedForGood, err
		default:
			return nil, 0, pending, err
		}
	}
	payer.Change(tx, height, mp)
	return mp, height, mined, nil
}

// returnCoin puts the coin a dropped transaction took back in the wallet
// when the chain shows it unspent, and forgets it when a mined transaction
// spent it. A chain that does not answer, or that shows it spent by a
// transaction not yet mined, is an error: ask again later.
func (a *ops) returnCoin(ctx context.Context, dropped string, coin *bwallet.Output) error {
	if coin == nil {
		return nil
	}
	spent, err := a.spent(ctx, dropped, coin.TxID, coin.Vout)
	if err != nil {
		return fmt.Errorf("its coin %s:%d: %w", coin.TxID, coin.Vout, err)
	}
	if spent {
		return nil
	}
	if err := a.h.Wallet.Pool.Return(*coin); err != nil {
		return fmt.Errorf("returning its coin to the wallet: %w", err)
	}
	return nil
}

// newPayer is a payer for one transaction. A Payer remembers every coin it
// took, and its GiveBack returns them all, spent ones included: one that
// outlived a transaction would hand the wallet back coins the chain has
// spent.
func (a *ops) newPayer() *producer.Payer {
	signer := a.h.Wallet.Signer()
	return &producer.Payer{Pool: a.h.Wallet.Pool, Keys: map[string]*bwallet.Signer{signer.IdentityHex(): signer},
		Settler: a.h.View.Settler, Chain: a.h.View.Chain, Fees: a.fees, Tip: a.tip, Timeout: a.Wait, Poll: a.Poll,
		Note: func(f string, args ...any) { a.Logf("bweb: wallet: "+f, args...) }}
}

// refused reports a transaction that will never mine: the settlement leg
// or the wait said so, or the chain shows one of its inputs spent by
// another transaction.
func (a *ops) refused(ctx context.Context, tx *transaction.Transaction, err error) bool {
	if errors.Is(err, producer.ErrRefused) || errors.Is(err, publish.ErrArcadeRefused) || errors.Is(err, nodeapi.ErrDoubleSpent) {
		return true
	}
	// Every input is asked about: a transaction of many advertisements
	// has many.
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second+time.Duration(len(tx.Inputs))*time.Second)
	defer cancel()
	return errors.Is(a.h.View.Chain.SpentElsewhere(sctx, tx), nodeapi.ErrDoubleSpent)
}

// spent reports whether a mined transaction spent an output that the
// transaction dropped (named by its txid) spends. A spend by that
// transaction itself is none. A spend by
// another transaction that has not mined is not known yet, and an error.
func (a *ops) spent(ctx context.Context, dropped, txid string, vout uint32) (bool, error) {
	by, err := a.h.View.Chain.Spender(ctx, txid, vout)
	if err != nil {
		return false, fmt.Errorf("whether it is spent: %w", err)
	}
	if by == "" || by == dropped {
		return false, nil
	}
	if mp, _, err := a.h.View.Chain.Proof(ctx, by); err != nil || mp == nil {
		return false, fmt.Errorf("spent by %s, which has not mined", by)
	}
	return true, nil
}

// siteTopic is the topic of a site given in hex (siterec.Topic). An id
// that does not read as one is used as it is, so the engine refuses it.
func siteTopic(site string) string {
	if id, ok := siterec.ParseSiteID(site); ok {
		return siterec.Topic(id)
	}
	return siterec.TopicPrefix + site
}
