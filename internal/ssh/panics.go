package ssh

import (
	"context"
	"log/slog"
	"strings"
)

// panicMessage opens every record charm.land/ssh logs for a panic it recovered.
const panicMessage = "ssh: panic"

// CountPanics returns next, calling count for each panic the SSH library
// recovered. The library reports one only through the default logger, so the
// returned handler must be that logger's.
func CountPanics(next slog.Handler, count func()) slog.Handler {
	return panicCounter{next, count}
}

type panicCounter struct {
	slog.Handler

	count func()
}

func (p panicCounter) Handle(ctx context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, panicMessage) {
		p.count()
	}
	return p.Handler.Handle(ctx, r)
}

func (p panicCounter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return panicCounter{p.Handler.WithAttrs(attrs), p.count}
}

func (p panicCounter) WithGroup(name string) slog.Handler {
	return panicCounter{p.Handler.WithGroup(name), p.count}
}
