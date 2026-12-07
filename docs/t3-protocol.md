# T3 and Slack protocol

How the responder talks to T3 and Slack, and how the real services behave. This is the one place
for observed T3 behaviour; the fakes in `fakes/` follow it. Getting and renewing the token is in
[t3-mcp-auth.md](t3-mcp-auth.md).

The responder owns the Slack destination and bot token. It reads completed reply tool activity
from T3 and posts it to the originating Slack thread. [T3 project setup](t3-project.md) has the
reply tool and project prompt.

The T3 behaviour below holds for T3 Code 0.1.10. After a T3 upgrade, check what the responder
relies on against the new version, then update this line.

## MCP connection

POST MCP JSON-RPC to `/mcp` with `Authorization: Bearer <token>`, `Content-Type: application/json`,
and `Accept: application/json, text/event-stream`. Call `initialize`, send
`notifications/initialized`, then call `tools/list`. Echo the negotiated `MCP-Protocol-Version`
and any returned `Mcp-Session-Id` on later requests. Handle JSON and SSE responses. The Go MCP
SDK does all of this. T3 documents its tools in
[the T3 MCP interface](https://github.com/pingdotgg/t3code/blob/main/docs/orchestration-v2/orchestrator-mcp-server.md).

- Tool results come back as JSON text content. The client also accepts `structuredContent`.
- The grant must expose `t3_thread_launch`, `t3_thread_send` and `t3_thread_read`; the responder
  checks this at startup.
- The installed `t3 thread start` requires a message, so idle threads are created over MCP.

## Launch and send

- **`t3_thread_launch`** takes the project ID, a title, the provider and model, the runtime mode
  and a `clientRequestId`, and no initial message. It returns `threadId` (`mcp:launch:<hash>`),
  `projectId`, `modelSelection`, and `runId` and `status` as null. It has no `environmentId`; the
  environment is the first path segment of `link` (`https://app.t3.codes/threads/<environment>/<thread>`).
- **`t3_thread_send`** returns `threadId`, `runId` (`run:thread:<thread>:ordinal:<n>`),
  `status: "starting"`, `delivery: "started"`, `link`, and a `messageId` that embeds the grant's
  client ID and the `clientRequestId`.
- **Sends deduplicate.** The same send repeated with the same `clientRequestId` and token returns
  the same `messageId` and leaves one message in the thread. Because the `messageId` embeds the
  client ID, a send retried across a token renewal may reach T3 twice; checking that is a
  [TODO.md](../TODO.md) item.
- **`mode: auto`** steers a running turn and starts a turn on an idle thread. **`queue`** waits for
  the turn to end, so a later `auto` send overtakes it. The responder sends everything with `auto`
  ([ARCHITECTURE.md](../ARCHITECTURE.md#inbound-flow)).

## Reading activity

`t3_thread_read` with `view: "activity"` returns `thread` (`status`, `activeRunId`, `latestRunId`,
`pendingRequestCount`, `settled`, …), `recentRuns` (newest first), `items`, `nextPosition`,
`hasMore` and `earlierPosition`.

- `nextPosition` is the position of the last returned item, so it is passed back as
  `afterPosition`.
- Items carry `position`, `itemId`, `runId`, `type`, `status`, `text`, `textTruncated` and
  `nextTextOffset`.
- A read with neither `afterPosition` nor `beforePosition` starts at the oldest item, despite the
  tool's description. `beforePosition` set past the last item returns the newest page;
  `earlierPosition` then pages backwards.
- A completed `dynamic_tool` item is readable while its run is still `running`, for Pi as well,
  so the acknowledgement reaches Slack during the turn and no host-side Pi event relay is needed.
- A `dynamic_tool` item's `text` is pretty-printed JSON: `{"toolName", "input", "output"}`. For
  Claude, `output` is `{"content": ...}`. For Pi, it is a plain string.
- Pi's `reply_in_slack_thread` item has `type: "dynamic_tool"`, `title: "reply_in_slack_thread"`
  and `"output": "Message emitted for forwarding."`.
- Pi's `read` tool returns images as image content, so its item's text holds the base64 image
  after `"toolName": "read"`.

- A failed `dynamic_tool` or `command_execution` item (such as `grep` finding nothing or an MCP
  call returning an error) stays at the item level; the agent handles it and the run completes.
  A turn-ending provider or runtime failure emits an item with `type: "error"` and
  `status: "failed"`, and ends the run and thread in `failed`. Stopping a run mid-retry emits
  `type: "error"` with `status: "interrupted"`, and ends the run and thread in `interrupted`.

## T3 states

Threads and runs share the same status names in T3; `internal/t3` maps them to the responder's
`core.ThreadPhase` and `core.RunState`. There is no `error` status on a thread or run — `error`
appears only on activity items (`type: "error"` or a failed tool's `status: "error"`).

| Status | Thread phase | Run state | Meaning |
| --- | --- | --- | --- |
| `idle` | `PhaseIdle` | — | New thread with no runs yet |
| `preparing`, `queued`, `starting`, `running` | `PhaseLive` | `RunLive` | Run in progress or about to start |
| `waiting` | `PhaseWaiting` | `RunLive` | Thread awaits background work after its run ends |
| `completed` | `PhaseIdle` | `RunDone` | Run finished normally |
| `interrupted`, `cancelled`, `rolled_back` | `PhaseIdle` | `RunDone` | Run stopped or rolled back (for example, by a maintainer in T3) |
| `failed` | `PhaseIdle` | `RunFailed` | Run crashed (for example, an expired provider token or upstream 500) |

Any non-empty `activeRunId`, positive `pendingRequestCount`, or non-terminal run in `recentRuns`
also keeps the thread in `PhaseLive`.

Item statuses after which a `dynamic_tool` item will not change: `completed`, `failed`, `error`,
`cancelled`, `canceled`, `declined`, `interrupted`, `rejected`. Any other item status holds the
activity cursor until the item resolves or its run reaches a terminal status.

## Finding replies

1. Read activity incrementally from the saved `afterPosition`. A reply is a `dynamic_tool` item
   with `status: "completed"`, `toolName` equal to `t3.reply_tool`, a nonblank `input.message`, and
   the output `t3.reply_output`. Read truncated text in full before parsing or acknowledging the
   item. Ordinary assistant messages, failed tools and other tools are not delivered; an item
   for another tool, such as Pi's `read`, is skipped without reading it whole.
2. Key a reply by **`(t3_environment_id, t3_thread_id, item_id)`**, and persist it together with
   the cursor. `position` is the read cursor and `itemId` recognises a replay. Two separate tool
   calls with identical text are two replies.
3. Keep unresolved tool items eligible for reread: don't commit a cursor past them. An in-flight
   tool item is assumed to have a status other than `completed` and to complete later at the
   same position; confirming that is a [TODO.md](../TODO.md) item.

[ARCHITECTURE.md](../ARCHITECTURE.md#outbound-flow) describes how the delivery worker posts the
replies, honours `Retry-After` and reconciles an uncertain post.

## Polling a run

T3 does not notify the responder. Start polling when `t3_thread_send` returns, and track its
`runId` so an early read that shows the previous run as completed doesn't stop polling before the
new run starts. Read often while a run is live, to pick up the acknowledgement, less often while
it is quiet, and less often again while the thread waits for input. Return to fast polling when a
Slack follow-up arrives.

Keep polling while the expected run is queued, preparing, starting or running, or the thread has
an active run or pending requests. If awaited background work leaves the thread `waiting` after
its run ends, keep polling at the slower cadence. The run is over when the expected run is
terminal, `activeRunId` is null, `pendingRequestCount` is zero, and the thread reports no live or
waiting work. Drain the remaining activity pages, and keep the last durable cursor if an empty
page returns no next position.

- A new thread can report `idle`. A thread that finished a run can report `completed` while ready
  for another message. The `settled` flag only controls sidebar placement.

The README describes the configured cadence, why idle threads are read too, and what it costs.

## Attachment tools

The responder doesn't use them: shared files go through a mounted folder instead
([ADR 0001](adr/0001-shared-files-in-the-agent-sandbox.md)).

- **Upload.** `t3_attachment_prepare_upload({upload: {type, name, mimeType, sizeBytes}})` returns
  `attachmentId` (`pending-<uuid>`), `relativeUrl` (`/api/attachments/upload/<claims>.<signature>`),
  `expiresAt` (10 minutes) and `uploadUrl`, the relative URL on the origin of the MCP request.
  POST the exact bytes there. The signed URL needs no bearer token; T3 answers 204, also for an
  identical repeat. `Content-Length` must match `sizeBytes`. Images may be 10 MB each and 80 MB in
  all; a send takes at most 8 attachments.
- **Send.** `t3_thread_send_attachments({threadId, message, attachments: [{type, id, name,
  mimeType, sizeBytes}]})` returns `threadId`, `messageId` (`mcp:<uuid>`), `runId` and `status`.
  It has no `environmentId`, no `mode` and no `clientRequestId`. T3 sends it with `mode: auto`.
  The activity item is a `user_message` with `createdBy: "agent"`, `creationSource: "mcp"`, and
  the message as its text.
- **No retry key.** Sending copies the pending upload into the thread, so a repeated call posts
  the message again. The MCP SDK never re-posts a request itself; `MaxRetries` only resumes SSE
  streams.
- **What Pi sees.** For every attachment T3 appends
  `[Attached <type> "<name>" is saved at: <host path>]` to the message, where `<type>` is `image`
  or `file`, plus ` (text extracted to: <path>)` inside the brackets for the documents whose text
  it extracts, such as docx and xlsx. It passes images as base64 image input as well. When the
  agent's sandbox omits the T3 attachments directory, a `file` attachment reaches the agent
  as a path it can't open.

## Slack channel kinds

`conversations.info` returns every kind flag, true or false: `is_channel`, `is_group`, `is_im`,
`is_mpim`, `is_private`, `is_shared`, `is_ext_shared`, `is_org_shared` and
`is_pending_ext_shared`. A private channel has `is_channel: true`, `is_group: false` and
`is_private: true`.

`channels.all` leaves out a channel with `is_im` or `is_mpim`, and one shared with another
organisation: `is_ext_shared` or `is_pending_ext_shared`, or `is_shared` without
`is_org_shared`. Slack's docs give a Slack Connect channel `is_shared` and `is_ext_shared`.

## Slack replies

A reply goes out with [`chat.postMessage`](https://docs.slack.dev/reference/methods/chat.postMessage/)
as a `markdown` block, with the same Markdown in `text`. In the block, links, bold, italics,
strikethrough, inline and fenced code, nested lists, quotes, tables and `<@U…>` mentions render;
literal `<`, `>`, `&` and `*` stay as typed; every heading level becomes the same header. Message
metadata is kept.

The responder tags new replies with the `slack_responder_delivery` event type and a
`delivery_key` in the metadata payload. To reconcile an uncertain post, it requests the
thread through `conversations.replies` with `include_all_metadata=true`. A match is a reply
from the authenticated bot with the expected key. Slack supplies the author as `bot_id` or
`user`, and the startup `auth.test` call supplies the corresponding identities. The match
uses the author and key so replies with an older event type are still found during an upgrade.

Slack documents a limit of 12,000 characters for a `markdown` block, and the responder sends a
longer reply as `text` only (`markdownBlockLimit` in `internal/slackio`). Posting a reply near the
limit is a [TODO.md](../TODO.md) item.

## Slack thread status

[`assistant.threads.setStatus`](https://docs.slack.dev/reference/methods/assistant.threads.setStatus)
(`channel_id`, `thread_ts`, `status`) sets a status on a thread. Slack names the method for AI
assistant threads, but it also works in a channel thread with the bot token's `chat:write`.

Slack passes the method through to its newer agent sessions
([migration guide](https://docs.slack.dev/ai/migrating-to-agent-messaging)): a non-empty `status`
sets the thread's session to `processing`, and an empty one sets it to `active`. The text itself
is not shown. In a channel, Slack shows "<bot> is working" under the thread's parent message,
whatever the text, so a status can say only that the bot is working. Sessions take fixed states,
and [`agents.sessions.setStatus`](https://docs.slack.dev/reference/methods/agents.sessions.setstatus)
takes no custom text either.

`assistant.threads.setStatus`'s page says the status goes when the bot posts in the thread, and
two minutes after it is set if the bot posts nothing. The migration guide says a session's status
stays when the bot posts, and that `processing` turns to `active` after one hour. Which of these
holds for a status set through the old method is a [TODO.md](../TODO.md) item. The responder
clears the status when the run ends and keeps setting it while the run is live, so it is right
either way, unless the responder stops mid-turn: then the status may stay for up to an hour.

## Slack notes only one user sees

[`chat.postEphemeral`](https://docs.slack.dev/reference/methods/chat.postEphemeral) (`channel`,
`user`, `text`, optional `thread_ts`) posts a message that only that user sees, with the bot
token's `chat:write`. Slack documents that a thread shows one only if the thread already has
replies, so a note about a mention that starts a thread goes in the channel. The user must be in
the channel (`user_not_in_channel` otherwise) and active in Slack. Slack doesn't store the
message: it is gone after a reload, and `chat.update` can't change it.
