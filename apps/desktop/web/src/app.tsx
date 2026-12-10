import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { clientVersion, connectionState, measuredLatency } from '@evernet/shared-ts'
import type { BootstrapBridge, Diagnostics, Preferences, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import { AuthScreen, SessionGate } from './auth'
import { isActiveVerification } from './device-verification'
import type { SecurityActions } from './device-verification'
import { applyTheme, preferenceKey, readTheme, systemTheme, themeKey } from './theme'
import { Workspace } from './workspace'

const defaults: Preferences = { theme: 'system', allowGameConnections: false, downloadNotifications: true }
const unavailable: Diagnostics = { checking: false, configuration: 'valid', localCore: 'error', service: 'unconfigured' }

function readPreferences(): Preferences {
  try {
    const saved = JSON.parse(localStorage.getItem(preferenceKey) ?? '{}') as Partial<Preferences>
    return {
      theme: readTheme(),
      allowGameConnections: saved.allowGameConnections === true,
      downloadNotifications: saved.downloadNotifications !== false,
    }
  } catch { return { ...defaults, theme: readTheme() } }
}

async function readSnapshot(bridge: BootstrapBridge): Promise<Snapshot | null> {
  try { return await bridge.getSnapshot() } catch { return null }
}

function sessionKey(snapshot: Snapshot | null | undefined) {
  const account = snapshot?.sessionState === 'ready' ? snapshot.account : null
  return account ? JSON.stringify([snapshot?.sessionRevision, snapshot?.sessionGeneration, account.homeserverUrl, account.mxid, account.deviceId]) : ''
}

type SnapshotMonitor = (next: Snapshot | null, polling: boolean) => boolean

function useBootstrap(bridge: BootstrapBridge) {
  const [projection, setProjection] = useState<{ bridge: BootstrapBridge; snapshot: Snapshot | null }>()
  const current = useRef<typeof projection>(undefined)
  const epoch = useRef(0)
  const readSequence = useRef(0)
  const appliedRead = useRef(0)
  const sessionRevision = useRef(0)
  const mutation = useRef<{ monitor?: SnapshotMonitor } | undefined>(undefined)
  const [busy, setBusy] = useState(false)

  const publish = useCallback((snapshot: Snapshot | null, polling: boolean) => {
    if (snapshot?.sessionRevision !== undefined) {
      if (snapshot.sessionRevision < sessionRevision.current) return
      sessionRevision.current = snapshot.sessionRevision
    }
    if (mutation.current?.monitor?.(snapshot, polling)) {
      mutation.current = undefined
      epoch.current++
      setBusy(false)
    }
    current.current = { bridge, snapshot }
    setProjection(current.current)
  }, [bridge])

  const refresh = useCallback(async (polling: boolean) => {
    const version = epoch.current
    const request = ++readSequence.current
    const snapshot = await readSnapshot(bridge)
    if (version === epoch.current && request > appliedRead.current) {
      appliedRead.current = request
      publish(snapshot, polling)
    }
    return current.current?.snapshot
  }, [bridge, publish])

  useEffect(() => {
    let inFlight: number | undefined
    async function poll() {
      if ((mutation.current && !mutation.current.monitor) || inFlight === epoch.current) return
      const version = epoch.current
      inFlight = version
      await refresh(true)
      if (inFlight === version) inFlight = undefined
    }
    current.current = undefined
    sessionRevision.current = 0
    setBusy(false)
    void poll()
    const timer = setInterval(() => void poll(), 1000)
    return () => {
      clearInterval(timer)
      epoch.current++
      mutation.current = undefined
    }
  }, [refresh])

  const change = useCallback(async (
    operation: (publish: (snapshot: Snapshot | null) => void, isCurrent: () => boolean) => Promise<void>,
    { watchedFlow, completesOnSessionChange = false }: { watchedFlow?: string; completesOnSessionChange?: boolean } = {},
  ) => {
    if (mutation.current) throw new Error('请等待当前操作完成')
    epoch.current++
    const starting = current.current?.snapshot
    const accountKey = sessionKey(starting)
    const monitor: SnapshotMonitor | undefined = accountKey ? (next, polling) => {
      if (sessionKey(next) !== accountKey || next?.account?.verificationState !== starting?.account?.verificationState) return true
      const flow = next?.activeVerification
      return polling && watchedFlow !== undefined && (flow?.flowId !== watchedFlow || !isActiveVerification(flow))
    } : undefined
    const request = { monitor }
    mutation.current = request
    const isCurrent = () => mutation.current === request
    setBusy(true)
    try {
      await operation((snapshot) => {
        if (!isCurrent()) return
        epoch.current++
        publish(snapshot, false)
      }, isCurrent)
      if (!isCurrent()) throw new Error('当前设备或验证状态已变更')
    } catch (error) {
      if (isCurrent() || !completesOnSessionChange) throw error
    } finally {
      if (isCurrent()) {
        mutation.current = undefined
        setBusy(false)
      }
    }
  }, [publish])

  return { snapshot: projection?.bridge === bridge ? projection.snapshot : undefined, change, refresh, busy }
}

export function App({ bridge, data }: { bridge: BootstrapBridge; data?: WorkspaceData }) {
  const { snapshot, change, refresh, busy } = useBootstrap(bridge)
  const [preferences, setPreferences] = useState(readPreferences)
  const readiness = snapshot ?? unavailable
  const account = snapshot?.sessionState === 'ready' ? snapshot.account : null
  const connection = connectionState(readiness)
  const invalidConfig = readiness.configuration === 'invalid'
  const serverConfigInvalid = readiness.configuration === 'valid' && readiness.serverConfigInvalid === true

  useLayoutEffect(() => {
    const media = window.matchMedia('(prefers-color-scheme: dark)')
    const update = () => applyTheme(preferences.theme, media.matches)
    update()
    if (preferences.theme === 'system') {
      media.addEventListener('change', update)
      return () => media.removeEventListener('change', update)
    }
  }, [preferences.theme])

  useEffect(() => {
    try {
      localStorage.setItem(themeKey, preferences.theme)
      localStorage.setItem(preferenceKey, JSON.stringify(preferences))
    } catch { /* Window preferences still apply. */ }
  }, [preferences])

  const probeRegistration = useCallback((homeserver: string) => change(async (publish) => {
    try { publish(await bridge.probeHomeserver(homeserver)) } catch { publish(await readSnapshot(bridge)) }
  }), [bridge, change])

  function retry() {
    if (busy) return
    void change(async (publish) => {
      try { publish(await bridge.retry()) } catch { publish(await readSnapshot(bridge)) }
    }).catch(() => {})
  }

  async function signOut() {
    await change(async (publish, isCurrent) => {
      try { await bridge.signOut() } catch (error) {
        if (isCurrent()) await refresh(true)
        throw error
      }
      if (!isCurrent()) return
      publish(null)
      await refresh(false)
    }, { completesOnSessionChange: true })
  }

  function switchTheme() {
    setPreferences((current) => ({
      ...current, theme: (current.theme === 'system' ? systemTheme() : current.theme) === 'dark' ? 'light' : 'dark',
    }))
  }

  if (snapshot === undefined || snapshot?.sessionState === 'restoring') {
    return <SessionGate switchTheme={switchTheme} />
  }
  if (!account) return <AuthScreen connection={connection} invalidConfig={invalidConfig} busy={busy}
    serverConfigInvalid={serverConfigInvalid} homeserver={snapshot?.homeserver}
    sessionReady={snapshot?.sessionState === 'ready'} retry={retry} switchTheme={switchTheme}
    probeRegistration={probeRegistration}
    changeHomeserver={(url) => change(async (publish) => {
      publish(await (url ? bridge.setCustomHomeserver(url) : bridge.clearCustomHomeserver()))
    })}
    authenticate={(mode, username, password, displayName, token, homeserver) => change(async (publish) => {
      try {
        switch (mode) {
          case 'login': await bridge.signIn(username, password, homeserver); break
          case 'open': await bridge.signUp(username, password, displayName, homeserver); break
          case 'token': await bridge.signUpWithToken(username, password, displayName, token, homeserver); break
        }
      } finally {
        publish(await readSnapshot(bridge))
      }
    })} />

  const accountKey = sessionKey(snapshot)
  const security: SecurityActions = {
    bridge, busy, devicesRevision: snapshot?.devicesRevision,
    run: (operation, watchedFlow) => change(async (_, isCurrent) => {
      try { await operation() } finally { if (isCurrent()) await refresh(false) }
    }, { watchedFlow }),
  }
  async function verifyKeySession() {
    const latest = await refresh(true)
    return sessionKey(latest) === accountKey && latest?.account?.verificationState === 'verified'
  }
  if (account.verificationState !== 'verified') {
    return <SessionGate key={accountKey} account={account} security={security} flow={snapshot?.activeVerification}
      switchTheme={switchTheme} signOut={signOut} />
  }

  return <Workspace key={accountKey} account={account} data={data} bridge={bridge} connection={connection} invalidConfig={invalidConfig}
    serverConfigInvalid={serverConfigInvalid} clientVersion={clientVersion(readiness.clientVersion)}
    latencyMillis={measuredLatency(readiness.latencyMillis)} retry={retry} preferences={preferences}
    setPreferences={setPreferences} signOut={signOut} security={security} flow={snapshot?.activeVerification}
    verifyKeySession={verifyKeySession} />
}
