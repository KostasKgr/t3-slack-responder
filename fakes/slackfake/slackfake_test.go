package slackfake

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func newServer(t *testing.T) *Server {
	t.Helper()

	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	s.SeedChannel("C1", "platform-support")
	s.SeedUser(User{ID: "U1", Name: "jane", DisplayName: "Jane"})

	return s
}

func TestUIIsServed(t *testing.T) {
	s := newServer(t)

	resp, err := http.Get(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "<title>Slack mock</title>") {
		t.Fatalf("GET / = %d", resp.StatusCode)
	}

	resp, err = http.Get(s.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /nope = %d", resp.StatusCode)
	}
}

func TestStateReflectsPostsAndReactions(t *testing.T) {
	s := newServer(t)

	resp, err := http.Post(s.URL+"/_fake/say", "application/json",
		strings.NewReader(`{"channel":"C1","user":"U1","text":"@bot help"}`))
	if err != nil {
		t.Fatal(err)
	}
	var said struct{ TS string }
	json.NewDecoder(resp.Body).Decode(&said)
	resp.Body.Close()

	resp, err = http.PostForm(s.APIURL()+"reactions.add", url.Values{"channel": {"C1"}, "timestamp": {said.TS}, "name": {"eyes"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp, err = http.Get(s.URL + "/_fake/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var state struct {
		Connected bool
		Channels  []stateChannel
		Users     []stateUser
		Messages  []stateMessage
	}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}

	if len(state.Channels) != 1 || state.Channels[0].Name != "platform-support" || state.Connected {
		t.Fatalf("state = %+v", state)
	}
	if len(state.Users) != 2 { // Jane and the bot
		t.Fatalf("users = %+v", state.Users)
	}
	if len(state.Messages) != 1 {
		t.Fatalf("messages = %+v", state.Messages)
	}
	m := state.Messages[0]
	if m.Text != "<@"+BotUserID+"> help" || m.TS != said.TS || len(m.Reactions) != 1 || m.Reactions[0] != "eyes" || m.At.IsZero() {
		t.Fatalf("message = %+v", m)
	}
}

func TestSayRejectsUnknownUsersAndChannels(t *testing.T) {
	s := newServer(t)

	for _, body := range []string{
		`{"channel":"C404","user":"U1","text":"hi"}`,
		`{"channel":"C1","user":"U404","text":"hi"}`,
		`{"channel":"C1","user":"U1","text":"  "}`,
	} {
		resp, err := http.Post(s.URL+"/_fake/say", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("say %s = %d", body, resp.StatusCode)
		}
	}
}

func TestSocketURLFollowsRequestHost(t *testing.T) {
	s := newServer(t)

	req, _ := http.NewRequest(http.MethodPost, s.APIURL()+"apps.connections.open", nil)
	req.Host = "dev-host.example.com:3790"

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var out struct{ URL string }
	json.NewDecoder(resp.Body).Decode(&out)
	if out.URL != "ws://dev-host.example.com:3790/link" {
		t.Fatalf("url = %q", out.URL)
	}
}

func TestTimestampsNeverRepeatAcrossRestarts(t *testing.T) {
	first := newServer(t)
	a := first.Say("C1", "U1", "one", "")
	b := first.Say("C1", "U1", "two", "")
	first.Close()

	second := newServer(t)
	c := second.Say("C1", "U1", "three", "")

	if !(a < b && b < c) {
		t.Fatalf("timestamps not increasing across a restart: %s, %s, %s", a, b, c)
	}
}
