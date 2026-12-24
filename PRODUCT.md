# EverNet

## Users and Scenarios

EverNet is built for everyday users who want to chat with friends, share large files, and play LAN multiplayer together, as well as small teams that stay connected over long sessions. The desktop app adopts an **Operate** layout that shares the same compact structure for daytime collaboration and late-night gaming. Launching the app opens a dedicated sign-in screen; once signed in, chat stays primary while connectivity services, files, and members expand on demand.

## S0a Boundary

S0a delivers the desktop shell, controlled bootstrap probing, and an in-run local session. Sign-in and account-creation forms validate the flow, while real authentication, space creation/joining, message sync, connectivity, and file transfers connect in later stages. Entering the workspace for the first time presents genuine empty states for channels, direct messages, members, files, and transfers. Message input retains only the current window's draft.

The control plane defaults to `http://127.0.0.1:8080`. Maintainers can override it before startup via `EVERNET_CONTROL_PLANE_URL`, validated by the host through the core library. The app provides connection diagnostics and state-gated retries, while Settings focuses on appearance, account, and connectivity/transfer preferences.

The public HTTP protocol stays decoupled from the desktop frontend, and the Go host supervises managed Rust child processes. The WebView reads service readiness, copies redacted summaries, and manages local sessions through `BootstrapBridge`. Sign-in credentials are used only for form boundary checks, and account preferences never grant connectivity permissions.

## S1a Bootstrap Contract

The desktop client checks control-plane health via `/v1/health` and fetches public capabilities plus the default recommended Matrix Homeserver via `/v1/bootstrap`. When the default URL is missing or invalid and the core has no valid override, both sign-in and workspace display a service configuration error and pause sign-in/registration until recovery—without forcing users to type a Homeserver. When the local control-plane URL itself is invalid, the UI prompts users to contact the maintainer and hides Retry.

## S1c Desktop Account and Server Selection

Sign-in connects to the recommended Matrix server by default. Advanced Service Settings lets users save, probe, or clear a custom server address. Custom addresses are stored per local profile by the desktop host; clearing restores the recommended server. The host permits changing the server only after confirming sign-out from the current session. Registration renders open or token-gated signup based on live server probe results, allowing re-probes when closed or unknown. Sign-in and registration bind to the form's target server and require resubmission if the server changes.

Startup checks the local session first. The workspace unlocks only when the host explicitly reports the current device as `verified`; losing verification or ending the session returns to the corresponding gate while keeping themes and saved settings available. Passwords and registration tokens are scoped strictly to the immediate request and never appear in account snapshots or diagnostics.

A verified first device may enter the workspace immediately and decide when to set up a recovery key. Subsequent devices can verify via emoji/decimal comparison with another verified device or by entering the saved recovery key. Resetting encrypted identity requires confirming potential history loss and authenticating with the Matrix password. After verification, recovery, or reset finishes, the host confirms device status before opening the workspace.

Settings provides four sections: General, Account, Security & Devices, and Connectivity & Transfers. Security & Devices displays backup state and device verification status, refreshes the device list periodically while open, refreshes early on host device-change notifications, and supports creating or rotating recovery keys. Keys appear only in a one-time modal during the current session for manual copying. Signing out another device requires confirming the specific device and entering the Matrix password, then displays the host-returned device list. The current device signs out from the Account section.

## User Experience

Grounded in the approved v3.1 prototype and the "Alpine Trail Atlas" visual language. Full keyboard operation covers sign-in, conversation switching, drawers, and Settings. Connection status combines text with iconography, and confirming IME candidates preserves composer focus. Light/dark appearance follows the system by default and can be toggled from sign-in or Settings.

## S2 Spaces and Connectivity Services

After Matrix verification, a device completes connectivity enrollment inside the workspace. Space creators can generate join codes with fixed expiration and usage limits. Members enter a join code from the space rail to join a space, while individual connectivity services still require explicit request and approval.

The "Connectivity Services" drawer exposes local TCP services to a space or designated device. Providers approve access per device and shared source with a fixed expiration time. Approved visitors click "Connect Service" to obtain a local loopback address and use "Copy Address" for their game client. Revoking a device or grant terminates affected active connections; reconnecting inherits the original deadline.

The bottom-left connectivity status displays no-TUN connectivity state and the active relay address, supporting custom relay selection. On sign-out or loss of device verification, the host closes active connectivity entrypoints and reclaims managed child processes; after confirmed logout, the host attempts to unpublish the device's advertised services. Changing the Matrix master key freezes connectivity permissions until a server administrator verifies the account plus old and new fingerprints, after which the desktop client re-enrolls and submits fresh access requests.

## S3 Messaging and Spaces

S3 chat serves verified devices on a controlled Matrix server. Direct-message peers exchange contact cards over a trusted channel and mutually verify master public-key fingerprints. Messaging unlocks once the invitee actually joins and both verified devices confirm that specific invite; master-key rotation requires fresh mutual verification. Temporary groups are independent of spaces, while space owners can create server-verified linked groups. Every sender verifies current group members, distributing room keys strictly to trusted devices.

Space owners can create, revoke, or resend invites (defaulting to 1 use and 7-day validity, fixed at creation). Legacy S2 short codes, S3 invite links, and QR codes share one join entrypoint. Contact cards and invites can be pasted or imported locally from clear, upright PNG or SVG QR images. Joining a space still requires accepting group invites separately. Leaving a group voluntarily keeps space membership and connectivity grants intact. Leaving or being removed from a space revokes space grants first, pauses sending and key distribution in affected linked groups, and resumes only after per-room leave confirmation, member sync, and key rotation.

Both temporary and linked groups define readable history starting from the server-confirmed join event. Group invites omit history-sharing options. Messages sent before joining, while pending, or while absent remain unreadable; rejoining restores access only to messages the user was authorized to read and decrypt during prior join windows. Replies, edits, and redactions obey the original message's readability boundary. Once an invite expires, joining requires a new invite.

Chat supports text, replies, edits, and redactions, showing sending or unconfirmed states until server confirmation. Send operations bind to the user's original join record and can be retried in place only while in the same join and still authorized (verifying and rotating keys first if needed). After rejoining, invalidated operations show status only, allowing status checks and cancellation only once non-delivery is confirmed. Server-confirmed messages can be redacted on the timeline. Unread state syncs privately across the user's own devices; chat never exposes read receipts, typing indicators, or online presence.

"Clear Local History" hides cleared records on the current device so subsequent sync, pagination, or restarts never backfill them, while server and other-device history stays governed by normal permissions. Enabling a matching backup with a recovery key imports encrypted session keys in bulk; during active local-history recovery, missing keys can be fetched per encrypted session from backup. The UI reports key status and ciphertext status separately and recovers only messages that remain authorized and decryptable.

## S4 Encrypted Files

In direct chats, temporary groups, and linked space groups, verified devices authorized to send messages can send encrypted images, files, and voice notes. Local audio files are chosen via "Send File". "Voice" records from the microphone with cancel or early stop-and-send controls, auto-sending at the 60-second limit. Images and supported audio up to 30 MiB decrypted can be viewed or played in-app strictly in memory; saving plaintext locally requires "Save As".

Chat attachments may use temporary server-side ciphertext caching (default 10 MiB encrypted per item) so recipients can still fetch attachments while the sender is offline. If a short-lived permit expires mid-download, the client re-authorizes and resumes from the breakpoint. When an item exceeds the limit, expires, or is evicted, the client fetches from online seeding devices. Leaving a group prevents requesting attachment permits for old messages. Recalling an attachment stops retrieval through that message while other valid sources referencing the same content remain usable.

The "Files" drawer publishes private files to the active space or a single target device, fixing one version per publication. Visitors request access per source; publishers verify the requesting device's identity, approve devices individually, and set a non-extendable deadline (other devices on the same account require separate approval). Accessing devices verify the publisher's identity and version manifest before downloading, previewing, or saving under the grant. Expired grants allow re-requesting.

Publishers can revoke a single device's grant, revoke a source, or close an entire version. Leaving or being removed from a space revokes all file grants both issued and received in that space, leaving other spaces and directed shares unaffected. Receiving a revocation immediately halts affected transfers and previews and purges decryption keys for that source; restarts or refreshes keep the source unavailable, while previously saved user copies remain under user control.

The bottom-left "Transfer Tasks" popover centralizes progress and pause reasons, supporting pause, resume, retry, and confirmed cancel by task state. Interrupted downloads can resume within the original grant deadline, and completed downloads support integrity verification and "Save As".

Files sent or published locally seed by default. "Voluntary Seeding" is off by default; when enabled, the device distributes verified ciphertext chunks to peers holding valid permits without decrypting the file. Even after one source's access is revoked, eligible voluntary seeders may continue serving ciphertext for other valid sources.

Under Settings → Connectivity & Transfers, a single rate limit caps upload and download independently (blank means unlimited). The local encrypted cache quota defaults to 2 GiB, evicting least-recently-used eligible items when exceeded. "Pause contribution on battery" and "Pause contribution and background large downloads on metered networks" default to on, depending on OS state availability; users can also manually mark the current network as metered. Metered restrictions apply to background downloads exceeding 10 MiB encrypted.

"Clear Encrypted Cache" removes only idle locally downloaded ciphertext, preserving self-sent/published files, active transfers/previews/saves, resume state, keys, revocation records, and transfer preferences. Items with incomplete recovery, unknown ownership, or unconfirmed seeder unregistration are skipped. After clearing, the UI reports cleared and skipped counts, retaining both counts with a retry prompt on partial failure. Re-downloading remains possible whenever access and a valid source exist.
