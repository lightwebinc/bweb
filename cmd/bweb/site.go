package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lightwebinc/bweb/siterec"

	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
)

const siteUsage = `bweb site mint -config FILE -bucket NAME -bucket-id HEX -hosts a.example,b.example [settings]
                                  start a site and mint its first token: the last line printed is its id
bweb site update -config FILE -site ID [settings]
                                  mint the site's next token; a setting not given keeps its value
bweb site publish -config FILE [-site ID]
                                  finish what a stopped command left, and send the latest token
                                  to the engines that have not taken it
bweb site show -config FILE [-site ID]
                                  the sites held, or one site's chain and settings
bweb site anchor -config FILE -site ID [-dry-run]
                                  anchor the site's bucket, applying a delegate's entries only
                                  while publisher.org's borg organization allows it
                                  bweb/write/<site>; the others are held (bstore anchor
                                  -only-writer) and every signed receipt is kept

settings: -index index.html  -error 404.html  -public=true  -headers rules.json  -redirects redirects.json
          rules.json is header rules in the form of the server's configuration:
          [{"prefix": "/assets/", "set": {"Cache-Control": "max-age=3600"}}]
          A record is stricter than a node's own file: it also refuses Content-Type
          and Last-Modified, and a prefix starts with /

The configuration's publisher block names the wallet (bweb address -publisher, bweb fund
-publisher), the bucket owner's identity and the engines.`

// siteCmd runs bweb site.
func siteCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 || args[1] == "help" || args[1] == "-h" {
		_, _ = fmt.Fprintln(out, siteUsage)
		return nil
	}
	cmd := args[1]
	fs := flag.NewFlagSet("site "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "the configuration file")
	site := fs.String("site", "", "the site id")
	bucket := fs.String("bucket", "", "the bstore bucket's name")
	bucketID := fs.String("bucket-id", "", "the bucket's id, hex")
	hosts := fs.String("hosts", "", "the names the site answers to, comma separated")
	index := fs.String("index", "index.html", "the index document")
	errDoc := fs.String("error", "", "the error document's key")
	public := fs.Bool("public", true, "whether the site is served")
	headers := fs.String("headers", "", "a JSON file of header rules")
	redirects := fs.String("redirects", "", "a JSON file of redirect rules: [{\"name\": \"old.example.com\", \"prefix\": \"/\", \"target\": \"https://www.example.com/\", \"status\": 301}]")
	dry := fs.Bool("dry-run", false, "anchor: plan and report, mint nothing")
	lease := leaseFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return fmt.Errorf("%w\n%s", err, siteUsage)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), siteUsage)
	}
	switch cmd {
	case "mint", "update", "publish", "show", "anchor":
	default:
		return fmt.Errorf("unknown command site %s\n%s", cmd, siteUsage)
	}
	if *cfgPath == "" {
		return fmt.Errorf("site %s needs -config\n%s", cmd, siteUsage)
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Publisher.Data == "" {
		return errors.New("the configuration has no publisher block (publisher.data)")
	}
	lease(&cfg.Publisher.HostConfig)
	h, err := host.OpenPublisher(cfg.Publisher)
	if err != nil {
		return err
	}
	defer h.Close()
	p, err := host.NewPublisher(ctx, h, cfg.Publisher)
	if err != nil {
		return err
	}
	p.Logf = func(f string, a ...any) { _, _ = fmt.Fprintf(out, f+"\n", a...) }
	if cmd == "anchor" {
		return siteAnchor(ctx, cfg, h, p, *site, *dry, out)
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	// apply lays the flags given over s.
	apply := func(s *host.Settings) error {
		if set["bucket"] {
			s.Bucket = *bucket
		}
		if set["bucket-id"] {
			s.BucketID = strings.ToLower(*bucketID)
		}
		if set["hosts"] {
			s.Hosts = nil
			for _, name := range strings.Split(*hosts, ",") {
				if name = strings.TrimSpace(name); name != "" {
					s.Hosts = append(s.Hosts, name)
				}
			}
		}
		if set["index"] || s.Index == "" {
			s.Index = *index
		}
		if set["error"] {
			s.Error = *errDoc
		}
		if set["public"] {
			s.Public = *public
		}
		if set["redirects"] {
			raw, err := os.ReadFile(*redirects)
			if err != nil {
				return err
			}
			s.Redirects = nil
			if err := json.Unmarshal(raw, &s.Redirects); err != nil {
				return fmt.Errorf("%s: %w", *redirects, err)
			}
		}
		if set["headers"] {
			raw, err := os.ReadFile(*headers)
			if err != nil {
				return err
			}
			s.Headers = nil
			if err := json.Unmarshal(raw, &s.Headers); err != nil {
				return fmt.Errorf("%s: %w", *headers, err)
			}
		}
		return nil
	}
	switch cmd {
	case "mint":
		if *site != "" {
			return errors.New("site mint takes no -site: the id comes from the chain")
		}
		s := host.Settings{Public: true}
		if err := apply(&s); err != nil {
			return err
		}
		if s.Bucket == "" || s.BucketID == "" || len(s.Hosts) == 0 {
			return errors.New("site mint needs -bucket, -bucket-id and -hosts")
		}
		id, err := p.Mint(ctx, s)
		if id != "" {
			_, _ = fmt.Fprintln(out, "site", id)
		}
		return err
	case "update":
		st, ok := p.Site(*site)
		if !ok {
			return fmt.Errorf("no site %q held (bweb site show lists them)", *site)
		}
		// The newest settings asked for: a change still on its way is
		// what the next one builds on, or it would be undone.
		cur := st.Settings
		if st.NextSettings != nil {
			cur = st.NextSettings
		}
		if st.Want != nil {
			cur = st.Want
		}
		if set["bucket"] || set["bucket-id"] {
			return errors.New("a site keeps its bucket: -bucket and -bucket-id are for site mint")
		}
		if cur == nil {
			return fmt.Errorf("site %s has no token yet: bweb site publish finishes its mint", *site)
		}
		s := *cur
		s.Hosts = append([]string(nil), cur.Hosts...)
		if err := apply(&s); err != nil {
			return err
		}
		return p.Update(ctx, *site, s)
	case "publish":
		ids := p.Sites()
		if *site != "" {
			ids = []string{*site}
		}
		var failed []string
		for _, id := range ids {
			if err := p.Advance(ctx, id); err != nil {
				failed = append(failed, fmt.Sprintf("site %s: %v", id, err))
			}
		}
		if len(failed) > 0 {
			return errors.New(strings.Join(failed, "\n"))
		}
		return nil
	}
	// show
	if *site == "" {
		for _, id := range p.Sites() {
			st, _ := p.Site(id)
			_, _ = fmt.Fprintln(out, id, describe(&st))
		}
		return nil
	}
	st, ok := p.Site(*site)
	if !ok {
		return fmt.Errorf("no site %q held", *site)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	topic := ""
	if id, ok := siterec.ParseSiteID(*site); ok {
		topic = siterec.Topic(id)
	}
	view := map[string]any{"site": *site, "topic": topic, "state": describe(&st), "seq": st.Seq,
		"settings": st.Settings, "chain_output": st.Tree.Txid, "engines_holding_it": st.Taken}
	if st.Token != nil {
		view["token"] = st.Token.Txid
	}
	if st.Next != nil {
		view["unmined_token"] = st.Next.Txid
	}
	return enc.Encode(view)
}

func describe(st *host.SiteState) string {
	switch {
	case st.Tree.BumpHex == "":
		return "its chain output is not mined yet"
	case st.Next != nil:
		return fmt.Sprintf("a token after seq %d is not mined yet", st.Seq)
	case st.Token == nil:
		return "no token yet"
	default:
		return fmt.Sprintf("seq %d, held by %d engine(s)", st.Seq, len(st.Taken))
	}
}
