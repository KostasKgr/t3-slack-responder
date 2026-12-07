package t3

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"app/fakes/t3fake"
	"app/internal/core"
)

func newFake(t *testing.T, opts t3fake.Options) *t3fake.Server {
	t.Helper()

	srv, err := t3fake.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	return srv
}

func newClient(t *testing.T, srv *t3fake.Server, token string) *Client {
	t.Helper()

	c := New(Options{
		URL:         srv.MCPURL(),
		Token:       token,
		ProjectID:   "proj-1",
		RuntimeMode: "approval-required",
		Model:       &Model{Provider: "pi", Model: "test-model", Options: map[string]any{"thinking": "medium", "fast": false}},
		ReplyTool:   t3fake.DefaultReplyTool,
		ReplyOutput: t3fake.DefaultReplyOutput,
		HTTPTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { c.Close() })

	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	return c
}

func TestClientRoundTrip(t *testing.T) {
	for name, jsonResponse := range map[string]bool{"sse": false, "json": true} {
		t.Run(name, func(t *testing.T) {
			srv := newFake(t, t3fake.Options{JSONResponse: jsonResponse})
			c := newClient(t, srv, srv.Token())

			if err := c.Connect(ctx(t)); err != nil {
				t.Fatal(err)
			}

			ref, err := c.LaunchIdle(ctx(t), core.LaunchRequest{ClientRequestID: "slack:T:C:1", Title: "Slack: help"})
			if err != nil {
				t.Fatal(err)
			}
			if ref.ThreadID == "" || ref.EnvironmentID != "env-local" {
				t.Fatalf("ref = %+v", ref)
			}

			again, err := c.LaunchIdle(ctx(t), core.LaunchRequest{ClientRequestID: "slack:T:C:1", Title: "Slack: help"})
			if err != nil || again != ref {
				t.Fatalf("relaunch = %+v, %v; want same thread", again, err)
			}

			launches := srv.Launches()
			if len(launches) != 1 || launches[0].Message != "" || launches[0].RuntimeMode != "approval-required" ||
				launches[0].ModelSelection["provider"] != "pi" || launches[0].ProjectID != "proj-1" ||
				fmt.Sprint(launches[0].ModelSelection["options"]) != "[map[id:fast value:false] map[id:thinking value:medium]]" {
				t.Fatalf("launches = %+v", launches)
			}

			res, err := c.Send(ctx(t), ref, core.SendRequest{ClientRequestID: "m1", Message: "hello", Mode: core.SendAuto})
			if err != nil || res.RunID == "" {
				t.Fatalf("send = %+v, %v", res, err)
			}

			itemID := srv.Reply(ref.ThreadID, "on it")

			act, err := c.ReadActivity(ctx(t), ref, core.CursorStart)
			if err != nil {
				t.Fatal(err)
			}
			if len(act.Replies) != 1 || act.Replies[0] != (core.AgentReply{ItemID: itemID, Message: "on it"}) {
				t.Fatalf("replies = %+v", act.Replies)
			}
			if act.Phase != core.PhaseLive || len(act.Runs) != 1 || act.Runs[0] != (core.Run{ID: res.RunID}) {
				t.Fatalf("phase = %v, runs = %+v", act.Phase, act.Runs)
			}
			if act.Cursor != 1 || act.More {
				t.Fatalf("cursor = %v, more = %v", act.Cursor, act.More)
			}

			srv.FinishRun(ref.ThreadID)

			next, err := c.ReadActivity(ctx(t), ref, act.Cursor)
			if err != nil || len(next.Replies) != 0 || next.Cursor != act.Cursor {
				t.Fatalf("read after the reply = %+v, %v", next, err)
			}
			if next.Phase != core.PhaseIdle || len(next.Runs) != 1 || next.Runs[0].State != core.RunDone {
				t.Fatalf("after the run: phase = %v, runs = %+v", next.Phase, next.Runs)
			}
		})
	}
}

func TestClientReadsTruncatedText(t *testing.T) {
	srv := newFake(t, t3fake.Options{})
	c := newClient(t, srv, srv.Token())

	ref, err := c.LaunchIdle(ctx(t), core.LaunchRequest{ClientRequestID: "r", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx(t), ref, core.SendRequest{ClientRequestID: "m", Message: "hi", Mode: core.SendAuto}); err != nil {
		t.Fatal(err)
	}

	long := strings.Repeat("x", 120)
	itemID := srv.Reply(ref.ThreadID, long)
	srv.SetMaxChars(50)

	act, err := c.ReadActivity(ctx(t), ref, core.CursorStart)
	if err != nil {
		t.Fatal(err)
	}
	if len(act.Replies) != 1 || act.Replies[0] != (core.AgentReply{ItemID: itemID, Message: long}) || act.Cursor != 1 {
		t.Fatalf("activity = %+v", act)
	}
}

func TestClientRecoversAfterT3Restart(t *testing.T) {
	srv := newFake(t, t3fake.Options{})
	c := newClient(t, srv, srv.Token())

	if err := c.Connect(ctx(t)); err != nil {
		t.Fatal(err)
	}
	ref, err := c.LaunchIdle(ctx(t), core.LaunchRequest{ClientRequestID: "r", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}

	srv.Restart()

	if _, err := c.ReadActivity(ctx(t), ref, core.CursorStart); err != nil {
		t.Fatalf("read after restart: %v", err)
	}
	if srv.InitializeCount() != 2 {
		t.Fatalf("initialize count = %d, want a reconnect", srv.InitializeCount())
	}
}

func TestClientErrorKinds(t *testing.T) {
	tests := map[string]struct {
		token string
		call  func(*testing.T, *t3fake.Server, *Client) error
		want  core.T3ErrorKind
	}{
		"wrong token at startup": {"wrong", func(t *testing.T, _ *t3fake.Server, c *Client) error {
			return c.Connect(ctx(t))
		}, core.T3Unauthorized},
		"token refused later": {"", func(t *testing.T, srv *t3fake.Server, c *Client) error {
			if err := c.Connect(ctx(t)); err != nil {
				return err
			}
			srv.SetRejectAuth(true)
			_, err := c.LaunchIdle(ctx(t), core.LaunchRequest{ClientRequestID: "r", Title: "t"})
			return err
		}, core.T3Unauthorized},
		"t3 down": {"", func(t *testing.T, srv *t3fake.Server, c *Client) error {
			srv.SetDown(true)
			_, err := c.LaunchIdle(ctx(t), core.LaunchRequest{ClientRequestID: "r", Title: "t"})
			return err
		}, core.T3Unavailable},
		"tool error": {"", func(t *testing.T, _ *t3fake.Server, c *Client) error {
			_, err := c.Send(ctx(t), core.ThreadRef{ThreadID: "missing"}, core.SendRequest{Message: "x", Mode: core.SendAuto})
			var toolErr *ToolError
			if !errors.As(err, &toolErr) || !strings.Contains(toolErr.Message, "not found") {
				t.Errorf("err = %v, want the tool's message", err)
			}
			return err
		}, core.T3Rejected},
		"send mode T3 has no name for": {"", func(t *testing.T, _ *t3fake.Server, c *Client) error {
			_, err := c.Send(ctx(t), core.ThreadRef{ThreadID: "missing"}, core.SendRequest{Message: "x"})
			return err
		}, core.T3Rejected},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newFake(t, t3fake.Options{})
			token := tt.token
			if token == "" {
				token = srv.Token()
			}

			err := tt.call(t, srv, newClient(t, srv, token))

			var te *core.T3Error
			if !errors.As(err, &te) || te.Kind != tt.want {
				t.Fatalf("err = %v (%T), want kind %v", err, err, tt.want)
			}
		})
	}
}
