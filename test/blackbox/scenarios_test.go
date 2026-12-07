package blackbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"app/fakes/slackfake"
	"app/fakes/t3fake"
)

func TestIgnoresChannelsNotAllowlisted(t *testing.T) {
	e := newEnv(t)

	e.Slack.Say(randomChannel, jane, botMention+" help", "")
	root := e.Mention("allowed", "")
	e.ThreadFor(root)

	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Launches()) == 1 },
		"only the allowlisted channel starts a T3 thread")
	if posts := e.Slack.BotPosts(randomChannel); len(posts) != 0 {
		t.Fatalf("posted in a channel that is not allowlisted: %v", texts(posts))
	}
}

func TestAllChannelsSkipsSharedAndDeniedChannels(t *testing.T) {
	// Enough slots for every channel's turn, so none waits in line.
	e := newEnv(t, WithChannels("{all: true, allow: [acme-support], deny: [random]}"), WithQueue("{slots: 4}"))
	launched := func() []string {
		var channels []string
		for _, l := range e.T3.Launches() {
			channels = append(channels, strings.Split(l.ClientRequestID, ":")[2])
		}
		slices.Sort(channels)
		return channels
	}

	for _, channel := range []string{partnerChannel, randomChannel, acmeChannel, helpChannel} {
		e.Slack.Say(channel, jane, botMention+" help", "")
	}

	e.Eventually(func() bool { return len(launched()) == 2 }, "T3 threads for two channels")
	e.Consistently(300*time.Millisecond, func() bool { return len(launched()) == 2 },
		"no T3 thread for the shared channel that is not allowed, or the denied one")
	if got, want := launched(), []string{acmeChannel, helpChannel}; !slices.Equal(got, want) {
		t.Fatalf("T3 threads for %v, want the allowed shared channel and the unlisted one %v", got, want)
	}
	requireContains(t, e.logs.String(),
		"Answering in every channel the bot is in, except direct messages and channels shared with other organisations",
		"Ignoring a mention in a channel the bot does not answer in", "channel_name=partner", "external=true")
}

func TestMentionStartsIdleT3ThreadAndSends(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("my pipeline is failing", "")
	thread := e.ThreadFor(root)

	launch := e.T3.Launches()[0]
	if launch.Message != "" || launch.RuntimeMode != "approval-required" || launch.ProjectID != "test-project" ||
		launch.ModelSelection["provider"] != "pi" || launch.ModelSelection["model"] != "test-model" ||
		fmt.Sprint(launch.ModelSelection["options"]) != "[map[id:thinking value:medium]]" {
		t.Fatalf("launch = %+v, want an idle approval-required thread with the configured model", launch)
	}
	requireContains(t, launch.Title, "Slack #platform-support", "my pipeline is failing")

	send := e.WaitSends(1)[0]
	if send.ThreadID != thread || send.Mode != "auto" || send.ClientRequestID != fmt.Sprintf("slack:%s:%s:%s", slackfake.TeamID, helpChannel, root) {
		t.Fatalf("send = %+v", send)
	}
	requireContains(t, send.Message,
		"`<participant id=\"U0JANE\" name=\"Jane\" full_name=\"Jane Doe\" email=\"jane@example.com\" title=\"SRE\" tz=\"Europe/Athens\" team=\"Platform Team\"/>`\n\n"+
			"`<slack author=\"Jane\" author_id=\"U0JANE\" channel=\"#platform-support\" ts=\""+root+"\" mentions_you=\"true\">`\n",
		"@support-bot my pipeline is failing",
	)

	e.Eventually(func() bool {
		return slices.Contains(e.Slack.Reactions(), slackfake.Reaction{Channel: helpChannel, TS: root, Name: "eyes"})
	}, "eyes reaction on the mention")
}

func TestFollowUpsReuseTheThread(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("pipeline 123 fails", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)
	e.T3.FinishRun(thread)

	e.Slack.Say(helpChannel, bob, "same for me on 124", root)
	reply := e.WaitSends(2)[1]
	if reply.ThreadID != thread || reply.Mode != "auto" {
		t.Fatalf("non-mention reply = %+v, want auto on the same thread", reply)
	}
	requireContains(t, reply.Message, `mentions_you="false"`, "`<participant id=\"U0BOB\" name=\"Bob\" full_name=\"Bob Smith\" email=\"bob@example.com\" title=\"Developer\" tz=\"Europe/London\"/>`")

	e.Mention("any update?", root)
	followUp := e.WaitSends(3)[2]
	if followUp.ThreadID != thread || followUp.Mode != "auto" {
		t.Fatalf("follow-up mention = %+v, want auto on the same thread", followUp)
	}
	if strings.Contains(followUp.Message, "<participant") {
		t.Fatalf("Jane was introduced twice:\n%s", followUp.Message)
	}

	// A conversation that never mentioned the bot stays unmapped.
	other := e.Slack.Say(helpChannel, bob, "unrelated question", "")
	e.Slack.Say(helpChannel, jane, "unrelated answer", other)

	e.Consistently(300*time.Millisecond, func() bool {
		return len(e.T3.Launches()) == 1 && len(e.T3.Sends()) == 3
	}, "no T3 traffic for unmapped threads")
}

// Replies during a turn are held, and a mention must not overtake them: T3
// has to see the conversation in Slack order.
func TestRepliesDuringATurnKeepSlackOrder(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("pipeline 123 fails", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	e.Slack.Say(helpChannel, bob, "hi", root)
	e.Slack.Say(helpChannel, bob, "hello", root)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Sends()) == 1 },
		"replies held while the turn runs")

	e.Mention("yooo", root)
	sends := e.WaitSends(4)

	for i, want := range []string{"pipeline 123 fails", "hi", "hello", "yooo"} {
		if !strings.Contains(sends[i].Message, want) || sends[i].Mode != "auto" {
			t.Fatalf("send %d = %q (mode %s), want %q with auto", i, sends[i].Message, sends[i].Mode, want)
		}
		if i > 0 && sends[i].Effective != "steer" {
			t.Fatalf("send %d was %s, want it steered into the running turn", i, sends[i].Effective)
		}
	}

	// A reply after the mention is held again and goes out when the turn ends.
	e.Slack.Say(helpChannel, bob, "thanks", root)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.T3.Sends()) == 4 },
		"reply held while the turn runs")

	e.T3.FinishRun(thread)
	last := e.WaitSends(5)[4]
	if !strings.Contains(last.Message, "thanks") || last.Effective != "start" {
		t.Fatalf("held reply = %+v, want it to start the next turn", last)
	}

	var bodies []string
	for _, text := range e.T3.ItemsText(thread, "user_message") {
		bodies = append(bodies, envelopeBody(text))
	}
	want := []string{"@support-bot pipeline 123 fails", "hi", "hello", "@support-bot yooo", "thanks"}
	if !slices.Equal(bodies, want) {
		t.Fatalf("T3 saw %q, want %q", bodies, want)
	}
}

// envelopeBody returns the message text of a <slack> envelope.
func envelopeBody(text string) string {
	start := strings.LastIndex(text, ">`\n") + 3
	end := strings.LastIndex(text, "\n`</slack>`")
	if start < 3 || end < start {
		return text
	}

	return text[start:end]
}

func TestDuplicateEventsSendOnce(t *testing.T) {
	e := newEnv(t)

	root := e.Slack.SayWith(helpChannel, jane, botMention+" help", "", slackfake.SayOptions{MentionFirst: true, Redeliver: true})
	e.ThreadFor(root)
	e.WaitSends(1)

	e.Consistently(300*time.Millisecond, func() bool {
		return len(e.T3.Launches()) == 1 && len(e.T3.Sends()) == 1
	}, "app_mention, message and their redeliveries produce one send")
}

func TestReplyToolCallsReachTheSlackThread(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	e.T3.Reply(thread, "Looking into it")
	e.T3.AppendItem(thread, "assistant_message", "completed", "internal notes for maintainers")
	e.T3.AppendToolItem(thread, t3fake.DefaultReplyTool, "never sent", "Error: blocked", "failed")
	e.T3.AppendToolItem(thread, "mcp__gitlab__get_pipeline", "not a reply", t3fake.DefaultReplyOutput, "completed")
	e.T3.Reply(thread, "Done")
	e.T3.Reply(thread, "Done")
	e.T3.FinishRun(thread)

	posts := e.WaitPosts(3)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.Posts()) == 3 }, "exactly three replies")

	if got := texts(posts); !slices.Equal(got, []string{"Looking into it", "Done", "Done"}) {
		t.Fatalf("posts = %q", got)
	}
	for _, p := range posts {
		if p.ThreadTS != root {
			t.Fatalf("post %q went to thread %q, want %q", p.Text, p.ThreadTS, root)
		}

		var meta struct {
			EventType    string            `json:"event_type"`
			EventPayload map[string]string `json:"event_payload"`
		}
		if err := json.Unmarshal(p.Metadata, &meta); err != nil || meta.EventType != "slack_responder_delivery" ||
			!strings.HasPrefix(meta.EventPayload["delivery_key"], "env-local/"+thread+"/") {
			t.Fatalf("post metadata = %s", p.Metadata)
		}

		var blocks []struct{ Type, Text string }
		if err := json.Unmarshal(p.Blocks, &blocks); err != nil || len(blocks) != 1 ||
			blocks[0].Type != "markdown" || blocks[0].Text != p.Text {
			t.Fatalf("post blocks = %s, want one markdown block with the reply", p.Blocks)
		}
	}

	// The bot's own posts come back as Slack events and must not loop into T3.
	if n := len(e.T3.Sends()); n != 1 {
		t.Fatalf("sends = %d, want 1", n)
	}
}

// The thread shows the working status while the agent works, in a turn from
// Slack or from T3, and again after each reply while the turn goes on.
func TestThreadShowsTheWorkingStatus(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)
	shows := func(want string) func() bool {
		return func() bool { return e.Slack.ThreadStatus(helpChannel, root) == want }
	}
	e.Eventually(shows("is writing..."), "status while the agent works")

	// The reply removes the status; the turn goes on, so it comes back.
	e.T3.Reply(thread, "Looking into it")
	e.WaitPosts(1)
	e.Eventually(shows("is writing..."), "status again after the reply")

	e.T3.FinishRun(thread)
	e.Eventually(shows(""), "no status once the turn ends")
	e.Consistently(300*time.Millisecond, shows(""), "status not shown again while idle")

	e.T3.StartMaintainerTurn(thread, "please also mention the runbook")
	e.Eventually(shows("is writing..."), "status during a turn started in T3")
	e.T3.FinishRun(thread)
	e.Eventually(shows(""), "no status once that turn ends")
}

func TestEmptyWorkingStatusShowsNone(t *testing.T) {
	e := newEnv(t, WithWorkingStatus(""))

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)
	e.T3.Reply(thread, "Looking into it")
	e.WaitPosts(1)
	e.T3.FinishRun(thread)

	e.Consistently(300*time.Millisecond, func() bool { return len(e.Slack.Calls("assistant.threads.setStatus")) == 0 },
		"no thread status")
}

func TestRestartsDoNotRepost(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	e.T3.Reply(thread, "before crash")
	e.WaitPosts(1)

	e.Kill()
	e.T3.Reply(thread, "while down")
	e.T3.FinishRun(thread)
	e.Start()

	e.WaitPosts(2)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.Posts()) == 2 }, "no repost after restart")

	// T3 restarting drops MCP sessions; the adapter reconnects.
	e.T3.Restart()
	e.Mention("one more thing", root)
	e.WaitSends(2)
	e.T3.Reply(thread, "after T3 restart")

	if got := texts(e.WaitPosts(3)); !slices.Equal(got, []string{"before crash", "while down", "after T3 restart"}) {
		t.Fatalf("posts = %q", got)
	}
}

func TestInFlightToolItemIsDeliveredWhenComplete(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	item := e.T3.AppendToolItem(thread, t3fake.DefaultReplyTool, "ack", "", "in_progress")
	e.T3.Reply(thread, "later reply")

	// The later reply goes out; the in-flight one waits at its position.
	e.WaitPosts(1)
	e.Consistently(200*time.Millisecond, func() bool { return len(e.Posts()) == 1 }, "in-flight item not delivered")

	e.T3.CompleteToolItem(thread, item)

	if got := texts(e.WaitPosts(2)); !slices.Equal(got, []string{"later reply", "ack"}) {
		t.Fatalf("posts = %q", got)
	}
	e.Consistently(200*time.Millisecond, func() bool { return len(e.Posts()) == 2 }, "each item delivered once")
}

func TestTruncatedReplyIsReadInFull(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	e.T3.SetMaxChars(40)
	long := strings.Repeat("A detailed answer. ", 20)
	e.T3.Reply(thread, long)

	if got := e.WaitPosts(1)[0].Text; got != long {
		t.Fatalf("post = %q, want the full %d characters", got, len(long))
	}
}

func TestSlackRateLimitAndTimeouts(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	e.Slack.FailNext("chat.postMessage", slackfake.Fault{Status: 429, RetryAfter: 1})
	start := time.Now()
	e.T3.Reply(thread, "after rate limit")
	e.WaitPosts(1)
	if waited := time.Since(start); waited < time.Second {
		t.Fatalf("posted after %v, before Retry-After elapsed", waited)
	}

	// The post lands but the response times out: reconcile, don't repost.
	e.Slack.FailNext("chat.postMessage", slackfake.Fault{Delay: time.Second, Commit: true})
	e.T3.Reply(thread, "ambiguous")
	e.WaitPosts(2)
	e.Eventually(func() bool { return len(e.Slack.Calls("conversations.replies")) > 0 }, "reconciliation lookup")
	e.Consistently(500*time.Millisecond, func() bool { return len(e.Posts()) == 2 }, "uncertain post not repeated")

	if got := texts(e.Posts()); !slices.Equal(got, []string{"after rate limit", "ambiguous"}) {
		t.Fatalf("posts = %q", got)
	}
}

func TestSlackReconcilesAReplyTaggedByAnOlderResponder(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	const reply = "reply from an older responder"
	item := e.T3.AppendToolItem(thread, t3fake.DefaultReplyTool, reply, "", "in_progress")

	// Seed a reply from this bot with an older event label and the stable key.
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	api := slack.New("xoxb-test", slack.OptionAPIURL(e.Slack.APIURL()))
	_, ts, err := api.PostMessageContext(ctx, helpChannel, slack.MsgOptionTS(root), slack.MsgOptionText(reply, false),
		slack.MsgOptionMetadata(slack.SlackMetadata{
			EventType:    "older_delivery",
			EventPayload: map[string]any{"delivery_key": "env-local/" + thread + "/" + item},
		}))
	if err != nil {
		t.Fatal(err)
	}

	// The attempted post times out before it is committed. Reconciliation
	// should find the existing reply, without delivering another copy.
	e.Slack.FailNext("chat.postMessage", slackfake.Fault{Delay: time.Second})
	e.T3.CompleteToolItem(thread, item)
	e.Eventually(func() bool { return len(e.Slack.Calls("conversations.replies")) > 0 }, "reconciliation lookup")
	e.Consistently(500*time.Millisecond, func() bool {
		posts := e.Posts()
		return len(posts) == 1 && posts[0].TS == ts
	}, "the older reply is the only post")
}

func TestMaintainerTurnInT3IsRelayed(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)
	e.T3.Reply(thread, "first answer")
	e.T3.FinishRun(thread)
	e.WaitPosts(1)

	// Let fast polling end, then start a turn from the T3 UI.
	time.Sleep(1200 * time.Millisecond)
	e.T3.StartMaintainerTurn(thread, "please also mention the runbook")
	e.T3.Reply(thread, "See also the runbook")

	if got := texts(e.WaitPosts(2)); got[1] != "See also the runbook" {
		t.Fatalf("posts = %q", got)
	}
}

func TestMidThreadMentionBackfillsHistory(t *testing.T) {
	e := newEnv(t)

	root := e.Slack.Say(helpChannel, jane, "pipeline 123 fails on deploy", "")
	e.Slack.Say(helpChannel, bob, "same here, "+"<@"+jane+"> did you retry?", root)
	e.Mention("can you take a look?", root)

	send := e.WaitSends(1)[0]
	requireContains(t, send.Message,
		"`<earlier_messages>`",
		"`<message author=\"Jane\" author_id=\"U0JANE\" ts=\""+root+"\">`\npipeline 123 fails on deploy\n`</message>`",
		"`<message author=\"Bob\" author_id=\"U0BOB\"", "same here, @Jane did you retry?",
		"`</earlier_messages>`",
	)

	if strings.Count(send.Message, "can you take a look?") != 1 {
		t.Fatalf("the mention itself must not appear in the history:\n%s", send.Message)
	}
}

func TestSharedFilesAreSavedForTheAgent(t *testing.T) {
	e := newEnv(t)

	// app_mention first: slack-go drops files from that event, and the inbox
	// keeps the copy that arrives first.
	shot := pngImage(t)
	log := "step 1: build ok\nstep 2: deploy\nERROR exit 137\n"
	zip := []byte("PK\x03\x04 zip")
	root := e.Slack.SayWith(helpChannel, jane, botMention+" deploy fails, see attached", "", slackfake.SayOptions{
		MentionFirst: true,
		Files: []slackfake.File{
			{Name: "image.png", Mimetype: "image/png", Content: shot},
			{Name: "deploy.log", Mimetype: "text/plain", Content: []byte(log)},
			{Name: "bundle.zip", Mimetype: "application/zip", Content: zip},
		},
	})
	thread := e.ThreadFor(root)

	send := e.WaitSends(1)[0]
	if send.Mode != "auto" {
		t.Fatalf("send mode = %q, want auto", send.Mode)
	}
	paths := filePaths(send.Message)
	if len(paths) != 3 {
		t.Fatalf("want three saved files in:\n%s", send.Message)
	}

	// One folder for the conversation, with a random name, under a folder
	// nobody can list.
	folder := filepath.Dir(paths[0])
	if filepath.Dir(folder) != e.FilesDir || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(filepath.Base(folder)) {
		t.Fatalf("folder = %q, want a random name under %q", folder, e.FilesDir)
	}
	if _, err := os.ReadDir(e.FilesDir); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("listing the files folder = %v, want permission denied", err)
	}

	// The responder's file lines come before the envelope: the image embedded,
	// the others linked. The log's preview is fenced inside the message.
	fileID := func(i int) string { return "F" + strings.ReplaceAll(root, ".", "") + strconv.Itoa(i) }
	requireContains(t, send.Message,
		fmt.Sprintf("`<file message_ts=\"%s\" name=\"image.png\" type=\"image/png\" size=\"%d\"/>`\n![image.png](%s/%s-image.png)\n", root, len(shot), folder, fileID(0))+
			fmt.Sprintf("`<file message_ts=\"%s\" name=\"deploy.log\" type=\"text/plain\" size=\"%d\"/>` [deploy.log](%s/%s-deploy.log)\n", root, len(log), folder, fileID(1))+
			fmt.Sprintf("`<file message_ts=\"%s\" name=\"bundle.zip\" type=\"application/zip\" size=\"%d\"/>` [bundle.zip](%s/%s-bundle.zip)\n\n", root, len(zip), folder, fileID(2))+
			"`<slack author=",
		"@support-bot deploy fails, see attached\n"+
			"`<file_preview name=\"deploy.log\">`\n```text\n"+strings.TrimSuffix(log, "\n")+"\n```\n`</file_preview>`\n`</slack>`")
	for i, want := range [][]byte{shot, []byte(log), zip} {
		if got, err := os.ReadFile(paths[i]); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("saved %s = %d bytes, %v; want %d bytes", paths[i], len(got), err, len(want))
		}
	}

	e.Eventually(func() bool {
		return slices.Contains(e.Slack.Reactions(), slackfake.Reaction{Channel: helpChannel, TS: root, Name: "eyes"})
	}, "eyes reaction on the mention")

	// A later file in the thread goes to the same folder.
	e.T3.FinishRun(thread)
	e.Slack.SayWith(helpChannel, bob, "mine too", root, slackfake.SayOptions{
		Files: []slackfake.File{{Name: "second.png", Mimetype: "image/png", Content: shot}},
	})
	later := e.WaitSends(2)[1]
	if p := filePaths(later.Message); len(p) != 1 || filepath.Dir(p[0]) != folder {
		t.Fatalf("later file = %v, want it in %s", p, folder)
	}

	// Another conversation gets a folder of its own.
	e.T3.FinishRun(thread)
	other := e.Slack.SayWith(helpChannel, bob, botMention+" another question", "", slackfake.SayOptions{
		Files: []slackfake.File{{Name: "notes.txt", Mimetype: "text/plain", Content: []byte("notes")}},
	})
	e.ThreadFor(other)
	if p := filePaths(e.WaitSends(3)[2].Message); len(p) != 1 || filepath.Dir(p[0]) == folder {
		t.Fatalf("other conversation's file = %v, want a folder other than %s", p, folder)
	}
}

func TestLongTextFilesArePreviewed(t *testing.T) {
	e := newEnv(t)

	var log strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&log, "[%04d] INFO rendering manifest\n", i)
	}
	log.WriteString("ERROR: Job failed: exit code 1\n")

	e.Slack.SayWith(helpChannel, jane, botMention+" what failed?", "", slackfake.SayOptions{
		Files: []slackfake.File{{Name: "job.log", Mimetype: "text/plain", Content: []byte(log.String())}},
	})

	send := e.WaitSends(1)[0]
	requireContains(t, send.Message, "```text\n[0000] INFO rendering manifest\n", "bytes left out …]\n", "ERROR: Job failed: exit code 1\n```\n`</file_preview>`")
	if len(send.Message) > 10000 {
		t.Fatalf("message is %d bytes, want the preview within the default 8,000", len(send.Message))
	}

	// The whole log is at its path.
	paths := filePaths(send.Message)
	if got, err := os.ReadFile(paths[0]); err != nil || string(got) != log.String() {
		t.Fatalf("saved log = %d bytes, %v; want %d", len(got), err, log.Len())
	}
}

func TestLateMentionSeesFilesInEarlierMessages(t *testing.T) {
	e := newEnv(t)

	root := e.Slack.Say(helpChannel, jane, "deploy of payments fails", "")
	shot := pngImage(t)
	e.Slack.SayWith(helpChannel, bob, "same for me, log and screenshot attached", root, slackfake.SayOptions{
		Files: []slackfake.File{
			{Name: "deploy.log", Mimetype: "text/plain", Content: []byte("ERROR: OOMKilled\n")},
			{Name: "shot.png", Mimetype: "image/png", Content: shot},
		},
	})
	e.Slack.Say(helpChannel, jane, "thanks, looking", root)
	e.Mention("can you check the log Bob shared?", root)

	send := e.WaitSends(1)[0]
	notes, rest, ok := strings.Cut(send.Message, "`<earlier_messages>`\n")
	history, _, closed := strings.Cut(rest, "`</earlier_messages>`")
	if !ok || !closed {
		t.Fatalf("no earlier messages in:\n%s", send.Message)
	}

	// Bob's files are listed before the envelope, against his message.
	bobTS := regexp.MustCompile("`<message author=\"Bob\" author_id=\"U0BOB\" ts=\"([0-9.]+)\">`").FindStringSubmatch(history)
	if bobTS == nil {
		t.Fatalf("no message from Bob in:\n%s", history)
	}
	requireContains(t, notes,
		"`<file message_ts=\""+bobTS[1]+"\" name=\"deploy.log\" type=\"text/plain\" size=\"17\"/>` [deploy.log](",
		fmt.Sprintf("`<file message_ts=\"%s\" name=\"shot.png\" type=\"image/png\" size=\"%d\"/>`\n![shot.png](", bobTS[1], len(shot)),
	)
	requireContains(t, history,
		"same for me, log and screenshot attached\n`<file_preview name=\"deploy.log\">`\n```text\nERROR: OOMKilled\n```\n`</file_preview>`\n`</message>`",
		"\nthanks, looking\n`</message>`",
	)

	paths := filePaths(send.Message)
	if strings.Count(send.Message, "`<file ") != 2 || len(paths) != 2 {
		t.Fatalf("want Bob's two files, both saved:\n%s", send.Message)
	}
	if got, err := os.ReadFile(paths[1]); err != nil || !bytes.Equal(got, shot) {
		t.Fatalf("saved screenshot = %d bytes, %v", len(got), err)
	}
}

// fileLink matches the link or embed after a file line.
var fileLink = regexp.MustCompile("`<file [^`]*/>`(?: |\n!)\\[[^\\]]*\\]\\(([^)]+)\\)")

// filePaths returns the saved files' paths in an envelope, in order.
func filePaths(message string) []string {
	var out []string
	for _, m := range fileLink.FindAllStringSubmatch(message, -1) {
		out = append(out, m[1])
	}

	return out
}

// pngImage is a small PNG screenshot.
func pngImage(t *testing.T) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 16)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestT3OutagePostsFallbackAndRetries(t *testing.T) {
	e := newEnv(t)

	e.T3.SetDown(true)
	root := e.Mention("help", "")

	e.Eventually(func() bool {
		posts := e.Posts()
		return len(posts) == 1 && strings.Contains(posts[0].Text, "couldn't pass this on") && posts[0].ThreadTS == root
	}, "fallback reply in the thread")

	e.T3.SetDown(false)
	e.ThreadFor(root)
	e.WaitSends(1)

	e.Consistently(300*time.Millisecond, func() bool {
		return len(e.Posts()) == 1 && len(e.T3.Sends()) == 1
	}, "one fallback reply and one send")
}

func TestRefusedT3TokenKeepsTheMessage(t *testing.T) {
	e := newEnv(t, WithInboxMaxAttempts(2))

	e.T3.SetRejectAuth(true)
	root := e.Mention("help", "")

	// More attempts than inbox.max_attempts, which would give up on the
	// message during an outage.
	e.Eventually(func() bool {
		return strings.Count(e.logs.String(), "T3 rejected the MCP token") > 2
	}, "the refused token logged on three attempts")

	if posts := e.Posts(); len(posts) != 1 || !strings.Contains(posts[0].Text, "couldn't pass this on") {
		t.Fatalf("posts = %+v, want one fallback reply", posts)
	}

	// Renew the token and restart, as docs/t3-mcp-auth.md says.
	e.T3.SetRejectAuth(false)
	e.Restart()

	e.ThreadFor(root)
	e.WaitSends(1)
}

func TestFailsFastOnBadT3Token(t *testing.T) {
	e := newEnv(t, WithToken("wrong"), WithoutStart())

	e.launch()

	select {
	case <-e.done:
	case <-time.After(waitTimeout):
		t.Fatal("adapter kept running with a rejected T3 token")
	}
	if e.cmd.ProcessState.ExitCode() == 0 {
		t.Fatal("adapter exited successfully with a rejected T3 token")
	}
	requireContains(t, e.logs.String(), "connect to t3 mcp")
	e.cmd = nil
}

func TestFailedRunNotifiesTheSlackThread(t *testing.T) {
	e := newEnv(t)

	root := e.Mention("help", "")
	thread := e.ThreadFor(root)
	e.WaitSends(1)

	// A failed tool call inside a run that finishes normally must not post a
	// failure notice.
	e.T3.AppendItem(thread, "command_execution", "failed", "grep exited 1")
	e.T3.FinishRun(thread)
	e.Consistently(300*time.Millisecond, func() bool { return len(e.Posts()) == 0 },
		"failed tool item in a completed run posts nothing")

	// An interrupted run (e.g. stopped by a maintainer in T3) posts nothing,
	// even when T3 records an interrupted error item.
	e.Mention("try again", root)
	e.WaitSends(2)
	e.T3.AppendItem(thread, "error", "interrupted", "Retry cancelled")
	e.T3.FinishRunWith(thread, "interrupted")
	e.Consistently(300*time.Millisecond, func() bool { return len(e.Posts()) == 0 },
		"interrupted run posts nothing")

	// A Slack-triggered run that ends in "failed" notifies the Slack thread
	// once without leaking the provider error, and logs the detail.
	e.Mention("still broken", root)
	e.WaitSends(3)
	e.T3.FailRun(thread, "401 IDE token expired: unauthorized: token expired")

	posts := e.WaitPosts(1)
	if posts[0].ThreadTS != root {
		t.Fatalf("failure notice went to %q, want %q", posts[0].ThreadTS, root)
	}
	requireContains(t, posts[0].Text, "internal error")
	if strings.Contains(posts[0].Text, "401") || strings.Contains(posts[0].Text, "token expired") {
		t.Fatalf("failure notice leaked provider error: %q", posts[0].Text)
	}
	requireContains(t, e.logs.String(),
		"T3 run reported an error", "401 IDE token expired",
		"T3 run failed")

	// A restart does not repost the failure notice.
	e.Restart()
	e.Consistently(300*time.Millisecond, func() bool { return len(e.Posts()) == 1 },
		"failure notice posted once across restart")

	// A failing turn started directly in T3 is logged, not posted to Slack.
	e.T3.StartMaintainerTurn(thread, "manual retry in T3")
	e.T3.FailRun(thread, "500 upstream error")
	e.Eventually(func() bool {
		return strings.Contains(e.logs.String(), "500 upstream error")
	}, "maintainer run error logged")
	e.Consistently(300*time.Millisecond, func() bool { return len(e.Posts()) == 1 },
		"maintainer-started failing run posts nothing to Slack")
}

func TestWarnsBeforeTheT3TokenExpires(t *testing.T) {
	e := newEnv(t, WithTokenFile(time.Now().Add(3*24*time.Hour)), WithSlackTokenFiles())

	requireContains(t, e.logs.String(), "The T3 token expires soon")

	// Log lines start with the date and time.
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} `).MatchString(e.logs.String()) {
		t.Fatalf("log lines are not dated:\n%s", e.logs.String())
	}
}
