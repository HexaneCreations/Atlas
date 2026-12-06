package postgres

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// recordingHandler keeps every log record, for assertions on what was logged.
type recordingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler            { return h }
func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *recordingHandler) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.records...)
}

func recordAttrs(r slog.Record) map[string]string {
	out := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		out[a.Key] = a.Value.String()
		return true
	})
	return out
}

func TestNoticeLevelMapsSeverity(t *testing.T) {
	t.Parallel()
	cases := map[string]slog.Level{
		"WARNING": slog.LevelWarn,
		"NOTICE":  slog.LevelInfo,
		"INFO":    slog.LevelDebug,
		"LOG":     slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
	}
	for severity, want := range cases {
		if got := noticeLevel(severity); got != want {
			t.Errorf("noticeLevel(%q) = %v, want %v", severity, got, want)
		}
	}
}

func TestNoticeHandlerLogsFieldsAndOmitsEmptyOnes(t *testing.T) {
	t.Parallel()
	rec := &recordingHandler{}
	handle := newNoticeHandler(slog.New(rec))

	handle(nil, &pgconn.Notice{Severity: "WARNING", Code: "01000", Message: "paused", Hint: "resume it"})

	got := rec.snapshot()
	if len(got) != 1 {
		t.Fatalf("logged %d records, want 1", len(got))
	}
	if got[0].Level != slog.LevelWarn || got[0].Message != "postgres notice" {
		t.Errorf("record = %v %q", got[0].Level, got[0].Message)
	}
	attrs := recordAttrs(got[0])
	want := map[string]string{"severity": "WARNING", "code": "01000", "message": "paused", "hint": "resume it"}
	for k, v := range want {
		if attrs[k] != v {
			t.Errorf("attr %s = %q, want %q", k, attrs[k], v)
		}
	}
	for _, k := range []string{"detail", "where"} {
		if _, ok := attrs[k]; ok {
			t.Errorf("empty %s was logged", k)
		}
	}
}
