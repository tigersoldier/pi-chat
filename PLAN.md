# pi-chat — Milestones & Working State

Reference file for resuming work after a context reset. Design and rationale live in
[`DESIGN.md`](./DESIGN.md); this file is the operational plan, the environment facts, and
the current position. **Update the status block and checkboxes as work lands.**

Last updated: 2026-10-26 · feature worktree `/home/pi/code/worktrees/pi-chat/slack-progress-report`
(branch `feat/slack-progress-report`, based on `origin/main` at `0b4b0b7`; module
`github.com/tigersoldier/pi-chat`). M0–M4.7 and the M5 control commands are implemented;
this worktree implements the M8 progress-report path. Live Slack acceptance remains pending.

---

## Status snapshot

| Item | State |
|---|---|
| Design | Core Slack-first design settled; M8's hybrid progress-report policy is selected; M7 context/title policy remains open |
| M0 — gateway running | **Done and verified** (see M0 below) |
| M1 — Slack app | **Done for phase 0, verified live** (see M1 below): Socket Mode socket opens, bot token authenticates, phase-0 scopes granted. The remaining history, files and reactions scopes still need one reinstall |
| M2 — repo prep | **Done** (see M2 below). Module is `github.com/tigersoldier/pi-chat`; no Google Chat artifact and no GCP dependency remains |
| M3 — phase-0 vertical slice | **Done and verified end-to-end** on 2026-09-27: a mention in a Slack thread streamed a real pi answer back into it (see M3 below) |
| M4 — phase-1 MVP | **Done and verified live** on 2026-09-28: commands, allowlist refusals, SQLite thread state, provisioned project directories, cold/resume, startup GC (see M4 below) |
| M5 — phase 2 | **In progress.** `/abort`, `/steer`, `/model`, `/stop`, interactive approvals, and `closed` status on delete are implemented; warm-session eviction/queueing, title updates, and stream fallback hardening remain |
| M7 — context-aware agent sessions | **Planned.** Context, retention, and Slack-title ownership decisions remain |
| M8 — long-task progress | **In progress.** Per-assistant-message replies with a separate task/plan message, bounded task rows, throttled updates, processing-status renewal, interrupted-reply recovery, and interactive approval by default are implemented and pass full Go/race tests plus `go vet`; feedback controls and live acceptance remain |
| Chat tools v1 | **Implemented, Go/race-tested, and loaded by the installed Pi RPC runtime; live Slack validation pending.** Opt-in extension, private UDS broker, durable session bindings, bounded read-only Slack tools |
| Code | `internal/config`, `internal/store` (SQLite), `internal/workspace` (provisioning + git cleanup), `internal/bot` (core), `internal/slack` (adapter), `internal/chattools` (broker/extension), `cmd/pi-chatd`; tests in each package |
| `pi-chatd` | Existing systemd user service is recorded as enabled at boot; this feature worktree has not been installed or live-tested |
| `pi-gatewayd` | Host service was last recorded at v0.1.3; this worktree now pins `v0.1.4-0.20261011164612-b545c9e1d3c7` (upstream `b545c9e`) for durable extension spawn configuration |
| GitHub repo rename | Local `origin` targets `git@github.com:tigersoldier/pi-chat.git`; the external rename state is not verified in this worktree |
| Upstream rebind fix | **Not filed.** Owner is the user |

**Current position: M0–M4.7 are complete. Chat-tools v1 is implemented and unit-tested;
live Slack acceptance remains pending. M5 has non-forcing `/abort`, `/steer`, `/model`,
`/stop`, and interactive approval dialogs. This worktree adds steering controls on top of
main's M8 progress reports, status renewal, restart interruption handling, and interactive
approval default; full Go/race tests and `go vet` pass, while live Slack verification and
feedback controls remain. M5 still needs warm-session eviction/queueing, title updates,
and streaming fallback hardening. `/delete` and its `closed` status are implemented.**

---

## Milestones

### M0 — Gateway running (blocking prerequisite) — ✅ DONE

Prove the session plane end to end with no Slack code at all.

- [x] M0.1 Built and installed `pi-gatewayd` into `~/.local/bin` from `~/code/pi-gateway`
      @ `119f0f2` (byte-identical to tag `v0.1.2`); `--version` prints
      `pi-gatewayd 0.2.0 (gateway protocol 1)` — note the daemon's version const is
      ahead of the last tag, so the string is not the release name
- [x] M0.2 Provisioned two tokens into `~/.config/pi-gateway/tokens.json` and copied the
      values to `~/.config/pi-chat/gateway-{admin,thread}.token` (0600): `pi-chat-admin`
      (`role=admin`) and `pi-chat-thread` (`caps=observe,interject,prompt,ui,control`)
- [x] M0.3 Installed the upstream user unit plus a drop-in forcing
      `--pi %h/.local/bin/pi` and an explicit `PATH`; enabled at boot; running on
      `127.0.0.1:7331`, debug listener on `127.0.0.1:7332`, pi `0.85.1`
- [x] M0.4 Wrote `~/.config/pi-chat/config.toml` (0600) per DESIGN §11;
      `slack.access.allowed_users` still empty pending M1
- [x] M0.5 `tools/gateway-probe` (`go run .` there) → **PASS**: admin token granted
      `observe,interject,prompt,ui,control,admin` and started session-less; thread token
      granted the five expected capabilities and `gw_new_session` was refused with
      `forbidden`; `SwitchSession` + `Prompt` on the second connection worked;
      `set_thinking_level` proved `control`; `gw_delete_session` (force=false) unbind both
      connections and a later prompt was refused with `unknown_session`; catalog row gone

**Incident during M0.3:** a leftover daemon from the earlier v0.1.2 e2e validation
(`/tmp/e2e/bin/pi-gatewayd`, up for a day) held port 7331 and made the unit restart-loop.
Killed it; no other instances remain.

### M1 — Slack app (user, browser, ~10 min)

Full walkthrough: **[docs/slack-app-setup.md](docs/slack-app-setup.md)**. The app is
configured by pasting **[slack/manifest.yaml](slack/manifest.yaml)** into Slack's app
manifest editor, so scopes, events, Socket Mode, Interactivity, the Messages Tab, `/pi`, and
the Agent Sessions experience are applied in one step (see [slack/README.md](slack/README.md)).

- [x] M1.1 App created from scratch; **Socket Mode enabled**; app-level token with
      `connections:write` → `~/.config/pi-chat/slack-app-token`
- [x] M1.2 Bot scopes, phase 0: `app_mentions:read`, `chat:write` (verified granted)
- [x] M1.3 Subscribed to the `app_mention` bot event (no Request URL under Socket Mode)
- [x] M1.4 Installed to the workspace → `~/.config/pi-chat/slack-bot-token` (0600);
      `[slack.access] allowed_users` populated; both token files verified as real
      (correct prefixes, no trailing newline, `chmod 600`); app must still be invited to
      a channel with `/invite @pi` if that has not happened yet
- [ ] M1.5 Apply the remaining scopes, events and settings in one paste: app →
      **Settings → App Manifest** → replace with `slack/manifest.yaml` → Save → reinstall.
      Slack shows a diff first. This covers the history/file/reaction scopes, message and
      agent events, the Messages Tab, Interactivity, `/pi`, and Agent Sessions.
- [ ] M1.6 If Slack does not show Agent Sessions after M1.5, ask a workspace/org admin to
      enable **AI agent experience** for the installed app. The manifest already declares
      the agent surface; without workspace support, `agents.sessions.setStatus` returns
      `feature_disabled`. Switching from the legacy assistant view is irreversible.

**Verified on 2026-09-26** with read-only API calls (`auth.test`,
`apps.connections.open`); tokens were passed via a stdin curl config so they never
appeared in `ps`:

| Fact | Value |
|---|---|
| Workspace | `Test` (`T6K8Y3FRR`) |
| Bot user | `U0C4TM8KT5F` — the mention is `<@U0C4TM8KT5F>` |
| Granted scopes | `app_mentions:read`, `chat:write` — phase 0 only, so M1.5 is still open |
| Socket Mode | `apps.connections.open` returns ok, so the app token can open a real socket |
| Allowed users | the owner's member ID is set in the live config |

**Exit:** met for phase 0, which is what M3 needs. M1.5/M1.6 cost one reinstall.
**Owner:** user.

### M2 — Repo prep (mechanical, independent of M0/M1) — ✅ DONE

- [x] M2.1 Module renamed to `github.com/tigersoldier/pi-chat`; the GitHub repo rename is
      still **the user's browser action** — the local `origin` URL stays on `pi-gchat`,
      which keeps working through GitHub's redirect after the rename
- [x] M2.2 Deleted every Google Chat artifact: `cmd/probe`, `scripts/`,
      `docs/`, `assets/`, `.github/workflows/static.yml`,
      `pi-gchat.toml.example`, `PRIVACY.md`, `TERMS.md`
- [x] M2.3 Dropped the GCP/Pub/Sub tree — `go.mod` now requires only
      `BurntSushi/toml`, and `go.sum` has no Google entries. The `pi-gateway` require
      is deferred to M3 on purpose: nothing imports `gwclient` yet and `go mod tidy`
      would drop it again. `go.mod` carries the commented `replace` line to develop
      against `~/code/pi-gateway`
- [x] M2.4 Rewrote `Makefile`, `README.md` (Slack-first, prerequisites, the command
      grammar), `.gitignore` (credentials and `*.token` are never committable) and
      `pi-chat.toml.example`
- [x] M2.5 `go build ./...`, `go vet ./...` and `go test ./...` are clean

**Beyond the spec:** the module would otherwise have held no packages, so M2 also added
`internal/config` (loader, defaults, `~` expansion, strict validation, unknown-key
rejection, redacted `Summary`) with unit tests, and `cmd/pi-chatd` with `--check` and
`--version`. This is the config half of M3.1; `make check` already validates the live
file. Runtime logging must still use `log/slog` in M3 — the `fmt` prints in `--check`
output are the command's product, not daemon logs.

### M3 — Phase 0 vertical slice (DESIGN §13)
One allowed user, one channel, **no database, no policy**. Thin on purpose: it touches
both unknowns (Slack ingress/egress and the gateway seam) in one runnable path.

- [x] M3.1 `cmd/pi-chatd` skeleton: config load, slog logging, signal handling — run as a
      systemd user unit (`packaging/pi-chatd.service`, `make install install-unit`)
- [x] M3.2 `internal/slack`: Socket Mode connect, `apps.connections.open`, envelope ack
      immediately (well inside 3 s), mention parse, thread key
      `{workspace}:{channel}:{thread_ts}`, `chat.postMessage`. Verified live: `auth.test`
      reports workspace `Test`, and the socket connects (`app=A0C4RJKV8P4`,
      `connections=1`, self-refresh in 50 m, ping keepalive every 30 s)
- [x] M3.3 `internal/bot`: throwaway admin connection → `gw_new_session` →
      `SwitchSession(path)` → `Prompt`, events via the connection's `OnEvent` handler,
      author answer from `GetLastAssistantText`
- [x] M3.4 Render the turn into the thread — `chat.startStream` / `appendStream` /
      `stopStream` with a patched-placeholder fallback, decided per turn and remembered
      per process
- [x] M3.5 **Deliverable: a streamed pi turn visible inside a Slack thread** — verified by
      the owner on 2026-09-27: `@pi hello` in a channel thread produced the answer in that
      thread. Log evidence: session
      `slack-t6k8y3frr-c0c4tmqnr8r-1790529157-569279` created in `~/work`, **no streaming
      warnings** (so `chat.startStream` accepted the recipient fields on a thread reply),
      and three `setStatus` frames from `pi-lens-lsp` that nothing had to answer.

**Verified so far:** `make live-test` (`PI_CHAT_LIVE=1 go test ./internal/bot -run Live`)
drives one real turn through the running `pi-gatewayd` with the configured tokens and a
real `pi`: session created, connection bound, prompt sent, deltas streamed, final answer
`"PONG"`. That covers M3.3; M3.5 is the same path with Slack on both ends.

**Three bugs the live runs caught** (all fixed and pinned by tests):

1. `message_end` was treated as the end of the turn, but one prompt emitted *two*
   messages — the flusher stopped on the first one and dropped the answer entirely.
   Terminal signals are `agent_settled` / `gw_turn{state:"settled"}` (DESIGN §4).
2. The flusher only rendered on its ticker, so a whole answer that arrived inside two
   ticks (all four deltas in 21 ms of a 2.4 s turn) was never rendered. It now renders on
   the way out too (DESIGN §4).
3. Every `extension_ui_request` was logged as "pi asked for UI input, which phase 0
   cannot answer". Only *dialogs* need an answer; `setStatus`/`notify`/`setWidget` are
   fire-and-forget and arrive on every turn (`--approve` does not silence them). The
   adapter now splits them by method, so the journal has no false alarms (DESIGN §6).

**Settled by the live run:** Slack accepts `recipient_user_id`/`recipient_team_id` on a
`chat.startStream` that also carries `thread_ts`. The documented "required when streaming
to channels" is therefore about channel-level streams; the defensive retry-without-
recipient path stays as insurance and has never fired.

**Exit:** the slice runs against the real daemon and a real `pi`.
**Depends on:** M0, M1.

### M4 — Phase 1 MVP — ✅ DONE

- [x] Allowlist enforcement **before any side effect**; denial message. Refusals are
      ephemeral and name the fact, never the configuration
- [x] SQLite (`threads`, `seen`, `pending_ui`, `admissions`) — the whole schema in one
      artifact; `threads` and `seen` are written in this phase, the other two wait for the
      features that fill them. Persist before ack; a failed claim blocks the turn rather
      than risking a double prompt
- [x] Session provisioning: project dir `<date>-<slug>` (slug from the first prompt, a
      counter on collision), `injected_prompt` rendering, deterministic session names,
      `approvals = "auto"` adding `--approve`
- [x] Thread-scoped sessions; root is session-less; warm/cold idle-close; startup reset of
      the warm marker; stale-warm repair in the sweep
- [x] Prompt → streamed answer, cursor persistence (on settle and on the sweep), `Resume`
      on re-dial
- [x] Commands: `/pi help`, `/pi status`, `/pi resume` (picker with buttons), `@pi /status`,
      `@pi /<command>` pass-through, near-miss guard; reserved phase-2 commands are
      answered rather than forwarded to the agent
- [x] `--approve` mode; systemd user unit (landed early in M3); startup orphan GC
- [ ] Warm-session cap with eviction and the bounded queue — **moved to M5**; phase 1
      counts warm threads and warns at the cap

**What landed where:** `internal/store` (SQLite in WAL, one writer, schema version),
`internal/workspace` (provision, injected prompt, worktree cleanup, orphan sweep),
`internal/bot` (command vocabulary, gateway reads through a narrow `gateway` interface,
provisioning wiring, idle sweep), `internal/slack` (slash commands, buttons, DMs, plain
thread text, notices and ephemeral answers).

**Verified live** (`make live-test`, 3.7 s against the running daemon and real pi): the
first prompt created session `slack-t-live-c-live-…` in a project directory named from the
prompt (`~/work/2026-09-27-reply-with-exactly-the-single-word`) and streamed `PONG`;
closing the connection marked the thread cold; the next prompt re-bound **the same
session** at cursor seq 132 and answered `PONG2`; the cleanup deleted the session through
the gateway and removed the directory (`removed=true left=[]`) — which also exercises the
phase-2 delete path early.

**Bug a test caught:** the interaction `response_url` reply matched on the substring
`"ok"`, so `{"ok":false,"error":…}` — exactly what an expired response URL answers — read
as success. It now parses the answer, accepts both documented shapes (the bare `ok` and an
envelope), and never mistakes a failure for a success.

**Exit:** the slice runs against the real daemon and a real `pi`.
**Depends on:** M0, M1, M2, M3.

### M4 review findings — what they changed

Four independent reviews (design gap, correctness, tests, structure) ran against the M4
commit. They converged on the same two session-identity bugs, which is what made them
worth fixing before M5 builds `/delete` on top of this base.

**Fixed (each with a regression test):**

| Finding | Why it mattered |
|---|---|
| `ensure` trusted a connection that was alive but **unbound** | After an external `gw_stop_session`/delete the daemon unbinds clients without failing the connection, so the next prompt created a **second session** — the exact defect DESIGN §3 documents, and what invariant 1 exists to prevent. It now checks the binding, not just the connection |
| The 429 retry re-sent a **drained body** | An `http.Request` consumes its reader, so every retry posted no parameters, turning a rate limit into a failure |
| `threadFor` could **overwrite a row** it failed to read, and two concurrent new-thread turns could clobber each other's session identity | A lost row means a second session plus an orphaned worktree the next sweep would delete. A failed read is now an error, and new rows are written through the thread under its lock |
| The channel half of the allowlist refusal was **dead code** | A listed user in a disallowed channel was told to join the allowlist, and the journal recorded the wrong reason |
| `deleted` was never written | DESIGN §4 invariant 3 had no implementation: the row kept pointing at a tombstoned session. `forgetSession` now marks the thread deleted, keeps the key, and leaves the working directory alone |
| `/status` could **end a running turn early** | `get_state` also pokes gwclient's turn latch, which wakes `AwaitSettled`; the model is now read only between turns |
| Replay frames could leak into the first turn after a re-dial | The turn marks itself prompted before prompting, and anything earlier is dropped as a previous turn's |
| A failed session creation left its **project directory** behind | Only the next startup sweep would have found it |
| `update` flushed outside its lock | Two writes could land out of order, leaving the database with an older snapshot than memory |
| Dead code, two loaders for one row, `TeamID` vs `Workspace`, a hardcoded platform name, duplicated rune trimming | Structure findings; all removed or unified |
| Docs claiming unbuilt features (`files:read`, `reactions:write`, the agent events, `setStatus`/`rename`/`Abort`) | Now marked phase 3 in the Slack manifest, tutorial and DESIGN |

**Accepted, not fixed (with the reason):**

- **`cmd/pi-chatd` has no tests** (0% coverage) and the startup order — open store, reset
  warm markers, sweep, then socket — is verified only by running it. Worth a stub-`pi`
  harness (the approach in DESIGN §13) so the socket and the wiring are testable without
  a workspace.
- **No concurrency test drives two turns through one thread.** `-race` covers the code
  that runs, but nothing runs two goroutines against one thread; the lock discipline is
  documented and reviewed, not exercised.
- **Slack payload fixtures are invented, not recorded.** The shapes match the docs and the
  interactions seen so far, but a captured `app_mention`/`block_actions` sample would lock
  them to Slack rather than to our reading of it.
- **`progress_ts` is read only at startup.** Recovery marks the persisted in-flight reply
  interrupted before ingress; a restarted process cannot resume a stream it never held.
  The handle is cleared only after the platform accepts that update (DESIGN §7).
- **The transport acks before `seen` is written.** Socket Mode demands an ack within three
  seconds, so the claim cannot precede it; a crash in that window loses a message Slack
  will not redeliver. DESIGN §7 records the trade-off.

### M4.6 — the agent surface

- [x] `slack/manifest.yaml` is the single maintained app manifest and declares Slack's
      agent messaging experience; the bot continues without the agent UI where unavailable
- [x] Status follows the turn: `agents.sessions.setStatus` on `busy` → `idle`, mapped from
      a platform-neutral vocabulary, best-effort, and asked once when the install cannot
      show one (`feature_disabled`, `missing_scope`)
- [x] The stop button works: `agent_session_stopped` → `ActionStop` → abort the session,
      with a stale status cleared when nothing was running
- [x] A DM message is a prompt: a plain message in a DM or group DM now roots a thread,
      because a conversation the bot was added to has no ambiguity about who is being
      addressed — and because a suggested prompt arrives exactly that way
- [x] Suggested prompts are computed from `paths.repos_root` when the user opens the
      conversation, not declared in the manifest, and nothing is offered when there is
      nothing to name (`assistant:threads.setSuggestedPrompts` needs `assistant:write`
      and, in an agent app, must omit `thread_ts` — Slack fails the call silently if it is
      present)

**Exit:** the status appears in Slack and the stop button stops the turn.
**Depends on:** M4.

Not built in M4.6: Slack session titles via `agents.sessions.rename` (planned for M7).
M5 implements `suspended` while waiting for approval and `closed` on `/delete`.

### M4.7 — the thread conversation, and the instruction that explains it

Agreed in the 2026-09-27 interview (DESIGN §4 lists the decisions, and which parts are
still open). The upstream half is settled: pi-gateway v0.1.3 shipped durable spawn
configuration and removed the `inject` command, because no released pi exposes the
primitive over RPC — so the instruction is client-side, and there is nothing left to wait
for.

- [x] Upgrade: build and install `pi-gatewayd` from v0.1.3 (`119f0f2` was running), bump
      `go.mod` to `v0.1.3` (pi-chat compiles and its tests pass against it), and confirm
      `gw_welcome.features` carries `spawn_config`
      — done and verified: the daemon is v0.1.3 (`a47e0ad`), features report
      `["spawn_config"]`, a `--append-system-prompt` survives a daemon restart (the
      catalog still reports it, i.e. it came from the sidecar), `go test ./...` and
      `-race` are green, and the live test passes against the new daemon. Verification
      also found a bogus sidecar keyed by the daemon's cwd on every `gw_new_session`,
      which `delete` cannot remove — written up in the proposal's Outcome section and
      [filed as pi-gateway issue #1](https://github.com/tigersoldier/pi-gateway/issues/1).
- [x] The instruction: add it to the `--append-system-prompt` that `bot.piArgs` already
      builds for sessions we create, and prefix it to the first prompt we send in an
      adopted session inside `<slack-specific-instructions>` markers — re-sent after an
      observed `compaction_end`, never per turn
      — built: `internal/bot/instruction.go` (the text, the `(pi-chat instruction v7)` marker
      that identifies it, and `appendSystemPrompt`, which coalesces the configured
      `pi_args` and the project's injected prompt into **one** flag instead of risking
      two), the catalog check for whether a session already carries it
      (`gw_list_sessions[].spawn`, so a session made before this build is not trusted
      because its name looks like ours), the adopted-path prefix, a re-send after a
      *successful* `compaction_end` (applied to the thread, because it can arrive between
      turns while its consequence outlives the turn it happened in), and the permanence
      distinction — a system prompt survives compaction, a message does not. 8 new tests,
      including one that guards the text still explains the transcript.
- [x] Observation: fetch the thread with `conversations.replies` from the previous turn's
      trigger, fold the labelled transcript into the prompt, bound it, and write the
      omitted text to a per-thread file (DESIGN §4, decisions 4 and 5)
      — built: `internal/bot/observe.go` (fetch, `[Name (U123)]` lines, ~10k budget keeping
      the newest, a message cut at ~2k, the omitted text written to
      `<state dir>/threads/<session>/observed-<ts>.md` and named in the block, at most 20
      files per thread), `internal/slack/replies_test.go`'s `API.Replies` (paginated, capped
      at 600) and `Platform.Conversation` (drops joins, marks the bot's own messages,
      resolves names through a cached, latching `users.info`), the `observed_ts` watermark
      with its schema migration (`store` schema 2), and the turn wiring in `runTurn`
      (fetch after the session exists, advance the watermark only after `Prompt` is
      accepted). 17 new tests, including the bounding, the file, the failure paths and the
      migration.
      **First live proof, 2026-09-28 11:57:** the watermarks of both threads moved
      (`observed_ts` empty -> set, which a failed fetch leaves alone), the journal has no
      "cannot read what the thread has been saying", and the agent — asked to reply in
      Chinese and restate the thread — recited it in order from its first message, including
      a message that never became a turn of its own and could therefore only have reached it
      through the transcript.
- [x] `users:read`-driven labels in the transcript, with the ID-only fallback when the
      scope is missing (the adapter latches after the first refusal, so a plain-bot install
      pays for one failed call, not one per message)
- [x] `users:read` in the Slack manifest and the scope table in
      `docs/slack-app-setup.md`, so labels carry names. **The app still has to be reinstalled
      for it to take effect**: until then a transcript reads `[U123]`, with one warning in
      the journal and no further attempts (`users:read` is a *new* scope, so Slack disables the
      install until it is granted)
- [x] Grammar: DM messages turn, channel-thread plain text is observed only, mentions
      register a thread without provisioning, a top-level DM message starts a new session
      with a visible notice, and a **group DM behaves like a channel** rather than like a
      one-to-one DM (decided 2026-09-28: with two or more people in it, the conversation
      is no longer only the bot's address, so only a mention turns)
      — built: plain text in a channel thread or a group DM no longer starts a turn (the
      adapter stops treating `mpim` as direct; the core drops anything not addressed, and
      the next turn reads it back as context through the watermark), a top-level DM
      message announces a new session when the DM already had one, and `@pi /new [<text>]`
      retires the thread's session immediately — letting go of the connection, saving its
      cursor, clearing the row's session fields and watermark — while the session file,
      project directory and pi process stay, recorded in the new `retired` table so the
      startup sweep keeps the directory and `@pi /resume` can restore it in the same thread.
      A thread's later sessions get a generation suffix (`…-2`), so a thread with more than
      one session keeps an unambiguous catalog. Store schema 3, verified by migrating the
      live database 2 -> 3 with its rows intact. 14 new tests (8 core, 6 store) plus two
      rewritten for the new group-DM and plain-text rules.
- [x] Use the new client surface where it simplifies what exists: `spawn` from the catalog
      now decides whether a session already carries the instruction, instead of trusting a
      session name that cannot tell a session made before the instruction existed
- [x] `unbound: true` from stop/delete — satisfied differently, and more simply than the
      original note expected: the paths that unbind a thread on purpose (`/delete`, and
      later eviction) dial with the admin token on a throwaway connection and close the
      thread's own connection first, so there is no binding of ours to clear from a
      response. A session deleted *outside* pi-chat arrives as
      `gw_session_state{state:"deleted"}`, which the turn path turns into `forgetSession`
      (the row keeps its key and the next message starts fresh), and a connection that
      merely lost its binding is caught by `bound()` on the next attach.

**Fixed after the first real conversation (2026-09-28)** — three defects the first live
use found, all of them in paths the stubs could not see:

- [x] **One message, two turns.** Slack reports a mention twice — `app_mention` and
      `message.channels`, same `ts`, two different `event_id`s — and the core claimed a
      turn by event id, so one request posted two answers (visible in the `seen` table as
      two ids in the same second, and in the journal as two turns ten seconds apart).
      A message is now claimed by its own identity, `msg:<workspace>:<channel>:<ts>`,
      which is what all deliveries of it share; input a message cannot identify (a slash
      command, a button, an event with no timestamp) still claims by event or envelope id.
      4 new tests: the three shapes a twin arrives in, the two deliveries disagreeing
      about *why* they were routed, and — the guard against over-reach — that two
      messages in one thread are still two turns. Also verified in isolation that the
      second delivery is dropped synchronously, before any session is touched.
- [x] **The conversation never arrived.** Every Web API call went out with a JSON body,
      and Slack parses a JSON body for some methods while ignoring it for others, so the
      arguments look absent rather than malformed: `conversations.replies` answered
      `invalid_arguments` on every turn and `users.info` answered `user_not_found` for
      users that exist (including the bot's own id). Measured against the live API before
      changing anything: the same call as JSON fails with any arguments at all, and as a
      form body it reads 20 messages. Arguments now travel form-encoded — scalars as
      text, structured values (`blocks`, `prompts`) as the JSON string Slack documents for
      a form body — which every method accepts; the stub now parses what Slack parses and
      answers the strict methods the way Slack answers, so a JSON body cannot pass a test
      and then fail in a workspace. 3 wire-shape tests, plus a new opt-in live test
      (`internal/slack/live_test.go`). Verified live through this client: 20 messages read
      from the real thread, and `U6K8Y3FV1` resolved to `tigersoldier`.
- [x] **An unaddressed message drew an allowlist refusal.** The allowlist was consulted
      before the question of whether the bot was addressed at all, so an unlisted person's
      reply in a thread got a visible "I am not allowed to work for you". The drop now
      comes first: a message nobody addressed is not a request, so there is nothing to
      refuse — their mention, or their DM, is refused as before. 2 new tests.
- [x] Also fixed while in there: the core filters the observation boundary itself, because
      Slack's `oldest` is inclusive and the message a previous prompt carried could
      otherwise return as a remark somebody made. 2 new tests.
- [x] **One path per message, in the adapter** (decided 2026-09-28, in place of "dedupe the
      two deliveries after the fact"): a DM is answered by `message.im` — the conversation
      is the address, and Slack does not send `app_mention` for a DM at all — and a channel
      or group DM by `app_mention`, which is Slack's own statement that the bot was
      mentioned and therefore right to trust where reading `text` for `<@U…>` is our
      inference. Everything else in a room — plain text, a reply in a thread — is
      conversation, dropped in the parser because the next turn fetches it. The two events
      still *arrive*: the manifest says what the app may receive, the adapter says what
      pi-chat answers, so a workspace that subscribes to more cannot change the routing.
      The core's identity claim stays as the net under the drop, and an unaddressed message
      now costs neither a claim nor a turn. Tests: the four contexts, plus the two events
      that used to double-answer.
      **The assumption this rests on, checked with the first message after deploying:**
      `app_mention` fires for a mention *inside a thread*, and a channel root mention
      starts a thread of its own. Both were sent 2026-09-28 11:55–11:57 and both were
      answered, each with exactly one turn: `bound the thread to its session` for the
      thread mention and `created session` for the root one. The thread turn is the proof,
      because its `message` delivery is dropped by the rule above — app_mention is the only
      way it could have been answered. (Two third-party reports say otherwise; this
      workspace says the reports are stale.) The rule stays as it is.

- [x] **`/pi resume` never showed its picker, and said nothing about it either.** Slack
      refuses a whole message with `invalid_blocks` when one actions block repeats an
      `action_id`, and the picker gave every session's button the same one — `resume`.
      Measured against the live API while fixing it: two buttons sharing an id are refused,
      the same two with distinct ids are accepted, the same id in two *separate* blocks is
      accepted too, and the count is why it looked intermittent (one button fine, four
      refused). The adapter now adds the button's position to the id it renders and takes
      it off again when the press comes back, so the core keeps naming a button by what it
      means. The silence had a second cause, also fixed: the failed command's answer went
      out through the same `response_url`, so a refused reply path produced nothing at
      either end — a notice that cannot be answered through the interaction's own URL is
      now posted instead. 4 tests (unique ids per block, the id round trip through a press,
      the rendered buttons, and the fallback).

- [ ] The workspace's app answers `not_agent_app` for
      `assistant.threads.setSuggestedPrompts`, and it latched `feature_disabled` for
      `agents.sessions.setStatus`: whatever it is installed as now, it is not an agent
      app, so the suggested prompts (M4.6) and the session indicator are dormant. Nothing
      to code — turns, commands and `/pi status` do not need either — but installing from
      `slack/manifest.yaml` (and any Slack-side agent feature that has to be
      switched on first) is what makes them live. Found by the new live test, which is why
      that test skips on a capability answer rather than failing.

**Found by the second live round (2026-09-28, `/pi resume` and `/pi delete`)** — three
defects the first round could not reach, because until then neither command had ever run:

- [x] **The picker's buttons were filenames.** `sessionLabel` used the session's *name*,
      which the catalog leaves empty for sessions pi-chat did not create, and fell back to
      the file — so the sessions on offer read
      `--home-pi-.emacs.d-private--/2026-09-04T16-23-14-361Z_01a06d3b-….jsonl`. It now
      leads with the catalog's `Title` (the first thing asked in the session, which the
      gateway already computes), cut to its first line with pi's skill/template wrapper —
      and the "References are relative to …" boilerplate inside it — removed; then the
      session's own name, then the file. It ends with the last element of the working
      directory, plus `live` when pi is already running for that session. When the
      platform's cap bites it is the title that gives way, because the directory is the
      half that tells two sessions of one repository apart. What is offered is unchanged:
      a session a thread owns, or one pi-chat created itself, is still not in the list.
- [x] **Adopting a session looked like nothing had happened.** The attach worked — the
      journal has `bound the thread to its session` — and the notice saying so went out
      with the thread set and no channel: `chat.postMessage: channel_not_found`. The
      adapter now takes the channel from the thread when a notice does not name one, and
      the notice says how to continue in the thread it just opened: a channel thread
      answers mentions, a DM thread answers anything. Without that sentence the first
      message in an adopted channel thread is dropped as unaddressed conversation — by
      design, and in silence — which is what "after resuming it doesn't work" was.
- [x] **The delete confirmation did nothing and said nothing.** Slack's payload for a
      button on an *ephemeral* message carries no `thread_ts`, so the press arrived with
      nothing to act on: the handler logged `a delete arrived without a thread to delete
      in` and returned. A press is now resolved through the session it names — whichever
      thread owns that session is the thread the button belonged to — and a press that
      resolves to nothing still answers where it was pressed, because a button that
      answers nothing is indistinguishable from a broken bot. A *replacement* the response
      URL refuses also falls back to posting, so the outcome of a confirmed delete cannot
      vanish. 9 new tests across the two changes: the label tiers and the skill wrapper,
      the notice's channel and wording, a press with no thread, and a press naming a
      session that belongs to nobody.

**Found by the third live round (2026-09-28, replying in a resumed thread)** — one
diagnosis and two fixes, from a single report ("replying in the resume thread still
doesn't work"; "it should know the context if it's in a channel or DM"):

- [x] **A reply in an adopted thread did nothing, and said nothing.** The adoption bound
      the session — the journal has `bound the thread to its session` — and the reply was
      plain text in a channel thread, which the grammar watches and never answers, by
      design. Nothing was recorded either, so nothing could be explained afterwards: the
      drop happened in the adapter, before the core, and the `seen` table has no row for
      it. Two changes: the adapter now hands a room `message` event that does *not* mention
      the bot to the core **unaddressed** (a mention's twin is still dropped, so one
      message still gets one turn), and the core answers the first such message in a
      thread that has a session with one ephemeral note — "reply with `@pi <what to do>`"
      — recorded in the same table that dedupes messages, so a side conversation gets one
      note and then silence. A thread with no session still gets nothing, and still writes
      no row. 2 new tests, plus the one whose premise this changes (`want silence` becomes
      `want one note, once`), plus a test that plain text at a channel root is still
      dropped in the parser: no thread, nothing to read back, nobody to tell.
- [x] **The adoption notice told a DM it was a channel.** It now says the rule that
      applies where it is posted — a channel thread answers mentions, a DM thread answers
      anything — which meant letting the context travel with the interaction: `Direct` is
      now part of `Command` and `Action`. Slack names a one-to-one conversation
      `directmessage` and ids it with a D; the name decides, the id is only a fallback,
      and neither turns a group DM into an address. 4 new tests.
- [ ] **Pending the next reply:** whether Slack delivers `app_mention` for a mention
      inside a thread *whose root message the bot posted* — which is the thread
      `/pi resume` opens, and the only kind never tested (every earlier thread was started
      by a person). The adapter is instrumented for it now (debug level, with the event
      type and whether the bot was mentioned), so one reply settles it; if Slack sends only
      `message.channels` there, the fix is to accept a room message event that mentions the
      bot when no `app_mention` arrives for it.

**Exit:** a channel thread where the bot answers mentions, sees what other people said
since its last turn, and knows what the transcript means — with the instruction installed
once, not per turn.
**Depends on:** M4.6, pi-gateway v0.1.3.

### M5 — Phase 2

- [x] Opt-in read-only chat-tools v1: embedded TypeScript extension, private bounded UDS
      broker, exact session-path binding lookup, Slack thread/message/profile reads,
      gateway `spawn_config` feature check, extension health verification, binding
      revocation, and unit tests. Live Slack, gateway restart and cancellation-in-Pi
      acceptance runs remain to be done in the deployment environment.
- [x] `@pi /delete`: a button confirm (ephemeral, `Delete session` in danger red and
      `Cancel`), then the gateway's `DeleteSession` on a throwaway admin connection, then
      the worktree/branch cleanup, then the row marked `deleted` so its key stays reserved
      and the next message here starts a fresh session. It refuses while a turn is running
      — the answer is "stop it or wait", not a force delete — and both buttons carry the
      session path the confirmation named, so a press that lands after a `/new` refuses
      instead of deleting the successor. An adopted session (no `ProjectDir`) loses only
      the session; a session the gateway no longer has is not an error, and the cleanup
      still runs. 10 tests: the question before the act, the deletion itself, leftovers the
      cleanup deliberately refuses to touch, a running turn, a stale confirmation, an
      already-gone session, a gateway failure, cancel, a thread with no session (which
      writes no row at all), and an adopted session's directory. The write half of the
      gateway is its own `lifecycle` interface with its own admin dial, and `/pi status`
      now counts the states it names instead of counting a deleted row as cold.
- [x] `@pi /abort`, `@pi /model [provider/model]`, `@pi /stop`: abort preserves the
      gateway queue; model listing/switching binds only an existing session and refuses
      during a turn; stop releases pi-chat's own binding then calls admin
      `StopSession(force:false)`, keeping the session file/worktree and refusing busy/shared
      sessions. Unit tests cover command routing, no-session behavior, stop state and exact
      configured model selection; deployment acceptance remains pending.
- [x] Steering controls (DESIGN §5): `@pi /steer <text>`, and bare `@pi /steer`
      promoting the caller's oldest still-waiting prompt when the turn has no steer yet.
      Requester-only, three per turn, ephemeral acks/errors, `:zap:` plus pi's
      `queue_update` as the status truth, and abort returning a still-pending promoted
      steer to the queue. Unit and race tests cover the command, promotion rollback,
      abort requeue, and the reaction transitions; no new Slack scopes and no gateway
      change. Live Slack acceptance remains pending.
- [x] Interactive approvals: `confirm`/`select` buttons and `input`/`editor` modals via
      `trigger_id`; `pending_ui` stores an opaque route id, original request id, thread/session,
      method and expiry; buttons and modal submissions answer through `RespondUI`. Expired and stale dialogs are
      retired without replying to a successor session. Slack's current `views.open` reference requires no additional OAuth scope.
- [x] Status `suspended` while a turn waits for an answer.
- [x] Status `closed` on delete
- [ ] Slack session titles via `agents.sessions.rename` (M7)
- [ ] Warm-session cap (default 8) with evict-idle → bounded queue → refuse; never force;
      skip attached sessions (DESIGN §8)
- [ ] Streaming → patch fallback hardening

### M6 — Phase 3

- [ ] Message shortcut for in-thread discovery; `setTitle`/`setStatus`; suggested prompts
- [x] Image passthrough (2026-10-03): retain file IDs/names and `file_share` messages;
      download PNG/JPEG/GIF/WebP through `files.info` with authenticated, host-restricted
      requests; send native images on the gateway prompt, including image-only requests
      and retained thread context. Trigger-first dedupe, four-image/5 MiB-per-image/
      10 MiB-total limits, eight-read cap, bounded timeouts and visible failures.
      Regression coverage includes the actual gateway wire frame, private downloads,
      unsafe redirects, scope errors, thread filtering and size limits.
- [x] General attachment passthrough: non-image uploads keep their Slack file identity,
      stream through the authenticated files.info download path, and are saved into a
      session-scoped attachment store with safe filenames, 0600/0700 permissions,
      configurable file count/byte/turn/session limits, oldest-first quota pruning,
      delete cleanup and startup orphan sweeps. Prompts carry a path/MIME/size manifest
      inside the trigger or conversation block; the instruction marks uploads as
      untrusted data. Regression coverage includes real Slack OpenAttachment streaming,
      image classification, sign-in HTML rejection, file limits, retention, cleanup and
      transcript ordering.
- [x] Outbound file sending: opt-in `[outbound_files]` grants the shared chat-tools
      extension and broker a separate `send_file` capability for new app-surface sessions.
      `chat_send_file` validates workspace paths, rejects sensitive files and escaping
      symlinks, snapshots into 0600 turn staging with configurable limits, and uploads
      through Slack's external upload flow after the final reply; abort/failure discards
      staging, upload errors are visible, and startup sweeps orphaned staging. Tests cover
      broker capability routing, path/limit rejection, snapshot ownership, upload failure,
      Slack upload/scope/URL checks and cleanup.
- [ ] `/pi resume` picker polish; metrics

### M7 — Context-aware agent sessions

- [ ] Decide the context/permission/retention contract: per-message `app_context` snapshot
      versus an event-maintained cache, and whether `assistant.search.context` is allowed
      for explicit retrieval. Choose source-link and prompt-injection handling before adding
      workspace search.
- [ ] Add concise Slack session titles on creation, handle user renames with
      `agents.sessions.rename` and `agent_session_title_changed`; keep Slack titles separate
      from local Pi session names.
- [ ] Implement the selected context path with bounded results and source links; keep
      read-only access explicit and scoped.

**Exit:** the selected context model and retention contract are documented, titles survive
user renames, and tests cover event parsing, search boundaries and source rendering.

### M8 — Long-task progress and user controls

- [x] Render each visible assistant message as its own Slack reply, finalizing a narration
      message when its tool call starts so it never merges into the answer. Rotate a long
      reply segment before Slack's 10-minute stream timeout, keeping the session
      `processing` and restoring that status if Slack finalized the old stream first. The
      12,000-character budget still defers to a bounded final patch at settlement;
      stop/cancel behavior is unchanged.
- [x] Post observed tool progress as its own Block Kit message: a task card for one step,
      a plan for two or more, publishing at most 40 distinct titles plus one aggregate row.
      A repeated safe title reuses its row and carries a count, so a single-tool loop stays
      a compact card instead of a wall of identical rows. Progress markers supply the step
      titles; unmarked calls fall back to a safe tool name. Only safe titles/status are
      exposed (never tool arguments, output, or private reasoning); `chat.update` is
      coalesced to Slack's three-second cadence with a fresh `block_id` per plan update. The
      plan is never the reply segment, so it stays visible after the answer arrives. Status
      `processing`/`suspended` is renewed before Slack's one-hour lease expires, and a
      persisted in-flight reply segment is marked interrupted before ingress after a restart.
- [ ] Add answer-level feedback controls and handle submissions without retaining response
      content by default.
- [x] Make interactive approval the default for consequential tool actions, and keep
      automatic approval as an explicit opt-in: `behavior.approvals` now defaults to
      `"interactive"`, so `--approve` is added only when the owner sets `"auto"`.
- [x] Bound the wait for a thread's turn by its progress, not a fixed total: streaming
      output refreshes the inactivity budget, a tool's explicit timeout replaces it and is
      shown in the progress card, and a stalled turn is answered with how long it has run,
      the open tool call (and its timeout when specified), and `@pi /abort`. A turn whose
      tool call never returns used to hold the thread's slot and swallow every later
      message silently.

**Exit:** the progress lifecycle and approval default are implemented and unit-tested;
feedback controls and live Slack acceptance still need to land before the full milestone is
complete.

### Parallel — upstream fix (user, in the pi-gateway repo)

- [ ] Set the daemon's "must rebind explicitly" flag for `stopped`
      (`reason: requested|forced`), not only `deleted`; distinct message for
      stopped-vs-deleted. Repro and detail: DESIGN §3 "Pending upstream ask"

Not required for M3, but required before `@pi /delete` and eviction (M5) are safe;
`DESIGN.md` §4's attach-before-prompt invariant is the interim guard.

---

## Environment facts

| Thing | Value |
| --- | --- |
| Repo | Feature worktree `/home/pi/code/worktrees/pi-chat/slack-progress-report`, branch `feat/slack-progress-report` (based on `origin/main` at `0b4b0b7`); origin is `git@github.com:tigersoldier/pi-chat.git` |
| Module | `github.com/tigersoldier/pi-chat`, Go 1.26.4 |
| Design | `DESIGN.md` (14 sections + decision log §15) |
| `pi` binary | `~/.local/bin/pi` |
| `pi-gatewayd` | host service last recorded at v0.1.3; Go dependency in this worktree is `v0.1.4-0.20261011164612-b545c9e1d3c7` (`b545c9e`), protocol 1. The binary has not been installed/verified by this worktree |
| Gateway state | `~/.config/pi-gateway` (port + tokens + `tokens.json`) |
| Bot config | `~/.config/pi-chat/config.toml` (0600), state in `~/.local/state/pi-chat/` |
| Scratch gwclient consumers | `/tmp/gwtest2` (earlier validation) |

### Upstream facts to keep in mind (verified against v0.1.2, M0 probe)

- Exported packages usable: `gwclient`, `protocol`, `config`, `piargs`.
- `admin` required for `gw_new_session` / `gw_stop_session` / `gw_delete_session`;
  `control` for `set_model`, `compact`, `set_session_name`. `operator` lacks `control`,
  so the thread token is minted from explicit capabilities, not the role.
- One connection binds to exactly one session; `SwitchSession` rebinds, and
  **`gw_new_session` rebinds the connection that issued it**. There is no unbind
  command: only closing the connection drops the binding. **Consequence: the admin
  connection must be throwaway, not pooled** — otherwise every session it created keeps
  a phantom attached client and can never be evicted (`session_attached`).
- `extension_ui_request` is one frame type with two meanings, split by `method`:
  dialogs (`select`, `confirm`, `input`, `editor`) are routed to the turn's author
  (`gw_turn.author`) with a fallback to the most recently active `ui` client and
  `ui_stale` for non-owners; fire-and-forget (`notify`, `setStatus`, `setWidget`,
  `setTitle`, `set_editor_text`) are broadcast and must never be answered. `--approve`
  does **not** stop `setStatus`/`setWidget` frames. `statusText` carries raw ANSI SGR
  sequences — strip them before rendering.
- Delete tombstones the path for the daemon's lifetime; a repeat delete/attach answers
  `unknown_session`; session file removed after pi is reaped.
- Stop/delete **unbind** connections rather than closing them; attached clients never
  block a delete; `session_attached` / `session_busy` gate a non-forced stop;
  `defaultStopGrace = 5s`.
- Still open upstream (bot-side mitigations are ours): durable creator tags (in-memory),
  prompt idempotency, connection caps.
- v0.1.2 shipped the delete/stop requirement this project specified, including
  `TestDeleteUnbindsEveryClient`, `TestDeleteWaitsForPiReap`, `TestConcurrentAttachAndDelete`,
  `TestCommandsAfterDeleteDoNotCreateASession`, tombstones and the bridge `errSessionDeleted` fix.

### Slack facts that constrain the design

- **Developer slash commands cannot be invoked in message threads** (built-ins and Giphy
  only), and the slash-command payload has no `thread_ts`. This forces the two-form
  grammar: `/pi <cmd>` at root, `@pi /<cmd>` in threads. Solved — see `DESIGN.md` §5.
- Socket Mode apps cannot be Marketplace-listed; Socket Mode distributes events across
  connections, so the bot must stay single-instance.
- Slack retries events by `event_id` — the reason `seen` is mandatory.
- Streaming: `chat.startStream`/`appendStream`/`stopStream`, chunks accept
  `markdown_text` and `task_update` (256-char limit) with `task_display_mode`; channel
  streaming needs `recipient_user_id` + `recipient_team_id`; `assistant.threads.setTitle`
  needs `assistant:write`, while `assistant.threads.setStatus` accepts
  `chat:write` (Slack is narrowing it to `chat:write` alone), and Slack is migrating
  both to `agents.sessions.setStatus` / `agents.sessions.rename`.

### Testing approach

Run the real `pi-gatewayd` pointed at a **stub `pi` binary** (`--pi`), so the gateway
contract is exercised for real while the agent is fake; drive the adapter with recorded
Slack payloads. Cheaper and less brittle than mocking `gwclient`.

---

## Next action

1. Local validation passes: `go test ./...`, `go test -race ./...`, and `go vet ./...`.
   This worktree implements `/abort`, `/model [provider/model]`, and a non-forcing `/stop`.
2. Continue M5 with warm-session eviction/queueing and streaming fallback hardening. M7
   still needs its session-title/context policy. M8's progress-report path and interactive
   approval default are implemented; feedback controls and live Slack acceptance remain.
   Interactive approvals need live acceptance; they require no additional `views.open` scope.
3. In the deployment environment, enable `[chat_tools]`, install/build the pinned
   pi-gateway revision, and verify bounded Slack reads, missing scopes, cancellation, cold
   resume, daemon restarts, retired-session resume, and deletion/revocation. Live acceptance
   remains outstanding.
4. Whenever you like, rename the GitHub repo to `pi-chat`; the upstream stop-rebind ask
   is unchanged and the spawn-sidecar issue remains filed.
