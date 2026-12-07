# Slack app setup

The responder connects to Slack as a workspace app over Socket Mode.
It needs an app-level token (`slack.app_token_file` or `SLACK_APP_TOKEN`, `xapp-…`) and a bot
token (`slack.bot_token_file` or `SLACK_BOT_TOKEN`, `xoxb-…`). The bot reads messages in the
channels it answers in, posts replies in their threads, adds a reaction when it accepts a mention,
shows a status under a thread while the agent works on it, tells whoever mentions it in a
conversation that waits in line their place in a note only they see, and downloads the files
shared in the conversations it forwards.

## Create and install the app

1. In [Slack's app dashboard](https://api.slack.com/apps), create an app from scratch for the
   workspace with a name such as **Slack Responder**.
2. Enable **Socket Mode**. Under **Basic Information** → **App-Level Tokens**, generate an
   app-level token with the scope below.
3. Under **OAuth & Permissions**, add the bot token scopes below. In **Event Subscriptions**,
   enable events and add the listed bot events.
4. Install the app to the workspace from **OAuth & Permissions** and save the Bot User OAuth
   Token with the responder's credentials. Reinstall the app after changing its scopes so the
   workspace grants the new permissions.

See [Slack's Socket Mode setup](https://docs.slack.dev/apis/events-api/using-socket-mode/)
for the Slack-side controls.

## App-level token

| Scope | Used for |
| --- | --- |
| `connections:write` | Opening the Socket Mode connection (`apps.connections.open`) |

Socket Mode must be enabled in the app settings.

## Bot token scopes

| Scope | Used for |
| --- | --- |
| `chat:write` | Posting the agent's replies into Slack threads (`chat.postMessage`) as a `markdown` block, tagged with message metadata; the thread status while the agent works (`assistant.threads.setStatus`); the note telling a mention its place in line, which only its author sees (`chat.postEphemeral`) |
| `reactions:write` | The 👀 reaction on a mention that reached the agent or waits in line for it (`reactions.add`) |
| `users:read` | Author and participant names, titles and time zones (`users.info`) |
| `users:read.email` | Participant email addresses (`users.info`) |
| `users.profile:read` | Custom profile fields from `slack.profile_fields`, such as Team (`team.profile.get`, `users.profile.get`). Only needed when that setting is used |
| `channels:read`, `groups:read` | Channel names and kinds for the `channels` setting, public and private (`conversations.info`) |
| `channels:history`, `groups:history` | `message` events, earlier thread messages when a mention starts mid-thread, and finding an uncertain reply again by its metadata (`conversations.replies` with `include_all_metadata`) |
| `files:read` | Downloading shared files from their `url_private_download`, with the bot token in the `Authorization` header |
| `app_mentions:read` | `app_mention` events |

Other scopes the app has are not used by the responder. To list the bot token's scopes:

```bash
printf 'Authorization: Bearer %s' "$SLACK_BOT_TOKEN" |
  curl -sS -D - -o /dev/null -H @- https://slack.com/api/auth.test | grep -i '^x-oauth-scopes'
```

## Event subscriptions

Turn on Event Subscriptions and subscribe to these bot events. The scopes alone do not deliver
them. With Socket Mode on, no Request URL (webhook) is needed: Slack sends the subscribed events
over the socket, and sends nothing for events that are not subscribed.

| Event | Why |
| --- | --- |
| `app_mention` | Mentions of the bot |
| `message.channels` | Thread replies in public channels |
| `message.groups` | Thread replies in private channels |

Any other subscribed event, such as `reaction_added` or `user_profile_changed`, is acknowledged
and ignored. Direct messages to the bot are not handled: no event for them is subscribed, and
`channels.all` leaves them out.

If the bot connects but never reacts, run the responder with `slack.debug: true`. When Slack
sends only the `hello` message and pings, even for the bot's own posts, events are switched off
for the app: turn on **Enable Events** on the Event Subscriptions page.

## Custom profile fields

`users.info` leaves out the workspace's custom profile fields. When `slack.profile_fields` names
some by label, the responder looks up their IDs once with `team.profile.get` and reads each
participant's values with `users.profile.get`. Both calls are best effort: if one fails, the
participant is introduced without those fields and the responder logs a warning. A label that
no field has is logged as a warning, once.

To list the labels the workspace offers:

```bash
printf 'Authorization: Bearer %s' "$SLACK_BOT_TOKEN" |
  curl -sS -H @- https://slack.com/api/team.profile.get |
  jq -r '.profile.fields[] | select(.is_hidden | not) | .label'
```

## Shared files

The responder downloads the files shared in a forwarded message, and in the earlier messages a
mid-thread mention brings in, which needs `files:read`. It sends the bot token only to
`slack.com` and its subdomains over HTTPS, or to the host of `slack.api_url`. External files,
such as Google Drive links, have no content in Slack and stay a description. When a download
returns a web page instead, such as Slack's sign-in page for a token without `files:read`, the
responder logs "slack returned a web page instead of the file" and describes the file by name
only.

## Channels

The bot answers only where `channels` in `config.yml` allows, and by default nowhere: the
responder refuses to start until `channels.all` is true or `channels.allow` names a channel. It
logs at startup where it answers.

- `allow` names channels to answer in, whatever their kind. Invite the bot to each one.
- `all: true` answers in every channel the bot is in, except direct messages and channels
  shared with other organisations (Slack Connect). Whoever invites the bot to a channel then
  turns it on there, for everyone who can mention it there. To answer in a Slack Connect
  channel, name it in `allow`.
- `deny` names channels never answered, even when in `allow`. Removing the bot from the channel
  works too.

Channels are matched by name, so a renamed channel loses its `allow` or `deny` entry until the
config is updated. The responder looks each channel up again after 10 minutes, so it sees a
rename, or a channel becoming shared, without a restart. A mention in a channel the bot doesn't
answer in is logged as "Ignoring a mention in a channel the bot does not answer in".

## Check message metadata

To check the metadata Slack returns, fetch a thread the bot replied in. The token goes through
stdin, so it stays out of process arguments:

```bash
printf 'Authorization: Bearer %s' "$SLACK_BOT_TOKEN" |
  curl -sS -H @- "https://slack.com/api/conversations.replies?channel=<channel id>&ts=<root ts>&include_all_metadata=true" |
  jq '.messages[] | select(.bot_id) | .metadata'
```

Each bot reply should show its `delivery_key`. Reading back the bot's own messages' metadata
needs only the scopes above. The
[Slack reply protocol](t3-protocol.md#slack-replies) explains how the responder matches the key.
