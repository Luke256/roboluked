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

	"roboluked/internal/adapter/dashboard"
	"roboluked/internal/adapter/discord"
	"roboluked/internal/adapter/traq"
	"roboluked/internal/adapter/webhook"
	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

func main() {
	configPath := flag.String("config", "./data/config.yaml", "path to config.yaml")
	dashboardOnly := flag.Bool("dashboard-only", false, "run only the admin dashboard HTTP server without connecting chat frontends or scheduler")
	dashboardAddr := flag.String("dashboard-addr", "", "override dashboard.listen_addr (e.g. 127.0.0.1:8081)")
	dashboardStaticDir := flag.String("dashboard-static-dir", "", "override dashboard.static_dir (e.g. ./web/dist)")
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

	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		log.Fatalf("load timezone %q: %v", cfg.Timezone, err)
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

	if *dashboardOnly {
		addr := cfg.Dashboard.ListenAddr
		if *dashboardAddr != "" {
			addr = *dashboardAddr
		}
		if addr == "" {
			addr = ":8081"
		}
		staticDir := cfg.Dashboard.StaticDir
		if *dashboardStaticDir != "" {
			staticDir = *dashboardStaticDir
		}
		dashSrv, err := dashboard.NewServer(addr, staticDir, engine)
		if err != nil {
			log.Fatalf("init dashboard server: %v", err)
		}
		ln, err := dashSrv.Listen()
		if err != nil {
			log.Fatalf("listen dashboard server on %s: %v", addr, err)
		}
		log.Printf("dashboard-only server listening on %s (static=%s, timezone=%s, db=%s)", ln.Addr().String(), staticDir, cfg.Timezone, cfg.CoreDBPath())
		dashErrCh := make(chan error, 1)
		go func() {
			if err := dashSrv.Serve(ln); err != nil {
				dashErrCh <- err
			}
		}()
		select {
		case <-ctx.Done():
			log.Printf("shutting down dashboard server...")
		case err := <-dashErrCh:
			log.Fatalf("dashboard server exited unexpectedly: %v", err)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = dashSrv.Shutdown(shutdownCtx)
		cancel()
		return
	}

	// Wire unified Agent (multi-model router + shared daily call limit circuit breaker) when LLM_API_KEY is set.
	if secrets.LLMAPIKey != "" {
		limiter := llm.NewDailyLimiter(cfg.LLM.DailyCallLimit, loc, time.Now)
		profiles := make(map[string]llm.ModelTarget, len(cfg.LLM.Models))
		for name, mc := range cfg.LLM.Models {
			client, err := llm.NewClient(mc.Provider, secrets.LLMAPIKey, mc.Model, llm.WithServiceTier(mc.ServiceTier))
			if err != nil {
				log.Fatalf("init llm profile %q: %v", name, err)
			}
			profiles[name] = llm.ModelTarget{
				Profile:     name,
				Provider:    mc.Provider,
				Model:       mc.Model,
				ServiceTier: mc.ServiceTier,
				Client:      limiter.Wrap(client),
			}
		}
		routes := map[string]string{
			"chat":         cfg.LLM.RouteProfile("chat"),
			"ambient_chat": cfg.LLM.RouteProfile("ambient_chat"),
			"auto_job":     cfg.LLM.RouteProfile("auto_job"),
			"llm_wrap":     cfg.LLM.RouteProfile("llm_wrap"),
			"search":       cfg.LLM.RouteProfile("search"),
		}
		router, err := llm.NewRouter(profiles, routes, cfg.LLM.RouteProfile("escalate"))
		if err != nil {
			log.Fatalf("init llm router: %v", err)
		}
		agent, err := core.NewAgentWithRouter(engine, router)
		if err != nil {
			log.Fatalf("init agent: %v", err)
		}
		engine.SetAgent(agent)
		log.Printf("agent initialized (%s, daily_limit=%d)", router.Summary(), cfg.LLM.DailyCallLimit)
	} else {
		log.Printf("LLM_API_KEY is not set; Agent disabled (fixed commands and direct jobs remain active)")
	}

	// Wire Discord adapter (both input handler and FrontendSink).
	var discordAdapter *discord.Adapter
	if cfg.Discord.Enabled {
		discordAdapter, err = discord.NewAdapter(cfg, engine, secrets.DiscordBotToken)
		if err != nil {
			log.Fatalf("init discord adapter: %v", err)
		}
		engine.RegisterSink(discordAdapter)
		if err := discordAdapter.Start(ctx); err != nil {
			log.Fatalf("start discord adapter: %v", err)
		}
		log.Printf("discord adapter connected")
	}

	// Wire traQ adapter (both input handler / integrated Markov RoboLuke and FrontendSink).
	var traqAdapter *traq.Adapter
	if cfg.TraQ.Enabled {
		traqAdapter, err = traq.NewAdapter(cfg, engine, secrets.TraQBotAccessToken)
		if err != nil {
			if discordAdapter != nil {
				_ = discordAdapter.Close()
			}
			log.Fatalf("init traq adapter: %v", err)
		}
		engine.RegisterSink(traqAdapter)
		if err := traqAdapter.Start(ctx); err != nil {
			_ = traqAdapter.Close()
			if discordAdapter != nil {
				_ = discordAdapter.Close()
			}
			log.Fatalf("start traq adapter: %v", err)
		}
		log.Printf("traq adapter connected (origin=%s, markov=%t)", cfg.TraQ.Origin, cfg.TraQ.Markov.Enabled)
	}

	closeFrontends := func() {
		if traqAdapter != nil {
			if err := traqAdapter.Close(); err != nil {
				log.Printf("close traq adapter: %v", err)
			}
		}
		if discordAdapter != nil {
			if err := discordAdapter.Close(); err != nil {
				log.Printf("close discord adapter: %v", err)
			}
		}
	}

	// Start Scheduler and Core Engine.
	if err := engine.Start(ctx); err != nil {
		closeFrontends()
		log.Fatalf("start engine: %v", err)
	}

	// Start Webhook HTTP server (bind synchronously so port conflicts fail startup immediately).
	var whSrv *webhook.Server
	webhookErrCh := make(chan error, 1)
	if cfg.Webhook.Enabled {
		whSrv, err = webhook.NewServer(cfg.Webhook.ListenAddr, secrets.WebhookToken, engine)
		if err != nil {
			engine.Stop()
			closeFrontends()
			log.Fatalf("init webhook server: %v", err)
		}
		ln, err := whSrv.Listen()
		if err != nil {
			engine.Stop()
			closeFrontends()
			log.Fatalf("listen webhook server on %s: %v", cfg.Webhook.ListenAddr, err)
		}
		log.Printf("webhook server listening on %s", ln.Addr().String())
		go func() {
			if err := whSrv.Serve(ln); err != nil {
				webhookErrCh <- err
			}
		}()
	}

	// Start Dashboard HTTP server (bind synchronously so port conflicts fail startup immediately).
	var dashSrv *dashboard.Server
	dashErrCh := make(chan error, 1)
	if cfg.Dashboard.Enabled || *dashboardAddr != "" {
		addr := cfg.Dashboard.ListenAddr
		if *dashboardAddr != "" {
			addr = *dashboardAddr
		}
		staticDir := cfg.Dashboard.StaticDir
		if *dashboardStaticDir != "" {
			staticDir = *dashboardStaticDir
		}
		dashSrv, err = dashboard.NewServer(addr, staticDir, engine)
		if err != nil {
			if whSrv != nil {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = whSrv.Shutdown(shutdownCtx)
				cancel()
			}
			engine.Stop()
			closeFrontends()
			log.Fatalf("init dashboard server: %v", err)
		}
		ln, err := dashSrv.Listen()
		if err != nil {
			if whSrv != nil {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = whSrv.Shutdown(shutdownCtx)
				cancel()
			}
			engine.Stop()
			closeFrontends()
			log.Fatalf("listen dashboard server on %s: %v", addr, err)
		}
		log.Printf("dashboard server listening on %s", ln.Addr().String())
		go func() {
			if err := dashSrv.Serve(ln); err != nil {
				dashErrCh <- err
			}
		}()
	}

	log.Printf("roboluked running (timezone=%s, db=%s)", cfg.Timezone, cfg.CoreDBPath())
	var fatalErr error
	select {
	case <-ctx.Done():
		log.Printf("shutting down roboluked...")
	case fatalErr = <-webhookErrCh:
		log.Printf("webhook server exited unexpectedly: %v", fatalErr)
	case fatalErr = <-dashErrCh:
		log.Printf("dashboard server exited unexpectedly: %v", fatalErr)
	}

	if dashSrv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = dashSrv.Shutdown(shutdownCtx)
		cancel()
	}
	if whSrv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = whSrv.Shutdown(shutdownCtx)
		cancel()
	}
	closeFrontends()
	engine.Stop()

	if fatalErr != nil {
		log.Fatalf("roboluked terminated due to http server error: %v", fatalErr)
	}
}
