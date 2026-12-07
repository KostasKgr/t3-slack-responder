package core

import "time"

// StatusRefresh is how often a shown thread status is set again while the
// agent works. Slack may remove the status two minutes after it was set if
// the bot posts nothing (docs/t3-protocol.md#slack-thread-status).
const StatusRefresh = time.Minute

// StatusAction is what to do with a Slack thread's status.
type StatusAction int

const (
	// StatusKeep leaves the status as it is.
	StatusKeep StatusAction = iota
	// StatusSet shows the status, or shows it again.
	StatusSet
	// StatusClear removes the status.
	StatusClear
)

func (a StatusAction) String() string {
	switch a {
	case StatusSet:
		return "set"
	case StatusClear:
		return "clear"
	default:
		return "keep"
	}
}

// StatusInput is everything the thread status looks at.
type StatusInput struct {
	// Live reports that the agent is at work: the thread's last read showed a
	// live run, or a send just started one.
	Live bool
	// SeenAt is when that read started, or when the send was made.
	SeenAt time.Time
	// SetAt is when the status was last set; zero when it was cleared since,
	// or never set.
	SetAt time.Time
	// PostedAt is when the bot last posted in the thread, which removes the
	// status in Slack.
	PostedAt time.Time
	Now      time.Time
}

// NextStatus decides a Slack thread's status after a read, a send or a post:
//
//	live, not shown since the last post, seen after it → set
//	live, shown for StatusRefresh                       → set again
//	not live, set                                       → clear
//	otherwise                                           → keep
//
// After a post, only a read that started after it shows the status again, so
// a reply that ends the run is not followed by the status. A thread whose
// reads fail sees no refresh, so Slack's timeout removes the status.
func NextStatus(in StatusInput) StatusAction {
	shown := !in.SetAt.IsZero() && in.SetAt.After(in.PostedAt)

	switch {
	case in.Live && !shown && in.SeenAt.After(in.PostedAt):
		return StatusSet
	case in.Live && shown && in.Now.Sub(in.SetAt) >= StatusRefresh:
		return StatusSet
	case !in.Live && !in.SetAt.IsZero():
		return StatusClear
	default:
		return StatusKeep
	}
}
