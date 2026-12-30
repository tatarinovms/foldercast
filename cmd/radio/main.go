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
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		ctx, stop := rsignal.NotifyContext(context.Background())
		code := doctorCommand(ctx, os.Args[2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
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
	cfg, settings, err := config.LoadFileWithSettings(*cfgPath)
	if err != nil {
		// Loading may fail before a Config is available (e.g. on file I/O).
		env := config.Config{
			HTTP:       config.HTTP{AdminToken: os.Getenv("RADIO_HTTP_ADMIN_TOKEN")},
			RTMP:       config.RTMP{URL: os.Getenv("RADIO_RTMP_URL"), Key: os.Getenv("RADIO_RTMP_KEY"), FullURL: os.Getenv("RADIO_RTMP_FULL_URL")},
			UptimeKuma: config.UptimeKuma{PushURL: os.Getenv("RADIO_KUMA_PUSH_URL")},
		}
		return fmt.Errorf("config: %s", env.Redact(err.Error()))
	}
	redact := cfg.Redactor()
	logger := newLogger(cfg.Log.Level, redact)
	logger.Info("folder-radio starting", "version", version, "commit", commit, "built", date)
	ctx, stop := rsignal.NotifyContext(context.Background())
	defer stop()
	app, err := newApp(ctx, cfg, logger)
	if ctx.Err() != nil {
		if app != nil {
			app.Close()
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s", redact(err.Error()))
	}
	defer app.Close()
	app.settings = settings
	if err := app.Run(ctx); err != nil {
		return fmt.Errorf("%s", redact(err.Error()))
	}
	return nil
}

func newLogger(level string, redact func(string) string) *slog.Logger {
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
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl, ReplaceAttr: redactAttr(redact)}))
}

func redactAttr(redact func(string) string) func([]string, slog.Attr) slog.Attr {
	return func(_ []string, attr slog.Attr) slog.Attr {
		switch attr.Value.Kind() {
		case slog.KindString:
			attr.Value = slog.StringValue(redact(attr.Value.String()))
		case slog.KindAny:
			attr.Value = slog.StringValue(redact(fmt.Sprint(attr.Value.Any())))
		}
		return attr
	}
}
