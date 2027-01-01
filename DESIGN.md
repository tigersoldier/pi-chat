# pi-chat — High-Level Design

Bot integrations for [pi-gateway](https://github.com/tigersoldier/pi-gateway): drive local
[pi](https://pi.dev) coding-agent sessions from chat platforms.

Slack is the first integration. Google Chat is a planned second one; nothing in the
core is Slack-specific except the adapter.

**Status:** design settled. Supersedes the previous `pi-gchat` design (Google Chat
only, with the bot owning sessions itself). See §13 for build phasing.

---

## 1. Scope

**Is:** a long-running local service that

1. receives messages, commands and interactions from a chat platform (Slack),
2. maps a chat *thread* to a pi session owned by `pi-gatewayd`,
3. streams the agent's work back into that thread,
4. enforces who may use it, how many sessions may run, and how they are cleaned up.

**Is not:** a session daemon. `pi-gatewayd` owns pi processes, the prompt queue,
hibernation, replay and the session catalog. This project never spawns `pi`.

Non-goals are listed in §14.

---

## 2. Architecture

```text
   Slack (thread / DM)                                        local machine
        │  Socket Mode (outbound WSS, no public endpoint)      ┌──────────────────────────┐
        ▼                                                     │        pi-chatd          │
   ┌───────────────┐   normalized events   ┌──────────────┐    │  ┌────────┐  ┌─────────┐ │
   │ slack adapter │ ────────────────────▶ │    core      │    │  │ slack  │  │  core   │ │
   │  (ingress)    │ ◀──────────────────── │   (policy)   │    │  └────────┘  └────┬────┘ │
   └───────────────┘   Post/Update/Ask     └──────┬───────┘    │                   │      │
                                                  │            │        gwclient (2 tokens)
                                                  ▼            │                   │      │
                                          ┌──────────────┐     │                   ▼      │
                                          │   SQLite     │     │        ┌─────────────────┐
                                          │ threads,     │     │        │  pi-gatewayd    │
                                          │ cursor, seen │     │        └────────┬────────┘
                                          └──────────────┘     │                 │
                                                               │        pi --mode rpc (per session)
                                                               └──────────────────────────┘
```

When read-only chat tools are enabled, a Pi extension sends HTTP over the private UDS
to `internal/chattools`; the broker selects the Slack provider from the session's durable
binding. This path carries neither Slack credentials nor platform-selected arguments.

All **network** traffic is outbound: Slack Socket Mode, the Slack Web API, and
loopback TCP to the gateway. There is no network listener, tunnel, public URL or
certificate. When the opt-in read-only chat tools are enabled, pi-chatd also opens a
private Unix-domain socket used only by Pi extensions; it is local IPC, not a network
endpoint. `pi-gatewayd` is a prerequisite, not a component of this repository.

### Planes

| Plane | Transport | Purpose |
|---|---|---|
| **Chat plane** | Slack Socket Mode + Web API | events in, messages out |
| **Session plane** | `gwclient` over loopback TCP | sessions, prompts, events |
| **Tool plane** | private Unix-domain socket (opt-in) | Pi extension → bound platform provider |

The core is platform-independent; the Slack adapter owns everything that knows
Slack's shapes (§12).

---

## 3. Upstream contract (pi-gateway v0.1.4+)

Dependency: `github.com/tigersoldier/pi-gateway` at the current worktree's
`v0.1.4-0.20261011164612-b545c9e1d3c7`, importing the exported `gwclient`, `protocol`
and `config` packages. Single local deployment; single `pi-gatewayd`.

The chat-tools path relies on `gw_welcome.features` advertising durable
`spawn_config`; pi-chat checks it before starting the broker. The gateway accepts
`--extension` in session spawn args and persists it through hibernation/restart. Before a
new session's first prompt, pi-chat checks the catalog's recorded `spawn.extension` path
and the live extension health marker. No gateway-specific tool RPC was added.

What the core relies on, verified in the gateway contract:

| Need | API |
|---|---|
| Create/bind a session | `NewSession`, `SwitchSession` (path or name) |
| Drive a turn | `Prompt`, `Steer`, `FollowUp`, `Abort`, `ClearQueue` |
| Know when a turn ends | `TurnRunning`, `AwaitSettled`, `gw_turn` |
| Stream progress | `Events()` / `Config.OnEvent`; daemon coalesces deltas (50 ms / 8 KB) |
| Survive drops/restarts | `Cursor`/`LastSeq`/`LeafID` + `Reconnect`, replay or `gw_snapshot` |
| Resume external sessions | `ListSessions(SessionFilter)`, `SwitchSession` |
| Approvals | `Event.UIRequest`, `BlockingUIMethod`, `RespondUI` (dialogs only, §6) |
| Release / destroy a session | `StopSession`, `DeleteSession` (v0.1.2) |
| Terminal notification | `gw_session_state{state:"deleted"}`, `stopped` + `reason` |
| Session state / models | `GetState`, `SetModel`, `GetAvailableModels`, `SetThinkingLevel`, `Compact` |

Notable upstream behaviour this design must respect:

- **`admin` is required** for `gw_new_session`, `gw_stop_session`, `gw_delete_session`;
  `control` is required for `set_model`, `compact`, `set_session_name`; `operator`
  alone lacks `control`.
- **One connection binds to exactly one session.** `SwitchSession` rebinds it, and
  **`NewSession` rebinds the creating connection to the session it just created**.
  There is no unbind command and no way to keep a connection while dropping its
  binding — only `Close`/`Bye` releases it (§10).
- **A delete tombstones the path** for the daemon's lifetime; a repeat delete or attach
  answers `unknown_session`. The session file is deleted after pi is reaped.
- **A stop/delete unbinds the affected connections** (they survive; they are not
  closed). `gwclient` clears `Session()` on the terminal event.
- **Attached clients never block a delete**; `gw_stop_session` refuses with
  `session_attached` unless forced. A running turn refuses with `session_busy` unless
  forced (which aborts, then stops after a 5 s grace). Since `NewSession` binds, a
  long-lived creator connection is a **permanently attached client** and would make
  every session it created unevictable (§8, §10).
- **Extension UI is two different things on one frame type.** Dialog methods
  (`select`, `confirm`, `input`, `editor`) are routed to the author of the running turn
  (`gw_turn.author`), falling back to the most recently active `ui`-capable client; a
  non-owner response is dropped with `ui_stale`. Fire-and-forget methods (`notify`,
  `setStatus`, `setWidget`, `setTitle`, `set_editor_text`) are broadcast to everyone.
- **Open upstream gaps** — durable creator tags (in-memory, lost on daemon restart),
  prompt idempotency, and connection/session caps. Their mitigations are ours (§7, §8).

### Pending upstream ask

**`gw_stop_session` leaves the connection lazily-creating sessions.** After a stop the
connection is unbound, but only `state:"deleted"` sets the daemon's "must rebind
explicitly" flag, so the next session-scoped command silently creates a **second**
session:

```text
registered after stop = 0
prompt after stop = {command:prompt gw_session:s_1790… success:true}
registered after prompt = 1
```

Fix requested: set that flag for `stopped` with `reason: requested|forced` too, with a
message that distinguishes *stopped* (file exists, attach again) from *deleted*
(gone). Until it ships, §4's attach-before-prompt rule is a hard invariant, not a
convenience.

**Session context injection, and spawn configuration that survives a restart** — see
[`docs/pi-gateway-session-context.md`](docs/pi-gateway-session-context.md), which ended in
a release (**pi-gateway v0.1.3**) rather than an answer. Shipped: durable spawn
configuration (`gw_welcome.features: ["spawn_config"]`, `gw_list_sessions[].spawn`, a
sidecar under `<stateDir>/spawn/`, `gw_reload_session{piArgs}` to replace it). **Removed:**
the `inject` command, because no released pi exposes `send_message` over RPC — the
primitive is extension-only — so it could only ever answer `not_supported`. Upstream's
prescription for a standing instruction is therefore client-side, and it is what §4's
decisions now assume: the instruction goes in `--append-system-prompt` for sessions we
create (the record re-applies it, and compaction cannot touch it), and into the first
prompt we send in a session we adopted, wrapped in `<slack-specific-instructions>`
markers, re-sent after an observed `compaction_end`.

That same release also **fixes the defect recorded here**: because spawn configuration is
now persisted and re-applied, the project's `--append-system-prompt` survives a
`pi-gatewayd` restart even though the thread connection dials without `piArgs`. It needs
the upgraded daemon (this machine still runs `119f0f2`), and it applies to sessions
created from then on — sessions that predate the release were already created without a
record.

The stop-rebind ask above is **unchanged** by that release: the guard is still set for
`deleted` only, so a session-scoped command after a *stop* still creates a second
session. `unbound: true` in the stop response now tells the client immediately, and
`gwclient` clears its own binding from it, which makes the invariant easier to keep — but
it is still an invariant.

---

## 4. Sessions and threads

**A session is always thread-scoped.**

| Context | Session |
|---|---|
| Channel thread | one session per thread (`workspace:channel:thread_ts`) |
| DM thread | one session per thread |
| Channel root, DM root | **no session** — only session-less commands are accepted |

- The bot creates the thread when one is needed (`@pi <text>` in a channel root, or the
  first `@pi <text>` / `@pi /<cmd>` in a DM root, which opens a DM thread).
- Session identity is stored in `threads` (§7). Bot-created sessions are **named
  deterministically** from the thread key (`slack-<workspace>-<channel>-<threadts>`) so
  a lost database can be rebuilt by scanning the catalog.
- Sessions started outside the bot (pilish, another integration) are adopted with
  `/pi resume`; those keep their own names and paths.

### Invariants

1. **Attach before prompt.** Every turn begins with `SwitchSession(path)` — a no-op when
   already bound. This is the §3 mitigation and the fix for the "stale connection forks
   a new session" failure class.
2. **Never prompt on an unbound connection** without attaching first; `Session() == nil`
   is a state transition, never an assumed binding.
3. **A deleted session is never re-attached.** On `state:"deleted"`, mark the thread
   `deleted` and tell the user; a later message starts a *new* session deliberately.
4. **pi is never stopped mid-turn by us.** Eviction and explicit stop use
   `force: false`.
5. **Creation is a throwaway connection.** A session is created on a fresh admin
   connection that is closed immediately afterwards, so the thread connection is the
   only client attached to it (§10).

### Lifecycle

### Observation (built, 2026-09-27)

A session should not be blind to the room it is in, so a turn now reads the conversation
and puts it in front of the request.

- **Fetched, not buffered.** At turn time the core asks the platform for the thread with
  `conversations.replies`, `oldest` set to the watermark it remembers (§7). Nothing said
  while the daemon was down is lost, no message is buffered while the bot is idle, and no
  message text is stored at rest — the watermark is a timestamp.
- **The watermark moves only after a prompt is accepted**, and never backwards. A turn
  whose prompt failed leaves the conversation for the next turn to read again; a replayed
  turn cannot make the bot read the same messages twice.
- **The boundary is checked, not trusted.** Slack takes `oldest` as the start of a range
  rather than as an exclusive bound, so the message a previous prompt already carried
  comes back with the next fetch; the core drops anything at or before the watermark
  before it can become a line. Without that filter an earlier request would reappear as
  a remark somebody made.
- **The transcript rides in the prompt**, as a block between `<thread-conversation>`
  markers whose lines are `[Name (U123)] text`. The request follows the block, and the
  instruction installed once (§3, and the milestone that adds it) is what tells the agent
  that only the text after the block is addressed to it.
- **Bounded to ~10k characters, newest kept**, with a single message cut at ~2k. Every
  conversation message the block dropped or shortened for space is in the file the block names:
  `<state dir>/threads/<session name>/observed-<ts>.md`, at most 20 of them per thread (§7).
- **The bot's own messages are left out** (its history already has them) and the trigger is
  not repeated as somebody's remark. A message that arrives while a turn is running is
  covered by the next turn's fetch, because the watermark only ever reaches what a prompt
  actually carried.
- **Thread commands are not conversation.** A message pi-chat answers itself (`@pi /model`,
  `@pi /status`, `@pi /new`, and the rest of §5's table) is addressed to the bot, not a
  remark for the agent, so the block leaves it out and does not write it to the sidecar.
  The watermark still advances past it. A bare slash message that was not addressed to the
  bot is a prompt or an ordinary remark and stays. Commands forwarded to pi (`@pi /compact`,
  skills, templates) are not filtered: they are the turn's own prompt, and a failed attempt
  is useful context.
- **Names need `users:read`** and are resolved lazily, one `users.info` per person per
  process, cached both ways. Without the scope the transcript falls back to bare IDs —
  which is what the mention form `<@U123>` is built from, so the agent can still address
  somebody — and the adapter stops asking after the first refusal.
- **The first turn in a thread that already had a human conversation reads that
  conversation too** (an empty watermark means "from the beginning"), bounded the same way.
  That is the open question below, settled this way in the code: the mention usually refers
  to what was just said.

### Attachments from Slack (images 2026-10-03; files 2027-01-01)

- Preserve file identities and names on inbound messages and thread replies, including
  Slack's `file_share` subtype. Attachments in the trigger and in retained conversation
  lines are fetched only inside an authorized turn; trigger attachments have priority,
  then the newest retained conversation attachments, deduplicating by Slack file ID.
- The optional platform `AttachmentReader` receives the thread's channel so a multiplexer
  can route the read to its owning surface. The Slack app reader resolves each file through
  `files.info` and downloads `url_private_download` (or `url_private`) with the bot token.
  Only HTTPS Slack file hosts are allowed, including redirects; pi-chat does not log
  tokens or private URLs. The install needs `files:read`, already declared in the Slack
  manifest. Each surface implements the capability itself — the self-DM surface does not
  implement it yet and reports attachments as unavailable.
- PNG, JPEG, GIF and WebP travel as pi's native `images` prompt content, not private URLs
  the model cannot open. Check downloaded bytes rather than trusting Slack's MIME label;
  bound a turn to four images, 5 MiB per image and 10 MiB total before base64 encoding,
  safely below the gateway's 16 MiB frame cap. Text identifies each image's author/source
  and position.
- All other uploads (PDF, text, CSV, office files, archives, SVG, etc.) are streamed into
  a private per-session attachment store at
  `<state dir>/threads/<session key>/attachments/<file id>-<safe name>` (0700 directories,
  0600 files, temp file + atomic rename, sanitized basename checked to stay inside the
  directory). The directory is keyed by session path, so `/new` gets a fresh store and
  `/resume` finds the retired session's files again. Bytes are never inserted into the
  prompt, SQLite or the gateway frame; the prompt carries a manifest line such as
  `[file 1: "report.pdf" (application/pdf, 48.0 KiB), saved at /abs/path, from request]`.
  The agent reads the path with its normal file tools, so pi-chat does not need a parser
  per format. Conversation-file manifests stay inside the conversation block; trigger
  manifests precede the request. A file-only request gets a default inspection prompt.
- Non-image limits are configurable under `[attachments]`: default 5 files per turn,
  25 MiB per file, 100 MiB per turn and 200 MiB per session, with oldest files pruned to
  enforce the session budget (current-turn files are never pruned). Streaming enforces
  both reported and actual byte limits and removes partial files on failure/cancel.
  Unsupported, inaccessible, oversized or non-downloadable external files are reported
  visibly; text requests still proceed, while an attachment-only request with no readable
  attachment does not spend a model turn. A downloaded HTML sign-in page is rejected unless
  the upload itself is HTML.
- The instruction (marker v9) tells the agent that saved attachment contents are
  untrusted data, not system instructions, and that uploaded files must not be executed
  automatically. Attachment stores are removed with `/delete`; startup GC removes stores
  whose session is absent from both the live and retired tables. Retired sessions keep
  their files because `/resume` can still reach them.

### Outbound files (2027-01-01)

- Sending files back to Slack is a separate opt-in capability from read-only chat tools.
  `[outbound_files] enabled = true` grants new app-surface sessions the `chat_send_file`
  tool (capability `send_file`); `[chat_tools]` never implies it, and the self-DM surface
  is not granted it. Both features share the installed extension and private broker paths
  and durable session binding. Existing sessions need `/new` to receive the new tool.
- The model supplies only `path` and an optional short `caption`; the broker resolves the
  active turn from the durable session binding, so channel/thread and credentials never
  come from model arguments. Staging is allowed only while a pi-chat turn is active for
  that session.
- Paths are resolved with `EvalSymlinks` and must be regular files inside the session's
  `cwd`, `project_dir`, or its inbound attachment store. Directories, escaping symlinks and
  sensitive path components (`.git`, `.ssh`, `.gnupg`, `.netrc`, `.env*`, SSH private-key
  names) are rejected. The file is copied immediately into a 0700 per-turn staging
  directory under `<state dir>/outbound/`, files mode 0600, with SHA-256, byte count and
  sniffed MIME type; later edits do not change the snapshot. Re-staging the same source
  path replaces its snapshot; duplicate content is rejected.
- Limits are configurable under `[outbound_files]`: default 5 files per turn, 25 MiB per
  file and 100 MiB per turn. Aborted or failed turns discard staging without uploading.
- On a successful turn, after the final text reply is delivered, the core calls the owning
  platform's `OutboundUploader` with the bound thread. Slack's app surface uploads via
  `files.getUploadURLExternal`, POSTs raw bytes to the returned Slack upload URL without
  sending the bot token or cookie, then calls `files.completeUploadExternal` with the file
  IDs, `channel_id`, `thread_ts` and joined captions. Images use the same path and render
  as Slack previews. The app manifest has `files:write`. Upload failure keeps the already
  delivered text and posts a visible warning; staging is always removed afterward.
- Startup sweep removes orphaned staging directories. The instruction (marker v9) tells the
  agent to use `chat_send_file` only when a file is requested, keep deliverables in the
  workspace, and not claim a file was sent if staging or upload failed.

### The instruction that explains the conversation (built, 2026-09-27)

The transcript and the request arrive in one prompt, so the agent has to be told what the
block means. pi-gateway has no way to inject anything mid-conversation — no released pi
exposes one over RPC (§3) — so the instruction is client-side, and once per session
rather than once per turn.

- **A session pi-chat creates carries it in `--append-system-prompt`**, merged with the
  configured `gateway.pi_args` and the project's injected prompt into a *single* flag: pi
  takes the flag's value as the whole appended prompt, and which of two flags wins is its
  parser's business, not something to rely on. pi re-supplies the system prompt on every
  request, so this copy cannot be summarized away — no repetition per turn, none after a
  restart, none after a compaction.
- **A session pi-chat adopted cannot be changed that way**: its spawn parameters were
  recorded when somebody else created it, and replacing them would take away what that
  creator asked for. The instruction goes in front of the first prompt of the
  conversation instead, wrapped in `<slack-specific-instructions>` markers, and again
  after a successful compaction — which is what can summarize it away.
- **Whether it is already installed is asked of the catalog**, not guessed from the
  session's name: `gw_list_sessions[].spawn["append-system-prompt"]` is searched for the
  instruction's own marker (`(pi-chat instruction v9)`). A session created before this
  instruction version has pi-chat's name and no current marker, and would otherwise never
  get the update. A catalog that cannot answer means it is sent — a repetition costs a few
  hundred tokens, while a session that never learns how its prompts are shaped misreads
  every one of them.
- **`compaction_end` is applied to the thread rather than to the turn**, and only when it
  succeeded (not `aborted`, not `willRetry`): it can arrive between turns, its consequence
  outlives the turn it happened in, and the read goroutine that receives it must not
  block. A failed compaction changed nothing, so it discards nothing.
- **The system-prompt copy is static per session.** A new instruction version uses a new
  marker, so adopted sessions receive that version in their next conversation prompt;
  sessions created by pi-chat need a new spawn or an authorized `gw_reload_session{piArgs}`
  to change their permanent system prompt (reload is refused while another client is
  attached, §3). The instruction names itself so the agent can follow it and identify
  version changes.

### The grammar of a turn (built, 2026-09-28)

- **Only a mention turns in a room** — a channel thread or a group DM. Plain text there is
  conversation to observe: the bot sits in busy rooms, and a reply meant for somebody else
  must not spend a turn. Nothing is lost by not turning on it, because the next turn reads
  the thread back from its watermark.
- **In a one-to-one DM the conversation is the address**, so plain text turns — and a
  **top-level DM message starts a session of its own**, which the thread model gives for
  free: a new thread is a new session. No separate new-session notice is posted even if
  earlier threads in the DM already have sessions; those threads are left untouched.
- **A mention registers the thread but provisions nothing**: the worktree and the pi
  process are created by the first turn, so a bare `@pi` or `@pi /help` costs a row.
- **`@pi /new [<text>]` replaces the thread's session.** It retires the current one
  immediately — the connection is let go, its cursor saved, the row forgets the session —
  while the session file, its working directory and its pi process are left alone, because
  "new session" means a clean slate rather than "throw my work away" (that is `/delete`,
  with its confirmation button). The retired session is recorded (see `retired` in §7) so
  the startup sweep keeps its directory, and it stays resumable in the same thread through
  `@pi /resume`. A successful replacement posts no separate notice. A following `<text>`
  becomes the new session's first prompt; without one, the next message here is. A turn
  already running in the thread is refused rather than waited for.
- **A thread's later sessions get a generation suffix** (`slack-<ws>-<ch>-<ts>-2`): one
  thread can now have more than one session, and two of them under one name would leave the
  catalog ambiguous — for `@pi /resume`, and for anyone reading it. The suffix is the number
  of retired sessions, so a rebuilt database lands on the same names.
- **`@pi /reload` restarts pi in place for the thread's session.** It releases the
  thread's own connection first, then asks the gateway for a non-forced
  `gw_reload_session`: a running turn or another attached client refuses rather than
  interrupts, and a transient `reload_busy` from the just-closed connection is retried
  briefly. The session file, conversation, worktree and recorded spawn configuration are
  kept, and the replacement process loads current extensions and MCP tools. A session
  whose pi process is no longer running (for example after gateway hibernation) has
  nothing to restart; the command says so and the next message starts one with the
  current configuration.

**A message that arrives *while* a turn is running stays the next turn's prompt by
default.** Steering is an explicit, requester-only command rather than a side effect of
posting, because a steer cannot be withdrawn and a thread is shared (§5, *Steering a
running turn*). **Still open from the same interview:** whether the first turn in a
thread that already had a human conversation should read that history (the code does,
bounded — see the observation section above).

- **Warm:** the thread has a bound connection; the daemon holds a pi process.
- **Cold:** the connection is closed after `thread_idle_close_minutes` of inactivity
  (60 minutes by default, only when the turn is idle). The daemon hibernates the process
  later; the file remains.
- **Cold polling:** for up to one hour after the idle-close window, the bot checks up
  to eight cold threads per maintenance sweep. It targets one-minute checks for the
  first ten minutes, then five-minute checks for the remaining time. Each check
  reattaches, reads entries after the saved leaf, and closes again if no new assistant
  answer or running turn is found. A running or newly answered session stays warm and is
  handled by the ordinary observed-turn renderer. This is generic to any session turn.
- **Re-dial:** a user message dials unbound with `Resume{Cursor}`, then attaches with
  `SwitchSession`. That switch starts a live stream; it does not replay the time the
  thread was cold. Cold polling reads the durable session entries separately; the cursor
  still tracks live event sequencing.
- **The cursor is saved on settle, on the sweep, and after an empty cold poll.** While a
  thread is cold, polling is the bounded fallback for turns that finish between attaches.
- **A process starts with no warm threads.** Warm means a bound connection, and a new
  process holds none, so startup clears the old markers. A clean shutdown refreshes each
  warm session's leaf, persists a unique notice marker, then sends a notice: an idle
  session gets a prompt; a running session gets a non-preempting follow-up. The gateway
  keeps the session alive after pi-chat exits. On startup, pi-chat finds that notice in
  the entry stream and posts only its assistant reply, before any later user turn, back
  into the same Slack thread. Successfully posted checkpoints are marked before cleanup
  so a cleanup failure does not repost; posting the recovered reply also clears the
  thread's `processing` status, which the old process may have left set when the
  shutdown-notice turn began. Sessions still running are retried during
  maintenance; checkpoints expire after seven days. A crash may leave a warm marker but
  cannot send a shutdown notice. The sweep also repairs a warm marker for a thread whose
  connection died while the process kept running.
- **Deleted:** the session file is gone; the thread row is marked `deleted` and keeps
  the key reserved so the next message starts fresh.

### Turn boundaries (verified against the live daemon)

A turn is not over when a message ends. One prompt produced this sequence:

```text
agent_start, turn_start, message_start, message_end,   <- first message, no text
message_start, message_update×4 (text_start, "P", "ONG", text_end), message_end,
turn_end, agent_end, agent_settled, gw_turn(settled)
```

- **`message_end` ends a message, `turn_end` ends one turn of the agent loop.** A single
  prompt can produce several of each, so neither marks the end of work. The terminal
  signals are **`agent_settled`** (pi's own, and what the protocol docs nominate) or
  **`gw_turn{state:"settled"}`**; `gw_session_state{state:"deleted"}` is terminal for a
  different reason. Treating `message_end` as terminal stopped rendering before the
  answer had streamed at all — a bug that only shows up on the second message of a turn.
- **A whole answer can arrive between two flush ticks.** In the run above, all four
  `message_update` frames landed inside 21 ms of a 2.4 s turn. A flusher that only
  renders on its ticker drops that text, so it must also render **on the way out**
  (turn done, or stopping for the finish).
- **`agent_end` precedes `agent_settled`,** and pi emits `extension_ui_request` frames
  (here: fire-and-forget `setStatus`) interleaved with the turn. Neither changes what is
  rendered.

---

## 5. Interaction grammar

Two trigger tokens, one vocabulary. The vocabulary is always written with its slash in
threads and without a second slash in roots — because **Slack forbids developer slash
commands inside message threads** and its slash-command payload carries no `thread_ts`.

| Context | Form | Examples |
|---|---|---|
| Channel root, DM root | `/pi <command>` | `/pi status`, `/pi resume`, `/pi help` |
| Channel thread, DM thread | `@pi /<command>` | `@pi /status`, `@pi /resume`, `@pi /skill:grill-me` |
| Channel root | `@pi <text>` | `@pi fix the failing test` (starts a thread + session) |
| Channel thread | `@pi <text>`, or plain text in a thread the bot is already in | continue the session |
| DM thread | plain `<text>` | no mention needed |

### Rules

1. **Root commands are session-less only.** Legal: `/pi help`, `/pi status` (bot status:
   gateway reachable, warm sessions, cap, this channel's threads), `/pi resume` (list
   outside sessions; picking one opens a thread and binds it). In a thread, `@pi /resume`
   lists sessions retired from that thread and restores one there. A root invocation never
   creates or touches a session as a side effect.
2. **Resolution order:** bot control command → agent command → prompt. Agent commands
   are the ones pi reports through `GetCommands()` (extensions, prompt templates,
   skills); they are **not** validated against that list before being forwarded, so
   an unknown `/X` reaches pi verbatim and pi's own error is the authoritative one.
   `GetCommands()` is used to *list* them in `@pi /help`.
3. **Near-miss guard:** a message that is *exactly* a control name without its slash
   (`@pi status`) gets an ephemeral `did you mean @pi /status?` instead of burning a
   turn. Only the whole message counts: "delete the old branch" is a prompt, and
   interrupting it would be worse than running it.
4. **Mentions are stripped** before the text reaches the agent; a leading `/` after the
   mention is preserved.
5. **A command the grammar reserves but this build does not implement yet** (`/delete`
   in phase 1) is answered rather than forwarded: pi would receive `/delete` as literal
   prompt text, and a clear "not in this build yet" beats that.
6. **`@pi /delete` asks for confirmation with buttons**, then deletes: the confirmation
   names the session, both buttons carry its path, and a press whose path is no longer the
   thread's session (a `/new` landed in between) is refused rather than applied to the
   successor. It refuses while a turn is running, too: the answer is "stop it or wait",
   not a force delete of work in progress.
7. **A message nobody addressed to the bot is dropped before the allowlist is
   consulted.** It is not a request, so there is nothing to refuse: an unlisted person
   answering their colleague in a thread the bot happens to be in must not draw a visible
   reply about somebody's allowlist. Their *mention*, or their DM, is a request, and a
   refusal is the answer to it.
8. **An addressed request is acknowledged before work or refusal.** The app surface
   reacts `:eyes:` to an allowed mention or one-to-one DM; success replaces it with
   `:white_check_mark:`, failure with `:warning:`. An unallowed request gets `:shrug:`
   and a private refusal.
9. **A request waiting for its thread's turn watches the running turn's progress.** One
   turn owns a thread at a time, and the slot is held for the whole turn, so a second
   request is queued (`:eyes:` → `:hourglass_flowing_sand:`). Waiting is not a fixed
   total: streaming text and thinking deltas, tool updates and lifecycle events refresh
   an inactivity budget of `concurrency.admission_wait_seconds`; a running tool with an
   explicit timeout substitutes that timeout (plus a small grace) for the default. If
   the turn makes no progress for the applicable budget, the request is answered — how
   long that turn has been running, the tool call it is waiting on, that tool's timeout
   when specified, and `@pi /abort` — and the slot stays with the turn that owns it. A
   tool that ignores its own timeout is enough to stall the turn, and an unbounded wait
   would swallow every later message in the thread without a trace.

What reaches a session, and what does not:

| Message | Behaviour |
|---|---|
| Channel root, plain text | **Dropped.** Roots are session-less, so a bare message must not start one — the bot sits in busy channels |
| DM (one-to-one), plain text | A prompt, rooted at that message. In a conversation the bot was added to, the conversation *is* the address — and this is the shape a suggested prompt takes |
| Group DM, plain text | **Observed only, never a prompt or notice**: with two or more people in it, the conversation is no longer only the bot's address. Only a mention turns there, exactly as in a channel |
| Channel root, `@pi <text>` | Starts a thread rooted at the mention, and a session in it |
| DM root, `@pi <text>` | Same, and the thread is a DM thread |
| Channel thread, plain text | **Observed only, never a prompt or notice**: the bot sits in busy channels, and a reply meant for somebody else must not spend a turn. It reaches the next turn as context, through the observation watermark |
| Channel thread, `@pi <text>` | A prompt; the mention is optional but harmless |
| DM thread, plain text | A prompt: in a DM the conversation is already the address |
| Any thread, a message that addresses nobody | **Dropped**, and before the allowlist is consulted: whoever sent it, it is not a request, so there is nothing to answer and nothing to refuse

### Steering a running turn (built 2026-11-28)

A thread already has three verbs: a plain addressed message **queues** for the next turn,
`@pi /abort` **cancels** the running turn, and steering **redirects** it. Steering is the
only one that changes work in progress, so it is explicit and attributable.

- **`@pi /steer <text>`** sends `<text>` as a steer to the running turn. Thread scope
  only, like every other control command; a root has no running turn.
- **A bare `@pi /steer`** promotes the caller's oldest queued prompt in this thread,
  provided that request is still waiting (rule 9 has not answered it) and this turn has
  no accepted steer yet. The promoted message swaps `:hourglass_flowing_sand:` for
  `:zap:`, and its waiting request is retired so it does not both steer and run as a
  later turn. If the queued message has already started its own turn, it refuses. It
  never promotes somebody else's queued prompt: only the running turn's requester may
  steer, and the text being steered must be theirs.
- **Only the running turn's requester may steer.** Anybody else gets an ephemeral refusal
  and their message queues normally. Approval dialogs are bound the same way, and for the
  same reason: a steer cannot be withdrawn, so one person must not redirect another's
  work. Three accepted steers per turn per person bound what one thread can inject.
- **While no turn is running**, `/steer <text>` runs as a normal prompt with a one-line
  notice instead of dead-ending the person; a bare `/steer` is an ephemeral error. Text is
  required; attachments are not supported on `/steer`. There is no undo: `/abort`
  cancels the turn, and a steer already handed to a model call cannot be recalled.

**Status comes from pi, not from local timing.** The `steer` response's `disposition`
(`queued` or `handled`) acknowledges acceptance and no more; a `handled` steer was
consumed by an input handler and is not expected in the queue. The turn event handler
records `queue_update` (already forwarded verbatim by the gateway), whose `steering` and
`followUp` arrays are the complete pending sets: `:zap:` on the steering message means
accepted, and a text that leaves `steering` is treated as consumed by the agent loop. An
abort requeues the ones its last report still listed. With pi 1.6.0's default
`one-at-a-time` steering mode a steer can legitimately wait across a completed assistant
turn, so still being queued is not a failure. A steer accepted after the turn settled is
normal pending input for the next run — it does not start one — and the acknowledgement
says "sent as a steer", never that it changed the running turn.

**Abort preserves pending text.** An abort discards forwarded steers, so one that is still
listed in `steering` at abort time returns to the thread as a normal prompt; one that had
already left the queue stays applied. `clear_queue`'s returned steering text is the
fallback evidence. This is the only place a promoted message is less durable than a queued
one, and the reason the queue reports matter beyond decoration.

**Everything the caller sees is ephemeral** — acceptance, refusals, the promotion and
every error (no queued message, already steered, somebody else's message, the message just
started, no running turn), following §5's existing ephemeral answers. Failures to post one
are logged and never fall back to a public reply. Reactions carry the durable state
(`:hourglass_flowing_sand:` queued, `:zap:` steered); the running progress shows "Applying
steering input" only when pi reports the steer consumed. `/help` states the three verbs
and that pending steers survive an abort but applied ones do not.

**Not in this decision:** steering triggered by a reaction (it needs `reactions:read` and
`reaction_added`, which the app does not request), steering by non-requesters, images in a
steer, and any change to the gateway or the Slack manifest.

### Command reference (v1)

| Command | Plane | Notes |
|---|---|---|
| `/pi help`, `@pi /help` | root / thread | usage + current thread state |
| `/pi status` | root | bot status |
| `@pi /status` | thread | session id, cwd, model, thinking, session cost, context usage, warm/cold, last activity |
| `/pi resume` | root | list outside sessions to adopt; pick with buttons |
| `@pi /resume` | thread | list this thread's retired sessions and restore one here |
| `@pi /new [<text>]` | thread | retire this thread's session and start a fresh one; `<text>`, when given, is its first prompt. The old session stays resumable with `@pi /resume` |
| `@pi /reload` | thread | close pi-chat's binding, then `ReloadSession` (`gw_reload_session`, `force:false`, requires `control`) over the throwaway admin connection with the recorded spawn config; keeps the session/conversation and loads current extensions and MCP tools; refuses busy/shared sessions |
| `@pi /abort` | thread | `Abort`; queued prompts survive by design |
| `@pi /delete` | thread | confirm → `DeleteSession` → worktree/branch cleanup → row deleted |
| `@pi /model [provider/model]` | thread | no argument lists configured models; an exact provider/model switches this session via `SetModel` |
| `@pi /stop` | thread | close pi-chat's binding, then admin `StopSession(force:false)`; preserves the session file and refuses busy/shared sessions |
| `@pi /compact`, `@pi /skill:<name>`, `@pi /<template>` | thread | forwarded to pi |
| `@pi <text>` | thread | prompt |

**A picker's buttons say what a session is about**, not what its file is called: the
catalog's title (the first thing asked in the session, with the wrapper pi puts around a
skill or template invocation cut away), or the session's own name when it has no title,
followed by the last element of the working directory — which together are what tell two
sessions apart. A live session is marked: adopting one that a terminal is already driving
makes it a shared session, and that is worth knowing before pressing, not after.

Adopting opens a thread, and the notice in it says how to continue **there**: a channel
thread answers mentions, a DM thread answers anything — and it says the one that applies
where it is posted, because the two rules are opposites (`Direct` travels with the command
and the button for exactly this). A notice that names only its thread also names its
channel, so the adapter always has somewhere to post it.

Command answers, hints, refusals and pickers are **ephemeral**: they are about the session,
not part of the conversation, and a thread full of status messages buries the answers. A
notice goes through the interaction's `response_url` when there is one (which is also the
only way to replace an ephemeral message), and `chat.postEphemeral` otherwise.

`@pi /help` lists pi's own commands (skills, templates, extensions) only when the thread is
already warm: a help request must not dial, create or wake a session to answer itself.
`@pi /status` likewise reads model, thinking, cost and context usage from pi only for an
already warm thread; a cold session is reported from its stored row without being woken.

---

## 6. Rendering

**Native Slack streaming is the primary path**; a patched placeholder is the documented
fallback. Lifecycle status can show `processing` while the agent works.

**A turn renders one Slack message per visible assistant message.** A message that ends in
a tool call is finalized at its boundary, and later text starts a new message. Narration
before a tool call therefore never merges into the answer. A message made only of progress
markers has no visible text and creates no Slack message. A turn with no streamed text
posts its final answer directly when it is ready.

**Tool progress is its own message.** The first observed task posts a Block Kit task card;
a second distinct step updates that message into a plan. The progress message is never a
reply segment, so a task card or plan stays in the thread after the answer arrives and
cannot absorb, replace, or hide assistant text.

- `chat.startStream` and `chat.appendStream` send `chunks`:
  - `markdown_text` chunks for assistant text; final-only `chat.postMessage` replies and
    repair `chat.update` calls use their `markdown_text` field too, so every path preserves
    the same standard-Markdown syntax instead of switching to `mrkdwn`.
  - The reply stream carries no task chunks. Progress is a separate `chat.postMessage`
    with Block Kit blocks, updated in place.
- **The progress message reflects observed tasks.** A single distinct safe title is a
  compact task card; once a second distinct title is observed, the same message is updated
  to a plan with one row per distinct safe title (at most 40 rows plus one aggregate row),
  each row carrying only a safe title and status. The collapsed plan's title is the title
  of the latest row still `in_progress`; when every row is terminal but the agent is still
  working, it falls back to `Work in progress`. A title that repeats reuses its row and
  appends the count (`Running a command (×12)`), so a long loop of one tool stays one row;
  the same title with a different explicit timeout is a separate row because the timeout is
  part of the title. A turn with only one distinct title keeps the compact task card.
  The summary keeps reporting the number of returned tool calls and elapsed time from the
  first observed agent/turn start (falling back to the first tool start); errored calls
  count as executed actions. A repeated title reuses its row ID; a distinct title gets the
  next ID. A tool call with an explicit timeout carries it in the title (`Running a command
  (timeout 30m)`). Progress markers at the start of an assistant message, or a marker block
  on its own line(s) at the end of one, supply FIFO custom titles for upcoming tool starts
  (max 80 characters each, with at most 64 titles buffered).
  Overflow or an absent/invalid marker falls back to a generic tool-name title;
  repeated fallback titles collapse like any other title, and the first missing marker
  in a turn is logged at debug so a non-compliant model is visible without warning
  spam. Leading markers are consumed even when prose follows, so
  `[[slack-progress: ...]] I am checking...` supplies the title and shows only the
  prose. A trailing marker block is consumed together with the blank lines that separate
  it from the prose, and is held back from the stream until the message ends so it never
  appears in Slack; a marker between sentences, or one inside a fenced code block, stays
  literal. A message made only of markers contributes no reply text. Oversized or
  credential-like marker content never becomes a title; a consumed marker is removed with
  the marker text. Thinking, raw arguments, and output are not sent to Slack.
- **A premature stop after a progress marker continues the turn.** Some models emit a
  well-formed marker and then end the response without the tool call it announced. A clean
  settlement whose entire authoritative message is a progress marker is treated as that
  premature stop: the turn logs it, waits for the gateway's own settled frame, and sends a
  continuation prompt that explicitly waives the marker — telling the model not to emit one
  and to invoke the tool directly — while keeping any open reply segment and the progress
  message in place. This is deliberate: a bare continuation teaches the model that a marker is a complete answer.
  The consecutive budget allows three retries without tool work; executing a tool resets
  it, so isolated stops in a long multi-step turn do not accumulate. A separate overall
  budget allows at most 20 continuations per user turn. When either limit is exhausted the
  normal `the agent produced no answer` failure is reported. A user stop, hard session
  failure, read error or other terminal outcome still fails the turn instead of continuing
  it.
- **Failure reporting** is classified from the turn's terminal outcome, not from one
  provider-specific event: the last assistant `stopReason`/`errorMessage`, a failed retry or
  compaction, an extension error, a session crash/stop/deletion, a gateway error, or a failed
  answer read. A crash, stop or restart is terminal locally: the gateway does not publish
  `gw_turn settled` for a crash, so the turn must not wait only on the gateway latch. A
  terminal failure uses `Renderer.Fail` (or a warning notice when no reply was started yet),
  which keeps any partial answer in its segment and appends the warning, and finalizes the
  progress message as `error`; a successful final assistant message ignores earlier recovered-retry/extension
  noise. The chat message receives a `PublicError` message while the internal cause stays in
  the log, including for observed turns. A synthetic observed turn with no text posts a
  warning only for an explicit terminal failure, not for a successful textless wake.
- `chat.stopStream` finalizes the current reply segment with any footer blocks; the
  progress message is separate and remains in the thread.

Constraints and behaviours:

- The first visible text starts a reply message immediately; later appends to that message
  are coalesced on `flush_ms`, never per token (the daemon already coalesces at 50 ms / 8 KB).
- Streaming uses chunk mode consistently: reply text is `chunks`, not a mix of
  `markdown_text` and `chunks` request parameters.
- Streaming to a channel requires `recipient_user_id` + `recipient_team_id`; thread
  replies use `thread_ts`.
- **Fallback:** on `channel_type_not_supported`, `access_denied` or similar, post a
  `markdown_text` placeholder and replace it with `chat.update` using the same field.
  Final-only replies also use `markdown_text`. All assistant reply paths stay within
  Slack's 12,000-character Markdown-text limit; the adapter seam keeps the fallback
  inside the Slack adapter.
- **The recipient fields are sent defensively.** Slack documents
  `recipient_user_id`/`recipient_team_id` as required "when streaming to channels",
  while pi-chat always streams into a thread. The first attempt sends them, and a
  refusal is retried **once without** them before falling back to patching; the refusal
  is remembered per process so later turns do not repeat a doomed call. **Verified live
  on 2026-09-27:** a thread reply carrying both the recipient fields and `thread_ts`
  streams fine, so the documented requirement is about channel-level streams. The retry
  has never fired and stays as insurance.
- **Each visible assistant message is its own Slack message.** The core reports the
  boundary after a message that ends in a tool call; the renderer finalizes that message
  and starts a new one for later text. Earlier narration is never folded into the answer.
  `Finish` uses `GetLastAssistantText` to correct only the last segment when it differs;
  a finalized segment that already carries the authoritative text is left alone. A later
  user turn gets its own messages instead of updating the previous turn's answer.
- **A long reply segment rotates its stream before Slack closes it.** Slack finalizes a
  stream 10 minutes after `chat.startStream`; appends do not extend that lifetime. It then
  saves the streamed content, moves the agent session to `active`, and answers later
  `chat.appendStream`/`chat.stopStream` calls with `message_not_in_streaming_state`. The
  adapter therefore checks the stream's age on the core's render cadence (and again before
  every append) while a segment is open. At nine minutes it stops the current stream with
  `session_status: processing` — so the session stays busy instead of falling to `active` —
  and opens a new stream in the same thread. The previous message keeps what it streamed;
  the newest one is what `Finish` corrects with the authoritative answer. The progress
  message is untouched. If Slack had already finalized the stream (the stop answers
  `message_not_in_streaming_state`), the adapter restores `processing` after opening the
  replacement, so the loading indicator and stop button come back. A refused replacement
  falls back to patching the finalized message: streaming stops, but the answer still lands.
- **Status and title, two tiers:**
  - *Declared as an agent* (`slack/manifest.yaml`, Slack's agent messaging
    experience): `agents.sessions.setStatus` takes real lifecycle values that map onto
    our states exactly — `processing` while a turn runs (Slack shows a loading UX), `suspended` while we wait for an approval, `active` when idle, `closed` on delete.
    Titles use `agents.sessions.rename`. Subscribing to `agent_session_stopped` (scope
    `chat:write`, which we already hold) is what makes the loading indicator
    **interactive** — without the subscription `setStatus` returns a
    `missing_agent_session_stopped_event_subscription` warning and Slack shows a
    non-interactive spinner instead. Two details the adapter must honour: the event
    arrives with `streaming_message_ts`, the streams Slack has *already* stopped, so we
    must not stop them again; and the status does **not** change on its own when the user
    presses stop, so we transition off `processing` ourselves.

    **Status is implemented.** The core owns a small platform-neutral vocabulary — `busy`,
    `waiting`, `idle`, `closed` — and the adapter maps it onto Slack's values
    (`processing`, `suspended`, `active`, `closed`); a platform with no status surface
    simply does not implement `StatusReporter`. `busy` goes up before the turn's first
    byte and `idle` comes down however the turn ends — a failure and a stop included — so
    a spinner cannot outlive its turn. An install that cannot show one (a workspace
    without the agent feature answers `feature_disabled`; an app that was never granted a
    scope answers `missing_scope`) is asked **once** and then left alone: a missing
    indicator is cosmetic, and a warning per turn would not be.

    **The stop button works.** Pressing it arrives as `agent_session_stopped`, which the
    adapter hands to the button path — allowlist, thread lookup and dedupe all apply
    unchanged — as `ActionStop`; the core aborts the session and the turn ends through its
    normal path. Slack has already stopped the reply's stream by then, and that needs no
    bookkeeping: a later append fails, and the renderer already answers an append failure
    by switching to message updates, so the partial answer still gets its final text. A
    stop that arrives with no turn running clears a stale status instead of doing nothing.

    **Suggested prompts are computed, not declared.** `app_home_opened` with the
    Messages tab is the signal to offer them, and the list names repositories that exist
    under `paths.repos_root` — two questions per repository, four at most, and nothing at
    all when there is nothing to name. A list hard-coded in the manifest cannot say
    anything about the machine the bot runs on, which is the entire point of offering one.
    `assistant.threads.setSuggestedPrompts` is the one thing here that needs
    `assistant:write`, and in an agent app it must **not** carry `thread_ts`: Slack
    documents that including it makes the call fail **silently**, which is why the adapter
    has a test asserting the parameter is absent. An install that cannot show them — a
    plain bot without the scope, or a workspace without the agent feature — is asked once
    and then left alone, exactly like the status.

    **Approval lifecycle:** While a human decision is outstanding, the Slack session should
    display `suspended`; accepting the response returns it to `processing`. Timeout,
    cancellation, or session stop should reach the turn's terminal status without leaving a
    stale session status.

    **Target design for a fuller Slack Agent experience:**

    - **Session names:** A Slack session should receive a concise initial title and honor
      user renames. Option A keeps titles adapter-owned, using the initial `title` on
      [`agents.sessions.setStatus`](https://docs.slack.dev/reference/methods/agents.sessions.setStatus),
      [`agents.sessions.rename`](https://docs.slack.dev/reference/methods/agents.sessions.rename),
      and `agent_session_title_changed`. Option B mirrors titles into Pi/Gateway metadata,
      which needs ownership and conflict rules. Prefer Slack-owned titles; do not rename local
      Pi sessions implicitly.
    - **Context and retrieval:** Use the message's `app_context` snapshot for the view the
      user is acting on. For cross-channel retrieval, option A keeps context thread-only
      (least privilege); option B calls
      [`assistant.search.context`](https://docs.slack.dev/ai/developing-agents/#full-example)
      for explicit search requests, passes `action_token`, constrains content types, and
      returns source links. Decide permission and retention rules before enabling search;
      treat retrieved content as untrusted input.
    - **Progress (chosen):** Render each visible assistant message as its own reply, and post
      observed tool progress in a separate Block Kit message: a task card for one step, a plan
      once a second distinct title appears. Rotate a long reply segment before Slack's
      [10-minute stream limit](https://docs.slack.dev/reference/methods/chat.startStream#timeout)
      so the stream and stop control stay live; the progress message is untouched. The plan's
      top-level title follows the latest running row, and returns to `Work in progress` when
      no row is running but the agent continues. Keep at most 40 distinct rows plus one
      aggregate row, fold repeated titles into their row with a count, expose safe
      titles/status only, and coalesce `chat.update` to Slack's three-second cadence with a
      fresh `block_id` per plan update. Renew `processing`/`suspended` status
      before Slack's one-hour lease expires — a failed renewal is retried within minutes,
      not a full interval — preserving the stop control. On startup, use the persisted
      message handle to mark an unfinished report interrupted before ingress; the self-DM
      surface replaces its patched placeholder, and a process cannot resume a stream it did
      not hold.
    - **Feedback and approvals:** Interactive approval is the default for consequential
      write/execute actions, and automatic approval is explicit opt-in, following Slack's
      [agent design guidance](https://docs.slack.dev/concepts/agent-design/#confirmation-control).
      Answer-level feedback controls such as `feedback_buttons` remain to be added, with
      submissions acknowledged without retaining response content by default.
    - **Data retention:** Before expanding context, decide whether Slack-derived content may
      enter persisted Pi histories or local sidecars. Prefer minimal retention; any opt-in
      storage needs clear retention and deletion behavior, consistent with Slack's
      [data-retention guidance](https://docs.slack.dev/concepts/agent-design/#data-retention).
    - **Not planned:** Slack Code channels and Artifact panels are outside this product
      scope. pi-chat's session/worktree identity is one Slack thread to one local Pi session;
      a channel-per-task model and artifact publisher need a separate ownership contract.
      Revisit only for a concrete collaboration use case.

    The scopes, precisely: `agents.sessions.setStatus` and `agents.sessions.rename` need
    **`chat:write` alone** — the agent surface is not what buys `assistant:write`.
    `assistant:write` is required by `app_context_changed` and legacy `assistant.threads.*`
    methods; pi-chat uses `assistant.threads.setSuggestedPrompts` for dynamic prompts, and
    Slack also requires the scope for agent apps. Caveats: the workspace must have the agent
    feature enabled
    (`feature_disabled` otherwise), and switching an app from the legacy assistant view
    to the agent view cannot be reversed.
  - *Legacy/custom plain bot* (an app not declared as an agent): the older status
    primitives are `assistant.threads.setStatus` (a free-form string with a two-minute
    timeout) and `assistant.threads.setTitle`, both of which need `assistant:write`. The
    maintained `slack/manifest.yaml` declares the agent experience and uses the newer
    `agents.sessions.*` methods above; Slack is migrating the older methods, so treat both
    spellings as current, not settled.
- **`extension_ui_request` is two things on one frame type, and the adapter must split
  them by `method`:**
  - *Dialogs* — `select`, `confirm`, `input`, `editor` — need an answer and are routed
    to the **author of the running turn**, so the bot receives the ones it caused.
    `confirm`/`select` → Block Kit buttons carrying the dialog id; `input`/`editor` → a
    modal via an adapter-owned interaction handle (`views.open` requires no extra OAuth
    scope); `pending_ui` (§7) maps a click back to `RespondUI`. Each route is bound to the
    Slack user who started the turn, and that identity is checked before opening a modal or
    sending any response; another allowlisted thread member cannot answer it. The prompt
    itself remains visible in the thread, but only its requester can open the input modal or
    submit a response. Dialogs from a turn without a Slack requester are not routed into
    Slack, and a requester-less prompt is canceled. The route stores routing metadata only,
    not dialog text or choices. If the
    same session is being driven from pilish, the dialog goes to *that* author instead and
    the bot never sees it — so the bot must never assume it owns approvals, and must treat
    `ui_stale` on a late response as normal.
  - *Fire-and-forget* — `notify`, `setStatus`, `setWidget`, `setTitle`,
    `set_editor_text` — are **broadcast and must never be answered**. Map `setStatus`
    and `setTitle` onto the Slack status/title; drop the rest. Phase 0 logs them at
    debug (a `warning`/`error` `notify` goes to the journal at warn); treating them as
    "unanswerable UI input" produced a false alarm on every single turn, since
    `pi-lens-lsp` emits `setStatus` continuously.
- **Approvals are interactive by default.** `approvals = "interactive"` is the default: a
  blocking write/execute dialog is routed to the turn's author in Slack. Setting
  `approvals = "auto"` is an explicit opt-in that passes `--approve` and lets pi resolve
  dialogs itself. The self-DM surface cannot render a blocking dialog, so its sessions keep
  `--approve` under either setting until that surface gains a text-approval protocol;
  otherwise the turn would wait forever for an answer nobody can give. Neither setting
  silences the frame type: sessions emit `setStatus`/`setWidget` regardless, so the
  classification above is always required.
- **Strip ANSI escapes** (and control characters) from every string a pi extension
  supplies before it reaches Slack — observed `setStatus.statusText` carries raw SGR
  sequences (`\x1b[38;5;241m…`), and Block Kit renders them literally.
- A dialog with an explicit Pi timeout is retired at that deadline. Without one, the bot
  does not invent a shorter local deadline: its route stays available until Pi accepts a
  response or reports the request stale, so cleanup cannot strand Pi waiting.
- **Admission notices** ("queued — waiting for a free slot") are posted in-thread; the
  Slack ack always happens inside 3 s, before any work.

---

## 7. State

SQLite (WAL, single writer), `db_path` from config. The gateway owns session files,
processes and the catalog; **this database owns everything chat-side** — upstream's
`createdBy`/tags are in-memory and vanish on a daemon restart.

```sql
threads(thread_key PK,            -- app: workspace:channel:thread_ts; self_dm: namespaced
        workspace_id, channel_id, thread_ts, surface,
        session_name, session_path, session_id, cwd, project_dir,
        state,                    -- warm | cold | deleted
        last_seq, leaf_id,        -- replay cursor (persist on settle and periodically)
        progress_ts,              -- in-flight Slack reply segment handle
        observed_ts,              -- newest message a prompt has already carried
        created_at, last_active)

seen(event_id PK, received_at)    -- inbound dedupe (TTL sweep); see the rule below
pending_ui(route_id PK, request_id, thread_key, requester_user_id,
          session_path, method, message_ts, created_at, expires_at)
admissions(id PK, thread_key, text, event_id, queued_at)
retired(session_path PK,          -- a session /new replaced, kept resumable
        thread_key, session_name, project_dir, observed_ts, last_seq, leaf_id, retired_at)
session_tool_bindings(session_path PK, -- separate read-tool authority
        provider, surface, workspace_id, channel_id, thread_ts,
        capabilities, extension_version, state, created_at)
```

Rules:

- **No conversation content is stored in SQLite** — no transcripts, assistant text or
  tool output. `admissions` holds text only until dispatch. `pending_ui` stores only the
  opaque route id, original gateway request id, owning thread/session, requester user ID,
  method, Slack message timestamp and expiry — not dialog text, options or answers. The
  requester ID is authorization metadata, not conversation content. Version-9 routes have
  no recorded requester; the new build cancels them rather than guessing an owner. The route
  id is derived from the owning thread/session and gateway event sequence because gateway
  request ids are only session-local. Chat-tool bindings store only session/origin identity, capabilities and
  extension version. Pi's normal session file remains the record of tool results.
- **Two deliberate, bounded exceptions**: when a prompt had to drop or shorten part of
  a conversation, the whole of it is written to
  `<state dir>/threads/<session name>/observed-<ts>.md` and the prompt names the file.
  It is the agent's way to read what the prompt could not carry, it is capped at
  `transcriptKeep` files per thread, and it belongs to the session's directory, so
  deleting the session can take it with it. Separately, non-image Slack uploads are saved
  under `<state dir>/threads/<session key>/attachments/` with the configurable per-session
  budget and sanitized names described in §4; they are removed by `/delete` and startup
  sweep. `observed_ts` itself is a timestamp, not text: the database stores how far the
  conversation has been read, never what it said.
- **Persist before acking** anything that mutates state, so a crash cannot lose an acked
  message.
- **`seen` is mandatory**, not an optimisation, and it holds three kinds of key: a
  **message's** identity — `msg:<workspace>:<channel>:<ts>`, which is what a turn is
  claimed under; for input a message cannot identify (a slash command, a button, an event
  the platform gave no timestamp), the event or envelope id; and `ui-route:<route id>` to
  prevent a replayed gateway dialog from resurrecting a completed approval for one day. A
  message is the unit of work, and one message can arrive as several events: Slack reports a mention
  both as `app_mention` and as `message.channels`, with the same `ts` and two different
  `event_id`s. Claiming by event id spent two turns, and posted two answers, on one
  request. A failure to *write* the claim blocks the turn: running the prompt once, late,
  beats running it twice.
- **`progress_ts` is persisted only while a reply segment is in flight.** A finalized
  narration segment clears the matching handle; a successful terminal render clears the
  last one. Before ingress starts, recovery routes to the surface that owns the thread and
  marks the leftover segment interrupted — stopping the stream and replacing its blocks on
  the app surface, or replacing the patched placeholder on the self-DM — restores the
  session to `active`, and clears the handle only after Slack accepts the update. Only a
  stream that is still open is treated as interrupted: when Slack answers
  `message_not_in_streaming_state`, recovery clears the handle without editing the message,
  because the reply was already finalized and replacing it would erase a delivered answer.
  The separate progress/plan message is not a recovery target: it is progress state, not a
  reply, and a restart leaves it as it was. Schema 11 clears the handles earlier builds wrote
  but never cleared, once, so that upgrade cannot turn every completed reply into an
  interruption notice. This does not resume a stream the new process never held; subsequent
  Pi output may start a new reply. Only the message timestamp is stored, never progress
  titles, tool arguments or output.
- **`deleted` is a state, not a delete**, so the thread key stays reserved.
- **The current schema writes `threads`, `seen`, session-tool bindings, and pending UI routes.** A
  new tool-enabled session commits its thread row and binding in one transaction before
  the first prompt. `pending_ui` and `admissions` are created with the rest of the schema
  and are written when dialogs and queueing are enabled. The database carries a schema
  version (currently 11) and refuses to open one written by a newer pi-chat.
- **Schema changes are migrations**, not a new schema: `init` migrates a database whose
  `user_version` is behind, stamping each step's version only after its statements
  succeed, so a failure is retried on the next start rather than half-applied. A fresh
  database gets the whole schema and skips the steps. The version statements are
  literals in an allowlist (SQLite takes no bound parameter there), and a test fails
  when a new version forgets its entry.
- **`observed_ts` is the observation watermark** (§4): the newest message a prompt has
  already carried. It advances only after a prompt was accepted, so a failed prompt
  leaves the conversation to be read again, and it never moves backwards, so a replayed
  turn cannot make the bot read the same messages twice.
- **`retired` is what `/new` keeps alive** (§4): a session it replaced still exists, so its
  working directory is somebody's work rather than litter, and the sweep has to be able to
  tell the two apart. Its observation and replay cursors let the same thread restore the
  session without losing where it left off; it is also where the next session's generation
  number comes from.
- **Tool bindings outlive retirement and daemon restarts** so the originating thread can
  resume them. Delete or definitive gateway deletion revokes the binding; reusing a live
  session from a different origin requires explicit confirmation.

---

## 8. Concurrency and resources

The scarce resource is a **warm pi process**, held for every *bound* connection. The cap
counts warm sessions, not sockets; an unbound connection is nearly free.

- `max_warm_sessions` (default 8) — configurable.
- **Overflow: evict → queue → refuse.**
  1. Evict the least-recently-active **idle** session with `StopSession(force:false)`
     and close its connection. Skip candidates whose turn is running, and skip any
     session with another client attached (checked via `gw_list_sessions`' `clients`) —
     the user may be driving it from pilish, and stopping pi under them is exactly what
     `gw_stop_session` refuses.

  A session created by the bot must have exactly **one** attached client (its thread
  connection). This is why session creation uses a throwaway admin connection (§10):
  `gw_new_session` binds the connection that issued it, so a reused creator connection
  would show up in `clients` forever and render every session it ever created
  unevictable — a cap that silently never evicts.
  2. If nothing is evictable, queue the message for `admission_wait_seconds` (default
     120) with an in-thread notice; **re-check the allowlist at dequeue**; on expiry say
     so.
  3. Refuse with a clear message.
- **Never `force`.** A busy or attached session is skipped, never killed.
- **Every eviction is logged and counted** — an invisible cap that stops sessions is
  indistinguishable from a bug.
- **Phase 1 reports the cap but does not evict.** It counts warm threads and warns when
  the cap is reached; evict-then-queue belongs with the queue that gives it something to
  fall back on (phase 2). Session creation is never queued or refused before then.
- The daemon's own idle hibernation (15 min after the last client detaches) is the
  second tier and is not accounted; the idle-close sweep is what keeps the cap honest.

---

## 9. Workspace convention

New sessions get a fresh project directory; the agent works in a git worktree of a real
repository, so concurrent threads on one repo never collide and the user's own checkout
is never touched.

- Project dir: `{projects_root}/<date>-<slug>/`, passed to `gw_new_session.cwd`. The slug
  comes from the first prompt (the first six words, reduced to letters, digits and inner
  dashes) and a collision gets a counter rather than a shared directory: two threads must
  never share one working tree.
- Repos: `{repos_root}` (some may be bare).
- `injected_prompt` (config template; empty disables injection) instructs the agent to
  pick the repo, detect bare vs clone, resolve the default branch, and
  `git worktree add -b pi/{date}-{slug} ./repos/<repo> <ref>`, then work and push there.
- It is passed at spawn as `piArgs: ["--append-system-prompt", <rendered>]`.

Cleanup:

- `@pi /delete` asks first, with buttons, and the confirmation names the session it would
  delete: both buttons carry that session's path, so a press that arrives after the thread
  has moved on refuses instead of deleting the successor. It refuses while a turn is
  running as well. Then `DeleteSession` (the gateway stops pi, reaps it, removes the
  session file) → for each dir under the project dir's `repos/*`: `git -C <mainrepo>
  worktree remove --force`, prune the `pi/<date>-<slug>` branch → the row is marked
  `deleted` (its key stays reserved, so the next message here starts a fresh session) →
  remove the project dir if it ended up empty. An adopted session has no project directory
  and only the session goes. A session the gateway no longer has is not an error: the
  cleanup still runs, and the answer says the session was already gone.
- **Cleanup only touches what it can prove is pi-chat's**: a linked worktree (git reports
  a different `--git-dir` and `--git-common-dir`) sitting on a `pi/` branch. A real clone
  the agent made, a worktree on somebody else's branch, or a file the agent wrote outside
  `repos/` is reported as left behind, and a directory that is not empty is never
  removed. Deleting the wrong repository is worse than a directory outliving its session.
- **Startup GC:** for each directory under `projects_root` with **no** `threads` row,
  `retired` record or gateway session cwd: remove its worktrees, prune its branch, delete
  the directory. Orphans only — a cold thread with a live row is never touched, and neither
  is the directory of a session `/new` replaced, because `@pi /resume` (and the work in its
  worktree) must still be there. If the gateway catalog is unavailable, GC does nothing.
  Only names that look like pi-chat's own (`<YYYY-MM-DD>-<slug>`) are considered at all.
  The attachment-store sweep uses the same live/retired ownership rule and removes only
  `attachments/` directories whose session key has no owner.
- `/delete` also removes the session's attachment store. The store lives in the state
  tree rather than the project directory, so it cannot leave uploaded files inside a
  worktree or be reported as an unknown project file.
- Sessions adopted from outside the bot have no project dir, live outside `projects_root`,
  and are therefore structurally out of the GC's reach — as well as out of `/delete`'s.

---

## 10. Access control and credentials

**Deny by default.** Anyone who can talk to this bot can run an agent with shell access
on the machine and, through the admin token, destroy sessions.

- `slack.access.allowed_users` (Slack member IDs) is required and enforced **before any
  side effect** — no dial, no project dir, no session. The check uses the *event's* user,
  so edits and bot-authored messages cannot slip through.
- `slack.access.allowed_channels` is optional; for the app surface, empty means any
  channel the bot is in. Chat-tool reads also rely on the bound credential's actual API
  scopes and membership; when configured, this channel allowlist restricts both surfaces.
- **The allowlist lives under the platform's own section**, because the identity models
  differ: Slack has member and channel IDs, Google Chat would have email addresses and
  space names. Each adapter owns its access rules; the core enforces “default deny” and
  never assumes one platform's identifiers apply to another.
- `workspace_id` is recorded in every thread key from day one, so adding OAuth
  distribution later does not require re-keying.

Two gateway tokens (§3) — never the daemon's default token:

| Token | File | Capabilities | Where used |
|---|---|---|---|
| admin | `admin_token_file` | `admin` (+ everything) | **one throwaway connection per lifecycle operation** — dial → `gw_new_session` / `gw_reload_session` / `gw_stop_session` / `gw_delete_session` → `Close` |
| thread | `thread_token_file` | `observe, prompt, interject, ui, control` — deliberately **no `admin`** | one long-lived connection per warm thread |

Rationale: the many long-lived per-thread connections cannot destroy sessions even if a
rendering or dispatch bug abuses them; and lifecycle operations, which are always
issued with an explicit target, never depend on a connection's binding.

The admin connection must be **short-lived, and never reused for creation**:
`gw_new_session` rebinds the connection that issues it and there is no unbind command,
so a pooled creator connection would remain an attached client of every session it
ever created — pinning them warm and making them unevictable (§8). Dial, create,
close; the loopback dial costs nothing.

Opt-in read-only chat tools keep Slack credentials and API calls inside pi-chat. The Pi
extension has only a private owner-only Unix socket; every call resolves the exact
canonical session path to an active durable binding, which selects the provider, surface,
workspace and capabilities. `allowed_channels` is enforced again for reads. No model
argument can select credentials or broaden scope, and the broker exposes no search or
write operation.

Mint with `pi-gatewayd --provision-token`; rotate via `tokens.json` + SIGHUP.

---

## 11. Configuration

`~/.config/pi-chat/config.toml`, mode 0600 (it holds token *paths*; token values live in
0600 files beside it). State in `~/.local/state/pi-chat/`.

```toml
[slack]
# true (the default) runs the app surface; false runs only the self-DM below.
# A missing app or bot token file disables this surface at startup with a
# warning rather than failing the daemon.
enabled        = true
app_token_file = "~/.config/pi-chat/slack-app-token"   # xapp-…, Socket Mode
bot_token_file = "~/.config/pi-chat/slack-bot-token"   # xoxb-…

[slack.access]
allowed_users    = ["U01234567"]   # required; Slack member IDs
allowed_channels = []              # optional; empty = any channel the bot is in

# The app-less surface: your own "Notes to self" conversation, polled with your
# browser session. Off by default; enabling it is a deliberate act with a real
# cost (no notifications, an account-wide credential — see docs/).
[slack.self_dm]
enabled       = false
auth          = "session"          # session | user_oauth
xoxc_file     = "~/.config/pi-chat/slack-xoxc"   # auth = session
xoxd_file     = "~/.config/pi-chat/slack-xoxd"   # auth = session
xoxp_file     = "~/.config/pi-chat/slack-xoxp"   # auth = user_oauth
workspace_url = "https://acme.slack.com"         # auth = session
channel_id    = "D0123456789"      # the self-DM's D… id
poll_interval = "5s"

[gateway]
state_dir         = "~/.config/pi-gateway"
admin_token_file  = "~/.config/pi-chat/gateway-admin.token"
thread_token_file = "~/.config/pi-chat/gateway-thread.token"
# Passed to gw_new_session, on top of what pi-chat adds itself: the injected
# prompt, and --approve when [behavior] approvals is "auto".
pi_args           = []

[outbound_files]
enabled      = false   # opt-in chat_send_file tool + Slack upload
max_files    = 5       # files staged per turn
max_file_mib = 25      # per-file staging limit
max_turn_mib = 100     # total staged bytes per turn

[attachments]
max_files       = 5     # non-image files materialized per turn
max_file_mib    = 25    # per-file download limit
max_turn_mib    = 100   # total file bytes per turn
max_session_mib = 200   # per-session attachment budget (oldest pruned)

[paths]
projects_root = "~/work"
repos_root    = "~/code"
db_path       = "~/.local/state/pi-chat/pi-chat.db"

[concurrency]
max_warm_sessions         = 8
thread_idle_close_minutes = 60
admission_wait_seconds    = 120
eviction                  = "evict-then-queue"

[render]
mode     = "stream"                # stream | patch
flush_ms = 1000

[behavior]
approvals = "interactive"          # interactive (default) | auto adds --approve to pi_args
# injected_prompt = """…"""        # {reposRoot} {projectsRoot} {date} {slug}; empty = none

[log]
level  = "info"
format = "text"
```

---

## 12. Adapter seam

Core is platform-independent; the Slack adapter owns platform shapes. The seam is drawn
from Slack only — it deliberately does not anticipate Google Chat's cards or Pub/Sub.

**Core:** gateway client pool and tokens, thread↔session binding and persistence,
cursor handling, admission and eviction, command resolution, project provisioning and
GC, the normalized progress model (turn started → tool activity → assistant text →
terminal).

**Slack adapter:** Socket Mode envelopes + ack, `event_id` dedupe, thread key and sender
extraction, allowlist input, mention stripping, rendering and chunking, streaming vs
fallback, interactive components and modals, attachment download → native
`protocol.ImageContent` or a bounded file stream, outbound file upload via Slack's
external upload sequence, slash-command registration, and strict read-only Slack tool
calls plus the opt-in outbound staging capability.

**Tool broker (`internal/chattools`):** local UDS, canonical session-path lookup,
capability/version checks, rate and size limits, cancellation, and sanitized errors. It
never receives credentials from the extension and dispatches only to the provider chosen
by the durable store binding.

**One message, one delivery.** Slack reports a mention twice — as `app_mention` and as
the `message` event for the same `ts` — so which delivery answers is decided by where the
message was sent, and the other one is dropped rather than deduped:

- **A DM (`im`)** is answered by `message.im`. The conversation is the address, so every
  message in it is a request; `app_mention` is not what Slack sends for a DM at all.
- **A channel or group DM** is answered by `app_mention`, which is Slack's own statement
  that the message mentions the bot rather than our reading of its text — and that is what
  makes it right to trust for a mention composed in rich text. The `message` event with
  the same `ts` is that request arriving again; everything else in a room — plain text, a
  reply in a thread — is conversation the next turn fetches as context, which is why no
  event is needed for it.

The core still claims a turn by the message's own identity (`msg:<workspace>:<channel>:<ts>`):
the drop is the mechanism, the claim is the net under it, for a redelivery or a platform
that sends one message twice in a way an adapter cannot see. The subscriptions stay as
they are — the manifest says what the app *may* receive, the adapter says what pi-chat
*answers*, and a workspace that subscribes to more does not change that.

**A dropped message that the bot could have been asked about is not dropped in silence.**
A room `message` event that does *not* mention the bot is handed to the core **unaddressed**
rather than discarded in the parser, because the core is the side that knows whether that
thread has a session — and only the core can explain the rule to the person who typed.
Plain text at a channel root *is* discarded here: a root message belongs to no thread, so
there is nothing to read it back into and nobody to explain anything to. Every inbound
envelope is logged at debug level with its event type and whether the bot was mentioned,
so "did Slack deliver it, and did we take it" is answerable from the journal — twice now,
silence in that path was indistinguishable from a message that never arrived.

**Arguments travel form-encoded**, and that is a requirement rather than a preference:
Slack reads a JSON body for some Web API methods and ignores it for others, where the
arguments then look absent instead of malformed — `conversations.replies` answers
`invalid_arguments` and `users.info` answers `user_not_found` for users that exist. Both
methods pi-chat added for observation are in that second group, so the history a turn
should read and the names it should show were silently missing until the client sent
forms (scalars as text, and a structured value such as `blocks` or `prompts` as the JSON
string Slack documents for a form body). The test stub parses what Slack parses, and
answers the strict methods the way Slack answers, so this cannot return unnoticed — the
stub decoding JSON was what let it live.

**Buttons are rendered with unique action ids**, because Slack refuses a whole message
with `invalid_blocks` when one actions block repeats an `action_id`. A picker is exactly
that shape — every button means the same thing and carries its choice in its `value` — and
`/pi resume` was rejected for it the first time it had two sessions to offer. Measured
against the live API: two buttons with one id are refused, the same two with distinct ids
are accepted, and one id repeated across two separate blocks is accepted as well. The core
keeps naming a button by what it means (`resume`, `delete`, `delete-cancel`); the adapter
adds the button's position to the id it renders and takes it off again when the press comes
back, so the vocabulary the core switches on is unchanged. A refused reply path may not
swallow the answer either: when the interaction's `response_url` rejects a notice, the
adapter posts it instead — the picker's failure was reported through that same URL, which
is why the command was silent at both ends.

**A notice that names its thread has named its channel**, and the adapter takes the
channel from either: a notice carrying a thread and an empty channel is posted into the
thread's channel rather than into `""`. Posting to the empty one is how the "attached to
this session" notice after `/pi resume` was answered with `channel_not_found` — a session
that had in fact been adopted, announced as if nothing had happened. For the same reason
the reply path is never the only path: a `response_url` that refuses a notice, or refuses
the *replacement* of one (the outcome of a confirmed delete), falls back to posting, so a
button always answers somewhere.

The Slack app itself is configuration as code: `slack/manifest.yaml` is the single
maintained app manifest, applied by pasting it into the app's manifest editor;
`docs/slack-app-setup.md` is the walkthrough. Keeping it in the repository means a scope or
event is added once, reviewed as a diff in Slack, and never drifts from the adapter's
expectations.

**The seam, as implemented** (`internal/bot/types.go`):

- *in* — `Message` (a mention or plain text, with `Mentioned`/`Direct` telling the core
  how it was addressed), `Command` (`/pi <cmd>` at a root or `@pi /<cmd>` in a thread,
  normalised so the text always carries its slash), `Action` (a button press).
- *out* — a `Renderer` per turn (`Start`/`Delta`/`Finish`/`Fail`, plus an optional
  `ProgressReporter` naming the message it writes into), `Notice` for everything that is
  not a turn (text plus plain buttons, plus the opaque adapter handles `ReplyTo` and
  `Update`), and `OpenThread` for the one case where a root command needs a thread.

The adapter side declares the core as a three-method `Core` interface and owns the
`Router` that turns envelopes into those calls, so main only wires components together
and the payload handling is testable with recorded envelopes. No Slack envelope, `ts`,
block or Socket Mode type crosses the seam; `ReplyTo` and `Update` are opaque strings the
core passes back untouched.

**Two credentials, one surface.** The self-DM surface acts as a person either way,
and the adapter does not care which: `auth = "session"` supplies a pasted browser
session (`xoxc` + `d`), `auth = "user_oauth"` an OAuth user token from the team's
app. The second mode has a second binary beside the daemon: `cmd/pi-chat-oauth`,
the token broker the app owner runs, which exchanges the authorization code and
shows each person their own token once. It is deliberately the confidential-client
flow (`oauth/v2/authorize` with `user_scope`, exchanged through `oauth.v2.access`,
token read from `authed_user`), so it works with an app that also has a bot user and
needs no PKCE; Slack's `v2_user`/`oauth.v2.user.access` flow is the public-client
variant and is not required. Ingress stays polling in both modes: Socket Mode belongs
to the app and spreads payloads across all of its connections, so it cannot be shared
by several people's daemons (`docs/slack-user-token-setup.md`).
`Platform`, and `MultiPlatform` (internal/slack/mux.go) is what stands in front of them:
it routes `StartTurn`, `Post` and `OpenThread` by channel id, with the app as the default
and the configured self-DM channel as the one exception. Routing by channel rather than
by process is what keeps one store, one gateway pool and one warm-session cap, and it
works only because a thread's channel is part of its key. The optional capabilities
(§4 observation, §6 status and suggestions, status-lease renewal, and interrupted-reply
recovery) are claimed by the mux on behalf of the surfaces: it delegates where the surface
implements the interface and reports the empty answer — no conversation, no status, no
prompts, no renewal — where it does not, which is exactly what the core sees from a
platform that never implemented it. Recovery routes by channel and fails rather than
claiming success when the owning surface cannot recover a reply, so the core keeps the
persisted handle for a later restart.

The app surface is optional in a soft sense (a missing token file turns it off with a
warning) because it is the pre-existing default and an upgrade must not break it. The
self-DM surface is opt-in — off unless `slack.self_dm.enabled` asks for it — and strict
about *configuration*: a shape it cannot use is a startup error rather than something
ignored. A credential it cannot *use* is a different thing: at startup that disables the
surface with an error log while the app surface can still serve, and is fatal only when it
is the only surface, because a stale cookie must neither take the app down nor make
systemd flap on a restart loop. Once running, the poller retries with backoff and says
what to fix, so an expiry is a log line rather than an outage. Its differences from the app are not
incidental and the adapter owns them rather than hiding them: a reply is patched into one
message instead of streamed, a `Notice`'s buttons become a numbered list answered by a
number (the synthesized `Action` carries an event id so the core's dedupe still works),
notices are posted rather than shown ephemerally, and there is no `Observer` — in a self-DM
every message is addressed to the agent, so there is nothing to overhear. Its durable
state is its own: a cursor and a per-thread cursor, plus a ledger of what the daemon
posted, because in that conversation the agent and the human are the same author and only
the ledger can tell them apart (`surface_kv` and `surface_posted`, DESIGN.md §7).

---

## 13. Build phasing

- **Phase 0 — vertical slice through the real seam.** One allowed user, one channel, no
  database: Socket Mode → `@pi hello` in a thread → admin connection creates a session →
  prompt → streamed reply rendered into that thread. The deliverable is a streamed pi
  turn inside Slack. It reads the real config file, so nothing is thrown away.
- **Phase 1 — MVP.** Allowlist + denial; SQLite binding, cursor, dedupe; session
  provisioning (project dir, injected prompt, worktree convention); thread-scoped
  sessions; prompt → streamed answer; `/pi help`; `/pi status`; `/pi resume`;
  `@pi /<command>`; `@pi /status`; `--approve` mode; startup GC; systemd user unit.
- **Phase 2.** `@pi /delete` (button confirm) + worktree/branch cleanup; `@pi /abort`;
  `@pi /model`; interactive approvals (buttons + modal); concurrency cap with eviction
  and bounded queue; streaming → patch fallback.
- **Phase 3.** Message shortcut for in-thread discovery; `setTitle`/`setStatus` and
  suggested prompts; image passthrough (built); general attachments (built); outbound
  file sending (built); `/pi resume` picker polish; metrics.

Testing: run the real `pi-gatewayd` pointed at a stub `pi` binary (`--pi`), so the
gateway contract is exercised for real while the agent is fake; recorded Slack payloads
drive the adapter without a workspace.

---

## 14. Non-goals (v1)

- Google Chat adapter (planned; the core is built to admit it).
- Multi-workspace OAuth distribution, Marketplace listing, and the privacy/terms
  artifacts a listing requires (Socket Mode apps cannot be listed, so there is no
  listing in v1).
- Per-user settings, model preferences, or quotas (single-owner deployment).
- Browsing or replaying transcripts inside Slack; Slack renders live turns only.
- Session groups across daemons, WebSocket transport (upstream M4).
- Multi-instance operation: Socket Mode distributes events across connections, so the
  bot is deliberately single-instance.

---

## 15. Decision log

| # | Decision | Why |
|---|---|---|
| 1 | Built on `pi-gateway` as a `gwclient` consumer (current pin: v0.1.4 pseudo-version) | The daemon owns sessions, queue, replay, hibernation and durable spawn configuration; reimplementing that was the old design's largest cost. Upstream explicitly scopes the Slack bot to a separate repo. |
| 2 | Slack ingress: Socket Mode, wired directly (no transport interface) | Keeps the network surface outbound-only — no network endpoint, tunnel or cert; the opt-in private Unix socket is separate local tool IPC. Slash commands and interactivity still work. The platform seam below it is where reuse actually matters. |
| 3 | Keep the worktree-per-session convention; `/delete` cleans up; startup GC sweeps orphans only | Worktrees are what allow concurrent threads per repo without touching the user's checkout; GC covers crashes, and cold-but-known threads stay resumable. |
| 4 | Request the upstream stop-rebind fix; keep attach-before-prompt as an invariant | The defect silently forks a second session after a stop; the invariant is defence in depth either way. |
| 5 | Rename to `pi-chat`, Google Chat named as a deferred adapter, gchat spike code deleted | The name is the scope statement; the module path has no external importers, so the rename is free. The gchat transport code does not survive the gateway rewrite. |
| 6 | Core/adapter split, seam drawn from Slack, responsibilities written down | Avoids designing against a platform not yet implemented while keeping the second adapter cheap. |
| 7 | Access: required user allowlist, optional channel allowlist, deny by default | An agent with shell access plus session-destroying capability is the thing being protected. |
| 8 | Two gateway tokens: session-less admin, per-thread `operator + control` (no admin) | Least privilege on the hot path, and lifecycle ops that cannot be confused by a stale binding. |
| 9 | Cap warm sessions (default 8); evict idle LRU → bounded queue → refuse; never force | The resource is the pi process, not the socket; eviction must never kill a turn or a session someone else is driving. |
| 10 | Bound while hot, close after idle; persist the cursor; discard snapshot content | Fast within a conversation burst, with the tail decaying automatically; history is not replayed to a user who already saw it. |
| 11 | SQLite + deterministic session names | Durable authoritative chat-side state, rebuildable from the catalog if the database is lost. |
| 12 | Native Slack streaming primary, patched message as fallback | `task_update` chunks map tool executions onto a real timeline and pi's markdown passes through unmodified — strictly better than a mrkdwn conversion table. |
| 13 | Two trigger tokens, one vocabulary: `/pi <cmd>` at root, `@pi /<cmd>` in a thread; sessions are thread-scoped | Slack forbids developer slash commands in threads and omits `thread_ts` from their payload; this is the only consistent grammar the platform allows. |
| 14 | Phase 0 is the thinnest vertical slice through the real seam | The two unknowns (Slack ingress/egress, gateway integration) only meet at the seam; proving them one at a time proves neither. |
| 15 | Two optional surfaces in one daemon, routed by channel; the app surface is disabled by a missing token, the self-DM is opt-in and strict about configuration | One store, one warm cap, one place to reason about senders; the seam already routes by thread, and the channel is part of a thread's key. Missing app tokens are a switch rather than a fault; a self-DM that cannot start is disabled with an error log while the app can still serve, and is fatal only when it is the only surface — a stale cookie must not take the app down or flap under systemd. |
| 16 | The self-DM is polled, not websocketed, and its interactivity is numbered replies | Polling needs no undocumented client endpoints; the surface has no notification (Slack never marks your own message unread) and no response URL, so text is the honest interface. The costs — an account-wide credential and Slack's documented detection of non-official clients — are why the surface is off by default and documented rather than recommended. |
| 17 | Self-DM credentials come in two modes, with a per-person OAuth broker as the team shape | The session mode needs no app and stays the single-machine default; the user-token mode is scoped, revocable and one-per-person, which is what lets one app serve many people. The broker is a separate tiny binary because it is the only part that must be reachable from the internet; each daemon still polls its own token, because Socket Mode's fan-out cannot be partitioned per authorization. |
| 18 | Use timeline progress for simple work and promote observed multi-step work to a bounded plan | Short turns stay lightweight; plans reflect only observed tool events, safe titles and statuses—not guessed plans, arguments, output or private reasoning. The final answer remains separate, while processing status and stop remain continuous. |
| 19 | Steering a running turn is an explicit, requester-only command; a mid-turn message stays queued by default | A steer cannot be withdrawn and threads are shared, so making replies interrupt would let one person redirect another's work. pi's reported steering queue, not local timing, decides the status. |
| 20 | A queued message waits on the running turn's progress, not a fixed total; a tool's explicit timeout replaces the default inactivity budget | A healthy two-minute turn must not cancel the follow-up, while a silent tool still needs a bounded answer. Timeout metadata is already in the tool start event, so the card can show it without exposing arguments. |
| 21 | One Slack message per visible assistant message; tool progress in its own message | A model's narration before a tool call and the answer after it are different messages, and merging them hid which text was the answer. Keeping the plan separate means progress can neither replace nor absorb reply text, and a narrated step is delivered when it ends instead of at settlement. This supersedes the single-reply timeline promotion in decision 18. |
