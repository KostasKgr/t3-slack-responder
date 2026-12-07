// Package slackio adapts slack-go to the core ports: a Socket Mode event
// source and a Web API client.
package slackio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"app/internal/core"
)

// MetadataEventType tags every reply the adapter posts, so an uncertain post
// can be found again by its delivery key.
const MetadataEventType = "slack_responder_delivery"

// The agent writes standard Markdown, which Slack renders from a markdown block;
// the text field alone is read as mrkdwn, where [text](url) and **bold** don't
// work. Markdown blocks hold at most 12,000 characters, so a longer reply goes
// out as text only.
const markdownBlockLimit = 12000

// APIOptions configures the slack-go client.
type APIOptions struct {
	BotToken    string
	AppToken    string
	APIURL      string
	HTTPTimeout time.Duration
	Debug       bool
	Logger      *slog.Logger
}

// NewAPI creates the slack-go client shared by the source and the client.
func NewAPI(opts APIOptions) *slack.Client {
	options := []slack.Option{
		slack.OptionAppLevelToken(opts.AppToken),
		slack.OptionHTTPClient(&http.Client{Timeout: opts.HTTPTimeout}),
		slack.OptionDebug(opts.Debug),
		slack.OptionLog(slogLogger{opts.Logger.With("component", "slack-api")}),
	}
	if opts.APIURL != "" {
		options = append(options, slack.OptionAPIURL(opts.APIURL))
	}

	return slack.New(opts.BotToken, options...)
}

// slogLogger routes slack-go's debug output to slog.
type slogLogger struct{ l *slog.Logger }

func (s slogLogger) Output(_ int, msg string) error {
	s.l.Debug(msg)
	return nil
}

// Identity is who the bot is in the workspace.
type Identity struct {
	TeamID    string
	BotUserID string
	BotID     string
}

// WhoAmI resolves the bot's identity with auth.test.
func WhoAmI(ctx context.Context, api *slack.Client) (Identity, error) {
	resp, err := api.AuthTestContext(ctx)
	if err != nil {
		return Identity{}, err
	}

	return Identity{TeamID: resp.TeamID, BotUserID: resp.UserID, BotID: resp.BotID}, nil
}

// Client implements core.SlackAPI.
type Client struct {
	api      *slack.Client
	log      *slog.Logger
	identity Identity
	// profileFields maps envelope attributes to custom profile field labels.
	profileFields map[string]string
	// Shared files are downloaded with the bot token, which only goes to
	// Slack's hosts or the configured API host.
	files    *http.Client
	botToken string
	apiHost  string

	mu sync.Mutex
	// fieldIDs maps the attributes to the workspace's field IDs once
	// team.profile.get answers. Labels it doesn't list are left out.
	fieldIDs map[string]string
}

var _ core.SlackAPI = (*Client)(nil)

// NewClient wraps the slack-go client made with the same options.
func NewClient(api *slack.Client, opts APIOptions, identity Identity, profileFields map[string]string) *Client {
	c := &Client{
		api:           api,
		log:           opts.Logger.With("component", "slack-api"),
		identity:      identity,
		profileFields: profileFields,
		files:         &http.Client{Timeout: opts.HTTPTimeout},
		botToken:      opts.BotToken,
	}
	if u, err := url.Parse(opts.APIURL); err == nil {
		c.apiHost = u.Host
	}

	return c
}

// PostReply posts into the thread, tagged with the delivery key.
func (c *Client) PostReply(ctx context.Context, r core.Reply) (string, error) {
	options := []slack.MsgOption{
		// Notifications and previews show the text, even with blocks.
		slack.MsgOptionText(r.Text, false),
		slack.MsgOptionTS(r.RootTS),
	}
	if utf8.RuneCountInString(r.Text) <= markdownBlockLimit {
		options = append(options, slack.MsgOptionBlocks(slack.NewMarkdownBlock("", r.Text)))
	}
	if r.DeliveryKey != "" {
		options = append(options, slack.MsgOptionMetadata(slack.SlackMetadata{
			EventType:    MetadataEventType,
			EventPayload: map[string]any{"delivery_key": r.DeliveryKey},
		}))
	}

	_, ts, err := c.api.PostMessageContext(ctx, r.Channel, options...)
	if err != nil {
		return "", classifyPostError(err)
	}

	return ts, nil
}

// Slack errors that will not succeed on retry.
var permanentErrors = map[string]bool{
	"channel_not_found":       true,
	"not_in_channel":          true,
	"is_archived":             true,
	"msg_too_long":            true,
	"no_text":                 true,
	"invalid_auth":            true,
	"not_authed":              true,
	"account_inactive":        true,
	"token_revoked":           true,
	"missing_scope":           true,
	"restricted_action":       true,
	"invalid_metadata_format": true,
	"invalid_metadata_schema": true,
}

func classifyPostError(err error) error {
	var rateLimited *slack.RateLimitedError
	if errors.As(err, &rateLimited) {
		return &core.DeliveryError{Kind: core.PostRetryable, RetryAfter: rateLimited.RetryAfter, Err: err}
	}

	// Slack answered ok:false, so nothing was posted.
	var apiErr slack.SlackErrorResponse
	if errors.As(err, &apiErr) {
		if permanentErrors[apiErr.Err] {
			return &core.DeliveryError{Kind: core.PostPermanent, Err: err}
		}

		return &core.DeliveryError{Kind: core.PostRetryable, Err: err}
	}

	// Timeouts, dropped connections and 5xx answers may or may not have
	// posted the message.
	return &core.DeliveryError{Kind: core.PostUncertain, Err: err}
}

// FindReply looks for the bot's own reply with this delivery key.
func (c *Client) FindReply(ctx context.Context, channel, rootTS, deliveryKey string) (string, bool, error) {
	cursor := ""

	for {
		msgs, hasMore, next, err := c.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID:          channel,
			Timestamp:          rootTS,
			Cursor:             cursor,
			Limit:              200,
			IncludeAllMetadata: true,
		})
		if err != nil {
			return "", false, err
		}

		for _, m := range msgs {
			if m.ThreadTimestamp != rootTS || m.Timestamp == "" || m.Timestamp == rootTS {
				continue
			}
			// The bot's identity and key match replies tagged by older builds too.
			if m.Metadata.EventType != "" && m.Metadata.EventPayload["delivery_key"] == deliveryKey && c.ownsMessage(m) {
				return m.Timestamp, true, nil
			}
		}

		if !hasMore || next == "" {
			return "", false, nil
		}
		cursor = next
	}
}

func (c *Client) ownsMessage(m slack.Message) bool {
	if m.BotID != "" {
		return m.BotID == c.identity.BotID
	}

	return m.User != "" && m.User == c.identity.BotUserID
}

// AddReaction adds an emoji reaction, ignoring one that is already there.
func (c *Client) AddReaction(ctx context.Context, channel, ts, emoji string) error {
	err := c.api.AddReactionContext(ctx, emoji, slack.NewRefToMessage(channel, ts))

	var apiErr slack.SlackErrorResponse
	if errors.As(err, &apiErr) && apiErr.Err == "already_reacted" {
		return nil
	}

	return err
}

// PostEphemeral posts a message only the user sees, with chat.postEphemeral.
func (c *Client) PostEphemeral(ctx context.Context, channel, user, threadTS, text string) error {
	options := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if threadTS != "" {
		options = append(options, slack.MsgOptionTS(threadTS))
	}

	_, err := c.api.PostEphemeralContext(ctx, channel, user, options...)

	return err
}

// SetStatus shows a status under the thread with assistant.threads.setStatus,
// or clears it when status is empty.
func (c *Client) SetStatus(ctx context.Context, channel, rootTS, status string) error {
	return c.api.SetAssistantThreadsStatusContext(ctx, slack.AssistantThreadsSetStatusParameters{
		ChannelID: channel, ThreadTS: rootTS, Status: status,
	})
}

// User returns a member's profile.
func (c *Client) User(ctx context.Context, id string) (core.Participant, error) {
	u, err := c.api.GetUserInfoContext(ctx, id)
	if err != nil {
		return core.Participant{}, err
	}

	name := u.Profile.DisplayName
	if name == "" {
		name = u.RealName
	}
	if name == "" {
		name = u.Name
	}

	return core.Participant{
		ID: u.ID, Name: name, FullName: u.RealName, Email: u.Profile.Email, Title: u.Profile.Title,
		TZ: u.TZ, Fields: c.customFields(ctx, u.ID),
	}, nil
}

// customFields reads the configured custom profile fields. users.info leaves
// them out, so they come from users.profile.get, keyed by the field IDs that
// team.profile.get lists for the labels. It is best effort: without them the
// participant is still introduced.
func (c *Client) customFields(ctx context.Context, userID string) map[string]string {
	if len(c.profileFields) == 0 {
		return nil
	}

	ids, err := c.resolveFieldIDs(ctx)
	if err != nil {
		c.log.Warn("Failed to read the Slack profile fields", "error", err)
		return nil
	}
	if len(ids) == 0 {
		return nil
	}

	profile, err := c.api.GetUserProfileContext(ctx, &slack.GetUserProfileParameters{UserID: userID})
	if err != nil {
		c.log.Warn("Failed to read the Slack user's profile fields", "user", userID, "error", err)
		return nil
	}

	values := profile.Fields.ToMap()
	fields := map[string]string{}
	for name, id := range ids {
		if v := values[id].Value; v != "" {
			fields[name] = v
		}
	}
	if len(fields) == 0 {
		return nil
	}

	return fields
}

func (c *Client) resolveFieldIDs(ctx context.Context) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.fieldIDs != nil {
		return c.fieldIDs, nil
	}

	profile, err := c.api.GetTeamProfileContext(ctx)
	if err != nil {
		return nil, err
	}

	ids := map[string]string{}
	for name, label := range c.profileFields {
		for _, f := range profile.Fields {
			if strings.EqualFold(f.Label, label) {
				ids[name] = f.ID
				break
			}
		}
		if _, ok := ids[name]; !ok {
			c.log.Warn("No Slack profile field has this label", "label", label, "attribute", name)
		}
	}
	c.fieldIDs = ids

	return ids, nil
}

// Channel returns a channel's name and kind.
func (c *Client) Channel(ctx context.Context, id string) (core.Channel, error) {
	ch, err := c.api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: id})
	if err != nil {
		return core.Channel{}, err
	}

	return core.Channel{
		Name: ch.Name,
		DM:   ch.IsIM || ch.IsMpIM,
		// A shared channel counts as external unless Slack marks it as
		// shared only within the organisation.
		External: ch.IsExtShared || ch.IsPendingExtShared || (ch.IsShared && !ch.IsOrgShared),
	}, nil
}

// ThreadMessages returns the root and replies of a thread, oldest first.
func (c *Client) ThreadMessages(ctx context.Context, channel, rootTS string) ([]core.HistoryMessage, error) {
	var (
		out    []core.HistoryMessage
		cursor string
	)

	for {
		msgs, hasMore, next, err := c.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: channel,
			Timestamp: rootTS,
			Cursor:    cursor,
			Limit:     200,
		})
		if err != nil {
			return nil, err
		}

		for _, m := range msgs {
			out = append(out, core.HistoryMessage{AuthorID: m.User, BotID: m.BotID, TS: m.Timestamp, Text: m.Text, Files: coreFiles(m.Files)})
		}

		if !hasMore || next == "" {
			return out, nil
		}
		cursor = next
	}
}

// DownloadFile writes a shared file's content to w, from its private URL.
func (c *Client) DownloadFile(ctx context.Context, f core.File, w io.Writer) error {
	if f.URL == "" {
		return errors.New("the file has no download URL")
	}

	u, err := url.Parse(f.URL)
	if err != nil {
		return fmt.Errorf("parse the file URL: %w", err)
	}
	if !c.slackHost(u) {
		return fmt.Errorf("the file URL is not on a Slack host: %s", u.Host)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	resp, err := c.files.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download the file: HTTP %d", resp.StatusCode)
	}

	// Slack answers a request it won't authorise, such as one from a bot
	// without files:read, with its sign-in page.
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType == "text/html" && f.Mimetype != "text/html" {
		return errors.New("slack returned a web page instead of the file; check the bot has the files:read scope")
	}

	_, err = io.Copy(w, resp.Body)

	return err
}

// slackHost reports whether the bot token may go to the URL's host: Slack
// itself over HTTPS, or the configured API host, which a fake Slack uses.
func (c *Client) slackHost(u *url.URL) bool {
	host := u.Hostname()
	if u.Scheme == "https" && (host == "slack.com" || strings.HasSuffix(host, ".slack.com")) {
		return true
	}

	return c.apiHost != "" && u.Host == c.apiHost
}
