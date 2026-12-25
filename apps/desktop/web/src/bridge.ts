import type { Account, DeviceInfo, Diagnostics, RecoveryRevealTicket, S3Bridge, S3SessionInput, S4Bridge, S4Result, Snapshot, VerificationState } from '@evernet/shared-ts'

// MyGo v0.11.1 injects window.mygo before the application script runs.
const runtime = (window as Window & { mygo?: { call<T>(method: string, ...args: unknown[]): Promise<T> } }).mygo

// These Go methods reject with plain errors. Keep the exact host fallbacks
// here so unrecognized failures never imply a confirmed outcome.
function hostMessage(error: unknown) {
  return error && typeof error === 'object' && 'message' in error ? error.message : error
}

export function loginRecoveryReason(error: unknown) {
  const reason = error && typeof error === 'object' && 'reason' in error ? error.reason : hostMessage(error)
  switch (reason) {
    case '登录恢复口令无效，请核对账号和口令或联系管理员重新获取':
    case 'REASON_LOGIN_RECOVERY_INVALID':
      return 'REASON_LOGIN_RECOVERY_INVALID'
    case 'REASON_INVALID_REQUEST':
    case 'REASON_RATE_LIMITED':
    case 'REASON_UNAVAILABLE':
      return reason
    default:
      return 'LOGIN_RESET_UNCONFIRMED'
  }
}

export function devicePasswordRequired(error: unknown) {
  return hostMessage(error) === '聊天服务器要求重新验证，请输入密码完成注销'
}

type PreviewRevocation = { session_generation: number; token: string; source_id: string }

export function onPreviewRevoked(listener: (event: PreviewRevocation) => void) {
  const host = window as Window & {
    mygo?: { on?(name: string, handler: typeof listener): () => void }
  }
  return host.mygo?.on?.('s4:preview-revoked', listener)
}

type CacheCounts = { cleared: number; skipped: number }

export interface DesktopCacheBridge {
  clearS4TransferCache?(input: S3SessionInput): Promise<S4Result<CacheCounts> & { value?: CacheCounts }>
}

type Method = 'GetHostState' | 'SetQuitOnClose' | 'SetCrashUpload' | 'ResolveQuit' | 'RetryUnlock' |
  'ExportDiagnosticBundle' | 'UploadDiagnosticBundle' | 'ClearS4TransferCache' | 'GetSnapshot' | 'Retry' | 'GetSanitizedDiagnostics' |
  'SetCustomHomeserver' | 'ClearCustomHomeserver' | 'ProbeHomeserverFor' |
  'SignInForHomeserver' | 'SignUpForHomeserver' | 'SignOut' |
  'RequestSelfVerification' | 'AcceptVerification' | 'StartSasVerification' | 'ConfirmSasVerification' |
  'MismatchSasVerification' | 'CancelVerification' | 'DismissFirstDeviceRecoveryPrompt' |
  'SetupRecoveryKey' | 'ResetRecoveryKey' | 'ClaimOneTimeRecoveryKey' | 'RecoverWithKey' |
  'ResetLoginPassword' | 'RetryDeviceSignOut' | 'ResetCryptoIdentity' | 'ListDevices' | 'DeleteDevice' |
  'GetS2Registration' | 'RegisterS2Device' | 'RevokeS2Device' |
  'ListSpaces' | 'CreateSpace' | 'CreateSpaceInvite' | 'JoinSpace' |
  'ListServices' | 'PublishService' | 'CloseService' | 'CreateSource' | 'RevokeSource' |
  'ListGrants' | 'RequestGrant' | 'ApproveGrant' | 'RevokeGrant' | 'ConnectService' | 'DisconnectService' |
  'GetNetworkStatus' | 'SetRelay' | 'GetSystemMesh' | 'SetSystemMesh'

const messagingMethods = [
  'listRooms', 'listRoomMembers', 'listTimeline', 'markReadPrivately',
  'getContactCard', 'inspectContactCard', 'verifyContact', 'startDirectChat',
  'createTemporaryRoom', 'createSpaceRoom', 'inviteToRoom', 'listRoomInvites',
  'acceptRoomInvite', 'declineRoomInvite', 'revokeRoomInvite', 'leaveRoom', 'removeRoomMember',
  'sendChatOperation', 'listChatOperations', 'retryChatOperation', 'cancelChatOperation',
  'clearRoomHistory', 'restoreRoomHistory', 'createS3SpaceInvite', 'listSpaceInvites', 'revokeSpaceInvite',
  'listSpaceMembers', 'listSpaceRooms', 'unbindSpaceRoom', 'leaveSpace', 'removeSpaceMember',
  'listSpaceDepartures', 'confirmSpaceDeparture',
  'beginAudioRecording', 'appendAudioRecordingChunk', 'finishAudioRecordingAndSend', 'cancelAudioRecording',
  'chooseS4File', 'sendChatAttachment', 'listAttachmentCards', 'saveS4File', 'revokeChatAttachment',
  'listSpaceFiles', 'listDirectFiles', 'listFileGrants', 'requestFileGrant', 'startFileDownload',
  'publishPrivateFile', 'closePrivateFile', 'createFileSource', 'revokeFileSource',
  'approveFileGrant', 'revokeFileGrant',
  'openFilePreview', 'closeFilePreview', 'getS4TransferSnapshot', 'setFileTaskAction', 'setS4TransferPolicy',
] as const satisfies readonly (keyof S4Bridge)[]

type MessagingMethod = typeof messagingMethods[number]

function call<T>(method: Method | Capitalize<MessagingMethod>, ...args: unknown[]): Promise<T> {
  if (!runtime) return Promise.reject(new Error('桌面服务暂不可用'))
  return runtime.call<T>(`BootstrapBridge.${method}`, ...args)
}

const messaging = Object.fromEntries(messagingMethods.map((name) => [
  name, (input: unknown) => call(`${name[0].toUpperCase()}${name.slice(1)}` as Capitalize<MessagingMethod>, input),
])) as Pick<S4Bridge, MessagingMethod>

export const desktopBridge: S3Bridge & typeof messaging & DesktopCacheBridge = {
  clearS4TransferCache: runtime && ((input) => call('ClearS4TransferCache', input)),
  ...messaging,
  host: {
    getHostState: () => call('GetHostState'),
    onHostState: (refresh) => {
      const native = window as Window & { mygo?: { on?(name: string, handler: () => void): () => void } }
      return native.mygo?.on?.('host:state', refresh)
    },
    setQuitOnClose: enabled => call('SetQuitOnClose', enabled),
    setCrashUpload: (input, enabled) => call('SetCrashUpload', input, enabled),
    resolveQuit: (confirmation, accept) => call('ResolveQuit', confirmation, accept),
    retryUnlock: () => call('RetryUnlock'),
    exportDiagnosticBundle: input => call('ExportDiagnosticBundle', input),
    uploadDiagnosticBundle: input => call('UploadDiagnosticBundle', input),
  },
  getSnapshot: () => call<Snapshot>('GetSnapshot'),
  retry: () => call<Snapshot>('Retry'),
  getSanitizedDiagnostics: () => call<Diagnostics>('GetSanitizedDiagnostics'),
  setCustomHomeserver: (url) => call<Snapshot>('SetCustomHomeserver', url),
  clearCustomHomeserver: () => call<Snapshot>('ClearCustomHomeserver'),
  probeHomeserver: (homeserver) => call<Snapshot>('ProbeHomeserverFor', homeserver),
  signIn: (username, password, homeserver) => call<Account>('SignInForHomeserver', homeserver, username, password),
  signUp: (username, password, displayName, homeserver) =>
    call<Account>('SignUpForHomeserver', homeserver, username, password, displayName, ''),
  signUpWithToken: (username, password, displayName, token, homeserver) =>
    call<Account>('SignUpForHomeserver', homeserver, username, password, displayName, token),
  signOut: () => call<void>('SignOut'),
  requestSelfVerification: () => call<VerificationState>('RequestSelfVerification'),
  acceptVerification: (flowId) => call<VerificationState>('AcceptVerification', flowId),
  startSasVerification: (flowId) => call<VerificationState>('StartSasVerification', flowId),
  confirmSasVerification: (flowId) => call<VerificationState>('ConfirmSasVerification', flowId),
  mismatchSasVerification: (flowId) => call<VerificationState>('MismatchSasVerification', flowId),
  cancelVerification: (flowId) => call<VerificationState>('CancelVerification', flowId),
  dismissFirstDeviceRecoveryPrompt: () => call<Snapshot>('DismissFirstDeviceRecoveryPrompt'),
  setupRecoveryKey: () => call<RecoveryRevealTicket>('SetupRecoveryKey'),
  resetRecoveryKey: () => call<RecoveryRevealTicket>('ResetRecoveryKey'),
  claimOneTimeRecoveryKey: (revealToken) => call<string>('ClaimOneTimeRecoveryKey', revealToken),
  recoverWithKey: (recoveryKey) => call<Account>('RecoverWithKey', recoveryKey),
  resetCryptoIdentity: (password) => call<Account>('ResetCryptoIdentity', password),
  listDevices: () => call<DeviceInfo[] | null>('ListDevices'),
  resetLoginPassword: (mxid, token, password, signOut) => call<void>('ResetLoginPassword', mxid, token, password, signOut),
  retryDeviceSignOut: (deviceId) => call<DeviceInfo[] | null>('RetryDeviceSignOut', deviceId),
  deleteDevice: (deviceId, password) => call<DeviceInfo[] | null>('DeleteDevice', deviceId, password),
  getS2Registration: () => call('GetS2Registration'),
  registerS2Device: () => call('RegisterS2Device'),
  revokeS2Device: (deviceId) => call('RevokeS2Device', deviceId),
  listSpaces: () => call('ListSpaces'),
  createSpace: (name) => call('CreateSpace', name),
  createSpaceInvite: (spaceId, options) => options ? call('CreateSpaceInvite', spaceId, options) : call('CreateSpaceInvite', spaceId),
  joinSpace: (code) => call('JoinSpace', code),
  listServices: (spaceId) => spaceId ? call('ListServices', spaceId) : call('ListServices'),
  publishService: (input) => call('PublishService', input),
  closeService: (resourceRef) => call('CloseService', resourceRef),
  createSource: (resourceRef, scope) => call('CreateSource', resourceRef, scope),
  revokeSource: (sourceId) => call('RevokeSource', sourceId),
  listGrants: (resourceRef) => resourceRef ? call('ListGrants', resourceRef) : call('ListGrants'),
  requestGrant: (sourceId) => call('RequestGrant', sourceId),
  approveGrant: (grantId, hardExp) => call('ApproveGrant', grantId, hardExp),
  revokeGrant: (grantId) => call('RevokeGrant', grantId),
  connectService: (grantId) => call('ConnectService', grantId),
  disconnectService: (grantId) => call('DisconnectService', grantId),
  getSystemMesh: (input) => call('GetSystemMesh', input),
  setSystemMesh: (input) => call('SetSystemMesh', input),
  getNetworkStatus: () => call('GetNetworkStatus'),
  setRelay: (relayUrl) => call('SetRelay', relayUrl),
}
