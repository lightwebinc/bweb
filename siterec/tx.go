package siterec

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/lightwebinc/bcommon/pushdrop"
	"github.com/lightwebinc/bcommon/record"
	"github.com/lightwebinc/bstore/storerec"
)

// Names (docs/spec.md section 6).
const (
	ProtocolName = "bweb origin" // BRC-43 names are at least 5 characters

	KeySite      = "site"
	KeySiteChain = "site-chain"
	KeyTerms     = "terms"
	KeyHosting   = "hosting"
	KeyServe     = "serve"
	KeyOutcome   = "outcome"
	// KeyFund derives a host's fund key, counterparty self: where the coin
	// that pays for its advertisements is sent.
	KeyFund = "fund"

	// TopicPrefix and the first TopicIDHex lower-case hex digits of the
	// site id name a site's topic.
	TopicPrefix   = "tm_bweb_"
	LookupService = "ls_bweb"

	// DomainSiteID is hashed into a site id.
	DomainSiteID = "bweb site id v1"
	// DomainSiteName is hashed with a site id into a version 2 record's
	// name hash (NameHash).
	DomainSiteName = "bweb site name v1"
)

// Tags under the prefix "bw".
var (
	TagSite    = []byte{'b', 'w', 0x01}
	TagFunding = []byte{'b', 'w', 0x02}
	TagHosting = []byte{'b', 'w', 0x03}
	TagServe   = []byte{'b', 'w', 0x04}
	TagTerms   = []byte{'b', 'w', 0x05}
)

// Derivations under [1, "bweb"], each with counterparty anyone, so anyone
// derives a key from the identity key alone.
var (
	Protocol            = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: ProtocolName}
	SiteDerivation      = pushdrop.Derivation{Protocol: Protocol, KeyID: KeySite}
	SiteChainDerivation = pushdrop.Derivation{Protocol: Protocol, KeyID: KeySiteChain}
	TermsDerivation     = pushdrop.Derivation{Protocol: Protocol, KeyID: KeyTerms}
	HostingDerivation   = pushdrop.Derivation{Protocol: Protocol, KeyID: KeyHosting}
	ServeDerivation     = pushdrop.Derivation{Protocol: Protocol, KeyID: KeyServe}
	OutcomeDerivation   = pushdrop.Derivation{Protocol: Protocol, KeyID: KeyOutcome}
)

// SiteID is a site's identifier: SHA-256 of the domain, the owner's key
// (33 bytes), then the outpoint its first token spends (the txid in hash
// byte order, the index as four big-endian bytes). The owner is hashed in
// so that a token past seq 0, read alone, still proves its owner made the
// site: another key's chain cannot carry this site id.
func SiteID(owner []byte, txid [32]byte, vout uint32) [32]byte {
	h := sha256.New()
	h.Write([]byte(DomainSiteID))
	h.Write(owner)
	h.Write(txid[:])
	var v [4]byte
	binary.BigEndian.PutUint32(v[:], vout)
	h.Write(v[:])
	return [32]byte(h.Sum(nil))
}

// TopicIDHex is how many hex digits of the site id a topic name carries:
// 56 (224 bits), so the name is 64 bytes, the most the plane's object
// format carries for a topic (shard-common objfmt BEEFMaxTopicLen). A
// topic is derived from a site id and never read back into one: a topic
// manager and a lookup service know the full ids of the sites they
// serve, and hold every record's own site id to them.
const TopicIDHex = 56

// Topic is a site's topic name.
func Topic(site [32]byte) string { return TopicPrefix + hex.EncodeToString(site[:TopicIDHex/2]) }

// ParseSiteID reads a site id: 64 lower-case hex digits.
func ParseSiteID(s string) ([32]byte, bool) {
	if len(s) != 64 || strings.ToLower(s) != s {
		return [32]byte{}, false
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return [32]byte{}, false
	}
	return [32]byte(b), true
}

// LockingKey is the key an identity's output is locked to under d
// (bstore's derivation, with bweb's protocol).
func LockingKey(d pushdrop.Derivation, identity []byte) (*ec.PublicKey, error) {
	return storerec.LockingKey(d, identity)
}

func mustLockingKey(d pushdrop.Derivation, identity []byte) *ec.PublicKey {
	k, err := LockingKey(d, identity)
	if err != nil {
		panic(err) // the record's key rule already held the identity to a canonical key
	}
	return k
}

// FundingScript is a funding output locked to key: <key> OP_CHECKSIG <62 77
// 02> OP_DROP. A site chain tree's outputs and an auditor's outcome tree's
// are each this, under their own key.
func FundingScript(key *ec.PublicKey) []byte { return pushdrop.Script(key, [][]byte{TagFunding}, nil) }

// HostingScript is a hosting output locked to key: <key> OP_CHECKSIG <62 77
// 03> OP_DROP.
func HostingScript(key *ec.PublicKey) []byte { return pushdrop.Script(key, [][]byte{TagHosting}, nil) }

// TaggedScript is a tagged record output: <key> OP_CHECKSIG <tag> <record>
// <signature> OP_2DROP OP_DROP. The signature is over tag || record.
func TaggedScript(key *ec.PublicKey, tag, rec, sig []byte) []byte {
	return pushdrop.Script(key, [][]byte{tag, rec}, sig)
}

// Claim is what an output claims to be.
type Claim string

// The claims.
const (
	ClaimNone    Claim = ""
	ClaimSite    Claim = "site"
	ClaimTerms   Claim = "terms"
	ClaimAd      Claim = "advertisement"
	ClaimOutcome Claim = "outcome"
	ClaimFunding Claim = "funding"
	ClaimHosting Claim = "hosting"
)

// Classify says what a locking script claims, reading only its first push
// after <33-byte key> OP_CHECKSIG: the tag of a site token, a terms record
// or an advertisement; the start of an outcome record; or, for the whole
// 40-byte script <key> OP_CHECKSIG <tag> OP_DROP, the funding or hosting
// tag.
func Classify(s []byte) Claim {
	p, ok := pushdrop.FirstPush(s)
	if !ok {
		return ClaimNone
	}
	shape := len(s) == 40 && s[35] == 0x03 && s[39] == 0x75
	switch {
	case shape && bytes.Equal(p, TagFunding):
		return ClaimFunding
	case shape && bytes.Equal(p, TagHosting):
		return ClaimHosting
	case bytes.Equal(p, TagSite):
		return ClaimSite
	case bytes.Equal(p, TagTerms):
		return ClaimTerms
	case bytes.Equal(p, TagServe):
		return ClaimAd
	case record.Claims(p, MagicOutcome):
		return ClaimOutcome
	}
	return ClaimNone
}
