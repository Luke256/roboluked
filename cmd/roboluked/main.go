package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"

	"roboluked/internal/config"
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

	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure directories: %v", err)
	}

	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		log.Fatalf("open core db: %v", err)
	}
	defer func() { _ = coreDB.Close() }()

	log.Printf("roboluked initialized (timezone=%s, db=%s)", cfg.Timezone, cfg.CoreDBPath())
}
