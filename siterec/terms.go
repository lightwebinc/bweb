package siterec

import (
	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bcommon/record"
)

// The hosting terms record's keys (docs/spec.md section 3): bstore's eight
// hold elements, for a site and a term.
const (
	TKMagic     = 0
	TKSite      = 1  // the site, 32 bytes
	TKVout      = 2  // the hosting output's index in the terms' own transaction
	TKSatoshis  = 3  // its value: what the race pays out, all of it
	TKT         = 4  // servers that must pass before any is paid
	TKK         = 5  // servers paid, by rank
	TKTerm      = 6  // seconds a paid server must stay advertised and serving
	TKDeadline  = 7  // blocks after the hosting output mines when its owner may reclaim it unpaid
	TKCheckC    = 8  // samples in a serving challenge
	TKFirstByte = 9  // the most milliseconds a sample's first byte may take
	TKCreated   = 10 // Unix seconds, the publisher's claim
	TKOwner     = 11 // the publisher's key, 33 bytes: it signs the record and locks the hosting output
	TKLast      = TKOwner
)

// Bounds on the race a terms record names.
const (
	MaxK         = 64
	MinCheckC    = 1
	MaxCheckC    = 1024
	MaxTerm      = 366 * 24 * 3600
	MaxDeadline  = 52_560 // about a year of blocks
	MaxFirstByte = 60_000
	MaxSatoshis  = 2_100_000_000_000_000
)

// Terms is a publisher's offer to pay the first K servers that pass a
// serving challenge, from one hosting output, for one term of a site. The
// hosting output is output Vout of the transaction that carries the record:
// a record cannot name its own transaction's id.
type Terms struct {
	Site      [32]byte
	Vout      uint32
	Satoshis  uint64
	T, K      uint64
	Term      uint64
	Deadline  uint64
	CheckC    uint64
	FirstByte uint64
	Created   uint64
	Owner     []byte
	Extra     cbor.Map
}

func (t *Terms) fields() cbor.Map {
	return cbor.Map{
		{Key: uint64(TKMagic), Val: MagicTerms},
		{Key: uint64(TKSite), Val: b32(t.Site)},
		{Key: uint64(TKVout), Val: uint64(t.Vout)},
		{Key: uint64(TKSatoshis), Val: t.Satoshis},
		{Key: uint64(TKT), Val: t.T},
		{Key: uint64(TKK), Val: t.K},
		{Key: uint64(TKTerm), Val: t.Term},
		{Key: uint64(TKDeadline), Val: t.Deadline},
		{Key: uint64(TKCheckC), Val: t.CheckC},
		{Key: uint64(TKFirstByte), Val: t.FirstByte},
		{Key: uint64(TKCreated), Val: t.Created},
		{Key: uint64(TKOwner), Val: append([]byte(nil), t.Owner...)},
	}
}

// Encode writes the record canonically, refusing what DecodeTerms refuses.
func (t *Terms) Encode() ([]byte, error) {
	out, err := encode(t.fields(), t.Extra)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeTerms(out); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeTerms reads a terms record: key by key, then 1 <= t <= K.
func DecodeTerms(raw []byte) (*Terms, error) {
	f, err := record.Decode(raw, MaxRecord, TKLast, MagicTerms)
	if err != nil {
		return nil, err
	}
	t := &Terms{Extra: f.Extra}
	if t.Site, err = read32(f, TKSite); err != nil {
		return nil, err
	}
	v, err := f.Uint(TKVout, 0, 1<<32-1)
	if err != nil {
		return nil, err
	}
	t.Vout = uint32(v)
	if t.Satoshis, err = f.Uint(TKSatoshis, 1, MaxSatoshis); err != nil {
		return nil, err
	}
	if t.T, err = f.Uint(TKT, 1, MaxK); err != nil {
		return nil, err
	}
	if t.K, err = f.Uint(TKK, 1, MaxK); err != nil {
		return nil, err
	}
	if t.Term, err = f.Uint(TKTerm, 60, MaxTerm); err != nil {
		return nil, err
	}
	if t.Deadline, err = f.Uint(TKDeadline, 1, MaxDeadline); err != nil {
		return nil, err
	}
	if t.CheckC, err = f.Uint(TKCheckC, MinCheckC, MaxCheckC); err != nil {
		return nil, err
	}
	if t.FirstByte, err = f.Uint(TKFirstByte, 1, MaxFirstByte); err != nil {
		return nil, err
	}
	if t.Created, err = f.Uint(TKCreated, 0, MaxSafe); err != nil {
		return nil, err
	}
	if t.Owner, err = readKey33(f, TKOwner); err != nil {
		return nil, err
	}
	if t.T > t.K {
		return nil, fieldErr(ErrRace, TKT)
	}
	return t, nil
}
