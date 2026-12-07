# TODO

The one list of open work. Remove an item when it is done; git history keeps the rest.

## Rollout and operations

- Move the responder's database to a fixed location outside the repository and back it up.
- Work out how to sign in with `t3-auth` from a browser that reaches T3 only through an SSH port
  forward, and document it in `docs/t3-mcp-auth.md`. Every step of one sign-in must use the same
  origin, and `begin` and `finish` run on the host.

## Checks on the real stack

Check each of these with the real T3 and the real Slack:

- Polling survives a read before the new run appears, drains the final activity even when
  `settled` is false, and restarts for a follow-up.
- After a responder restart and a T3 restart, item IDs stay the same and each reply is posted
  once. Two identical tool calls produce two replies.
- Failed tool calls, unmapped threads, ordinary assistant output, interrupted runs and steering
  without a reply call produce no Slack posts; a failed Slack-triggered run posts one failure
  reply and logs the provider error. An ambiguous Slack timeout reconciles without double-posting.
- Whether a send retried across a token renewal reaches T3 once or twice
  ([docs/t3-protocol.md](docs/t3-protocol.md#launch-and-send)). If once, drop the advice in
  `docs/t3-mcp-auth.md` to renew while the inbox is empty.
- An `app_mention` event for a message with an upload carries `files` (run with
  `slack.debug: true`). The responder reads them from the raw event, because slack-go drops them
  from `app_mention`, and assumes the `message` event's shape.
- A reply near the 12,000-character `markdown` block limit posts, and a longer one goes out as
  `text` ([docs/t3-protocol.md](docs/t3-protocol.md#slack-replies)).
- Whether a thread status set with `assistant.threads.setStatus` goes when the bot posts, and
  how long it stays after the responder stops mid-turn: two minutes, as that method's page says,
  or an hour, as for agent sessions
  ([docs/t3-protocol.md](docs/t3-protocol.md#slack-thread-status)).
- A mention that waits in line gets the note with its place: in the channel when it starts a
  thread, in the thread when it is a reply, on desktop and mobile
  ([docs/t3-protocol.md](docs/t3-protocol.md#slack-notes-only-one-user-sees)).
- With `queue.slots: 1`, the model keeps its prompt cache through a turn: time two
  conversations asking at once, with `queue.slots` at 1 and at 2
  ([ADR 0006](docs/adr/0006-one-turn-at-a-time.md)).

## Tests

- Record real T3 responses (launch, send, an activity read with a `dynamic_tool` item, a
  truncated item, an in-flight tool item) and test the T3 adapter's decoding and the T3 fake
  against them. The safe cursor assumes that an in-flight tool item has a status other than
  `completed` and completes later at the same position.
- Run the `t3` and `slackio` client contract tests against a real T3 project and a dedicated
  private Slack test channel on an opt-in basis. Fix anything that differs in the fakes.
- A black-box scenario for what the `waiting` state changes in Slack: replies held during a
  turn go out once the run ends and the thread waits on background work. Confirm that is
  intended first. The poll cadence while waiting is a `core.NextPoll` table row, not a scenario.
- A black-box scenario for a crash mid-send (lease expiry).

## Behaviour

- The inbox retries a rejected T3 call (`core.T3Rejected`), such as
  `runtime_mode_escalation_denied`, like an outage, and gives up after `inbox.max_attempts`.
  Retrying lets a message through once the grant is fixed, but rejected calls could fail faster.
  Decide which T3 errors those are.
- Document installing `poppler-utils` in the agent's sandbox so it can read shared PDFs with
  `pdftotext`. T3 extracts no PDF text.
- A run waiting on a pending request in T3, such as an approval, counts as live, so the thread
  shows `slack.working_status` while it waits for a person, and the run holds a queue slot, so
  the conversations in line wait for that person too. If the real T3 shows such runs, give the
  T3 port a phase for them, so the status can say so or go, and the slot can free.
- Move the thread status to `agents.sessions.setStatus` before Slack retires
  `assistant.threads.setStatus`. It needs the app declared as an agent in its settings, and the
  responder to set `active` when a run ends, since a post doesn't end `processing`. Its
  `suspended` state could then mark a run that waits for a person.
- Decide from the "Starting a turn that waited in line" logs whether mentions should go ahead of
  plain replies in line, and whether `queue.size` fits.

## Ideas

- Hidden live mode: monitor one channel and respond in another, hidden one.
- System prompt and tools per channel.
- Review merge requests when they are created, and tickets when they move to ticket review.
- Help with engineering workflow questions using a project knowledge base.
- Let a user stop a running turn from Slack.
- Hand over to an agent in a specific repository.
