package slackio

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"app/internal/core"
)

// Handler persists an inbound message. Returning an error leaves the event
// unacknowledged, so Slack redelivers it.
type Handler func(ctx context.Context, msg core.InboundMessage) error

// Source receives Slack events over Socket Mode.
type Source struct {
	client    *socketmode.Client
	botUserID string
	log       *slog.Logger
}

func NewSource(api *slack.Client, botUserID string, debug bool, logger *slog.Logger) *Source {
	log := logger.With("component", "socketmode")

	return &Source{
		client: socketmode.New(api,
			socketmode.OptionDebug(debug),
			socketmode.OptionLog(slogLogger{log}),
		),
		botUserID: botUserID,
		log:       log,
	}
}

// Run connects and dispatches events until the context ends.
func (s *Source) Run(ctx context.Context, handle Handler) error {
	errc := make(chan error, 1)
	go func() { errc <- s.client.RunContext(ctx) }()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("slack socket mode: %w", err)
		case evt := <-s.client.Events:
			s.dispatch(ctx, evt, handle)
		}
	}
}

func (s *Source) dispatch(ctx context.Context, evt socketmode.Event, handle Handler) {
	switch evt.Type {
	case socketmode.EventTypeConnecting:
		s.log.Info("Connecting to Slack with Socket Mode")
	case socketmode.EventTypeConnected:
		s.log.Info("Connected to Slack with Socket Mode")
	case socketmode.EventTypeConnectionError:
		s.log.Error("Slack connection failed, retrying", "error", evt.Data)
	case socketmode.EventTypeEventsAPI:
		apiEvent, ok := evt.Data.(slackevents.EventsAPIEvent)
		if !ok {
			s.ack(evt)
			return
		}

		if msg, ok := Normalize(apiEvent, s.botUserID); ok {
			if err := handle(ctx, msg); err != nil {
				// No ack: Slack redelivers the event.
				s.log.Error("Failed to persist inbound message", "error", err, "channel", msg.Channel, "ts", msg.TS)
				return
			}
		}

		s.ack(evt)
	case socketmode.EventTypeInteractive, socketmode.EventTypeSlashCommand:
		s.log.Debug("Ignoring unsupported interaction", "type", evt.Type)
		s.ack(evt)
	}
}

func (s *Source) ack(evt socketmode.Event) {
	if evt.Request != nil {
		s.client.Ack(*evt.Request)
	}
}

// Normalize turns message and app_mention events into an InboundMessage.
// Mentions are detected from the text, so both events of a mention message
// produce the same InboundMessage regardless of arrival order.
func Normalize(apiEvent slackevents.EventsAPIEvent, botUserID string) (core.InboundMessage, bool) {
	if apiEvent.Type != slackevents.CallbackEvent {
		return core.InboundMessage{}, false
	}

	var msg core.InboundMessage

	switch ev := apiEvent.InnerEvent.Data.(type) {
	case *slackevents.MessageEvent:
		msg = core.InboundMessage{
			Channel: ev.Channel, User: ev.User, BotID: ev.BotID, SubType: ev.SubType,
			TS: ev.TimeStamp, ThreadTS: ev.ThreadTimeStamp, Text: ev.Text,
		}
	case *slackevents.AppMentionEvent:
		msg = core.InboundMessage{
			Channel: ev.Channel, User: ev.User, BotID: ev.BotID,
			TS: ev.TimeStamp, ThreadTS: ev.ThreadTimeStamp, Text: ev.Text,
		}
	default:
		return core.InboundMessage{}, false
	}

	if msg.Channel == "" || msg.TS == "" {
		return core.InboundMessage{}, false
	}

	msg.Team = apiEvent.TeamID
	msg.Mentioned = core.MentionsUser(msg.Text, botUserID)
	msg.Files = eventFiles(apiEvent)

	return msg, true
}

// eventFiles reads the shared files from the raw event. slack-go keeps them
// on message events only, and Slack may deliver the app_mention first, so the
// inbox could keep the copy without them.
func eventFiles(apiEvent slackevents.EventsAPIEvent) []core.File {
	cb, ok := apiEvent.Data.(*slackevents.EventsAPICallbackEvent)
	if !ok || cb.InnerEvent == nil {
		return nil
	}

	var inner struct {
		Files []slack.File `json:"files"`
	}
	if err := json.Unmarshal(*cb.InnerEvent, &inner); err != nil {
		return nil
	}

	return coreFiles(inner.Files)
}

func coreFiles(files []slack.File) []core.File {
	if len(files) == 0 {
		return nil
	}

	out := make([]core.File, 0, len(files))
	for _, f := range files {
		file := core.File{ID: f.ID, Name: f.Name, Mimetype: f.Mimetype, Size: f.Size}
		// External files, such as Google Drive links, and deleted ones have
		// no content in Slack.
		if !f.IsExternal && f.Mode != "external" && f.Mode != "tombstone" {
			file.URL = f.URLPrivateDownload
			if file.URL == "" {
				file.URL = f.URLPrivate
			}
		}
		out = append(out, file)
	}

	return out
}
