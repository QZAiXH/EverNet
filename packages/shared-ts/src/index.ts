import type { Reason } from '../../../protocol/gen/ts/evernet/v1/reason'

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

export interface BootstrapBridge {
  getSnapshot(): Promise<Snapshot>
  retry(): Promise<Snapshot>
  getSanitizedDiagnostics(): Promise<Diagnostics>
  setCustomHomeserver(url: string): Promise<Snapshot>
  clearCustomHomeserver(): Promise<Snapshot>
  probeHomeserver(homeserver: string): Promise<Snapshot>
  signIn(username: string, password: string, homeserver: string): Promise<Account>
  signUp(username: string, password: string, displayName: string, homeserver: string): Promise<Account>
  signUpWithToken(username: string, password: string, displayName: string, token: string, homeserver: string): Promise<Account>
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
  deleteDevice(deviceId: string, password: string): Promise<DeviceInfo[] | null>
}

export type S2Reason = `${Exclude<Reason, Reason.REASON_UNSPECIFIED | Reason.UNRECOGNIZED>}`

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

export interface S2Service {
  resourceRef: string
  name: string
  providerDeviceRef: string
  sources: S2Source[]
}

interface S2GrantIdentity {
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
  getS2Registration(): Promise<S2Result<S2Registration>>
  registerS2Device(): Promise<S2Result<S2Registration>>
  revokeS2Device(deviceId: DeviceInfo['deviceId']): Promise<S2Result<null>>
  listSpaces(): Promise<S2Result<S2Space[]>>
  createSpace(name: string): Promise<S2Result<S2Space>>
  createSpaceInvite(spaceId: string, options?: { maxUses?: number; ttlSeconds?: number }): Promise<S2Result<S2SpaceInvite>>
  joinSpace(code: string): Promise<S2Result<S2Space>>
  listServices(spaceId?: string): Promise<S2Result<S2Service[]>>
  publishService(input: { name: string; localTarget: string }): Promise<S2Result<S2Service>>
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
  allowGameConnections: boolean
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
