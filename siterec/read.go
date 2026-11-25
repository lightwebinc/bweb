package siterec

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// DomainTerms is hashed into a race's commitment.
const DomainTerms = "bweb terms v1"

// TermsCommitment is a race's commitment C (docs/spec.md section 7):
// SHA-256 of the domain, the terms transaction's id in hash byte order and
// the terms output's index as four big-endian bytes. It does not exist
// until the terms are built, and it names them and nothing else, so it is
// what the tie key and every payee's derivation prefix are bound to.
func TermsCommitment(txid [32]byte, vout uint32) [32]byte {
	h := sha256.New()
	h.Write([]byte(DomainTerms))
	h.Write(txid[:])
	var v [4]byte
	binary.BigEndian.PutUint32(v[:], vout)
	h.Write(v[:])
	return [32]byte(h.Sum(nil))
}

// ReadAd reads output vout of tx as a serving advertisement, by the
// admission rules for the output alone: the record, its lock under
// derive(host, "serve") and the host's signature. It does not check that
// tx is mined.
func ReadAd(tx *transaction.Transaction, vout uint32) (*Advertisement, error) {
	if tx == nil || uint64(vout) >= uint64(len(tx.Outputs)) {
		return nil, fmt.Errorf("%w: no output %d", ErrShape, vout)
	}
	var ad *Advertisement
	if _, err := readTagged(tx.Outputs[vout], vout, ServeDerivation, func(rec []byte) ([]byte, error) {
		var err error
		if ad, err = DecodeAdvertisement(rec); err != nil {
			return nil, err
		}
		return ad.Host, nil
	}); err != nil {
		return nil, err
	}
	return ad, nil
}

// ReadTerms reads the terms a transaction carries, by the admission rules
// for its outputs: one terms output, locked to and signed by
// derive(owner, "terms"), and the hosting output it names, under
// derive(owner, "hosting") with the value it says. It answers the terms
// and the terms output's index, and does not check that tx is mined.
func ReadTerms(tx *transaction.Transaction) (*Terms, uint32, error) {
	if tx == nil {
		return nil, 0, fmt.Errorf("%w: no transaction", ErrShape)
	}
	at := -1
	for i, o := range tx.Outputs {
		if o != nil && o.LockingScript != nil && Classify(*o.LockingScript) == ClaimTerms {
			if at >= 0 {
				return nil, 0, fmt.Errorf("%w: more than one terms output", ErrShape)
			}
			at = i
		}
	}
	if at < 0 {
		return nil, 0, fmt.Errorf("%w: no terms output", ErrShape)
	}
	var t *Terms
	if _, err := readTagged(tx.Outputs[at], uint32(at), TermsDerivation, func(rec []byte) ([]byte, error) { //nolint:gosec // an output index
		var err error
		if t, err = DecodeTerms(rec); err != nil {
			return nil, err
		}
		return t.Owner, nil
	}); err != nil {
		return nil, 0, err
	}
	if uint64(t.Vout) >= uint64(len(tx.Outputs)) || int(t.Vout) == at {
		return nil, 0, fmt.Errorf("%w: the hosting output is not in this transaction", ErrHosting)
	}
	ho := tx.Outputs[t.Vout]
	if ho == nil || ho.LockingScript == nil || string(*ho.LockingScript) != string(HostingScript(mustLockingKey(HostingDerivation, t.Owner))) || ho.Satoshis != t.Satoshis {
		return nil, 0, ErrHosting
	}
	return t, uint32(at), nil //nolint:gosec // an output index
}
