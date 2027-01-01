# Chat tools

`[chat_tools] enabled = true` opts newly created Pi sessions into a small, read-only Slack tool set. The default is off. It exposes `chat_read_thread`, `chat_read_message`, and `chat_get_user`; it does not expose search, arbitrary Slack API calls, or writes.

`[outbound_files] enabled = true` is a separate, opt-in capability that adds `chat_send_file` to the same shared extension and broker for newly created app-surface sessions. It is never implied by `[chat_tools]` and is not granted to the self-DM surface. The agent supplies only a workspace path and optional caption; the broker verifies the active turn and durable session binding, rejects paths outside the session workspace, escaping symlinks and sensitive filenames, snapshots the file into a private per-turn staging directory, and the core uploads it into the bound thread after the reply finishes. Staging is not sending; aborted or failed turns discard it, and upload failures are reported visibly. Limits live under `[outbound_files]` (`max_files`, `max_file_mib`, `max_turn_mib`), and the Slack app needs `files:write`.

## How access is bound

Each new tool-enabled session receives a versioned pi-chat TypeScript extension through `--extension`. pi-gateway persists that spawn argument, so its Pi process can reload the extension after hibernation or restart. At creation pi-chat verifies the gateway advertises durable `spawn_config`, checks that the session catalog records the installed extension path, checks the live extension health marker, then commits the thread row and a separate session-path binding in one SQLite transaction before sending the first prompt. A pending create recovered after a lost reply passes the same checks before it is bound.

The binding records only the canonical session path, Slack provider/surface/workspace, originating channel/thread, capabilities (`read_*` and/or `send_file`), extension version and active/revoked state. It contains no credentials or chat content. Every call resolves the current Pi session path against that table; a missing, revoked or unsupported-version binding is denied. Provider, workspace, credential surface and allowed-channel policy come from the stored binding and daemon configuration, never tool arguments.

The extension makes bounded HTTP requests only over the private Unix-domain socket. The socket parent and extension directory are mode `0700`, the socket and extension file are `0600`, and pi-chatd rejects replaceable path ancestors or a socket already owned by another live listener. The extension contains no Slack credentials and cannot call Slack directly. Pi, pi-chatd and pi-gatewayd must share a host and OS identity. This local boundary does not protect against arbitrary code already running as that user.

## Inputs and bounds

Slack references may be a workspace permalink or a `CHANNEL_ID:THREAD_TS` reference; `chat_read_message` also accepts `CHANNEL_ID:THREAD_TS:MESSAGE_TS`. Permalink hosts must match the authenticated workspace. User references are Slack user IDs or `<@USER_ID>` mentions. The provider rejects unsupported shapes, foreign workspace links, disallowed channels and items Slack says are inaccessible.

Calls read one Slack page only, with configurable limits of at most 50 messages and 16 KiB of result text by default. The default deadline is 15 seconds. Request bodies are capped at 32 KiB, with per-session and per-app rate limits. Profiles contain only a display name and title; email and other profile fields are not returned. Results mark chat/profile content as untrusted data. Message and profile contents, arguments, and tokens are not logged.

Pi session files normally persist tool results. Anyone else attached to the same Pi session can see them, and—because tools are session-wide—can invoke the loaded extension too. A user allowlist does not narrow the Slack app's own visibility; configure `slack.access.allowed_channels` for that policy.

## Resume, deletion and opt-out

Bindings survive daemon restart and are keyed separately from thread ownership so retired sessions can still be resumed by their originating thread. Deleting a session or receiving a definitive gateway deletion revokes its binding. Reusing an active session from a different origin is not silently rebound. Enabling `[outbound_files]` later does not grant existing sessions the `send_file` capability; use `/new` to create a session with it.

Existing or externally adopted sessions without a pi-chat binding remain usable as normal Pi sessions, but have no chat-tool authority; root `/pi resume` says so and points to `@pi /new` for a new tool-enabled session. Disabling both `[chat_tools]` and `[outbound_files]` stops the broker, so an already-running extension fails closed with a broker-unavailable tool error. Disabling only one feature leaves the broker running for the other; a session without the disabled capability is denied at the broker (and needs `/new` after re-enabling to regain it). Re-enabling access requires an active binding and matching extension version.

## Configuration

See `[chat_tools]` in [`pi-chat.toml.example`](../pi-chat.toml.example). The daemon installs the embedded extension atomically at `extension_path` on startup and creates the broker socket at `socket_path`. Keep both paths stable while tool-enabled sessions exist: the gateway persists the extension path, and a warm Pi process has the socket path embedded in its loaded extension. Recreate/restart those sessions after changing either path. The configured gateway must be reachable at startup and advertise the `spawn_config` feature; otherwise enabling chat tools is a startup error.
