// Package core holds the domain types, ports and pure decision logic of the
// Slack responder. Nothing in this package performs I/O.
package core

import (
	"fmt"
	"strings"
	"time"
)

// ConversationKey identifies one Slack conversation: a root message and its
// thread replies.
type ConversationKey struct {
	Team    string
	Channel string
	RootTS  string
}

func (k ConversationKey) String() string {
	return k.Team + "/" + k.Channel + "/" + k.RootTS
}

// LaunchRequestID is the stable T3 clientRequestId used when creating the T3
// thread for this conversation, so retries after a crash reuse the same thread.
func (k ConversationKey) LaunchRequestID() string {
	return fmt.Sprintf("slack:%s:%s:%s", k.Team, k.Channel, k.RootTS)
}

// InboundMessage is a Slack message normalised from either an app_mention or
// a message event. Both events for the same message share a Key.
type InboundMessage struct {
	Team      string `json:"team"`
	Channel   string `json:"channel"`
	User      string `json:"user"`
	BotID     string `json:"bot_id,omitempty"`
	SubType   string `json:"subtype,omitempty"`
	TS        string `json:"ts"`
	ThreadTS  string `json:"thread_ts,omitempty"`
	Text      string `json:"text"`
	Files     []File `json:"files,omitempty"`
	Mentioned bool   `json:"mentioned"`
}

// File is a file shared with a Slack message. The envelope describes it, and
// the file enricher adds where it is saved and a preview of a text file.
type File struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Mimetype string `json:"mimetype,omitempty"`
	Size     int    `json:"size,omitempty"`
	// URL is the private download URL, which needs the bot token. It is empty
	// for external files, such as Google Drive links.
	URL string `json:"url,omitempty"`
	// Content is filled in while the message is forwarded; it is never
	// persisted.
	Content *FileContent `json:"-"`
}

// FileContent is what the agent gets of a file besides its description.
type FileContent struct {
	// Path is where the whole file is saved, the same in the agent's sandbox
	// and on the T3 host.
	Path string
	// Text previews a text file: the whole file, or its start when Omitted
	// is set.
	Text string
	// Tail is the end of a file that was cut: Omitted bytes are left out
	// between Text and Tail.
	Tail    string
	Omitted int
}

// RootTS is the timestamp of the conversation root: the thread timestamp for
// replies, the message's own timestamp otherwise.
func (m InboundMessage) RootTS() string {
	if m.ThreadTS != "" {
		return m.ThreadTS
	}

	return m.TS
}

// IsReply reports whether the message is a reply inside an existing thread.
func (m InboundMessage) IsReply() bool {
	return m.ThreadTS != "" && m.ThreadTS != m.TS
}

func (m InboundMessage) Key() ConversationKey {
	return ConversationKey{Team: m.Team, Channel: m.Channel, RootTS: m.RootTS()}
}

// SendRequestID is the stable T3 clientRequestId for forwarding this message.
func (m InboundMessage) SendRequestID() string {
	return fmt.Sprintf("slack:%s:%s:%s", m.Team, m.Channel, m.TS)
}

// MentionsUser reports whether the Slack-encoded text mentions the user, in
// either the <@U123> or the legacy <@U123|name> form.
func MentionsUser(text, userID string) bool {
	if userID == "" {
		return false
	}

	return strings.Contains(text, "<@"+userID+">") || strings.Contains(text, "<@"+userID+"|")
}

// ThreadRef addresses a T3 thread.
type ThreadRef struct {
	EnvironmentID string
	ThreadID      string
}

func (r ThreadRef) IsZero() bool {
	return r.ThreadID == ""
}

// Channel is a Slack channel's name and the kind of channel it is.
type Channel struct {
	Name string
	// DM is a direct message or a group direct message.
	DM bool
	// External is shared, or invited to be shared, with another organisation
	// (Slack Connect).
	External bool
}

// Conversation is the persisted mapping between a Slack conversation and its
// T3 thread.
type Conversation struct {
	ID          int64
	Key         ConversationKey
	ChannelName string
	Thread      ThreadRef
	// Seeded is set once T3 accepted the first message, which carries the
	// thread context (backfill). Until then every send re-runs the
	// OnThreadCreate enrichers.
	Seeded    bool
	CreatedAt time.Time
}

// Participant is a Slack user profile introduced to the agent.
type Participant struct {
	ID string
	// Name is how Slack shows the user: the display name when set.
	Name     string
	FullName string
	Email    string
	Title    string
	TZ       string
	// Fields are the configured custom profile fields that have a value, by
	// envelope attribute.
	Fields map[string]string
}

// HistoryMessage is an earlier Slack message included for context.
type HistoryMessage struct {
	AuthorID string
	Author   string
	BotID    string
	TS       string
	Text     string
	Files    []File
}

// SendMode is how a message joins its T3 thread.
type SendMode int

// SendAuto starts a turn on an idle thread and steers a running one. It is
// the only mode the adapter uses: mixing it with a mode that waits for the
// turn to end lets a steered mention overtake replies sent before it.
const SendAuto SendMode = iota + 1

func (m SendMode) String() string {
	if m == SendAuto {
		return "auto"
	}

	return fmt.Sprintf("SendMode(%d)", int(m))
}

// LaunchRequest creates an idle T3 thread.
type LaunchRequest struct {
	ClientRequestID string
	Title           string
}

// SendRequest forwards a message to a T3 thread.
type SendRequest struct {
	ClientRequestID string
	Message         string
	Mode            SendMode
}

// SendResult is what T3 reports after accepting a message. RunID may be empty
// when T3 does not report it.
type SendResult struct {
	RunID string
}

// Cursor marks how far a thread's activity has been read. Its meaning belongs
// to the T3 adapter: the responder stores it and passes it back. A later
// cursor is never smaller than an earlier one.
type Cursor int64

// CursorStart reads a thread from its first activity.
const CursorStart Cursor = -1

// ThreadPhase is what a T3 thread is doing, as far as polling is concerned.
type ThreadPhase int

const (
	// PhaseIdle has no run in progress and nothing awaited.
	PhaseIdle ThreadPhase = iota
	// PhaseLive has a run in progress or about to start.
	PhaseLive
	// PhaseWaiting has no run in progress but waits on background work.
	PhaseWaiting
)

func (p ThreadPhase) String() string {
	switch p {
	case PhaseLive:
		return "live"
	case PhaseWaiting:
		return "waiting"
	default:
		return "idle"
	}
}

// RunState is what one T3 run (turn) is doing, as far as the responder is
// concerned.
type RunState int

const (
	// RunLive is a run still in progress or queued to start.
	RunLive RunState = iota
	// RunDone is a run that ended without failing.
	RunDone
	// RunFailed is a run that ended in failure.
	RunFailed
)

func (s RunState) String() string {
	switch s {
	case RunDone:
		return "done"
	case RunFailed:
		return "failed"
	default:
		return "live"
	}
}

// Done reports that the run produces no further activity.
func (s RunState) Done() bool {
	return s != RunLive
}

// Run is one T3 run (turn).
type Run struct {
	ID    string
	State RunState
}

// AgentReply is a message the agent asked to post in the Slack thread.
type AgentReply struct {
	// ItemID identifies the reply in its T3 thread, so a reply read twice is
	// posted once.
	ItemID  string
	Message string
}

// Activity is what one read of a T3 thread found after a cursor.
type Activity struct {
	Phase ThreadPhase
	// Runs are the thread's recent runs.
	Runs []Run
	// Replies may include replies after Cursor, when an unresolved item holds
	// the cursor back; they come again on the next read.
	Replies []AgentReply
	// Cursor is how far every item is resolved.
	Cursor Cursor
	// More reports more activity after Cursor, ready to read now.
	More bool
}

// Reply is a message the delivery worker posts into a Slack thread.
type Reply struct {
	Channel     string
	RootTS      string
	Text        string
	DeliveryKey string
}

// Delivery statuses. A delivery left in DeliverySending after a crash is
// reconciled like an uncertain one.
const (
	DeliveryPending   = "pending"
	DeliverySending   = "sending"
	DeliveryUncertain = "uncertain"
	DeliverySent      = "sent"
	DeliveryFailed    = "failed"
)

// Delivery is a claimed reply waiting to be posted to Slack.
type Delivery struct {
	ID             int64
	Key            string
	ConversationID int64
	Channel        string
	RootTS         string
	Message        string
	Status         string
	// Attempts counts claims, including the current one.
	Attempts int
}

// DeliveryKey is the idempotency key of a reply: one Slack post per T3 item.
func DeliveryKey(ref ThreadRef, itemID string) string {
	return ref.EnvironmentID + "/" + ref.ThreadID + "/" + itemID
}
