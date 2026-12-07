package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// SlackAPI is the outbound Slack Web API port.
type SlackAPI interface {
	// PostReply posts into the thread and tags the post with the delivery key
	// as message metadata, so FindReply can reconcile uncertain posts.
	PostReply(ctx context.Context, r Reply) (ts string, err error)
	FindReply(ctx context.Context, channel, rootTS, deliveryKey string) (ts string, found bool, err error)
	AddReaction(ctx context.Context, channel, ts, emoji string) error
	// PostEphemeral posts a message that only the user sees, in the thread
	// when threadTS is set, else in the channel. Slack shows it in a thread
	// only once the thread has replies, and only while the user is active.
	PostEphemeral(ctx context.Context, channel, user, threadTS, text string) error
	// SetStatus marks the thread as one the bot works on, until it is cleared
	// or Slack's timeout removes it, and perhaps until the bot posts. Slack
	// shows its own label, not the text. An empty status clears it.
	SetStatus(ctx context.Context, channel, rootTS, status string) error
	User(ctx context.Context, id string) (Participant, error)
	Channel(ctx context.Context, id string) (Channel, error)
	ThreadMessages(ctx context.Context, channel, rootTS string) ([]HistoryMessage, error)
	// DownloadFile writes a shared file's content to w.
	DownloadFile(ctx context.Context, f File, w io.Writer) error
}

// T3 is the T3 orchestration port. It speaks the responder's terms; T3's
// statuses, payloads and paging stay in the adapter
// (docs/adr/0004-t3-port-in-the-responders-terms.md). Its errors are
// *T3Error.
type T3 interface {
	LaunchIdle(ctx context.Context, req LaunchRequest) (ThreadRef, error)
	Send(ctx context.Context, thread ThreadRef, req SendRequest) (SendResult, error)
	// ReadActivity reads the thread after the cursor: the agent's replies to
	// Slack, the thread's phase and its recent runs.
	ReadActivity(ctx context.Context, thread ThreadRef, after Cursor) (Activity, error)
}

// T3ErrorKind classifies a failed T3 call.
type T3ErrorKind int

const (
	// T3Unavailable could not reach T3, or T3 failed; a retry may work.
	T3Unavailable T3ErrorKind = iota
	// T3Unauthorized was refused the token. No call works until the token is
	// renewed and the responder restarted.
	T3Unauthorized
	// T3Rejected was refused by T3, such as a tool error.
	T3Rejected
)

func (k T3ErrorKind) String() string {
	switch k {
	case T3Unauthorized:
		return "unauthorized"
	case T3Rejected:
		return "rejected"
	default:
		return "unavailable"
	}
}

// T3Error is returned by the T3 port.
type T3Error struct {
	Kind T3ErrorKind
	Err  error
}

func (e *T3Error) Error() string {
	return e.Err.Error()
}

func (e *T3Error) Unwrap() error {
	return e.Err
}

// ClassifyT3Error returns the T3 error kind, treating unknown errors as T3
// being unavailable.
func ClassifyT3Error(err error) *T3Error {
	var te *T3Error
	if errors.As(err, &te) {
		return te
	}

	return &T3Error{Kind: T3Unavailable, Err: err}
}

// Enricher adds context to the envelope sent to T3. Hooks must only add
// structured data; the envelope formatter owns the text.
type Enricher interface {
	OnThreadCreate(ctx context.Context, conv Conversation, msg InboundMessage, env *Envelope) error
	OnMessage(ctx context.Context, conv Conversation, msg InboundMessage, env *Envelope) error
}

// DeliveryErrorKind classifies a failed Slack post.
type DeliveryErrorKind int

const (
	// PostRetryable failed before Slack accepted the post.
	PostRetryable DeliveryErrorKind = iota
	// PostUncertain may or may not have been posted (timeout, dropped connection).
	PostUncertain
	// PostPermanent will not succeed on retry.
	PostPermanent
)

// DeliveryError is returned by SlackAPI.PostReply.
type DeliveryError struct {
	Kind       DeliveryErrorKind
	RetryAfter time.Duration
	Err        error
}

func (e *DeliveryError) Error() string {
	return fmt.Sprintf("slack delivery (kind %d): %v", e.Kind, e.Err)
}

func (e *DeliveryError) Unwrap() error {
	return e.Err
}

// ClassifyDeliveryError returns the delivery error kind, treating unknown
// errors as uncertain so they are reconciled before any retry.
func ClassifyDeliveryError(err error) *DeliveryError {
	var de *DeliveryError
	if errors.As(err, &de) {
		return de
	}

	return &DeliveryError{Kind: PostUncertain, Err: err}
}
