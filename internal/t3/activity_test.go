package t3

import (
	"testing"

	"app/internal/core"
)

var rule = replyRule{ToolName: "reply_in_slack_thread", SuccessOutput: "Message emitted for forwarding."}

// Item text as T3 renders a dynamic_tool item.
const replyText = `{
  "toolName": "reply_in_slack_thread",
  "input": {
    "message": "Looking at pipeline 123"
  },
  "output": {
    "content": "Message emitted for forwarding."
  }
}`

func TestReply(t *testing.T) {
	tests := map[string]struct {
		text string
		want string
		ok   bool
	}{
		"reply":          {replyText, "Looking at pipeline 123", true},
		"content blocks": {`{"toolName":"reply_in_slack_thread","input":{"message":"hi"},"output":{"content":[{"type":"text","text":"Message emitted for forwarding."}]}}`, "hi", true},
		"string output":  {`{"toolName":"reply_in_slack_thread","input":{"message":"hi"},"output":"Message emitted for forwarding."}`, "hi", true},
		"other tool":     {`{"toolName":"mcp__gitlab__search","input":{"message":"hi"},"output":{"content":"Message emitted for forwarding."}}`, "", false},
		"blank message":  {`{"toolName":"reply_in_slack_thread","input":{"message":"  "},"output":{"content":"Message emitted for forwarding."}}`, "", false},
		"failed output":  {`{"toolName":"reply_in_slack_thread","input":{"message":"hi"},"output":{"content":"Error: thread closed"}}`, "", false},
		"no output":      {`{"toolName":"reply_in_slack_thread","input":{"message":"hi"}}`, "", false},
		"malformed":      {`{"toolName":"reply_in_slack_thread","input":`, "", false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := rule.reply(tt.text)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("reply() = %q, %v; want %q, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func item(pos int64, typ, status, text string) wireItem {
	return wireItem{Position: pos, ItemID: "item-" + string(rune('a'+pos)), RunID: "run-1", Type: typ, Status: status, Text: text}
}

func TestScanAdvancesPastResolvedItems(t *testing.T) {
	items := []wireItem{
		item(3, "user_message", "completed", "hello"),
		item(4, "dynamic_tool", "completed", replyText),
		item(5, "assistant_message", "completed", "done"),
		item(6, "dynamic_tool", "failed", `{"toolName":"reply_in_slack_thread"}`),
	}

	res := rule.scan(items, nil, 2)
	if res.Blocked || res.Cursor != 6 || len(res.Replies) != 1 || res.Replies[0].ItemID != "item-e" {
		t.Fatalf("scan = %+v", res)
	}
}

func TestScanHoldsCursorBeforeInFlightTool(t *testing.T) {
	runs := []wireRun{{RunID: "run-1", Status: "running"}}
	items := []wireItem{
		item(1, "user_message", "completed", "hello"),
		item(2, "dynamic_tool", "in_progress", `{"toolName":"reply_in_slack_thread","input":{"message":"ack"}}`),
		item(3, "dynamic_tool", "completed", replyText),
	}

	res := rule.scan(items, runs, -1)
	if !res.Blocked || res.Cursor != 1 || len(res.Replies) != 1 {
		t.Fatalf("scan = %+v", res)
	}

	// Once the run ends, the stuck item can no longer complete.
	runs[0].Status = "interrupted"
	if res := rule.scan(items, runs, -1); res.Blocked || res.Cursor != 3 {
		t.Fatalf("scan after run end = %+v", res)
	}
}

func TestScanHoldsCursorBeforeTruncatedReply(t *testing.T) {
	truncated := item(1, "dynamic_tool", "completed", replyText[:60])
	truncated.TextTruncated = true
	other := item(2, "dynamic_tool", "completed", `{"toolName": "mcp__gitlab__get_pipeline", "input": {`)
	other.TextTruncated = true

	if !rule.needsFullText(truncated) || rule.needsFullText(other) {
		t.Fatal("needsFullText mismatch")
	}

	res := rule.scan([]wireItem{other, truncated}, nil, -1)
	if !res.Blocked || res.Cursor != -1 {
		t.Fatalf("scan = %+v", res)
	}

	res = rule.scan([]wireItem{other}, nil, -1)
	if res.Blocked || res.Cursor != 2 {
		t.Fatalf("truncated non-reply should not block: %+v", res)
	}
}

func TestPhase(t *testing.T) {
	done := []wireRun{{RunID: "r1", Status: "completed"}}

	tests := map[string]struct {
		thread wireThread
		runs   []wireRun
		want   core.ThreadPhase
	}{
		"new thread":                    {wireThread{Status: "idle"}, nil, core.PhaseIdle},
		"run completed":                 {wireThread{Status: "completed"}, done, core.PhaseIdle},
		"active run":                    {wireThread{Status: "completed", ActiveRunID: "r2"}, done, core.PhaseLive},
		"pending request":               {wireThread{Status: "completed", PendingRequestCount: 1}, done, core.PhaseLive},
		"preparing":                     {wireThread{Status: "preparing"}, nil, core.PhaseLive},
		"queued":                        {wireThread{Status: "queued"}, nil, core.PhaseLive},
		"starting":                      {wireThread{Status: "starting"}, nil, core.PhaseLive},
		"running":                       {wireThread{Status: "running"}, nil, core.PhaseLive},
		"run not over, thread idle":     {wireThread{Status: "completed"}, []wireRun{{RunID: "r2", Status: "running"}}, core.PhaseLive},
		"waiting after the run":         {wireThread{Status: "waiting"}, done, core.PhaseWaiting},
		"waiting with a run live":       {wireThread{Status: "waiting", ActiveRunID: "r2"}, done, core.PhaseLive},
		"every terminal run status":     {wireThread{Status: "completed"}, []wireRun{{Status: "completed"}, {Status: "interrupted"}, {Status: "failed"}, {Status: "cancelled"}, {Status: "rolled_back"}}, core.PhaseIdle},
		"unknown status, runs all over": {wireThread{Status: "archived"}, done, core.PhaseIdle},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := phase(tt.thread, tt.runs); got != tt.want {
				t.Fatalf("phase() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunState(t *testing.T) {
	tests := map[string]core.RunState{
		"preparing":   core.RunLive,
		"queued":      core.RunLive,
		"starting":    core.RunLive,
		"running":     core.RunLive,
		"waiting":     core.RunLive,
		"completed":   core.RunDone,
		"interrupted": core.RunDone,
		"cancelled":   core.RunDone,
		"rolled_back": core.RunDone,
		"failed":      core.RunFailed,
	}

	for status, want := range tests {
		t.Run(status, func(t *testing.T) {
			if got := runState(status); got != want {
				t.Fatalf("runState(%q) = %v, want %v", status, got, want)
			}
		})
	}
}

func TestScanRecordsFailedRunErrorsOnly(t *testing.T) {
	items := []wireItem{
		item(1, "command_execution", "failed", "grep exited 1"),
		item(2, "dynamic_tool", "failed", `{"toolName":"mcp__gitlab__get_job"}`),
		item(3, "error", "interrupted", "Retry cancelled"),
		item(4, "error", "failed", "401 IDE token expired\n"),
	}

	res := rule.scan(items, nil, -1)
	if res.Blocked || res.Cursor != 4 || len(res.Replies) != 0 {
		t.Fatalf("scan = %+v", res)
	}
	want := []runError{{RunID: "run-1", ItemID: "item-e", Text: "401 IDE token expired"}}
	if len(res.Errors) != 1 || res.Errors[0] != want[0] {
		t.Fatalf("errors = %+v, want %+v", res.Errors, want)
	}
}
