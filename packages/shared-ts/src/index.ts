import { Reason } from '../../../protocol/gen/ts/evernet/v1/reason'

import type { ServiceAccess } from './s5-contract'
export * from './s5-contract'

export type ConnectionState = 'online' | 'connecting' | 'offline' | 'core-error'
export type ProbeStatus = 'healthy' | 'degraded' | 'error' | 'unconfigured'

export interface Readiness {
  checking: boolean
  localCore: ProbeStatus
  service: ProbeStatus
  configuration: 'valid' | 'invalid'
  helperUnreaped?: boolean
  serverConfigInvalid?: boolean
}

export interface Snapshot extends Diagnostics {
  account: Account | null
  sessionState: 'restoring' | 'ready' | 'unavailable'
  sessionGeneration?: number
  sessionRevision?: number
  snapshotSequence?: number
  pendingMatrixSignOuts?: string[]
  pendingIdentityResetReason?: string
  devicesRevision?: number
  homeserver: Homeserver
  activeVerification: VerificationState | null
}

export type RegistrationMode = 'open' | 'token' | 'disabled' | 'unknown'

export interface Homeserver {
  effectiveUrl: string
  defaultUrl: string
  customUrl: string
  displayName: string
  accountRecoveryGuidance: string
  registrationMode: RegistrationMode
  uiaaStages?: string[][]
}

export interface Account {
  mxid: string
  deviceId: string
  displayName: string
  verificationState: 'verified' | 'unverified'
  isFirstDevice: boolean
  crossSigningReady: boolean
  recoveryState: 'enabled' | 'incomplete' | 'disabled' | 'unknown'
  backupState: 'disabled' | 'enabling' | 'enabled' | 'incomplete' | 'error'
  needsRecoveryPrompt: boolean
  homeserverUrl?: string
}

export interface VerificationState {
  flowId: string
  stage: string
  initiatedHere?: boolean
  emojis?: { symbol: string; description: string }[]
  decimals?: number[]
}

export interface DeviceInfo {
  deviceId: string
  displayName: string
  isCurrent: boolean
  verified: boolean
  lastSeenTs: number | null
}

export interface RecoveryRevealTicket {
  revealToken: string
}

export const defaultClientVersion = '0.1.0-s0a'

export interface Diagnostics extends Readiness {
  appVersion?: string
  clientVersion?: string
  connectionState?: ConnectionState
  componentVersions?: Record<string, string>
  latencyMillis?: number
  diagnosticsText?: string
  rustVersion?: string
  protocolVersion?: string
}

export interface HostState {
  keyring: 'ready' | 'awaiting_unlock' | 'probing_keyring'
  trayUnavailable: boolean
  quitOnClose: boolean
  diagnosticGeneration: number
  autoUpload: boolean
  crashReport: string
  confirmation: string
  draining: boolean
  transfers: boolean
  services: boolean
  systemMesh: boolean
  reconnecting: boolean
}

export function diagnosticReason(reason: string, fallback: string) {
  if (reason === 'stale_session') return reason
  return typeof reason === 'string' && reason.startsWith('REASON_') && reason !== 'REASON_UNSPECIFIED'
    && Object.hasOwn(Reason, reason) ? reason : fallback
}

export type DiagnosticResult = { ok: true; value?: string } | { ok: false; reason: string }

export interface DesktopHost {
  getHostState(): Promise<HostState>
  onHostState(refresh: () => void): (() => void) | undefined
  setQuitOnClose(enabled: boolean): Promise<boolean>
  setCrashUpload(input: S3SessionInput, enabled: boolean): Promise<boolean>
  resolveQuit(confirmation: string, accept: boolean): Promise<boolean>
  retryUnlock(): Promise<HostState>
  exportDiagnosticBundle(input: S3SessionInput): Promise<DiagnosticResult>
  uploadDiagnosticBundle(input: S3SessionInput): Promise<DiagnosticResult>
}

export interface BootstrapBridge {
  host?: DesktopHost
  getSnapshot(): Promise<Snapshot>
  retry(): Promise<Snapshot>
  getSanitizedDiagnostics(): Promise<Diagnostics>
  setCustomHomeserver(url: string): Promise<Snapshot>
  clearCustomHomeserver(): Promise<Snapshot>
  probeHomeserver(homeserver: string): Promise<Snapshot>
  signIn(username: string, password: string, homeserver: string): Promise<Account>
  signUp(username: string, password: string, displayName: string, homeserver: string): Promise<Account>
  signUpWithToken(username: string, password: string, displayName: string, token: string, homeserver: string): Promise<Account>
  resetLoginPassword(mxid: string, token: string, newPassword: string, signOutOtherDevices: boolean): Promise<void>
  signOut(): Promise<void>
  requestSelfVerification(): Promise<VerificationState>
  acceptVerification(flowId: string): Promise<VerificationState>
  startSasVerification(flowId: string): Promise<VerificationState>
  confirmSasVerification(flowId: string): Promise<VerificationState>
  mismatchSasVerification(flowId: string): Promise<VerificationState>
  cancelVerification(flowId: string): Promise<VerificationState>
  dismissFirstDeviceRecoveryPrompt(): Promise<Snapshot>
  setupRecoveryKey(): Promise<RecoveryRevealTicket>
  resetRecoveryKey(): Promise<RecoveryRevealTicket>
  claimOneTimeRecoveryKey(revealToken: string): Promise<string>
  recoverWithKey(recoveryKey: string): Promise<Account>
  resetCryptoIdentity(password: string): Promise<Account>
  listDevices(): Promise<DeviceInfo[] | null>
  retryDeviceSignOut(deviceId: string): Promise<DeviceInfo[] | null>
  deleteDevice(deviceId: string, password: string): Promise<DeviceInfo[] | null>
}

export type S5Reason = Extract<`${Reason}`, 'REASON_LOGIN_RECOVERY_INVALID' | 'REASON_RATE_LIMITED' | 'REASON_DIAGNOSTIC_TOO_LARGE'>
export type S4Reason = Extract<`${Reason}`, `REASON_FILE_${string}`>
export type S2Reason = Exclude<`${Reason}`, 'REASON_UNSPECIFIED' | 'UNRECOGNIZED' | 'REASON_SPACE_MEMBERSHIP_REVOKED' | S4Reason | S5Reason>

export type S2Result<Value> =
  | { ok: true; value: Value }
  | { ok: false; reason: S2Reason }

export type S2Registration =
  | { state: 'unregistered' }
  | { state: 'registered'; deviceRef: string }
  | {
      state: 'frozen'
      reason: 'REASON_ACCOUNT_KEY_FROZEN'
      previousFingerprint: string
      currentFingerprint: string
    }

export interface S2Space {
  spaceId: string
  name: string
  matrixSpaceRef?: string
}

export interface S2SpaceInvite {
  code: string
  expiresAt: string
  maxUses: number
}

export type S2SourceScope =
  | { kind: 'space_service'; spaceId: string }
  | { kind: 'direct_share'; visitorDeviceRef: string }

export type S2Source = S2SourceScope & { sourceId: string; resourceRef: string }

export interface MeshAddress {
  sourceId: string
  ip: string
  hostname?: string
  access: ServiceAccess
  hardExp: string
}

export interface MeshStatus {
  state: 'off' | 'starting' | 'on' | 'paused' | 'failed'
  dns: boolean
  detail?: string
  addresses: Record<string, MeshAddress>
}

export type MeshResult = S2Result<MeshStatus> | { ok: false; reason: 'stale_session' }

export interface S2Service {
  access?: ServiceAccess
  resourceRef: string
  name: string
  providerDeviceRef: string
  sources: S2Source[]
}

interface S2GrantIdentity {
  access?: ServiceAccess
  grantId: string
  sourceId: string
  resourceRef: string
  visitorDeviceRef: string
}

export type S2Grant = S2GrantIdentity & (
  | { state: 'pending' }
  | { state: 'approved' | 'expired'; hardExp: string }
  | { state: 'revoked'; hardExp?: string }
)

export type S2ConnectionPath = 'direct' | 'relay'

export interface S2NetworkStatus {
  state: 'offline' | 'connecting' | 'online' | 'error'
  relayUrl: string | null
  reason?: S2Reason
}

export interface S2ServiceConnection {
  grantId: string
  resourceRef: string
  localAddress: string
  path: S2ConnectionPath
  hardExp: string
}

export interface S2Bridge extends BootstrapBridge {
  getSystemMesh(input: S3SessionInput): Promise<MeshResult>
  setSystemMesh(input: S3SessionInput<{ enabled: boolean }>): Promise<MeshResult>
  getS2Registration(): Promise<S2Result<S2Registration>>
  registerS2Device(): Promise<S2Result<S2Registration>>
  revokeS2Device(deviceId: DeviceInfo['deviceId']): Promise<S2Result<null>>
  listSpaces(): Promise<S2Result<S2Space[]>>
  createSpace(name: string): Promise<S2Result<S2Space>>
  createSpaceInvite(spaceId: string, options?: { maxUses?: number; ttlSeconds?: number }): Promise<S2Result<S2SpaceInvite>>
  joinSpace(code: string): Promise<S2Result<S2Space>>
  listServices(spaceId?: string): Promise<S2Result<S2Service[]>>
  publishService(input: { name: string; localTarget: string; access?: ServiceAccess }): Promise<S2Result<S2Service>>
  closeService(resourceRef: string): Promise<S2Result<null>>
  createSource(resourceRef: string, scope: S2SourceScope): Promise<S2Result<S2Source>>
  revokeSource(sourceId: string): Promise<S2Result<null>>
  listGrants(resourceRef?: string): Promise<S2Result<S2Grant[]>>
  requestGrant(sourceId: string): Promise<S2Result<S2Grant>>
  approveGrant(grantId: string, hardExp: string): Promise<S2Result<S2Grant>>
  revokeGrant(grantId: string): Promise<S2Result<null>>
  connectService(grantId: string): Promise<S2Result<S2ServiceConnection>>
  disconnectService(grantId: string): Promise<S2Result<null>>
  getNetworkStatus(): Promise<S2Result<S2NetworkStatus>>
  setRelay(relayUrl: string | null): Promise<S2Result<S2NetworkStatus>>
}

export type S3MatrixEventId = `$${string}`
export type S3Reason = S2Reason | 'REASON_SPACE_MEMBERSHIP_REVOKED'

export interface S3MessagingRevision {
  session_generation: number
  revision: number
}

export type S3Result<Value> = S3MessagingRevision & (
  | { ok: true; value: Value }
  | { ok: false; reason: S3Reason | 'stale_session' }
)

export type S3SessionInput<Input = object> = { session_generation: number } & Input

export interface S3PageRequest {
  cursor?: string
  limit?: number
  max_bytes?: number
}

export interface S3Page<Item> {
  items: readonly Item[]
  next_cursor: string | null
}

export interface S3ContactCard {
  mxid: string
  master_key_fingerprint: string
  homeserver?: string
}

export type S3DirectTrust =
  | { state: 'pending_verification'; local_verified: boolean; peer_confirmed: boolean; invite_event_id?: S3MatrixEventId }
  | { state: 'pending_join'; invite_event_id: S3MatrixEventId }
  | { state: 'pending_join_confirmation'; invite_event_id: S3MatrixEventId; join_event_id: S3MatrixEventId }
  | { state: 'verified'; invite_event_id: S3MatrixEventId; join_event_id: S3MatrixEventId }
  | { state: 'invalidated'; reason: 'key_changed' | 'untrusted_devices' | 'membership_changed' | 'invite_mismatch' }

export interface S3PendingMember {
  mxid: string
  reason: 'unverified' | 'key_changed' | 'no_trusted_device'
}

export type S3RoomSendState = { send_generation: string } & (
  | { state: 'ready' }
  | { state: 'syncing_members' | 'rotating_keys' }
  | { state: 'pending_verification'; pending_members: readonly [S3PendingMember, ...S3PendingMember[]] }
  | { state: 'frozen'; departure_ids: readonly string[] }
)

export interface S3PrivateUnread {
  unread_count: number
  last_read_event_id: S3MatrixEventId | null
}

export interface S3SpaceRoom {
  matrix_room_id: string
  name: string
  creator_mxid: string
  binding_id: string
  send_generation: string
  frozen: boolean
}

export interface S3RoomPermissions {
  can_invite: boolean
}

export type S3RoomMember =
  | { mxid: string; membership: 'joined'; join_event_id: S3MatrixEventId; can_remove: boolean }
  | { mxid: string; membership: 'invited'; invite_event_id: S3MatrixEventId; can_revoke_invite: boolean }

interface S3GroupRoom {
  send: S3RoomSendState
  permissions: S3RoomPermissions
}

export type S3RoomMembership =
  | { membership: 'invited'; invite_event_id: S3MatrixEventId }
  | { membership: 'joined'; join_event_id: S3MatrixEventId }
  | { membership: 'left' }

export type S3Room = {
  room_id: string
  name: string
  unread: S3PrivateUnread
} & S3RoomMembership & (
  | { kind: 'dm'; peer_mxid: string; trust: S3DirectTrust; space_id?: never; binding_id?: never }
  | (S3GroupRoom & (
      | { kind: 'temporary_group'; space_id?: never; binding_id?: never }
      | { kind: 'space_room'; space_id: string; binding_id: string }
    ))
)

export type S3ChatAction =
  | { kind: 'text'; text: string }
  | { kind: 'reply' | 'edit'; target_event_id: S3MatrixEventId; text: string }
  | { kind: 'redact'; target_event_id: S3MatrixEventId; text?: never }

export type S3Operation = {
  operation_id: string
  room_id: string
  action: S3ChatAction
} & (
  | { state: 'sending' | 'reconciling' | 'cancelled'; event_id?: never }
  | { state: 'failed'; reason: S3Reason; event_id?: never }
  | { state: 'sent'; event_id: S3MatrixEventId }
)

export type S3TimelineItem = {
  event_id: S3MatrixEventId
  sender_mxid: string
  timestamp_ms: number
  operation_id?: string
} & (
  | { kind: 'message'; text: string; reply_to_event_id?: S3MatrixEventId; edited: boolean }
  | { kind: 'redacted' | 'undecryptable'; text?: never }
)

export interface S3RoomInvite {
  room_id: string
  inviter_mxid: string
  invitee_mxid: string
  invite_event_id: S3MatrixEventId
}

export interface S3HistoryClearance {
  room_id: string
  boundary_event_id: S3MatrixEventId | null
}

export interface S3RecoveryResult {
  room_id: string
  key_recovery: 'local_present' | 'restored_from_backup' | 'missing_recovery_key' | 'backup_unavailable'
  ciphertext_status: 'present_decrypted' | 'present_undecryptable' | 'absent_or_redacted'
  next_cursor: string | null
}

export interface S3SpaceInvite {
  invite_id: string
  created_at: string | null
  expires_at: string
  max_uses: number
  used_count: number
  status: 'active' | 'expired' | 'exhausted' | 'revoked'
}

export interface S3CreatedSpaceInvite {
  invite_id: string
  code: string
  created_at: string
  expires_at: string
  max_uses: number
}

export interface S3SpaceMember {
  mxid: string
  membership_id: string
  role: 'owner' | 'member'
}

export interface S3DepartureRoom {
  matrix_room_id: string
  binding_id: string
  status: 'pending' | 'confirmed'
}

export interface S3SpaceDeparture {
  space_id: string
  departure_id: string
  mxid: string
  membership_id: string
  rooms: readonly S3DepartureRoom[]
}

export type S3DepartureResult =
  | { state: 'pending_commit'; space_id: string; membership_id: string }
  | { state: 'revoked'; departure: S3SpaceDeparture }

export interface S3Bridge extends S2Bridge {
  listRooms(input: S3SessionInput<S3PageRequest>): Promise<S3Result<S3Page<S3Room>>>
  listRoomMembers(input: S3SessionInput<S3PageRequest & { room_id: string }>): Promise<S3Result<S3Page<S3RoomMember>>>
  listTimeline(input: S3SessionInput<S3PageRequest & { room_id: string }>): Promise<S3Result<S3Page<S3TimelineItem>>>
  markReadPrivately(input: S3SessionInput<{ room_id: string; event_id: S3MatrixEventId }>): Promise<S3Result<S3PrivateUnread>>
  getContactCard(input: S3SessionInput): Promise<S3Result<string>>
  inspectContactCard(input: S3SessionInput<{ uri: string }>): Promise<S3Result<S3ContactCard>>
  verifyContact(input: S3SessionInput<{ contact: S3ContactCard }>): Promise<S3Result<null>>
  startDirectChat(input: S3SessionInput<{ mxid: string }>): Promise<S3Result<S3RoomInvite>>
  createTemporaryRoom(input: S3SessionInput<{ name: string }>): Promise<S3Result<S3Room>>
  createSpaceRoom(input: S3SessionInput<{ space_id: string; name: string }>): Promise<S3Result<S3Room>>
  inviteToRoom(input: S3SessionInput<{ room_id: string; mxid: string }>): Promise<S3Result<S3RoomInvite>>
  listRoomInvites(input: S3SessionInput<S3PageRequest>): Promise<S3Result<S3Page<S3RoomInvite>>>
  acceptRoomInvite(input: S3SessionInput<{ room_id: string; invite_event_id: S3MatrixEventId }>): Promise<S3Result<Extract<S3Room, { membership: 'joined' }>>>
  declineRoomInvite(input: S3SessionInput<{ room_id: string; invite_event_id: S3MatrixEventId }>): Promise<S3Result<null>>
  revokeRoomInvite(input: S3SessionInput<{ room_id: string; mxid: string; invite_event_id: S3MatrixEventId }>): Promise<S3Result<null>>
  leaveRoom(input: S3SessionInput<{ room_id: string; join_event_id: S3MatrixEventId }>): Promise<S3Result<null>>
  removeRoomMember(input: S3SessionInput<{ room_id: string; mxid: string; join_event_id: S3MatrixEventId }>): Promise<S3Result<null>>
  sendChatOperation(input: S3SessionInput<{ room_id: string; operation_id: string; action: S3ChatAction }>): Promise<S3Result<S3Operation>>
  listChatOperations(input: S3SessionInput<S3PageRequest & { room_id: string }>): Promise<S3Result<S3Page<S3Operation>>>
  retryChatOperation(input: S3SessionInput<{ operation_id: string }>): Promise<S3Result<S3Operation>>
  cancelChatOperation(input: S3SessionInput<{ operation_id: string }>): Promise<S3Result<S3Operation>>
  clearRoomHistory(input: S3SessionInput<{ room_id: string }>): Promise<S3Result<S3HistoryClearance>>
  restoreRoomHistory(input: S3SessionInput<S3PageRequest & { room_id: string }>): Promise<S3Result<S3RecoveryResult>>
  createS3SpaceInvite(input: S3SessionInput<{ space_id: string; options?: { max_uses?: number; ttl_seconds?: number } }>): Promise<S3Result<S3CreatedSpaceInvite>>
  listSpaceInvites(input: S3SessionInput<{ space_id: string }>): Promise<S3Result<readonly S3SpaceInvite[]>>
  revokeSpaceInvite(input: S3SessionInput<{ space_id: string; invite_id: string }>): Promise<S3Result<null>>
  listSpaceMembers(input: S3SessionInput<{ space_id: string }>): Promise<S3Result<readonly S3SpaceMember[]>>
  listSpaceRooms(input: S3SessionInput<{ space_id: string }>): Promise<S3Result<readonly S3SpaceRoom[]>>
  unbindSpaceRoom(input: S3SessionInput<{ space_id: string; matrix_room_id: string; binding_id: string }>): Promise<S3Result<null>>
  leaveSpace(input: S3SessionInput<{ space_id: string; membership_id: string }>): Promise<S3Result<S3DepartureResult>>
  removeSpaceMember(input: S3SessionInput<{ space_id: string; mxid: string; membership_id: string }>): Promise<S3Result<S3DepartureResult>>
  listSpaceDepartures(input: S3SessionInput): Promise<S3Result<readonly S3SpaceDeparture[]>>
  confirmSpaceDeparture(input: S3SessionInput<{
    space_id: string
    departure_id: string
    matrix_room_id: string
    membership_id: string
    binding_id: string
  }>): Promise<S3Result<S3SpaceDeparture>>
}

export const s4AudioChunkMaxBytes = 64 * 1024
export const s4PreviewBaseURL = 'mygo://localhost/__evernet_preview/'
export const s4DesktopCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' blob:; media-src 'self' blob:; base-uri 'none'; form-action 'none'"
export const s4DefaultCacheQuotaBytes = 2 * 1024 * 1024 * 1024

export type S4PrivateResourceRef = `priv:${string}`
export type S4ChatResourceRef = `chat:${string}`
export type S4MediaKind = 'image' | 'file' | 'audio'
export type S4SourceRef<Resource extends string = S4PrivateResourceRef | S4ChatResourceRef> = {
  resource_ref: Resource
  source_id: string
}

export type S4Result<Value> =
  | { ok: true; value: Value }
  | { ok: false; reason: S3Reason | S4Reason | 'stale_session' }

export type S4AttachmentCard = S4SourceRef<S4ChatResourceRef> & {
  event_id: S3MatrixEventId
  filename: string
  mime_type: string
  plaintext_size: number
  access: 'available' | 'revoked'
} & (
  | { media_kind: 'image'; thumbnail_base64?: string; duration_ms?: never }
  | { media_kind: 'audio'; duration_ms: number; thumbnail_base64?: never }
  | { media_kind: 'file'; duration_ms?: never; thumbnail_base64?: never }
)

export type S4PrivateFileTarget =
  | { kind: 'space_file'; space_id: string; visitor_device_ref?: never }
  | { kind: 'direct_file'; visitor_device_ref: string; space_id?: never }

export type S4PrivateFileCard = S4SourceRef<S4PrivateResourceRef> & {
  target: S4PrivateFileTarget
  filename: string
  mime_type: string
  plaintext_size: number
  origin_mxid: string
  published_at: number
}

export type S4FileGrant = S4SourceRef<S4PrivateResourceRef> & {
  grant_id: string
  visitor_device_ref: string
} & (
  | { status: 'pending'; hard_exp: null }
  | { status: 'approved' | 'expired'; hard_exp: number }
  | { status: 'revoked'; hard_exp: number | null }
)

export interface S4TransferPolicy {
  /** Defaults to false. The user's own published or sent files may still seed. */
  readonly contribute: boolean
  /** Null disables the user-configured bandwidth cap. */
  readonly rate_limit_bytes_per_second: number | null
  readonly cache_quota_bytes: number
  readonly allow_on_battery: boolean
  readonly allow_metered_network: boolean
}

export interface S4TransferTask {
  readonly task_id: string
  readonly source: Readonly<S4SourceRef>
  readonly filename: string
  readonly direction: 'download' | 'upload' | 'seed'
  readonly status: 'queued' | 'active' | 'paused' | 'completed' | 'failed' | 'revoked'
  readonly bytes_transferred: number
  readonly total_bytes: number
  readonly pause_reason?: 'user' | 'power' | 'metered_network' | 'cache_quota'
  readonly error?: { readonly stage: 'authorization' | 'transport' | 'verification' | 'save'; readonly reason: S3Reason | S4Reason }
}

export interface S4TransferSnapshot {
  readonly session_generation: number
  readonly revision: number
  readonly capsule: { readonly active: number; readonly paused: number; readonly failed: number }
  readonly tasks: readonly S4TransferTask[]
  readonly policy: S4TransferPolicy
}

export interface S4FileSelection {
  selection_token: string
  filename: string
  size: number
}

export interface S4PreviewSession {
  session_generation: number
  token: string
  url: `${typeof s4PreviewBaseURL}${string}`
  mime_type: string
  expires_at: number
}

export interface S4Bridge extends S3Bridge {
  /** Native dialog. A selection token is session-scoped; null means the user canceled. */
  chooseS4File(input: S3SessionInput<{ media_kind: S4MediaKind }>): Promise<S4Result<S4FileSelection | null>>
  /** Native save dialog. The host writes the verified plaintext to the chosen destination. */
  saveS4File(input: S3SessionInput<S4SourceRef>): Promise<S4Result<{ status: 'saved' | 'canceled' }>>
  sendChatAttachment(input: S3SessionInput<{ room_id: string; selection_token: string; media_kind: S4MediaKind; operation_id: string }>): Promise<S4Result<S3Operation>>
  listAttachmentCards(input: S3SessionInput<S3PageRequest & { room_id: string }>): Promise<S4Result<S3Page<S4AttachmentCard>>>
  /** Short-lived same-origin token, bound to source and session; supports multiple Range reads until revoked. */
  openFilePreview(input: S3SessionInput<S4SourceRef>): Promise<S4Result<S4PreviewSession>>
  closeFilePreview(input: S3SessionInput<{ token: string }>): Promise<S4Result<null>>
  beginAudioRecording(input: S3SessionInput<{ room_id: string; mime_type: string }>): Promise<S4Result<{ recording_id: string }>>
  /** Sequential frames, with at most 64 KiB per decoded frame. */
  appendAudioRecordingChunk(input: S3SessionInput<{ recording_id: string; sequence: number; chunk_base64: string }>): Promise<S4Result<null>>
  finishAudioRecordingAndSend(input: S3SessionInput<{ recording_id: string; operation_id: string; duration_ms: number }>): Promise<S4Result<S3Operation>>
  cancelAudioRecording(input: S3SessionInput<{ recording_id: string }>): Promise<S4Result<null>>
  publishPrivateFile(input: S3SessionInput<{ selection_token: string; resource_ref: S4PrivateResourceRef; target: S4PrivateFileTarget }>): Promise<S4Result<S4PrivateFileCard>>
  closePrivateFile(input: S3SessionInput<{ resource_ref: S4PrivateResourceRef }>): Promise<S4Result<null>>
  listSpaceFiles(input: S3SessionInput<S3PageRequest & { space_id: string }>): Promise<S4Result<S3Page<S4PrivateFileCard>>>
  listDirectFiles(input: S3SessionInput<S3PageRequest>): Promise<S4Result<S3Page<S4PrivateFileCard>>>
  createFileSource(input: S3SessionInput<{ resource_ref: S4PrivateResourceRef; target: S4PrivateFileTarget }>): Promise<S4Result<S4PrivateFileCard>>
  revokeFileSource(input: S3SessionInput<S4SourceRef<S4PrivateResourceRef>>): Promise<S4Result<null>>
  requestFileGrant(input: S3SessionInput<S4SourceRef<S4PrivateResourceRef>>): Promise<S4Result<S4FileGrant>>
  listFileGrants(input: S3SessionInput<S3PageRequest & { resource_ref: S4PrivateResourceRef }>): Promise<S4Result<S3Page<S4FileGrant>>>
  approveFileGrant(input: S3SessionInput<{ grant_id: string; visitor_device_ref: string; hard_exp: number }>): Promise<S4Result<S4FileGrant>>
  revokeFileGrant(input: S3SessionInput<{ grant_id: string }>): Promise<S4Result<null>>
  revokeChatAttachment(input: S3SessionInput<S4SourceRef<S4ChatResourceRef> & { room_id: string; event_id: S3MatrixEventId }>): Promise<S4Result<null>>
  startFileDownload(input: S3SessionInput<S4SourceRef>): Promise<S4Result<{ task_id: string }>>
  setFileTaskAction(input: S3SessionInput<{ task_id: string; action: 'pause' | 'resume' | 'retry' | 'cancel' }>): Promise<S4Result<null>>
  /** The host owns task state. Discard snapshots from an older generation or revision. */
  getS4TransferSnapshot(input: S3SessionInput): Promise<S4Result<S4TransferSnapshot>>
  setS4TransferPolicy(input: S3SessionInput<{ policy: S4TransferPolicy }>): Promise<S4Result<null>>
}

export type Theme = 'system' | 'dark' | 'light'
export type DrawerTab = 'services' | 'files' | 'members'
export type ConversationMode = 'space' | 'dm'

export interface ChatMessage {
  id: string
  author: string
  text: string
  time?: string
}

export interface SharedFile {
  id: string
  name: string
  size: string
}

export interface Conversation {
  id: string
  name: string
  unread?: boolean
  messages?: ChatMessage[]
  files?: SharedFile[]
}

export interface Member {
  id: string
  name: string
  online: boolean
}

export interface Space {
  id: string
  name: string
  channels: Conversation[]
  members: Member[]
  files?: SharedFile[]
}

export interface TransferTask {
  id: string
  name: string
  progress: number
  status: 'active' | 'paused' | 'completed'
}

export interface WorkspaceData {
  spaces: Space[]
  directMessages: Conversation[]
  transfers?: TransferTask[]
}

export interface Preferences {
  theme: Theme
  downloadNotifications: boolean
}

export function connectionState(readiness: Readiness): ConnectionState {
  if (readiness.configuration !== 'valid' || readiness.serverConfigInvalid === true) return 'offline'
  if (readiness.helperUnreaped === true) return 'core-error'
  if (readiness.checking) return 'connecting'
  if (readiness.localCore === 'error' || readiness.localCore === 'degraded') return 'core-error'
  if (readiness.service === 'error' || readiness.service === 'degraded') return 'offline'
  return readiness.localCore === 'healthy' && readiness.service === 'healthy' ? 'online' : 'connecting'
}

export const connectionCopy = {
  online: { label: '服务已就绪', description: '', loginError: '' },
  connecting: { label: '正在检查服务', description: '正在连接 EverNet 服务。', loginError: '' },
  offline: {
    label: '连接已断开',
    description: '暂时无法连接服务，请检查网络后重试。',
    loginError: '暂时无法连接服务，请重试后再登录。',
  },
  'core-error': {
    label: '本地组件异常',
    description: '本地安全组件暂不可用，请重试。',
    loginError: '本地安全组件暂不可用，请重试后再登录。',
  },
} satisfies Record<ConnectionState, { label: string; description: string; loginError: string }>

function safeStatus(value: unknown): ProbeStatus {
  switch (value) {
    case 'healthy': case 'degraded': case 'error': case 'unconfigured': return value
    default: return 'unconfigured'
  }
}

function safeVersion(value: unknown): string | undefined {
  if (typeof value === 'string' && /^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$/.test(value) && value === value.trim()) {
    return value
  }
}

export function clientVersion(value: unknown): string {
  return safeVersion(value) ?? defaultClientVersion
}

export function measuredLatency(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : undefined
}

// Keep the keys aligned with core/go/diagnostics.go.
const componentKeys = ['control-plane', 'controlPlane', 'evernetHelper', 'gateway', 'matrixCore', 'protocol'] as const

export function formatDiagnostics(diagnostics: Diagnostics): string {
  const summary: Readiness = {
    checking: diagnostics.checking === true,
    localCore: safeStatus(diagnostics.localCore),
    service: safeStatus(diagnostics.service),
    configuration: diagnostics.configuration === 'valid' ? 'valid' : 'invalid',
    helperUnreaped: diagnostics.helperUnreaped === true ? true : undefined,
    serverConfigInvalid: diagnostics.serverConfigInvalid === true ? true : undefined,
  }
  const state = connectionState(summary)
  const componentVersions: Record<string, string> = {}
  for (const key of componentKeys) {
    const version = safeVersion(diagnostics.componentVersions?.[key])
    if (version) componentVersions[key] = version
  }
  const text = JSON.stringify({
    ...summary,
    appVersion: clientVersion(diagnostics.appVersion),
    clientVersion: clientVersion(diagnostics.clientVersion),
    connectionState: state,
    rustVersion: safeVersion(diagnostics.rustVersion),
    protocolVersion: safeVersion(diagnostics.protocolVersion),
    componentVersions: Object.keys(componentVersions).length ? componentVersions : undefined,
    latencyMillis: state === 'online' ? measuredLatency(diagnostics.latencyMillis) : undefined,
  }, null, 2)
  return diagnostics.diagnosticsText === text ? diagnostics.diagnosticsText : text
}
