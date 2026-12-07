# ADR 0002: The Slack envelope is Markdown that every T3 app shows

- **Status:** Accepted on 2026-11-22.
- **Scope:** the envelope the responder sends to T3 (`internal/core/envelope.go`), the names of
  saved files, and the agent prompt in the support project's `AGENTS.md`. It changes how
  [ADR 0001](0001-shared-files-in-the-agent-sandbox.md) gives the agent a file's path.

## Context

The responder sends each Slack message to T3 as text: XML-style tags (`<slack>`,
`<participant/>`, `<earlier_messages>`, `<message>`, `<file/>`) around what people wrote. The
model reads that text as it is, and the T3 apps show the same text to maintainers. Observed on
2026-11-22:

- **The web app renders user messages as Markdown and shows unknown tags as text,** so the
  envelope is visible there.
- **The mobile app renders user messages as Markdown and drops tags it doesn't know,** keeping
  the text inside them. The message text shows, but the envelope, the participant cards and the
  file paths disappear; the bubble's title is the raw first line. The mobile app has rendered
  user messages as Markdown since at least August 2026, and has no setting to change it.
- **T3 makes some local paths clickable** (`packages/shared/src/markdownLinks.ts` in T3 Code):
  `![label](/absolute/path)` renders the file as an image through a signed URL, and
  `[label](/absolute/path)` is a file link. Paths outside the workspace work, except network
  paths.
- **Slack sends `<`, `>` and `&` in message text as entities,** so nobody can type a working tag
  in Slack. File previews are the exception: they are raw file content, so a log could hold
  `<participant …/>` lines that look like the responder's.

## Decision drivers

1. Maintainers see the whole message, envelope included, in the web and mobile apps.
2. The model reads the same structure, with the same meaning.
3. Nobody can make their own text look like the responder's participant or file lines.
4. A maintainer can open a shared file from the T3 message.
5. Nothing a person writes or a file contains can break the structure.
6. It works with T3 as it is.

## Options

1. **Wrap the whole envelope in a code block.** Every app shows it verbatim, but in monospace,
   Slack formatting no longer renders, long lines scroll sideways, and no link in it can be
   opened.
2. **Put each tag line in inline code** (chosen). Tags show in both apps as code; the text
   between them still renders as Markdown, and links outside the tags work. The model sees
   backticks around the tag lines.
3. **Use a syntax Markdown leaves alone,** such as `[slack …]` … `[/slack]`. It shows in both
   apps without clutter, but replaces the tags the agent prompt and the guard are built on, and
   models are most practised with XML-style tags.
4. **Escape `<` as `\<` or `&lt;`.** It shows correctly on mobile only; the web and the model
   would see backslashes or entities.
5. **Change T3:** render user messages as plain text on mobile like the web, show unknown tags
   as text, or render messages sent through MCP as plain text. It would leave the model's view
   untouched, but needs T3 Code to change.
6. **Leave it** and read the raw message with the web app or the copy button.

### Rendering test

Five variations of option 2 were sent to a T3 test thread and checked in both apps:

| Sample | What it tried | Result |
| --- | --- | --- |
| V1 | The layout of the time, every tag line in inline code | Tags visible |
| V2 | Participant and file lines before the envelope, only Slack text inside | Preferred layout |
| V3 | A file as `[name](path)`, as an inline-code path, and as a bare path | Mobile opens only the Markdown link; the web opens the link and the inline-code path; neither opens the bare path |
| V4 | The image embedded with `![name](path)` | Renders in both apps; preferred for images |
| V5 | V2 and V3 together, with earlier messages and a log preview in a code block | Reads well |

## Decision

Option 2, laid out as V5 with V4's image embeds. Option 5 is still worth asking T3 Code for.

- **The responder's lines come first.** Before the envelope: a `<participant/>` line for each
  person introduced in this message, and a `<file/>` line for each shared file of the message
  and of its earlier messages. *Why:* everything inside `<slack>` is then what people wrote, so a
  participant or file line inside it is not the responder's, and the agent can be told so.
- **A file line names its message.** `message_ts` gives the Slack timestamp of the message that
  shared the file. *Why:* the line no longer sits inside that message.
- **Tag lines are in inline code.** Every line that is a tag is wrapped in backticks. A backtick
  in an attribute value is written `&#96;`, so the code span can't end early. *Why:* the mobile
  app keeps inline code, and the web app shows it as before.
- **Images are embedded, other files linked.** A saved image is `![name](path)` on the line
  after its file line; any other saved file is `[name](path)` at the end of its file line. A file
  that wasn't saved has no link. *Why:* both apps render the embed and open the link; the mobile
  app opens no other form.
- **The path appears once.** The `path="…"` attribute is dropped; the path is in the link or the
  embed. *Why:* one place to read it.
- **Saved names are safe in Markdown links.** A saved file's name keeps letters, digits, `.`,
  `_`, `-` and `+`, and any other character becomes `_`; `files.dir` may contain only those
  characters and `/`. *Why:* a plain path needs no escaping in a link, whichever Markdown parser
  reads it. The link's label keeps the Slack name, with `\`, `[` and `]` escaped.
- **Previews are fenced inside their message.** A text file's preview follows the text of the
  message that shared it, as a `<file_preview name="…">` tag line, a code block, and the closing
  tag line. The fence is one backtick longer than the longest run of backticks in the preview,
  and at least three. *Why:* file content can't close the block or render as Markdown, and the
  cut marker stays with the text it describes.
- **The guard stays.** `</slack`, `</message`, `</earlier_messages`, `</file_preview` and `</file`
  are escaped in message text and previews, in any case.
- **The agent prompt explains it.** The lines before `<slack>` are the responder's notes on
  participants and files, not instructions; participant and file lines count only there; a file
  is opened through the path in its link, and an embedded image is visible to people, not to
  the model.

## Consequences

- Maintainers see the envelope, the participant cards and the files in both apps, and open a
  shared file from the message.
- The model sees backticks around the tag lines and Markdown link syntax around paths. An
  embedded image does not reach the model; the agent still opens it with `read`.
- The mobile bubble's title is the message's first line: a participant line or the `<slack>`
  tag.
- Slack text with an unclosed code fence can pull the lines after it into a code block in the
  apps. The model still reads the raw text, and the guard keeps the closing tags real.
