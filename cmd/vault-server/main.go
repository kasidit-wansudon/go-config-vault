// Vault-server serves configuration over HTTP. See config.example.yaml.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/kasidit-wansudon/go-config-vault/server"
)

func main() {
	file := flag.String("config", "config.yaml", "configuration file")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(ctx, *file, log, nil); err != nil {
		log.Error("vault-server stopped", "error", err)
		os.Exit(1)
	}
}

// run serves until ctx ends. ready, if not nil, receives the address.
func run(ctx context.Context, file string, log *slog.Logger, ready chan<- string) error {
	cfg, err := readConfig(file)
	if err != nil {
		return err
	}
	store, closeStore, err := cfg.backend(ctx)
	if err != nil {
		return err
	}
	defer closeStore()
	api, err := server.New(server.Options{
		Backend: store, Tokens: cfg.tokens(), Logger: log, PollInterval: cfg.Server.PollInterval,
	})
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           api,
		ReadHeaderTimeout: 5 * time.Second,
		// Reading includes waiting: a shorter limit would cut off the watchers.
		ReadTimeout:  server.MaxWait + 10*time.Second,
		WriteTimeout: server.MaxWait + 10*time.Second,
		IdleTimeout:  2 * time.Minute,
	}
	srv.RegisterOnShutdown(api.Close) // or Shutdown would wait for the watchers

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port)))
	if err != nil {
		return err
	}
	tls := cfg.Server.TLSCert != ""
	log.Info("listening", "address", ln.Addr().String(), "tls", tls)
	if ready != nil {
		ready <- ln.Addr().String()
	}
	served := make(chan error, 1)
	go func() {
		if tls {
			served <- srv.ServeTLS(ln, cfg.Server.TLSCert, cfg.Server.TLSKey)
		} else {
			served <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	limit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(limit); err != nil {
		return err
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
