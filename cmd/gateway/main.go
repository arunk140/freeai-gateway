package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"freeai-gateway/internal/config"
	"freeai-gateway/internal/gateway"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "freeai-gateway: configuration error: %v\n", err)
		os.Exit(2)
	}

	logger := gateway.NewLogger(cfg.LogLevel)
	g, err := gateway.New(cfg, logger, nil)
	if err != nil {
		logger.Errorf("failed to start: %v", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go g.RunHealthLoop(ctx)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           g.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	authNote := "any key accepted"
	if cfg.APIKey != "" {
		authNote = "bearer key required"
	}
	logger.Infof("freeai-gateway %s listening on %s (%s)", gateway.Version, cfg.Addr, authNote)
	logger.Infof("provider priority: %s", strings.Join(cfg.Providers, " -> "))
	logger.Infof("OpenAI base URL: http://localhost%s/v1", normPort(cfg.Addr))

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		logger.Infof("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warnf("graceful shutdown failed: %v", err)
		}
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Errorf("server error: %v", err)
			os.Exit(1)
		}
	}
}

func normPort(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return addr
	}
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[i:]
	}
	return addr
}
