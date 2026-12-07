# ADR 0006: Conversations take turns for the model, in a line the responder keeps

- **Status:** Accepted and implemented on 2026-11-24. Amended by
  [ADR 0007](0007-place-in-line-in-a-note.md), which tells a waiting mention its place in a note
  only its author sees, instead of in the thread status.
- **Scope:** the inbox processor (`internal/inbound`), `core.Admit`, the thread status, the
  `queue` settings, and the agent's model server behind T3.

## Context

- **The agent's model has one inference slot.** T3 runs each thread's turn as its own run, and
  any number of runs can be live at once. With two live turns, the model server takes their
  requests in turn, so the model switches between the two threads on every request.
- **A switch loses the prompt cache.** The slot holds the cached prompt of one thread. Each
  request from the other thread reads its whole prompt again, so every live turn gets slower,
  not just the later one.
- **A turn is many requests.** The agent reads files, runs tools and replies, and each step is a
  request. Only the responder sees where a turn starts, when its send starts a run, and where
  it ends, when the poller sees the run done.
- **Users see only Slack.** A turn that waits behind another looks like a bot that ignores them,
  unless Slack shows that it waits.
- **A turn can start outside the responder:** a maintainer writes in the T3 thread, or awaited
  background work ends. The responder sees such a run only by reading the thread.

## Decision drivers

1. The model works on one thread until its turn ends.
2. A user whose request waits sees that it waits, and roughly how long, without extra messages
   in the thread.
3. A wait has a bound, and a user past the bound is told so.
4. A restart keeps the order and doesn't start a second turn next to a live one.
5. No change to T3 or the model server.

## Options

### 1. No limit

Let T3 run every turn as it comes, and the model server interleave them.

- **For:** nothing to build; no request waits for another to finish.
- **Against:** the cache loss above, on every turn that overlaps another.

### 2. T3's `queue` send mode

- **For:** built in.
- **Against:** it orders the sends of one thread only, so turns of different threads still
  overlap. A later `auto` send overtakes it
  ([docs/t3-protocol.md](../t3-protocol.md#launch-and-send)).

### 3. One request at a time at the model server

- **For:** no code in the responder.
- **Against:** the server sees requests, not turns. Two live turns still alternate request by
  request, and lose the cache as before; the requests only wait for each other.

### 4. A line in the responder (chosen)

The responder starts a turn only while a slot is free, and keeps the other conversations in
line.

- **For:** it sees turns start and end, knows the Slack thread of each one, and can show the
  wait there.
- **Against:** it sees only the threads it maps. Turns in other T3 projects on the same model
  don't count. A run waiting on a person, such as for an approval, counts as live and holds the
  slot.

For a full line, two options were weighed: let the line grow without a bound, so a user may
wait for any number of turns; or bound it with `queue.size` and tell the next mention to come
back later. The bound was chosen: an honest "not now" beats a wait nobody can estimate.

## Decision

Option 4, with a bounded line.

- **A slot is taken by every live run on a mapped thread**, whoever started it, and by a turn
  the responder is starting. `queue.slots` sets the number of slots.
- **The line holds conversations, not messages.** A conversation's place is kept while its
  thread collects more messages; when its turn comes they all go out in Slack order, the first
  starting the turn and the rest steering into it. Places are first come, first served, and
  plain replies take a place like mentions.
- **A mention in a running thread steers its turn** and never waits: the model is already on
  that thread.
- **A thread whose turn ended joins the back of the line** with its held replies, unless nobody
  waits.
- **Slack shows the wait:** 👀 on a mention as soon as it is accepted, and the queued status
  with the thread's place under it, instead of the working status.
- **A full line turns a mention away** with one reply in its thread. What it and later messages
  said goes out with the thread's next turn, which a later mention starts.
- **The pure decision is `core.Admit`,** tested as a table
  ([ADR 0003](0003-black-box-tests-first.md)); the processor keeps the line and the slots.

## Consequences

- With one slot, the model switches threads only between turns.
- A conversation may wait for several turns. The logs record the wait of each turn that waited,
  which is what to look at before changing `queue.size` or giving mentions priority over plain
  replies.
- A plain reply such as "thanks" takes a whole turn, and keeps the conversations behind it
  waiting for that turn.
- After a restart, no turn starts until the poller has read every recently active thread once.
- A run waiting on a person keeps every conversation in line waiting too, until the T3 port can
  tell such runs apart ([TODO.md](../../TODO.md)).
