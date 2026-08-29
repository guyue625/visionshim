// Command visionshim is a reverse proxy that lets text-only models answer
// questions about images.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/config"
	"github.com/guyue625/visionshim/internal/proxy"
	"github.com/guyue625/visionshim/internal/shim"
	"github.com/guyue625/visionshim/internal/vision"
)

const (
	// readHeaderTimeout bounds how long a client may take to send headers. It is
	// the ONLY server timeout we set: WriteTimeout would truncate long answers
	// and ReadTimeout would break large image uploads on slow links.
	readHeaderTimeout = 15 * time.Second
	// shutdownGrace is how long in-flight requests get to finish.
	shutdownGrace = 30 * time.Second
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		// Startup validation is allowed to refuse to boot; the request path is
		// not. See the Invariants section in AGENTS.md.
		log.Fatalf("load config: %v", err)
	}

	logger := newLogger(cfg.LogLevel)
	for _, warning := range cfg.Warnings() {
		logger.Warn(warning)
	}

	visionClient := vision.NewClient(vision.Config{
		BaseURL: cfg.Vision.BaseURL,
		APIKey:  cfg.Vision.APIKey,
		Model:   cfg.Vision.Model,
		Prompt:  cfg.Vision.Prompt,
	})

	sh := shim.New(shim.Options{
		Describer:   visionClient,
		Cache:       cache.New(cfg.Cache.MaxEntries),
		Model:       cfg.Vision.Model,
		Prompt:      cfg.Vision.Prompt,
		MaxImages:   cfg.Vision.MaxImages,
		Concurrency: cfg.Vision.Concurrency,
		Timeout:     cfg.Vision.Timeout,
		Logger:      logger,
	})

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           proxy.NewServer(cfg, sh, logger).Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
	}

	if errRun := run(server, logger); errRun != nil {
		log.Fatalf("server: %v", errRun)
	}
}

// run serves until SIGINT or SIGTERM, then drains in-flight requests.
func run(server *http.Server, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		logger.Info("shutting down", "grace", shutdownGrace)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return err
	}
	return <-errs
}

// newLogger builds a text logger at the configured level.
func newLogger(level string) *slog.Logger {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slogLevel}))
}
