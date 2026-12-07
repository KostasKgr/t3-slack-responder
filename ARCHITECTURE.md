# Slack responder architecture

How the responder is built, and the decisions behind it.
[docs/t3-protocol.md](docs/t3-protocol.md) has the T3 and Slack protocol rules: reading activity,
finding replies and when a run is over. [docs/t3-mcp-auth.md](docs/t3-mcp-auth.md) covers getting
the T3 MCP token. How it is tested is in [ADR 0003](docs/adr/0003-black-box-tests-first.md). Open
work is in [TODO.md](TODO.md).

## Overview

The responder is one binary and one process, built with ports and adapters. Both the T3 client
and the T3 fake use the official Go MCP SDK, so we don't write MCP transport code ourselves. The
core logic has no I/O, and Slack and T3 sit behind ports. The T3 port speaks the responder's
terms: T3's statuses, tool payloads and paging stay in the T3 adapter
([ADR 0004](docs/adr/0004-t3-port-in-the-responders-terms.md)).

T3 owns the conversation. The responder keeps only routing state, and that state is durable in
SQLite. [T3 project setup](docs/t3-project.md) explains where to put the agent prompt and reply
tool.

```mermaid
flowchart LR
  subgraph Slack
    SE[Socket Mode events]
    SW[Web API]
  end
  subgraph Adapter
    IN[Inbox<br/>persist → ack] --> RT[Router<br/>decision table]
    RT --> Q[Queue<br/>a slot per turn]
    Q --> CV[Conversations<br/>ensure T3 thread]
    CV --> EN[Enrichers]
    EN --> FMT[Envelope formatter]
    FMT --> SEND[T3 send]
    SEND -- wake + runId --> PS[Poll scheduler]
    PS --> AP[Agent replies<br/>decoded by the T3 adapter]
    AP --> DB[(SQLite)]
    DB --> DW[Delivery worker]
    PS --> ST[Thread status]
    DW --> ST
  end
  subgraph T3
    MCP[/mcp/]
  end
  SE --> IN
  SEND --> MCP
  PS --> MCP
  DW --> SW
  ST --> SW
  Q -- note on its place --> SW
  EN --> SW
```

Inbound and outbound share only two things: the store, and an in-process `Wake(thread, runID)`
call. Either side can restart or fail without the other losing data.

## Inbound flow

1. **Ingest.** The Socket Mode source normalises both `app_mention` and `message` events into one
   `InboundMessage`, keyed by `(team, channel, ts)`. It writes the message to the `inbox` table
   (the unique key deduplicates redeliveries) and then acks. Persisting before the ack means a
   crash cannot lose an event. SQLite commits easily fit inside Slack's 3-second ack window.
2. **Detect mentions from the text** (`<@BOT_USER_ID>`, with the bot ID taken from `auth.test` at
   startup), not from the event type. Slack sends both events for one mention message, in either
   order. If the event type decided, a `message` that arrived first would be routed as a
   non-mention and the `app_mention` would then be dropped as a duplicate.
3. **Serialise per conversation.** A keyed worker processes inbox rows one at a time for each
   conversation `(team, channel, root_ts)`, where `root_ts` is the message's `thread_ts`, or its
   own `ts` at the root. It runs different conversations concurrently. This keeps message order
   in T3 and serialises thread creation.
4. **Route.** A pure function, `core.Route`, applies this table:

   | Slack message | Mapped T3 thread? | Action |
   | --- | --- | --- |
   | Channel not allowed (`channels`), bot/own message, edit, delete | any | ignore |
   | Mention (root or reply) | no | create the thread → enrich (`OnThreadCreate` + `OnMessage`) → send `mode: auto` |
   | Mention | yes | enrich (`OnMessage`) → send `mode: auto` |
   | Reply without a mention, thread idle | yes | enrich (`OnMessage`) → send `mode: auto` |
   | Reply without a mention, run live, waited in line for this turn | yes | enrich (`OnMessage`) → send `mode: auto` |
   | Reply without a mention, run live | yes | **hold** in the inbox until the run ends or a mention follows |
   | Reply without a mention | no | ignore |

   Every send uses `auto`, so T3 applies the sends in the order the responder makes them, which
   is Slack order. Sending replies with T3's `queue` mode would let a later mention overtake them
   ([docs/t3-protocol.md](docs/t3-protocol.md#launch-and-send) has how the modes behave);
   `TestRepliesDuringATurnKeepSlackOrder` guards the order. The envelope carries
   `mentions_you="true|false"`, so the agent decides whether to answer a reply.

   A non-mention reply that arrives during a turn is held instead of interrupting it. When a
   mention follows, the held replies go out first, then the mention, all steered into the running
   turn in Slack order. When the turn ends, the poller wakes the inbox and the held replies start
   the next turn, through the queue like any other turn.
5. **Queue for a turn.** A send to a live run steers it. Any other send starts a turn, and a turn
   needs a slot: at most `queue.slots` runs are live at once across all threads, counting runs
   started in T3. With one slot the model stays on one thread until its turn ends
   ([ADR 0006](docs/adr/0006-one-turn-at-a-time.md)). `core.Admit` decides whether the
   conversation starts, waits in line, or is turned away because `queue.size` conversations
   already wait. The processor keeps the line and the slots:
   - **One place per conversation,** first come, first served. A conversation in line keeps
     collecting messages. When its turn comes they all go out in Slack order: the first starts
     the turn and the rest steer into it.
   - **Held replies of a turn that ended** join the back of the line, and start the next turn at
     once only if nobody waits.
   - **A slot frees** when the poller sees the run end, which wakes the inbox. A failed send gives
     up the slot and keeps the conversation's place; the conversations behind it go first until
     its retry is due.
   - **Whoever mentions the bot** in a conversation that waits is told its place, once, in a note
     only they see: in the thread when the mention is a reply, and in the channel, where Slack
     shows it, when the mention starts the thread
     ([docs/t3-protocol.md](docs/t3-protocol.md#slack-notes-only-one-user-sees)). Plain replies
     get no note. Nothing shows the line moving: Slack can't update the note, and the thread
     status says only that the bot is working
     ([ADR 0007](docs/adr/0007-place-in-line-in-a-note.md)).
   - **A restart keeps the line.** Each inbox row records when its conversation took its place,
     and no turn starts and no conversation takes a new place until the poller has read every
     recently active thread once, so it knows which runs are live.
   - **A full line** turns a mention away with one canned reply saying so. In a mapped
     conversation the message is parked: it stays in the inbox, with the messages after it, until
     a later mention starts a turn, which they go out with. An unmapped conversation's message is
     dropped, and the next mention in its Slack thread brings it in as an earlier message.
6. **Create a thread.** Launch an idle thread with
   `clientRequestId = slack:{team}:{channel}:{root_ts}`, persist the mapping, then send. Each
   send uses `clientRequestId = slack:{team}:{channel}:{ts}`, so a retry after a crash is
   idempotent.
7. **Side effects.** Add a 👀 reaction on a mention when it is sent, or when it takes its place in
   line, along with the note. If T3 can't be reached, post one canned "I couldn't pass this on"
   reply and leave the inbox row for retry. The row is given up on after `inbox.max_attempts`,
   except while T3 refuses the token: then it waits for the token to be renewed and the responder
   restarted.

## Enrichment and the envelope

The enrichers (`core.Enricher`) run in order and add structured fields to the `Envelope`. A
single formatter turns the envelope into text. Enrichers never write text directly.

| Enricher | Hook | Adds |
| --- | --- | --- |
| `ThreadBackfill` | create | When the first mention is a reply in an existing Slack thread, the earlier messages from `conversations.replies` |
| `Participants` | message | `users.info` profile (name, email, title, timezone) for the author and for any `<@U…>` in the text, plus the custom profile fields named in `slack.profile_fields` (`users.profile.get`, with field IDs from `team.profile.get`). Each profile is included only once per T3 thread (the `participants` table). Lookups are cached in memory with a TTL so they don't hit Slack rate limits |
| `MentionText` | message | Rewrites `<@U…>` to `@Display Name` in the body |
| `Files` | create, message | Creates the conversation's folder under `files.dir` before its first send. Downloads the files of the message and of its `earlier_messages` and saves each one there, up to the size limit in `internal/files`, for the agent to open at the same path in its sandbox. A text file is also previewed within `files.text_bytes` per message: small files whole, a long one as its first quarter and its end, cut at line breaks. Each file is best effort ([ADR 0001](docs/adr/0001-shared-files-in-the-agent-sandbox.md)) |

The channel's name and kind come from a cache in the inbound processor, not from an enricher.
[docs/slack-app.md](docs/slack-app.md#channels) says how soon it sees a renamed channel.

The formatter output is a contract with the [example agent prompt](examples/pi/project-prompt.md),
so a change to it ships with the matching prompt change. It is Markdown whose tag lines are
inline code, so the T3 apps show them, the mobile app included
([ADR 0002](docs/adr/0002-slack-envelope-visible-in-t3.md)). The responder's notes on
participants and files come first, then the `<slack>` envelope with what people wrote:

````text
`<participant id="U123" name="Jane Doe" full_name="Jane Doe" email="jane@…" title="SRE" tz="Europe/Athens" team="Platform Team"/>`
`<file message_ts="1763549000.000100" name="deploy.log" type="text/plain" size="128676"/>` [deploy.log](/var/lib/slack-responder/shared-files/90b0…a3a4/F1763…0-deploy.log)
`<file message_ts="1763550000.000100" name="shot.png" type="image/png" size="22636"/>`
![shot.png](/var/lib/slack-responder/shared-files/90b0…a3a4/F1763…0-shot.png)

`<slack author="Jane Doe" author_id="U123" channel="#platform-support" ts="1763550000.000100" mentions_you="true">`

`<earlier_messages>`
`<message author="Bob" author_id="U456" ts="1763549000.000100">`
the deploy job fails, log attached
`<file_preview name="deploy.log">`
```text
Running deployment on example-runner
[… 120676 bytes left out …]
ERROR: Job failed: exit code 1
```
`</file_preview>`
`</message>`
`</earlier_messages>`

@Slack Responder my pipeline is failing: https://ci.example.com/pipelines/123
`</slack>`
````

- **Participants** are introduced once per T3 thread. Custom profile fields follow `tz`, sorted
  by attribute, and only when they have a value; here `slack.profile_fields` is `{team: Team}`.
- **Files** get one line each, naming the message that shared them by `message_ts`. A saved
  image is embedded on the next line and any other saved file linked; a file that wasn't saved
  has no link.
- **Text file previews** sit inside their message in a code block whose fence is longer than any
  run of backticks in the preview.
- **Closing tags** (`</slack`, `</message`, `</earlier_messages`, `</file`, in any case) are
  escaped in message text and previews, and a backtick in an attribute value is written `&#96;`.
- **Blank lines** separate the notes, `<earlier_messages>` (one blank line between messages) and
  the new message. Nothing is indented, so pasted logs and code keep their whitespace. A message
  with no history sits right under the `<slack>` line.

## Outbound flow

- **Poll scheduler.** A single loop holds each mapped thread's poll state and limits how many
  reads run at once. `Wake(thread, runID)` from the inbound side moves a thread to fast polling.
  After each read, `core.NextPoll` picks the next delay from the thread's phase, its recent runs
  and the run the last send started. [README.md](README.md#polling-t3) describes the cadence of
  each phase, why idle threads are read too, and what it costs.
- **Reading activity.** The T3 adapter's `ReadActivity` returns one page as the responder's
  terms: the agent's replies, the thread's phase, the recent runs and each run's state (`RunLive`,
  `RunDone`, `RunFailed`), and the safe cursor. It decodes the reply tool calls, reads truncated
  ones in full, and logs failed `error` items, following the rules in
  [docs/t3-protocol.md](docs/t3-protocol.md).
- **Store transaction.** `RecordActivity` inserts a page's replies as deliveries and advances the
  cursor in one transaction. A replayed reply is ignored by its delivery key
  ([docs/t3-protocol.md](docs/t3-protocol.md#finding-replies)). When a run the responder started
  ends in `RunFailed`, the poller logs the failure and queues one canned failure reply through
  `RecordFailure`, keyed by `run-failed:<runID>` so it goes out at most once without leaking T3's
  error text. Runs started directly in T3, stopped runs (`interrupted`, `cancelled`,
  `rolled_back`), and failed tool calls inside a run that finishes normally do not post a failure
  reply.
- **Delivery worker.** Claims pending deliveries and calls `chat.postMessage` with `thread_ts` set
  to the stored root. It honours `Retry-After`. After a timeout or crash during a post, it
  [looks for an existing reply](docs/t3-protocol.md#slack-replies) before retrying. It records
  the Slack timestamp of a match and skips the retry.
- **Reply formatting.** The agent writes standard Markdown. Sent as `text` alone, Slack reads it
  as mrkdwn, where `[text](url)` and `**bold**` show literally. So each reply also goes out as a
  `markdown` block, which Slack converts to rich text, headers and tables, and `text` keeps the
  same Markdown for notifications and previews. A reply too long for a `markdown` block goes out
  as `text` only. [docs/t3-protocol.md](docs/t3-protocol.md#slack-replies) has what the block
  renders and its limit.
- **Thread status.** While a thread's run is live, `outbound.Status` sets `slack.working_status` on
  the Slack thread, and clears it when the run ends. A conversation waiting in line has no status.
  The poller reports each send and what each read showed, the delivery worker each post, and
  `core.NextStatus` decides. A bot's reply may remove the status in Slack, so a read that started
  after the reply and still shows the run live sets it again, and a live status is set again every
  `core.StatusRefresh` before a timeout removes it. A thread whose reads fail gets no refresh. A
  failed status call is logged and leaves replies unaffected. A run waiting on a pending request in
  T3 counts as live, so the status shows while it waits for a person ([TODO.md](TODO.md)).
  [docs/t3-protocol.md](docs/t3-protocol.md#slack-thread-status) has Slack's rules.

## Package layout

```text
cmd/
  slack-responder/   flags, config, wiring; subcommands: run, t3-auth
  fakes/             runs fake Slack and fake T3 together (local dev, manual demos)
internal/
  config/            loader + config.cue (embedded with go:embed)
  core/              domain types, ports, Route(), Admit(), NextPoll(), NextStatus(), envelope
                     formatter (no I/O)
  inbound/           inbox processor: dedupe → channel policy → route → queue → ensure → enrich
                     → send
  enrich/            enrichers, user and channel caches
  files/             the per-conversation folders of shared files
  outbound/          poll scheduler, delivery worker, reconciler, thread status
  store/             SQLite (modernc.org/sqlite, no CGO) + migrations
  slackio/           Socket Mode source + Web API client (implements core.SlackAPI)
  t3/                T3 adapter (implements core.T3) on the official Go MCP SDK: tools, activity
                     decoding, thread phase, error kinds; OAuth flow
fakes/
  slackfake/         fake Slack as an importable package
  t3fake/            fake T3 as an importable package
test/blackbox/       builds the binary and runs scenarios against the fakes
```

The ports `core.SlackAPI`, `core.T3` and `core.Enricher` are in `internal/core/ports.go`. A
failed Slack post is retryable, uncertain or permanent (`core.DeliveryError`), and a failed T3
call is unavailable, unauthorized or rejected (`core.T3Error`).
`store.Store` exposes intent-level methods, such as `EnqueueInbound`, `RecordActivity` and
`ClaimDelivery`, and no generic CRUD.

## Persistence

SQLite in WAL mode, with a single file on the T3 host. The migrations in
`internal/store/store.go` are append-only and define the tables:

| Table | Holds |
| --- | --- |
| `inbox` | Every Slack message received, one row per `(team, channel, ts)`, with its status: pending, done (sent to T3), ignored or failed; when its conversation took a place in line, and whether a full line parked it |
| `conversations` | Each Slack conversation's T3 thread, its last activity, and the random name of its folder of shared files |
| `participants` | Who has been introduced in each T3 thread |
| `poll_state` | Each conversation's activity cursor, and the run its last send started |
| `deliveries` | The agent's replies on their way to Slack, one per T3 item, with their state and Slack ts |

## Configuration

The schema is `internal/config/config.cue`, embedded in the binary so it runs from any
directory, and `config.example.yml` describes every setting with its default.
`TestExampleConfigs` keeps the example in line with the schema. Secrets come from the
environment (`SLACK_*_TOKEN`, `T3_MCP_TOKEN`) or from `t3.token_file`, never from `config.yml`,
and never in logs.

## Decisions

- The bot answers nowhere until `channels` allows a channel, and the responder refuses to start
  without one, rather than run and ignore everything.
  [docs/slack-app.md](docs/slack-app.md#channels) has the channel rules.
- The 👀 reaction, thread status and agent's reply tool can acknowledge a mention. The
  responder posts a canned reply when it cannot forward a message, a Slack-triggered T3 run
  fails, or the line is full. A mention that waits in line gets a note only its author sees,
  so the thread stays free of messages about the line.
- The thread status uses `assistant.threads.setStatus`, which Slack passes through to agent
  sessions. `agents.sessions.setStatus` sets the same states directly, and needs the app declared
  as an agent in its settings; moving to it is a [TODO.md](TODO.md) item.
- Message edits and deletes, and a "hidden live mode", are out of scope. The routing table and
  the `Enricher` hooks are where each would be added.

The decisions that weighed options are in [docs/adr/](docs/adr/):

| ADR | Decision |
| --- | --- |
| [0001](docs/adr/0001-shared-files-in-the-agent-sandbox.md) | Shared files reach the agent through a folder its sandbox mounts, not as T3 attachments |
| [0002](docs/adr/0002-slack-envelope-visible-in-t3.md) | The envelope is Markdown with inline-code tag lines, so every T3 app shows it |
| [0003](docs/adr/0003-black-box-tests-first.md) | Tests run the binary against the fakes; unit tests cover what the black box can't see |
| [0004](docs/adr/0004-t3-port-in-the-responders-terms.md) | The T3 port speaks the responder's terms, and the T3 adapter owns T3's vocabulary |
| [0005](docs/adr/0005-docs-say-what-is-true-now.md) | The docs say what is true now, and each fact has one home |
| [0006](docs/adr/0006-one-turn-at-a-time.md) | Conversations take turns for the model, in a line the responder keeps |
| [0007](docs/adr/0007-place-in-line-in-a-note.md) | A mention that waits in line is told its place in a note only its author sees |
