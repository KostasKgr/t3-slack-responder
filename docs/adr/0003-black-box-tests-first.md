# ADR 0003: Test through the black box, and unit-test only what it can't see

- **Status:** Accepted on 2026-11-22.
- **Scope:** the responder's tests (`test/blackbox/` and the `_test.go` files under `internal/`)
  and the fakes of Slack and T3 in `fakes/`.

## Context

- **One person maintains the responder,** often with coding agents. The tests are what make a
  change safe, and a refactor should not mean rewriting tests.
- **The responder's behaviour shows at two boundaries:** Slack (posts, reactions, lookups) and
  T3 (launches, sends, reads). `slackfake` and `t3fake` stand in for both, so the real binary
  runs end to end in seconds.
- **Most of the code is wiring:** queues, locks, goroutines, retries, the store. Its structure
  changes often, and it is right only if the whole process behaves.
- **A few pieces are decision functions with many cases:** routing, finding replies and the
  safe cursor in T3 activity, the envelope formatter, and the poll cadence. Their inputs and
  outputs are plain data, and their rules come from [docs/t3-protocol.md](../t3-protocol.md) and
  the agent prompt, not from how the code is arranged.
- **Some results don't show at the boundary.** The black-box config polls every 20 ms (`fast`)
  to 150 ms (`background`), and a scenario waits up to 10 s for its outcome. A poller that chose
  the background delay during a live turn would pass every scenario, while in production the
  agent's acknowledgement would reach Slack after 30 s instead of 1 s.

## Decision drivers

1. A refactor that keeps the behaviour keeps the tests green, untouched.
2. A test fails when behaviour a user or maintainer would notice changes, timing included.
3. The whole suite runs in seconds, so it runs on every change.
4. The fakes stay true to the real services.
5. Few tests for one person to keep up.

## Options

### 1. Black-box tests only

- **For:** every test survives a refactor; one style of test.
- **Against:** misses results the boundary doesn't show, such as the poll cadence; each case of
  a decision table needs a scripted scenario.

### 2. Unit tests for every package, with a coverage target

- **For:** a failure points at a function; coverage is easy to measure.
- **Against:** tests of wiring know its structure (stubs of the store, the order of internal
  calls), so a refactor rewrites them; a coverage target rewards testing plumbing.

### 3. Black-box tests that also assert timing

- **For:** the cadence is checked end to end.
- **Against:** flaky on a busy machine, slower, and still one scenario per case.

### 4. Black box by default, unit tests for what it can't see (chosen)

- **For:** the wiring is free to change; the decisions with many cases get one table each, which
  reads as the rules it checks.
- **Against:** decision logic has to be pulled out into pure functions before it can be tested
  this way; a black-box failure names a behaviour, not a line.

## Decision

Option 4.

- **Black box by default.** A behaviour is tested by running the real binary against the fakes
  and checking only what reaches them. The wiring is tested only this way: the inbox processor,
  the poller's loop, the delivery worker, the enrichers' lookups, startup and shutdown.
- **Unit-test a pure function** when the black box can't see its result, or when its cases
  multiply faster than scenarios would be written. Test it through plain inputs and outputs,
  with the time passed in, as a table. Today that covers routing (`core.Route`), the poll
  schedule (`core.NextPoll`), the envelope formatter, the T3 adapter's reading of activity
  (replies, the safe cursor, the thread's phase), the file preview cut and safe file names, and
  the config loader, whose `TestExampleConfigs` keeps `config.example.yml` in line with the
  schema.
- **Unit-test an adapter at its contract with the outside.** The `t3` and `slackio` clients are
  tested against the fakes in process, the store against a temporary SQLite file (unique keys,
  cursor and delivery atomicity, concurrent claims), and the files folders in a temporary
  directory.
- **No tests of structure.** No stubs of the responder's own components, such as the store, no
  assertions on the order of internal calls, and no coverage target. A package with no unit
  tests is fine when the black box covers it, as it covers `inbound`.
- **A bug fix gets a test where it would have been caught:** a scenario when the boundary shows
  the bug, a table row when it doesn't.

### Fakes

- Each fake is an importable Go package, so tests run it in process on random ports, and
  `cmd/fakes` runs both, so the responder runs locally with no Slack or T3 access.
- Tests inject input, read recorded calls and script faults through the fakes' Go methods, and
  `slackfake` also has an HTTP control API under `/_fake/`. The faults include Slack `429`s and
  hangs, and T3 outages, `401`s, session restarts, truncated items, in-flight tool items and the
  `waiting` state.
- Their wire shapes follow what was observed on the real services, as recorded in
  [docs/t3-protocol.md](../t3-protocol.md). Change a fake only to match observed behaviour.
  Recorded real responses and opt-in contract tests against the real services are planned
  ([TODO.md](../../TODO.md)).

### Black-box harness

- `test/blackbox` builds the binary once in `TestMain`, with `-race` when `BLACKBOX_RACE` is set.
- Each test starts its own fakes, writes a temporary config and database with poll intervals of
  20 to 150 ms, runs the binary, and drives the scenario through the fakes, waiting for recorded
  calls with `Eventually` (or checking that none come with `Consistently`). It can kill and
  restart the process on the same database to test recovery. A failed test prints the
  responder's log.
- Each `Test…` function in `test/blackbox` is one behaviour, named for it.

`task test` runs the unit tests and `task test:blackbox` the black-box tests.

## Consequences

- Refactoring the wiring touches no tests. Changing a decision function's rules changes its
  table, which is the point.
- Timing is checked only in unit tables. The black box shows that outcomes happen, not how soon.
- Decision logic tangled with wiring has to be pulled out first, as the poll schedule was from
  the poller's state and log into `core.NextPoll`.
- A black-box failure names a behaviour; finding the cause takes the responder's log.
- The suite is only as true as the fakes. Until recorded responses and contract tests exist, a
  change in T3 can pass every test. Use the
  [real-T3 development workflow](../../README.md#exercise-the-real-t3-with-the-fake-slack).
