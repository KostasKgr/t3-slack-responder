package blackbox

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"app/fakes/slackfake"
	"app/fakes/t3fake"
)

// queuedNote tells a mention that waits in line its place.
func queuedNote(position int) string {
	return fmt.Sprintf("You're #%d in line: I'm busy with another request and will pick this up when it's your turn.",
		position)
}

// note is a message only one user sees, in the channel or, with threadTS,
// in a thread.
type note struct{ user, threadTS, text string }

// notes returns the notes posted in the help channel, oldest first.
func (e *Env) notes() []note {
	var out []note
	for _, m := range e.Slack.Ephemerals() {
		if m.Channel == helpChannel {
			out = append(out, note{m.User, m.ThreadTS, m.Text})
		}
	}

	return out
}

// waitNote waits for the nth note, from 1, and checks it.
func (e *Env) waitNote(n int, want note) {
	e.t.Helper()

	e.Eventually(func() bool { return len(e.notes()) >= n }, fmt.Sprintf("%d notes", n))
	if got := e.notes()[n-1]; got != want {
		e.t.Fatalf("note %d = %+v, want %+v", n, got, want)
	}
}

// shows reports whether a Slack thread in the help channel shows the status.
func (e *Env) shows(rootTS, want string) func() bool {
	return func() bool { return e.Slack.ThreadStatus(helpChannel, rootTS) == want }
}

// hasEyes reports whether a message got the eyes reaction.
func (e *Env) hasEyes(ts string) bool {
	return slices.Contains(e.Slack.Reactions(), slackfake.Reaction{Channel: helpChannel, TS: ts, Name: "eyes"})
}

// requireSend checks a send's thread, how T3 took it, and its message.
func requireSend(t *testing.T, send t3fake.Send, thread, effective, body string) {
	t.Helper()

	if send.ThreadID != thread || send.Effective != effective || envelopeBody(send.Message) != body {
		t.Fatalf("send = %s %s %q, want %s %s %q", send.ThreadID, send.Effective, envelopeBody(send.Message),
			thread, effective, body)
	}
}

// With one slot, conversations take turns in the order they asked, each
// mention told its place in line, and a conversation's whole wait goes out
// with its turn.
func TestThreadsTakeTurns(t *testing.T) {
	e := newEnv(t)

	a := e.Mention("pipeline 123 fails", "")
	threadA := e.ThreadFor(a)
	e.WaitSends(1)
	e.Eventually(e.shows(a, "is writing..."), "status while the agent works")

	// A mention that starts a thread is told its place in the channel: Slack
	// shows a note in a thread only once the thread has replies.
	b := e.Mention("deploy is stuck", "")
	e.waitNote(1, note{jane, "", queuedNote(1)})
	c := e.Slack.Say(helpChannel, bob, botMention+" where are the runbooks?", "")
	e.waitNote(2, note{bob, "", queuedNote(2)})
	e.Eventually(func() bool { return e.hasEyes(b) && e.hasEyes(c) }, "eyes on the mentions in line")
	if !e.shows(b, "")() || !e.shows(c, "")() {
		t.Fatal("a conversation in line shows a status")
	}

	// A mention in a waiting thread joins its place in line, and is told it
	// in the thread.
	e.Slack.Say(helpChannel, bob, botMention+" it's the staging deploy", b)
	e.waitNote(3, note{bob, b, queuedNote(1)})

	// A mention in the running thread goes into its turn, ahead of the line.
	e.Mention("also 124", a)
	requireSend(t, e.WaitSends(2)[1], threadA, "steer", "@support-bot also 124")

	// A plain reply in the running thread waits for the turn to end.
	e.Slack.Say(helpChannel, bob, "thanks", a)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Sends()) == 2 && len(e.T3.Launches()) == 1 },
		"nothing else starts while the turn runs")

	// The first in line goes next, with what its thread collected while it
	// waited. The reply in the thread that had its turn joins the back.
	e.T3.FinishRun(threadA)
	threadB := e.ThreadFor(b)
	sends := e.WaitSends(4)
	requireSend(t, sends[2], threadB, "start", "@support-bot deploy is stuck")
	requireSend(t, sends[3], threadB, "steer", "@support-bot it's the staging deploy")
	e.Eventually(e.shows(b, "is writing..."), "status of the turn that started")
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Sends()) == 4 }, "one turn at a time")

	e.T3.FinishRun(threadB)
	threadC := e.ThreadFor(c)
	requireSend(t, e.WaitSends(5)[4], threadC, "start", "@support-bot where are the runbooks?")
	e.Eventually(e.shows(b, ""), "no status once the turn ends")

	e.T3.FinishRun(threadC)
	requireSend(t, e.WaitSends(6)[5], threadA, "start", "thanks")
	e.Eventually(e.shows(a, "is writing..."), "status of the reply's turn")

	if n := len(e.notes()); n != 3 {
		t.Fatalf("notes = %+v, want only the three for mentions in line", e.notes())
	}
	if n := len(e.Posts()); n != 0 {
		t.Fatalf("bot posts = %q, want none", texts(e.Posts()))
	}
}

// A run started in T3 takes the slot like one started from Slack.
func TestTurnStartedInT3TakesTheSlot(t *testing.T) {
	e := newEnv(t)

	a := e.Mention("pipeline 123 fails", "")
	threadA := e.ThreadFor(a)
	e.WaitSends(1)
	e.T3.FinishRun(threadA)
	e.Eventually(e.shows(a, ""), "no status once the turn ends")

	e.T3.StartMaintainerTurn(threadA, "please also mention the runbook")
	e.Eventually(e.shows(a, "is writing..."), "status during the turn started in T3")

	b := e.Mention("deploy is stuck", "")
	e.waitNote(1, note{jane, "", queuedNote(1)})
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Launches()) == 1 }, "no turn next to it")

	e.T3.FinishRun(threadA)
	requireSend(t, e.WaitSends(2)[1], e.ThreadFor(b), "start", "@support-bot deploy is stuck")
}

// A full line turns mentions away and keeps what they said for the next
// mention in their thread.
func TestFullLineTurnsMentionsAway(t *testing.T) {
	e := newEnv(t, WithQueue("{size: 1}"))
	full := "I've got a full queue right now and can't pick this up yet. " +
		"Mention me again here in a few minutes, and I'll see everything written in this thread."

	a := e.Mention("pipeline 123 fails", "")
	threadA := e.ThreadFor(a)
	e.WaitSends(1)
	b := e.Mention("deploy is stuck", "")
	e.waitNote(1, note{jane, "", queuedNote(1)})

	// A new conversation is told to come back.
	c := e.Mention("where are the runbooks?", "")
	if post := e.WaitPosts(1)[0]; post.ThreadTS != c || post.Text != full {
		t.Fatalf("post = %+v, want the full-line reply in the new thread", post)
	}

	// A's turn ends and B's starts; D takes the one place in line.
	e.T3.FinishRun(threadA)
	threadB := e.ThreadFor(b)
	e.WaitSends(2)
	d := e.Mention("can I get access to the registry?", "")
	e.waitNote(2, note{jane, "", queuedNote(1)})

	// So is a mention in a thread that had its turn. Its messages are kept.
	e.Mention("one more thing about the pipeline", a)
	if post := e.WaitPosts(2)[1]; post.ThreadTS != a || post.Text != full {
		t.Fatalf("post = %+v, want the full-line reply in the thread that had its turn", post)
	}
	e.Slack.Say(helpChannel, bob, "it fails on step 2", a)

	e.Consistently(300*time.Millisecond, func() bool {
		return len(e.T3.Launches()) == 2 && len(e.Posts()) == 2 && !e.hasEyes(c) && len(e.notes()) == 2
	}, "no turn, reaction, reply or note for the messages turned away")

	// Once there is room, the kept messages still wait for a mention.
	e.T3.FinishRun(threadB)
	threadD := e.ThreadFor(d)
	e.WaitSends(3)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Sends()) == 3 }, "kept messages wait for a mention")

	// The next mention takes a place in line, and the turn brings them all,
	// in Slack order. Jane mentioned twice, and is told once, in the thread.
	again := e.Mention("any news?", a)
	e.waitNote(3, note{jane, a, queuedNote(1)})
	e.T3.FinishRun(threadD)
	sends := e.WaitSends(6)
	requireSend(t, sends[3], threadA, "start", "@support-bot one more thing about the pipeline")
	requireSend(t, sends[4], threadA, "steer", "it fails on step 2")
	requireSend(t, sends[5], threadA, "steer", "@support-bot any news?")
	if !e.hasEyes(again) {
		t.Fatal("no eyes on the mention that took a place in line")
	}

	// A mention in the thread of the conversation turned away brings its
	// first message in with the thread's history.
	e.Mention("could you look now?", c)
	e.waitNote(4, note{jane, c, queuedNote(1)})
	e.T3.FinishRun(threadA)
	send := e.WaitSends(7)[6]
	if send.ThreadID != e.ThreadFor(c) {
		t.Fatalf("send = %+v, want it on the new conversation's thread", send)
	}
	requireContains(t, send.Message, "`<earlier_messages>`", "@support-bot where are the runbooks?")
}

// A restart keeps the line, and starts nothing next to a live run.
func TestRestartKeepsTheLine(t *testing.T) {
	e := newEnv(t)

	a := e.Mention("pipeline 123 fails", "")
	threadA := e.ThreadFor(a)
	e.WaitSends(1)
	b := e.Mention("deploy is stuck", "")
	e.waitNote(1, note{jane, "", queuedNote(1)})
	c := e.Mention("where are the runbooks?", "")
	e.waitNote(2, note{jane, "", queuedNote(2)})

	e.Restart()
	e.Consistently(500*time.Millisecond, func() bool { return len(e.T3.Sends()) == 1 && len(e.T3.Launches()) == 1 },
		"no turn starts next to the live run")

	e.T3.FinishRun(threadA)
	threadB := e.ThreadFor(b)
	requireSend(t, e.WaitSends(2)[1], threadB, "start", "@support-bot deploy is stuck")
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Launches()) == 2 }, "the third still waits")

	e.T3.FinishRun(threadB)
	requireSend(t, e.WaitSends(3)[2], e.ThreadFor(c), "start", "@support-bot where are the runbooks?")

	for _, ts := range []string{b, c} {
		n := 0
		for _, call := range e.Slack.Calls("reactions.add") {
			if call.Params.Get("timestamp") == ts {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%d reactions.add calls for %s, want 1", n, ts)
		}
	}
	if strings.Contains(e.logs.String(), "already_reacted") {
		t.Fatal("a mention was reacted to twice")
	}
	if n := len(e.notes()); n != 2 {
		t.Fatalf("notes = %+v, want each mention told once", e.notes())
	}
}
