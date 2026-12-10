import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { clientVersion, connectionState, measuredLatency } from '@evernet/shared-ts'
import type { BootstrapBridge, Diagnostics, Preferences, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import { AuthScreen, SessionGate } from './auth'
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
  return account ? JSON.stringify([snapshot?.sessionGeneration, account.homeserverUrl, account.mxid, account.deviceId]) : ''
}

function useBootstrap(bridge: BootstrapBridge) {
  const [projection, setProjection] = useState<{ bridge: BootstrapBridge; snapshot: Snapshot | null }>()
  const sequence = useRef(0)
  const mutation = useRef(false)
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    let inFlight: number | undefined
    async function refresh() {
      if (mutation.current || inFlight === sequence.current) return
      const request = ++sequence.current
      inFlight = request
      const snapshot = await readSnapshot(bridge)
      if (inFlight === request) inFlight = undefined
      if (request === sequence.current) setProjection({ bridge, snapshot })
    }
    setBusy(false)
    void refresh()
    const timer = setInterval(() => void refresh(), 1000)
    return () => {
      clearInterval(timer)
      sequence.current++
      mutation.current = false
    }
  }, [bridge])

  const change = useCallback(async (operation: (publish: (snapshot: Snapshot | null) => void) => Promise<void>) => {
    if (mutation.current) throw new Error('请等待当前操作完成')
    const request = ++sequence.current
    mutation.current = true
    setBusy(true)
    try {
      await operation((snapshot) => {
        if (request === sequence.current) setProjection({ bridge, snapshot })
      })
    } finally {
      if (request === sequence.current) {
        mutation.current = false
        setBusy(false)
      }
    }
  }, [bridge])

  return { snapshot: projection?.bridge === bridge ? projection.snapshot : undefined, change, busy }
}

export function App({ bridge, data }: { bridge: BootstrapBridge; data?: WorkspaceData }) {
  const { snapshot, change, busy } = useBootstrap(bridge)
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

  const probeRegistration = useCallback(() => change(async (publish) => {
    try { publish(await bridge.probeHomeserver()) } catch { publish(await readSnapshot(bridge)) }
  }), [bridge, change])

  function retry() {
    if (busy) return
    void change(async (publish) => {
      try { publish(await bridge.retry()) } catch { publish(await readSnapshot(bridge)) }
    }).catch(() => {})
  }

  async function signOut() {
    await change(async (publish) => {
      await bridge.signOut()
      publish(null)
      publish(await readSnapshot(bridge))
    })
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
    authenticate={(mode, username, password, displayName, token) => change(async (publish) => {
      switch (mode) {
        case 'login': await bridge.signIn(username, password); break
        case 'open': await bridge.signUp(username, password, displayName); break
        case 'token': await bridge.signUpWithToken(username, password, displayName, token); break
      }
      publish(await readSnapshot(bridge))
    })} />

  const accountKey = sessionKey(snapshot)
  const security: SecurityActions = {
    bridge, busy,
    run: (operation) => change(async (publish) => {
      try { await operation() } finally { publish(await readSnapshot(bridge)) }
    }),
  }
  async function verifyKeySession() {
    let current = false
    await change(async (publish) => {
      const latest = await readSnapshot(bridge)
      publish(latest)
      current = sessionKey(latest) === accountKey && latest?.account?.verificationState === 'verified'
    })
    return current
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
