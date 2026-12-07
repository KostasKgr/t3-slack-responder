// Package store persists the adapter's routing state in SQLite: the inbound
// inbox, conversation mappings, introduced participants, poll cursors and
// Slack deliveries.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"

	"app/internal/core"
)

// Inbox statuses.
const (
	InboxPending = "pending"
	InboxDone    = "done"
	InboxIgnored = "ignored"
	InboxFailed  = "failed"
)

// Store is safe for concurrent use. It uses a single SQLite connection, so
// every transaction is serialised.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db, now: time.Now}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}

	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

var migrations = []string{
	`
CREATE TABLE inbox (
	id              INTEGER PRIMARY KEY,
	team            TEXT NOT NULL,
	channel         TEXT NOT NULL,
	ts              TEXT NOT NULL,
	root_ts         TEXT NOT NULL,
	payload         TEXT NOT NULL,
	status          TEXT NOT NULL DEFAULT 'pending',
	attempts        INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	last_error      TEXT NOT NULL DEFAULT '',
	received_at     INTEGER NOT NULL,
	UNIQUE (team, channel, ts)
);
CREATE INDEX inbox_pending ON inbox (status, id);

CREATE TABLE conversations (
	id                INTEGER PRIMARY KEY,
	team              TEXT NOT NULL,
	channel           TEXT NOT NULL,
	root_ts           TEXT NOT NULL,
	channel_name      TEXT NOT NULL DEFAULT '',
	t3_environment_id TEXT NOT NULL DEFAULT '',
	t3_thread_id      TEXT NOT NULL DEFAULT '',
	-- Set once T3 accepted the first message, which carries the thread context.
	seeded            INTEGER NOT NULL DEFAULT 0,
	created_at        INTEGER NOT NULL,
	last_activity_at  INTEGER NOT NULL,
	UNIQUE (team, channel, root_ts)
);

CREATE TABLE participants (
	conversation_id INTEGER NOT NULL REFERENCES conversations (id),
	user_id         TEXT NOT NULL,
	introduced_at   INTEGER NOT NULL,
	PRIMARY KEY (conversation_id, user_id)
);

CREATE TABLE poll_state (
	conversation_id INTEGER PRIMARY KEY REFERENCES conversations (id),
	after_position  INTEGER NOT NULL DEFAULT -1,
	expected_run_id TEXT NOT NULL DEFAULT '',
	updated_at      INTEGER NOT NULL
);

CREATE TABLE deliveries (
	id                INTEGER PRIMARY KEY,
	conversation_id   INTEGER NOT NULL REFERENCES conversations (id),
	t3_environment_id TEXT NOT NULL,
	t3_thread_id      TEXT NOT NULL,
	item_id           TEXT NOT NULL,
	message           TEXT NOT NULL,
	status            TEXT NOT NULL DEFAULT 'pending',
	attempts          INTEGER NOT NULL DEFAULT 0,
	next_attempt_at   INTEGER NOT NULL DEFAULT 0,
	lease_until       INTEGER NOT NULL DEFAULT 0,
	slack_ts          TEXT NOT NULL DEFAULT '',
	last_error        TEXT NOT NULL DEFAULT '',
	created_at        INTEGER NOT NULL,
	UNIQUE (t3_environment_id, t3_thread_id, item_id)
);
CREATE INDEX deliveries_open ON deliveries (status, conversation_id, id);
`,
	`
ALTER TABLE inbox ADD COLUMN send_started INTEGER NOT NULL DEFAULT 0;
`,
	`
-- Unused since shared files stopped going to T3 as attachments.
ALTER TABLE inbox DROP COLUMN send_started;

-- The random name of the conversation's folder of shared files; empty until
-- one is needed, and again once the folder is deleted.
ALTER TABLE conversations ADD COLUMN files_folder TEXT NOT NULL DEFAULT '';
`,
	`
-- When the message's conversation took its place in line for a turn; 0 when
-- it didn't wait in line.
ALTER TABLE inbox ADD COLUMN queued_at INTEGER NOT NULL DEFAULT 0;

-- Set when the line was full: the message waits for a later mention, and goes
-- out with the turn that starts.
ALTER TABLE inbox ADD COLUMN parked INTEGER NOT NULL DEFAULT 0;
`,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	for i := version; i < len(migrations); i++ {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("apply migration %d: %w", i+1, err)
		}
	}

	return nil
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit()
}

func (s *Store) nowMillis() int64 {
	return s.now().UnixMilli()
}

// InboxRow is a persisted inbound Slack message.
type InboxRow struct {
	ID          int64
	Msg         core.InboundMessage
	Attempts    int
	NextAttempt time.Time
	// QueuedAt is when its conversation took its place in line; zero when the
	// message didn't wait in line.
	QueuedAt time.Time
	// Parked is set when the line was full: the message waits for a later
	// mention.
	Parked bool
}

// EnqueueInbound persists an inbound message. It reports false when the
// message (team, channel, ts) is already known, which deduplicates Slack
// redeliveries and the app_mention/message event pair.
func (s *Store) EnqueueInbound(ctx context.Context, msg core.InboundMessage) (bool, error) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return false, err
	}

	res, err := s.db.ExecContext(ctx, `
INSERT INTO inbox (team, channel, ts, root_ts, payload, received_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (team, channel, ts) DO NOTHING`,
		msg.Team, msg.Channel, msg.TS, msg.RootTS(), string(payload), s.nowMillis())
	if err != nil {
		return false, fmt.Errorf("enqueue inbound: %w", err)
	}

	n, err := res.RowsAffected()

	return n == 1, err
}

// PendingInbound returns every pending inbox row in arrival order.
func (s *Store) PendingInbound(ctx context.Context) ([]InboxRow, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, payload, attempts, next_attempt_at, queued_at, parked FROM inbox
WHERE status = 'pending' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query inbox: %w", err)
	}
	defer rows.Close()

	var out []InboxRow
	for rows.Next() {
		var (
			row          InboxRow
			payload      string
			next, queued int64
		)
		if err := rows.Scan(&row.ID, &payload, &row.Attempts, &next, &queued, &row.Parked); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &row.Msg); err != nil {
			return nil, fmt.Errorf("decode inbox row %d: %w", row.ID, err)
		}
		row.NextAttempt = time.UnixMilli(next)
		if queued != 0 {
			row.QueuedAt = time.UnixMilli(queued)
		}
		out = append(out, row)
	}

	return out, rows.Err()
}

// FinishInbound closes an inbox row. Ignored rows are scrubbed: only the key
// stays, to keep deduplicating redeliveries.
func (s *Store) FinishInbound(ctx context.Context, id int64, status, errText string) error {
	query := `UPDATE inbox SET status = ?, last_error = ? WHERE id = ?`
	if status == InboxIgnored {
		query = `UPDATE inbox SET status = ?, last_error = ?, payload = '{}' WHERE id = ?`
	}

	_, err := s.db.ExecContext(ctx, query, status, errText, id)

	return err
}

// QueueInbound records that the pending messages waited in line with their
// conversation since that time. A message keeps the time it was first given.
func (s *Store) QueueInbound(ctx context.Context, ids []int64, at time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE inbox SET queued_at = ? WHERE id = ? AND queued_at = 0`,
				at.UnixMilli(), id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ParkInbound records that a message was turned away from a full line, so it
// waits for a later mention.
func (s *Store) ParkInbound(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE inbox SET parked = 1 WHERE id = ?`, id)

	return err
}

// RetryInbound records a failed attempt and returns the attempt count.
func (s *Store) RetryInbound(ctx context.Context, id int64, next time.Time, errText string) (int, error) {
	var attempts int
	err := s.db.QueryRowContext(ctx, `
UPDATE inbox SET attempts = attempts + 1, next_attempt_at = ?, last_error = ?
WHERE id = ? RETURNING attempts`, next.UnixMilli(), errText, id).Scan(&attempts)

	return attempts, err
}

// PurgeInbox deletes closed inbox rows received before the cutoff.
func (s *Store) PurgeInbox(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM inbox WHERE status != 'pending' AND received_at < ?`, before.UnixMilli())

	return err
}

const conversationColumns = `id, team, channel, root_ts, channel_name, t3_environment_id, t3_thread_id, seeded, created_at`

func scanConversation(row interface{ Scan(...any) error }) (core.Conversation, error) {
	var (
		c       core.Conversation
		created int64
	)
	err := row.Scan(&c.ID, &c.Key.Team, &c.Key.Channel, &c.Key.RootTS, &c.ChannelName,
		&c.Thread.EnvironmentID, &c.Thread.ThreadID, &c.Seeded, &created)
	c.CreatedAt = time.UnixMilli(created)

	return c, err
}

// Conversation returns the conversation for the key, if any.
func (s *Store) Conversation(ctx context.Context, key core.ConversationKey) (core.Conversation, bool, error) {
	c, err := scanConversation(s.db.QueryRowContext(ctx,
		`SELECT `+conversationColumns+` FROM conversations WHERE team = ? AND channel = ? AND root_ts = ?`,
		key.Team, key.Channel, key.RootTS))
	if errors.Is(err, sql.ErrNoRows) {
		return core.Conversation{}, false, nil
	}

	return c, err == nil, err
}

// ConversationByID returns the conversation with the given ID.
func (s *Store) ConversationByID(ctx context.Context, id int64) (core.Conversation, error) {
	return scanConversation(s.db.QueryRowContext(ctx,
		`SELECT `+conversationColumns+` FROM conversations WHERE id = ?`, id))
}

// CreateConversation returns the conversation for the key, creating it when
// missing.
func (s *Store) CreateConversation(ctx context.Context, key core.ConversationKey, channelName string) (core.Conversation, error) {
	now := s.nowMillis()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO conversations (team, channel, root_ts, channel_name, created_at, last_activity_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (team, channel, root_ts) DO NOTHING`,
		key.Team, key.Channel, key.RootTS, channelName, now, now)
	if err != nil {
		return core.Conversation{}, fmt.Errorf("create conversation: %w", err)
	}

	c, _, err := s.Conversation(ctx, key)

	return c, err
}

// SetConversationThread stores the T3 thread of a conversation.
func (s *Store) SetConversationThread(ctx context.Context, id int64, ref core.ThreadRef) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE conversations SET t3_environment_id = ?, t3_thread_id = ? WHERE id = ?`,
		ref.EnvironmentID, ref.ThreadID, id)

	return err
}

// MarkSeeded records that T3 accepted the conversation's first message.
func (s *Store) MarkSeeded(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE conversations SET seeded = 1 WHERE id = ?`, id)

	return err
}

// TouchConversation records activity, which keeps the background poll alive.
func (s *Store) TouchConversation(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE conversations SET last_activity_at = ? WHERE id = ?`, s.nowMillis(), id)

	return err
}

// ActiveConversations returns mapped conversations active since the cutoff.
func (s *Store) ActiveConversations(ctx context.Context, since time.Time) ([]core.Conversation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+conversationColumns+` FROM conversations
WHERE t3_thread_id != '' AND last_activity_at >= ? ORDER BY id`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.Conversation
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}

	return out, rows.Err()
}

// FilesFolder returns the name of the conversation's folder of shared files,
// giving it a new random name when it has none.
func (s *Store) FilesFolder(ctx context.Context, convID int64) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE conversations SET files_folder = ? WHERE id = ? AND files_folder = ''`,
		hex.EncodeToString(b[:]), convID); err != nil {
		return "", fmt.Errorf("name files folder: %w", err)
	}

	var name string
	err := s.db.QueryRowContext(ctx, `SELECT files_folder FROM conversations WHERE id = ?`, convID).Scan(&name)

	return name, err
}

// FilesFolderRef is a conversation's folder of shared files.
type FilesFolderRef struct {
	ConversationID int64
	Name           string
}

// IdleFilesFolders returns the files folders of conversations with no
// activity since the cutoff.
func (s *Store) IdleFilesFolders(ctx context.Context, before time.Time) ([]FilesFolderRef, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, files_folder FROM conversations
WHERE files_folder != '' AND last_activity_at < ? ORDER BY id`, before.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FilesFolderRef
	for rows.Next() {
		var ref FilesFolderRef
		if err := rows.Scan(&ref.ConversationID, &ref.Name); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}

	return out, rows.Err()
}

// ForgetFilesFolder records that a conversation's folder was deleted, unless
// it was renamed in the meantime.
func (s *Store) ForgetFilesFolder(ctx context.Context, ref FilesFolderRef) error {
	_, err := s.db.ExecContext(ctx, `UPDATE conversations SET files_folder = '' WHERE id = ? AND files_folder = ?`,
		ref.ConversationID, ref.Name)

	return err
}

// UnintroducedParticipants filters ids down to the users not yet introduced
// to the conversation's T3 thread, preserving order and dropping duplicates.
func (s *Store) UnintroducedParticipants(ctx context.Context, convID int64, ids []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}

	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		var n int
		err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM participants WHERE conversation_id = ? AND user_id = ?`, convID, id).Scan(&n)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			out = append(out, id)
		}
	}

	return out, nil
}

// MarkParticipantsIntroduced records users whose profile reached T3.
func (s *Store) MarkParticipantsIntroduced(ctx context.Context, convID int64, ids []string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			_, err := tx.ExecContext(ctx, `
INSERT INTO participants (conversation_id, user_id, introduced_at) VALUES (?, ?, ?)
ON CONFLICT DO NOTHING`, convID, id, s.nowMillis())
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// PollState is the durable activity cursor of a conversation.
type PollState struct {
	Cursor        core.Cursor
	ExpectedRunID string
}

// PollState returns the cursor, starting before the first item.
func (s *Store) PollState(ctx context.Context, convID int64) (PollState, error) {
	st := PollState{Cursor: core.CursorStart}
	err := s.db.QueryRowContext(ctx,
		`SELECT after_position, expected_run_id FROM poll_state WHERE conversation_id = ?`, convID).
		Scan(&st.Cursor, &st.ExpectedRunID)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}

	return st, err
}

// SetExpectedRun records the run started by the latest send.
func (s *Store) SetExpectedRun(ctx context.Context, convID int64, runID string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO poll_state (conversation_id, expected_run_id, updated_at) VALUES (?, ?, ?)
ON CONFLICT (conversation_id) DO UPDATE SET expected_run_id = excluded.expected_run_id, updated_at = excluded.updated_at`,
		convID, runID, s.nowMillis())

	return err
}

// RecordFailure queues a failure notice for a failed T3 run and clears
// expected_run_id in one transaction. Replayed calls are ignored by the
// unique delivery key. It returns whether a new delivery was queued.
func (s *Store) RecordFailure(ctx context.Context, conv core.Conversation, runID, message string) (bool, error) {
	inserted := false
	now := s.nowMillis()
	itemID := "run-failed:" + runID

	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
INSERT INTO deliveries (conversation_id, t3_environment_id, t3_thread_id, item_id, message, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (t3_environment_id, t3_thread_id, item_id) DO NOTHING`,
			conv.ID, conv.Thread.EnvironmentID, conv.Thread.ThreadID, itemID, message, now)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		inserted = n > 0

		_, err = tx.ExecContext(ctx, `
INSERT INTO poll_state (conversation_id, expected_run_id, updated_at) VALUES (?, '', ?)
ON CONFLICT (conversation_id) DO UPDATE SET expected_run_id = '', updated_at = excluded.updated_at`,
			conv.ID, now)
		if err != nil {
			return err
		}

		if inserted {
			_, err = tx.ExecContext(ctx, `UPDATE conversations SET last_activity_at = ? WHERE id = ?`, now, conv.ID)
		}

		return err
	})

	return inserted, err
}

// RecordActivity inserts new deliveries and advances the cursor in one
// transaction. Replayed items are ignored by the unique delivery key, and the
// cursor never moves backwards. It returns the number of new deliveries.
func (s *Store) RecordActivity(ctx context.Context, conv core.Conversation, replies []core.AgentReply, cursor core.Cursor) (int, error) {
	inserted := 0
	now := s.nowMillis()

	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range replies {
			res, err := tx.ExecContext(ctx, `
INSERT INTO deliveries (conversation_id, t3_environment_id, t3_thread_id, item_id, message, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (t3_environment_id, t3_thread_id, item_id) DO NOTHING`,
				conv.ID, conv.Thread.EnvironmentID, conv.Thread.ThreadID, r.ItemID, r.Message, now)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			inserted += int(n)
		}

		_, err := tx.ExecContext(ctx, `
INSERT INTO poll_state (conversation_id, after_position, updated_at) VALUES (?, ?, ?)
ON CONFLICT (conversation_id) DO UPDATE SET
	after_position = MAX(after_position, excluded.after_position),
	updated_at = excluded.updated_at`, conv.ID, cursor, now)
		if err != nil {
			return err
		}

		if inserted > 0 {
			_, err = tx.ExecContext(ctx, `UPDATE conversations SET last_activity_at = ? WHERE id = ?`, now, conv.ID)
		}

		return err
	})

	return inserted, err
}

// ClaimDelivery leases the next open delivery. Deliveries of a conversation
// are claimed strictly in order, so a reply never overtakes an earlier one
// that is waiting for a retry.
func (s *Store) ClaimDelivery(ctx context.Context, lease time.Duration) (core.Delivery, bool, error) {
	var (
		d     core.Delivery
		found bool
	)

	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.nowMillis()
		var envID, threadID, itemID string

		err := tx.QueryRowContext(ctx, `
SELECT d.id, d.conversation_id, d.t3_environment_id, d.t3_thread_id, d.item_id, d.message, d.status, d.attempts,
       c.channel, c.root_ts
FROM deliveries d JOIN conversations c ON c.id = d.conversation_id
WHERE d.status IN ('pending', 'sending', 'uncertain')
  AND d.next_attempt_at <= ? AND d.lease_until <= ?
  AND NOT EXISTS (
	SELECT 1 FROM deliveries e
	WHERE e.conversation_id = d.conversation_id AND e.id < d.id
	  AND e.status IN ('pending', 'sending', 'uncertain'))
ORDER BY d.id LIMIT 1`, now, now).
			Scan(&d.ID, &d.ConversationID, &envID, &threadID, &itemID, &d.Message, &d.Status, &d.Attempts,
				&d.Channel, &d.RootTS)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET lease_until = ?, attempts = attempts + 1 WHERE id = ?`,
			now+lease.Milliseconds(), d.ID)
		if err != nil {
			return err
		}

		d.Attempts++
		d.Key = core.DeliveryKey(core.ThreadRef{EnvironmentID: envID, ThreadID: threadID}, itemID)
		found = true

		return nil
	})

	return d, found, err
}

// MarkSending records that a post is about to be submitted. A crash after
// this point leaves the delivery uncertain.
func (s *Store) MarkSending(ctx context.Context, id int64) error {
	return s.setDeliveryStatus(ctx, id, core.DeliverySending, "")
}

// MarkSent records the Slack timestamp of a posted delivery.
func (s *Store) MarkSent(ctx context.Context, id int64, slackTS string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE deliveries SET status = 'sent', slack_ts = ?, lease_until = 0, last_error = '' WHERE id = ?`, slackTS, id)

	return err
}

// RetryDelivery releases the lease and schedules another attempt with the
// given status (pending or uncertain).
func (s *Store) RetryDelivery(ctx context.Context, id int64, status string, next time.Time, errText string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE deliveries SET status = ?, next_attempt_at = ?, lease_until = 0, last_error = ? WHERE id = ?`,
		status, next.UnixMilli(), errText, id)

	return err
}

// FailDelivery gives up on a delivery.
func (s *Store) FailDelivery(ctx context.Context, id int64, errText string) error {
	return s.setDeliveryStatus(ctx, id, core.DeliveryFailed, errText)
}

func (s *Store) setDeliveryStatus(ctx context.Context, id int64, status, errText string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deliveries SET status = ?, last_error = ? WHERE id = ?`, status, errText, id)

	return err
}

// DeliveryStatus returns the status of the delivery for an item, for tests
// and diagnostics.
func (s *Store) DeliveryStatus(ctx context.Context, ref core.ThreadRef, itemID string) (string, error) {
	var status string
	err := s.db.QueryRowContext(ctx,
		`SELECT status FROM deliveries WHERE t3_environment_id = ? AND t3_thread_id = ? AND item_id = ?`,
		ref.EnvironmentID, ref.ThreadID, itemID).Scan(&status)

	return status, err
}
