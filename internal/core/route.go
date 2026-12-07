package core

// ActionKind is what the inbound pipeline does with a Slack message.
type ActionKind int

const (
	ActionIgnore ActionKind = iota
	// ActionCreateAndSend creates the T3 thread, then forwards the message.
	ActionCreateAndSend
	// ActionSend forwards the message to the mapped T3 thread.
	ActionSend
	// ActionHold keeps the message in the inbox until the turn ends or a
	// mention arrives, so chatter does not interrupt the agent mid-turn.
	ActionHold
)

func (k ActionKind) String() string {
	switch k {
	case ActionCreateAndSend:
		return "create_and_send"
	case ActionSend:
		return "send"
	case ActionHold:
		return "hold"
	default:
		return "ignore"
	}
}

// Action is the routing decision for one message.
type Action struct {
	Kind   ActionKind
	Mode   SendMode
	Reason string
}

// RouteInput is everything the routing table looks at.
type RouteInput struct {
	Msg            InboundMessage
	BotUserID      string
	ChannelAllowed bool
	Mapped         bool
	// ThreadBusy reports a live run on the mapped T3 thread.
	ThreadBusy bool
	// MentionFollows reports a later mention of the bot waiting in the inbox
	// for the same conversation.
	MentionFollows bool
	// Waited reports that the message waited in line with its conversation,
	// so it goes out with the turn the conversation started.
	Waited bool
}

// Slack subtypes that carry a normal user message. Every other subtype
// (edits, deletions, joins, bot messages) is ignored.
var routableSubTypes = map[string]bool{
	"":                 true,
	"thread_broadcast": true,
	"file_share":       true,
}

// Route is the single decision table for inbound Slack messages. Every send
// uses auto, so T3 sees messages in Slack order. A send that would start a
// turn goes through the queue first (Admit).
//
//	mention, unmapped               → create T3 thread, send
//	mention, mapped                 → send (starts a turn, or steers the running one)
//	non-mention, mapped, turn idle  → send (the agent decides whether to answer)
//	non-mention, mapped, turn live  → hold until the turn ends or a mention follows,
//	                                  unless it waited in line for this turn
//	non-mention, unmapped           → ignore
func Route(in RouteInput) Action {
	msg := in.Msg

	switch {
	case !in.ChannelAllowed:
		return Action{Kind: ActionIgnore, Reason: "channel not allowed"}
	case msg.BotID != "" || msg.SubType == "bot_message":
		return Action{Kind: ActionIgnore, Reason: "bot message"}
	case in.BotUserID != "" && msg.User == in.BotUserID:
		return Action{Kind: ActionIgnore, Reason: "own message"}
	case !routableSubTypes[msg.SubType]:
		return Action{Kind: ActionIgnore, Reason: "unsupported subtype " + msg.SubType}
	case msg.User == "":
		return Action{Kind: ActionIgnore, Reason: "no author"}
	}

	switch {
	case msg.Mentioned && !in.Mapped:
		return Action{Kind: ActionCreateAndSend, Mode: SendAuto, Reason: "mention starts conversation"}
	case msg.Mentioned:
		return Action{Kind: ActionSend, Mode: SendAuto, Reason: "mention in mapped thread"}
	case !in.Mapped:
		return Action{Kind: ActionIgnore, Reason: "no mention and no mapped thread"}
	case in.ThreadBusy && !in.MentionFollows && !in.Waited:
		return Action{Kind: ActionHold, Reason: "turn in progress"}
	default:
		return Action{Kind: ActionSend, Mode: SendAuto, Reason: "reply in mapped thread"}
	}
}
