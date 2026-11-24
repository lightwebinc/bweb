// Command bweb serves websites kept in bstore buckets over plain HTTP.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lightwebinc/bweb/internal/host"
	"github.com/lightwebinc/bweb/internal/web"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && hostCommands[os.Args[1]] {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := hostCmd(ctx, os.Args[1:], os.Stdout); err != nil {
			stop()
			log.Fatalf("bweb: %v", err)
		}
		return
	}
	flag.Usage = func() { println(hostUsage) }
	cfgPath := flag.String("config", "bweb.json", "the configuration file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		println("bweb " + version)
		return
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("bweb: %v", err)
	}
	store, err := web.NewS3Store(cfg.Store)
	if err != nil {
		log.Fatalf("bweb: %v", err)
	}
	deny, err := web.OpenDeny(cfg.DenyFile)
	if err != nil {
		log.Fatalf("bweb: deny list: %v", err)
	}
	handler := web.NewServer(cfg, store, deny)
	srv := &http.Server{Addr: cfg.Listen, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec := web.NewRecords(cfg, handler)
	if rec != nil {
		log.Printf("bweb: %d site(s) read from their records at %s", len(rec.Sites()), cfg.Engine.URL)
		go rec.Run(ctx)
	}
	if cfg.Host.URL != "" {
		// The wallet is held for the life of the process: a command that
		// would open it beside the server is refused.
		h, err := host.Open(cfg.Host)
		if err != nil {
			log.Fatalf("bweb: host: %v", err)
		}
		defer h.Close()
		served := func() []string { return nil }
		if rec != nil {
			served = rec.Served
		}
		adv, err := host.NewAdvertiser(ctx, h, cfg.Host, cfg.Engine.URL, served)
		if err != nil {
			h.Close()
			log.Fatalf("bweb: host: %v", err)
		}
		adv.Logf = log.Printf
		n, sats := h.Balance()
		log.Printf("bweb: host %s advertises at %s (%s), wallet %d output(s), %d satoshis", h.Identity(), cfg.Host.URL, cfg.Host.Advertise, n, sats)
		go adv.Run(ctx)
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("bweb %s: %d site(s) on %s, store %s", version, len(cfg.Sites), cfg.Listen, cfg.Store.Endpoint)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("bweb: %v", err)
	}
}
