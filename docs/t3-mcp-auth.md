# T3 MCP access

The responder calls T3's orchestration MCP server (`/mcp`) with an OAuth bearer token. An operator
approves the grant in a browser. The responder is a public OAuth client: it has no client secret,
it uses PKCE, and T3 issues no refresh token. A grant lasts 30 days, so renew it before it expires.

`slack-responder t3-auth begin|finish` runs the flow, which follows
[T3's environment authentication](https://github.com/pingdotgg/t3code/blob/main/docs/internals/environment-auth.md).
The steps hold for the T3 version that [t3-protocol.md](t3-protocol.md) names.

## Before you start

- Run the commands on the T3 host. You need the `t3` CLI there, and the responder binary
  (`task build`).
- Use one T3 origin for the whole sign-in. Mixing origins fails with `invalid_target`. If the
  browser runs on the T3 host, use `http://127.0.0.1:3773`. Otherwise, use an origin both can
  reach, such as `https://t3.example.com`.
- Use a **Supervised** grant with the default `t3.runtime_mode` of `approval-required`.
  The agent can pause for a maintainer's approval in T3. For an unattended agent in a sandbox
  that restricts its filesystem and network access, set `t3.runtime_mode` to `full-access`
  and approve a **Full access** grant. The sandbox then supplies those restrictions.

## Get a token

1. Register the client and create the approval link:

   ```bash
   ./bin/slack-responder t3-auth begin --origin http://127.0.0.1:3773
   ```

   Use your chosen origin in `--origin`. The command reads its OAuth metadata and registers
   the public client "Slack Responder" with the redirect URI `http://127.0.0.1:3878/callback`,
   then prints the approval link. It saves the PKCE verifier and OAuth state to
   `~/.config/slack-responder/t3-auth-state.json` with mode 0600. Running `begin` again
   replaces that state, so only the newest link can be finished.

2. Issue a one-time sign-in code for the approval page:

   ```bash
   t3 auth pairing create --ttl 10m --label slack-responder
   ```

   Leave out `--scope`. A full-access grant needs a sign-in code with T3's standard scopes.
   A code limited with `--scope orchestration:read --scope orchestration:operate` can only
   approve Supervised; the page then says "That pairing code cannot grant this access".

3. Open the approval link exactly as printed, paste the code, and choose the access level
   for your runtime mode.

4. The browser is sent to `http://127.0.0.1:3878/callback?code=…&state=…&iss=…`. Nothing listens
   there, so the page fails to load. That is expected. Copy the full URL from the address bar.

5. Exchange the code:

   ```bash
   ./bin/slack-responder t3-auth finish --redirect-url '<the copied URL>'
   ```

   `--redirect-url-file <path>` reads the URL from a file, and `--redirect-url -` reads it from
   stdin. `finish` checks the state and the issuer, then exchanges the code with the PKCE
   verifier. It writes the token to `~/.config/slack-responder/t3-token` with mode 0600, and its
   expiry, as an RFC 3339 time, to `t3-token.expires` next to it. It deletes the state file and
   prints the expiry date and the granted scope. It never prints the token.

The client asks only for `orchestration:read orchestration:operate`. A full-access grant also
carries `settings:write source-control:write`; a Supervised grant carries only the two
orchestration scopes.

## Configure the responder

- **Token:** set `t3.token_file` (for example `~/.config/slack-responder/t3-token`; a leading
  `~/` expands), or set the `T3_MCP_TOKEN` variable, which wins when both are present.
- **Endpoint:** `t3.mcp_url` defaults to `http://127.0.0.1:3773/mcp`. A token approved through
  another origin for the same T3 also works at the local endpoint, so the responder on the host
  can keep the default.
- **Startup check:** the responder reads the token once, at startup. It connects to T3, checks
  that the grant exposes `t3_thread_launch`, `t3_thread_send` and `t3_thread_read`, and exits if
  any of that fails.
- **Expiry warnings:** at startup the responder logs when the token in `t3.token_file` expires,
  read from the `.expires` file next to it. From 7 days before the expiry it logs a warning, at
  startup and daily, and after the expiry an error. Without the `.expires` file it logs a warning
  that it is not checking; renewing the token writes the file. A token from `T3_MCP_TOKEN` is not
  checked.

## Check a token

Send an MCP `initialize` request. The token goes through stdin, so it stays out of process
arguments:

```bash
printf 'Authorization: Bearer %s' "$(cat ~/.config/slack-responder/t3-token)" |
  curl -sS -H @- -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"check","version":"0"}}}' \
    http://127.0.0.1:3773/mcp
```

A working token returns `"serverInfo":{"name":"T3 Code",…}`.

## Renew and revoke

- **Renew:** repeat the steps above before the expiry date. `finish` overwrites the token file
  and its `.expires` file; restart the responder afterwards.
- **Renew when the inbox is empty:** a message retried across a renewal may reach T3 twice
  ([t3-protocol.md](t3-protocol.md#launch-and-send)).
- **Revoke:** grants are T3 sessions with `subject: mcp-client`. Find them with
  `t3 auth session list` (look for client "Slack Responder | bot") and revoke an old one with
  `t3 auth session revoke <id>`. Renewing does not revoke the previous grant.

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `runtime_mode_escalation_denied` when launching a thread | The grant's ceiling is below `t3.runtime_mode`. Approve again at the matching level. |
| "That pairing code cannot grant this access" | The code was issued with `--scope`. Issue one without it. |
| "This sign-in link sends you to an address the app did not register" | The link was altered or comes from another registration. Use the link `begin` printed, unchanged. |
| `invalid_target` | Two origins were mixed within one sign-in. Start again with `begin`. |
| `redirect state does not match` | The URL belongs to an older `begin`. Run `begin` again and finish with the new link. |
| `invalid_mcp_credential` (401) on `/mcp`, or the responder logs "T3 rejected the MCP token" | The token expired or was revoked. A token from `t3 auth session issue` also fails here; only OAuth grants work. Renew the token and restart the responder: Slack messages that arrived meanwhile wait in its inbox and go to T3 then. |
| The sign-in code is rejected | It expired (`--ttl`) or was already used. Issue a new one. |

For a browser that cannot reach a T3 origin directly, signing in through an SSH port forward
is a [TODO.md](../TODO.md) item.
