package web

import (
	"github.com/lightwebinc/bcommon/denylist"
)

// Deny is what a server refuses to serve: a site by its identifier, every
// site of an owner key, a host name, an object by its closure root or by
// its content hash. It is the host's deny file (bcommon's denylist), which
// a storage provider and a zone renderer on the same host read too: one
// entry a line, "site:<id>", "owner:<key>", "host:<name>", "root:<hex>" or
// "sha256:<hex>", or any of them hashed, "h:<SHA-256 of the entry>", so a
// list of the worst content can be shared without being a directory of it.
// Blank lines and anything after a # are skipped; "key:" is "owner:" by its
// other name; another reader's kinds ("origin:", "domain:") are passed
// over; a line that is no entry
// is a problem the server logs. The file is read again when it changes,
// and one that cannot be read leaves the last list in force.
type Deny = denylist.List

// denyKinds are the kinds a web node acts on.
var denyKinds = []string{"site", "owner", "host", "root", "sha256", "h"}

// OpenDeny reads a deny list; an empty path is a list that denies nothing.
func OpenDeny(path string) (*Deny, error) {
	return denylist.Open(path, denylist.Options{Acts: denyKinds})
}

// refuses reports what of a site a request reaches is on the list, before
// the store is asked: the site, its owner, or the name it was asked by.
// It answers the kind that matched, or "".
func refuses(d *Deny, site *Site, host string) string {
	switch {
	case d.Has("site", site.ID):
		return "site"
	case d.Has("owner", site.Owner):
		return "owner"
	case d.Has("host", host):
		return "host"
	}
	return ""
}
