package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lightwebinc/bweb/internal/check"
	"github.com/lightwebinc/bweb/internal/host"
)

// whoisCmd runs bweb whois.
func whoisCmd(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("whois", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	engine := fs.String("engine", "", "an engine that carries the site's records")
	asJSON := fs.Bool("json", false, "print JSON")
	var pins paths
	fs.Var(&pins, "pin", "a TLS key the server may present: SHA-256 of its SubjectPublicKeyInfo, 64 hex digits (repeatable; the host record's key 10)")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
		return fmt.Errorf("whois takes one URL\n%s", hostUsage)
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if len(pins) > 0 {
		pc, err := pinnedTLS(pins)
		if err != nil {
			return err
		}
		client.Transport = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: pc}
	}
	w, err := host.LookupURL(ctx, client, *engine, fs.Arg(0))
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(w)
	}
	line := func(k, v string) {
		if v != "" {
			_, _ = fmt.Fprintf(out, "%-8s %s\n", k, v)
		}
	}
	line("url", w.URL)
	if w.Status != 0 {
		line("status", fmt.Sprint(w.Status))
	}
	line("site", w.Site)
	line("sha256", w.SHA256)
	line("root", w.Root)
	line("owner", w.Owner)
	if w.Bucket != "" {
		line("bucket", fmt.Sprintf("%s, token %s (seq %d)", w.Bucket, w.Token, w.Seq))
		named := "does not name"
		if w.Named {
			named = "names"
		}
		hosts := strings.Join(w.Hosts, ", ")
		if w.NameHashes > 0 {
			hosts = fmt.Sprintf("%d names by hash", w.NameHashes)
		}
		line("hosts", fmt.Sprintf("%s (the record %s %s)", hosts, named, w.Host))
	}
	for _, r := range w.Races {
		line("race", fmt.Sprintf("%s: %d satoshis to %d servers, a term of %d s, hosting output %s", r.Terms, r.Satoshis, r.K, r.Term, r.Hosting))
	}
	for _, s := range w.Servers {
		line("server", fmt.Sprintf("%s at %s (%s, %s), until %s", s.Host, s.URL, s.Location, s.Country, time.Unix(int64(s.Expiry), 0).UTC().Format(time.RFC3339))) //nolint:gosec // an expiry in Unix seconds
	}
	line("deny", strings.Join(w.Deny, "  "))
	for _, n := range w.Notes {
		line("note", n)
	}
	return nil
}

// pinnedTLS trusts no certificate authority: the connection holds only
// when the server's key hashes to one of pins (DANE-EE, as a TLSA 3 1 1
// record states it). The certificate's names and dates are not read.
func pinnedTLS(pins []string) (*tls.Config, error) {
	want := map[string]bool{}
	for _, p := range pins {
		p = strings.ToLower(p)
		if b, err := hex.DecodeString(p); err != nil || len(b) != 32 {
			return nil, fmt.Errorf("-pin %q is not 64 hex digits", p)
		}
		want[p] = true
	}
	return &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection checks the key against the pins
		MinVersion:         tls.VersionTLS12,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("tls key: no certificate")
			}
			h := check.SPKIHash(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if !want[h] {
				return fmt.Errorf("tls key %s is not among the pins", h)
			}
			return nil
		},
	}, nil
}
