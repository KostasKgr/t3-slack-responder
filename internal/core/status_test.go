package core

import (
	"testing"
	"time"
)

func TestNextStatus(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	tests := map[string]struct {
		in   StatusInput
		want StatusAction
	}{
		"send starts a run": {
			StatusInput{Live: true, SeenAt: now},
			StatusSet,
		},
		"run started in T3, seen by a read": {
			StatusInput{Live: true, SeenAt: ago(time.Second)},
			StatusSet,
		},
		"shown, refresh not due": {
			StatusInput{Live: true, SeenAt: ago(time.Second), SetAt: ago(StatusRefresh - time.Second)},
			StatusKeep,
		},
		"shown, refresh due": {
			StatusInput{Live: true, SeenAt: ago(time.Second), SetAt: ago(StatusRefresh)},
			StatusSet,
		},
		"reply posted, read started before it": {
			StatusInput{Live: true, SeenAt: ago(3 * time.Second), SetAt: ago(10 * time.Second), PostedAt: ago(2 * time.Second)},
			StatusKeep,
		},
		"reply posted, run still live in a later read": {
			StatusInput{Live: true, SeenAt: ago(time.Second), SetAt: ago(10 * time.Second), PostedAt: ago(2 * time.Second)},
			StatusSet,
		},
		"reply posted before the status was first set": {
			StatusInput{Live: true, SeenAt: ago(time.Second), PostedAt: ago(time.Minute)},
			StatusSet,
		},
		"run over, status shown": {
			StatusInput{SeenAt: ago(time.Second), SetAt: ago(10 * time.Second)},
			StatusClear,
		},
		"run over after a reply removed the status": {
			StatusInput{SeenAt: ago(time.Second), SetAt: ago(10 * time.Second), PostedAt: ago(2 * time.Second)},
			StatusClear,
		},
		"run over, status never set": {
			StatusInput{SeenAt: ago(time.Second), PostedAt: ago(2 * time.Second)},
			StatusKeep,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tt.in.Now = now
			if got := NextStatus(tt.in); got != tt.want {
				t.Fatalf("NextStatus(%+v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}
