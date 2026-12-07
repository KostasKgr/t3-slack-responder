# Slack agents backed by T3 Code

Bring T3 Code agents into Slack conversations. The responder connects allowed Slack channels to a
T3 project, forwards messages to an agent, and posts its replies back in the originating thread.

- **Keep conversations in context:** Slack threads map to T3 threads, so people can follow up
  where the conversation started.
- **Give agents useful context:** messages and shared files reach the agent along with the
  conversation.
- **Run on your infrastructure:** the responder is a single Go service with durable routing
  state, and uses your Slack app and T3 project.
- **Develop locally:** fake Slack and T3 services let you try the integration without either
  external service.

The agent replies through the `reply_in_slack_thread` tool; the included implementation supports
Pi. Other providers need their own implementation. See
[ARCHITECTURE.md](ARCHITECTURE.md) for the design and [docs/t3-protocol.md](docs/t3-protocol.md)
for the Slack and T3 protocols.

## Run

You need Go (the version is in [go.mod](go.mod)), [Go Task](https://taskfile.dev/installation/),
a [Slack app](docs/slack-app.md), and a [T3 project with the reply tool](docs/t3-project.md).
Run the commands below from the responder checkout. Build the application with `task build`.

When sharing the agent in Slack with other people, run it in a sandbox to limit its access to
the host and other resources. I plan to provide an OpenShell sandboxing guide if there is interest.

`config.example.yml` describes every setting and shows its default. Copy it to `config.yml`,
replace every `CHANGE-ME` value, and check the database path. Create the database
directory and make it writable by the service account. Keep the database on durable storage and
back it up. Git ignores `config.yml`, so each host keeps its own.

`task run` reads `config.yml` and takes the Slack app-level token, Slack bot token and T3 MCP
bearer token from `slack.app_token_file`, `slack.bot_token_file` and `t3.token_file`, each
readable only by the service account (`chmod 600`). `SLACK_APP_TOKEN`, `SLACK_BOT_TOKEN` and
`T3_MCP_TOKEN` override the files when set. Invite the app to a test channel listed in
`channels.allow` and mention it there. Follow the [reply approval step](docs/t3-project.md#set-up-the-project)
when using supervised mode, then check for a reply in the originating Slack thread.

`task run:prod` builds the binary, renders `systemd/slack-responder.service.in` to
`~/.config/systemd/user/slack-responder.service`, enables it under `default.target`, and restarts
it. `task service:install` installs and enables the unit without restarting it, and `task stop:prod`
stops it. The unit starts after `t3code.service`, restarts on failure with backoff so cold-boot
races resolve on their own, and writes logs to the systemd journal:

```bash
systemctl --user status slack-responder.service
journalctl --user -u slack-responder.service -f
```

The service account needs lingering (`loginctl enable-linger`), or systemd will not start user
services on boot and will stop them at logout; `task service:install` and `task run:prod` warn when
lingering is off.

When the sandboxed agent uses GitHub Copilot through OpenShell's `copilot-inference` provider, the
short-lived Copilot session token in `COPILOT_GITHUB_TOKEN` needs periodic rotation from the host
Pi's OAuth refresh token in `~/.pi/agent/auth.json`. `task copilot:refresh` mints a fresh session
token and updates the provider in place. `task copilot:install` renders
`systemd/copilot-token-refresh.service.in` and `systemd/copilot-token-refresh.timer.in` to
`~/.config/systemd/user/` and enables the timer (every 6 hours, 1 minute after boot, persistent):

```bash
systemctl --user list-timers copilot-token-refresh.timer
journalctl --user -u copilot-token-refresh.service -n 20
```

`LOG_LEVEL` sets the log level (default `info`). At `debug` the responder also logs ignored Slack
messages and each T3 read that returned items. `debug-4` adds every T3 call's full result,
including the empty background reads.

## Polling T3

T3 does not notify the responder, so it reads each mapped T3 thread (`t3_thread_read`) to find the
agent's replies. The `poll` settings set the cadence, and `config.example.yml` gives their
defaults:

- **After a Slack message is forwarded,** the thread is read every `fast` while the run is live,
  for up to `fast_for`. After that it is read every `quiet` until the run ends, and every
  `waiting` while the thread waits on background work.
- **Idle threads** are read every `background` while their conversation had activity within
  `recent`. Activity is a Slack message forwarded to the thread or a reply found for Slack. This
  is the only way a reply from a turn that a maintainer starts directly in T3 reaches Slack.
- **Older conversations are not read.** A reply from a turn started in T3 in such a thread is
  posted only when the next Slack message in the thread wakes the poller, possibly much later.
- **On startup** every conversation active within `recent` is read at once, so replies written
  while the responder was down are posted then.
- **At most 4 reads run at once.** With many busy threads, reads wait their turn instead of adding
  load on T3, and fast polling slows down.
- The list of idle conversations to read is refreshed from the database every 10 × `background`,
  but no more often than once a minute.

With the defaults, a 3-minute turn costs about 180 reads and its replies reach Slack within a
second or two. Each recently active idle conversation costs 2 reads a minute, so 50 of them make
about 100 reads a minute while nothing happens. A slower `background` lowers the idle load and
delays replies from turns started in T3. A shorter `recent` stops reading old conversations
sooner.

## Shared files

Files shared in Slack reach the agent when their message is forwarded, or when a mid-thread
mention brings in the earlier messages they belong to. The responder saves each one in
`files.dir`, a folder per conversation, which the agent's sandbox mounts read-only at the same
path. The message links each file, embeds images and previews text files, so maintainers can
open them in the T3 apps too. The agent opens images with Pi's `read` tool and searches long logs
with `rg`. `config.example.yml` (`files`) has the settings,
[ARCHITECTURE.md](ARCHITECTURE.md#enrichment-and-the-envelope) how messages carry the files, and
[ADR 0001](docs/adr/0001-shared-files-in-the-agent-sandbox.md) why they go through a folder.

Configure the read-only mount when creating the agent sandbox. If the mount is fixed at
creation, recreate the sandbox when `files.dir` changes.

## Develop without Slack or T3

```bash
task dev:fakes   # terminal 1: fake Slack on :3790, fake T3 on :3791 that echoes every message
task dev:run     # terminal 2: the responder with config.dev.yml
```

Open the fake Slack at <http://127.0.0.1:3790/>. It shows the channels and threads, the bot's
replies with their delivery keys and 👀 reactions, the bot's status under a thread while the
agent works, and whether the responder is connected. You can post as Jane or Bob, and `@bot`
mentions the bot. 📎 attaches files, and a screenshot pasted into the message box is attached
too. The same actions are available over HTTP, with each file's content in base64:

```bash
curl -X POST localhost:3790/_fake/say \
  -d '{"channel":"C0HELP","user":"U0JANE","text":"@bot my pipeline fails","thread_ts":""}'
curl -X POST localhost:3790/_fake/say -d "{\"channel\":\"C0HELP\",\"user\":\"U0JANE\",\"text\":\"@bot see the log\",
  \"files\":[{\"name\":\"job.log\",\"mimetype\":\"text/plain\",\"content_base64\":\"$(base64 -w0 job.log)\"}]}"
curl localhost:3790/_fake/state
```

To open the UI from other machines, bind every interface with `task dev:slack SLACK_ADDR=:3790`
(or `dev:fakes`). On startup `fakes` prints a URL for each interface. The fake has no
authentication, so anyone who can reach it can post as Jane or Bob and start real agent runs
when the responder connects to a real T3. Keep the UI private by using SSH port forwarding with
the default bind address.

```bash
ssh -L 3790:127.0.0.1:3790 dev-host.example.com
```

## Exercise the real T3 with the fake Slack

Copy the template to `config.t3-dev.local.yml`, which Git ignores.

```bash
cp -n config.t3-dev.example.yml config.t3-dev.local.yml
```

Follow [T3 project setup](docs/t3-project.md), and configure the T3 server, project, model and
grant in the local config. Fake Slack seeds `#platform-support`, so include `platform-support`
in `channels.allow`.

Run `task dev:slack` in one terminal to build the binaries and start fake Slack. In a second
terminal from the repository root, start the responder with fake Slack's placeholder tokens.

```bash
SLACK_APP_TOKEN=xapp-dev SLACK_BOT_TOKEN=xoxb-dev \
  ./bin/slack-responder --config config.t3-dev.local.yml
```

Mention `@bot` in `#platform-support` at <http://127.0.0.1:3790/>. The thread appears in the
configured T3 project. Follow the [reply approval step](docs/t3-project.md#set-up-the-project)
when using supervised mode and look for the reply under the mention in fake Slack.

For local Task shortcuts, define them in the ignored `taskfile.override.yml`. Task 3.55.0 and
later load that file alongside the shared Taskfile.
[Go Task local overrides](https://taskfile.dev/docs/guide/running-tasks#customize-a-taskfile-locally)

## Test

```bash
task test                          # unit and integration tests
task test:blackbox                 # the built binary against fake Slack and fake T3
BLACKBOX_RACE=1 task test:blackbox # the same, with the binary built with -race
```

What to test through the black box, what to unit-test, and when a fake may change:
[ADR 0003](docs/adr/0003-black-box-tests-first.md).

## License

This project is available under the [MIT License](LICENSE).
