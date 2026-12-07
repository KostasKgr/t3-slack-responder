package slackio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"app/fakes/slackfake"
	"app/internal/core"
)

func setup(t *testing.T, timeout time.Duration) (*slackfake.Server, *slack.Client, *Client) {
	t.Helper()

	srv, err := slackfake.New(slackfake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	srv.SeedChannel("C1", "platform-support")
	srv.SeedSharedChannel("C2", "acme-support")
	srv.SeedUser(slackfake.User{ID: "U1", Name: "jane", RealName: "Jane Doe", DisplayName: "Jane", Email: "jane@example.com", Title: "SRE", TZ: "Europe/Athens",
		Fields: map[string]string{"Team": "Observability", "Location": "Greece"}})

	opts := APIOptions{
		BotToken: "xoxb-test", AppToken: "xapp-test", APIURL: srv.APIURL(),
		HTTPTimeout: timeout, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	api := NewAPI(opts)
	identity, err := WhoAmI(testCtx(t), api)
	if err != nil {
		t.Fatal(err)
	}

	return srv, api, NewClient(api, opts, identity, map[string]string{"team": "team"})
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	return ctx
}

func TestSourceNormalizesBothEvents(t *testing.T) {
	srv, api, _ := setup(t, 5*time.Second)
	ctx := testCtx(t)

	id, err := WhoAmI(ctx, api)
	if err != nil || id.BotUserID != slackfake.BotUserID || id.TeamID != slackfake.TeamID || id.BotID != slackfake.BotID {
		t.Fatalf("whoami = %+v, %v", id, err)
	}

	var (
		mu  sync.Mutex
		got []core.InboundMessage
	)
	source := NewSource(api, id.BotUserID, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go source.Run(ctx, func(_ context.Context, msg core.InboundMessage) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, msg)
		return nil
	})

	// slack-go drops files from app_mention events; deliver that one first.
	ts := srv.SayWith("C1", "U1", "<@"+slackfake.BotUserID+"> help please", "", slackfake.SayOptions{
		MentionFirst: true,
		Files:        []slackfake.File{{Name: "build.log", Mimetype: "text/plain", Size: 2048}},
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("received %d events, want message + app_mention", n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	fileID := "F" + strings.ReplaceAll(ts, ".", "") + "0"
	for _, msg := range got {
		want := core.InboundMessage{
			Team: slackfake.TeamID, Channel: "C1", User: "U1", TS: ts, Text: msg.Text, Mentioned: true,
			Files: []core.File{{ID: fileID, Name: "build.log", Mimetype: "text/plain", Size: 2048,
				URL: srv.URL + "/files-pri/" + slackfake.TeamID + "-" + fileID + "/download/build.log"}},
		}
		if !reflect.DeepEqual(msg, want) {
			t.Errorf("normalized = %+v, want %+v", msg, want)
		}
	}
}

func TestPostReplyIsFindableByDeliveryKey(t *testing.T) {
	srv, _, client := setup(t, 5*time.Second)
	ctx := testCtx(t)

	root := srv.Say("C1", "U1", "question", "")

	ts, err := client.PostReply(ctx, core.Reply{Channel: "C1", RootTS: root, Text: "answer", DeliveryKey: "env/thread/item-1"})
	if err != nil {
		t.Fatal(err)
	}

	posts := srv.BotPosts("C1")
	if len(posts) != 1 || posts[0].ThreadTS != root || posts[0].TS != ts {
		t.Fatalf("posts = %+v", posts)
	}

	found, ok, err := client.FindReply(ctx, "C1", root, "env/thread/item-1")
	if err != nil || !ok || found != ts {
		t.Fatalf("find = %q, %v, %v", found, ok, err)
	}
	if _, ok, _ := client.FindReply(ctx, "C1", root, "env/thread/other"); ok {
		t.Fatal("found a reply for another key")
	}
}

func TestFindReplyChecksThreadAndAuthor(t *testing.T) {
	const root = "1234.000001"

	metadata := slack.SlackMetadata{
		EventType:    "older_delivery",
		EventPayload: map[string]any{"delivery_key": "existing-key"},
	}
	messages := []slack.Msg{
		{Timestamp: root, User: "U1", BotID: "B1", Metadata: metadata},
		{Timestamp: "1234.000002", ThreadTimestamp: root, User: "U2", Metadata: metadata},
		{Timestamp: "1234.000003", ThreadTimestamp: root, User: "U1", BotID: "B2", Metadata: metadata},
		{Timestamp: "1234.000004", ThreadTimestamp: root, User: "U1", Metadata: metadata},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": messages})
	}))
	defer srv.Close()

	opts := APIOptions{
		APIURL: srv.URL + "/", HTTPTimeout: time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	client := NewClient(NewAPI(opts), opts, Identity{BotUserID: "U1", BotID: "B1"}, nil)
	if ts, found, err := client.FindReply(testCtx(t), "C1", root, "existing-key"); err != nil || !found || ts != "1234.000004" {
		t.Fatalf("find = %q, %v, %v: want the only matching reply from the bot", ts, found, err)
	}
}

func TestPostReplyUsesAMarkdownBlock(t *testing.T) {
	srv, _, client := setup(t, 5*time.Second)
	ctx := testCtx(t)

	root := srv.Say("C1", "U1", "question", "")

	short := "See [Gitlab Runners](https://wiki.example/runners) and **use** `prod`."
	wide := strings.Repeat("é", markdownBlockLimit) // the limit counts characters, not bytes
	long := strings.Repeat("x", markdownBlockLimit+1)
	for _, text := range []string{short, wide, long} {
		if _, err := client.PostReply(ctx, core.Reply{Channel: "C1", RootTS: root, Text: text}); err != nil {
			t.Fatal(err)
		}
	}

	posts := srv.BotPosts("C1")
	for i, text := range []string{short, wide} {
		var blocks []struct{ Type, Text string }
		if err := json.Unmarshal(posts[i].Blocks, &blocks); err != nil || len(blocks) != 1 ||
			blocks[0].Type != "markdown" || blocks[0].Text != text || posts[i].Text != text {
			t.Fatalf("post %d: text %d chars, blocks %.80s; want one markdown block with the text", i, len(posts[i].Text), posts[i].Blocks)
		}
	}
	if posts[2].Blocks != nil || posts[2].Text != long {
		t.Fatalf("over-long reply has blocks %.80s; want text only", posts[2].Blocks)
	}
}

func TestPostReplyClassifiesErrors(t *testing.T) {
	srv, _, client := setup(t, 200*time.Millisecond)
	ctx := testCtx(t)
	root := srv.Say("C1", "U1", "question", "")

	kind := func(err error) *core.DeliveryError {
		var de *core.DeliveryError
		if !errors.As(err, &de) {
			t.Fatalf("error %v is not a DeliveryError", err)
		}
		return de
	}

	srv.FailNext("chat.postMessage", slackfake.Fault{Status: 429, RetryAfter: 2})
	_, err := client.PostReply(ctx, core.Reply{Channel: "C1", RootTS: root, Text: "x"})
	if de := kind(err); de.Kind != core.PostRetryable || de.RetryAfter != 2*time.Second {
		t.Fatalf("429 = %+v", de)
	}

	_, err = client.PostReply(ctx, core.Reply{Channel: "C404", RootTS: root, Text: "x"})
	if de := kind(err); de.Kind != core.PostPermanent {
		t.Fatalf("channel_not_found = %+v", de)
	}

	srv.FailNext("chat.postMessage", slackfake.Fault{Delay: time.Second, Commit: true})
	_, err = client.PostReply(ctx, core.Reply{Channel: "C1", RootTS: root, Text: "maybe", DeliveryKey: "k"})
	if de := kind(err); de.Kind != core.PostUncertain {
		t.Fatalf("timeout = %+v", de)
	}
	if _, ok, _ := client.FindReply(ctx, "C1", root, "k"); !ok {
		t.Fatal("committed post not found after timeout")
	}
}

func TestLookups(t *testing.T) {
	srv, _, client := setup(t, 5*time.Second)
	ctx := testCtx(t)

	user, err := client.User(ctx, "U1")
	// Only the configured fields; labels match case-insensitively.
	if err != nil || !reflect.DeepEqual(user, core.Participant{ID: "U1", Name: "Jane", FullName: "Jane Doe", Email: "jane@example.com", Title: "SRE", TZ: "Europe/Athens",
		Fields: map[string]string{"team": "Observability"}}) {
		t.Fatalf("user = %+v, %v", user, err)
	}

	channel, err := client.Channel(ctx, "C1")
	if err != nil || channel != (core.Channel{Name: "platform-support"}) {
		t.Fatalf("channel = %+v, %v", channel, err)
	}
	channel, err = client.Channel(ctx, "C2")
	if err != nil || channel != (core.Channel{Name: "acme-support", External: true}) {
		t.Fatalf("shared channel = %+v, %v", channel, err)
	}

	root := srv.Say("C1", "U1", "first", "")
	second := srv.SayWith("C1", "U1", "second", root, slackfake.SayOptions{Files: []slackfake.File{{Name: "shot.png", Mimetype: "image/png", Size: 4505}}})

	fileID := "F" + strings.ReplaceAll(second, ".", "") + "0"
	msgs, err := client.ThreadMessages(ctx, "C1", root)
	if err != nil || len(msgs) != 2 || msgs[0].Text != "first" || msgs[1].Text != "second" ||
		!reflect.DeepEqual(msgs[1].Files, []core.File{{ID: fileID, Name: "shot.png", Mimetype: "image/png", Size: 4505,
			URL: srv.URL + "/files-pri/" + slackfake.TeamID + "-" + fileID + "/download/shot.png"}}) {
		t.Fatalf("thread = %+v, %v", msgs, err)
	}

	if err := client.AddReaction(ctx, "C1", root, "eyes"); err != nil {
		t.Fatal(err)
	}
	if err := client.AddReaction(ctx, "C1", root, "eyes"); err != nil {
		t.Fatalf("second reaction should be ignored: %v", err)
	}
}

func TestProfileFieldsAreBestEffort(t *testing.T) {
	srv, api, client := setup(t, 5*time.Second)
	ctx := testCtx(t)
	srv.SeedUser(slackfake.User{ID: "U2", Name: "bob", RealName: "Bob Smith"})

	fields := func(c *Client, id string) map[string]string {
		t.Helper()
		user, err := c.User(ctx, id)
		if err != nil || user.FullName == "" {
			t.Fatalf("user %s = %+v, %v; want the profile even without its fields", id, user, err)
		}
		return user.Fields
	}

	srv.FailNext("team.profile.get", slackfake.Fault{Error: "internal_error"})
	if got := fields(client, "U1"); got != nil {
		t.Fatalf("fields without the workspace's field list = %v", got)
	}
	srv.FailNext("users.profile.get", slackfake.Fault{Error: "internal_error"})
	if got := fields(client, "U1"); got != nil {
		t.Fatalf("fields without the user's profile = %v", got)
	}
	if got := fields(client, "U1")["team"]; got != "Observability" {
		t.Fatalf("team = %q, want Observability", got)
	}
	if got := fields(client, "U2"); got != nil {
		t.Fatalf("fields of a member without a team = %v", got)
	}

	// The field list is fetched again only after a failure.
	if n := len(srv.Calls("team.profile.get")); n != 2 {
		t.Fatalf("team.profile.get called %d times, want 2", n)
	}

	// No configured fields, or only labels the workspace lacks, read no profiles.
	opts := APIOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	profiles := len(srv.Calls("users.profile.get"))
	for _, c := range []*Client{NewClient(api, opts, Identity{}, nil), NewClient(api, opts, Identity{}, map[string]string{"pager": "Pager"})} {
		if got := fields(c, "U1"); got != nil {
			t.Fatalf("fields = %v, want none", got)
		}
	}
	if n := len(srv.Calls("users.profile.get")) - profiles; n != 0 {
		t.Fatalf("users.profile.get called %d more times, want none", n)
	}
	if n := len(srv.Calls("team.profile.get")); n != 3 {
		t.Fatalf("team.profile.get called %d times, want 3: none without configured fields", n)
	}
}

func TestDownloadFile(t *testing.T) {
	srv, api, client := setup(t, 5*time.Second)
	ctx := testCtx(t)

	content := []byte("step: deploy\nexit: 137\n")
	root := srv.SayWith("C1", "U1", "log attached", "", slackfake.SayOptions{
		Files: []slackfake.File{{Name: "deploy log.txt", Mimetype: "text/plain", Content: content}},
	})

	msgs, err := client.ThreadMessages(ctx, "C1", root)
	if err != nil || len(msgs) != 1 || len(msgs[0].Files) != 1 {
		t.Fatalf("thread = %+v, %v", msgs, err)
	}
	file := msgs[0].Files[0]

	var buf bytes.Buffer
	if err := client.DownloadFile(ctx, file, &buf); err != nil || !bytes.Equal(buf.Bytes(), content) {
		t.Fatalf("download = %q, %v", buf.String(), err)
	}

	// Without a bot token Slack answers with its sign-in page.
	anonymous := NewClient(api, APIOptions{APIURL: srv.APIURL(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, Identity{}, nil)
	if err := anonymous.DownloadFile(ctx, file, io.Discard); err == nil || !strings.Contains(err.Error(), "files:read") {
		t.Fatalf("download without a token = %v, want a files:read hint", err)
	}

	// The token goes only to Slack.
	calls := len(srv.Calls("files-pri"))
	for _, f := range []core.File{
		{Name: "elsewhere.txt", URL: "https://example.com/files-pri/T-F/elsewhere.txt"},
		{Name: "plain.txt", URL: "http://files.slack.com/files-pri/T-F/plain.txt"},
		{Name: "drive.txt"},
	} {
		if err := client.DownloadFile(ctx, f, io.Discard); err == nil {
			t.Errorf("download of %s succeeded", f.URL)
		}
	}
	if n := len(srv.Calls("files-pri")) - calls; n != 0 {
		t.Fatalf("%d downloads reached the fake, want none", n)
	}
}

func TestSetStatus(t *testing.T) {
	srv, _, client := setup(t, 5*time.Second)
	ctx := testCtx(t)
	root := srv.Say("C1", "U1", "question", "")

	if err := client.SetStatus(ctx, "C1", root, "is writing..."); err != nil {
		t.Fatal(err)
	}
	if got := srv.ThreadStatus("C1", root); got != "is writing..." {
		t.Fatalf("status = %q", got)
	}

	// A reply from the bot removes the status.
	if _, err := client.PostReply(ctx, core.Reply{Channel: "C1", RootTS: root, Text: "answer"}); err != nil {
		t.Fatal(err)
	}
	if got := srv.ThreadStatus("C1", root); got != "" {
		t.Fatalf("status after a reply = %q, want none", got)
	}

	if err := client.SetStatus(ctx, "C1", root, "is writing..."); err != nil {
		t.Fatal(err)
	}
	if err := client.SetStatus(ctx, "C1", root, ""); err != nil {
		t.Fatal(err)
	}
	if got := srv.ThreadStatus("C1", root); got != "" {
		t.Fatalf("status after clearing = %q, want none", got)
	}

	if err := client.SetStatus(ctx, "C9", root, "is writing..."); err == nil {
		t.Fatal("set a status in an unknown channel")
	}
}
