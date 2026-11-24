package siterec

import (
	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bcommon/record"
)

// The outcome record's keys (docs/spec.md section 5): what one serving
// challenge found, published by whoever ran it.
const (
	OKMagic   = 0
	OKSite    = 1 // the site, 32 bytes
	OKAdTxid  = 2 // the advertisement challenged
	OKAdVout  = 3
	OKToken   = 4 // the site's bucket token the samples were proven against, its txid
	OKSamples = 5 // samples taken
	OKPassed  = 6 // samples that passed
	OKPass    = 7 // the verdict: every sample passed
	OKAt      = 8 // Unix seconds, when the challenge ended
	OKAuditor = 9 // the key of whoever ran it, 33 bytes
	OKLast    = OKAuditor
)

// Outcome is one serving challenge's result.
type Outcome struct {
	Site    [32]byte
	AdTxid  [32]byte
	AdVout  uint32
	Token   [32]byte
	Samples uint64
	Passed  uint64
	Pass    bool
	At      uint64
	Auditor []byte
	Extra   cbor.Map
}

func (o *Outcome) fields() cbor.Map {
	return cbor.Map{
		{Key: uint64(OKMagic), Val: MagicOutcome},
		{Key: uint64(OKSite), Val: b32(o.Site)},
		{Key: uint64(OKAdTxid), Val: b32(o.AdTxid)},
		{Key: uint64(OKAdVout), Val: uint64(o.AdVout)},
		{Key: uint64(OKToken), Val: b32(o.Token)},
		{Key: uint64(OKSamples), Val: o.Samples},
		{Key: uint64(OKPassed), Val: o.Passed},
		{Key: uint64(OKPass), Val: o.Pass},
		{Key: uint64(OKAt), Val: o.At},
		{Key: uint64(OKAuditor), Val: append([]byte(nil), o.Auditor...)},
	}
}

// Encode writes the record canonically, refusing what DecodeOutcome refuses.
func (o *Outcome) Encode() ([]byte, error) {
	out, err := encode(o.fields(), o.Extra)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeOutcome(out); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeOutcome reads an outcome record, key by key, then: passed is at
// most samples, and the verdict is pass exactly when every sample passed.
func DecodeOutcome(raw []byte) (*Outcome, error) {
	f, err := record.Decode(raw, MaxRecord, OKLast, MagicOutcome)
	if err != nil {
		return nil, err
	}
	o := &Outcome{Extra: f.Extra}
	if o.Site, err = read32(f, OKSite); err != nil {
		return nil, err
	}
	if o.AdTxid, err = read32(f, OKAdTxid); err != nil {
		return nil, err
	}
	v, err := f.Uint(OKAdVout, 0, 1<<32-1)
	if err != nil {
		return nil, err
	}
	o.AdVout = uint32(v)
	if o.Token, err = read32(f, OKToken); err != nil {
		return nil, err
	}
	if o.Samples, err = f.Uint(OKSamples, 1, MaxCheckC); err != nil {
		return nil, err
	}
	if o.Passed, err = f.Uint(OKPassed, 0, MaxCheckC); err != nil {
		return nil, err
	}
	if o.Pass, err = f.Bool(OKPass); err != nil {
		return nil, err
	}
	if o.At, err = f.Uint(OKAt, 0, MaxSafe); err != nil {
		return nil, err
	}
	if o.Auditor, err = readKey33(f, OKAuditor); err != nil {
		return nil, err
	}
	if o.Passed > o.Samples || o.Pass != (o.Passed == o.Samples) {
		return nil, fieldErr(ErrCount, OKPassed)
	}
	return o, nil
}
