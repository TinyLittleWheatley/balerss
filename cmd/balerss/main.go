package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/TinyLittleWheatley/balerss/internal/bale"
	"github.com/TinyLittleWheatley/balerss/internal/server"
)

func main() {
	var (
		addr         = flag.String("addr", envOrDefault("ADDR", ":8080"), "HTTP listen address")
		token        = flag.String("token", firstNonEmpty(os.Getenv("BALE_TOKEN"), os.Getenv("BALE_COOKIE")), "Bale access_token JWT or Cookie header (env: BALE_TOKEN or BALE_COOKIE)")
		defaultLimit = flag.Int("limit", 50, "Default number of messages per feed")
		cacheTTL     = flag.Duration("cache-ttl", 15*time.Second, "Feed response cache TTL (0 to disable)")
		baseURL      = flag.String("base-url", os.Getenv("BASE_URL"), "Public base URL for self/media links (optional; derived from request Host if empty)")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if *token == "" {
		logger.Error("missing Bale access token: pass -token or set BALE_TOKEN / BALE_COOKIE")
		os.Exit(1)
	}

	baleClient, err := bale.NewClient(bale.Config{
		Token: *token,
	})
	if err != nil {
		logger.Error("failed to initialize Bale client", "error", err)
		os.Exit(1)
	}
	defer baleClient.Close()

	rssServer := server.New(baleClient, server.Config{
		DefaultLimit: int32(*defaultLimit),
		MaxLimit:     200,
		CacheTTL:     *cacheTTL,
		BaseURL:      *baseURL,
		Logger:       logger,
	})

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           rssServer,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      45 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		exampleHost := *addr
		if strings.HasPrefix(exampleHost, ":") {
			exampleHost = "localhost" + exampleHost
		}
		logger.Info("balerss server listening", "addr", *addr, "example", "http://"+exampleHost+"/?uid=1423188532")
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server error", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down balerss server")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
