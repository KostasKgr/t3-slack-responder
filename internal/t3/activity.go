package t3

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"app/internal/core"
)

// What T3's activity view means for the responder: which items are the
// agent's replies, how far the cursor may advance, and the thread's phase.
// The rules are in docs/t3-protocol.md.

// Thread statuses with a run in progress.
var liveThreadStatuses = map[string]bool{
	"preparing": true,
	"queued":    true,
	"starting":  true,
	"running":   true,
}

// Run statuses after which a run produces no further activity.
var terminalRunStatuses = map[string]bool{
	"completed":   true,
	"interrupted": true,
	"failed":      true,
	"cancelled":   true,
	"rolled_back": true,
}

// Tool item statuses after which the item will not change.
var terminalItemStatuses = map[string]bool{
	"completed":   true,
	"failed":      true,
	"error":       true,
	"cancelled":   true,
	"canceled":    true,
	"declined":    true,
	"interrupted": true,
	"rejected":    true,
}

// phase reads the thread state and its recent runs.
func phase(th wireThread, runs []wireRun) core.ThreadPhase {
	if th.ActiveRunID != "" || th.PendingRequestCount > 0 || liveThreadStatuses[th.Status] {
		return core.PhaseLive
	}
	for _, r := range runs {
		if !terminalRunStatuses[r.Status] {
			return core.PhaseLive
		}
	}
	if th.Status == "waiting" {
		return core.PhaseWaiting
	}

	return core.PhaseIdle
}

func domainRuns(runs []wireRun) []core.Run {
	out := make([]core.Run, 0, len(runs))
	for _, r := range runs {
		out = append(out, core.Run{ID: r.RunID, State: runState(r.Status)})
	}

	return out
}

func runState(status string) core.RunState {
	switch {
	case status == "failed":
		return core.RunFailed
	case terminalRunStatuses[status]:
		return core.RunDone
	default:
		return core.RunLive
	}
}

// runError is a failed error item observed in a page of activity.
type runError struct {
	RunID  string
	ItemID string
	Text   string
}

// replyRule identifies the agent's reply tool calls in T3 activity.
type replyRule struct {
	ToolName      string
	SuccessOutput string
}

// scanResult is what one activity page yields.
type scanResult struct {
	Replies []core.AgentReply
	Errors  []runError
	// Cursor is the highest position up to which every item is resolved.
	Cursor int64
	// Blocked reports that an unresolved item holds the cursor back.
	Blocked bool
}

var toolNamePattern = regexp.MustCompile(`"toolName"\s*:\s*"([^"]*)"`)

// needsFullText reports whether a truncated item could be a reply, so its full
// text must be read before scanning.
func (r replyRule) needsFullText(it wireItem) bool {
	return it.Type == "dynamic_tool" && it.TextTruncated && it.Status == "completed" && r.mayBeReply(it.Text)
}

// mayBeReply looks at the tool name in a (possibly truncated) item text.
func (r replyRule) mayBeReply(text string) bool {
	m := toolNamePattern.FindStringSubmatch(text)

	return m == nil || m[1] == r.ToolName
}

// scan finds replies in a page and computes how far the cursor may advance.
//
// A tool item still in flight, or a reply whose text is truncated, holds the
// cursor so the item is read again; replies after it are still returned and
// deduplicated later by item ID. An in-flight item of a finished run is
// treated as resolved, since it can no longer complete.
func (r replyRule) scan(items []wireItem, runs []wireRun, after int64) scanResult {
	terminalRuns := map[string]bool{}
	for _, run := range runs {
		if terminalRunStatuses[run.Status] {
			terminalRuns[run.RunID] = true
		}
	}

	items = append([]wireItem(nil), items...)
	sort.Slice(items, func(i, j int) bool { return items[i].Position < items[j].Position })

	res := scanResult{Cursor: after}

	for _, it := range items {
		if it.Position <= after {
			continue
		}

		resolved := true

		if it.Type == "error" && it.Status == "failed" {
			res.Errors = append(res.Errors, runError{RunID: it.RunID, ItemID: it.ItemID, Text: strings.TrimSpace(it.Text)})
		}

		if it.Type == "dynamic_tool" {
			switch {
			case it.Status == "completed" && it.TextTruncated:
				resolved = !r.mayBeReply(it.Text)
			case it.Status == "completed":
				if msg, ok := r.reply(it.Text); ok {
					res.Replies = append(res.Replies, core.AgentReply{ItemID: it.ItemID, Message: msg})
				}
			case terminalItemStatuses[it.Status], terminalRuns[it.RunID]:
			default:
				resolved = false
			}
		}

		if !resolved {
			res.Blocked = true
		}
		if !res.Blocked {
			res.Cursor = it.Position
		}
	}

	return res
}

// reply decodes a completed dynamic_tool item text and returns the message
// when it is a successful reply tool call.
func (r replyRule) reply(text string) (string, bool) {
	var payload struct {
		ToolName string `json:"toolName"`
		Input    struct {
			Message string `json:"message"`
		} `json:"input"`
		Output json.RawMessage `json:"output"`
	}

	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return "", false
	}
	if payload.ToolName != r.ToolName || strings.TrimSpace(payload.Input.Message) == "" {
		return "", false
	}
	if r.SuccessOutput != "" && strings.TrimSpace(outputText(payload.Output)) != r.SuccessOutput {
		return "", false
	}

	return payload.Input.Message, true
}

// outputText flattens the tool output, which T3 renders as a string, as
// {"content": "..."} or as MCP-style content blocks.
func outputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}

	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		return joinBlocks(blocks)
	}

	var obj struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &obj) == nil && len(obj.Content) > 0 {
		return outputText(obj.Content)
	}

	return ""
}

func joinBlocks(blocks []struct {
	Text string `json:"text"`
}) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, b.Text)
	}

	return strings.Join(parts, "")
}
