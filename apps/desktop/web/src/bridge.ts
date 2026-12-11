import type { Account, DeviceInfo, Diagnostics, RecoveryRevealTicket, S2Bridge, Snapshot, VerificationState } from '@evernet/shared-ts'

// MyGo v0.11.1 injects window.mygo before the application script runs.
const runtime = (window as Window & { mygo?: { call<T>(method: string, ...args: unknown[]): Promise<T> } }).mygo

type Method = 'GetSnapshot' | 'Retry' | 'GetSanitizedDiagnostics' |
  'SetCustomHomeserver' | 'ClearCustomHomeserver' | 'ProbeHomeserverFor' |
  'SignInForHomeserver' | 'SignUpForHomeserver' | 'SignOut' |
  'RequestSelfVerification' | 'AcceptVerification' | 'StartSasVerification' | 'ConfirmSasVerification' |
  'MismatchSasVerification' | 'CancelVerification' | 'DismissFirstDeviceRecoveryPrompt' |
  'SetupRecoveryKey' | 'ResetRecoveryKey' | 'ClaimOneTimeRecoveryKey' | 'RecoverWithKey' |
  'ResetCryptoIdentity' | 'ListDevices' | 'DeleteDevice' |
  'GetS2Registration' | 'RegisterS2Device' | 'RevokeS2Device' |
  'ListSpaces' | 'CreateSpace' | 'CreateSpaceInvite' | 'JoinSpace' |
  'ListServices' | 'PublishService' | 'CloseService' | 'CreateSource' | 'RevokeSource' |
  'ListGrants' | 'RequestGrant' | 'ApproveGrant' | 'RevokeGrant' | 'ConnectService' | 'DisconnectService' |
  'GetNetworkStatus' | 'SetRelay'

function call<T>(method: Method, ...args: unknown[]): Promise<T> {
  if (!runtime) return Promise.reject(new Error('桌面服务暂不可用'))
  return runtime.call<T>(`BootstrapBridge.${method}`, ...args)
}

export const desktopBridge: S2Bridge = {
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
  getNetworkStatus: () => call('GetNetworkStatus'),
  setRelay: (relayUrl) => call('SetRelay', relayUrl),
}
