# ADR 0001: Shared Slack files reach the agent through a responder-owned folder

- **Status:** Accepted and implemented on 2026-11-22. Verified with the fake Slack and the real T3:
  the agent opened a screenshot from its conversation's folder with `read`, and found a warning
  with `rg` in the middle of a 128 KB log that the preview left out. Amended by
  [ADR 0002](0002-slack-envelope-visible-in-t3.md), which moves a file's path from the
  `path="…"` attribute into a Markdown link or image.
- **Scope:** the Slack responder, the OpenShell sandbox it used and the Slack support project's
  agent prompt.

## Context

The responder gave the agent part of a shared Slack file:

- **Images** went to T3 as image attachments, which the model sees.
- **Text files** went into the `<slack>` envelope, within 40,000 bytes per message. A longer
  file kept its first quarter and its end; the middle of a long log was lost.
- **Other files**, such as PDFs and archives, were described by name, type and size only.

The agent should be able to read a whole file of any type. These facts constrain how, as
observed on 2026-11-22 with T3 Code 0.1.10 and OpenShell 0.1.8:

- **One sandbox for every support thread.** T3 starts Pi through a wrapper that runs
  `openshell sandbox exec` in the same sandbox for work directories under a shared workspace
  root. The wrapper receives the working directory and `--mode rpc` without a T3 thread ID.
- **The sandbox sees three folders.** The repository shortcuts and documentation are mounted
  read-only and the support project read-write, each at its host path. The Landlock policy has
  `read_only` and `read_write` path lists, and lists the shared workspace root as read-only.
- **Mounts are fixed when the sandbox is created.** `openshell policy set|update` changes a
  running sandbox's policy. Adding a mount requires recreating the sandbox, which wipes the
  directory that holds the Pi sessions.
- **The sandbox user and host service account have the same UID.** T3 and the responder run
  as that host account. The mount list, read-only mounts and mode bits separate the agent from
  host files.
- **T3 attachments are paths Pi can't open.** For each attachment T3 appends
  `[Attached file "<name>" is saved at: <host path>]` to the message, plus
  `(text extracted to: <path>.txt)` for docx, xlsx, pptx, odt, ods, odp, rtf, epub and ipynb.
  Only images are also passed to the model as data.
- **T3's attachments folder is flat and shared.** The T3 data directory's attachments folder
  holds the attachments of every thread in every project as
  `<thread segment>-<random UUID>.<ext>`, next to pending uploads (`pending-<UUID>`). Sending
  copies a pending upload into the thread, and T3 lists the folder only to sweep expired pending
  uploads, ignoring a listing error. A separate sandbox already mounts this folder read-only.
- **Pi's `read` tool shows images to the model.** It reads PNG, JPEG, GIF, WebP and BMP files
  and returns them as image content. In a T3 thread on the sandboxed Pi instance with
  a vision-capable local model, the agent opened a PNG from a folder the
  sandbox mounts and quoted its text word for word. The base64 image stays in the tool item's
  text in T3, which the poller skips because the tool name comes first.
- **`t3_thread_send` deduplicates by `clientRequestId`.** Sending the same request twice with
  the same token returned the same `messageId` and left one message in the thread. The
  `messageId` embeds the grant's client ID, so a retry after a token renewal may not be
  deduplicated. `t3_thread_send_attachments` has no retry key at all.
- **The agent works for anyone in the allowlisted channels,** and `reply_in_slack_thread` can
  post whatever it reads. It must not reach maintainers' T3 attachments, and should not reach
  another conversation's files, which may come from a private channel.

## Decision drivers

1. The agent can read a whole file of any type.
2. It can read only the files of its own conversation.
3. A file has the same path in the sandbox and on the T3 host, so maintainers and host-side
   agents can open the path the agent was given.
4. It works with today's shared sandbox and with a future sandbox per thread.
5. It doesn't depend on T3 internals, and stays safe across retries and restarts.
6. Operating cost: sandbox recreation, cleanup and disk use.

## Options

### 1. Mount T3's attachments folder

Mount T3's attachments folder read-only at the same path, as the separate sandbox does, and
send every file as a T3 attachment (`type: file` for non-images, up to 50 MB).

- **For:** the smallest responder change; T3's "saved at" path just works; files show as
  attachments in the T3 UI; T3 extracts the text of office documents; the model sees images
  without a tool call.
- **Against:** the agent can list and read every T3 attachment of every project, including
  files maintainers paste into private T3 threads. Hiding the listing with mode `0311` also
  hides it from T3's pending-upload sweep, which then stops silently and lets pending copies
  pile up. At most 8 attachments per message, all through `t3_thread_send_attachments`, which
  has no retry key.

### 2. A responder-owned folder, mounted read-only at the same path (chosen)

The responder saves each forwarded file into a folder per conversation, and the sandbox mounts
the parent folder read-only at its host path. The agent opens files with its own tools, images
included.

- **For:** the agent sees Slack files only; any type, whole; no T3 attachment tools, limits or
  missing retry key; the same path opens on the host; maps directly onto a sandbox per thread.
- **Against:** a new folder, cleanup and disk use to manage; the sandbox must be recreated
  once; the responder must run on the sandbox's host; the model sees an image only after the
  agent opens it, and the T3 UI shows paths rather than attachments.

### 3. Write into the support project

Save files in a `.slack-files/` subdirectory of the support project, which the sandbox already
mounts read-write.

- **For:** no sandbox recreation; usable today.
- **Against:** runtime data in a git checkout that is also the T3 project folder; the agent can
  edit and delete the files; every conversation's files are listable. Fit for a trial only.

### 4. Upload each file into the sandbox

Run `openshell sandbox upload` into the sandbox's `/tmp` when forwarding a message.

- **For:** no mount and no recreation.
- **Against:** ties the responder to the `openshell` CLI and the sandbox name; `/tmp` is
  read-write and shared by every conversation; files vanish when the sandbox is recreated; the
  path differs from the host's.

### How the options fare with a sandbox per thread

A sandbox per thread would mount only that thread's files. That needs the thread's files in a
folder of their own, which exists before the sandbox is created and which the host can find
from the T3 thread.

| Option | Shared sandbox (today) | Sandbox per thread |
| --- | --- | --- |
| 1. T3's attachments folder | Exposes every T3 attachment | Not possible while the folder is flat (see proposal 1) |
| 2. Responder-owned folder | Isolated by unlistable parent and random names | Mount the conversation's folder only |
| 3. Support project | All conversations' files, writable | The project folder is still shared |
| 4. Upload into the sandbox | All conversations' files in `/tmp` | The sandbox may not exist until T3 starts the turn, after the send |

## Decision

Option 2, for every shared file, images included. The responder keeps shared files in a folder
of its own, mounted read-only into the sandbox at the same absolute path, so the path in the
envelope opens in the sandbox and on the T3 host alike. It no longer sends T3 attachments.

- **Folder.** The `files.dir` setting names a folder on the host owned by the responder's
  service account. The sandbox bind-mounts it with
  `source` and `target` both set to that path and `read_only: true`, and the policy lists it
  under `read_only`.
- **Layout.** `<files.dir>/<conversation folder>/<Slack file ID>-<name>`. Each conversation
  folder has a random 128-bit name, recorded in the responder's database against the
  conversation. The responder creates it before the conversation's first send.
- **Isolation in the shared sandbox.** `files.dir` has mode `0311`: the agent can open a path it
  was given but can't list the conversation folders, and the read-only mount stops it changing
  the mode. The responder never lists the folder; it finds conversation folders in its database,
  and deletes one file by file, because `os.RemoveAll` opens the parent. Host processes running
  as the service account cannot list it without elevated privileges. Conversation folders are
  `0700` and files `0600`, so other host users can't open them.
- **What is saved.** Every file the responder forwards, from the message and from the earlier
  messages a mid-thread mention brings in, of any type, up to 50 MB each. A file is written to a
  temporary name and renamed, so a retried send rewrites it in place.
- **Envelope.** Every saved file's `<file>` tag gets `path="…"`. A text file keeps a preview of
  its start and end inline (`files.text_bytes`, 8,000 bytes per message), so a small file needs
  no tool call. The agent opens the path with `read`, which shows images to the model, or with
  `rg`, `head`, `tail` and `sed` for long logs.
- **Retries.** Every message goes out with `t3_thread_send` and its `clientRequestId`, which T3
  deduplicates, so the responder needs no check of its own before resending.
- **Retention.** A conversation's folder is deleted `files.keep` (30 days) after its last
  activity. A later message in that conversation gets a new folder; older messages point at a
  path that is gone.
- **Without `files.dir`,** files are described by name, type and size, with the text preview
  only.
- **Agent prompt.** The project's `AGENTS.md` explains the `path` attribute and the
  preview.

## Consequences

- The agent reads whole files of any type, including the middle of long logs and images.
  PDFs are still hard to read: T3 doesn't extract their text, and the sandbox image has no
  `pdftotext`. Adding `poppler-utils` to the image fixes that.
- The model sees an image only after the agent opens it, which costs a tool call and depends on
  the agent deciding to look.
- The agent can't reach maintainers' T3 attachments. It could still open another conversation's
  file if it learned the full path, which appears only in that conversation's messages.
- The sandbox must be recreated once to add the mount, which wipes the Pi sessions. That was
  accepted for this change.
- The responder must run on the host that runs the sandbox, because the folder is a bind mount.
- Maintainers see the paths in the T3 message, not attachments in the T3 UI.

## Future proposals

### 1. A folder per thread in T3

Proposed upstream to T3 Code: store a thread's attachments in `<attachments>/<thread>/` and
pending uploads in `<attachments>/pending/`, so the sweep lists only `pending/`.

- In the shared sandbox, an unlistable attachments root would then isolate threads without
  breaking T3, and a sandbox per thread could mount just `<attachments>/<thread>/`.
- Option 1 would become viable: the responder could send every file as a T3 attachment, gain T3's
  UI and document text extraction, and drop its own folder.
- The same proposal could add a `clientRequestId` to `t3_thread_send_attachments`, which today
  has no retry key.

### 2. A sandbox per thread

Each T3 thread gets its own sandbox, which mounts only that thread's files. For option 2 this
needs:

- **The thread's identity in the wrapper.** The Pi launcher sees only the working directory and
  `--mode rpc` today; T3 would have to pass the thread ID to the provider process, for example in
  an environment variable.
- **A host-side way from the thread to its folder.** The conversation folder names are random,
  so the responder would publish an index outside the mounted folder (for example
  `<files.dir>.index/<thread ID>`, a link to the folder), or derive the names with a keyed hash
  the agent doesn't know.
- **The folder before the sandbox.** The responder already creates it before the first send,
  which is what starts the turn.
- **The same path.** Mount the conversation folder at its host path, as today.

Pi sessions, the uploaded models, MCP config and extensions would then live per sandbox, and
each running thread would cost a sandbox.
