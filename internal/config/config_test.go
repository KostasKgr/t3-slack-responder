package config

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"

	"app/internal/core"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestLoadAppliesDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
channels: {allow: [platform-support]}
t3:
  project_id: proj-1
`))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.T3.RuntimeMode != "approval-required" {
		t.Errorf("runtime mode = %q", cfg.T3.RuntimeMode)
	}
	if cfg.Poll.Fast.D() != time.Second || cfg.Poll.Recent.D() != 168*time.Hour {
		t.Errorf("poll defaults = %+v", cfg.Poll)
	}
	if cfg.T3.ReplyTool != "reply_in_slack_thread" {
		t.Errorf("reply tool = %q", cfg.T3.ReplyTool)
	}
	if cfg.Channels.All || len(cfg.Channels.Deny) != 0 {
		t.Errorf("channels = %+v, want only the allowed one", cfg.Channels)
	}
	if cfg.Slack.WorkingStatus != "is writing..." {
		t.Errorf("working status = %q", cfg.Slack.WorkingStatus)
	}
	if cfg.Queue.Slots != 1 || cfg.Queue.Size != 5 {
		t.Errorf("queue = %+v, want 1 slot and 5 places", cfg.Queue)
	}
	if cfg.Slack.ProfileFields != nil {
		t.Errorf("profile fields = %v, want none", cfg.Slack.ProfileFields)
	}
	if cfg.Files.Dir != "" || cfg.Files.TextBytes != 8000 || cfg.Files.Keep.D() != 30*24*time.Hour {
		t.Errorf("files = %+v, want no folder, 8000 preview bytes and 30 days", cfg.Files)
	}
}

func TestLoadProfileFields(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
channels: {all: true}
slack:
  profile_fields:
    team: Team
    start_date: Start date
t3:
  project_id: proj-1
`))
	if err != nil {
		t.Fatal(err)
	}

	if want := map[string]string{"team": "Team", "start_date": "Start date"}; !maps.Equal(cfg.Slack.ProfileFields, want) {
		t.Errorf("profile fields = %v, want %v", cfg.Slack.ProfileFields, want)
	}
}

func TestLoadRejectsInvalid(t *testing.T) {
	const all = "channels: {all: true}\n"
	for name, body := range map[string]string{
		"missing project":  all + "t3: {}\n",
		"hash channel":     "channels: {allow: ['#general']}\nt3: {project_id: p}\n",
		"empty channel":    "channels: {all: true, deny: ['']}\nt3: {project_id: p}\n",
		"unknown channels": "channels: {all: true, external: true}\nt3: {project_id: p}\n",
		"bad duration":     all + "t3: {project_id: p}\npoll: {fast: soon}\n",
		"unknown key":      all + "t3: {project_id: p}\nunknown: 1\n",
		"bad runtime mode": all + "t3: {project_id: p, runtime_mode: yolo}\n",
		"bad model option": all + "t3: {project_id: p, model: {model: m, options: {thinking: [high]}}}\n",
		"field attribute":  all + "slack: {profile_fields: {Team: Team}}\nt3: {project_id: p}\n",
		"taken attribute":  all + "slack: {profile_fields: {email: Email}}\nt3: {project_id: p}\n",
		"empty label":      all + "slack: {profile_fields: {team: ''}}\nt3: {project_id: p}\n",
		"negative text":    all + "t3: {project_id: p}\nfiles: {text_bytes: -1}\n",
		"relative dir":     all + "t3: {project_id: p}\nfiles: {dir: files}\n",
		"dir with space":   all + "t3: {project_id: p}\nfiles: {dir: '/srv/slack files'}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestLoadRejectsAnsweringNowhere(t *testing.T) {
	for name, channels := range map[string]string{
		"missing":     "",
		"empty":       "channels: {}\n",
		"all false":   "channels: {all: false}\n",
		"empty allow": "channels: {allow: []}\n",
		"deny only":   "channels: {deny: [general]}\n",
		"all denied":  "channels: {allow: [General], deny: [general]}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, channels+"t3: {project_id: p}\n"))
			if err == nil || !strings.Contains(err.Error(), "no channel is answered") {
				t.Fatalf("err = %v, want no channel is answered", err)
			}
		})
	}
}

func TestChannelPolicy(t *testing.T) {
	load := func(channels string) *Config {
		t.Helper()
		cfg, err := Load(writeConfig(t, "channels: "+channels+"\nt3: {project_id: p}\n"))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	listed := load("{allow: [Platform-Support, acme-support, general], deny: [general]}")
	all := load("{all: true, allow: [acme-support], deny: [random]}")

	for _, tc := range []struct {
		name    string
		cfg     *Config
		channel core.Channel
		want    bool
	}{
		{"allowed", listed, core.Channel{Name: "Platform-support"}, true},
		{"allowed shared", listed, core.Channel{Name: "acme-support", External: true}, true},
		{"not allowed", listed, core.Channel{Name: "random"}, false},
		{"denied wins", listed, core.Channel{Name: "general"}, false},
		{"all", all, core.Channel{Name: "platform-team"}, true},
		{"all skips shared", all, core.Channel{Name: "partner", External: true}, false},
		{"all skips DMs", all, core.Channel{Name: "mpdm-jane--bob-1", DM: true}, false},
		{"all and allowed shared", all, core.Channel{Name: "acme-support", External: true}, true},
		{"all denied", all, core.Channel{Name: "random"}, false},
		{"no name", all, core.Channel{}, false},
		{"no config", nil, core.Channel{Name: "platform-support"}, false},
	} {
		if got := tc.cfg.IsChannelAllowed(tc.channel); got != tc.want {
			t.Errorf("%s: IsChannelAllowed(%+v) = %v, want %v", tc.name, tc.channel, got, tc.want)
		}
	}
}

func TestSlackTokens(t *testing.T) {
	dir := t.TempDir()
	appFile := filepath.Join(dir, "app-token")
	botFile := filepath.Join(dir, "bot-token")
	if err := os.WriteFile(appFile, []byte("xapp-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(botFile, []byte("xoxb-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{Slack: Slack{AppTokenFile: appFile, BotTokenFile: botFile}}

	t.Setenv("SLACK_APP_TOKEN", "")
	t.Setenv("SLACK_BOT_TOKEN", "")
	if tok, err := cfg.SlackAppToken(); err != nil || tok != "xapp-from-file" {
		t.Fatalf("file app token = %q, %v", tok, err)
	}
	if tok, err := cfg.SlackBotToken(); err != nil || tok != "xoxb-from-file" {
		t.Fatalf("file bot token = %q, %v", tok, err)
	}

	t.Setenv("SLACK_APP_TOKEN", "xapp-from-env")
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-from-env")
	if tok, err := cfg.SlackAppToken(); err != nil || tok != "xapp-from-env" {
		t.Fatalf("env app token = %q, %v", tok, err)
	}
	if tok, err := cfg.SlackBotToken(); err != nil || tok != "xoxb-from-env" {
		t.Fatalf("env bot token = %q, %v", tok, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "app"), []byte("xapp-home"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "bot"), []byte("xoxb-home"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SLACK_APP_TOKEN", "")
	t.Setenv("SLACK_BOT_TOKEN", "")
	cfg.Slack.AppTokenFile = "~/app"
	cfg.Slack.BotTokenFile = "~/bot"
	if tok, err := cfg.SlackAppToken(); err != nil || tok != "xapp-home" {
		t.Fatalf("home app token = %q, %v", tok, err)
	}
	if tok, err := cfg.SlackBotToken(); err != nil || tok != "xoxb-home" {
		t.Fatalf("home bot token = %q, %v", tok, err)
	}

	// Wrong prefix is rejected whether from env or file.
	t.Setenv("SLACK_APP_TOKEN", "xoxb-wrong")
	if _, err := cfg.SlackAppToken(); err == nil || !strings.Contains(err.Error(), "xapp-") {
		t.Fatalf("bad app prefix error = %v", err)
	}
	t.Setenv("SLACK_BOT_TOKEN", "xapp-wrong")
	if _, err := cfg.SlackBotToken(); err == nil || !strings.Contains(err.Error(), "xoxb-") {
		t.Fatalf("bad bot prefix error = %v", err)
	}

	// Missing both env and file names both ways to set it.
	t.Setenv("SLACK_APP_TOKEN", "")
	t.Setenv("SLACK_BOT_TOKEN", "")
	cfg.Slack.AppTokenFile = ""
	cfg.Slack.BotTokenFile = ""
	if _, err := cfg.SlackAppToken(); err == nil || !strings.Contains(err.Error(), "SLACK_APP_TOKEN") || !strings.Contains(err.Error(), "slack.app_token_file") {
		t.Fatalf("missing app token error = %v", err)
	}
	if _, err := cfg.SlackBotToken(); err == nil || !strings.Contains(err.Error(), "SLACK_BOT_TOKEN") || !strings.Contains(err.Error(), "slack.bot_token_file") {
		t.Fatalf("missing bot token error = %v", err)
	}
}

func TestT3Token(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{T3: T3{TokenFile: tokenFile}}

	t.Setenv("T3_MCP_TOKEN", "")
	if token, err := cfg.T3Token(); err != nil || token != "secret" {
		t.Fatalf("file token = %q, %v", token, err)
	}

	t.Setenv("T3_MCP_TOKEN", "from-env")
	if token, _ := cfg.T3Token(); token != "from-env" {
		t.Fatalf("env token = %q", token)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "token"), []byte("from-home"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("T3_MCP_TOKEN", "")
	cfg.T3.TokenFile = "~/token"
	if token, err := cfg.T3Token(); err != nil || token != "from-home" {
		t.Fatalf("home token = %q, %v", token, err)
	}

	cfg.T3.TokenFile = ""
	if _, err := cfg.T3Token(); err == nil || !strings.Contains(err.Error(), "T3_MCP_TOKEN") {
		t.Fatalf("missing token error = %v", err)
	}
}

func TestT3TokenExpiry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("T3_MCP_TOKEN", "")
	cfg := &Config{T3: T3{TokenFile: "~/token"}}

	if _, err := cfg.T3TokenExpiry(); err == nil {
		t.Fatal("expected an error without a recorded expiry")
	}

	expiryFile := TokenExpiryFile(filepath.Join(home, "token"))
	if err := os.WriteFile(expiryFile, []byte("2026-12-19T16:25:14Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 19, 16, 25, 14, 0, time.UTC)
	if expires, err := cfg.T3TokenExpiry(); err != nil || !expires.Equal(want) {
		t.Fatalf("expiry = %v, %v", expires, err)
	}

	// The recorded expiry belongs to the file's token, not the variable's.
	t.Setenv("T3_MCP_TOKEN", "from-env")
	if expires, err := cfg.T3TokenExpiry(); err != nil || !expires.IsZero() {
		t.Fatalf("env token expiry = %v, %v", expires, err)
	}
	t.Setenv("T3_MCP_TOKEN", "")

	if err := os.WriteFile(expiryFile, []byte("19 Dec 2026"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.T3TokenExpiry(); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("malformed expiry error = %v", err)
	}
}

func TestExampleConfigs(t *testing.T) {
	for _, name := range []string{"config.example.yml", "config.dev.yml", "config.t3-dev.example.yml"} {
		if _, err := Load(filepath.Join("..", "..", name)); err != nil {
			t.Errorf("load %s: %v", name, err)
		}
	}

	// config.example.yml documents every setting, set or commented out.
	example, err := os.ReadFile(filepath.Join("..", "..", "config.example.yml"))
	if err != nil {
		t.Fatal(err)
	}

	var walk func(v cue.Value, path string)
	walk = func(v cue.Value, path string) {
		iter, err := v.Fields(cue.Optional(true))
		if err != nil {
			return
		}
		for iter.Next() {
			name := iter.Selector().Unquoted()
			if !regexp.MustCompile(`(?m)^[#\s]*` + regexp.QuoteMeta(name) + `:`).Match(example) {
				t.Errorf("config.example.yml does not mention %s%s", path, name)
			}
			walk(iter.Value(), path+name+".")
		}
	}
	walk(cuecontext.New().CompileBytes(schemaSource), "")
}
