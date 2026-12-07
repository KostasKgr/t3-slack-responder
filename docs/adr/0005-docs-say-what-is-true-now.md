# ADR 0005: Docs say what is true now, and each fact has one home

- **Status:** Accepted on 2026-11-22.
- **Scope:** the Markdown in this repository: `README.md`, `ARCHITECTURE.md`, `TODO.md`,
  `AGENTS.md`, `docs/` and the ADRs.

## Context

- **Agents read the docs as instructions.** One person maintains the responder, often with
  coding agents ([ADR 0003](0003-black-box-tests-first.md)). An agent acts on a stale sentence as
  readily as on a true one, and copies it into the next doc it edits.
- **The docs were written as the work happened.** They held dated notes ("On 2026-11-20 they
  were off, and turning them on fixed it"), "was not tried", and "The first version sent replies
  with `queue`". A reader had to work out which of them still held.
- **Facts lived in up to four places.** The poll cadence was in the README, `ARCHITECTURE.md`,
  `docs/t3-protocol.md` and `config.example.yml`; the `auto` send mode, the channel policy and
  the handling of an expired token each in three or four. The copies drifted: the README said the
  list of idle conversations is refreshed "at least once a minute", while the poller refreshes it
  no more often than once a minute.
- **Defaults and limits were copied** from `config.example.yml` and the code into prose.
- **Observed T3 behaviour depends on T3's version.** T3 is at 0.1.x and changes between
  releases. The operator pins the installed version in their provisioning configuration.
- **The provisioning repository has a writing guide.** It calls for one home per fact,
  pointers to pins instead of version numbers, the present tense, open work in `TODO.md`,
  and a grep for dates and journal wording.
  It has no rule for ADRs. Here, ADR 0001 had been edited after ADR 0002 to describe the later
  envelope, and its context repeats T3 behaviour that `AGENTS.md` gives to `docs/t3-protocol.md`.

## Decision drivers

1. A reader, person or agent, can act on any sentence without first checking that it still holds.
2. A fact that changes is edited in one place.
3. Observed T3 behaviour names the T3 version it holds for.
4. Decisions keep their reasons and the options they weighed, as they were at the time.
5. Checking a doc change takes a minute and needs no new tooling.

## Options

### 1. Keep a dated log

Date each observation and leave it where it was written.

- **For:** says when something was learned; nothing to rewrite.
- **Against:** the reader judges what still holds; facts repeat and drift; the dates pile up.

### 2. Follow the provisioning guide by reference

Point `AGENTS.md` at the provisioning repository's writing guide.

- **For:** one guide for both repositories.
- **Against:** it is written for Ansible (role defaults, inventories) and has no rule for ADRs or
  for observed upstream behaviour. It lives on another host, where agents here may not reach it,
  and a change there would change the rules here unseen.

### 3. The guide's rules, adapted here (chosen)

Take the provisioning guide's rules and add where settings and constants live, how observed
behaviour names its version, and what an ADR may hold.

- **For:** the rules fit the repository and sit next to the docs they govern.
- **Against:** two guides to keep in step by hand.

### 4. Generate the reference parts

Generate the settings reference from `config.cue` and the schema description from the
migrations.

- **For:** those parts can't drift.
- **Against:** tooling for a small repository, and it covers neither reasons nor observed
  behaviour. `TestExampleConfigs` already keeps `config.example.yml` in line with the schema,
  which makes it the one home for settings without generating anything.

## Decision

Option 3. Every sentence passes one test: **will it still be true after the next T3 upgrade or
refactor?** If not, rewrite it or point to the code.

### Where things go

| Content | Home |
| --- | --- |
| What the responder is; how to run, develop and test it; what its settings cost | `README.md` |
| How it is built and why, as it is now | `ARCHITECTURE.md` |
| T3 and Slack protocol rules, and how the real T3 and Slack behave | `docs/t3-protocol.md` |
| The Slack app's scopes, events and channels | `docs/slack-app.md` |
| Getting, checking and renewing the T3 token | `docs/t3-mcp-auth.md` |
| Settings and their defaults | `internal/config/config.cue`, described in `config.example.yml` |
| Limits and other constants | the code |
| Decisions that weighed options | `docs/adr/` |
| Open work, untried paths and assumptions to check | `TODO.md` |
| Rules for agents | `AGENTS.md` |

Each fact, command and rule has one home, also within a doc, and other docs link to it. When two
docs cover the same thing, merge them instead of cross-linking. An overview names what exists and
links to the explanation.

### Write

- **What is true now, in the present tense,** with the reason for a non-obvious choice.
- **Settings by name:** "every `background`", not "every 30 seconds"; `config.example.yml` gives
  the default. The README may work out a cost from the defaults, once, and says that it does.
- **A limit or constant in at most one doc,** where a reader needs it. Elsewhere, name it or leave
  it out.
- **Observed behaviour without dates.** `docs/t3-protocol.md` names the T3 version its
  observations hold for. After a T3 upgrade, what the responder relies on is checked against
  the new version and that line updated.
- **Untried paths and unchecked assumptions as `TODO.md` items.** Where a reader would otherwise
  rely on an assumption, one sentence says it is assumed and links the item.
- **Commands you run,** copy-pasteable and working. A token goes through stdin, so it stays out of
  process arguments.
- **Safety rules, with the reason.**
- **A map of the code, not a copy.** Name the component, its contract and its path. Don't copy
  table columns, struct fields or constants.

### Rewrite

| Instead of | Write |
| --- | --- |
| "On 2026-11-20 they were off, and turning them on fixed it" | the symptom and the fix |
| "Everything below was verified against T3 Code 0.1.10 on 2026-11-19" | a link to the version line in `docs/t3-protocol.md` |
| "The first version …", "initially", "currently" | what is true now, and why |
| "every 30 seconds", "8,000 bytes" | the setting: `background`, `files.text_bytes` |
| "was not tried", "has not been tested", a "Still assumed" list | a `TODO.md` item, and at most one sentence where it matters |
| "The bot token had `files:read` on 2026-11-22" | the command that shows the token's scopes |
| a step for tokens saved by an older version | nothing, once no such token is left |
| a list of reference links | a link inline where a step needs it |
| a table's columns | what the table is for, and where the migrations are |

### TODO.md

Only open work, each item something to do. A done item is deleted, with any "verified on …"
note about it; git keeps both.

### ADRs

- **An ADR records a decision as it was made.** Its status line has the date, and its context,
  options and consequences may be in the past tense and quote what was observed then.
- **An accepted ADR is not rewritten to follow later changes.** A later ADR that changes it says
  so, and the earlier one's status line names it ("Amended by ADR 0002"). Errors and wrapping are
  fixed in place.
- **An ADR is not the home of a current fact.** `ARCHITECTURE.md` and the other docs say what is
  true now and link to the ADR for why. When T3 changes, `docs/t3-protocol.md` is updated, not
  an ADR's context.
- **ADRs are numbered in order:** `docs/adr/NNNN-<title>.md`. `AGENTS.md` says when to add one.

### Form

- New docs under `docs/` have lowercase kebab-case names.
- Prose wraps at 100 columns. Tables, commands, URLs and `AGENTS.md` may run longer.
- When a log message or comment in the code points at a doc, that doc covers what it refers to.

### Before finishing a doc change

Read each changed doc as a whole, and look for meaning repeated across sections and docs, even in
other words. Merge duplicates before adding more.

Look for dates, version numbers and journal wording in the changed docs outside `docs/adr/`. The
version line in `docs/t3-protocol.md`, protocol versions and examples are expected hits:

```bash
{ git diff HEAD --name-only --diff-filter=d -- '*.md'; git ls-files -o --exclude-standard -- '*.md'; } |
  grep -v '^docs/adr/' | xargs -r grep -nHP \
  '(?<![\d.])\d+\.\d+\.\d+(?![\d.])|20\d\d-\d\d|\b(was|were|currently|initially|unverified|not (been )?(tried|tested))\b'
```

Then check that every file, setting, identifier, command and `#anchor` a changed doc names still
exists. After moving or renaming a doc or a heading, find what still points at the old name,
including log messages and comments in the code:

```bash
git grep -n 'old-name.md'
```

## Consequences

- The docs were rewritten to these rules with this ADR. The observations lost their dates; the
  poll cadence, the send mode, the channel policy and the expired-token handling each have one
  home; untried paths and assumptions moved to `TODO.md`; ADR 0001's status names ADR 0002.
- A reader can act on a doc without weighing dates, and a changed fact is one edit.
- When something was learned is in `git log`, not in the docs.
- A T3 upgrade means rechecking `docs/t3-protocol.md` and updating its version line. No other doc
  names T3's version.
- These rules and the provisioning guide are kept in step by hand.
