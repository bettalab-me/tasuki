package pool

import (
	"context"
	"log/slog"
)

// quietUnlessDebug drops records below Warn unless debug logging is on. The
// scale set listener logs every long poll (about once a minute per pool) at
// Info, which would bury the lines that matter.
func quietUnlessDebug(ctx context.Context, l *slog.Logger) *slog.Logger {
	if l.Enabled(ctx, slog.LevelDebug) {
		return l
	}
	return slog.New(minLevel{Handler: l.Handler(), min: slog.LevelWarn})
}

type minLevel struct {
	slog.Handler
	min slog.Level
}

func (h minLevel) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min && h.Handler.Enabled(ctx, l)
}

func (h minLevel) WithAttrs(as []slog.Attr) slog.Handler {
	return minLevel{Handler: h.Handler.WithAttrs(as), min: h.min}
}

func (h minLevel) WithGroup(name string) slog.Handler {
	return minLevel{Handler: h.Handler.WithGroup(name), min: h.min}
}
