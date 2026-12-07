# ADR 0007: A mention that waits in line is told its place in a note only its author sees

- **Status:** Accepted and implemented on 2026-11-24. Amends
  [ADR 0006](0006-one-turn-at-a-time.md), which showed the place in the thread status.
- **Scope:** how the inbox processor (`internal/inbound`) acknowledges a mention that waits in
  line, the thread status (`outbound.Status`, `core.NextStatus`), and the Slack port.

## Context

- **ADR 0006 showed the wait in the thread status:** "<bot> is busy with another thread · #1 in
  line", set with `assistant.threads.setStatus`, where a running turn's thread showed "<bot> is
  writing...".
- **Slack showed both as "<bot> is working"** under the parent message, in a
  channel. Slack passes the method through to its agent sessions, which take fixed states, such as
  `processing`, and no text
  ([docs/t3-protocol.md](../t3-protocol.md#slack-thread-status)). A user whose mention waited in
  line was told that the bot was working on it.
- **Only the person who asked needs the place.** Everyone else in the thread or the channel sees
  the turn start when the agent's first reply arrives.

## Decision drivers

1. A user whose mention waits knows that it waits, and roughly how long for.
2. Nothing says the bot works on a mention it hasn't started.
3. No message about the line that everyone in the thread or channel sees, or is notified of.
4. No new scope or app setting.

## Options

### 1. Keep the queued status

- **For:** built.
- **Against:** Slack shows it as "is working", the opposite of what it means.

### 2. A ⏳ reaction while the mention waits, swapped for 👀 when its turn starts

- **For:** everyone sees it, nobody is notified, and `reactions.remove` needs only the
  `reactions:write` scope the app has.
- **Against:** it says that the mention waits, but not where in line.

### 3. A note only the mention's author sees (chosen)

`chat.postEphemeral` posts it with the `chat:write` scope the app has.

- **For:** it can say the place in line, and nobody else sees it or is notified.
- **Against:** Slack can't update it, so it gives the place when the mention arrived. Slack
  doesn't store it, so a reload loses it, and delivers it only while the user is active. A thread
  shows it only once the thread has replies, so a mention that starts a thread gets it in the
  channel.

### 4. A message in the thread with the place, edited as the line moves

- **For:** the place stays current, for everyone in the thread.
- **Against:** everyone following the thread is notified of a message about the line, and it has
  to be deleted, or left behind, when the turn starts.

### 5. Slack's `suspended` session state

- **For:** a state of its own, apart from `processing`.
- **Against:** it means the agent needs the user's input, Slack doesn't document how it looks,
  and `agents.sessions.setStatus` needs the app declared as an agent.

## Decision

Option 3.

- **A mention that takes a place in line, or joins its conversation's place,** gets 👀 as before,
  and its author a note with the conversation's place, once for the messages that join together.
  The note goes in the thread when the mention is a reply, and in the channel when it starts the
  thread.
- **Plain replies get no note,** as they get no 👀.
- **A waiting conversation has no thread status.** The status is set only while a run is live,
  and `slack.queued_status` is gone.
- **After a restart, no conversation takes a new place until the poller has read every recently
  active thread once,** so a note gives a place that holds. A place kept from before the restart
  is taken again as it was, with no second note.

## Consequences

- The note gives the place when the mention arrived; nothing shows the line moving.
- A user who reloads Slack, or wasn't active when the note was sent, has only the 👀.
- Conversations that arrive in the seconds after a restart, before the poller has read the active
  threads, take their places in the order they are handled, not the order they arrived.
- The thread status says only that the bot is working, whatever `slack.working_status` holds.
