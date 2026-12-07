# T3 project setup

Use a project whose provider can run a reply tool and expose its result in T3 activity. The
[Pi extension](../examples/pi/reply-in-slack-thread.ts) and
[project prompt](../examples/pi/project-prompt.md) are a minimal setup. Pi registers the tool,
and the responder reads its completed activity and sends the reply to Slack.

## Set up the project

1. Install T3 on the agent host and start its server. The
   [T3 CLI guide](https://t3.codes/docs/cli) covers foreground and background operation.
2. Follow [T3's Pi provider setup](https://github.com/pingdotgg/t3code/blob/main/docs/user/providers-pi.md)
   to install Pi on that host, sign in to a model provider and enable Pi in T3.
3. From the responder checkout on that host, create a dedicated work directory and install the
   example files. If you reuse a workspace with an `AGENTS.md`, add the prompt to that file
   instead of replacing it.

   ```bash
   project_dir="$HOME/slack-support"
   mkdir -p "$project_dir/.pi/extensions"
   cp -n examples/pi/project-prompt.md "$project_dir/AGENTS.md"
   cp -n examples/pi/reply-in-slack-thread.ts "$project_dir/.pi/extensions/"
   t3 project add "$project_dir" --title "Slack support"
   ```

   Use the ID printed by `t3 project add` for `t3.project_id` and set `t3.model` to an
   available Pi model and instance, using `config.example.yml` as a guide.
4. If the project is untrusted, open Pi in the project directory and run `/trust` after
   reviewing its files. Use the same agent configuration directory as the T3 provider. For a
   sandboxed provider, put the prompt and extension where that Pi process can read them. See
   [how Pi discovers extensions](https://docs.pi.dev/latest/extensions).
5. [Get a T3 MCP grant](t3-mcp-auth.md) for the responder's configured runtime mode. When
   testing from Slack with the default supervised mode, open the resulting T3 thread and
   approve the reply tool call. Pi's extension tools require approval in that mode.

## Reply tool

The extension registers `reply_in_slack_thread` with a single required string argument,
`message`. A successful call returns a text block whose content is exactly
`Message emitted for forwarding.` The tool runs without Slack credentials and supplies no
channel or thread ID. The responder owns the Slack token and routes by its saved thread mapping.
For another provider, implement the same contract with its tool SDK and confirm T3 reports the
completed activity described in [Finding replies](t3-protocol.md#finding-replies).
