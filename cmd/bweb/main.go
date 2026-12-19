// Command bweb serves websites kept in bstore buckets over plain HTTP.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
)

var version = "dev"

func main() { os.Exit(serve()) }

// side serves a listener that is not for readers. One that cannot listen
// is logged and the server goes on: a reader's site does not depend on it.
func side(name, addr string, h http.Handler) {
	s := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	if err := s.ListenAndServe(); err != nil {
		log.Printf("bweb: %s on %s: %v", name, addr, err)
	}
}

// serve runs the command and returns its exit status, after everything it
// deferred.
func serve() int {
	if len(os.Args) > 1 && hostCommands[os.Args[1]] {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := hostCmd(ctx, os.Args[1:], os.Stdout); err != nil {
			stop()
			var ec interface{ ExitCode() int }
			if errors.As(err, &ec) {
				log.Printf("bweb: %v", err)
				return ec.ExitCode() // bstore's own code, from site anchor
			}
			log.Fatalf("bweb: %v", err)
		}
		return 0
	}
	flag.Usage = func() { println(hostUsage) }
	cfgPath := flag.String("config", "bweb.json", "the configuration file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	lease := leaseFlags(flag.CommandLine)
	flag.Parse()
	if *showVersion {
		println("bweb " + version)
		return 0
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("bweb: %v", err)
	}
	if err := checkServeLease(cfg, leaseFlagsSet(flag.CommandLine)); err != nil {
		log.Printf("bweb: %v", err)
		return 2
	}
	if cfg.Listen == "" {
		log.Fatalf("bweb: %s has no listen: it is a checker's configuration (bweb check -config %s)", *cfgPath, *cfgPath)
	}
	// The store: the node's bstore gateway, in this process or beside it.
	// fatal ends the process as log.Fatalf does, closing the gateway first:
	// Fatalf runs no deferred call.
	closeStore := func() {}
	fatal := func(format string, args ...any) {
		closeStore()
		log.Fatalf(format, args...)
	}
	var store interface {
		web.Store
		Instrument(*web.Metrics)
	}
	where := cfg.Store.Endpoint
	var gws *web.GatewayStore
	if cfg.Store.Gateway != "" {
		leaseStore(&cfg.Store, lease)
		g, err := web.NewGatewayStore(context.Background(), cfg.Store, log.Printf)
		if err != nil {
			log.Fatalf("bweb: %v", err)
		}
		// Closed on the way out, after the last answer: the gateway saves
		// what it holds.
		closeStore = func() { _ = g.Close() }
		defer closeStore()
		served := map[string]bool{}
		for _, b := range g.Buckets() {
			served[b] = true
		}
		for _, site := range cfg.Sites {
			if site.Bucket != "" && !served[site.Bucket] {
				fatal("bweb: site %s reads bucket %s, which the gateway configuration %s does not name", site.ID, site.Bucket, cfg.Store.Gateway)
			}
		}
		store, where, gws = g, "the gateway in this process ("+cfg.Store.Gateway+")", g
	} else {
		s, err := web.NewS3Store(cfg.Store)
		if err != nil {
			fatal("bweb: %v", err)
		}
		store = s
	}
	deny, err := web.OpenDeny(cfg.DenyFile)
	if err != nil {
		fatal("bweb: deny list: %v", err)
	}
	handler := web.NewServer(cfg, store, deny)
	if cfg.Operator != nil {
		op, err := web.NewOperator(cfg.Operator, cfg.DenyFile)
		if err != nil {
			fatal("bweb: %v", err)
		}
		handler.Operator, handler.Policy = op, cfg.Operator.Policy
		log.Printf("bweb: abuse desk: contact %s, reports at %s, %d recognized reporter(s), operator key %x", cfg.Operator.Contact, web.ReportPath,
			len(cfg.Operator.Recognized), op.Desk.Key.PubKey().Compressed())
	}
	var metrics *web.Metrics
	if cfg.MetricsListen != "" {
		metrics = web.NewMetrics(version)
		handler.Metrics = metrics
		store.Instrument(metrics)
		mux := http.NewServeMux()
		mux.Handle("/metrics", metrics.Handler())
		go side("metrics", cfg.MetricsListen, mux)
	}
	if cfg.PprofListen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		go side("pprof", cfg.PprofListen, mux)
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec := web.NewRecords(cfg, handler)
	if rec != nil && gws != nil {
		rec.AddBucket = gws.AddBucket // sites on demand
	}
	if rec != nil {
		log.Printf("bweb: %d site(s) read from their records at %s", len(rec.Sites()), cfg.Engine.URL)
		go rec.Run(ctx)
	}
	if cfg.Host.URL != "" {
		// The wallet is held for the life of the process: a command that
		// would open it beside the server is refused.
		lease(&cfg.Host)
		h, err := host.Open(cfg.Host)
		var ec interface{ ExitCode() int }
		if errors.As(err, &ec) {
			log.Printf("bweb: host: %v", err)
			return ec.ExitCode() // the deferred calls close the store
		}
		if err != nil {
			fatal("bweb: host: %v", err)
		}
		// Released once the advertiser has stopped, so no command opens
		// the wallet under a pass that is still writing.
		advDone := make(chan struct{})
		defer func() {
			stop()
			select {
			case <-advDone:
			case <-time.After(20 * time.Second):
			}
			h.Close()
		}()
		served := func() []string { return nil }
		if rec != nil {
			served = rec.Served
		}
		adv, err := host.NewAdvertiser(ctx, h, cfg.Host, cfg.Engine.URL, served)
		if err != nil {
			close(advDone)
			h.Close()
			fatal("bweb: host: %v", err)
		}
		adv.Logf = log.Printf
		adv.Metrics = metrics
		adv.Submit = cfg.Engine.Submit
		// Races pay the node; a publisher tells it at its settle route.
		handler.Host = adv.Routes()
		// host.terms price a site by its size, as the node's store lists it.
		if l, ok := store.(web.Lister); ok && rec != nil {
			adv.SiteBytes = func(ctx context.Context, site string) (uint64, error) {
				b, ok := rec.Bucket(site)
				if !ok {
					return 0, errors.New("the site is not served here")
				}
				return web.BucketBytes(ctx, l, b)
			}
		}
		n, sats := h.Balance()
		log.Printf("bweb: host %s advertises at %s (%s), wallet %d output(s), %d satoshis", h.Identity(), cfg.Host.URL, cfg.Host.Advertise, n, sats)
		go func() {
			defer close(advDone)
			adv.Run(ctx)
		}()
	}
	// drained is closed once the server has let its answers in flight
	// finish: what is deferred above (the gateway's close among it) waits
	// for that, since ListenAndServe returns as soon as Shutdown begins.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("bweb %s: %d site(s) on %s, store %s", version, len(cfg.Sites), cfg.Listen, where)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("bweb: %v", err)
		return 1
	}
	<-drained
	return 0
}
