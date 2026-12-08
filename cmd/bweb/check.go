package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/lightwebinc/bcommon/headers"
	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/internal/check"
	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

const checkUsage = `bweb check -config FILE
                                  the loopback checker (docs/check.md): answers, on check.listen,
                                  whether servers serve a site, for a renderer on this node.
                                  GET /v1/check?site=ID&addr=IP...&port=N[&fresh=1]
                                  GET /v1/advertised?site=ID[&fresh=1]`

// checkCmd runs bweb check until ctx ends.
func checkCmd(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "the configuration file")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(out, checkUsage)
			return nil
		}
		return fmt.Errorf("%w\n%s", err, checkUsage)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), checkUsage)
	}
	if *cfgPath == "" {
		return fmt.Errorf("check needs -config\n%s", checkUsage)
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	k := cfg.Check
	if k.Listen == "" {
		return errors.New("the configuration has no check block (check.listen)")
	}
	store, err := web.NewS3Store(cfg.Store)
	if err != nil {
		return err
	}
	hs, _ := k.HeadersSpec()
	hc, err := headers.NewSource(hs)
	if err != nil {
		return fmt.Errorf("check: headers: %w", err)
	}
	engine := cfg.Engine.URL
	c := &check.Checker{
		Ref:     store,
		Headers: hc,
		Lookup: func(ctx context.Context, query map[string]string) ([]lookup.Output, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			answers, err := lookup.Query(ctx, nil, engine, lookup.Question{Service: siterec.LookupService, Query: query})
			if err != nil {
				return nil, err
			}
			if len(answers) == 0 {
				return nil, errors.New("no answer")
			}
			return answers[0].Answer.Outputs, nil
		},
		Token:      k.Token(),
		Engine:     engine,
		CacheTTL:   time.Duration(k.CacheSeconds) * time.Second,
		MaxChecks:  k.MaxChecks,
		MaxAddrs:   k.MaxAddrs,
		MaxServers: k.MaxServers,
		Samples:    k.Samples,
		FirstByte:  time.Duration(k.FirstByteMS) * time.Millisecond,
		Private:    k.PrivateNets(),
		Logf:       log.Printf,
	}
	if cfg.Engine.AskTopics {
		c.AskTTL = time.Duration(cfg.Engine.AskTTLSeconds) * time.Second
	}
	if cfg.MetricsListen != "" {
		m := web.NewMetrics(version)
		store.Instrument(m)
		c.Metrics = check.NewMetrics(m.Registerer())
		mux := http.NewServeMux()
		mux.Handle("/metrics", m.Handler())
		go side("metrics", cfg.MetricsListen, mux)
	}
	l, err := check.Listen(k.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: c.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	go c.Run(ctx)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("bweb %s check on %s: engine %s, store %s, headers %s", version, l.Addr(), engine, cfg.Store.Endpoint, hs)
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
