// Package signal wraps OS signal handling for graceful shutdown.
package signal

import (
	"context"
	osignal "os/signal"
	"syscall"
)

// NotifyContext returns a context cancelled on SIGINT (Ctrl+C) or SIGTERM.
func NotifyContext(parent context.Context) (context.Context, context.CancelFunc) {
	return osignal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
}
