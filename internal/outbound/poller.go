// Package outbound reads T3 activity for mapped threads and delivers the
// agent's replies to Slack.
package outbound

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"app/internal/core"
	"app/internal/store"
)

// PollOptions configures polling. core.NextPoll applies the cadence.
type PollOptions struct {
	core.PollCadence
	// Recent bounds which idle threads keep a background poll.
	Recent time.Duration

	MaxConcurrent int
}

const (
	maxPagesPerPoll = 20
	failedMessage   = "Sorry, I hit an internal error while working on this and couldn't finish. " +
		"Mention me again to retry, or ask a maintainer for help."
)

// Poller schedules activity reads for every mapped T3 thread.
type Poller struct {
	store      *store.Store
	t3         core.T3
	opts       PollOptions
	onDelivery func()
	log        *slog.Logger

	onIdle func()
	onLive func(key core.ConversationKey, live bool, at time.Time)

	mu      sync.Mutex
	targets map[int64]*target
	// unread holds the threads loaded on start that have not been read yet;
	// nil once they all have, and the poller is ready.
	unread map[int64]bool
	kick   chan struct{}
	sem    chan struct{}
	wg     sync.WaitGroup
}

type target struct {
	conv          core.Conversation
	next          time.Time
	fastUntil     time.Time
	expectedRun   string
	expectedSince time.Time
	// unknownRun is set when a send did not report its run ID; the fast
	// window then stands in for waiting on the run to appear.
	unknownRun bool
	busy       bool
	rewake     bool
	// live reports a run in progress, as of the last poll or send.
	live bool
}

func NewPoller(st *store.Store, t3 core.T3, opts PollOptions, onDelivery func(), logger *slog.Logger) *Poller {
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}

	return &Poller{
		store:      st,
		t3:         t3,
		opts:       opts,
		onDelivery: onDelivery,
		log:        logger.With("component", "poller"),
		targets:    map[int64]*target{},
		unread:     map[int64]bool{},
		kick:       make(chan struct{}, 1),
		sem:        make(chan struct{}, opts.MaxConcurrent),
	}
}

// OnIdle registers a callback for when a thread's run ends, and for when the
// poller becomes ready. Call it before Run.
func (p *Poller) OnIdle(fn func()) {
	p.onIdle = fn
}

// OnLive registers a callback for each send and each successful read: whether
// the thread's run is live, and when the send was made or the read started.
// Call it before Run.
func (p *Poller) OnLive(fn func(key core.ConversationKey, live bool, at time.Time)) {
	p.onLive = fn
}

// Busy reports whether the conversation's thread has a live run. A send
// counts as live until a poll shows otherwise.
func (p *Poller) Busy(convID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	t := p.targets[convID]

	return t != nil && t.live
}

// Live returns the conversations whose threads have a live run.
func (p *Poller) Live() []core.ConversationKey {
	p.mu.Lock()
	defer p.mu.Unlock()

	var out []core.ConversationKey
	for _, t := range p.targets {
		if t.live {
			out = append(out, t.conv.Key)
		}
	}

	return out
}

// Ready reports that every recently active thread has been read once since
// the start, successfully or not, so Live is known.
func (p *Poller) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.unread == nil
}

func (p *Poller) kickLoop() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// Wake switches a thread to fast polling after a message was sent to it.
func (p *Poller) Wake(ctx context.Context, conv core.Conversation, runID string) {
	if runID != "" {
		if err := p.store.SetExpectedRun(ctx, conv.ID, runID); err != nil {
			p.log.Warn("Failed to persist expected run", "conversation", conv.Key, "error", err)
		}
	}

	now := time.Now()

	p.mu.Lock()
	t := p.targets[conv.ID]
	if t == nil {
		t = &target{}
		p.targets[conv.ID] = t
	}
	t.conv = conv
	t.expectedRun = runID
	t.expectedSince = now
	t.unknownRun = runID == ""
	t.fastUntil = now.Add(p.opts.FastFor)
	t.next = now
	t.live = true
	if t.busy {
		t.rewake = true
	}
	p.mu.Unlock()

	if p.onLive != nil {
		p.onLive(conv.Key, true, now)
	}

	p.kickLoop()
}

// Run polls until the context ends. On start it catches up on every recently
// active thread, which also covers replies missed while the adapter was down.
func (p *Poller) Run(ctx context.Context) error {
	if err := p.refresh(ctx); err != nil {
		return err
	}

	p.mu.Lock()
	ready := len(p.unread) == 0
	if ready {
		p.unread = nil
	}
	p.mu.Unlock()
	if ready && p.onIdle != nil {
		p.onIdle()
	}

	refresh := time.NewTicker(max(p.opts.Background*10, time.Minute))
	defer refresh.Stop()

	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		wait := p.dispatchDue(ctx)
		timer.Reset(wait)

		select {
		case <-ctx.Done():
			p.wg.Wait()
			return nil
		case <-p.kick:
		case <-timer.C:
		case <-refresh.C:
			if err := p.refresh(ctx); err != nil {
				p.log.Warn("Failed to refresh poll targets", "error", err)
			}
		}
	}
}

// refresh adds recently active threads and drops idle ones that went quiet.
func (p *Poller) refresh(ctx context.Context) error {
	now := time.Now()

	active, err := p.store.ActiveConversations(ctx, now.Add(-p.opts.Recent))
	if err != nil {
		return err
	}

	keep := map[int64]bool{}

	p.mu.Lock()
	defer p.mu.Unlock()

	for _, conv := range active {
		keep[conv.ID] = true
		if _, ok := p.targets[conv.ID]; ok {
			continue
		}

		st, err := p.store.PollState(ctx, conv.ID)
		if err != nil {
			return err
		}
		p.targets[conv.ID] = &target{conv: conv, next: now, expectedRun: st.ExpectedRunID, expectedSince: now}
		if p.unread != nil {
			p.unread[conv.ID] = true
		}
	}

	for id, t := range p.targets {
		if !keep[id] && !t.busy && now.After(t.fastUntil) {
			delete(p.targets, id)
		}
	}

	return nil
}

// dispatchDue starts polls that are due and returns how long to wait for the
// next one.
func (p *Poller) dispatchDue(ctx context.Context) time.Duration {
	now := time.Now()
	wait := p.opts.Background

	p.mu.Lock()
	defer p.mu.Unlock()

	for _, t := range p.targets {
		if t.busy {
			continue
		}
		if t.next.After(now) {
			wait = min(wait, t.next.Sub(now))
			continue
		}

		select {
		case p.sem <- struct{}{}:
		default:
			return p.opts.Fast
		}

		t.busy = true
		p.wg.Add(1)
		go p.poll(ctx, t)
	}

	return wait
}

func (p *Poller) poll(ctx context.Context, t *target) {
	defer p.wg.Done()

	p.mu.Lock()
	conv := t.conv
	p.mu.Unlock()

	started := time.Now()
	act, err := p.drain(ctx, conv)
	now := time.Now()

	p.mu.Lock()
	var (
		decision core.PollDecision
		ended    bool
	)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("Failed to read T3 activity", "conversation", conv.Key, "thread", conv.Thread.ThreadID, "error", err)
		}
		t.next = now.Add(p.opts.Quiet)
	} else {
		decision = core.NextPoll(p.opts.PollCadence, core.PollInput{
			Phase:         act.Phase,
			Runs:          act.Runs,
			ExpectedRun:   t.expectedRun,
			ExpectedSince: t.expectedSince,
			UnknownRun:    t.unknownRun,
			FastUntil:     t.fastUntil,
			Now:           now,
		})
		t.next = now.Add(decision.Delay)
		ended = t.live && !decision.Live
		t.live = decision.Live
	}
	expected := t.expectedRun
	if decision.ExpectedDone {
		t.expectedRun = ""
	}
	t.busy = false
	if t.rewake {
		t.rewake = false
		t.next = now
	}
	ready := p.markRead(conv.ID)
	p.mu.Unlock()

	<-p.sem

	if decision.ExpectedMissing {
		p.log.Warn("Expected run never appeared", "conversation", conv.Key, "run", expected)
	}
	if decision.ExpectedFailed {
		p.log.Error("T3 run failed", "conversation", conv.Key, "thread", conv.Thread.ThreadID, "run", expected)
		queued, err := p.store.RecordFailure(ctx, conv, expected, failedMessage)
		if err != nil && ctx.Err() == nil {
			p.log.Warn("Failed to queue run failure notice", "conversation", conv.Key, "run", expected, "error", err)
		} else if queued {
			p.onDelivery()
		}
	} else if decision.ExpectedDone {
		if err := p.store.SetExpectedRun(ctx, conv.ID, ""); err != nil && ctx.Err() == nil {
			p.log.Warn("Failed to clear expected run", "conversation", conv.Key, "run", expected, "error", err)
		}
	}

	if err == nil && p.onLive != nil {
		p.onLive(conv.Key, decision.Live, started)
	}
	if (ended || ready) && p.onIdle != nil {
		p.onIdle()
	}

	p.kickLoop()
}

// markRead records a thread's first read since the start, and reports
// whether the poller became ready. Call it with p.mu held.
func (p *Poller) markRead(convID int64) bool {
	if p.unread == nil {
		return false
	}
	delete(p.unread, convID)
	if len(p.unread) > 0 {
		return false
	}
	p.unread = nil

	return true
}

// drain reads activity from the durable cursor until the end, records
// replies and advances the cursor, a page at a time.
func (p *Poller) drain(ctx context.Context, conv core.Conversation) (core.Activity, error) {
	st, err := p.store.PollState(ctx, conv.ID)
	if err != nil {
		return core.Activity{}, err
	}

	after := st.Cursor
	var last core.Activity

	for range maxPagesPerPoll {
		act, err := p.t3.ReadActivity(ctx, conv.Thread, after)
		if err != nil {
			return last, err
		}

		if len(act.Replies) > 0 || act.Cursor != after {
			n, err := p.store.RecordActivity(ctx, conv, act.Replies, act.Cursor)
			if err != nil {
				return act, err
			}
			if n > 0 {
				p.log.Info("Queued replies for Slack", "conversation", conv.Key, "count", n)
				p.onDelivery()
			}
		}

		last = act
		if !act.More {
			break
		}
		after = act.Cursor
	}

	return last, nil
}
