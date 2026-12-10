import type { Account, BootstrapBridge, Diagnostics, Snapshot } from '@evernet/shared-ts'

// MyGo v0.11.1 injects window.mygo before the application script runs.
const runtime = (window as Window & { mygo?: { call<T>(method: string, ...args: unknown[]): Promise<T> } }).mygo

type Method = 'GetSnapshot' | 'Retry' | 'GetSanitizedDiagnostics' |
  'SetCustomHomeserver' | 'ClearCustomHomeserver' | 'ProbeHomeserver' |
  'SignIn' | 'SignUp' | 'SignUpWithToken' | 'SignOut'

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
  probeHomeserver: () => call<Snapshot>('ProbeHomeserver'),
  signIn: (username, password) => call<Account>('SignIn', username, password),
  signUp: (username, password, displayName) => call<Account>('SignUp', username, password, displayName),
  signUpWithToken: (username, password, displayName, token) =>
    call<Account>('SignUpWithToken', username, password, displayName, token),
  signOut: () => call<void>('SignOut'),
}
