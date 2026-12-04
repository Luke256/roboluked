package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"roboluked/internal/adapter/webhook"
	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
)

func main() {
	configPath := flag.String("config", "./data/config.yaml", "path to config.yaml")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("config file %q not found; using defaults", *configPath)
			cfg = config.Default()
		} else {
			log.Fatalf("load config: %v", err)
		}
	}
	secrets := config.LoadCoreSecrets()

	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure directories: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		log.Fatalf("open core db: %v", err)
	}
	defer func() { _ = coreDB.Close() }()

	engine, err := core.NewEngine(cfg, coreDB)
	if err != nil {
		log.Fatalf("init engine: %v", err)
	}
	if err := engine.Start(ctx); err != nil {
		log.Fatalf("start engine: %v", err)
	}
	defer engine.Stop()

	var whSrv *webhook.Server
	if cfg.Webhook.Enabled {
		whSrv, err = webhook.NewServer(cfg.Webhook.ListenAddr, secrets.WebhookToken, engine)
		if err != nil {
			log.Fatalf("init webhook server: %v", err)
		}
		go func() {
			log.Printf("webhook server listening on %s", cfg.Webhook.ListenAddr)
			if err := whSrv.ListenAndServe(); err != nil {
				log.Printf("webhook server stopped with error: %v", err)
			}
		}()
	}

	log.Printf("roboluked running (timezone=%s, db=%s)", cfg.Timezone, cfg.CoreDBPath())
	<-ctx.Done()
	log.Printf("shutting down roboluked...")

	if whSrv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = whSrv.Shutdown(shutdownCtx)
		cancel()
	}
}
