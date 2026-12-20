// Package siterec is bweb's record codec: the four records a site's topic
// carries (docs/spec.md). Each is a canonical CBOR map with unsigned-integer
// keys, key 0 its four-byte magic, read with bcommon's record rules: a record
// is refused for the first rule it breaks, in key order, and keys above the
// last one a version defines are preserved verbatim.
//
// | Record                | Magic      | Carried as                                   |
// | Site                  | "bws" 0x01 | a mined chain token under the bucket owner   |
// | Terms                 | "bwt" 0x01 | a mined record beside a hosting output       |
// | Advertisement         | "bwa" 0x01 | a mined PushDrop, one per host and site      |
// | Outcome               | "bwo" 0x01 | an unmined carrier, by whoever audited       |
package siterec

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bcommon/record"
	"github.com/lightwebinc/bstore/storerec"
)

// The records' magics: four bytes, the last the version.
var (
	MagicSite          = []byte("bws\x01")
	MagicSite2         = []byte("bws\x02") // the site record's version 2: name hashes, redirect rules
	MagicTerms         = []byte("bwt\x01")
	MagicAdvertisement = []byte("bwa\x01")
	MagicOutcome       = []byte("bwo\x01")
)

// Bounds on what a record carries.
const (
	MaxRecord    = 16 << 10 // any record, encoded
	MaxHosts     = 16       // host names a site answers to
	MaxRules     = 32       // header rules a site sets
	MaxRuleSets  = 8        // headers one rule sets
	MaxRedirects = 32       // redirect rules a site sets
	MaxURL       = 512
	MaxHeader    = 1024 // a header rule's value
	MaxSafe      = 1<<53 - 1
)

// Refusals beyond bcommon's record ones. Reason gives each a fixed label.
var (
	ErrHost     = errors.New("siterec: a host name is not a lower-case DNS name")
	ErrHosts    = errors.New("siterec: host names are missing, over the bound, or not distinct and ascending")
	ErrIndex    = errors.New("siterec: the index document is not a file name")
	ErrKey      = errors.New("siterec: not an object key")
	ErrRule     = errors.New("siterec: a header rule is malformed or sets a header that describes the bytes")
	ErrBucket   = errors.New("siterec: not a bstore bucket name")
	ErrOwner    = errors.New("siterec: not a canonical compressed public key, or the anyone key")
	ErrRace     = errors.New("siterec: the race's t, K and checkC are out of order")
	ErrURL      = errors.New("siterec: not an http or https URL")
	ErrLocation = errors.New("siterec: not an IATA Location, ISO 3166 country or subdivision")
	ErrCount    = errors.New("siterec: more samples passed than were taken")
	ErrRedirect = errors.New("siterec: a redirect rule is malformed")
	ErrVersion  = errors.New("siterec: a site record's fields do not match its version")
)

// reasons labels this package's refusals, in the order Reason tries them.
var reasons = []struct {
	err error
	s   string
}{
	{ErrHost, "host"}, {ErrHosts, "hosts"}, {ErrIndex, "index"}, {ErrKey, "key"},
	{ErrRule, "rule"}, {ErrBucket, "bucket"}, {ErrOwner, "owner"}, {ErrRace, "race"},
	{ErrURL, "url"}, {ErrLocation, "location"}, {ErrCount, "count"}, {ErrRedirect, "redirect"}, {ErrVersion, "version"},
	{ErrShape, "shape"}, {ErrBEEF, "beef"}, {ErrMineable, "mineable"}, {ErrUnlock, "unlock"}, {ErrLock, "lock"},
	{ErrFieldSig, "signature"}, {ErrFunding, "funding"}, {ErrUnmined, "unmined"}, {ErrTokenInput, "token-input"},
	{ErrSiteID, "site-id"}, {ErrSite, "site"}, {ErrHosting, "hosting"}, {ErrTooMany, "too-many"},
	{ErrNotBweb, "not-bweb"}, {ErrHostConfig, "host-config"},
}

// Reasons are every label Reason gives but "other": bcommon's record
// labels, then this package's. A host presets a counter for each.
func Reasons() []string {
	out := []string{"too-large", "cbor", "key-type", "magic", "missing", "type", "range", "list"}
	for _, r := range reasons {
		out = append(out, r.s)
	}
	return out
}

// Reason is the fixed label of a refusal: bcommon's record labels, then
// this package's, else "other".
func Reason(err error) string {
	if s, ok := record.Reason(err); ok {
		return s
	}
	for _, e := range reasons {
		if errors.Is(err, e.err) {
			return e.s
		}
	}
	return "other"
}

func fieldErr(base error, k uint64) error { return fmt.Errorf("%w: key %d", base, k) }

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidHost reports a lower-case DNS host name: at least two labels, each a
// letter-digit-hyphen label, 253 bytes at most, and a last label that is not
// all digits (so an IPv4 address is never a host name).
func ValidHost(h string) bool {
	if len(h) == 0 || len(h) > 253 || strings.HasSuffix(h, ".") {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !hostLabel.MatchString(l) {
			return false
		}
	}
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

// ValidKey reports an object key a site may name: a bstore object key (1 to
// 1,024 bytes, one line: no control character, U+2028 or U+2029) with no
// leading slash and no empty, "." or ".." segment.
func ValidKey(k string) bool {
	if storerec.CheckObjectKey(k) != nil || strings.HasPrefix(k, "/") {
		return false
	}
	for _, seg := range strings.Split(k, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Settable reports whether a header rule may set name: never the headers
// that describe the bytes, which are the store's and proven.
func Settable(name string) bool {
	switch strings.ToLower(name) {
	case "content-length", "content-range", "content-type", "etag", "accept-ranges", "last-modified",
		"transfer-encoding", "connection", "date", "":
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func b32(x [32]byte) []byte { return append([]byte(nil), x[:]...) }

// readKey33 is bstore's key rule: a canonical compressed point that is not
// the anyone key.
func readKey33(f *record.Fields, k uint64) ([]byte, error) {
	b, err := f.Bytes(k)
	if err != nil {
		return nil, err
	}
	if _, err := storerec.CheckKey(b); err != nil {
		return nil, fieldErr(ErrOwner, k)
	}
	return b, nil
}

func read32(f *record.Fields, k uint64) ([32]byte, error) {
	b, err := f.BytesN(k, 32)
	if err != nil {
		return [32]byte{}, err
	}
	return [32]byte(b), nil
}

func encode(m cbor.Map, extra cbor.Map) ([]byte, error) { return record.Encode(m, extra, MaxRecord) }
