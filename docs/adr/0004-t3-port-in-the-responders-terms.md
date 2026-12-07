# ADR 0004: The T3 port speaks the responder's terms

- **Status:** Accepted and implemented on 2026-11-22.
- **Scope:** the ports in `internal/core/ports.go`, the T3 adapter (`internal/t3`), the poller
  (`internal/outbound`), and how the inbox processor handles T3 errors.

## Context

The responder reaches two systems through the ports in `internal/core/ports.go`: Slack
(`core.SlackAPI`) and T3 (`core.T3`). The store is a concrete type, `store.Store`.

Until this decision, the T3 port hid T3's transport but not its meaning:

- **The domain types copied T3's read result.** `core.ActivityPage`, `ThreadState`, `Run` and
  `ActivityItem` held T3's paging model field for field: positions, `TextTruncated` and
  `NextTextOffset`, `PendingRequestCount`, `Settled` and `HasMore`.
- **The outbound package decoded T3's tool-call payload:** the `{toolName, input, output}` JSON
  of a `dynamic_tool` item, the three ways T3 renders a tool's output, and the tool name in
  truncated text.
- **T3's status strings were read outside the adapter:** item statuses in the activity parser,
  thread statuses and `"waiting"` in the poller, run statuses in `core`. `core.SendAuto` was
  T3's mode string.
- **The poller rejoined truncated text,** calling `ReadItemText` up to 50 times.
- **The port had no error kinds.** An expired token, an outage and a refused tool call looked
  the same. The inbox retried each one alike and gave up on the message after
  `inbox.max_attempts`, although the fallback reply had promised to keep retrying.

T3 is at 0.1.x, and its activity view changes. Each change reached the poller, the parser and
`core`, not only the adapter. Slack is different: the responder is a Slack bot, and Slack's API
is stable.

## Decision drivers

1. A change in T3 lands in `internal/t3` and its tests.
2. The poller and the core decide in the responder's terms, so their rules read without T3's
   documentation.
3. An expired token is told apart from an outage.
4. No store migration and no change to the fakes' wire shapes.
5. No more abstraction than one backend needs.

## Options

### 1. Keep the thin port, and describe it as it is

- **For:** no work.
- **Against:** every T3 change still reaches three packages, and the error kinds are still
  missing.

### 2. A T3 port in the responder's terms (chosen)

The adapter decodes the agent's replies, works out the thread's phase and rejoins truncated
text. The port returns those results, and errors with a kind.

- **For:** T3's vocabulary lives in one package. The decisions left outside it are pure and
  small.
- **Against:** the adapter grows, and holds decision logic of its own: the reply rule and the
  phase.

### 3. A backend-neutral agent port

Also hide T3's addressing: the environment and thread IDs in `ThreadRef`, the delivery key
built from them, the store's `t3_*` columns and the launch options.

- **For:** another agent backend could be plugged in.
- **Against:** no second backend is planned. It needs a store migration, and new names for IDs
  that are T3's anyway.

## Decision

Option 2.

**The T3 port** has three methods: `LaunchIdle`, `Send` and `ReadActivity`.

- `ReadActivity(thread, after)` returns a `core.Activity`:
  - `Replies`: the agent's reply tool calls, as item ID and message, decoded, with truncated
    text read in full;
  - `Phase`: `PhaseLive` while a run is in progress or about to start, `PhaseWaiting` while no
    run is but the thread waits on background work, `PhaseIdle` otherwise;
  - `Runs`: the recent runs, each with whether it is done;
  - `Cursor`: how far every item is resolved, and `More` when more activity is ready to read.
- **`core.Cursor`** is an `int64` whose meaning belongs to the adapter. The responder stores it
  and passes it back. A later cursor is never smaller, so the store keeps the largest. Today it
  is T3's position, so the store needs no migration.
- **`core.SendMode`** is the responder's own enum. The adapter spells `SendAuto` as T3's `auto`.
- **Errors are `*core.T3Error`,** with a kind: `T3Unavailable` (T3 can't be reached, or
  failed), `T3Unauthorized` (T3 rejected the token with HTTP 401) or `T3Rejected` (T3 refused
  the call, such as a tool error). The MCP SDK reports a 401 as text only, so the adapter's
  HTTP transport recognises it.

**What stays T3's in the core.** A `ThreadRef` holds T3's environment and thread IDs, the
delivery key is built from them, and the store keeps them in `t3_*` columns. The core treats
them as opaque strings.

**The T3 adapter owns** the tool and argument names, the wire structs, T3's item, thread and
run statuses, the tool-call payload, the reply rule (`t3.reply_tool` and `t3.reply_output`) and
truncated text. Its decisions are pure functions, tested as tables against T3's wire shapes
([ADR 0003](0003-black-box-tests-first.md)).

**The poll schedule** is `core.NextPoll`, next to `core.Route`. It is a pure function of the
phase, the runs, the run the last send started, and the time.

**An expired token keeps the message.** While T3 rejects the token, the inbox does not give up
on a message. It logs an error naming the fix: renew the token and restart the responder
([docs/t3-mcp-auth.md](../t3-mcp-auth.md)). The message goes out once that is done, so the
fallback reply's promise to keep retrying holds. Other T3 errors are retried as before, and
given up on after `inbox.max_attempts`.

**The Slack port speaks Slack.** `core.SlackAPI` uses Slack's channel and user IDs, message
timestamps and `<@U…>` mentions, because the responder is a Slack bot and those are its domain.
The port keeps slack-go, the bot token and the HTTP details in `internal/slackio`, and
classifies a failed post as retryable, uncertain or permanent (`core.DeliveryError`).

**The store is not a port.** `store.Store` is concrete. The black-box tests cover the code that
uses it, and its own tests run against a temporary SQLite file
([ADR 0003](0003-black-box-tests-first.md)). An interface would exist only to be stubbed.

## Consequences

- A change in T3's activity view, statuses or tool payload is made in `internal/t3`, its tests
  and the T3 fake.
- The poller holds no T3 vocabulary. It reads, records the replies, and asks `core.NextPoll`
  when to read again.
- The poller still reads activity a page at a time, and records each page's replies and cursor
  before it reads the next.
- A rejected tool call, such as `runtime_mode_escalation_denied`, is retried like an outage.
  The kind lets it fail faster later ([TODO.md](../../TODO.md)).
- Another backend would still have to fit T3's addressing: two IDs per thread, and an item ID
  per reply.
