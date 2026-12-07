package core

import (
	"testing"
	"time"
)

func TestNextPoll(t *testing.T) {
	cadence := PollCadence{Fast: 1 * time.Second, Quiet: 4 * time.Second, Waiting: 15 * time.Second, Background: 30 * time.Second, FastFor: 3 * time.Minute}

	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	sent := now.Add(-10 * time.Second)       // a send 10 s ago, within the fast window
	sentLongAgo := now.Add(-5 * time.Minute) // a send after which the fast window is over

	afterSend := func(in PollInput) PollInput {
		in.ExpectedSince, in.FastUntil, in.Now = sent, sent.Add(cadence.FastFor), now
		return in
	}
	afterOldSend := func(in PollInput) PollInput {
		in.ExpectedSince, in.FastUntil, in.Now = sentLongAgo, sentLongAgo.Add(cadence.FastFor), now
		return in
	}

	tests := map[string]struct {
		in   PollInput
		want PollDecision
	}{
		"live run in the fast window": {
			afterSend(PollInput{Phase: PhaseLive, Runs: []Run{{ID: "r1"}}}),
			PollDecision{Delay: cadence.Fast, Live: true},
		},
		"live run after the fast window": {
			afterOldSend(PollInput{Phase: PhaseLive, Runs: []Run{{ID: "r1"}}}),
			PollDecision{Delay: cadence.Quiet, Live: true},
		},
		"live run started in T3, not by a send": {
			PollInput{Phase: PhaseLive, Runs: []Run{{ID: "r1"}}, Now: now},
			PollDecision{Delay: cadence.Quiet, Live: true},
		},
		"idle thread": {
			PollInput{Phase: PhaseIdle, Runs: []Run{{ID: "r1", State: RunDone}}, Now: now},
			PollDecision{Delay: cadence.Background},
		},
		"waiting on background work after the run": {
			afterSend(PollInput{Phase: PhaseWaiting, Runs: []Run{{ID: "r1", State: RunDone}}}),
			PollDecision{Delay: cadence.Waiting},
		},
		"expected run done, thread waiting": {
			afterSend(PollInput{Phase: PhaseWaiting, Runs: []Run{{ID: "r1", State: RunDone}}, ExpectedRun: "r1"}),
			PollDecision{Delay: cadence.Waiting, ExpectedDone: true},
		},
		"expected run done, thread idle": {
			afterSend(PollInput{Phase: PhaseIdle, Runs: []Run{{ID: "r1", State: RunDone}}, ExpectedRun: "r1"}),
			PollDecision{Delay: cadence.Background, ExpectedDone: true},
		},
		"expected run failed, thread idle": {
			afterSend(PollInput{Phase: PhaseIdle, Runs: []Run{{ID: "r1", State: RunFailed}}, ExpectedRun: "r1"}),
			PollDecision{Delay: cadence.Background, ExpectedDone: true, ExpectedFailed: true},
		},
		"other run failed, not expected": {
			PollInput{Phase: PhaseIdle, Runs: []Run{{ID: "r1", State: RunFailed}}, Now: now},
			PollDecision{Delay: cadence.Background},
		},
		"expected run in progress": {
			afterSend(PollInput{Phase: PhaseLive, Runs: []Run{{ID: "r1"}}, ExpectedRun: "r1"}),
			PollDecision{Delay: cadence.Fast, Live: true},
		},
		"read before the new run appears, previous run done": {
			afterSend(PollInput{Phase: PhaseIdle, Runs: []Run{{ID: "r1", State: RunDone}}, ExpectedRun: "r2"}),
			PollDecision{Delay: cadence.Fast, Live: true},
		},
		"expected run never appeared": {
			afterOldSend(PollInput{Phase: PhaseIdle, Runs: []Run{{ID: "r1", State: RunDone}}, ExpectedRun: "r2"}),
			PollDecision{Delay: cadence.Background, ExpectedDone: true, ExpectedMissing: true},
		},
		"send without a run ID, in the fast window": {
			afterSend(PollInput{Phase: PhaseIdle, UnknownRun: true}),
			PollDecision{Delay: cadence.Fast},
		},
		"send without a run ID, after the fast window": {
			afterOldSend(PollInput{Phase: PhaseIdle, UnknownRun: true}),
			PollDecision{Delay: cadence.Background},
		},
		"send without a run ID, run live": {
			afterOldSend(PollInput{Phase: PhaseLive, Runs: []Run{{ID: "r1"}}, UnknownRun: true}),
			PollDecision{Delay: cadence.Quiet, Live: true},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := NextPoll(cadence, tt.in); got != tt.want {
				t.Fatalf("NextPoll() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
