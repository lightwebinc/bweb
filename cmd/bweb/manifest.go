package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/lightwebinc/bweb/manifest"
)

const manifestUsage = `bweb manifest: /manifest.json from the domain's bindings (docs/manifest.md)

  bweb manifest write -bindings FILE -name NAME [-base FILE] [-out FILE]
        the manifest whose metanet.overlays and metanet.trust are the _overlay and
        _trust TXT records in FILE (as bdns prints them), each at NAME; -base
        keeps another manifest's other members. Store it as the site's manifest.json
  bweb manifest check -bindings FILE -name NAME (-file FILE | -url URL [-pin HASH]...)
        exit 1 unless the stored or served manifest says what the bindings say`

func manifestCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 || args[1] != "write" && args[1] != "check" {
		return errors.New(manifestUsage)
	}
	fs := flag.NewFlagSet("manifest "+args[1], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bindings := fs.String("bindings", "", "a file of binding texts (- for standard input)")
	name := fs.String("name", "", "the domain the manifest is served at; bindings that name an owner must stand at it")
	base := fs.String("base", "", "write: a manifest whose other members are kept")
	outPath := fs.String("out", "", "write: the file to write (default standard output)")
	file := fs.String("file", "", "check: a stored manifest")
	u := fs.String("url", "", "check: a served manifest, https://NAME/manifest.json")
	var pins paths
	fs.Var(&pins, "pin", "check: the server's TLS key must hash to a pin (repeatable)")
	if err := fs.Parse(args[2:]); err != nil {
		return fmt.Errorf("%w\n%s", err, manifestUsage)
	}
	if *bindings == "" || *name == "" {
		return errors.New("manifest needs -bindings and -name\n" + manifestUsage)
	}
	var in io.Reader = os.Stdin
	if *bindings != "-" {
		f, err := os.Open(*bindings)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	m, err := manifest.Read(in, *name)
	if err != nil {
		return err
	}
	if args[1] == "write" {
		var b []byte
		if *base != "" {
			if b, err = os.ReadFile(*base); err != nil {
				return err
			}
		}
		doc, err := manifest.Write(b, m)
		if err != nil {
			return err
		}
		if *outPath == "" {
			_, err = out.Write(doc)
			return err
		}
		return writeAtomic(*outPath, doc)
	}
	var stored []byte
	switch {
	case *file != "" && *u == "":
		if stored, err = os.ReadFile(*file); err != nil {
			return err
		}
	case *u != "" && *file == "":
		cl := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if len(pins) > 0 {
			pc, err := pinnedTLS(pins)
			if err != nil {
				return err
			}
			cl.Transport = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: pc}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, *u, nil)
		if err != nil {
			return err
		}
		resp, err := cl.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		switch resp.StatusCode {
		case http.StatusOK:
			if stored, err = io.ReadAll(io.LimitReader(resp.Body, manifest.MaxManifest+1)); err != nil {
				return err
			}
		case http.StatusNotFound:
		default:
			return fmt.Errorf("%s answered %s", *u, resp.Status)
		}
	default:
		return errors.New("manifest check takes one of -file and -url\n" + manifestUsage)
	}
	if err := manifest.Check(stored, m); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "PASS the manifest says what the bindings say")
	return nil
}

// writeAtomic writes b to path whole or not at all: a temporary file in
// the same directory, mode 0644 (a public document), renamed over path.
func writeAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bweb-manifest-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // a public document
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
