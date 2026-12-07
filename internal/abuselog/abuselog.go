// Package abuselog logs one record per abuse event and nothing for normal
// traffic (docs/spec/operations.md "Abuse log on hostthisd").
package abuselog

import (
	"context"
	"log/slog"
	"net"

	"github.com/Zamua/hostthis/internal/domain"
)

// Logger writes abuse records. The nil Logger drops every one.
type Logger struct {
	out *slog.Logger
}

// New writes each record through out; a nil out drops them.
func New(out *slog.Logger) *Logger {
	return &Logger{out: out}
}

// Log records one abuse event with the client's address and the subnet it
// groups under. route is a bounded kind such as "collection" or "ssh", never
// a path.
func (l *Logger) Log(event domain.AbuseEvent, route string, status int, addr net.IP) {
	if l == nil || l.out == nil {
		return
	}
	l.out.LogAttrs(context.Background(), slog.LevelInfo, "abuse",
		slog.String("event", string(event)), slog.String("route", route), slog.Int("status", status),
		slog.String("addr", domain.AddrText(addr)), slog.String("subnet", domain.AbuseSubnet(addr)))
}
