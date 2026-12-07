// Package slackfake is an in-memory Slack for tests and local development. It
// serves the Web API methods the adapter uses under /api/ and a Socket Mode
// WebSocket that slack-go's socketmode client can connect to.
//
// The fake deliberately does not import slack-go or the adapter's packages,
// so it checks the adapter from the outside at the wire level.
package slackfake

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Identity of the fake workspace and bot.
const (
	TeamID    = "T0TEAM"
	AppID     = "A0APP"
	BotUserID = "U0BOT"
	BotID     = "B0BOT"
	BotName   = "support-bot"
)

// ProfileFields are the workspace's custom profile fields, as team.profile.get
// lists them. Slack also lists the standard Title field among them.
var ProfileFields = []ProfileField{
	{ID: "Xf0TEAM", Label: "Team"},
	{ID: "Xf0LOCATION", Label: "Location"},
	{ID: "Xf0TITLE", Label: "Title"},
}

// ProfileField is a custom profile field of the workspace.
type ProfileField struct {
	ID    string
	Label string
}

// Options configures a fake Slack.
type Options struct {
	// Addr to listen on; defaults to 127.0.0.1:0.
	Addr string
	// PingInterval between WebSocket pings; defaults to 5s.
	PingInterval time.Duration
}

// User is a seeded workspace member.
type User struct {
	ID          string
	Name        string
	RealName    string
	DisplayName string
	Email       string
	Title       string
	TZ          string
	// Fields are custom profile field values by label, which users.info
	// leaves out.
	Fields map[string]string
}

// Message is a stored Slack message.
type Message struct {
	Channel  string
	User     string
	BotID    string
	Text     string
	TS       string
	ThreadTS string
	Files    []File
	// Blocks is the raw blocks JSON posted with the message.
	Blocks json.RawMessage
	// Metadata is the raw message metadata JSON posted with the message.
	Metadata json.RawMessage
	// At is when the fake received the message; Slack timestamps here are synthetic.
	At time.Time
}

// File is a file shared with a user message. Its content is served at its
// private URL to a request with a bot token, as Slack does.
type File struct {
	// ID is assigned when the file is shared.
	ID       string
	Name     string
	Mimetype string
	// Size defaults to the length of Content.
	Size    int
	Content []byte
}

// StatusTimeout is how long a thread status shows when the bot posts nothing,
// as Slack documents for assistant.threads.setStatus.
const StatusTimeout = 2 * time.Minute

// threadRef names a thread by its channel and root ts.
type threadRef struct{ channel, ts string }

// threadStatus is a status shown under a thread.
type threadStatus struct {
	text string
	at   time.Time
}

// Reaction is a recorded reactions.add call.
type Reaction struct {
	Channel string
	TS      string
	Name    string
}

// Ephemeral is a message posted with chat.postEphemeral, which only User
// sees. ThreadTS is empty for one posted in the channel.
type Ephemeral struct {
	Channel  string
	User     string
	ThreadTS string
	Text     string
	TS       string
}

// Fault scripts the next response of a Web API method.
type Fault struct {
	// Status is the HTTP status to answer with (for example 429 or 500).
	Status int
	// RetryAfter seconds, sent with a 429.
	RetryAfter int
	// Error answers {"ok": false, "error": Error} with HTTP 200.
	Error string
	// Delay holds the response. With Commit, the method takes effect first,
	// which looks like a timeout to a client with a shorter deadline.
	Delay  time.Duration
	Commit bool
}

// Call is a recorded Web API request.
type Call struct {
	Method string
	Params url.Values
}

// Server is a running fake Slack.
type Server struct {
	URL  string
	opts Options

	httpServer *http.Server
	upgrader   websocket.Upgrader

	mu          sync.Mutex
	users       map[string]User
	channels    map[string]string
	shared      map[string]bool
	messages    []*Message
	reactions   []Reaction
	ephemerals  []Ephemeral
	statuses    map[threadRef]threadStatus
	calls       []Call
	faults      map[string][]Fault
	conns       map[*conn]bool
	connects    int
	acks        map[string]bool
	undelivered [][]byte
	lastTS      int64
	envCounter  int
}

type conn struct {
	ws *websocket.Conn
	mu sync.Mutex
}

func (c *conn) write(messageType int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))

	return c.ws.WriteMessage(messageType, data)
}

// New starts a fake Slack.
func New(opts Options) (*Server, error) {
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:0"
	}
	if opts.PingInterval == 0 {
		opts.PingInterval = 5 * time.Second
	}

	ln, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		return nil, err
	}

	// Listening on every interface, the fake is still reachable on loopback,
	// which is what the file URLs it hands out use.
	addr := ln.Addr().(*net.TCPAddr)
	host := addr.IP.String()
	if addr.IP.IsUnspecified() {
		host = "127.0.0.1"
	}

	s := &Server{
		URL:      "http://" + net.JoinHostPort(host, strconv.Itoa(addr.Port)),
		opts:     opts,
		users:    map[string]User{},
		channels: map[string]string{},
		shared:   map[string]bool{},
		statuses: map[threadRef]threadStatus{},
		faults:   map[string][]Fault{},
		conns:    map[*conn]bool{},
		acks:     map[string]bool{},
		// slack-go sends an Origin that is not the fake's host.
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	}
	s.users[BotUserID] = User{ID: BotUserID, Name: BotName, RealName: "Support Bot", DisplayName: BotName}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/", s.serveAPI)
	mux.HandleFunc("/link", s.serveSocket)
	mux.HandleFunc("/_fake/say", s.serveSay)
	mux.HandleFunc("/_fake/messages", s.serveMessages)
	mux.HandleFunc("/_fake/state", s.serveState)
	mux.HandleFunc("/_fake/files/", s.serveFilePreview)
	mux.HandleFunc("/files-pri/", s.serveFile)
	mux.HandleFunc("/", s.serveUI)
	s.httpServer = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	go s.httpServer.Serve(ln)

	return s, nil
}

// APIURL is the Web API base URL, as slack.OptionAPIURL expects it.
func (s *Server) APIURL() string { return s.URL + "/api/" }

// Close stops the server and drops every socket.
func (s *Server) Close() error {
	s.DropConnections()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	return s.httpServer.Shutdown(ctx)
}

// SeedUser adds a workspace member.
func (s *Server) SeedUser(u User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[u.ID] = u
}

// SeedChannel adds a channel.
func (s *Server) SeedChannel(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels[id] = name
}

// SeedSharedChannel adds a channel shared with another organisation (Slack
// Connect).
func (s *Server) SeedSharedChannel(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels[id] = name
	s.shared[id] = true
}

// FailNext queues faults for the next calls of a Web API method.
func (s *Server) FailNext(method string, faults ...Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[method] = append(s.faults[method], faults...)
}

// ---- Web API ----

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	params := r.Form

	fault := s.record(method, params)

	if fault != nil && !fault.Commit {
		if !s.applyFault(w, r, fault) {
			return
		}
	}

	resp := s.handle(method, params, r.Host)

	if fault != nil && fault.Commit {
		if !s.applyFault(w, r, fault) {
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// record logs a call and returns the next scripted fault for it.
func (s *Server) record(method string, params url.Values) *Fault {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls = append(s.calls, Call{Method: method, Params: params})
	if queue := s.faults[method]; len(queue) > 0 {
		var fault Fault
		fault, s.faults[method] = queue[0], queue[1:]
		return &fault
	}

	return nil
}

// applyFault writes the fault and reports whether the normal response should
// still follow.
func (s *Server) applyFault(w http.ResponseWriter, r *http.Request, f *Fault) bool {
	if f.Delay > 0 {
		select {
		case <-time.After(f.Delay):
		case <-r.Context().Done():
			return false
		}
	}

	switch {
	case f.Status != 0:
		if f.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(f.RetryAfter))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.Status)
		io.WriteString(w, `{"ok":false,"error":"ratelimited"}`)
		return false
	case f.Error != "":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": f.Error})
		return false
	}

	return true
}

func errResp(code string) map[string]any {
	return map[string]any{"ok": false, "error": code}
}

func (s *Server) handle(method string, p url.Values, host string) map[string]any {
	switch method {
	case "auth.test":
		return map[string]any{"ok": true, "url": s.URL + "/", "team": "Fake", "user": BotName,
			"team_id": TeamID, "user_id": BotUserID, "bot_id": BotID}
	case "apps.connections.open":
		// Point the client at the host it reached us on, which also works when
		// the fake listens on every interface.
		if host == "" {
			host = strings.TrimPrefix(s.URL, "http://")
		}
		return map[string]any{"ok": true, "url": "ws://" + host + "/link"}
	case "chat.postMessage":
		return s.postMessage(p)
	case "chat.postEphemeral":
		return s.postEphemeral(p)
	case "reactions.add":
		return s.addReaction(p)
	case "assistant.threads.setStatus":
		return s.setStatus(p)
	case "users.info":
		return s.userInfo(p.Get("user"))
	case "users.profile.get":
		return s.userProfile(p.Get("user"))
	case "team.profile.get":
		return teamProfile()
	case "conversations.info":
		return s.conversationInfo(p.Get("channel"))
	case "conversations.replies":
		return s.replies(p)
	default:
		return errResp("unknown_method")
	}
}

func (s *Server) postMessage(p url.Values) map[string]any {
	channel, text := p.Get("channel"), p.Get("text")
	if text == "" {
		return errResp("no_text")
	}

	s.mu.Lock()
	if _, ok := s.channels[channel]; !ok {
		s.mu.Unlock()
		return errResp("channel_not_found")
	}
	msg := &Message{Channel: channel, User: BotUserID, BotID: BotID, Text: text, TS: s.nextTSLocked(), ThreadTS: p.Get("thread_ts"), At: time.Now()}
	if blocks := p.Get("blocks"); blocks != "" {
		msg.Blocks = json.RawMessage(blocks)
	}
	if meta := p.Get("metadata"); meta != "" {
		msg.Metadata = json.RawMessage(meta)
	}
	s.messages = append(s.messages, msg)
	// The bot's reply removes the thread's status.
	delete(s.statuses, threadRef{channel, msg.ThreadTS})
	s.mu.Unlock()

	// Slack echoes the bot's own posts as message events.
	s.emit(s.messageEvent("message", msg))

	return map[string]any{"ok": true, "channel": channel, "ts": msg.TS, "message": s.wireMessage(msg, true)}
}

// postEphemeral records a message only the user sees. Slack doesn't store
// one, so it is no message in the channel's history.
func (s *Server) postEphemeral(p url.Values) map[string]any {
	e := Ephemeral{Channel: p.Get("channel"), User: p.Get("user"), ThreadTS: p.Get("thread_ts"), Text: p.Get("text")}
	if e.Text == "" {
		return errResp("no_text")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.channels[e.Channel]; !ok {
		return errResp("channel_not_found")
	}
	if _, ok := s.users[e.User]; !ok {
		return errResp("user_not_in_channel")
	}
	e.TS = s.nextTSLocked()
	s.ephemerals = append(s.ephemerals, e)

	return map[string]any{"ok": true, "message_ts": e.TS}
}

func (s *Server) addReaction(p url.Values) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	r := Reaction{Channel: p.Get("channel"), TS: p.Get("timestamp"), Name: p.Get("name")}
	for _, existing := range s.reactions {
		if existing == r {
			return errResp("already_reacted")
		}
	}
	s.reactions = append(s.reactions, r)

	return map[string]any{"ok": true}
}

// setStatus shows a status under a thread, or clears it when empty.
func (s *Server) setStatus(p url.Values) map[string]any {
	channel, ts, text := p.Get("channel_id"), p.Get("thread_ts"), p.Get("status")

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.channels[channel]; !ok {
		return errResp("channel_not_found")
	}

	ref := threadRef{channel, ts}
	if text == "" {
		delete(s.statuses, ref)
	} else {
		s.statuses[ref] = threadStatus{text: text, at: time.Now()}
	}

	return map[string]any{"ok": true}
}

// statusLocked returns the status shown under a thread, if it has not timed
// out.
func (s *Server) statusLocked(ref threadRef) string {
	st, ok := s.statuses[ref]
	if !ok || time.Since(st.at) >= StatusTimeout {
		return ""
	}

	return st.text
}

func (s *Server) userInfo(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	u, ok := s.users[id]
	if !ok {
		return errResp("user_not_found")
	}

	return map[string]any{"ok": true, "user": map[string]any{
		"id": u.ID, "team_id": TeamID, "name": u.Name, "real_name": u.RealName, "tz": u.TZ,
		"profile": map[string]any{
			"display_name": u.DisplayName, "real_name": u.RealName, "email": u.Email, "title": u.Title,
		},
	}}
}

// userProfile carries the custom fields that users.info leaves out, keyed by
// field ID; Slack lists only the fields that have a value.
func (s *Server) userProfile(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	u, ok := s.users[id]
	if !ok {
		return errResp("user_not_found")
	}

	fields := map[string]any{}
	for _, f := range ProfileFields {
		value := u.Fields[f.Label]
		if f.Label == "Title" {
			value = u.Title
		}
		if value != "" {
			fields[f.ID] = map[string]any{"value": value, "alt": ""}
		}
	}

	return map[string]any{"ok": true, "profile": map[string]any{
		"display_name": u.DisplayName, "real_name": u.RealName, "email": u.Email, "title": u.Title,
		"fields": fields,
	}}
}

// teamProfile lists the workspace's custom profile fields.
func teamProfile() map[string]any {
	fields := make([]any, 0, len(ProfileFields))
	for i, f := range ProfileFields {
		fields = append(fields, map[string]any{
			"id": f.ID, "ordering": i, "field_name": "", "label": f.Label, "hint": "", "type": "text",
			"possible_values": nil, "options": map[string]bool{"is_scim": false, "is_protected": false}, "is_hidden": false,
		})
	}

	return map[string]any{"ok": true, "profile": map[string]any{"fields": fields}}
}

func (s *Server) conversationInfo(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	name, ok := s.channels[id]
	if !ok {
		return errResp("channel_not_found")
	}

	// The kind flags of a public channel, all present, as the real
	// conversations.info returned them. A Slack Connect channel's
	// is_shared and is_ext_shared follow Slack's docs.
	shared := s.shared[id]

	return map[string]any{"ok": true, "channel": map[string]any{
		"id": id, "name": name,
		"is_channel": true, "is_group": false, "is_im": false, "is_mpim": false, "is_private": false,
		"is_shared": shared, "is_ext_shared": shared, "is_org_shared": false, "is_pending_ext_shared": false,
	}}
}

func (s *Server) replies(p url.Values) map[string]any {
	channel, root := p.Get("channel"), p.Get("ts")
	withMeta := p.Get("include_all_metadata") == "true" || p.Get("include_all_metadata") == "1"

	s.mu.Lock()
	defer s.mu.Unlock()

	var thread []map[string]any
	for _, m := range s.messages {
		if m.Channel == channel && (m.TS == root || m.ThreadTS == root) {
			thread = append(thread, s.wireMessage(m, withMeta))
		}
	}
	if thread == nil {
		return errResp("thread_not_found")
	}

	return map[string]any{"ok": true, "messages": thread, "has_more": false,
		"response_metadata": map[string]any{"next_cursor": ""}}
}

func (s *Server) wireMessage(m *Message, withMeta bool) map[string]any {
	out := map[string]any{"type": "message", "user": m.User, "text": m.Text, "ts": m.TS}
	if m.BotID != "" {
		out["bot_id"] = m.BotID
	}
	if m.ThreadTS != "" {
		out["thread_ts"] = m.ThreadTS
	}
	if withMeta && len(m.Metadata) > 0 {
		out["metadata"] = m.Metadata
	}
	s.addFiles(out, m)

	return out
}

// addFiles adds a message's files the way Slack sends them, in events and in
// conversations.replies: a files array and upload false, with no subtype.
// The private URLs point at the fake.
func (s *Server) addFiles(out map[string]any, m *Message) {
	if len(m.Files) == 0 {
		return
	}

	files := make([]map[string]any, 0, len(m.Files))
	for _, f := range m.Files {
		base := s.URL + "/files-pri/" + TeamID + "-" + f.ID + "/"
		files = append(files, map[string]any{
			"id": f.ID, "name": f.Name, "title": f.Name, "mimetype": f.Mimetype,
			"filetype": strings.TrimPrefix(filepath.Ext(f.Name), "."), "size": f.Size, "mode": "hosted", "user": m.User,
			"is_external": false, "url_private": base + url.PathEscape(f.Name),
			"url_private_download": base + "download/" + url.PathEscape(f.Name),
		})
	}
	out["files"] = files
	out["upload"] = false
}

// serveFile serves a shared file at its private URL,
// /files-pri/<team>-<file id>/[download/]<name>, to a request with a bot
// token. Without one, Slack answers with its sign-in page.
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request) {
	ref, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/files-pri/"), "/")
	id := strings.TrimPrefix(ref, TeamID+"-")

	if fault := s.record("files-pri", url.Values{"file": {id}}); fault != nil && !s.applyFault(w, r, fault) {
		return
	}

	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer xoxb-") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, "<!DOCTYPE html><html><head><title>Slack</title></head><body>Sign in to Slack</body></html>")
		return
	}

	f, ok := s.file(id)
	if !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", f.Mimetype)
	w.Header().Set("Content-Length", strconv.Itoa(len(f.Content)))
	w.Write(f.Content)
}

// serveFilePreview serves a file without a token, for the web UI. Only
// images keep their type, so an uploaded page can't run in the UI's origin.
func (s *Server) serveFilePreview(w http.ResponseWriter, r *http.Request) {
	f, ok := s.file(strings.TrimPrefix(r.URL.Path, "/_fake/files/"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	contentType := "text/plain; charset=utf-8"
	if strings.HasPrefix(f.Mimetype, "image/") && f.Mimetype != "image/svg+xml" {
		contentType = f.Mimetype
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(f.Content)
}

func (s *Server) file(id string) (File, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, m := range s.messages {
		for _, f := range m.Files {
			if f.ID == id {
				return f, true
			}
		}
	}

	return File{}, false
}

// nextTSLocked issues a Slack timestamp from the clock in microseconds, like
// Slack does. Timestamps never repeat, even across restarts of the fake,
// which matters because the responder's inbox persists them.
func (s *Server) nextTSLocked() string {
	now := time.Now().UnixMicro()
	if now <= s.lastTS {
		now = s.lastTS + 1
	}
	s.lastTS = now

	return fmt.Sprintf("%d.%06d", now/1_000_000, now%1_000_000)
}

// ---- Socket Mode ----

func (s *Server) serveSocket(w http.ResponseWriter, r *http.Request) {
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	c := &conn{ws: ws}

	hello, _ := json.Marshal(map[string]any{
		"type": "hello", "num_connections": 1,
		"debug_info":      map[string]any{"host": "slackfake", "approximate_connection_time": 18060},
		"connection_info": map[string]any{"app_id": AppID},
	})
	if err := c.write(websocket.TextMessage, hello); err != nil {
		ws.Close()
		return
	}

	s.mu.Lock()
	s.conns[c] = true
	s.connects++
	backlog := s.undelivered
	s.undelivered = nil
	s.mu.Unlock()

	for _, frame := range backlog {
		c.write(websocket.TextMessage, frame)
	}

	done := make(chan struct{})
	go s.pingLoop(c, done)

	defer func() {
		close(done)
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		ws.Close()
	}()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}

		var ack struct {
			EnvelopeID string `json:"envelope_id"`
		}
		if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
			s.mu.Lock()
			s.acks[ack.EnvelopeID] = true
			s.mu.Unlock()
		}
	}
}

func (s *Server) pingLoop(c *conn, done chan struct{}) {
	ticker := time.NewTicker(s.opts.PingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			c.mu.Lock()
			c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			c.mu.Unlock()
		}
	}
}

// emit wraps an event in an events_api envelope and sends it on the socket,
// or holds it until a client connects. It returns the envelope ID.
func (s *Server) emit(event map[string]any) string {
	s.mu.Lock()
	s.envCounter++
	envID := fmt.Sprintf("env-%d", s.envCounter)
	frame := envelope(envID, s.envCounter, 0, event)
	s.mu.Unlock()

	s.send(frame)

	return envID
}

func envelope(envID string, n, retry int, event map[string]any) []byte {
	frame, _ := json.Marshal(map[string]any{
		"envelope_id":              envID,
		"type":                     "events_api",
		"accepts_response_payload": false,
		"retry_attempt":            retry,
		"retry_reason":             "",
		"payload": map[string]any{
			"token": "fake", "team_id": TeamID, "api_app_id": AppID, "type": "event_callback",
			"event_id": fmt.Sprintf("Ev%04d", n), "event_time": time.Now().Unix(), "event": event,
		},
	})

	return frame
}

func (s *Server) send(frame []byte) {
	s.mu.Lock()
	var target *conn
	for c := range s.conns {
		target = c
	}
	if target == nil {
		s.undelivered = append(s.undelivered, frame)
	}
	s.mu.Unlock()

	if target != nil {
		target.write(websocket.TextMessage, frame)
	}
}

func (s *Server) messageEvent(typ string, m *Message) map[string]any {
	ev := map[string]any{
		"type": typ, "channel": m.Channel, "user": m.User, "text": m.Text,
		"ts": m.TS, "event_ts": m.TS, "channel_type": "channel",
	}
	if m.ThreadTS != "" {
		ev["thread_ts"] = m.ThreadTS
	}
	if m.BotID != "" {
		ev["bot_id"] = m.BotID
	}
	s.addFiles(ev, m)

	return ev
}

// SayOptions tunes how a user message is delivered.
type SayOptions struct {
	// MentionFirst sends app_mention before message (Slack uses either order).
	MentionFirst bool
	// Redeliver sends every envelope a second time with retry_attempt 1.
	Redeliver bool
	// Files are shared with the message.
	Files []File
}

// Say posts a user message and delivers its events: a message event, plus an
// app_mention event when the text mentions the bot. It returns the message ts.
func (s *Server) Say(channel, user, text, threadTS string) string {
	return s.SayWith(channel, user, text, threadTS, SayOptions{})
}

// SayWith is Say with delivery options.
func (s *Server) SayWith(channel, user, text, threadTS string, opts SayOptions) string {
	s.mu.Lock()
	msg := &Message{Channel: channel, User: user, Text: text, TS: s.nextTSLocked(), ThreadTS: threadTS, At: time.Now()}
	for i, f := range opts.Files {
		f.ID = fmt.Sprintf("F%s%d", strings.ReplaceAll(msg.TS, ".", ""), i)
		if f.Size == 0 {
			f.Size = len(f.Content)
		}
		msg.Files = append(msg.Files, f)
	}
	s.messages = append(s.messages, msg)
	s.mu.Unlock()

	events := []map[string]any{s.messageEvent("message", msg)}
	if strings.Contains(text, "<@"+BotUserID) {
		mention := s.messageEvent("app_mention", msg)
		delete(mention, "channel_type")
		if opts.MentionFirst {
			events = append([]map[string]any{mention}, events...)
		} else {
			events = append(events, mention)
		}
	}

	for _, ev := range events {
		s.mu.Lock()
		s.envCounter++
		n := s.envCounter
		s.mu.Unlock()

		envID := fmt.Sprintf("env-%d", n)
		s.send(envelope(envID, n, 0, ev))
		if opts.Redeliver {
			s.send(envelope(envID, n, 1, ev))
		}
	}

	return msg.TS
}

// DropConnections closes every socket; slack-go reconnects by itself.
func (s *Server) DropConnections() {
	s.mu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	for _, c := range conns {
		c.ws.Close()
	}
}

// ---- Inspection ----

// Connects is the number of Socket Mode connections accepted so far.
func (s *Server) Connects() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.connects
}

// Connected reports whether a Socket Mode client is connected.
func (s *Server) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.conns) > 0
}

// BotPosts returns the bot's posts in a channel, oldest first.
func (s *Server) BotPosts(channel string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []Message
	for _, m := range s.messages {
		if m.Channel == channel && m.BotID == BotID {
			out = append(out, *m)
		}
	}

	return out
}

// Reactions returns every reaction added.
func (s *Server) Reactions() []Reaction {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]Reaction(nil), s.reactions...)
}

// Ephemerals returns every message posted with chat.postEphemeral.
func (s *Server) Ephemerals() []Ephemeral {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]Ephemeral(nil), s.ephemerals...)
}

// ThreadStatus returns the status shown under a thread, empty when none is.
func (s *Server) ThreadStatus(channel, threadTS string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.statusLocked(threadRef{channel, threadTS})
}

// Calls returns the recorded calls of a method.
func (s *Server) Calls(method string) []Call {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []Call
	for _, c := range s.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}

	return out
}

// ---- HTTP control API for the standalone binary ----

// sayFile is a file shared through the control API, its content in base64.
type sayFile struct {
	Name     string `json:"name"`
	Mimetype string `json:"mimetype"`
	Content  string `json:"content_base64"`
}

func (s *Server) serveSay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel  string    `json:"channel"`
		User     string    `json:"user"`
		Text     string    `json:"text"`
		ThreadTS string    `json:"thread_ts"`
		Files    []sayFile `json:"files"`
	}
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, `POST {"channel","user","text","thread_ts","files":[{"name","mimetype","content_base64"}]}`, http.StatusBadRequest)
		return
	}

	var files []File
	for _, f := range req.Files {
		content, err := base64.StdEncoding.DecodeString(f.Content)
		if err != nil || f.Name == "" || len(content) == 0 {
			http.Error(w, "each file needs a name and base64 content", http.StatusBadRequest)
			return
		}
		if f.Mimetype == "" {
			f.Mimetype = http.DetectContentType(content)
		}
		files = append(files, File{Name: f.Name, Mimetype: f.Mimetype, Content: content})
	}

	s.mu.Lock()
	_, channelOK := s.channels[req.Channel]
	_, userOK := s.users[req.User]
	s.mu.Unlock()
	if !channelOK || !userOK || (strings.TrimSpace(req.Text) == "" && len(files) == 0) {
		http.Error(w, "unknown channel or user, or neither text nor files", http.StatusBadRequest)
		return
	}

	text := strings.ReplaceAll(req.Text, "@bot", "<@"+BotUserID+">")
	ts := s.SayWith(req.Channel, req.User, text, req.ThreadTS, SayOptions{Files: files})
	json.NewEncoder(w).Encode(map[string]string{"ts": ts})
}

//go:embed ui.html
var uiPage []byte

// serveUI serves a small Slack-like page to watch and drive the fake.
func (s *Server) serveUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(uiPage)
}

type stateChannel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type stateUser struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	RealName    string `json:"real_name"`
	Title       string `json:"title"`
	IsBot       bool   `json:"is_bot"`
}

type stateMessage struct {
	Channel   string          `json:"channel"`
	User      string          `json:"user"`
	BotID     string          `json:"bot_id,omitempty"`
	Text      string          `json:"text"`
	TS        string          `json:"ts"`
	ThreadTS  string          `json:"thread_ts,omitempty"`
	Files     []stateFile     `json:"files,omitempty"`
	Reactions []string        `json:"reactions"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	At        time.Time       `json:"at"`
}

type stateStatus struct {
	Channel  string `json:"channel"`
	ThreadTS string `json:"thread_ts"`
	Status   string `json:"status"`
}

type stateEphemeral struct {
	Channel  string `json:"channel"`
	User     string `json:"user"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Text     string `json:"text"`
	TS       string `json:"ts"`
}

type stateFile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Mimetype string `json:"mimetype"`
	Size     int    `json:"size"`
}

// serveState returns everything the UI shows, in one snapshot.
func (s *Server) serveState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()

	channels := make([]stateChannel, 0, len(s.channels))
	for id, name := range s.channels {
		channels = append(channels, stateChannel{ID: id, Name: name})
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].Name < channels[j].Name })

	users := make([]stateUser, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, stateUser{ID: u.ID, Name: u.Name, DisplayName: u.DisplayName, RealName: u.RealName,
			Title: u.Title, IsBot: u.ID == BotUserID})
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })

	messages := make([]stateMessage, 0, len(s.messages))
	for _, m := range s.messages {
		reactions := []string{}
		for _, r := range s.reactions {
			if r.Channel == m.Channel && r.TS == m.TS {
				reactions = append(reactions, r.Name)
			}
		}
		var files []stateFile
		for _, f := range m.Files {
			files = append(files, stateFile{ID: f.ID, Name: f.Name, Mimetype: f.Mimetype, Size: f.Size})
		}
		messages = append(messages, stateMessage{Channel: m.Channel, User: m.User, BotID: m.BotID, Text: m.Text,
			TS: m.TS, ThreadTS: m.ThreadTS, Files: files, Reactions: reactions, Metadata: m.Metadata, At: m.At})
	}
	sort.SliceStable(messages, func(i, j int) bool { return messages[i].TS < messages[j].TS })

	statuses := []stateStatus{}
	for ref := range s.statuses {
		if text := s.statusLocked(ref); text != "" {
			statuses = append(statuses, stateStatus{Channel: ref.channel, ThreadTS: ref.ts, Status: text})
		}
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].ThreadTS < statuses[j].ThreadTS })

	ephemerals := make([]stateEphemeral, 0, len(s.ephemerals))
	for _, e := range s.ephemerals {
		ephemerals = append(ephemerals, stateEphemeral(e))
	}

	connected := len(s.conns) > 0
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"team":       TeamID,
		"bot":        map[string]string{"id": BotUserID, "name": BotName},
		"connected":  connected,
		"channels":   channels,
		"users":      users,
		"messages":   messages,
		"statuses":   statuses,
		"ephemerals": ephemerals,
	})
}

func (s *Server) serveMessages(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	out := make([]Message, 0, len(s.messages))
	for _, m := range s.messages {
		out = append(out, *m)
	}
	s.mu.Unlock()

	sort.SliceStable(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
