package postgres

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"
)

// newNoticeHandler logs server NOTICE and WARNING messages, which pgx
// otherwise discards. Migrations and TimescaleDB report through them: a
// migration's RAISE WARNING would be invisible without this.
func newNoticeHandler(logger *slog.Logger) pgconn.NoticeHandler {
	return func(_ *pgconn.PgConn, n *pgconn.Notice) {
		attrs := []slog.Attr{
			slog.String("severity", n.Severity),
			slog.String("code", n.Code),
			slog.String("message", n.Message),
		}
		for _, kv := range [...]struct{ key, value string }{
			{"detail", n.Detail}, {"hint", n.Hint}, {"where", n.Where},
		} {
			if kv.value != "" {
				attrs = append(attrs, slog.String(kv.key, kv.value))
			}
		}
		logger.LogAttrs(context.Background(), noticeLevel(n.Severity), "postgres notice", attrs...)
	}
}

// noticeLevel maps a notice's severity to a log level: WARNING to warn,
// NOTICE to info, and the chattier DEBUG, LOG and INFO to debug.
func noticeLevel(severity string) slog.Level {
	switch severity {
	case "WARNING":
		return slog.LevelWarn
	case "NOTICE":
		return slog.LevelInfo
	default:
		return slog.LevelDebug
	}
}
