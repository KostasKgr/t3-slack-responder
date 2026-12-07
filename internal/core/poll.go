package core

import "time"

// PollCadence holds the poll intervals (the poll settings).
type PollCadence struct {
	// Fast is used while a run is live, within FastFor of a send.
	Fast time.Duration
	// Quiet is used while a run is live after the fast window.
	Quiet time.Duration
	// Waiting is used while the thread waits on background work.
	Waiting time.Duration
	// Background is used for idle threads, to catch turns that maintainers
	// start directly in T3.
	Background time.Duration
	// FastFor is the fast window after a send, and how long the run a send
	// started may take to appear.
	FastFor time.Duration
}

// PollInput is everything the poll schedule looks at after a read.
type PollInput struct {
	Phase ThreadPhase
	Runs  []Run
	// ExpectedRun is the run the last send started, while it is awaited.
	ExpectedRun string
	// ExpectedSince is when that send was made, or when the responder started
	// awaiting the run.
	ExpectedSince time.Time
	// UnknownRun reports that the last send did not say which run it started.
	UnknownRun bool
	// FastUntil ends the fast window of the last send.
	FastUntil time.Time
	Now       time.Time
}

// PollDecision is when to read the thread again, and what the read showed.
type PollDecision struct {
	Delay time.Duration
	// Live reports a run in progress, or one the last send started that
	// hasn't appeared yet. Replies without a mention are held meanwhile.
	Live bool
	// ExpectedDone reports that the expected run is over, or never appeared,
	// so it is no longer awaited.
	ExpectedDone bool
	// ExpectedFailed reports that the expected run ended in failure.
	ExpectedFailed bool
	// ExpectedMissing reports that the expected run never appeared.
	ExpectedMissing bool
}

// NextPoll is the poll schedule, following the polling rules in
// docs/t3-protocol.md:
//
//	run live, within the fast window   → fast
//	run live, after it                 → quiet
//	no run live, thread waiting        → waiting
//	send without a run ID, fast window → fast, standing in for the run
//	otherwise                          → background
//
// A run the last send started counts as live until it is done. A read can
// come before the run appears, so a missing run counts as live for FastFor,
// and as over after that.
func NextPoll(c PollCadence, in PollInput) PollDecision {
	d := PollDecision{Live: in.Phase == PhaseLive}

	if in.ExpectedRun != "" {
		found := false
		for _, r := range in.Runs {
			if r.ID == in.ExpectedRun {
				found = true
				d.ExpectedDone = r.State.Done()
				d.ExpectedFailed = r.State == RunFailed
			}
		}

		switch {
		case !found && in.Now.Sub(in.ExpectedSince) < c.FastFor:
			d.Live = true
		case !found:
			d.ExpectedMissing = true
			d.ExpectedDone = true
		case !d.ExpectedDone:
			d.Live = true
		}
	}

	fastWindow := in.Now.Before(in.FastUntil)

	switch {
	case d.Live && fastWindow:
		d.Delay = c.Fast
	case d.Live:
		d.Delay = c.Quiet
	case in.Phase == PhaseWaiting:
		d.Delay = c.Waiting
	case in.UnknownRun && fastWindow:
		d.Delay = c.Fast
	default:
		d.Delay = c.Background
	}

	return d
}
