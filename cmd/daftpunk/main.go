// Command daftpunk runs the Daftpunk server. Start it through scripts/with-env.sh so that .env and
// the schema defaults in config/env.schema are applied; this program reads only the environment.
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

	"github.com/madamkiwi/daftpunk/internal/config"
	"github.com/madamkiwi/daftpunk/internal/db"
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/startup"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("daftpunk stopped", "error", err)
		if errors.Is(err, db.ErrLocked) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app, err := startup.Start(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer app.Close()
	app.Reviews.Start(ctx)
	app.Sessions.Start(ctx)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.New(app).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("daftpunk listening", "addr", "http://"+cfg.Addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
