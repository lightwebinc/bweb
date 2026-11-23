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

	"github.com/lightwebinc/bweb/internal/web"
)

var version = "dev"

func main() {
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
	srv := &http.Server{Addr: cfg.Listen, Handler: web.NewServer(cfg, store, deny),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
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
