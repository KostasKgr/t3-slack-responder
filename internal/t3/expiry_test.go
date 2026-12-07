package t3

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// levels records the level of each log record.
type levels struct {
	mu   sync.Mutex
	seen []slog.Level
}

func (l *levels) Enabled(context.Context, slog.Level) bool { return true }
func (l *levels) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *levels) WithGroup(string) slog.Handler            { return l }

func (l *levels) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, r.Level)

	return nil
}

func (l *levels) get() []slog.Level {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.seen)
}

func TestLogExpiry(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		left time.Duration
		want slog.Level
	}{
		{30 * 24 * time.Hour, slog.LevelInfo},
		{ExpiryWarning + time.Minute, slog.LevelInfo},
		{ExpiryWarning, slog.LevelWarn},
		{time.Hour, slog.LevelWarn},
		{0, slog.LevelError},
		{-24 * time.Hour, slog.LevelError},
	} {
		var got levels
		LogExpiry(slog.New(&got), now.Add(tc.left), now)
		if !slices.Equal(got.get(), []slog.Level{tc.want}) {
			t.Errorf("%v left: logged %v, want %v", tc.left, got.get(), tc.want)
		}
	}
}

func TestWatchExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got levels
		ctx, cancel := context.WithCancel(t.Context())
		expires := time.Now().Add(9*24*time.Hour + time.Hour)

		done := make(chan error)
		go func() { done <- WatchExpiry(ctx, expires, slog.New(&got)) }()

		// Days 1 and 2 leave more than a week.
		time.Sleep(2*24*time.Hour + time.Minute)
		synctest.Wait()
		if len(got.get()) != 0 {
			t.Fatalf("logged %v with more than a week left", got.get())
		}

		// Days 3 to 9 warn, and day 10 is past the expiry.
		time.Sleep(8 * 24 * time.Hour)
		synctest.Wait()
		want := append(slices.Repeat([]slog.Level{slog.LevelWarn}, 7), slog.LevelError)
		if !slices.Equal(got.get(), want) {
			t.Fatalf("logged %v, want %v", got.get(), want)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("WatchExpiry = %v", err)
		}
	})
}
