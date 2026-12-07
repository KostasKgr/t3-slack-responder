// Command slack-responder relays Slack conversations to T3: Slack
// messages become T3 thread messages, and the agent's reply_in_slack_thread
// tool calls become Slack thread replies.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lmittmann/tint"
	"github.com/urfave/cli/v3"
	"golang.org/x/sync/errgroup"

	"app/internal/config"
	"app/internal/core"
	"app/internal/enrich"
	"app/internal/files"
	"app/internal/inbound"
	"app/internal/outbound"
	"app/internal/slackio"
	"app/internal/store"
	"app/internal/t3"
)

func main() {
	slog.SetDefault(slog.New(
		tint.NewHandler(os.Stderr, &tint.Options{
			Level:      logLevel(),
			TimeFormat: time.DateTime,
			NoColor:    os.Getenv("NO_COLOR") != "",
		}),
	))

	rootCmd := &cli.Command{
		Name:           "slack-responder",
		Usage:          "Relay Slack conversations to T3",
		DefaultCommand: "run",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Value: "config.yml", Usage: "path to the YAML configuration"},
		},
		Commands: []*cli.Command{
			{
				Name:   "run",
				Usage:  "Run the Slack Socket Mode responder",
				Action: run,
			},
			authCommand(),
		},
	}

	if err := rootCmd.Run(context.Background(), os.Args); err != nil {
		slog.Error("command failed", "error", err)
		os.Exit(1)
	}
}

func logLevel() slog.Level {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("LOG_LEVEL"))); err != nil {
		return slog.LevelInfo
	}

	return level
}

// logChannels says where the bot answers.
func logChannels(log *slog.Logger, c config.Channels) {
	if c.All {
		log.Info("Answering in every channel the bot is in, except direct messages and channels shared with other organisations",
			"allow", c.Allow, "deny", c.Deny)
		return
	}

	log.Info("Answering only in the allowed channels", "allow", c.Allow, "deny", c.Deny)
}

func run(ctx context.Context, cmd *cli.Command) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log := slog.Default()

	cfg, err := config.Load(cmd.String("config"))
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	appToken, err := cfg.SlackAppToken()
	if err != nil {
		return err
	}

	botToken, err := cfg.SlackBotToken()
	if err != nil {
		return err
	}

	t3Token, err := cfg.T3Token()
	if err != nil {
		return err
	}

	t3Expires, err := cfg.T3TokenExpiry()
	switch {
	case err != nil:
		log.Warn("Not checking when the T3 token expires: t3-auth finish records it", "error", err)
	case !t3Expires.IsZero():
		t3.LogExpiry(log, t3Expires, time.Now())
	}

	st, err := store.Open(cfg.Store.Path)
	if err != nil {
		return err
	}
	defer st.Close()

	api := slackio.NewAPI(slackio.APIOptions{
		BotToken:    botToken,
		AppToken:    appToken,
		APIURL:      cfg.Slack.APIURL,
		HTTPTimeout: cfg.Slack.HTTPTimeout.D(),
		Debug:       cfg.Slack.Debug,
		Logger:      log,
	})

	identity, err := slackio.WhoAmI(ctx, api)
	if err != nil {
		return fmt.Errorf("slack auth.test: %w", err)
	}
	log.Info("Authenticated with Slack", "team", identity.TeamID, "bot_user", identity.BotUserID)
	logChannels(log, cfg.Channels)

	slackClient := slackio.NewClient(api, slackio.APIOptions{
		BotToken:    botToken,
		APIURL:      cfg.Slack.APIURL,
		HTTPTimeout: cfg.Slack.HTTPTimeout.D(),
		Logger:      log,
	}, identity, cfg.Slack.ProfileFields)

	var model *t3.Model
	if m := cfg.T3.Model; m != nil {
		model = &t3.Model{Model: m.Model, Provider: m.Provider, InstanceID: m.InstanceID, Options: m.Options}
	}

	t3Client := t3.New(t3.Options{
		URL:           cfg.T3.MCPURL,
		Token:         t3Token,
		ProjectID:     cfg.T3.ProjectID,
		EnvironmentID: cfg.T3.EnvironmentID,
		RuntimeMode:   cfg.T3.RuntimeMode,
		Model:         model,
		ReplyTool:     cfg.T3.ReplyTool,
		ReplyOutput:   cfg.T3.ReplyOutput,
		Logger:        log,
	})
	defer t3Client.Close()

	// Fail fast on a bad token or a grant without the required tools.
	if err := t3Client.Connect(ctx); err != nil {
		return err
	}

	var folders *files.Folders
	if cfg.Files.Dir != "" {
		if folders, err = files.Open(cfg.Files.Dir, st, cfg.Files.Keep.D(), log); err != nil {
			return fmt.Errorf("open the shared files folder: %w", err)
		}
	} else {
		log.Info("files.dir is not set: shared files are described, and text files previewed, only")
	}

	users := enrich.NewUserCache(slackClient, time.Hour, log)
	channels := enrich.NewChannelCache(slackClient, 10*time.Minute)

	enrichers := []core.Enricher{
		&enrich.ThreadBackfill{Slack: slackClient, Users: users, Limit: 50},
		&enrich.Participants{Users: users, Store: st, BotUserID: identity.BotUserID},
		&enrich.MentionText{Users: users},
		&enrich.Files{Slack: slackClient, Folders: folders, TextBytes: cfg.Files.TextBytes, Log: log.With("component", "files")},
	}

	deliverer := outbound.NewDeliverer(st, slackClient, outbound.DeliveryOptions{
		Interval:    cfg.Delivery.Interval.D(),
		MaxAttempts: cfg.Delivery.MaxAttempts,
		Lease:       2*cfg.Slack.HTTPTimeout.D() + 5*time.Second,
	}, log)

	poller := outbound.NewPoller(st, t3Client, outbound.PollOptions{
		PollCadence: core.PollCadence{
			Fast:       cfg.Poll.Fast.D(),
			Quiet:      cfg.Poll.Quiet.D(),
			Waiting:    cfg.Poll.Waiting.D(),
			Background: cfg.Poll.Background.D(),
			FastFor:    cfg.Poll.FastFor.D(),
		},
		Recent: cfg.Poll.Recent.D(),
	}, deliverer.Notify, log)

	var status *outbound.Status
	if cfg.Slack.WorkingStatus != "" {
		status = outbound.NewStatus(slackClient, cfg.Slack.WorkingStatus, log)
		poller.OnLive(status.Seen)
		deliverer.OnPosted(status.Posted)
	}

	processor := inbound.NewProcessor(st, slackClient, t3Client, channels, enrichers, poller.Wake, inbound.Options{
		BotUserID:   identity.BotUserID,
		Allowed:     cfg.IsChannelAllowed,
		Retry:       cfg.Inbox.Retry.D(),
		MaxAttempts: cfg.Inbox.MaxAttempts,
		Busy:        poller.Busy,
		Live:        poller.Live,
		Ready:       poller.Ready,
		Slots:       cfg.Queue.Slots,
		QueueSize:   cfg.Queue.Size,
	}, log)

	// Replies held during a turn, and conversations waiting in line, go out
	// as soon as a turn ends.
	poller.OnIdle(processor.Notify)

	source := slackio.NewSource(api, identity.BotUserID, cfg.Slack.Debug, log)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return source.Run(ctx, processor.Enqueue) })
	g.Go(func() error { return processor.Run(ctx) })
	g.Go(func() error { return poller.Run(ctx) })
	g.Go(func() error { return deliverer.Run(ctx) })
	if status != nil {
		g.Go(func() error { return status.Run(ctx) })
	}
	if folders != nil {
		g.Go(func() error { return folders.Run(ctx) })
	}
	if !t3Expires.IsZero() {
		g.Go(func() error { return t3.WatchExpiry(ctx, t3Expires, log) })
	}

	err = g.Wait()
	log.Info("Slack responder stopped")

	return err
}
