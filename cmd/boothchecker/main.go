package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/Kuronatu/BoothChecker/internal/booth"
	"github.com/Kuronatu/BoothChecker/internal/checker"
	"github.com/Kuronatu/BoothChecker/internal/config"
	"github.com/Kuronatu/BoothChecker/internal/db"
	"github.com/Kuronatu/BoothChecker/internal/discord"
	"github.com/Kuronatu/BoothChecker/internal/logging"
	"github.com/Kuronatu/BoothChecker/internal/storage"
	"github.com/Kuronatu/BoothChecker/internal/summary"
)

func main() {
	configPath := flag.String("config", "config.json", "path to config.json")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
		os.Exit(1)
	}

	logger := logging.New(cfg.Logging.Syslog, slog.LevelInfo)
	defer logger.Close()

	if cfg.DryRun {
		logger.Info("Dry run is enabled.")
	} else {
		logger.Info("Dry run is disabled.")
	}
	logger.Info(fmt.Sprintf("Using %d worker goroutines for parallel processing.", cfg.MaxWorkers))

	cdpURL, usedCDPFallback := cfg.EffectiveChromeCDPURL()
	if usedCDPFallback {
		if cfg.SeleniumURL != "" {
			logger.Warn("selenium_url is deprecated in the Go build; falling back to default chrome_cdp_url", "chrome_cdp_url", cdpURL)
		} else {
			logger.Info("chrome_cdp_url not set; using default", "chrome_cdp_url", cdpURL)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := db.New(ctx, cfg.Postgres, logger.Logger)
	if err != nil {
		logger.Error("Database initialization failed", "error", err)
		os.Exit(1)
	}
	defer store.Close()

	var summarizer summary.Summarizer
	geminiSummarizer, err := summary.NewFromConfig(ctx, cfg, logger.Logger)
	if err != nil {
		logger.Error("Failed to initialize Gemini summarizer; continuing without summary", "error", err)
	} else if geminiSummarizer != nil {
		summarizer = geminiSummarizer
	}

	var uploader storage.Uploader
	if cfg.S3 != nil {
		s3Uploader, err := storage.NewS3Uploader(ctx, cfg.S3)
		if err != nil {
			logger.Error("Failed to initialize S3 uploader", "error", err)
		} else {
			uploader = s3Uploader
		}
	}

	orderLookup := booth.NewCDPOrderLookup(cdpURL)
	boothClient := booth.NewClient()

	var (
		bot      *discord.Bot
		notifier checker.Notifier
	)
	if !cfg.DryRun {
		bot, err = discord.NewBot(cfg.DiscordBotToken, store, orderLookup, cfg.FBXOnly, logger.Logger)
		if err != nil {
			logger.Error("Failed to initialize Discord bot", "error", err)
			os.Exit(1)
		}
		if err := bot.Start(ctx); err != nil {
			logger.Error("Failed to connect Discord bot", "error", err)
			os.Exit(1)
		}
		defer bot.Close()
		notifier = bot
	} else {
		logger.Info("Dry run enabled, skipping Discord bot startup.")
	}

	pipeline := checker.NewPipeline(store, boothClient, notifier, summarizer, uploader, logger.Logger, checker.Options{
		BaseDir:              ".",
		RefreshInterval:      time.Duration(cfg.RefreshInterval) * time.Second,
		ArchiveRetentionDays: cfg.EffectiveArchiveRetentionDays(),
		MaxWorkers:           cfg.MaxWorkers,
		DryRun:               cfg.DryRun,
		S3Configured:         cfg.S3 != nil,
	})

	if err := pipeline.RunLoop(ctx); err != nil && err != context.Canceled {
		logger.Error("BoothChecker stopped with error", "error", err)
		os.Exit(1)
	}

	logger.Info("BoothChecker shut down cleanly.")
}
