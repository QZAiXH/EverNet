import type { Account, BootstrapBridge, DeviceInfo, Diagnostics, RecoveryRevealTicket, Snapshot, VerificationState } from '@evernet/shared-ts'

// MyGo v0.11.1 injects window.mygo before the application script runs.
const runtime = (window as Window & { mygo?: { call<T>(method: string, ...args: unknown[]): Promise<T> } }).mygo

type Method = 'GetSnapshot' | 'Retry' | 'GetSanitizedDiagnostics' |
  'SetCustomHomeserver' | 'ClearCustomHomeserver' | 'ProbeHomeserverFor' |
  'SignInForHomeserver' | 'SignUpForHomeserver' | 'SignOut' |
  'RequestSelfVerification' | 'AcceptVerification' | 'StartSasVerification' | 'ConfirmSasVerification' |
  'MismatchSasVerification' | 'CancelVerification' | 'DismissFirstDeviceRecoveryPrompt' |
  'SetupRecoveryKey' | 'ResetRecoveryKey' | 'ClaimOneTimeRecoveryKey' | 'RecoverWithKey' |
  'ResetCryptoIdentity' | 'ListDevices' | 'DeleteDevice'

function call<T>(method: Method, ...args: string[]): Promise<T> {
  if (!runtime) return Promise.reject(new Error('桌面服务暂不可用'))
  return runtime.call<T>(`BootstrapBridge.${method}`, ...args)
}

export const desktopBridge: BootstrapBridge = {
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
}
