// Command radio runs the folder-radio service: it streams music from a folder
// to Rutube over RTMP via FFmpeg, with a fallback test-card mode, HTTP status
// endpoints and an optional Uptime Kuma push monitor.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"folder-radio/internal/config"
	rsignal "folder-radio/internal/signal"
)

// Build information, set at release time via -ldflags "-X main.version=...".
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "folder-radio: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("folder-radio", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "config.yaml", "path to the YAML configuration file")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Printf("folder-radio %s (commit %s, built %s)\n", version, commit, date)
		return nil
	}
	cfg, err := config.LoadFile(*cfgPath)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	logger := newLogger(cfg.Log.Level)
	logger.Info("folder-radio starting", "version", version, "commit", commit, "built", date)
	app, err := newApp(cfg, logger)
	if err != nil {
		return err
	}
	defer app.Close()

	ctx, stop := rsignal.NotifyContext(context.Background())
	defer stop()
	return app.Run(ctx)
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}
