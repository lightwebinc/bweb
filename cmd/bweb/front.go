package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lightwebinc/bweb/front"
	"github.com/lightwebinc/bweb/internal/web"
)

const frontUsage = `bweb front: the fixed front (docs/front.md)

  bweb front digest                 the SHA-256 of each fixed front file of this release
  bweb front print caddy|nginx      the fixed file itself
  bweb front names -config FILE     the names this node binds by its configuration, one a line
                                    (an NGINX operator's ACME client obtains certificates for them)
  bweb front check -name NAME [-front https://NAME] [-http http://NAME] [-dial IP]
                   [-bweb http://127.0.0.1:8480] [-path P]... [-insecure] [-textfile FILE]
                                    the same requests through the front and straight to bweb,
                                    compared; exit 1 on a difference. -textfile writes
                                    bweb_front_check_differences for node_exporter's textfile collector`

// paths is a repeatable -path.
type paths []string

func (p *paths) String() string     { return strings.Join(*p, ",") }
func (p *paths) Set(v string) error { *p = append(*p, v); return nil }

func frontCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 {
		return errors.New(frontUsage)
	}
	switch args[1] {
	case "digest":
		for _, f := range front.Files {
			_, _ = fmt.Fprintf(out, "%s  %s\n", front.Digest(f.Body), f.Name)
		}
		return nil
	case "print":
		if len(args) != 3 {
			return errors.New(frontUsage)
		}
		switch args[2] {
		case "caddy":
			_, err := out.Write(front.Caddy)
			return err
		case "nginx":
			_, err := out.Write(front.NGINX)
			return err
		}
		return errors.New(frontUsage)
	case "names":
		fs := flag.NewFlagSet("front names", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		cfgPath := fs.String("config", "bweb.json", "the configuration file")
		if err := fs.Parse(args[2:]); err != nil {
			return fmt.Errorf("%w\n%s", err, frontUsage)
		}
		cfg, err := web.LoadConfig(*cfgPath)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		var names []string
		for _, s := range cfg.Sites {
			if !s.Public && s.Bucket != "" {
				continue
			}
			for _, h := range s.Hosts {
				if !seen[h] {
					seen[h] = true
					names = append(names, h)
				}
			}
		}
		sort.Strings(names)
		for _, n := range names {
			_, _ = fmt.Fprintln(out, n)
		}
		return nil
	case "check":
		fs := flag.NewFlagSet("front check", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var c front.Check
		var ps paths
		fs.StringVar(&c.Name, "name", "", "the host name to ask for")
		fs.StringVar(&c.Front, "front", "", "the front's https origin (default https://NAME)")
		fs.StringVar(&c.HTTP, "http", "", "the front's port 80 origin, to check its redirect (default http://NAME; - to skip)")
		fs.StringVar(&c.Dial, "dial", "", "the front's IP address, whatever NAME resolves to")
		fs.StringVar(&c.Bweb, "bweb", "http://127.0.0.1:8480", "bweb's own origin")
		fs.BoolVar(&c.Insecure, "insecure", false, "do not verify the front's certificate (a lab authority)")
		fs.Var(&ps, "path", "a path to compare (repeatable; default /)")
		textfile := fs.String("textfile", "", "write the result as Prometheus text to this file")
		if err := fs.Parse(args[2:]); err != nil {
			return fmt.Errorf("%w\n%s", err, frontUsage)
		}
		if c.Name == "" {
			return errors.New("front check needs -name\n" + frontUsage)
		}
		if c.Front == "" {
			c.Front = "https://" + c.Name
		}
		switch c.HTTP {
		case "":
			c.HTTP = "http://" + c.Name
		case "-":
			c.HTTP = ""
		}
		c.Paths = ps
		diffs, err := c.Run(ctx)
		if err != nil {
			return err
		}
		for _, d := range diffs {
			_, _ = fmt.Fprintln(out, "DIFF", d)
		}
		if *textfile != "" {
			if err := writeTextfile(*textfile, c.Name, len(diffs)); err != nil {
				return err
			}
		}
		if len(diffs) > 0 {
			return fmt.Errorf("front check: %d differences between the front and bweb for %s", len(diffs), c.Name)
		}
		_, _ = fmt.Fprintf(out, "PASS the front answers %s as bweb does\n", c.Name)
		return nil
	}
	return errors.New(frontUsage)
}

// writeTextfile writes the check's result for node_exporter's textfile
// collector, by a rename so a scrape never reads half a file.
func writeTextfile(path, name string, diffs int) error {
	body := fmt.Sprintf("# HELP bweb_front_check_differences Differences between the front's answers and bweb's at the last check.\n"+
		"# TYPE bweb_front_check_differences gauge\nbweb_front_check_differences{name=%q} %d\n"+
		"# HELP bweb_front_check_timestamp_seconds When the last check ran.\n"+
		"# TYPE bweb_front_check_timestamp_seconds gauge\nbweb_front_check_timestamp_seconds{name=%q} %d\n",
		name, diffs, name, time.Now().Unix())
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bweb-front-check-*")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(body); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // a metrics file node_exporter reads
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
