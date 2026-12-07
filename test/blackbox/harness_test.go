// Package blackbox runs the real slack-responder binary against fake Slack and
// fake T3 servers and checks its behaviour only through those fakes.
package blackbox

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"app/fakes/slackfake"
	"app/fakes/t3fake"
)

var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "slack-responder-blackbox-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	binPath = filepath.Join(dir, "slack-responder")

	args := []string{"build", "-o", binPath}
	if os.Getenv("BLACKBOX_RACE") != "" {
		args = append(args, "-race")
	}
	build := exec.Command("go", append(args, "./cmd/slack-responder")...)
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build slack-responder: %v\n%s", err, out)
		os.Exit(1)
	}

	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// Workspace seeded into the Slack fake.
const (
	helpChannel   = "C0HELP"
	helpName      = "platform-support"
	randomChannel = "C0RANDOM"
	// acmeChannel and partnerChannel are shared with other organisations
	// (Slack Connect).
	acmeChannel    = "C0ACME"
	partnerChannel = "C0PARTNER"
	jane           = "U0JANE"
	bob            = "U0BOB"
	botMention     = "<@" + slackfake.BotUserID + ">"
)

const waitTimeout = 10 * time.Second

// Env is one adapter process wired to its own fakes, config and database.
type Env struct {
	t     *testing.T
	Slack *slackfake.Server
	T3    *t3fake.Server
	// FilesDir is where the adapter saves shared files.
	FilesDir string

	dir              string
	cfgPath          string
	channels         string
	queue            string
	token            string
	tokenFile        string
	slackAppFile     string
	slackBotFile     string
	inboxMaxAttempts int
	workingStatus    *string
	logs             *syncBuffer

	cmd  *exec.Cmd
	done chan struct{}
}

type envConfig struct {
	t3Options        t3fake.Options
	channels         string
	queue            string
	token            string
	tokenExpires     time.Time
	slackTokenFiles  bool
	inboxMaxAttempts int
	workingStatus    *string
	noStart          bool
}

// EnvOption customises an Env.
type EnvOption func(*envConfig)

// WithT3Options configures the T3 fake.
func WithT3Options(opts t3fake.Options) EnvOption {
	return func(c *envConfig) { c.t3Options = opts }
}

// WithChannels sets the config's channels block, in YAML flow style. The
// default allows the help channel only.
func WithChannels(channels string) EnvOption {
	return func(c *envConfig) { c.channels = channels }
}

// WithQueue sets the config's queue block, in YAML flow style. The default
// leaves it out: one slot and five places in line.
func WithQueue(queue string) EnvOption {
	return func(c *envConfig) { c.queue = queue }
}

// WithToken overrides the T3 token given to the adapter.
func WithToken(token string) EnvOption {
	return func(c *envConfig) { c.token = token }
}

// WithTokenFile gives the adapter its T3 token in t3.token_file instead of
// T3_MCP_TOKEN, with the expiry recorded next to it as t3-auth finish does.
func WithTokenFile(expires time.Time) EnvOption {
	return func(c *envConfig) { c.tokenExpires = expires }
}

// WithSlackTokenFiles gives the adapter its Slack tokens in
// slack.app_token_file and slack.bot_token_file instead of SLACK_APP_TOKEN and
// SLACK_BOT_TOKEN.
func WithSlackTokenFiles() EnvOption {
	return func(c *envConfig) { c.slackTokenFiles = true }
}

// WithInboxMaxAttempts sets inbox.max_attempts, which is 20 by default.
func WithInboxMaxAttempts(n int) EnvOption {
	return func(c *envConfig) { c.inboxMaxAttempts = n }
}

// WithWorkingStatus sets slack.working_status, which is "is writing..." by
// default.
func WithWorkingStatus(status string) EnvOption {
	return func(c *envConfig) { c.workingStatus = &status }
}

// WithoutStart creates the env without starting the adapter.
func WithoutStart() EnvOption {
	return func(c *envConfig) { c.noStart = true }
}

func newEnv(t *testing.T, opts ...EnvOption) *Env {
	t.Helper()

	var cfg envConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	slack, err := slackfake.New(slackfake.Options{PingInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	slack.SeedChannel(helpChannel, helpName)
	slack.SeedChannel(randomChannel, "random")
	slack.SeedSharedChannel(acmeChannel, "acme-support")
	slack.SeedSharedChannel(partnerChannel, "partner")
	slack.SeedUser(slackfake.User{ID: jane, Name: "jane", RealName: "Jane Doe", DisplayName: "Jane", Email: "jane@example.com", Title: "SRE", TZ: "Europe/Athens", Fields: map[string]string{"Team": "Platform Team"}})
	slack.SeedUser(slackfake.User{ID: bob, Name: "bob", RealName: "Bob Smith", DisplayName: "Bob", Email: "bob@example.com", Title: "Developer", TZ: "Europe/London"})

	t3, err := t3fake.New(cfg.t3Options)
	if err != nil {
		slack.Close()
		t.Fatal(err)
	}

	e := &Env{t: t, Slack: slack, T3: t3, dir: t.TempDir(), logs: &syncBuffer{}, channels: cfg.channels, queue: cfg.queue,
		token: cfg.token, inboxMaxAttempts: cfg.inboxMaxAttempts, workingStatus: cfg.workingStatus}
	if e.inboxMaxAttempts == 0 {
		e.inboxMaxAttempts = 20
	}
	if e.channels == "" {
		e.channels = "{allow: [" + helpName + "]}"
	}
	if e.token == "" {
		e.token = t3.Token()
	}
	if !cfg.tokenExpires.IsZero() {
		e.writeTokenFile(cfg.tokenExpires)
	}
	if cfg.slackTokenFiles {
		e.writeSlackTokenFiles()
	}
	e.FilesDir = filepath.Join(e.dir, "files")
	e.writeConfig()

	// The responder makes the files folder unlistable, which would stop the
	// temporary directory's removal.
	t.Cleanup(func() { os.Chmod(e.FilesDir, 0o755) })

	t.Cleanup(func() {
		e.Stop()
		if strings.Contains(e.logs.String(), "WARNING: DATA RACE") {
			t.Error("the adapter reported a data race")
		}
		if t.Failed() {
			t.Logf("adapter logs:\n%s", e.logs.String())
		}
		t3.Close()
		slack.Close()
	})

	if !cfg.noStart {
		e.Start()
	}

	return e
}

func (e *Env) writeTokenFile(expires time.Time) {
	e.tokenFile = filepath.Join(e.dir, "t3-token")

	if err := os.WriteFile(e.tokenFile, []byte(e.token+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.tokenFile+".expires", []byte(expires.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *Env) writeSlackTokenFiles() {
	e.slackAppFile = filepath.Join(e.dir, "slack-app-token")
	e.slackBotFile = filepath.Join(e.dir, "slack-bot-token")

	if err := os.WriteFile(e.slackAppFile, []byte("xapp-test\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.slackBotFile, []byte("xoxb-test\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *Env) writeConfig() {
	e.cfgPath = filepath.Join(e.dir, "config.yml")

	var tokenFile string
	if e.tokenFile != "" {
		tokenFile = fmt.Sprintf("  token_file: %q\n", e.tokenFile)
	}
	var slackTokens string
	if e.slackAppFile != "" {
		slackTokens += fmt.Sprintf("  app_token_file: %q\n", e.slackAppFile)
	}
	if e.slackBotFile != "" {
		slackTokens += fmt.Sprintf("  bot_token_file: %q\n", e.slackBotFile)
	}
	var workingStatus string
	if e.workingStatus != nil {
		workingStatus = fmt.Sprintf("  working_status: %q\n", *e.workingStatus)
	}
	var queue string
	if e.queue != "" {
		queue = "queue: " + e.queue + "\n"
	}

	body := fmt.Sprintf(`channels: %s
slack:
  api_url: %q
  http_timeout: 300ms
  profile_fields: {team: Team}
%s%st3:
  mcp_url: %q
  project_id: test-project
  model: {provider: pi, model: test-model, options: {thinking: medium}}
%sstore:
  path: %q
files: {dir: %q}
poll: {fast: 20ms, quiet: 50ms, waiting: 80ms, background: 150ms, fast_for: 1s, recent: 1h}
delivery: {interval: 25ms, max_attempts: 8}
inbox: {retry: 50ms, max_attempts: %d}
%s`, e.channels, e.Slack.APIURL(), slackTokens, workingStatus, e.T3.MCPURL(), tokenFile, filepath.Join(e.dir, "state.db"), e.FilesDir,
		e.inboxMaxAttempts, queue)

	if err := os.WriteFile(e.cfgPath, []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// launch starts the adapter process without waiting for it to be ready.
func (e *Env) launch() {
	e.t.Helper()

	cmd := exec.Command(binPath, "--config", e.cfgPath)
	cmd.Dir = e.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + e.dir,
		"NO_COLOR=1",
		"LOG_LEVEL=debug",
	}
	if e.slackAppFile == "" {
		cmd.Env = append(cmd.Env, "SLACK_APP_TOKEN=xapp-test")
	}
	if e.slackBotFile == "" {
		cmd.Env = append(cmd.Env, "SLACK_BOT_TOKEN=xoxb-test")
	}
	if e.tokenFile == "" {
		cmd.Env = append(cmd.Env, "T3_MCP_TOKEN="+e.token)
	}
	cmd.Stdout = e.logs
	cmd.Stderr = e.logs

	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()

	e.cmd, e.done = cmd, done
}

// Start runs the adapter and waits until it is connected to both fakes.
func (e *Env) Start() {
	e.t.Helper()

	connects, inits := e.Slack.Connects(), e.T3.InitializeCount()
	e.launch()

	e.Eventually(func() bool {
		select {
		case <-e.done:
			e.t.Fatalf("adapter exited during startup:\n%s", e.logs.String())
		default:
		}
		return e.Slack.Connects() > connects && e.T3.InitializeCount() > inits
	}, "adapter connected to Slack and T3")
}

// Stop terminates the adapter gracefully.
func (e *Env) Stop() {
	if e.cmd == nil {
		return
	}

	e.cmd.Process.Signal(syscall.SIGTERM)

	select {
	case <-e.done:
	case <-time.After(5 * time.Second):
		e.cmd.Process.Kill()
		<-e.done
	}

	e.cmd = nil
}

// Kill stops the adapter abruptly, like a crash.
func (e *Env) Kill() {
	e.cmd.Process.Kill()
	<-e.done
	e.cmd = nil
}

// Restart kills and starts the adapter with the same database.
func (e *Env) Restart() {
	e.t.Helper()
	e.Kill()
	e.Start()
}

// Eventually waits for cond to hold.
func (e *Env) Eventually(cond func() bool, what string) {
	e.t.Helper()

	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Consistently checks cond holds for the whole duration.
func (e *Env) Consistently(d time.Duration, cond func() bool, what string) {
	e.t.Helper()

	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !cond() {
			e.t.Fatalf("condition broke: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Mention posts a message from Jane that mentions the bot.
func (e *Env) Mention(text, threadTS string) string {
	return e.Slack.Say(helpChannel, jane, botMention+" "+text, threadTS)
}

// WaitSends waits until T3 received n sends and returns them.
func (e *Env) WaitSends(n int) []t3fake.Send {
	e.t.Helper()

	e.Eventually(func() bool { return len(e.T3.Sends()) >= n }, fmt.Sprintf("%d sends to T3", n))

	return e.T3.Sends()
}

// ThreadFor returns the T3 thread launched for a Slack root message.
func (e *Env) ThreadFor(rootTS string) string {
	e.t.Helper()

	want := fmt.Sprintf("slack:%s:%s:%s", slackfake.TeamID, helpChannel, rootTS)
	var id string

	e.Eventually(func() bool {
		for _, l := range e.T3.Launches() {
			if l.ClientRequestID == want {
				id = l.ThreadID
				return true
			}
		}
		return false
	}, "T3 thread launched for "+rootTS)

	return id
}

// Posts returns the bot's posts in the help channel.
func (e *Env) Posts() []slackfake.Message {
	return e.Slack.BotPosts(helpChannel)
}

// WaitPosts waits until the bot posted n messages in the help channel.
func (e *Env) WaitPosts(n int) []slackfake.Message {
	e.t.Helper()

	e.Eventually(func() bool { return len(e.Posts()) >= n }, fmt.Sprintf("%d bot posts", n))

	return e.Posts()
}

func texts(msgs []slackfake.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Text)
	}

	return out
}

func requireContains(t *testing.T, s string, parts ...string) {
	t.Helper()

	for _, part := range parts {
		if !strings.Contains(s, part) {
			t.Fatalf("missing %q in:\n%s", part, s)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
