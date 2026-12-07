package outbound

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"app/internal/core"
)

// Status shows a status, such as "is writing...", under each Slack thread
// whose agent is at work, as core.NextStatus decides. The poller reports what
// each read showed and the delivery worker each post. Slack calls run on the
// status worker, so neither waits for Slack.
type Status struct {
	slack core.SlackAPI
	text  string
	log   *slog.Logger

	mu      sync.Mutex
	threads map[slackThread]*statusThread
	kick    chan struct{}

	// warned holds the errors already logged as warnings; repeats go to the
	// debug log. Only the worker touches it.
	warned map[string]bool
}

type slackThread struct{ channel, rootTS string }

type statusThread struct {
	live     bool
	seenAt   time.Time
	setAt    time.Time
	postedAt time.Time
	// dirty marks a thread whose status needs deciding again.
	dirty bool
}

func NewStatus(slack core.SlackAPI, text string, logger *slog.Logger) *Status {
	return &Status{
		slack:   slack,
		text:    text,
		log:     logger.With("component", "status"),
		threads: map[slackThread]*statusThread{},
		kick:    make(chan struct{}, 1),
		warned:  map[string]bool{},
	}
}

// Seen records whether the thread's run is live, as of a read that started at
// that time, or a send made then. A report older than the last one is
// ignored.
func (s *Status) Seen(key core.ConversationKey, live bool, at time.Time) {
	ref := slackThread{key.Channel, key.RootTS}

	s.mu.Lock()
	th := s.threads[ref]
	if th == nil {
		if !live {
			s.mu.Unlock()
			return
		}
		th = &statusThread{}
		s.threads[ref] = th
	}
	if !at.Before(th.seenAt) {
		th.live, th.seenAt, th.dirty = live, at, true
	}
	s.mu.Unlock()

	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Posted records that the bot posted in the thread at that time, which may
// remove the status in Slack.
func (s *Status) Posted(channel, rootTS string, at time.Time) {
	ref := slackThread{channel, rootTS}

	s.mu.Lock()
	defer s.mu.Unlock()

	th := s.threads[ref]
	if th == nil {
		th = &statusThread{}
		s.threads[ref] = th
	}
	th.postedAt = at
}

// Run updates the threads' statuses until the context ends.
func (s *Status) Run(ctx context.Context) error {
	for {
		for ctx.Err() == nil {
			ref, action, ok := s.next(time.Now())
			if !ok {
				break
			}
			s.apply(ctx, ref, action)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-s.kick:
		}
	}
}

// next decides the status of the threads reported since, and returns the
// first change to make. It records the change as made: a set that fails is
// tried again at the next refresh, not on every read.
func (s *Status) next(now time.Time) (slackThread, core.StatusAction, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for ref, th := range s.threads {
		if !th.dirty {
			continue
		}
		th.dirty = false

		action := core.NextStatus(core.StatusInput{
			Live: th.live, SeenAt: th.seenAt, SetAt: th.setAt, PostedAt: th.postedAt, Now: now,
		})
		switch action {
		case core.StatusSet:
			th.setAt = now
		case core.StatusClear:
			th.setAt = time.Time{}
		}
		if !th.live && th.setAt.IsZero() {
			delete(s.threads, ref)
		}
		if action != core.StatusKeep {
			return ref, action, true
		}
	}

	return slackThread{}, core.StatusKeep, false
}

func (s *Status) apply(ctx context.Context, ref slackThread, action core.StatusAction) {
	text := s.text
	if action == core.StatusClear {
		text = ""
	}

	log := s.log.With("channel", ref.channel, "thread_ts", ref.rootTS, "action", action)

	err := s.slack.SetStatus(ctx, ref.channel, ref.rootTS, text)
	switch {
	case err == nil:
		log.Debug("Updated the Slack thread status")
	case ctx.Err() != nil:
	case !s.warned[err.Error()]:
		s.warned[err.Error()] = true
		log.Warn("Failed to update the Slack thread status, which leaves replies unaffected", "error", err)
	default:
		log.Debug("Failed to update the Slack thread status", "error", err)
	}
}
