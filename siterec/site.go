package siterec

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bcommon/record"
	"github.com/lightwebinc/bstore/storerec"
)

// The site record's keys (docs/spec.md section 2).
const (
	SKMagic    = 0
	SKSite     = 1  // the site's identifier: 32 bytes, fixed by its first token
	SKBucket   = 2  // the bstore bucket it serves: its name
	SKOwner    = 3  // the bucket's owner key, 33 bytes: the only key that signs a site record
	SKBucketID = 4  // the bucket's identifier, 32 bytes
	SKSeq      = 5  // 0 for the first token, then one more each token
	SKPrev     = 6  // the previous token's txid, hash byte order; zero at seq 0
	SKHosts    = 7  // the host names it answers to: 1 to 16, lower case, distinct, ascending
	SKIndex    = 8  // the index document a path ending in "/" serves
	SKError    = 9  // the error document's key, or "" for none
	SKPublic   = 10 // whether the site is served
	SKHeaders  = 11 // header rules, in order
	SKCreated  = 12 // Unix seconds, the owner's claim; the token's block is the proven bound
	SKOrigin   = 13 // the outpoint the chain's seq 0 spent: txid (hash byte order) || uint32be(vout)
	SKLast     = SKOrigin
)

// Rule sets headers on keys with a prefix and a suffix (either may be "").
// A rule matches the key served with a leading "/".
type Rule struct {
	Prefix string
	Suffix string
	Set    []Header // distinct names, ascending by lower-cased name
}

// Header is one header a rule sets.
type Header struct{ Name, Value string }

// Site is a site's settings: the S3 website configuration of one bucket,
// with the names it answers to. A site's key is its bucket owner's key.
type Site struct {
	Site     [32]byte
	Bucket   string
	Owner    []byte
	BucketID [32]byte
	Seq      uint64
	Prev     [32]byte
	Hosts    []string
	Index    string
	Error    string
	Public   bool
	Headers  []Rule
	Created  uint64
	// Origin is the outpoint the chain's seq 0 token spent, carried by
	// every token: with Owner it is hashed into Site, so any token shows on
	// its own that its owner made the site.
	OriginTxid [32]byte
	OriginVout uint32
	// Extra holds keys above SKLast, verbatim.
	Extra cbor.Map
}

func (r Rule) value() cbor.Value {
	set := make([]cbor.Value, len(r.Set))
	for i, h := range r.Set {
		set[i] = []cbor.Value{h.Name, h.Value}
	}
	return []cbor.Value{r.Prefix, r.Suffix, set}
}

func (s *Site) fields() cbor.Map {
	hosts := make([]cbor.Value, len(s.Hosts))
	for i, h := range s.Hosts {
		hosts[i] = h
	}
	rules := make([]cbor.Value, len(s.Headers))
	for i, r := range s.Headers {
		rules[i] = r.value()
	}
	return cbor.Map{
		{Key: uint64(SKMagic), Val: MagicSite},
		{Key: uint64(SKSite), Val: b32(s.Site)},
		{Key: uint64(SKBucket), Val: s.Bucket},
		{Key: uint64(SKOwner), Val: append([]byte(nil), s.Owner...)},
		{Key: uint64(SKBucketID), Val: b32(s.BucketID)},
		{Key: uint64(SKSeq), Val: s.Seq},
		{Key: uint64(SKPrev), Val: b32(s.Prev)},
		{Key: uint64(SKHosts), Val: hosts},
		{Key: uint64(SKIndex), Val: s.Index},
		{Key: uint64(SKError), Val: s.Error},
		{Key: uint64(SKPublic), Val: s.Public},
		{Key: uint64(SKHeaders), Val: rules},
		{Key: uint64(SKCreated), Val: s.Created},
		{Key: uint64(SKOrigin), Val: origin(s.OriginTxid, s.OriginVout)},
	}
}

// Encode writes the record canonically. It refuses what DecodeSite refuses,
// so a record this package writes is one it reads.
func (s *Site) Encode() ([]byte, error) {
	out, err := encode(s.fields(), s.Extra)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeSite(out); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeSite reads a site record, refusing it for the first rule it breaks:
// the record rules (too-large, cbor, key-type, magic), then key by key in
// key order (missing, type, the key's own rule), then seq 0 with a non-zero
// prev.
func DecodeSite(raw []byte) (*Site, error) {
	f, err := record.Decode(raw, MaxRecord, SKLast, MagicSite)
	if err != nil {
		return nil, err
	}
	s := &Site{Extra: f.Extra}
	if s.Site, err = read32(f, SKSite); err != nil {
		return nil, err
	}
	if s.Bucket, err = f.Text(SKBucket); err != nil {
		return nil, err
	}
	if storerec.CheckBucket(s.Bucket) != nil {
		return nil, fieldErr(ErrBucket, SKBucket)
	}
	if s.Owner, err = readKey33(f, SKOwner); err != nil {
		return nil, err
	}
	if s.BucketID, err = read32(f, SKBucketID); err != nil {
		return nil, err
	}
	if s.Seq, err = f.Uint(SKSeq, 0, MaxSafe); err != nil {
		return nil, err
	}
	if s.Prev, err = read32(f, SKPrev); err != nil {
		return nil, err
	}
	if s.Hosts, err = readHosts(f); err != nil {
		return nil, err
	}
	if s.Index, err = f.Text(SKIndex); err != nil {
		return nil, err
	}
	if !ValidKey(s.Index) || strings.Contains(s.Index, "/") {
		return nil, fieldErr(ErrIndex, SKIndex)
	}
	if s.Error, err = f.Text(SKError); err != nil {
		return nil, err
	}
	if s.Error != "" && !ValidKey(s.Error) {
		return nil, fieldErr(ErrKey, SKError)
	}
	if s.Public, err = f.Bool(SKPublic); err != nil {
		return nil, err
	}
	if s.Headers, err = readRules(f); err != nil {
		return nil, err
	}
	if s.Created, err = f.Uint(SKCreated, 0, MaxSafe); err != nil {
		return nil, err
	}
	o, err := f.BytesN(SKOrigin, 36)
	if err != nil {
		return nil, err
	}
	s.OriginTxid, s.OriginVout = [32]byte(o[:32]), binary.BigEndian.Uint32(o[32:])
	if (s.Seq == 0) != (s.Prev == [32]byte{}) {
		return nil, fieldErr(record.ErrRange, SKPrev)
	}
	if s.Site != SiteID(s.Owner, s.OriginTxid, s.OriginVout) {
		return nil, fieldErr(ErrSiteID, SKSite)
	}
	return s, nil
}

func readHosts(f *record.Fields) ([]string, error) {
	a, err := f.Array(SKHosts, MaxHosts)
	if err != nil {
		return nil, err
	}
	if len(a) == 0 {
		return nil, fieldErr(ErrHosts, SKHosts)
	}
	out := make([]string, len(a))
	for i, v := range a {
		h, ok := v.(string)
		if !ok {
			return nil, fieldErr(record.ErrType, SKHosts)
		}
		if !ValidHost(h) {
			return nil, fmt.Errorf("%w: %q", ErrHost, h)
		}
		if i > 0 && h <= out[i-1] {
			return nil, fieldErr(ErrHosts, SKHosts)
		}
		out[i] = h
	}
	return out, nil
}

func readRules(f *record.Fields) ([]Rule, error) {
	a, err := f.Array(SKHeaders, MaxRules)
	if err != nil {
		return nil, err
	}
	out := make([]Rule, len(a))
	for i, v := range a {
		r, ok := v.([]cbor.Value)
		if !ok || len(r) != 3 {
			return nil, fmt.Errorf("%w: rule %d", ErrRule, i)
		}
		p, ok1 := r[0].(string)
		sfx, ok2 := r[1].(string)
		set, ok3 := r[2].([]cbor.Value)
		if !ok1 || !ok2 || !ok3 || len(p) > 1024 || len(sfx) > 1024 || len(set) == 0 || len(set) > MaxRuleSets {
			return nil, fmt.Errorf("%w: rule %d", ErrRule, i)
		}
		if p != "" && !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("%w: rule %d: a prefix starts with /", ErrRule, i)
		}
		rule := Rule{Prefix: p, Suffix: sfx, Set: make([]Header, len(set))}
		for j, hv := range set {
			h, ok := hv.([]cbor.Value)
			if !ok || len(h) != 2 {
				return nil, fmt.Errorf("%w: rule %d", ErrRule, i)
			}
			name, ok1 := h[0].(string)
			val, ok2 := h[1].(string)
			if !ok1 || !ok2 || !Settable(name) || len(val) > MaxHeader || strings.ContainsAny(val, "\r\n\x00") {
				return nil, fmt.Errorf("%w: rule %d header %q", ErrRule, i, name)
			}
			if j > 0 && strings.ToLower(name) <= strings.ToLower(rule.Set[j-1].Name) {
				return nil, fmt.Errorf("%w: rule %d: names not distinct and ascending", ErrRule, i)
			}
			rule.Set[j] = Header{Name: name, Value: val}
		}
		out[i] = rule
	}
	return out, nil
}

// SameChain reports whether next may follow prev in one site's chain: the
// same site, bucket, owner and origin, one more seq. The token transactions' own
// link (next spends prev) is the module's to check.
func SameChain(prev, next *Site) bool {
	return prev.Site == next.Site && prev.Bucket == next.Bucket && bytes.Equal(prev.Owner, next.Owner) &&
		prev.BucketID == next.BucketID && prev.OriginTxid == next.OriginTxid && prev.OriginVout == next.OriginVout &&
		next.Seq == prev.Seq+1
}

func origin(txid [32]byte, vout uint32) []byte {
	b := make([]byte, 36)
	copy(b, txid[:])
	binary.BigEndian.PutUint32(b[32:], vout)
	return b
}
