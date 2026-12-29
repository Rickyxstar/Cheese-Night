// Command cheese-night runs the Cheese Night scoring app.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rickyxstar/cheese-night/internal/app"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dataDir := env("DATA_DIR", "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	var mailer app.Mailer
	switch key, from := os.Getenv("RESEND_API_KEY"), os.Getenv("MAIL_FROM"); {
	case os.Getenv("DEV_MAIL") == "1":
		slog.Warn("DEV_MAIL=1: sign-in links are printed here, not emailed")
		mailer = app.LogMailer{}
	case key == "" || from == "":
		return errors.New("set RESEND_API_KEY and MAIL_FROM, or DEV_MAIL=1 for development")
	default:
		mailer = app.Resend{Key: key, From: from, Client: &http.Client{Timeout: 10 * time.Second}}
	}

	store, err := app.OpenStore(filepath.Join(dataDir, "cheese.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	name, email, err := app.CleanHost(env("HOST_NAME", "Host"), os.Getenv("HOST_EMAIL"))
	if err != nil {
		return err
	}
	if err := store.EnsureHost(name, email); err != nil {
		return err
	}
	a, err := app.New(app.Config{Store: store, Mailer: mailer, BaseURL: env("BASE_URL", "http://localhost:8080"), BackupDir: env("BACKUP_DIR", filepath.Join(dataDir, "backups"))})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr: env("ADDR", ":8080"), Handler: a,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("Cheese Night is ready", "addr", srv.Addr)

	backup := time.NewTicker(10 * time.Minute)
	defer backup.Stop()
	var last int64
	for {
		select {
		case err := <-failed:
			return err
		case <-backup.C:
			n, err := store.Changes()
			if err == nil && n != last {
				if err = a.Backup(); err == nil {
					last = n
				}
			}
			if err != nil {
				slog.Error("backup failed", "error", err)
			}
		case <-ctx.Done():
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := srv.Shutdown(ctx)
			a.Wait()
			return errors.Join(err, a.Backup())
		}
	}
}
