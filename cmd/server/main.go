package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"url-shortener/internal/cache"
	"url-shortener/internal/config"
	"url-shortener/internal/db"
	"url-shortener/internal/handler"
	"url-shortener/internal/idgen"
	"url-shortener/internal/ratelimit"
	"url-shortener/internal/worker"
)

func main() {
	// Initialize structured logging (slog JSON)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	slog.Info("Starting URL Shortener service...")

	// Load Configurations
	cfg := config.Load()

	// Initialize context
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Connect to PostgreSQL
	dbClient, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("Database connection failed", "error", err)
		os.Exit(1)
	}
	defer dbClient.Close()

	// Connect to Redis
	redisCache, err := cache.Connect(ctx, cfg.RedisURL)
	if err != nil {
		slog.Error("Redis connection failed", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := redisCache.Close(); err != nil {
			slog.Error("Failed to close Redis connection", "error", err)
		}
	}()

	// Initialize ID Generator
	idGen, err := idgen.NewGenerator(cfg.NodeID)
	if err != nil {
		slog.Error("Failed to initialize ID Generator", "error", err)
		os.Exit(1)
	}

	// Initialize Rate Limiter
	limiter, err := ratelimit.NewRedisRateLimiter(ctx, redisCache.Client())
	if err != nil {
		slog.Error("Failed to initialize Rate Limiter", "error", err)
		os.Exit(1)
	}

	// Initialize Analytics Worker Pool
	// queueSize = 1000, batchSize = 100, flushInterval = 5s
	analyticsPool := worker.NewAnalyticsPool(dbClient, 1000, 100, 5*time.Second)
	analyticsPool.Start()
	defer analyticsPool.Stop()

	// Initialize Router and Handlers
	h := handler.NewHandler(cfg, dbClient, redisCache, idGen, analyticsPool)
	router := handler.NewRouter(cfg, dbClient, limiter, h)

	// Create HTTP Server
	server := &http.Server{
		Addr:         cfg.Port,
		Handler:      router,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Channel to listen for errors during server startup
	serverErrors := make(chan error, 1)

	// Start server in background
	go func() {
		slog.Info("HTTP Server is listening", "addr", cfg.Port)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()

	// Channel to listen for interrupt signals
	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, os.Interrupt, syscall.SIGTERM)

	// Block until signal or startup error
	select {
	case err := <-serverErrors:
		slog.Error("HTTP server failed to start", "error", err)
		os.Exit(1)
	case sig := <-shutdown:
		slog.Info("Shutdown signal received, starting graceful shutdown...", "signal", sig.String())

		// Context for server shutdown timeout
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer shutdownCancel()

		// Shutdown HTTP server first (stop accepting new requests)
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Error("HTTP server graceful shutdown failed", "error", err)
			_ = server.Close()
		} else {
			slog.Info("HTTP server stopped cleanly")
		}
	}

	slog.Info("Service stopped successfully")
}
