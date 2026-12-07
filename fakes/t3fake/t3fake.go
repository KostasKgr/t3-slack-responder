// Package t3fake is an in-memory T3 orchestration MCP server for tests and
// local development. It serves t3_thread_launch, t3_thread_send and
// t3_thread_read over the official MCP Go SDK's streamable HTTP handler, with
// response shapes taken from a real T3 server.
//
// Runs are driven by the test: the fake never completes a run by itself
// unless AutoReply is set.
//
// The fake deliberately does not import the adapter's packages, so it checks
// the adapter from the outside.
package t3fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options configures a fake T3 server.
type Options struct {
	// Addr to listen on; defaults to 127.0.0.1:0.
	Addr string
	// Token is the accepted bearer token; defaults to "test-token".
	Token string
	// EnvironmentID reported for threads; defaults to "env-local".
	EnvironmentID string
	// JSONResponse makes the MCP handler answer with application/json
	// instead of text/event-stream.
	JSONResponse bool
	// AutoReply answers every send with a reply tool call echoing the message
	// and completes the run. Useful for local development.
	AutoReply bool
}

// Server is a running fake T3 server.
type Server struct {
	URL  string
	opts Options

	httpServer *http.Server
	handler    atomic.Pointer[mcp.StreamableHTTPHandler]

	initializeCount atomic.Int64
	down            atomic.Bool
	rejectAuth      atomic.Bool

	mu          sync.Mutex
	threads     map[string]*Thread
	launchByReq map[string]string
	sendByReq   map[string]sendOut
	launches    []Launch
	sends       []Send
	maxChars    int
	nextID      int
}

// Thread is the fake's state for one T3 thread.
type Thread struct {
	ID              string
	ProjectID       string
	Title           string
	RuntimeMode     string
	Model           map[string]any
	Status          string
	ActiveRunID     string
	Runs            []*Run
	Items           []*Item
	PendingRequests int
	queued          []queuedSend
}

// Run is one turn of a thread.
type Run struct {
	ID          string
	Ordinal     int
	Status      string
	RequestedAt time.Time
	CompletedAt *time.Time
}

// Item is one activity item.
type Item struct {
	Position  int
	ItemID    string
	RunID     string
	Type      string
	Status    string
	Text      string
	CreatedBy string
	UpdatedAt time.Time
}

// Launch records a t3_thread_launch call.
type Launch struct {
	ThreadID        string
	ProjectID       string
	Title           string
	ClientRequestID string
	RuntimeMode     string
	Message         string
	ModelSelection  map[string]any
}

// Send records a t3_thread_send call that reached a thread.
type Send struct {
	ThreadID        string
	Message         string
	Mode            string
	ClientRequestID string
	RunID           string
	// Effective is what the send did: "start", "steer" or "queue".
	Effective string
}

type queuedSend struct {
	runID   string
	message string
}

// sendOut matches the real t3_thread_send result.
type sendOut struct {
	Delivery  string `json:"delivery"`
	Link      string `json:"link"`
	MessageID string `json:"messageId"`
	RunID     string `json:"runId"`
	Status    string `json:"status"`
	ThreadID  string `json:"threadId"`
}

// New starts a fake T3 server.
func New(opts Options) (*Server, error) {
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:0"
	}
	if opts.Token == "" {
		opts.Token = "test-token"
	}
	if opts.EnvironmentID == "" {
		opts.EnvironmentID = "env-local"
	}

	ln, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		return nil, err
	}

	s := &Server{
		URL:         "http://" + ln.Addr().String(),
		opts:        opts,
		threads:     map[string]*Thread{},
		launchByReq: map[string]string{},
		sendByReq:   map[string]sendOut{},
	}
	s.handler.Store(s.newHandler())

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.serveMCP)
	s.httpServer = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	go s.httpServer.Serve(ln)

	return s, nil
}

// Close stops the server.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	return s.httpServer.Shutdown(ctx)
}

// MCPURL is the MCP endpoint.
func (s *Server) MCPURL() string { return s.URL + "/mcp" }

// Token is the accepted bearer token.
func (s *Server) Token() string { return s.opts.Token }

// InitializeCount is the number of MCP initialize requests received.
func (s *Server) InitializeCount() int { return int(s.initializeCount.Load()) }

// Restart drops every MCP session, as a T3 server restart would. Thread
// state, positions and item IDs survive.
func (s *Server) Restart() { s.handler.Store(s.newHandler()) }

// SetDown makes every request fail with 503 while true.
func (s *Server) SetDown(down bool) { s.down.Store(down) }

// SetRejectAuth makes every request fail with invalid_mcp_credential.
func (s *Server) SetRejectAuth(reject bool) { s.rejectAuth.Store(reject) }

// SetMaxChars caps item text per read, forcing truncation.
func (s *Server) SetMaxChars(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxChars = n
}

func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) {
	if s.down.Load() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}

	if s.rejectAuth.Load() || r.Header.Get("Authorization") != "Bearer "+s.opts.Token {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"invalid_mcp_credential"}`)
		return
	}

	if r.Method == http.MethodPost && r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if bytes.Contains(body, []byte(`"method":"initialize"`)) {
			s.initializeCount.Add(1)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	s.handler.Load().ServeHTTP(w, r)
}

func (s *Server) newHandler() *mcp.StreamableHTTPHandler {
	server := mcp.NewServer(&mcp.Implementation{Name: "t3-fake", Version: "0.0.1"}, nil)

	mcp.AddTool(server, &mcp.Tool{Name: "t3_thread_launch", Description: "Create one new top-level thread."}, s.toolLaunch)
	mcp.AddTool(server, &mcp.Tool{Name: "t3_thread_send", Description: "Send a message to any thread."}, s.toolSend)
	mcp.AddTool(server, &mcp.Tool{Name: "t3_thread_read", Description: "Read any thread by id."}, s.toolRead)

	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{JSONResponse: s.opts.JSONResponse})
}

func textResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}

	// Like the real server, answer with JSON text content only.
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
}

type launchIn struct {
	Title           string         `json:"title"`
	ProjectID       string         `json:"projectId,omitempty"`
	EnvironmentID   string         `json:"environmentId,omitempty"`
	ClientRequestID string         `json:"clientRequestId,omitempty"`
	Message         string         `json:"message,omitempty"`
	RuntimeMode     string         `json:"runtimeMode,omitempty"`
	InteractionMode string         `json:"interactionMode,omitempty"`
	ModelSelection  map[string]any `json:"modelSelection,omitempty"`
}

func (s *Server) toolLaunch(_ context.Context, _ *mcp.CallToolRequest, in launchIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.EnvironmentID != "" && in.EnvironmentID != s.opts.EnvironmentID {
		return nil, nil, fmt.Errorf("unknown environment %q", in.EnvironmentID)
	}

	if id, ok := s.launchByReq[in.ClientRequestID]; ok && in.ClientRequestID != "" {
		return textResult(s.launchOut(s.threads[id]))
	}

	s.nextID++
	th := &Thread{
		ID:          fmt.Sprintf("thread-%04d", s.nextID),
		ProjectID:   in.ProjectID,
		Title:       in.Title,
		RuntimeMode: in.RuntimeMode,
		Model:       in.ModelSelection,
		Status:      "idle",
	}
	s.threads[th.ID] = th
	if in.ClientRequestID != "" {
		s.launchByReq[in.ClientRequestID] = th.ID
	}

	s.launches = append(s.launches, Launch{
		ThreadID: th.ID, ProjectID: in.ProjectID, Title: in.Title, ClientRequestID: in.ClientRequestID,
		RuntimeMode: in.RuntimeMode, Message: in.Message, ModelSelection: in.ModelSelection,
	})

	if in.Message != "" {
		s.startRunLocked(th, in.Message)
	}

	return textResult(s.launchOut(th))
}

// launchOut matches the real result: no environmentId, which only appears
// in the link, and no run for an idle launch.
func (s *Server) launchOut(th *Thread) map[string]any {
	return map[string]any{
		"threadId":       th.ID,
		"projectId":      th.ProjectID,
		"modelSelection": th.Model,
		"runId":          nil,
		"status":         nil,
		"link":           s.link(th),
	}
}

func (s *Server) link(th *Thread) string {
	return fmt.Sprintf("https://app.t3.codes/threads/%s/%s", s.opts.EnvironmentID, url.PathEscape(th.ID))
}

type sendIn struct {
	ThreadID        string `json:"threadId"`
	Message         string `json:"message"`
	EnvironmentID   string `json:"environmentId,omitempty"`
	ClientRequestID string `json:"clientRequestId,omitempty"`
	Mode            string `json:"mode,omitempty" jsonschema:"auto, queue, steer or restart"`
	FreshContext    bool   `json:"freshContext,omitempty"`
}

func (s *Server) toolSend(_ context.Context, _ *mcp.CallToolRequest, in sendIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.ClientRequestID != "" {
		if out, ok := s.sendByReq[in.ClientRequestID]; ok {
			return textResult(out)
		}
	}

	th, ok := s.threads[in.ThreadID]
	if !ok {
		return nil, nil, fmt.Errorf("thread %q not found", in.ThreadID)
	}

	mode := in.Mode
	if mode == "" {
		mode = "auto"
	}

	var runID, effective string

	switch {
	case mode == "steer" && th.ActiveRunID == "":
		return nil, nil, errors.New("no running turn to steer")
	case (mode == "auto" || mode == "steer") && th.ActiveRunID != "":
		runID, effective = th.ActiveRunID, "steer"
		s.appendItemLocked(th, runID, "user_message", "completed", in.Message, "user")
	case mode == "queue" && th.ActiveRunID != "":
		run := s.newRunLocked(th, "queued")
		th.queued = append(th.queued, queuedSend{runID: run.ID, message: in.Message})
		runID, effective = run.ID, "queue"
	default:
		runID, effective = s.startRunLocked(th, in.Message).ID, "start"
	}

	status := map[string]string{"start": "starting", "steer": "running", "queue": "queued"}[effective]
	out := sendOut{
		Delivery: map[string]string{"start": "started", "steer": "steered", "queue": "queued"}[effective],
		Link:     s.link(th), MessageID: "message:mcp:thread-send:" + in.ClientRequestID,
		RunID: runID, Status: status, ThreadID: th.ID,
	}
	if in.ClientRequestID != "" {
		s.sendByReq[in.ClientRequestID] = out
	}

	s.sends = append(s.sends, Send{
		ThreadID: th.ID, Message: in.Message, Mode: in.Mode, ClientRequestID: in.ClientRequestID,
		RunID: runID, Effective: effective,
	})

	if s.opts.AutoReply {
		s.autoReplyLocked(th, in.Message)
	}

	return textResult(out)
}

type readIn struct {
	ThreadID        string `json:"threadId"`
	EnvironmentID   string `json:"environmentId,omitempty"`
	View            string `json:"view,omitempty"`
	AfterPosition   *int   `json:"afterPosition,omitempty"`
	BeforePosition  *int   `json:"beforePosition,omitempty"`
	ItemID          string `json:"itemId,omitempty"`
	TextOffset      int    `json:"textOffset,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	MaxCharsPerItem int    `json:"maxCharsPerItem,omitempty"`
	RunLimit        int    `json:"runLimit,omitempty"`
}

func (s *Server) toolRead(_ context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	th, ok := s.threads[in.ThreadID]
	if !ok {
		return nil, nil, fmt.Errorf("thread %q not found", in.ThreadID)
	}
	if in.View != "" && in.View != "activity" {
		return nil, nil, fmt.Errorf("view %q is not supported by the fake", in.View)
	}

	limit := clamp(in.Limit, 20, 100)
	maxChars := clamp(in.MaxCharsPerItem, 4000, 20000)
	if s.maxChars > 0 && s.maxChars < maxChars {
		maxChars = s.maxChars
	}

	var (
		selected        []*Item
		nextPosition    any
		earlierPosition any
		hasMore         bool
		offset          int
	)

	switch {
	case in.ItemID != "":
		for _, it := range th.Items {
			if it.ItemID == in.ItemID {
				selected = []*Item{it}
			}
		}
		if selected == nil {
			return nil, nil, fmt.Errorf("item %q not found", in.ItemID)
		}
		offset = in.TextOffset
	case in.BeforePosition != nil:
		// The page before the position, oldest first: a huge position reads
		// the newest page.
		end := sort.Search(len(th.Items), func(i int) bool { return th.Items[i].Position >= *in.BeforePosition })
		start := max(0, end-limit)
		selected, hasMore = th.Items[start:end], end < len(th.Items)
		if start > 0 {
			earlierPosition = th.Items[start].Position
		}
		if len(selected) > 0 {
			nextPosition = selected[len(selected)-1].Position
		}
	default:
		// Without a position the real server reads from the start, as with
		// afterPosition -1, despite its description.
		after := -1
		if in.AfterPosition != nil {
			after = *in.AfterPosition
		}
		for _, it := range th.Items {
			if it.Position > after {
				selected = append(selected, it)
			}
		}
		if len(selected) > limit {
			selected, hasMore = selected[:limit], true
		}
		if len(selected) > 0 {
			nextPosition = selected[len(selected)-1].Position
			if selected[0].Position > 0 {
				earlierPosition = selected[0].Position
			}
		}
	}

	items := make([]map[string]any, 0, len(selected))
	for _, it := range selected {
		items = append(items, s.itemOut(th, it, offset, maxChars))
	}

	return textResult(map[string]any{
		"thread":          s.threadOut(th),
		"recentRuns":      runsOut(th, clamp(in.RunLimit, 5, 50)),
		"items":           items,
		"nextPosition":    nextPosition,
		"hasMore":         hasMore,
		"earlierPosition": earlierPosition,
	})
}

func clamp(v, def, maxV int) int {
	if v <= 0 {
		return def
	}

	return min(v, maxV)
}

func (s *Server) threadOut(th *Thread) map[string]any {
	latest := any(nil)
	if n := len(th.Runs); n > 0 {
		latest = th.Runs[n-1].ID
	}
	active := any(nil)
	if th.ActiveRunID != "" {
		active = th.ActiveRunID
	}

	return map[string]any{
		"threadId":               th.ID,
		"projectId":              th.ProjectID,
		"title":                  th.Title,
		"status":                 th.Status,
		"latestRunId":            latest,
		"activeRunId":            active,
		"runtimeMode":            th.RuntimeMode,
		"runCount":               len(th.Runs),
		"itemCount":              len(th.Items),
		"pendingRequestCount":    th.PendingRequests,
		"settled":                false,
		"pendingBackgroundTasks": []any{},
	}
}

func runsOut(th *Thread, limit int) []map[string]any {
	out := []map[string]any{}
	for i := len(th.Runs) - 1; i >= 0 && len(out) < limit; i-- {
		r := th.Runs[i]
		run := map[string]any{
			"runId":       r.ID,
			"ordinal":     r.Ordinal,
			"status":      r.Status,
			"requestedAt": r.RequestedAt.Format(time.RFC3339Nano),
			"completedAt": nil,
		}
		if r.CompletedAt != nil {
			run["completedAt"] = r.CompletedAt.Format(time.RFC3339Nano)
		}
		out = append(out, run)
	}

	return out
}

func (s *Server) itemOut(th *Thread, it *Item, offset, maxChars int) map[string]any {
	text := it.Text
	if offset > len(text) {
		offset = len(text)
	}
	text = text[offset:]

	truncated := len(text) > maxChars
	var next any
	if truncated {
		text = text[:maxChars]
		next = offset + maxChars
	}

	return map[string]any{
		"position":       it.Position,
		"visibility":     "local",
		"sourceThreadId": th.ID,
		"itemId":         it.ItemID,
		"runId":          it.RunID,
		"messageId":      nil,
		"createdBy":      nilIfEmpty(it.CreatedBy),
		"type":           it.Type,
		"status":         it.Status,
		"title":          itemTitle(it),
		"text":           text,
		"textTruncated":  truncated,
		"nextTextOffset": next,
		"updatedAt":      it.UpdatedAt.Format(time.RFC3339Nano),
	}
}

// itemTitle is the tool name for tool items, as T3 shows it.
func itemTitle(it *Item) any {
	if it.Type != "dynamic_tool" {
		return nil
	}

	var payload struct {
		ToolName string `json:"toolName"`
	}
	json.Unmarshal([]byte(it.Text), &payload)

	return nilIfEmpty(payload.ToolName)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}

	return s
}

func (s *Server) newRunLocked(th *Thread, status string) *Run {
	run := &Run{
		ID:          fmt.Sprintf("run:thread:%s:ordinal:%d", th.ID, len(th.Runs)+1),
		Ordinal:     len(th.Runs) + 1,
		Status:      status,
		RequestedAt: time.Now(),
	}
	th.Runs = append(th.Runs, run)

	return run
}

func (s *Server) startRunLocked(th *Thread, message string) *Run {
	run := s.newRunLocked(th, "running")
	th.ActiveRunID = run.ID
	th.Status = "running"
	s.appendItemLocked(th, run.ID, "user_message", "completed", message, "user")

	return run
}

func (s *Server) appendItemLocked(th *Thread, runID, typ, status, text, createdBy string) *Item {
	s.nextID++
	it := &Item{
		Position:  len(th.Items),
		ItemID:    fmt.Sprintf("turn-item:fake:%s:%d", typ, s.nextID),
		RunID:     runID,
		Type:      typ,
		Status:    status,
		Text:      text,
		CreatedBy: createdBy,
		UpdatedAt: time.Now(),
	}
	th.Items = append(th.Items, it)

	return it
}

func (s *Server) autoReplyLocked(th *Thread, message string) {
	if th.ActiveRunID == "" {
		return
	}
	s.appendItemLocked(th, th.ActiveRunID, "dynamic_tool", "completed",
		ToolText(DefaultReplyTool, "Echo: "+message, DefaultReplyOutput), "")
	s.finishRunLocked(th, "completed")
}

func (s *Server) finishRunLocked(th *Thread, status string) {
	for _, r := range th.Runs {
		if r.ID == th.ActiveRunID {
			now := time.Now()
			r.Status, r.CompletedAt = status, &now
		}
	}
	th.ActiveRunID = ""
	th.Status = status

	if len(th.queued) > 0 {
		next := th.queued[0]
		th.queued = th.queued[1:]
		for _, r := range th.Runs {
			if r.ID == next.runID {
				r.Status = "running"
			}
		}
		th.ActiveRunID = next.runID
		th.Status = "running"
		s.appendItemLocked(th, next.runID, "user_message", "completed", next.message, "user")
	}
}

// Defaults used by the Pi reply extension.
const (
	DefaultReplyTool   = "reply_in_slack_thread"
	DefaultReplyOutput = "Message emitted for forwarding."
)

// ToolText renders a dynamic_tool item text the way T3 does for Pi: the tool
// output is a plain string. An empty output leaves it out, as for a tool call
// still in flight.
func ToolText(toolName, message, output string) string {
	payload := map[string]any{
		"toolName": toolName,
		"input":    map[string]any{"message": message},
	}
	if output != "" {
		payload["output"] = output
	}

	b, _ := json.MarshalIndent(payload, "", "  ")

	return string(b)
}

// ---- Scripting API for tests ----

func (s *Server) thread(id string) *Thread {
	th, ok := s.threads[id]
	if !ok {
		panic("t3fake: unknown thread " + id)
	}

	return th
}

// Launches returns every distinct thread launch.
func (s *Server) Launches() []Launch {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]Launch(nil), s.launches...)
}

// Sends returns every distinct send.
func (s *Server) Sends() []Send {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]Send(nil), s.sends...)
}

// ThreadStatus returns the thread status and active run.
func (s *Server) ThreadStatus(threadID string) (status, activeRunID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	th := s.thread(threadID)

	return th.Status, th.ActiveRunID
}

// Reply appends a completed reply tool call to the thread's active run, the
// way Pi's reply_in_slack_thread extension shows up in T3. It returns the
// item ID.
func (s *Server) Reply(threadID, message string) string {
	return s.AppendToolItem(threadID, DefaultReplyTool, message, DefaultReplyOutput, "completed")
}

// AppendToolItem appends a dynamic_tool item to the active (or latest) run.
func (s *Server) AppendToolItem(threadID, toolName, message, output, status string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	th := s.thread(threadID)

	return s.appendItemLocked(th, currentRun(th), "dynamic_tool", status, ToolText(toolName, message, output), "").ItemID
}

// AppendItem appends an arbitrary activity item to the active (or latest) run.
func (s *Server) AppendItem(threadID, typ, status, text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	th := s.thread(threadID)

	return s.appendItemLocked(th, currentRun(th), typ, status, text, "agent").ItemID
}

// CompleteToolItem finishes an in-flight tool item in place: same position,
// same item ID, now completed with the success output.
func (s *Server) CompleteToolItem(threadID, itemID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, it := range s.thread(threadID).Items {
		if it.ItemID != itemID {
			continue
		}

		var payload map[string]any
		json.Unmarshal([]byte(it.Text), &payload)
		payload["output"] = DefaultReplyOutput
		b, _ := json.MarshalIndent(payload, "", "  ")
		it.Text, it.Status, it.UpdatedAt = string(b), "completed", time.Now()
	}
}

// FinishRun completes the active run and starts the next queued one, if any.
func (s *Server) FinishRun(threadID string) {
	s.FinishRunWith(threadID, "completed")
}

// FinishRunWith ends the active run with the given terminal status (such as
// "completed", "failed", "interrupted", "cancelled" or "rolled_back").
func (s *Server) FinishRunWith(threadID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.finishRunLocked(s.thread(threadID), status)
}

// FailRun appends a failed error item to the active run and ends it with
// status "failed", as T3 does on a provider error.
func (s *Server) FailRun(threadID, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	th := s.thread(threadID)
	if detail != "" {
		s.appendItemLocked(th, currentRun(th), "error", "failed", detail, "")
	}
	s.finishRunLocked(th, "failed")
}

// SetWaiting marks an idle thread as waiting on background work.
func (s *Server) SetWaiting(threadID string, waiting bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	th := s.thread(threadID)
	if waiting {
		th.Status = "waiting"
	} else {
		th.Status = "completed"
	}
}

// StartMaintainerTurn starts a run from the T3 UI, without the adapter.
func (s *Server) StartMaintainerTurn(threadID, message string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.startRunLocked(s.thread(threadID), message).ID
}

// ItemsText returns the text of every item of the given type, for assertions.
func (s *Server) ItemsText(threadID, typ string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []string
	for _, it := range s.thread(threadID).Items {
		if it.Type == typ {
			out = append(out, it.Text)
		}
	}

	return out
}

func currentRun(th *Thread) string {
	if th.ActiveRunID != "" {
		return th.ActiveRunID
	}
	if n := len(th.Runs); n > 0 {
		return th.Runs[n-1].ID
	}

	return ""
}

// HasSendContaining reports whether any send's message contains substr.
func (s *Server) HasSendContaining(substr string) bool {
	for _, send := range s.Sends() {
		if strings.Contains(send.Message, substr) {
			return true
		}
	}

	return false
}
