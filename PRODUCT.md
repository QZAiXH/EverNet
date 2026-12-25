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

Startup checks the local session first. The workspace unlocks only when the host explicitly reports the current device as `verified`. Losing verification or ending the session returns to the corresponding gate while keeping themes and saved settings available. Passwords, one-time login recovery codes, and registration tokens are scoped strictly to the immediate request and never appear in account snapshots or diagnostics.

A verified first device may enter the workspace immediately and decide when to set up a recovery key. Subsequent devices can verify via emoji/decimal comparison with another verified device or by entering the saved recovery key. The verification gate offers identity reset as a last resort. Users must confirm the loss of access to old messages and enter their login password. After verification, recovery, or reset finishes, the host confirms device status before opening the workspace.

Settings groups preferences under General, Account, Security & Devices, and Connectivity & Transfers. Security & Devices displays backup state and device verification status, refreshes the device list periodically while open, refreshes early on host device-change notifications, and supports creating or rotating recovery keys. Keys appear only in a one-time modal during the current session for manual copying. To sign out a lost device, users confirm its name and ID and enter their login password. The device list shows any chat session that still needs attention. The current device signs out from the Account section.

## User Experience

Grounded in the approved v3.1 prototype and the "Alpine Trail Atlas" visual language. Full keyboard operation covers sign-in, conversation switching, drawers, and Settings. Connection status combines text with iconography, and confirming IME candidates preserves composer focus. Light/dark appearance follows the system by default and can be toggled from sign-in or Settings.

## S2 Spaces and Connectivity Services

After Matrix verification, a device completes connectivity enrollment inside the workspace. Space creators can generate join codes with fixed expiration and usage limits. Members enter a join code from the space rail to join a space, while individual connectivity services still require explicit request and approval.

The "Connectivity Services" drawer publishes local TCP, UDP, or TCP+UDP services to a space or designated device. Providers approve access per device and shared source with a fixed expiration time. For services that support TCP, approved visitors click "Connect Service" to obtain a local loopback address and use "Copy Address" for their game client. Revoking a device or grant closes affected connections. Reconnecting under a valid grant preserves its original deadline.

The bottom-left connectivity popover shows connection status and the active relay address. Users can select a custom relay and switch System Mesh on or off independently. On sign-out or loss of device verification, the host closes active connectivity entrypoints and reclaims managed child processes. After confirmed logout, the host attempts to unpublish the device's advertised services. Changing the Matrix master key freezes connectivity and private file access until a server administrator verifies the account plus old and new fingerprints, after which the desktop client re-enrolls and submits fresh access requests.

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

Under Settings → Connectivity & Transfers, a single rate limit caps upload and download independently (blank means unlimited). The local encrypted cache quota defaults to 2 GiB, evicting least-recently-used eligible items when exceeded. "Pause contribution on battery" and "Pause contribution and background large downloads on metered networks" default to on and follow the battery and network states reported by the operating system. Users can also mark the current network as metered manually. Metered restrictions apply to background downloads exceeding 10 MiB encrypted.

"Clear Encrypted Cache" removes only idle locally downloaded ciphertext, preserving self-sent/published files, active transfers/previews/saves, resume state, keys, revocation records, and transfer preferences. Items with incomplete recovery, unknown ownership, or unconfirmed seeder unregistration are skipped. After clearing, the UI reports cleared and skipped counts, retaining both counts with a retry prompt on partial failure. Re-downloading remains possible whenever access and a valid source exist.

## S5 Access, Recovery, and Desktop Lifecycle

### S5a Revocation by Source

Chat attachments, private files, local service connections, and System Mesh share one revocation feed. EverNet applies each revocation to the affected source, device, or grant. It immediately closes matching connections, stops transfers and previews, and clears the corresponding decryption keys. Other valid sources for the same content or service remain available.

If the client cannot catch up with revocations within 30 seconds, it pauses protected access. Once the feed catches up, the client checks each grant and its original deadline before restoring access.

### S5b System Mesh

The bottom-left Connectivity Status popover and Settings → Connectivity & Transfers share one "System Mesh" switch. System Mesh is off at every cold start. EverNet requests system permission only when the user turns it on. If the user cancels or setup fails, chat, files, and existing local connections continue working.

"Share Local Service" defaults to TCP and also supports UDP and TCP+UDP. A blank port list exposes only the local target port. An explicit list must contain 1–16 distinct ports, including the target port.

With System Mesh on, visitors can copy an approved service's virtual IP or local `.evernet.internal` hostname and connect from an external app on the original port. The virtual IP remains available if local names are unavailable. TCP and TCP+UDP services also offer a local loopback connection. UDP-only services require System Mesh.

Each device can reach only the approved services and ports until the original grant deadline. Turning off System Mesh removes its mappings. Revocation, sign-out, or loss of verification closes the affected access paths.

### S5c Account and Device Security

- **Recover a login password.** "Forgot Login Password" takes the full account ID, a one-time login recovery code from an administrator, and a new password. Other verified devices stay signed in by default. Selecting "Sign Out Other Devices" revokes their service and file access before ending their chat sessions. Users on a custom server receive instructions to contact its administrator. A password reset alone cannot restore chat history or encrypted identity.
- **Recover encrypted identity.** On a new device, compare verification codes with another verified device or use the saved recovery key to recover chat history. Request private file and service access separately for the new device.
- **Replace a recovery key.** On a verified device, use Security & Devices to generate a replacement. The old key expires immediately and the new key appears once. Existing devices, service grants, and file access stay active.
- **Reset encrypted identity.** "Forget All Keys and Reset Identity" requires a second confirmation and the login password. Old messages become unreadable and EverNet freezes service and private file access. Copy both the old and new fingerprints for an administrator to verify. Once the administrator lifts the freeze, re-enroll the device and request fresh grants.
- **Sign out a lost device.** EverNet first revokes the device's service access, file access, and seeding permissions, then ends its chat session. If the second step fails, the revocations stand. Retry just the chat sign-out for that device and enter the password again if prompted.

### S5d Desktop Lifecycle and Diagnostics

Settings → General enables "Keep Running in the Background When Closing the Window" by default. Closing hides the window when a system tray is available and minimizes it otherwise. Launching EverNet again brings the existing window to the foreground.

When a transfer, shared service, or System Mesh is active, "Quit EverNet" asks users to confirm the impact. EverNet saves transfer checkpoints, closes connections, and stops child processes. Forced cleanup starts after 8 seconds, with a hard exit deadline of 9.7 seconds.

When the system keyring locks, EverNet keeps the session and waits for unlock. Recovery runs automatically on unlock and users can retry manually. After wake or a network change, EverNet catches up on revocations, resumes chat sync, rebuilds connectivity, and restores eligible connections within their original deadlines. After an unexpected exit, startup checks clear leftover resources and recover interrupted transfers for resumption.

"Diagnostics & Help" on the sign-in screen and in Settings → General exports a single redacted `.zip` that excludes chat content, filenames, passwords, and keys. Authenticated users can upload a bundle manually and copy the report ID for support. "Automatically Upload Redacted Diagnostics After a Crash" defaults to off. When enabled, EverNet sends the report at the next sign-in.
