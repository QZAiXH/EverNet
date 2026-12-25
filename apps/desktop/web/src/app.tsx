import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { clientVersion, connectionState, measuredLatency } from '@evernet/shared-ts'
import type { BootstrapBridge, Diagnostics, Preferences, S2Bridge, S3Bridge, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import { AuthScreen, SessionGate } from './auth'
import { isActiveVerification } from './device-verification'
import type { SecurityActions } from './device-verification'
import { applyTheme, preferenceKey, readTheme, systemTheme, themeKey } from './theme'
import { managedServer } from './recovery'
import { Lifecycle } from './lifecycle'
import { Workspace } from './workspace'

const defaults: Preferences = { theme: 'system', downloadNotifications: true }
const unavailable: Diagnostics = { checking: false, configuration: 'valid', localCore: 'error', service: 'unconfigured' }

function readPreferences(): Preferences {
  try {
    const saved = JSON.parse(localStorage.getItem(preferenceKey) ?? '{}') as Partial<Preferences>
    return {
      theme: readTheme(),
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
type SnapshotRequest = { lifetime: object | undefined; epoch: number; order: number }
type VerifiedSession = { key: string; id: number }
type SnapshotProjection = { bridge: BootstrapBridge; snapshot: Snapshot | null; verifiedSession?: VerifiedSession }

function useBootstrap(bridge: BootstrapBridge) {
  const [projection, setProjection] = useState<SnapshotProjection>()
  const current = useRef<typeof projection>(undefined)
  const lifetime = useRef<{ bridge: BootstrapBridge }>(undefined)
  const epoch = useRef(0)
  const readSequence = useRef(0)
  const verifiedSessionSequence = useRef(0)
  const applied = useRef<{ order: number; sessionRevision: number; hostSequence?: number }>({ order: 0, sessionRevision: 0 })
  const mutation = useRef<{ monitor?: SnapshotMonitor } | undefined>(undefined)
  const [busy, setBusy] = useState(false)

  const startRead = useCallback((): SnapshotRequest => ({
    lifetime: lifetime.current?.bridge === bridge ? lifetime.current : undefined,
    epoch: epoch.current, order: ++readSequence.current,
  }), [bridge])

  const publish = useCallback((snapshot: Snapshot | null, request: SnapshotRequest, polling: boolean) => {
    if (!request.lifetime || request.lifetime !== lifetime.current) return false
    const previous = applied.current
    const revision = snapshot?.sessionRevision ?? previous.sessionRevision
    const sequence = snapshot?.snapshotSequence
    const previousSequence = previous.hostSequence
    if (revision < previous.sessionRevision) return false
    const advancesSession = revision > previous.sessionRevision
    const hostOrdered = sequence !== undefined && previousSequence !== undefined
    if (request.epoch !== epoch.current &&
      (current.current?.snapshot === null || (!advancesSession && !hostOrdered))) return false
    if (!advancesSession) {
      const older = hostOrdered ? sequence <= previousSequence : request.order <= previous.order
      if (older) return false
    }
    applied.current = { order: Math.max(previous.order, request.order), sessionRevision: revision,
      hostSequence: sequence ?? previous.hostSequence }
    if (mutation.current?.monitor?.(snapshot, polling)) {
      mutation.current = undefined
      epoch.current++
      setBusy(false)
    }
    const key = snapshot?.account?.verificationState === 'verified' ? sessionKey(snapshot) : ''
    const previousSession = current.current?.verifiedSession
    const verifiedSession = key ? previousSession?.key === key ? previousSession : { key, id: ++verifiedSessionSequence.current } : undefined
    current.current = { bridge, snapshot, verifiedSession }
    setProjection(current.current)
    return true
  }, [bridge])

  const refresh = useCallback(async (polling: boolean) => {
    const request = startRead()
    const snapshot = await readSnapshot(bridge)
    return publish(snapshot, request, polling) ? snapshot : undefined
  }, [bridge, publish, startRead])

  useLayoutEffect(() => {
    let inFlight: number | undefined
    async function poll() {
      if ((mutation.current && !mutation.current.monitor) || inFlight === epoch.current) return
      const version = epoch.current
      inFlight = version
      await refresh(true)
      if (inFlight === version) inFlight = undefined
    }
    lifetime.current = { bridge }
    current.current = undefined
    applied.current = { order: 0, sessionRevision: 0 }
    setBusy(false)
    void poll()
    const timer = setInterval(() => void poll(), 1000)
    return () => {
      clearInterval(timer)
      lifetime.current = undefined
      epoch.current++
      mutation.current = undefined
    }
  }, [bridge, refresh])

  const change = useCallback(async (
    operation: (publish: (snapshot: Snapshot | null) => void, isCurrent: () => boolean) => Promise<void>,
    { watchedFlow, completesOnSessionChange = false, watchLogin = false }: {
      watchedFlow?: string; completesOnSessionChange?: boolean; watchLogin?: boolean
    } = {},
  ) => {
    if (mutation.current) throw new Error('请等待当前操作完成')
    epoch.current++
    const starting = current.current?.snapshot
    const accountKey = sessionKey(starting)
    const monitor: SnapshotMonitor | undefined = accountKey || watchLogin ? (next, polling) => {
      if (watchLogin && (next?.sessionRevision !== starting?.sessionRevision ||
        next?.sessionGeneration !== starting?.sessionGeneration || next?.homeserver.effectiveUrl !== starting?.homeserver.effectiveUrl)) return true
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
        publish(snapshot, startRead(), false)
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
  }, [publish, startRead])

  function isVerifiedSession(session: VerifiedSession | undefined) {
    return session !== undefined && lifetime.current?.bridge === bridge && current.current?.verifiedSession === session
  }

  function chatAvailable(online: boolean) {
    const latest = current.current?.snapshot
    if (!latest || latest.configuration !== 'valid' || latest.serverConfigInvalid || latest.helperUnreaped ||
      latest.localCore !== 'healthy') return false
    return connectionState(latest) === (online ? 'online' : 'offline')
  }

  async function verifySession(session: VerifiedSession | undefined) {
    if (!isVerifiedSession(session)) return false
    let observed = await refresh(true)
    if (observed === undefined && isVerifiedSession(session)) observed = await refresh(true)
    return observed !== undefined && isVerifiedSession(session)
  }

  const rendered = projection?.bridge === bridge ? projection : undefined
  return { snapshot: rendered?.snapshot, verifiedSession: rendered?.verifiedSession, change, refresh, verifySession, isVerifiedSession, chatAvailable, busy }
}

export function App({ bridge, data }: { bridge: BootstrapBridge | S2Bridge | S3Bridge; data?: WorkspaceData }) {
  const { snapshot, verifiedSession, change, refresh, verifySession, isVerifiedSession, chatAvailable, busy } = useBootstrap(bridge)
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

  const probeRegistration = useCallback((homeserver: string) => change(async (publish, isCurrent) => {
    try { publish(await bridge.probeHomeserver(homeserver)) } catch { if (isCurrent()) await refresh(false) }
  }), [bridge, change, refresh])

  function retry() {
    if (busy) return
    void change(async (_, isCurrent) => {
      try { await bridge.retry() } finally { if (isCurrent()) await refresh(false) }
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

  return <Lifecycle host={bridge.host} generation={snapshot?.sessionGeneration ?? 0} signOut={signOut}>
    {screen()}
  </Lifecycle>

  function screen() {
    if (snapshot === undefined || snapshot?.sessionState === 'restoring') {
      return <SessionGate switchTheme={switchTheme} />
    }
    if (!account) return <AuthScreen key={JSON.stringify([snapshot?.sessionRevision, snapshot?.sessionGeneration])}
      connection={connection} invalidConfig={invalidConfig} busy={busy}
      serverConfigInvalid={serverConfigInvalid} homeserver={snapshot?.homeserver}
      sessionReady={snapshot?.sessionState === 'ready'} retry={retry} switchTheme={switchTheme}
      probeRegistration={probeRegistration}
      resetPassword={(...args) => change(() => bridge.resetLoginPassword(...args), { watchLogin: true })}
      changeHomeserver={(url) => change(async (publish) => {
        publish(await (url ? bridge.setCustomHomeserver(url) : bridge.clearCustomHomeserver()))
      })}
      authenticate={(mode, username, password, displayName, token, homeserver) => change(async (_, isCurrent) => {
        try {
          switch (mode) {
            case 'login': await bridge.signIn(username, password, homeserver); break
            case 'open': await bridge.signUp(username, password, displayName, homeserver); break
            case 'token': await bridge.signUpWithToken(username, password, displayName, token, homeserver); break
          }
        } finally {
          if (isCurrent()) await refresh(false)
        }
      })} />

    const accountKey = sessionKey(snapshot)
    const security: SecurityActions = {
      canSignOutDevices: account.verificationState === 'verified' && managedServer(account.homeserverUrl, snapshot?.homeserver.defaultUrl),
      pendingSignOuts: snapshot?.pendingMatrixSignOuts ?? [],
      bridge, busy, pendingIdentityReset: Boolean(snapshot?.pendingIdentityResetReason), devicesRevision: snapshot?.devicesRevision,
      run: (operation, watchedFlow) => change(async (_, isCurrent) => {
        try { await operation() } finally { if (isCurrent()) await refresh(false) }
      }, { watchedFlow }),
    }
    if (account.verificationState !== 'verified') {
      return <SessionGate key={accountKey} account={account} security={security} flow={snapshot?.activeVerification}
        switchTheme={switchTheme} signOut={signOut} />
    }

    return <Workspace key={verifiedSession?.id} account={account} data={data} bridge={bridge} connection={connection} invalidConfig={invalidConfig}
      localCoreHealthy={readiness.localCore === 'healthy' && !readiness.helperUnreaped}
      s2Bridge={'getS2Registration' in bridge ? bridge : undefined}
      s3Bridge={'listRooms' in bridge ? bridge : undefined} sessionGeneration={snapshot?.sessionGeneration} chatAvailable={chatAvailable}
      serverConfigInvalid={serverConfigInvalid} clientVersion={clientVersion(readiness.clientVersion)}
      latencyMillis={measuredLatency(readiness.latencyMillis)} retry={retry} preferences={preferences}
      setPreferences={setPreferences} signOut={signOut} security={security} flow={snapshot?.activeVerification}
      verifyKeySession={() => verifySession(verifiedSession)} isVerifiedSession={() => isVerifiedSession(verifiedSession)} />
  }
}
