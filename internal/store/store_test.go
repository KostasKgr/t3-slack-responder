package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"app/internal/core"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func openTest(t *testing.T) (*Store, *clock) {
	t.Helper()

	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	c := &clock{t: time.UnixMilli(1_700_000_000_000)}
	s.now = c.now

	return s, c
}

func mappedConversation(t *testing.T, s *Store, root string) core.Conversation {
	t.Helper()
	ctx := context.Background()

	c, err := s.CreateConversation(ctx, core.ConversationKey{Team: "T1", Channel: "C1", RootTS: root}, "chan")
	if err != nil {
		t.Fatal(err)
	}
	c.Thread = core.ThreadRef{EnvironmentID: "env", ThreadID: "thread-" + root}
	if err := s.SetConversationThread(ctx, c.ID, c.Thread); err != nil {
		t.Fatal(err)
	}

	return c
}

func TestReopenKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateConversation(ctx, core.ConversationKey{Team: "T", Channel: "C", RootTS: "1"}, "c"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, ok, err := s.Conversation(ctx, core.ConversationKey{Team: "T", Channel: "C", RootTS: "1"}); !ok || err != nil {
		t.Fatalf("conversation lost after reopen: %v", err)
	}
}

func TestInboxDeduplicatesAndScrubs(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()

	msg := core.InboundMessage{Team: "T1", Channel: "C1", User: "U1", TS: "1.0", Text: "secret text"}

	if ok, err := s.EnqueueInbound(ctx, msg); !ok || err != nil {
		t.Fatalf("first enqueue = %v, %v", ok, err)
	}
	if ok, err := s.EnqueueInbound(ctx, msg); ok || err != nil {
		t.Fatalf("duplicate enqueue = %v, %v", ok, err)
	}

	rows, err := s.PendingInbound(ctx)
	if err != nil || len(rows) != 1 || rows[0].Msg.Text != "secret text" {
		t.Fatalf("pending = %+v, %v", rows, err)
	}

	if err := s.FinishInbound(ctx, rows[0].ID, InboxIgnored, ""); err != nil {
		t.Fatal(err)
	}

	var payload string
	if err := s.db.QueryRow(`SELECT payload FROM inbox WHERE id = ?`, rows[0].ID).Scan(&payload); err != nil || payload != "{}" {
		t.Fatalf("ignored payload = %q, %v", payload, err)
	}

	if ok, _ := s.EnqueueInbound(ctx, msg); ok {
		t.Fatal("ignored message re-enqueued")
	}
}

func TestInboxKeepsFilesWithoutContent(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()

	file := core.File{ID: "F1", Name: "shot.png", Mimetype: "image/png", Size: 10, URL: "https://files.slack.com/f",
		Content: &core.FileContent{Path: "/files/x/F1-shot.png"}}
	msg := core.InboundMessage{Team: "T1", Channel: "C1", User: "U1", TS: "1.0", Files: []core.File{file}}
	if _, err := s.EnqueueInbound(ctx, msg); err != nil {
		t.Fatal(err)
	}

	rows, err := s.PendingInbound(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending = %+v, %v", rows, err)
	}
	file.Content = nil
	if got := rows[0].Msg.Files; len(got) != 1 || got[0] != file {
		t.Fatalf("files = %+v, want %+v without content", got, file)
	}
}

func TestFilesFolders(t *testing.T) {
	s, clock := openTest(t)
	ctx := context.Background()

	a := mappedConversation(t, s, "1.0")
	b := mappedConversation(t, s, "2.0")

	name, err := s.FilesFolder(ctx, a.ID)
	if err != nil || len(name) != 32 {
		t.Fatalf("folder = %q, %v, want 32 hex characters", name, err)
	}
	if again, _ := s.FilesFolder(ctx, a.ID); again != name {
		t.Fatalf("second call = %q, want %q", again, name)
	}
	if other, _ := s.FilesFolder(ctx, b.ID); other == name {
		t.Fatal("two conversations share a folder")
	}

	clock.advance(time.Hour)
	if err := s.TouchConversation(ctx, b.ID); err != nil {
		t.Fatal(err)
	}

	idle, err := s.IdleFilesFolders(ctx, clock.now().Add(-time.Minute))
	if err != nil || len(idle) != 1 || idle[0] != (FilesFolderRef{ConversationID: a.ID, Name: name}) {
		t.Fatalf("idle = %+v, %v", idle, err)
	}

	if err := s.ForgetFilesFolder(ctx, idle[0]); err != nil {
		t.Fatal(err)
	}
	if idle, _ := s.IdleFilesFolders(ctx, clock.now().Add(time.Second)); len(idle) != 1 || idle[0].ConversationID != b.ID {
		t.Fatalf("idle after forgetting = %+v", idle)
	}
	if renamed, _ := s.FilesFolder(ctx, a.ID); renamed == name || renamed == "" {
		t.Fatalf("folder after forgetting = %q, want a new name", renamed)
	}
}

func TestMigratesSendStartedAway(t *testing.T) {
	s, _ := openTest(t)

	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM pragma_table_info('inbox') WHERE name = 'send_started'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("send_started columns = %d, %v", n, err)
	}
}

func TestRecordFailureIsIdempotent(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	conv := mappedConversation(t, s, "1.0")

	if err := s.SetExpectedRun(ctx, conv.ID, "run-1"); err != nil {
		t.Fatal(err)
	}

	queued, err := s.RecordFailure(ctx, conv, "run-1", "failed")
	if err != nil || !queued {
		t.Fatalf("first RecordFailure = %v, %v", queued, err)
	}

	st, err := s.PollState(ctx, conv.ID)
	if err != nil || st.ExpectedRunID != "" {
		t.Fatalf("poll state after RecordFailure = %+v, %v", st, err)
	}

	queued, err = s.RecordFailure(ctx, conv, "run-1", "failed")
	if err != nil || queued {
		t.Fatalf("replay RecordFailure = %v, %v", queued, err)
	}
}

func TestRecordActivityIsIdempotent(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	conv := mappedConversation(t, s, "1.0")

	replies := []core.AgentReply{{ItemID: "a", Message: "ack"}, {ItemID: "b", Message: "ack"}}

	n, err := s.RecordActivity(ctx, conv, replies, 5)
	if err != nil || n != 2 {
		t.Fatalf("first record = %d, %v", n, err)
	}

	n, err = s.RecordActivity(ctx, conv, replies, 3)
	if err != nil || n != 0 {
		t.Fatalf("replay record = %d, %v", n, err)
	}

	st, err := s.PollState(ctx, conv.ID)
	if err != nil || st.Cursor != 5 {
		t.Fatalf("cursor = %+v, %v (must not move backwards)", st, err)
	}
}

func TestClaimDeliveryOrderAndLease(t *testing.T) {
	s, clk := openTest(t)
	ctx := context.Background()
	conv := mappedConversation(t, s, "1.0")
	other := mappedConversation(t, s, "2.0")

	if _, err := s.RecordActivity(ctx, conv, []core.AgentReply{{ItemID: "a", Message: "first"}, {ItemID: "b", Message: "second"}}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordActivity(ctx, other, []core.AgentReply{{ItemID: "c", Message: "other"}}, 0); err != nil {
		t.Fatal(err)
	}

	first, ok, err := s.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || first.Message != "first" || first.Channel != "C1" || first.RootTS != "1.0" {
		t.Fatalf("claim 1 = %+v, %v, %v", first, ok, err)
	}
	if first.Key != "env/thread-1.0/a" || first.Attempts != 1 {
		t.Fatalf("claim 1 key/attempts = %q/%d", first.Key, first.Attempts)
	}

	// "second" waits behind "first"; the other conversation is free.
	next, ok, err := s.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || next.Message != "other" {
		t.Fatalf("claim 2 = %+v, %v, %v", next, ok, err)
	}
	if _, ok, _ := s.ClaimDelivery(ctx, time.Minute); ok {
		t.Fatal("claimed past a leased delivery")
	}

	// A retry later keeps "second" blocked until "first" is sent.
	if err := s.RetryDelivery(ctx, first.ID, core.DeliveryPending, clk.now().Add(time.Second), "rate limited"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimDelivery(ctx, time.Minute); ok {
		t.Fatal("claimed second while first waits for retry")
	}

	clk.advance(time.Second)
	again, ok, _ := s.ClaimDelivery(ctx, time.Minute)
	if !ok || again.ID != first.ID || again.Attempts != 2 {
		t.Fatalf("retry claim = %+v, %v", again, ok)
	}
	if err := s.MarkSent(ctx, again.ID, "100.1"); err != nil {
		t.Fatal(err)
	}

	second, ok, _ := s.ClaimDelivery(ctx, time.Minute)
	if !ok || second.Message != "second" {
		t.Fatalf("second claim = %+v, %v", second, ok)
	}

	// An expired lease (crash mid-send) makes the delivery claimable again.
	if err := s.MarkSending(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	clk.advance(2 * time.Minute)
	crashed, ok, _ := s.ClaimDelivery(ctx, time.Minute)
	if !ok || crashed.ID != second.ID || crashed.Status != core.DeliverySending {
		t.Fatalf("expired lease claim = %+v, %v", crashed, ok)
	}
}

func TestParticipants(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	conv := mappedConversation(t, s, "1.0")

	ids, err := s.UnintroducedParticipants(ctx, conv.ID, []string{"U1", "U2", "U1", ""})
	if err != nil || len(ids) != 2 {
		t.Fatalf("unintroduced = %v, %v", ids, err)
	}

	if err := s.MarkParticipantsIntroduced(ctx, conv.ID, []string{"U1"}); err != nil {
		t.Fatal(err)
	}

	ids, _ = s.UnintroducedParticipants(ctx, conv.ID, []string{"U1", "U2"})
	if len(ids) != 1 || ids[0] != "U2" {
		t.Fatalf("after marking = %v", ids)
	}
}

func TestActiveConversations(t *testing.T) {
	s, clk := openTest(t)
	ctx := context.Background()

	old := mappedConversation(t, s, "1.0")
	clk.advance(time.Hour)
	recent := mappedConversation(t, s, "2.0")
	if _, err := s.CreateConversation(ctx, core.ConversationKey{Team: "T1", Channel: "C1", RootTS: "3.0"}, "c"); err != nil {
		t.Fatal(err)
	}

	got, err := s.ActiveConversations(ctx, clk.now().Add(-time.Minute))
	if err != nil || len(got) != 1 || got[0].ID != recent.ID {
		t.Fatalf("active = %+v, %v", got, err)
	}

	if err := s.TouchConversation(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ActiveConversations(ctx, clk.now().Add(-time.Minute)); len(got) != 2 {
		t.Fatalf("active after touch = %d", len(got))
	}
}

func TestInboxKeepsItsPlaceInLine(t *testing.T) {
	s, clk := openTest(t)
	ctx := context.Background()

	for _, ts := range []string{"1.0", "2.0"} {
		if _, err := s.EnqueueInbound(ctx, core.InboundMessage{Team: "T1", Channel: "C1", User: "U1", TS: ts}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.PendingInbound(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("pending = %v, %v", rows, err)
	}
	if !rows[0].QueuedAt.IsZero() || rows[0].Parked {
		t.Fatalf("new row = %+v, want not in line, not parked", rows[0])
	}

	first := clk.now().Add(time.Second)
	if err := s.QueueInbound(ctx, []int64{rows[0].ID}, first); err != nil {
		t.Fatal(err)
	}
	// A later place doesn't move a message already in line.
	if err := s.QueueInbound(ctx, []int64{rows[0].ID, rows[1].ID}, first.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.ParkInbound(ctx, rows[1].ID); err != nil {
		t.Fatal(err)
	}

	rows, err = s.PendingInbound(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rows[0].QueuedAt.Equal(first) || rows[0].Parked {
		t.Fatalf("first row = %+v, want in line since %v", rows[0], first)
	}
	if !rows[1].QueuedAt.Equal(first.Add(time.Minute)) || !rows[1].Parked {
		t.Fatalf("second row = %+v, want in line a minute later, and parked", rows[1])
	}
}
