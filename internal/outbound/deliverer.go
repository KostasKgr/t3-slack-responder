package outbound

import (
	"context"
	"log/slog"
	"time"

	"app/internal/core"
	"app/internal/store"
)

// DeliveryOptions configures the delivery worker.
type DeliveryOptions struct {
	// Interval between scans, and the base of the retry backoff.
	Interval    time.Duration
	MaxAttempts int
	// Lease must outlast one Slack call, so a live worker's send is never
	// taken for a crashed one.
	Lease time.Duration
}

const maxBackoff = time.Minute

// Deliverer posts recorded replies to their Slack threads, at most once per
// T3 item.
type Deliverer struct {
	store *store.Store
	slack core.SlackAPI
	opts  DeliveryOptions
	log   *slog.Logger
	kick  chan struct{}

	onPosted func(channel, rootTS string, at time.Time)
}

func NewDeliverer(st *store.Store, slack core.SlackAPI, opts DeliveryOptions, logger *slog.Logger) *Deliverer {
	return &Deliverer{
		store: st,
		slack: slack,
		opts:  opts,
		log:   logger.With("component", "deliverer"),
		kick:  make(chan struct{}, 1),
	}
}

// OnPosted registers a callback for each reply posted to Slack, with when the
// post was done. Call it before Run.
func (d *Deliverer) OnPosted(fn func(channel, rootTS string, at time.Time)) {
	d.onPosted = fn
}

// Notify wakes the worker after new deliveries were recorded.
func (d *Deliverer) Notify() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Run delivers until the context ends.
func (d *Deliverer) Run(ctx context.Context) error {
	ticker := time.NewTicker(d.opts.Interval)
	defer ticker.Stop()

	for {
		for ctx.Err() == nil && d.deliverOne(ctx) {
		}

		select {
		case <-ctx.Done():
			return nil
		case <-d.kick:
		case <-ticker.C:
		}
	}
}

func (d *Deliverer) backoff(attempts int) time.Duration {
	delay := d.opts.Interval
	for i := 1; i < attempts && delay < maxBackoff; i++ {
		delay *= 2
	}

	return min(delay, maxBackoff)
}

// deliverOne handles one due delivery and reports whether there was one.
func (d *Deliverer) deliverOne(ctx context.Context) bool {
	del, ok, err := d.store.ClaimDelivery(ctx, d.opts.Lease)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Error("Failed to claim delivery", "error", err)
		}
		return false
	}
	if !ok {
		return false
	}

	log := d.log.With("delivery", del.Key, "channel", del.Channel, "thread_ts", del.RootTS, "attempt", del.Attempts)

	// A send that timed out or crashed may have landed: look before posting.
	if del.Status == core.DeliverySending || del.Status == core.DeliveryUncertain {
		ts, found, err := d.slack.FindReply(ctx, del.Channel, del.RootTS, del.Key)
		if err != nil {
			log.Warn("Failed to reconcile uncertain delivery", "error", err)
			d.retry(ctx, log, del, core.DeliveryUncertain, d.backoff(del.Attempts), err)
			return true
		}
		if found {
			log.Info("Reconciled delivery already in Slack", "slack_ts", ts)
			d.markSent(ctx, log, del, ts)
			return true
		}
	}

	if del.Attempts > d.opts.MaxAttempts {
		log.Error("Giving up on delivery")
		if err := d.store.FailDelivery(ctx, del.ID, "max attempts reached"); err != nil {
			log.Error("Failed to record failed delivery", "error", err)
		}
		return true
	}

	if err := d.store.MarkSending(ctx, del.ID); err != nil {
		log.Error("Failed to mark delivery sending", "error", err)
		return false
	}

	ts, err := d.slack.PostReply(ctx, core.Reply{Channel: del.Channel, RootTS: del.RootTS, Text: del.Message, DeliveryKey: del.Key})
	if err == nil {
		if d.onPosted != nil {
			d.onPosted(del.Channel, del.RootTS, time.Now())
		}
		log.Info("Delivered reply to Slack", "slack_ts", ts)
		d.markSent(ctx, log, del, ts)
		return true
	}

	de := core.ClassifyDeliveryError(err)
	switch de.Kind {
	case core.PostRetryable:
		log.Warn("Slack post failed, retrying", "error", err, "retry_after", de.RetryAfter)
		d.retry(ctx, log, del, core.DeliveryPending, max(de.RetryAfter, d.backoff(del.Attempts)), err)
	case core.PostUncertain:
		log.Warn("Slack post outcome unknown, reconciling before retry", "error", err)
		d.retry(ctx, log, del, core.DeliveryUncertain, d.backoff(del.Attempts), err)
	default:
		log.Error("Slack post failed permanently", "error", err)
		if err := d.store.FailDelivery(ctx, del.ID, err.Error()); err != nil {
			log.Error("Failed to record failed delivery", "error", err)
		}
	}

	return true
}

func (d *Deliverer) markSent(ctx context.Context, log *slog.Logger, del core.Delivery, ts string) {
	if err := d.store.MarkSent(ctx, del.ID, ts); err != nil {
		log.Error("Failed to record sent delivery", "error", err)
	}
}

func (d *Deliverer) retry(ctx context.Context, log *slog.Logger, del core.Delivery, status string, after time.Duration, cause error) {
	if err := d.store.RetryDelivery(ctx, del.ID, status, time.Now().Add(after), cause.Error()); err != nil {
		log.Error("Failed to schedule delivery retry", "error", err)
	}
}
