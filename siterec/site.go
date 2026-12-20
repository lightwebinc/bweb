package siterec

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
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

	// Version 2 (docs/spec.md section 2.1): key 7 holds name hashes in place
	// of names, and key 14 the redirect rules.
	SKNames     = SKHosts // version 2: 1 to 16 name hashes, distinct, ascending
	SKRedirects = 14      // version 2: up to 32 redirect rules, in order
	SKLast2     = SKRedirects
)

// Redirect sends a request elsewhere: for a name (by its hash, or any name
// when Name is nil) and a path prefix, a target and a status. A version 2
// record carries them; a verifying reader computes a redirect from the
// record as it computes headers.
type Redirect struct {
	Name   *[32]byte // NameHash of the name it applies to, or nil for any
	Prefix string    // starts with "/"; ending in "/" it matches the path below it
	Target string    // a path starting with "/", or an https URL
	Status int       // 301, 302, 307 or 308
}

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
	// Version is the record's version, the magic's last byte: 1, or 2 for
	// a record with name hashes and redirect rules. 0 encodes as 1.
	Version byte
	// Names are version 2's name hashes (NameHash), in place of Hosts.
	Names [][32]byte
	// Redirects are version 2's redirect rules.
	Redirects []Redirect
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

func (r Redirect) value() cbor.Value {
	var name []byte
	if r.Name != nil {
		name = b32(*r.Name)
	} else {
		name = []byte{}
	}
	return []cbor.Value{name, r.Prefix, r.Target, uint64(r.Status)} //nolint:gosec // a status is 301 to 308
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
	magic := MagicSite
	if s.Version == 2 {
		magic = MagicSite2
		hosts = make([]cbor.Value, len(s.Names))
		for i, n := range s.Names {
			hosts[i] = b32(n)
		}
	}
	m := cbor.Map{
		{Key: uint64(SKMagic), Val: magic},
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
	if s.Version == 2 {
		red := make([]cbor.Value, len(s.Redirects))
		for i, r := range s.Redirects {
			red[i] = r.value()
		}
		m = append(m, cbor.Pair{Key: uint64(SKRedirects), Val: red})
	}
	return m
}

// Encode writes the record canonically. It refuses what DecodeSite refuses,
// so a record this package writes is one it reads.
func (s *Site) Encode() ([]byte, error) {
	if s.Version > 2 || s.Version == 2 && len(s.Hosts) > 0 || s.Version < 2 && (len(s.Names) > 0 || len(s.Redirects) > 0) {
		return nil, fieldErr(ErrVersion, SKMagic)
	}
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
// prev. It reads version 1 and version 2; any other version is refused
// (magic), so a node never serves a site by a record it cannot read whole.
func DecodeSite(raw []byte) (*Site, error) {
	version := byte(1)
	f, err := record.Decode(raw, MaxRecord, SKLast, MagicSite)
	if errors.Is(err, record.ErrMagic) {
		version = 2
		f, err = record.Decode(raw, MaxRecord, SKLast2, MagicSite2)
	}
	if err != nil {
		return nil, err
	}
	s := &Site{Extra: f.Extra}
	if version == 2 {
		s.Version = 2
	}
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
	if version == 1 {
		if s.Hosts, err = readHosts(f); err != nil {
			return nil, err
		}
	} else if s.Names, err = f.List32(SKNames, MaxHosts); err != nil {
		return nil, err
	} else if len(s.Names) == 0 {
		return nil, fieldErr(ErrHosts, SKNames)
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
	if version == 2 {
		if s.Redirects, err = readRedirects(f); err != nil {
			return nil, err
		}
	}
	if (s.Seq == 0) != (s.Prev == [32]byte{}) {
		return nil, fieldErr(record.ErrRange, SKPrev)
	}
	if s.Site != SiteID(s.Owner, s.OriginTxid, s.OriginVout) {
		return nil, fieldErr(ErrSiteID, SKSite)
	}
	return s, nil
}

// readRedirects reads version 2's key 14 (docs/spec.md section 2.1).
func readRedirects(f *record.Fields) ([]Redirect, error) {
	a, err := f.Array(SKRedirects, MaxRedirects)
	if err != nil {
		return nil, err
	}
	out := make([]Redirect, len(a))
	for i, v := range a {
		r, ok := v.([]cbor.Value)
		if !ok || len(r) != 4 {
			return nil, fmt.Errorf("%w: rule %d", ErrRedirect, i)
		}
		name, ok1 := r[0].([]byte)
		prefix, ok2 := r[1].(string)
		target, ok3 := r[2].(string)
		status, ok4 := r[3].(uint64)
		if !ok1 || !ok2 || !ok3 || !ok4 || len(name) != 0 && len(name) != 32 {
			return nil, fmt.Errorf("%w: rule %d", ErrRedirect, i)
		}
		red := Redirect{Prefix: prefix, Target: target, Status: int(status)} //nolint:gosec // checked below
		if len(name) == 32 {
			n := [32]byte(name)
			red.Name = &n
		}
		if err := red.check(); err != nil {
			return nil, fmt.Errorf("%w: rule %d: %v", ErrRedirect, i, err)
		}
		out[i] = red
	}
	return out, nil
}

func (r Redirect) check() error {
	switch r.Status {
	case 301, 302, 307, 308:
	default:
		return errors.New("a status is 301, 302, 307 or 308")
	}
	if !strings.HasPrefix(r.Prefix, "/") || len(r.Prefix) > MaxHeader || !lineSafe(r.Prefix) || strings.IndexByte(r.Prefix, '\\') >= 0 {
		return errors.New("a prefix starts with / and is one line of at most 1,024 bytes, with no backslash")
	}
	if len(r.Target) > MaxHeader || !lineSafe(r.Target) || strings.IndexByte(r.Target, '\\') >= 0 {
		return errors.New("a target is one line of at most 1,024 bytes, with no backslash")
	}
	if strings.HasPrefix(r.Target, "/") {
		if strings.HasPrefix(r.Target, "//") {
			return errors.New("a target path does not start with //")
		}
		return nil
	}
	u, err := url.Parse(r.Target)
	if err != nil || u.Scheme != "https" || !ValidHost(u.Host) || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.Opaque != "" {
		return errors.New("a target is a path or an https URL to a host name, with no user, query or fragment")
	}
	return nil
}

// lineSafe is printable ASCII with no space: a redirect's prefix and target
// are written in a Location header as they are.
func lineSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// FoldName is a name as a site matches it: ASCII only (ok is false for any
// other byte, so no Unicode case rule can make two names one), lower case,
// with at most one trailing dot taken off.
func FoldName(name string) (string, bool) {
	b := []byte(strings.TrimSuffix(name, "."))
	for i, c := range b {
		if c >= 0x80 {
			return "", false
		}
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b), true
}

// NameHash is a name as a version 2 site record carries it:
// SHA-256(DomainSiteName || site || name), name folded by FoldName. A name
// FoldName refuses is hashed as it is, unfolded: no record holds such a
// hash, since names are written only after ValidHost. The salt is the
// site id, which is public: a list of hashes hides the names from a casual
// reader, and a guess for one site is no guess for another, but anyone can
// confirm a guessed name. It is not secrecy.
func NameHash(site [32]byte, name string) [32]byte {
	if f, ok := FoldName(name); ok {
		name = f
	}
	return nameHash(site, name)
}

// nameHash is NameHash of a name already folded.
func nameHash(site [32]byte, name string) [32]byte {
	h := sha256.New()
	h.Write([]byte(DomainSiteName))
	h.Write(site[:])
	h.Write([]byte(name))
	return [32]byte(h.Sum(nil))
}

// Answers reports whether the record names name: one of its hosts in
// version 1, the hash of name among its names in version 2. A name that is
// not ASCII is never answered.
func (s *Site) Answers(name string) bool {
	name, ok := FoldName(name)
	if !ok {
		return false
	}
	if s.Version != 2 {
		for _, h := range s.Hosts {
			if h == name {
				return true
			}
		}
		return false
	}
	want := nameHash(s.Site, name)
	for _, n := range s.Names {
		if n == want {
			return true
		}
	}
	return false
}

// RedirectFor is the first redirect rule that matches a request for name
// and escaped path (the request's path as sent, percent-encoded, cleaned of
// dot segments, with its leading "/"): its rule's name is nil or name's
// hash, and the path is its prefix, or below it when the prefix ends in "/".
// The location is the target, with the rest of the path below the prefix
// added when both prefix and target end in "/". That tail comes from the
// escaped path, never from decoded bytes, and is percent-encoded again
// (escapeTail); a tail with a backslash, raw or encoded, matches no rule.
// A location that is a path starts with "/" and never with "//" or "/\",
// so no browser reads it as another host. ok is false when none matches.
func (s *Site) RedirectFor(name, path string) (location string, status int, ok bool) {
	if len(s.Redirects) == 0 {
		return "", 0, false
	}
	name, ascii := FoldName(name)
	if !ascii {
		return "", 0, false
	}
	nh := nameHash(s.Site, name)
	for _, r := range s.Redirects {
		if r.Name != nil && *r.Name != nh {
			continue
		}
		below := strings.HasSuffix(r.Prefix, "/") && strings.HasPrefix(path, r.Prefix)
		if path != r.Prefix && !below {
			continue
		}
		loc := r.Target
		if strings.HasSuffix(r.Prefix, "/") && strings.HasSuffix(r.Target, "/") {
			tail, ok := escapeTail(path[len(r.Prefix):])
			if !ok {
				return "", 0, false
			}
			loc += tail
		}
		if !safeLocation(loc) {
			return "", 0, false
		}
		return loc, r.Status, true
	}
	return "", 0, false
}

// escapeTail percent-encodes an escaped path's tail for a Location header:
// a byte outside the URL path characters becomes %XX, and a "%" that does
// not start an escape becomes %25, so a tail already encoded is kept as it
// is. ok is false when the tail holds a backslash, raw or as %5C.
func escapeTail(tail string) (string, bool) {
	if strings.IndexByte(tail, '\\') >= 0 {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		switch {
		case c == '%' && i+2 < len(tail) && ishex(tail[i+1]) && ishex(tail[i+2]):
			if v := unhex(tail[i+1])<<4 | unhex(tail[i+2]); v == '\\' {
				return "", false
			}
			b.WriteString(tail[i : i+3])
			i += 2
		case pathByte(c):
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String(), true
}

// pathByte is a byte a URL path carries as it is (RFC 3986 pchar and "/").
func pathByte(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte("-._~!$&'()*+,;=:@/", c) >= 0
}

func ishex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// safeLocation holds a redirect's location to a path on this site or an
// https URL: a path starts with "/" and not with "//" or "/\\", and the
// whole is one line of printable ASCII.
func safeLocation(loc string) bool {
	if !lineSafe(loc) || strings.IndexByte(loc, '\\') >= 0 {
		return false
	}
	if strings.HasPrefix(loc, "/") {
		return !strings.HasPrefix(loc, "//") && !strings.HasPrefix(loc, "/\\")
	}
	return strings.HasPrefix(loc, "https://")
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
	if prev.Version == 2 && next.Version != 2 {
		return false // a chain never goes back to listing its names
	}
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
