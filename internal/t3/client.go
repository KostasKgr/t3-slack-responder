// Package t3 implements core.T3 over T3's orchestration MCP server, using the
// official MCP Go SDK for the transport.
package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"app/internal/core"
)

// Tools the adapter needs from the grant.
var requiredTools = []string{"t3_thread_launch", "t3_thread_send", "t3_thread_read"}

// LevelTrace logs every T3 tool result in full (LOG_LEVEL=debug-4). The
// background poll makes these frequent even when nothing happens.
const LevelTrace = slog.LevelDebug - 4

// Read sizes, at the documented maximums.
const (
	readLimit    = 100
	readMaxChars = 20000
	readRunLimit = 10
)

// Model selects the provider and model of launched threads.
type Model struct {
	Model      string
	Provider   string
	InstanceID string
	// Options are model options by ID, such as "thinking".
	Options map[string]any
}

// Options configures the client.
type Options struct {
	URL           string
	Token         string
	ProjectID     string
	EnvironmentID string
	RuntimeMode   string
	Model         *Model
	// ReplyTool is the agent's tool for replying in Slack. Only its calls that
	// return ReplyOutput are replies.
	ReplyTool   string
	ReplyOutput string
	HTTPTimeout time.Duration
	Logger      *slog.Logger
}

// Client is a core.T3 backed by one MCP session, reconnected on demand.
type Client struct {
	opts       Options
	rule       replyRule
	mcpClient  *mcp.Client
	httpClient *http.Client
	log        *slog.Logger

	mu      sync.Mutex
	session *mcp.ClientSession
}

var _ core.T3 = (*Client)(nil)

// New creates a client. Call Connect to open the session eagerly.
func New(opts Options) *Client {
	if opts.HTTPTimeout == 0 {
		opts.HTTPTimeout = 30 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	return &Client{
		opts:      opts,
		rule:      replyRule{ToolName: opts.ReplyTool, SuccessOutput: opts.ReplyOutput},
		mcpClient: mcp.NewClient(&mcp.Implementation{Name: "slack-responder", Version: "0.1.0"}, nil),
		httpClient: &http.Client{
			Timeout:   opts.HTTPTimeout,
			Transport: &bearerTransport{token: opts.Token, base: http.DefaultTransport},
		},
		log: opts.Logger.With("component", "t3"),
	}
}

// bearerTransport adds the MCP bearer token. The token never reaches logs.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

// errUnauthorized is a token T3 refuses: expired, revoked or wrong.
var errUnauthorized = errors.New("t3 rejected the MCP token (HTTP 401)")

func (t *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)

	resp, err := t.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		// The MCP SDK reports a 401 as text only; an error keeps it
		// recognisable.
		resp.Body.Close()
		return nil, errUnauthorized
	}

	return resp, err
}

// Connect opens the MCP session and checks the grant exposes the tools the
// adapter needs.
func (c *Client) Connect(ctx context.Context) error {
	session, err := c.sessionFor(ctx)
	if err != nil {
		return portError(err)
	}

	available := map[string]bool{}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return portError(fmt.Errorf("list t3 tools: %w", err))
		}
		available[tool.Name] = true
	}

	var missing []string
	for _, name := range requiredTools {
		if !available[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("t3 grant is missing tools: %s", strings.Join(missing, ", "))
	}

	return nil
}

// Close closes the MCP session.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.session == nil {
		return nil
	}

	err := c.session.Close()
	c.session = nil

	return err
}

func (c *Client) sessionFor(ctx context.Context) (*mcp.ClientSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.session != nil {
		return c.session, nil
	}

	transport := &mcp.StreamableClientTransport{
		Endpoint:   c.opts.URL,
		HTTPClient: c.httpClient,
		// The adapter only makes requests; it needs no server-initiated stream.
		DisableStandaloneSSE: true,
		MaxRetries:           2,
	}

	session, err := c.mcpClient.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to t3 mcp: %w", err)
	}

	c.log.Info("Connected to T3 MCP", "url", c.opts.URL)
	c.session = session

	return session, nil
}

func (c *Client) dropSession(session *mcp.ClientSession) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.session == session {
		session.Close()
		c.session = nil
	}
}

// ToolError is a tool-level failure reported by T3.
type ToolError struct {
	Tool    string
	Message string
}

func (e *ToolError) Error() string {
	return fmt.Sprintf("t3 tool %s failed: %s", e.Tool, e.Message)
}

// portError gives an error its core.T3Error kind.
func portError(err error) error {
	var toolErr *ToolError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errUnauthorized):
		return &core.T3Error{Kind: core.T3Unauthorized, Err: err}
	case errors.As(err, &toolErr):
		return &core.T3Error{Kind: core.T3Rejected, Err: err}
	default:
		return &core.T3Error{Kind: core.T3Unavailable, Err: err}
	}
}

// call invokes a tool and decodes its JSON result into out. Its errors are
// *core.T3Error.
func (c *Client) call(ctx context.Context, tool string, args map[string]any, out any) error {
	return portError(c.callTool(ctx, tool, args, out))
}

// callTool makes the call. A transport failure drops the session and retries
// once on a fresh one; every call the adapter makes is idempotent (reads, or
// launches and sends with a clientRequestId).
func (c *Client) callTool(ctx context.Context, tool string, args map[string]any, out any) error {
	var lastErr error

	for attempt := 0; attempt < 2; attempt++ {
		session, err := c.sessionFor(ctx)
		if err != nil {
			return err
		}

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			// A fresh session would be refused the same token.
			if ctx.Err() != nil || errors.Is(err, errUnauthorized) {
				return err
			}
			c.log.Warn("T3 call failed, reconnecting", "tool", tool, "error", err)
			c.dropSession(session)
			lastErr = err
			continue
		}

		if res.IsError {
			return &ToolError{Tool: tool, Message: resultText(res)}
		}

		raw, err := resultJSON(res)
		if err != nil {
			return err
		}
		c.log.Log(ctx, LevelTrace, "T3 tool result", "tool", tool, "result", truncate(string(raw), 4000))

		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode t3 %s result: %w", tool, err)
		}

		return nil
	}

	return fmt.Errorf("t3 tool %s: %w", tool, lastErr)
}

func resultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}

	return strings.Join(parts, "\n")
}

// resultJSON prefers structured content and falls back to JSON text content,
// which is what T3 returns today.
func resultJSON(res *mcp.CallToolResult) ([]byte, error) {
	if res.StructuredContent != nil {
		return json.Marshal(res.StructuredContent)
	}

	return []byte(resultText(res)), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "…"
}

func (c *Client) withEnvironment(args map[string]any, envID string) map[string]any {
	if envID == "" {
		envID = c.opts.EnvironmentID
	}
	if envID != "" {
		args["environmentId"] = envID
	}

	return args
}

type launchResult struct {
	ThreadID      string `json:"threadId"`
	EnvironmentID string `json:"environmentId"`
	Link          string `json:"link"`
}

// T3 links name the environment: https://app.t3.codes/threads/<env>/<thread>
// or t3-thread://v2/<env>/<thread>.
var linkPattern = regexp.MustCompile(`(?:t3-thread://v2|/threads)/([^/)\s]+)/([^/)\s]+)`)

// LaunchIdle creates a thread with no initial message.
func (c *Client) LaunchIdle(ctx context.Context, req core.LaunchRequest) (core.ThreadRef, error) {
	args := map[string]any{
		"projectId":       c.opts.ProjectID,
		"title":           req.Title,
		"clientRequestId": req.ClientRequestID,
		"runtimeMode":     c.opts.RuntimeMode,
	}
	if m := c.opts.Model; m != nil {
		selection := map[string]any{"model": m.Model}
		if m.Provider != "" {
			selection["provider"] = m.Provider
		}
		if m.InstanceID != "" {
			selection["instanceId"] = m.InstanceID
		}
		// T3 takes options as a list of {id, value}.
		if len(m.Options) > 0 {
			options := make([]map[string]any, 0, len(m.Options))
			for _, id := range slices.Sorted(maps.Keys(m.Options)) {
				options = append(options, map[string]any{"id": id, "value": m.Options[id]})
			}
			selection["options"] = options
		}
		args["modelSelection"] = selection
	}

	var out launchResult
	if err := c.call(ctx, "t3_thread_launch", c.withEnvironment(args, ""), &out); err != nil {
		return core.ThreadRef{}, err
	}
	if out.ThreadID == "" {
		return core.ThreadRef{}, portError(errors.New("t3_thread_launch returned no threadId"))
	}

	ref := core.ThreadRef{ThreadID: out.ThreadID, EnvironmentID: out.EnvironmentID}
	if ref.EnvironmentID == "" {
		if m := linkPattern.FindStringSubmatch(out.Link); m != nil {
			ref.EnvironmentID = m[1]
		}
	}
	if ref.EnvironmentID == "" {
		ref.EnvironmentID = c.opts.EnvironmentID
	}

	return ref, nil
}

type sendResult struct {
	RunID string `json:"runId"`
}

// sendModes are T3's names for the send modes.
var sendModes = map[core.SendMode]string{core.SendAuto: "auto"}

// Send forwards a message to the thread.
func (c *Client) Send(ctx context.Context, thread core.ThreadRef, req core.SendRequest) (core.SendResult, error) {
	mode, ok := sendModes[req.Mode]
	if !ok {
		return core.SendResult{}, &core.T3Error{Kind: core.T3Rejected, Err: fmt.Errorf("no T3 send mode for %v", req.Mode)}
	}

	args := map[string]any{
		"threadId":        thread.ThreadID,
		"message":         req.Message,
		"mode":            mode,
		"clientRequestId": req.ClientRequestID,
	}

	var out sendResult
	if err := c.call(ctx, "t3_thread_send", c.withEnvironment(args, thread.EnvironmentID), &out); err != nil {
		return core.SendResult{}, err
	}

	return core.SendResult{RunID: out.RunID}, nil
}

// wireRead is a t3_thread_read result in the activity view.
type wireRead struct {
	Thread     wireThread `json:"thread"`
	RecentRuns []wireRun  `json:"recentRuns"`
	Items      []wireItem `json:"items"`
	HasMore    bool       `json:"hasMore"`
}

type wireThread struct {
	Status              string `json:"status"`
	ActiveRunID         string `json:"activeRunId"`
	PendingRequestCount int    `json:"pendingRequestCount"`
}

type wireRun struct {
	RunID  string `json:"runId"`
	Status string `json:"status"`
}

type wireItem struct {
	Position       int64  `json:"position"`
	ItemID         string `json:"itemId"`
	RunID          string `json:"runId"`
	Type           string `json:"type"`
	Status         string `json:"status"`
	Text           string `json:"text"`
	TextTruncated  bool   `json:"textTruncated"`
	NextTextOffset *int   `json:"nextTextOffset"`
}

// ReadActivity reads one page of activity after the cursor, oldest first.
// Truncated items that may be replies are read in full first; one that can't
// be stays truncated, which holds the cursor.
func (c *Client) ReadActivity(ctx context.Context, thread core.ThreadRef, after core.Cursor) (core.Activity, error) {
	args := map[string]any{
		"threadId":        thread.ThreadID,
		"view":            "activity",
		"afterPosition":   int64(after),
		"limit":           readLimit,
		"maxCharsPerItem": readMaxChars,
		"runLimit":        readRunLimit,
	}

	var read wireRead
	if err := c.call(ctx, "t3_thread_read", c.withEnvironment(args, thread.EnvironmentID), &read); err != nil {
		return core.Activity{}, err
	}

	c.fillTruncated(ctx, thread, read.Items)
	scan := c.rule.scan(read.Items, read.RecentRuns, int64(after))

	for _, e := range scan.Errors {
		c.log.Error("T3 run reported an error", "thread", thread.ThreadID, "run", e.RunID, "item", e.ItemID, "detail", e.Text)
	}

	// Empty reads, which most background polls are, are not logged.
	if len(read.Items) > 0 {
		c.log.Debug("Read T3 activity", "thread", thread.ThreadID, "items", len(read.Items),
			"replies", len(scan.Replies), "status", read.Thread.Status)
	}

	return core.Activity{
		Phase:   phase(read.Thread, read.RecentRuns),
		Runs:    domainRuns(read.RecentRuns),
		Replies: scan.Replies,
		Cursor:  core.Cursor(scan.Cursor),
		More:    read.HasMore && !scan.Blocked && scan.Cursor != int64(after),
	}, nil
}

// fillTruncated reads the full text of truncated items that may be replies.
func (c *Client) fillTruncated(ctx context.Context, thread core.ThreadRef, items []wireItem) {
	for i, it := range items {
		if !c.rule.needsFullText(it) || it.NextTextOffset == nil {
			continue
		}

		text, offset := it.Text, *it.NextTextOffset
		complete := false

		for range 50 {
			chunk, err := c.readItemText(ctx, thread, it.ItemID, offset)
			if err != nil {
				c.log.Warn("Failed to read truncated item", "item", it.ItemID, "error", err)
				break
			}
			text += chunk.Text
			if !chunk.TextTruncated || chunk.NextTextOffset == nil {
				complete = true
				break
			}
			offset = *chunk.NextTextOffset
		}

		if complete {
			items[i].Text = text
			items[i].TextTruncated = false
			items[i].NextTextOffset = nil
		}
	}
}

// readItemText reads an item's text from the given offset.
func (c *Client) readItemText(ctx context.Context, thread core.ThreadRef, itemID string, offset int) (wireItem, error) {
	args := map[string]any{
		"threadId":        thread.ThreadID,
		"view":            "activity",
		"itemId":          itemID,
		"textOffset":      offset,
		"maxCharsPerItem": readMaxChars,
	}

	var read wireRead
	if err := c.call(ctx, "t3_thread_read", c.withEnvironment(args, thread.EnvironmentID), &read); err != nil {
		return wireItem{}, err
	}

	for _, it := range read.Items {
		if it.ItemID == itemID {
			return it, nil
		}
	}

	return wireItem{}, fmt.Errorf("t3_thread_read returned no item %s", itemID)
}
