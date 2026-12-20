package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lightwebinc/bweb/internal/host"
)

// whoisCmd runs bweb whois.
func whoisCmd(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("whois", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	engine := fs.String("engine", "", "an engine that carries the site's records")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
		return fmt.Errorf("whois takes one URL\n%s", hostUsage)
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
