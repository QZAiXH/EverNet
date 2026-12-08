import type { Account, BootstrapBridge, Diagnostics, Snapshot } from '@evernet/shared-ts'

// MyGo v0.11.1 injects window.mygo before the application script runs.
const runtime = (window as Window & { mygo?: { call<T>(method: string, ...args: unknown[]): Promise<T> } }).mygo

type Method = 'GetSnapshot' | 'Retry' | 'GetSanitizedDiagnostics' | 'SignIn' | 'SignUp' | 'SignOut'

function call<T>(method: Method, ...args: string[]): Promise<T> {
  if (!runtime) return Promise.reject(new Error('桌面服务暂不可用'))
  return runtime.call<T>(`BootstrapBridge.${method}`, ...args)
}

export const desktopBridge: BootstrapBridge = {
  getSnapshot: () => call<Snapshot>('GetSnapshot'),
  retry: () => call<Snapshot>('Retry'),
  getSanitizedDiagnostics: () => call<Diagnostics>('GetSanitizedDiagnostics'),
  signIn: (username, password) => call<Account>('SignIn', username, password),
  signUp: (username, password, displayName) => call<Account>('SignUp', username, password, displayName),
  signOut: () => call<void>('SignOut'),
}
