package core

import "testing"

func TestRoute(t *testing.T) {
	const bot = "UBOT"

	user := InboundMessage{Team: "T1", Channel: "C1", User: "U1", TS: "2.0", ThreadTS: "1.0", Text: "hi"}
	mention := user
	mention.Mentioned = true

	with := func(m InboundMessage, f func(*InboundMessage)) InboundMessage {
		f(&m)
		return m
	}

	tests := []struct {
		name string
		in   RouteInput
		want ActionKind
		mode SendMode
	}{
		{"mention unmapped creates", RouteInput{Msg: mention, BotUserID: bot, ChannelAllowed: true}, ActionCreateAndSend, SendAuto},
		{"mention mapped sends auto", RouteInput{Msg: mention, BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionSend, SendAuto},
		{"reply mapped idle sends", RouteInput{Msg: user, BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionSend, SendAuto},
		{"reply mapped busy holds", RouteInput{Msg: user, BotUserID: bot, ChannelAllowed: true, Mapped: true, ThreadBusy: true}, ActionHold, 0},
		{"reply mapped busy with mention after sends", RouteInput{Msg: user, BotUserID: bot, ChannelAllowed: true, Mapped: true, ThreadBusy: true, MentionFollows: true}, ActionSend, SendAuto},
		{"reply mapped busy that waited in line sends", RouteInput{Msg: user, BotUserID: bot, ChannelAllowed: true, Mapped: true, ThreadBusy: true, Waited: true}, ActionSend, SendAuto},
		{"mention mapped busy sends", RouteInput{Msg: mention, BotUserID: bot, ChannelAllowed: true, Mapped: true, ThreadBusy: true}, ActionSend, SendAuto},
		{"reply unmapped busy ignored", RouteInput{Msg: user, BotUserID: bot, ChannelAllowed: true, ThreadBusy: true}, ActionIgnore, 0},
		{"reply unmapped ignored", RouteInput{Msg: user, BotUserID: bot, ChannelAllowed: true}, ActionIgnore, 0},
		{"channel not allowed", RouteInput{Msg: mention, BotUserID: bot, ChannelAllowed: false, Mapped: true}, ActionIgnore, 0},
		{"bot message", RouteInput{Msg: with(mention, func(m *InboundMessage) { m.BotID = "B1" }), BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionIgnore, 0},
		{"own message", RouteInput{Msg: with(mention, func(m *InboundMessage) { m.User = bot }), BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionIgnore, 0},
		{"edit ignored", RouteInput{Msg: with(mention, func(m *InboundMessage) { m.SubType = "message_changed" }), BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionIgnore, 0},
		{"thread broadcast routed", RouteInput{Msg: with(mention, func(m *InboundMessage) { m.SubType = "thread_broadcast" }), BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionSend, SendAuto},
		{"file share routed", RouteInput{Msg: with(user, func(m *InboundMessage) { m.SubType = "file_share" }), BotUserID: bot, ChannelAllowed: true, Mapped: true}, ActionSend, SendAuto},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Route(tt.in)
			if got.Kind != tt.want || got.Mode != tt.mode {
				t.Fatalf("Route() = %v/%v (%s), want %v/%v", got.Kind, got.Mode, got.Reason, tt.want, tt.mode)
			}
		})
	}
}

func TestMentionsUser(t *testing.T) {
	for text, want := range map[string]bool{
		"<@UBOT> help":            true,
		"hey <@UBOT|support-bot>": true,
		"<@UBOTX> help":           false,
		"UBOT":                    false,
	} {
		if got := MentionsUser(text, "UBOT"); got != want {
			t.Errorf("MentionsUser(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestInboundMessageKey(t *testing.T) {
	root := InboundMessage{Team: "T1", Channel: "C1", TS: "1.0"}
	reply := InboundMessage{Team: "T1", Channel: "C1", TS: "2.0", ThreadTS: "1.0"}

	if root.Key() != reply.Key() {
		t.Fatalf("root and reply keys differ: %v vs %v", root.Key(), reply.Key())
	}
	if root.IsReply() || !reply.IsReply() {
		t.Fatal("IsReply mismatch")
	}
	if got := root.Key().LaunchRequestID(); got != "slack:T1:C1:1.0" {
		t.Fatalf("LaunchRequestID = %q", got)
	}
}
