// Package inbound forwards persisted Slack messages to T3: it routes each
// message, queues a conversation for a turn while the slots are taken,
// creates the T3 thread when needed, enriches and sends it.
package inbound

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"app/internal/core"
	"app/internal/enrich"
	"app/internal/store"
)

// Options configures the processor.
type Options struct {
	BotUserID string
	// Allowed reports whether the bot answers in a channel.
	Allowed func(channel core.Channel) bool
	// Retry is the base delay before retrying a failed message.
	Retry       time.Duration
	MaxAttempts int
	// Busy reports whether a conversation's T3 thread has a live run.
	Busy func(convID int64) bool
	// Live returns the conversations whose T3 threads have a live run, and
	// Ready reports that the poller has read each recently active thread
	// since the start, so Live is known.
	Live  func() []core.ConversationKey
	Ready func() bool
	// Slots is how many turns may run at once, and QueueSize how many
	// conversations may wait in line for one.
	Slots     int
	QueueSize int
}

// WakeFunc tells the poller a message was sent to a thread.
type WakeFunc func(ctx context.Context, conv core.Conversation, runID string)

const (
	maxRetryDelay   = 5 * time.Minute
	inboxRetention  = 7 * 24 * time.Hour
	fallbackMessage = "Sorry, I couldn't pass this on to the assistant right now. I'll keep retrying."
	fullMessage     = "I've got a full queue right now and can't pick this up yet. " +
		"Mention me again here in a few minutes, and I'll see everything written in this thread."
	// queuedMessage tells the author of a mention that waits in line its
	// place, from 1.
	queuedMessage = "You're #%d in line: I'm busy with another request and will pick this up when it's your turn."
)

// Processor works through the inbox. Messages of one conversation are handled
// one at a time and in order; conversations run concurrently, and wait in
// line for a slot to start a turn.
type Processor struct {
	store     *store.Store
	slack     core.SlackAPI
	t3        core.T3
	channels  *enrich.ChannelCache
	enrichers []core.Enricher
	wake      WakeFunc
	opts      Options
	queue     *queue
	log       *slog.Logger

	kick chan struct{}
	mu   sync.Mutex
	busy map[core.ConversationKey]bool
	wg   sync.WaitGroup
}

func NewProcessor(st *store.Store, slack core.SlackAPI, t3 core.T3, channels *enrich.ChannelCache,
	enrichers []core.Enricher, wake WakeFunc, opts Options, logger *slog.Logger,
) *Processor {
	return &Processor{
		store:     st,
		slack:     slack,
		t3:        t3,
		channels:  channels,
		enrichers: enrichers,
		wake:      wake,
		opts:      opts,
		queue:     newQueue(opts.Slots, opts.QueueSize, opts.Live, opts.Ready),
		log:       logger.With("component", "inbound"),
		kick:      make(chan struct{}, 1),
		busy:      map[core.ConversationKey]bool{},
	}
}

// Enqueue persists an inbound Slack message. It is the Socket Mode handler:
// the event is acked only after this returns nil.
func (p *Processor) Enqueue(ctx context.Context, msg core.InboundMessage) error {
	inserted, err := p.store.EnqueueInbound(ctx, msg)
	if err != nil {
		return err
	}
	if inserted {
		p.Notify()
	} else {
		p.log.Debug("Duplicate Slack event", "channel", msg.Channel, "ts", msg.TS)
	}

	return nil
}

// Notify wakes the processor, for example when a turn ends and held replies
// can go out.
func (p *Processor) Notify() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// Run processes the inbox until the context ends.
func (p *Processor) Run(ctx context.Context) error {
	ticker := time.NewTicker(p.opts.Retry)
	defer ticker.Stop()

	purge := time.NewTicker(time.Hour)
	defer purge.Stop()

	for {
		p.dispatch(ctx)

		select {
		case <-ctx.Done():
			p.wg.Wait()
			return nil
		case <-p.kick:
		case <-ticker.C:
		case <-purge.C:
			if err := p.store.PurgeInbox(ctx, time.Now().Add(-inboxRetention)); err != nil {
				p.log.Warn("Failed to purge inbox", "error", err)
			}
		}
	}
}

func (p *Processor) dispatch(ctx context.Context) {
	rows, err := p.store.PendingInbound(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Error("Failed to read inbox", "error", err)
		}
		return
	}

	now := time.Now()

	// Group pending rows by conversation, keeping arrival order.
	var keys []core.ConversationKey
	pending := map[core.ConversationKey][]store.InboxRow{}
	for _, row := range rows {
		key := row.Msg.Key()
		if _, ok := pending[key]; !ok {
			keys = append(keys, key)
		}
		pending[key] = append(pending[key], row)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	for _, key := range keys {
		// Only the oldest pending message of a conversation is eligible, so
		// a message that is held or waiting for a retry holds back the ones
		// after it.
		rows := pending[key]
		row := rows[0]
		if p.busy[key] || row.NextAttempt.After(now) {
			continue
		}

		mentionFollows := false
		for _, later := range rows[1:] {
			mentionFollows = mentionFollows || (later.Msg.Mentioned && !later.Parked)
		}
		// A message turned away from a full line waits for a later mention.
		if row.Parked && !mentionFollows {
			continue
		}

		p.busy[key] = true
		p.wg.Add(1)

		go func(row store.InboxRow, followers []store.InboxRow) {
			defer p.wg.Done()

			held := p.handle(ctx, row, followers, mentionFollows)

			p.mu.Lock()
			delete(p.busy, key)
			p.mu.Unlock()

			// A held row is looked at again when the turn ends, a message
			// arrives, or the retry ticker fires; not in a tight loop.
			if !held {
				p.Notify()
			}
		}(row, rows[1:])
	}

	conversations := make(map[core.ConversationKey]bool, len(keys))
	for _, key := range keys {
		conversations[key] = true
	}
	p.queue.keep(conversations)
}

// handle processes one row and reports whether it was held. Followers are
// the conversation's later pending rows.
func (p *Processor) handle(ctx context.Context, row store.InboxRow, followers []store.InboxRow, mentionFollows bool) bool {
	msg := row.Msg
	log := p.log.With("conversation", msg.Key().String(), "ts", msg.TS)

	held, err := p.process(ctx, log, row, followers, mentionFollows)
	if held {
		return true
	}
	if err == nil || ctx.Err() != nil {
		return false
	}

	next := time.Now().Add(p.retryDelay(row.Attempts + 1))
	attempts, retryErr := p.store.RetryInbound(ctx, row.ID, next, err.Error())
	if retryErr != nil {
		log.Error("Failed to schedule retry", "error", retryErr)
		return false
	}
	p.queue.retry(msg.Key(), next)

	// A refused token fails every message the same way until it is renewed,
	// so the message waits for that instead of being given up on.
	var t3Err *core.T3Error
	unauthorized := errors.As(err, &t3Err) && t3Err.Kind == core.T3Unauthorized

	switch {
	case unauthorized:
		log.Error("T3 rejected the MCP token: renew it (docs/t3-mcp-auth.md) and restart the responder; the message waits until then",
			"error", err, "attempts", attempts)
	case attempts >= p.opts.MaxAttempts:
		log.Error("Giving up on Slack message", "error", err, "attempts", attempts)
		if err := p.store.FinishInbound(ctx, row.ID, store.InboxFailed, err.Error()); err != nil {
			log.Error("Failed to close inbox row", "error", err)
		}
		return false
	default:
		log.Warn("Failed to forward Slack message, will retry", "error", err, "attempts", attempts)
	}

	if attempts == 1 && msg.Mentioned {
		reply := core.Reply{Channel: msg.Channel, RootTS: msg.RootTS(), Text: fallbackMessage}
		if _, err := p.slack.PostReply(ctx, reply); err != nil {
			log.Error("Failed to post fallback reply", "error", err)
		}
	}

	return false
}

func (p *Processor) retryDelay(attempt int) time.Duration {
	delay := p.opts.Retry
	for i := 1; i < attempt && delay < maxRetryDelay; i++ {
		delay *= 2
	}

	return min(delay, maxRetryDelay)
}

// process forwards one message. It reports held when the message must wait
// for the turn to end, waits in line for a turn, or waits for a mention after
// the line was full.
func (p *Processor) process(ctx context.Context, log *slog.Logger, row store.InboxRow, followers []store.InboxRow,
	mentionFollows bool,
) (held bool, err error) {
	msg := row.Msg

	channel, err := p.channels.Get(ctx, msg.Channel)
	if err != nil {
		return false, fmt.Errorf("resolve channel: %w", err)
	}
	channelName := channel.Name
	allowed := p.opts.Allowed(channel)

	conv, found, err := p.store.Conversation(ctx, msg.Key())
	if err != nil {
		return false, err
	}

	mapped := found && !conv.Thread.IsZero()
	busy := mapped && p.opts.Busy != nil && p.opts.Busy(conv.ID)
	action := core.Route(core.RouteInput{
		Msg:            msg,
		BotUserID:      p.opts.BotUserID,
		ChannelAllowed: allowed,
		Mapped:         mapped,
		ThreadBusy:     busy,
		MentionFollows: mentionFollows,
		Waited:         !row.QueuedAt.IsZero(),
	})

	switch action.Kind {
	case core.ActionIgnore:
		if !allowed && msg.Mentioned {
			log.Info("Ignoring a mention in a channel the bot does not answer in",
				"channel_name", channelName, "dm", channel.DM, "external", channel.External)
		} else {
			log.Debug("Ignoring Slack message", "reason", action.Reason)
		}
		return false, p.store.FinishInbound(ctx, row.ID, store.InboxIgnored, action.Reason)
	case core.ActionHold:
		log.Debug("Holding Slack reply until the turn ends or a mention arrives", "thread", conv.Thread.ThreadID)
		return true, nil
	}

	// A send to a live run steers it; any other send starts a turn, which
	// takes a slot.
	starting := false
	if !busy {
		start, held, err := p.takeTurn(ctx, log, row, followers, mapped)
		if !start {
			return held, err
		}
		starting = true
		defer func() {
			if starting {
				p.queue.release(msg.Key())
			}
		}()
	}

	if action.Kind == core.ActionCreateAndSend {
		if conv, err = p.ensureThread(ctx, log, msg, channelName); err != nil {
			return false, err
		}
	}

	env := &core.Envelope{
		AuthorID:  msg.User,
		Author:    msg.User,
		Channel:   "#" + channelName,
		TS:        msg.TS,
		Mentioned: msg.Mentioned,
		Text:      msg.Text,
		Files:     slices.Clone(msg.Files),
	}
	p.enrich(ctx, log, conv, msg, env)

	res, err := p.t3.Send(ctx, conv.Thread, core.SendRequest{
		ClientRequestID: msg.SendRequestID(),
		Message:         env.Format(),
		Mode:            action.Mode,
	})
	if err != nil {
		return false, fmt.Errorf("send to t3: %w", err)
	}

	log.Info("Forwarded Slack message to T3", "thread", conv.Thread.ThreadID, "mode", action.Mode, "run", res.RunID)

	// The poller counts the run from here, so the slot passes to it.
	p.wake(ctx, conv, res.RunID)
	p.queue.sent(msg.Key())
	starting = false

	if err := p.store.MarkParticipantsIntroduced(ctx, conv.ID, env.ParticipantIDs()); err != nil {
		log.Warn("Failed to record introduced participants", "error", err)
	}
	if !conv.Seeded {
		if err := p.store.MarkSeeded(ctx, conv.ID); err != nil {
			log.Warn("Failed to mark conversation seeded", "error", err)
		}
	}
	if err := p.store.TouchConversation(ctx, conv.ID); err != nil {
		log.Warn("Failed to record conversation activity", "error", err)
	}
	if err := p.store.FinishInbound(ctx, row.ID, store.InboxDone, ""); err != nil {
		// The row is retried; T3 deduplicates the send by clientRequestId.
		return false, fmt.Errorf("close inbox row: %w", err)
	}

	// A mention that waited in line got its reaction when it took its place.
	if msg.Mentioned && row.QueuedAt.IsZero() {
		p.react(ctx, log, msg)
	}

	return false, nil
}

// takeTurn asks the queue for a turn for the row's conversation. It reports
// start when the row may go out now. Otherwise the row waits in line, or the
// line was full and it was turned away, and held reports whether it stays in
// the inbox.
func (p *Processor) takeTurn(ctx context.Context, log *slog.Logger, row store.InboxRow, followers []store.InboxRow,
	mapped bool,
) (start, held bool, err error) {
	msg := row.Msg
	now := time.Now()
	adm := p.queue.admit(msg.Key(), row.QueuedAt, now)

	switch adm.Admission {
	case core.AdmitStart:
		if adm.Waited {
			log.Info("Starting a turn that waited in line", "waited", now.Sub(adm.Since).Round(time.Second))
			// What the conversation collected while it waited goes out with
			// the turn.
			p.joinLine(ctx, log, followers, adm.Since, 0)
		}
		return true, false, nil

	case core.AdmitWait:
		// Until the poller has read the recently active threads, nobody takes
		// a place; it wakes the processor once it has.
		if adm.Position == 0 {
			return false, true, nil
		}
		if row.QueuedAt.IsZero() {
			log.Info("Waiting in line for a turn", "position", adm.Position)
		}
		p.joinLine(ctx, log, append([]store.InboxRow{row}, followers...), adm.Since, adm.Position)
		return false, true, nil
	}

	// The line is full. A mention is told so; every message is kept for a
	// later mention, either in the inbox or, for a conversation without a T3
	// thread, in the Slack thread that the next mention backfills.
	log.Info("Turning a Slack message away: the line is full", "mention", msg.Mentioned)

	if !mapped {
		p.tellFull(ctx, log, msg)
		return false, false, p.store.FinishInbound(ctx, row.ID, store.InboxIgnored, "queue full")
	}

	for _, r := range append([]store.InboxRow{row}, followers...) {
		if r.Parked || (r.ID != row.ID && !r.Msg.Mentioned) {
			continue
		}
		if err := p.store.ParkInbound(ctx, r.ID); err != nil {
			return false, false, err
		}
		if r.Msg.Mentioned {
			p.tellFull(ctx, log, r.Msg)
		}
	}

	return false, true, nil
}

// joinLine records that the rows wait in line with their conversation since
// that time, and reacts to each mention among them that is new to the line.
// While the conversation waits at a position, the mentions' authors are also
// told it, once each.
func (p *Processor) joinLine(ctx context.Context, log *slog.Logger, rows []store.InboxRow, since time.Time,
	position int,
) {
	var ids []int64
	var mentions []core.InboundMessage
	for _, r := range rows {
		if !r.QueuedAt.IsZero() {
			continue
		}
		ids = append(ids, r.ID)
		if r.Msg.Mentioned {
			mentions = append(mentions, r.Msg)
		}
	}
	if len(ids) == 0 {
		return
	}

	if err := p.store.QueueInbound(ctx, ids, since); err != nil {
		log.Warn("Failed to record messages waiting in line", "error", err)
		return
	}
	told := map[string]bool{}
	for _, msg := range mentions {
		p.react(ctx, log, msg)
		if position > 0 && !told[msg.User] {
			told[msg.User] = true
			p.tellQueued(ctx, log, msg, position)
		}
	}
}

// tellQueued tells the author of a mention that waits in line its place, in
// a note only they see. Slack shows such a note in a thread only once the
// thread has replies, so a mention that starts a thread gets it in the
// channel.
func (p *Processor) tellQueued(ctx context.Context, log *slog.Logger, msg core.InboundMessage, position int) {
	threadTS := ""
	if msg.IsReply() {
		threadTS = msg.RootTS()
	}
	if err := p.slack.PostEphemeral(ctx, msg.Channel, msg.User, threadTS, fmt.Sprintf(queuedMessage, position)); err != nil {
		log.Warn("Failed to tell a mention its place in line", "ts", msg.TS, "error", err)
	}
}

// react acknowledges an accepted mention.
func (p *Processor) react(ctx context.Context, log *slog.Logger, msg core.InboundMessage) {
	if err := p.slack.AddReaction(ctx, msg.Channel, msg.TS, "eyes"); err != nil {
		log.Warn("Failed to add reaction", "ts", msg.TS, "error", err)
	}
}

// tellFull answers a mention turned away from a full line.
func (p *Processor) tellFull(ctx context.Context, log *slog.Logger, msg core.InboundMessage) {
	reply := core.Reply{Channel: msg.Channel, RootTS: msg.RootTS(), Text: fullMessage}
	if _, err := p.slack.PostReply(ctx, reply); err != nil {
		log.Error("Failed to tell a mention that the line is full", "ts", msg.TS, "error", err)
	}
}

// ensureThread maps the conversation to a T3 thread, launching an idle one.
// The mapping is stored before the first send; the stable clientRequestId
// makes a retried launch return the same thread.
func (p *Processor) ensureThread(ctx context.Context, log *slog.Logger, msg core.InboundMessage, channelName string) (core.Conversation, error) {
	conv, err := p.store.CreateConversation(ctx, msg.Key(), channelName)
	if err != nil {
		return conv, err
	}
	if !conv.Thread.IsZero() {
		return conv, nil
	}

	ref, err := p.t3.LaunchIdle(ctx, core.LaunchRequest{
		ClientRequestID: msg.Key().LaunchRequestID(),
		Title:           threadTitle(channelName, msg.Text),
	})
	if err != nil {
		return conv, fmt.Errorf("launch t3 thread: %w", err)
	}

	if err := p.store.SetConversationThread(ctx, conv.ID, ref); err != nil {
		return conv, err
	}
	conv.Thread = ref

	log.Info("Created T3 thread for Slack conversation", "thread", ref.ThreadID, "environment", ref.EnvironmentID)

	return conv, nil
}

// enrich runs the enrichers. Enrichment is best effort: a failed lookup
// must not hold back the user's message.
func (p *Processor) enrich(ctx context.Context, log *slog.Logger, conv core.Conversation, msg core.InboundMessage, env *core.Envelope) {
	for _, e := range p.enrichers {
		if !conv.Seeded {
			if err := e.OnThreadCreate(ctx, conv, msg, env); err != nil {
				log.Warn("Enricher failed", "hook", "thread_create", "enricher", fmt.Sprintf("%T", e), "error", err)
			}
		}
	}

	for _, e := range p.enrichers {
		if err := e.OnMessage(ctx, conv, msg, env); err != nil {
			log.Warn("Enricher failed", "hook", "message", "enricher", fmt.Sprintf("%T", e), "error", err)
		}
	}
}

var (
	slackMarkup = regexp.MustCompile(`<[^>]*>`)
	spaces      = regexp.MustCompile(`\s+`)
)

func threadTitle(channelName, text string) string {
	text = strings.TrimSpace(spaces.ReplaceAllString(slackMarkup.ReplaceAllString(text, ""), " "))

	if runes := []rune(text); len(runes) > 60 {
		text = string(runes[:60]) + "…"
	}
	if text == "" {
		text = "new request"
	}

	return fmt.Sprintf("Slack #%s: %s", channelName, text)
}
