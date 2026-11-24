package siterec

import (
	"net/netip"
	"regexp"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bcommon/record"
)

// The serving advertisement's keys (docs/spec.md section 4). It is the
// payload of a mined PushDrop signed by the host's key: one per host and
// site, canceled by spending, renewed by a successor that spends it.
const (
	AKMagic       = 0
	AKHost        = 1 // the host's identity key, 33 bytes
	AKSite        = 2 // the site, 32 bytes
	AKURL         = 3 // where it serves: the scheme, the address and the port; no path
	AKLocation    = 4 // an IATA metro code, three upper-case letters
	AKCountry     = 5 // ISO 3166-1 alpha-2
	AKSubdivision = 6 // ISO 3166-2 (e.g. "US-CA"), or "" when not given
	AKExpiry      = 7 // Unix seconds after which it is not a candidate
	AKCertificate = 8 // reserved for an address certificate; empty
	AKLast        = AKCertificate
)

// Advertisement is a host's claim that it serves a site at an address.
type Advertisement struct {
	Host        []byte
	Site        [32]byte
	URL         string
	Location    string
	Country     string
	Subdivision string
	Expiry      uint64
	Certificate []byte
	Extra       cbor.Map
}

var (
	iata        = regexp.MustCompile(`^[A-Z]{3}$`)
	country     = regexp.MustCompile(`^[A-Z]{2}$`)
	subdivision = regexp.MustCompile(`^[A-Z]{2}-[A-Z0-9]{1,3}$`)
)

// ValidServeURL reports an origin a host may serve a site at, in its one
// canonical spelling: "http://" or "https://", then a host, then optionally
// ":" and a port from 1 to 65535 without leading zeros, and nothing else (no
// user information, path, trailing "/", query or fragment). The host is a
// lower-case DNS name (ValidHost), a dotted IPv4 address, or an IPv6 address
// in brackets, in its shortest lower-case form, with no zone.
func ValidServeURL(s string) bool {
	if len(s) == 0 || len(s) > MaxURL {
		return false
	}
	var rest string
	switch {
	case strings.HasPrefix(s, "https://"):
		rest = s[len("https://"):]
	case strings.HasPrefix(s, "http://"):
		rest = s[len("http://"):]
	default:
		return false
	}
	for i := 0; i < len(rest); i++ {
		if c := rest[i]; c < 0x21 || c > 0x7e || strings.IndexByte("/?#@\\%", c) >= 0 {
			return false
		}
	}
	host, port := rest, ""
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return false
		}
		host, rest = rest[1:end], rest[end+1:]
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Is4In6() || ip.Zone() != "" || ip.String() != host {
			return false
		}
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return false
			}
			port = rest[1:]
			if !validPort(port) {
				return false
			}
		}
		return true
	}
	if i := strings.LastIndexByte(rest, ':'); i >= 0 {
		host, port = rest[:i], rest[i+1:]
		if !validPort(port) {
			return false
		}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Is4() && ip.String() == host
	}
	return ValidHost(host)
}

func validPort(p string) bool {
	if p == "" || len(p) > 5 || p[0] == '0' {
		return false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
		n = n*10 + int(p[i]-'0')
	}
	return n >= 1 && n <= 65535
}

func (a *Advertisement) fields() cbor.Map {
	return cbor.Map{
		{Key: uint64(AKMagic), Val: MagicAdvertisement},
		{Key: uint64(AKHost), Val: append([]byte(nil), a.Host...)},
		{Key: uint64(AKSite), Val: b32(a.Site)},
		{Key: uint64(AKURL), Val: a.URL},
		{Key: uint64(AKLocation), Val: a.Location},
		{Key: uint64(AKCountry), Val: a.Country},
		{Key: uint64(AKSubdivision), Val: a.Subdivision},
		{Key: uint64(AKExpiry), Val: a.Expiry},
		{Key: uint64(AKCertificate), Val: append([]byte{}, a.Certificate...)},
	}
}

// Encode writes the payload canonically, refusing what DecodeAdvertisement
// refuses.
func (a *Advertisement) Encode() ([]byte, error) {
	out, err := encode(a.fields(), a.Extra)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeAdvertisement(out); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeAdvertisement reads an advertisement's payload, key by key. A
// subdivision, when given, is in the advertised country.
func DecodeAdvertisement(raw []byte) (*Advertisement, error) {
	f, err := record.Decode(raw, MaxRecord, AKLast, MagicAdvertisement)
	if err != nil {
		return nil, err
	}
	a := &Advertisement{Extra: f.Extra}
	if a.Host, err = readKey33(f, AKHost); err != nil {
		return nil, err
	}
	if a.Site, err = read32(f, AKSite); err != nil {
		return nil, err
	}
	if a.URL, err = f.Text(AKURL); err != nil {
		return nil, err
	}
	if !ValidServeURL(a.URL) {
		return nil, fieldErr(ErrURL, AKURL)
	}
	if a.Location, err = f.Text(AKLocation); err != nil {
		return nil, err
	}
	if !iata.MatchString(a.Location) {
		return nil, fieldErr(ErrLocation, AKLocation)
	}
	if a.Country, err = f.Text(AKCountry); err != nil {
		return nil, err
	}
	if !country.MatchString(a.Country) {
		return nil, fieldErr(ErrLocation, AKCountry)
	}
	if a.Subdivision, err = f.Text(AKSubdivision); err != nil {
		return nil, err
	}
	if a.Subdivision != "" && (!subdivision.MatchString(a.Subdivision) || !strings.HasPrefix(a.Subdivision, a.Country+"-")) {
		return nil, fieldErr(ErrLocation, AKSubdivision)
	}
	if a.Expiry, err = f.Uint(AKExpiry, 1, MaxSafe); err != nil {
		return nil, err
	}
	if a.Certificate, err = f.BytesRange(AKCertificate, 0, 0); err != nil {
		return nil, err
	}
	return a, nil
}
