// Package enrich adds Slack context to the envelopes forwarded to T3, and
// caches the Slack lookups it needs.
package enrich

import (
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"sync"
	"time"

	"app/internal/core"
)

// UserCache caches Slack profiles to spare the users.info rate limit.
type UserCache struct {
	api core.SlackAPI
	ttl time.Duration
	log *slog.Logger

	mu      sync.Mutex
	entries map[string]cachedUser
}

type cachedUser struct {
	user    core.Participant
	expires time.Time
}

func NewUserCache(api core.SlackAPI, ttl time.Duration, logger *slog.Logger) *UserCache {
	return &UserCache{api: api, ttl: ttl, log: logger, entries: map[string]cachedUser{}}
}

// Get returns the profile, falling back to the bare ID when Slack can't
// resolve it.
func (c *UserCache) Get(ctx context.Context, id string) core.Participant {
	c.mu.Lock()
	entry, ok := c.entries[id]
	c.mu.Unlock()

	if ok && time.Now().Before(entry.expires) {
		return entry.user
	}

	user, err := c.api.User(ctx, id)
	if err != nil {
		c.log.Warn("Failed to resolve Slack user", "user", id, "error", err)
		return core.Participant{ID: id, Name: id}
	}

	c.mu.Lock()
	c.entries[id] = cachedUser{user: user, expires: time.Now().Add(c.ttl)}
	c.mu.Unlock()

	return user
}

// ChannelCache caches Slack channels in memory to avoid repeated API calls.
// Entries expire, so a renamed channel, or one that becomes shared with
// another organisation, is seen without a restart.
type ChannelCache struct {
	api core.SlackAPI
	ttl time.Duration

	mu      sync.Mutex
	entries map[string]cachedChannel
}

type cachedChannel struct {
	channel core.Channel
	expires time.Time
}

func NewChannelCache(api core.SlackAPI, ttl time.Duration) *ChannelCache {
	return &ChannelCache{api: api, ttl: ttl, entries: map[string]cachedChannel{}}
}

// Get resolves the channel, caching the result.
func (c *ChannelCache) Get(ctx context.Context, channelID string) (core.Channel, error) {
	c.mu.Lock()
	entry, ok := c.entries[channelID]
	c.mu.Unlock()

	if ok && time.Now().Before(entry.expires) {
		return entry.channel, nil
	}

	channel, err := c.api.Channel(ctx, channelID)
	if err != nil {
		return core.Channel{}, err
	}

	c.mu.Lock()
	c.entries[channelID] = cachedChannel{channel: channel, expires: time.Now().Add(c.ttl)}
	c.mu.Unlock()

	return channel, nil
}

var mentionPattern = regexp.MustCompile(`<@([UW][A-Z0-9]+)(?:\|[^>]*)?>`)

func mentionedUsers(text string) []string {
	var ids []string
	for _, m := range mentionPattern.FindAllStringSubmatch(text, -1) {
		ids = append(ids, m[1])
	}

	return ids
}

func resolveMentions(ctx context.Context, users *UserCache, text string) string {
	return mentionPattern.ReplaceAllStringFunc(text, func(m string) string {
		id := mentionPattern.FindStringSubmatch(m)[1]
		return "@" + users.Get(ctx, id).Name
	})
}

// IntroductionStore tracks which profiles a T3 thread has already seen.
type IntroductionStore interface {
	UnintroducedParticipants(ctx context.Context, convID int64, ids []string) ([]string, error)
}

// Participants names the author and introduces each Slack user's profile once
// per T3 thread: the author and anyone mentioned. The inbound pipeline marks
// them introduced after T3 accepts the message.
type Participants struct {
	Users     *UserCache
	Store     IntroductionStore
	BotUserID string
}

func (p *Participants) OnThreadCreate(context.Context, core.Conversation, core.InboundMessage, *core.Envelope) error {
	return nil
}

func (p *Participants) OnMessage(ctx context.Context, conv core.Conversation, msg core.InboundMessage, env *core.Envelope) error {
	env.Author = p.Users.Get(ctx, msg.User).Name

	candidates := []string{msg.User}
	for _, id := range mentionedUsers(msg.Text) {
		if id != p.BotUserID {
			candidates = append(candidates, id)
		}
	}

	ids, err := p.Store.UnintroducedParticipants(ctx, conv.ID, candidates)
	if err != nil {
		return err
	}

	for _, id := range ids {
		env.Participants = append(env.Participants, p.Users.Get(ctx, id))
	}

	return nil
}

// MentionText rewrites <@U123> mentions in the message to @Name.
type MentionText struct {
	Users *UserCache
}

func (m *MentionText) OnThreadCreate(context.Context, core.Conversation, core.InboundMessage, *core.Envelope) error {
	return nil
}

func (m *MentionText) OnMessage(ctx context.Context, _ core.Conversation, _ core.InboundMessage, env *core.Envelope) error {
	env.Text = resolveMentions(ctx, m.Users, env.Text)

	return nil
}

// ThreadBackfill includes the earlier messages of a Slack thread when the
// conversation starts with a mention partway through it.
type ThreadBackfill struct {
	Slack core.SlackAPI
	Users *UserCache
	// Limit is the most recent number of messages kept.
	Limit int
}

func (b *ThreadBackfill) OnThreadCreate(ctx context.Context, _ core.Conversation, msg core.InboundMessage, env *core.Envelope) error {
	if !msg.IsReply() {
		return nil
	}

	thread, err := b.Slack.ThreadMessages(ctx, msg.Channel, msg.RootTS())
	if err != nil {
		return err
	}

	var history []core.HistoryMessage
	for _, h := range thread {
		if !tsBefore(h.TS, msg.TS) {
			continue
		}
		if h.AuthorID != "" {
			h.Author = b.Users.Get(ctx, h.AuthorID).Name
		}
		h.Text = resolveMentions(ctx, b.Users, h.Text)
		history = append(history, h)
	}

	if b.Limit > 0 && len(history) > b.Limit {
		history = history[len(history)-b.Limit:]
	}
	env.History = history

	return nil
}

func (b *ThreadBackfill) OnMessage(context.Context, core.Conversation, core.InboundMessage, *core.Envelope) error {
	return nil
}

// tsBefore compares Slack timestamps ("1763550000.000100") numerically.
func tsBefore(a, b string) bool {
	fa, errA := strconv.ParseFloat(a, 64)
	fb, errB := strconv.ParseFloat(b, 64)
	if errA != nil || errB != nil {
		return a < b
	}

	return fa < fb
}
