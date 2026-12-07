To build the application run: `task build`

Configuration is managed by CUElang. The schema is in `internal/config/config.cue` and is embedded in the binary.

Run `task test` and `task test:blackbox` before finishing a change. [docs/adr/0003-black-box-tests-first.md](docs/adr/0003-black-box-tests-first.md) owns how to test: through the black box by default, with unit tests only where it allows them, and fakes changed only to match observed behaviour.

[docs/t3-mcp-auth.md](docs/t3-mcp-auth.md) owns how to get, check and renew the T3 MCP token; update it when the `t3-auth` command or T3's sign-in changes.

[docs/slack-app.md](docs/slack-app.md) owns the Slack app's scopes and event subscriptions; update it when the responder starts using another Slack API method or event.

[ARCHITECTURE.md](ARCHITECTURE.md) owns how the responder is built and why; keep it to what is true now. [docs/t3-protocol.md](docs/t3-protocol.md) owns the T3 and Slack protocol rules and is the one place for observed T3 behaviour. [TODO.md](TODO.md) is the one list of open work; remove an item when it is done.

[docs/adr/0005-docs-say-what-is-true-now.md](docs/adr/0005-docs-say-what-is-true-now.md) owns how to write the docs: where each fact goes, what to write instead of dates and journal notes, what an ADR may hold, and the checks before finishing. Follow it when adding or editing Markdown.

[docs/adr/](docs/adr/) holds the architecture decisions, numbered. Add one when a decision weighs options that span the responder and the systems around it, such as T3 or the agent sandbox.
