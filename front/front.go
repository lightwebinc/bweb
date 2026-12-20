// Package front holds bweb's fixed front files and the check that a front
// keeps their contract (docs/front.md).
//
// A front is the TLS server in front of bweb. Its file is fixed for a
// release: the same bytes on every operator, nothing in it about any one
// site, its SHA-256 printed by `bweb front digest`. bweb chooses the site by
// Host, redirects and header rules come from the site record, and a
// certificate is asked for a name only when bweb's gate allows it. What is
// the operator's own (addresses, certificate authority and account, cache,
// logs) is a short include beside it.
package front

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

// Caddy is the fixed Caddy file.
//
//go:embed Caddyfile
var Caddy []byte

// NGINX is the fixed NGINX file, an http-context include.
//
//go:embed nginx.conf
var NGINX []byte

// Files are the fixed files by name, in the order Digest prints them.
var Files = []struct {
	Name string
	Body []byte
}{{"Caddyfile", Caddy}, {"nginx.conf", NGINX}}

// Digest is a file's SHA-256, lower-case hex.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Added are the response headers a front may add to bweb's answer (the
// contract's line 3), lower case. Date and Content-Length are a server's
// own framing and are not compared.
var Added = map[string]bool{"alt-svc": true, "server": true, "vary": true, "content-encoding": true}

// framing are headers no comparison reads: they describe the connection or
// the encoding of one answer, not the site.
var framing = map[string]bool{"date": true, "content-length": true, "connection": true, "keep-alive": true,
	"transfer-encoding": true, "content-encoding": true, "vary": true, "alt-svc": true, "server": true}
