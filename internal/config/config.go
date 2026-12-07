// Package config loads the YAML configuration and validates it against the
// embedded CUE schema in config.cue.
package config

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	cueyaml "cuelang.org/go/encoding/yaml"

	"app/internal/core"
)

//go:embed config.cue
var schemaSource []byte

// Config holds application configuration loaded from config.yml.
type Config struct {
	Channels Channels `json:"channels"`
	Slack    Slack    `json:"slack"`
	T3       T3       `json:"t3"`
	Store    Store    `json:"store"`
	Queue    Queue    `json:"queue"`
	Poll     Poll     `json:"poll"`
	Files    Files    `json:"files"`
	Delivery Delivery `json:"delivery"`
	Inbox    Inbox    `json:"inbox"`

	// Normalised channel names; a denied name is never in allow.
	allow, deny map[string]struct{}
}

// Channels is where the bot answers.
type Channels struct {
	All   bool     `json:"all"`
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
}

type Slack struct {
	APIURL       string   `json:"api_url"`
	HTTPTimeout  Duration `json:"http_timeout"`
	Debug        bool     `json:"debug"`
	AppTokenFile string   `json:"app_token_file"`
	BotTokenFile string   `json:"bot_token_file"`
	// WorkingStatus is the status set under a thread while the agent works on
	// it; empty sets none.
	WorkingStatus string `json:"working_status"`
	// ProfileFields maps envelope attributes to custom profile field labels.
	ProfileFields map[string]string `json:"profile_fields"`
}

type T3 struct {
	MCPURL        string `json:"mcp_url"`
	ProjectID     string `json:"project_id"`
	EnvironmentID string `json:"environment_id"`
	Model         *Model `json:"model"`
	RuntimeMode   string `json:"runtime_mode"`
	TokenFile     string `json:"token_file"`
	ReplyTool     string `json:"reply_tool"`
	ReplyOutput   string `json:"reply_output"`
}

type Model struct {
	Model      string         `json:"model"`
	Provider   string         `json:"provider"`
	InstanceID string         `json:"instance_id"`
	Options    map[string]any `json:"options"`
}

type Store struct {
	Path string `json:"path"`
}

// Queue limits the turns that run at once, and the conversations that wait
// for one.
type Queue struct {
	Slots int `json:"slots"`
	Size  int `json:"size"`
}

type Poll struct {
	Fast       Duration `json:"fast"`
	Quiet      Duration `json:"quiet"`
	Waiting    Duration `json:"waiting"`
	Background Duration `json:"background"`
	FastFor    Duration `json:"fast_for"`
	Recent     Duration `json:"recent"`
}

type Files struct {
	Dir       string   `json:"dir"`
	TextBytes int      `json:"text_bytes"`
	Keep      Duration `json:"keep"`
}

type Delivery struct {
	Interval    Duration `json:"interval"`
	MaxAttempts int      `json:"max_attempts"`
}

type Inbox struct {
	Retry       Duration `json:"retry"`
	MaxAttempts int      `json:"max_attempts"`
}

// Duration decodes Go duration strings such as "4s".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}

	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}

	*d = Duration(parsed)

	return nil
}

func (d Duration) D() time.Duration {
	return time.Duration(d)
}

// https://cuelang.org/docs/concept/how-cue-works-with-go/
// Load reads configuration from the YAML file, validates it against the
// embedded config.cue schema, applies its defaults and returns the result.
func Load(path string) (*Config, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat config file: %w", err)
	}

	ctx := cuecontext.New()

	schemaValue := ctx.CompileBytes(schemaSource, cue.Filename("config.cue"))
	if err := schemaValue.Err(); err != nil {
		return nil, fmt.Errorf("build config.cue: %w", err)
	}

	// Parse YAML configuration into the same runtime.
	file, err := cueyaml.Extract(path, nil)
	if err != nil {
		return nil, fmt.Errorf("parse config YAML: %w", err)
	}

	yamlValue := ctx.BuildFile(file, cue.Filename(path))
	if err := yamlValue.Validate(cue.Concrete(false)); err != nil {
		return nil, fmt.Errorf("compile config YAML: %w", err)
	}

	value := schemaValue.Unify(yamlValue)
	if err := value.Validate(cue.Concrete(true)); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	// Decode through JSON so custom types like Duration apply.
	raw, err := value.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}

	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	cfg.allow, cfg.deny = channelSet(cfg.Channels.Allow), channelSet(cfg.Channels.Deny)
	for name := range cfg.deny {
		delete(cfg.allow, name)
	}
	if !cfg.Channels.All && len(cfg.allow) == 0 {
		return nil, fmt.Errorf("validate config: channels: no channel is answered; set channels.all: true or name channels in channels.allow")
	}

	return &cfg, nil
}

// IsChannelAllowed reports whether the bot answers in the channel. A channel
// in channels.deny never is, and one in channels.allow is whatever its kind.
// With channels.all every other channel is too, except direct messages and
// channels shared with other organisations.
func (c *Config) IsChannelAllowed(ch core.Channel) bool {
	if c == nil {
		return false
	}

	name := normalizeChannelName(ch.Name)
	if name == "" {
		return false
	}
	if _, ok := c.deny[name]; ok {
		return false
	}
	if _, ok := c.allow[name]; ok {
		return true
	}

	return c.Channels.All && !ch.DM && !ch.External
}

// SlackAppToken returns the Slack app-level token (xapp-…) from
// SLACK_APP_TOKEN or slack.app_token_file.
func (c *Config) SlackAppToken() (string, error) {
	token, err := readToken("SLACK_APP_TOKEN", "slack.app_token_file", c.Slack.AppTokenFile)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(token, "xapp-") {
		return "", fmt.Errorf("slack app token must have the prefix \"xapp-\"")
	}

	return token, nil
}

// SlackBotToken returns the Slack bot token (xoxb-…) from SLACK_BOT_TOKEN or
// slack.bot_token_file.
func (c *Config) SlackBotToken() (string, error) {
	token, err := readToken("SLACK_BOT_TOKEN", "slack.bot_token_file", c.Slack.BotTokenFile)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(token, "xoxb-") {
		return "", fmt.Errorf("slack bot token must have the prefix \"xoxb-\"")
	}

	return token, nil
}

// T3Token returns the T3 MCP bearer token from T3_MCP_TOKEN or the configured
// token file.
func (c *Config) T3Token() (string, error) {
	return readToken("T3_MCP_TOKEN", "t3.token_file", c.T3.TokenFile)
}

func readToken(envVar, setting, file string) (string, error) {
	if token := strings.TrimSpace(os.Getenv(envVar)); token != "" {
		return token, nil
	}

	if file == "" {
		return "", fmt.Errorf("set %s or %s", envVar, setting)
	}

	path, err := expandHome(file)
	if err != nil {
		return "", fmt.Errorf("expand %s: %w", setting, err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", setting, err)
	}

	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("%s %s is empty", setting, file)
	}

	return token, nil
}

// TokenExpiryFile is the file next to a saved T3 token in which t3-auth
// finish records when the token expires, as an RFC 3339 time.
func TokenExpiryFile(tokenFile string) string {
	return tokenFile + ".expires"
}

// T3TokenExpiry returns when the token that T3Token returns expires. It is
// zero when T3_MCP_TOKEN is set, and an error when the token file has no
// readable expiry next to it.
func (c *Config) T3TokenExpiry() (time.Time, error) {
	if strings.TrimSpace(os.Getenv("T3_MCP_TOKEN")) != "" || c.T3.TokenFile == "" {
		return time.Time{}, nil
	}

	path, err := expandHome(c.T3.TokenFile)
	if err != nil {
		return time.Time{}, fmt.Errorf("expand t3.token_file: %w", err)
	}

	raw, err := os.ReadFile(TokenExpiryFile(path))
	if err != nil {
		return time.Time{}, fmt.Errorf("read t3 token expiry: %w", err)
	}

	expires, err := time.Parse(time.RFC3339, strings.TrimSpace(string(raw)))
	if err != nil {
		return time.Time{}, fmt.Errorf("parse t3 token expiry: %w", err)
	}

	return expires, nil
}

// expandHome expands a leading "~/" to the user's home directory.
func expandHome(path string) (string, error) {
	rest, ok := strings.CutPrefix(path, "~/")
	if !ok {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, rest), nil
}

func channelSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name = normalizeChannelName(name); name != "" {
			set[name] = struct{}{}
		}
	}

	return set
}

func normalizeChannelName(raw string) string {
	return strings.TrimSpace(strings.ToLower(strings.Trim(raw, "\"' ")))
}
