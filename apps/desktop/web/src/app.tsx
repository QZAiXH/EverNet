import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { clientVersion, connectionState, measuredLatency } from '@evernet/shared-ts'
import type { Account, BootstrapBridge, Diagnostics, Preferences, WorkspaceData } from '@evernet/shared-ts'
import { AuthScreen } from './auth'
import { applyTheme, preferenceKey, readTheme, systemTheme, themeKey } from './theme'
import { Workspace } from './workspace'

const defaults: Preferences = { theme: 'system', allowGameConnections: false, downloadNotifications: true }
const initialReadiness: Diagnostics = { checking: true, configuration: 'valid', localCore: 'unconfigured', service: 'unconfigured' }
const unavailable: Diagnostics = { ...initialReadiness, checking: false, localCore: 'error' }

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

function updateReadiness(previous: Diagnostics, next: Diagnostics): Diagnostics {
  const { checking, localCore, service, configuration, helperUnreaped } = next
  const serverConfigInvalid = next.serverConfigInvalid === true ? true : undefined
  const version = clientVersion(next.clientVersion)
  const latencyMillis = measuredLatency(next.latencyMillis)
  if (previous.checking === checking && previous.localCore === localCore && previous.service === service &&
      previous.configuration === configuration && previous.helperUnreaped === helperUnreaped &&
      previous.serverConfigInvalid === serverConfigInvalid &&
      previous.clientVersion === version && previous.latencyMillis === latencyMillis) return previous
  return { checking, localCore, service, configuration, helperUnreaped, serverConfigInvalid, clientVersion: version, latencyMillis }
}

function unavailableReadiness(previous: Diagnostics): Diagnostics {
  return previous.configuration === 'invalid' || previous.serverConfigInvalid === true ? previous : unavailable
}

export function App({ bridge, data }: { bridge: BootstrapBridge; data?: WorkspaceData }) {
  const [account, setAccount] = useState<Account | null>(null)
  const [preferences, setPreferences] = useState(readPreferences)
  const [readiness, setReadiness] = useState(initialReadiness)
  const initialized = useRef(false)
  const requests = useRef(0)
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

  useEffect(() => {
    let active = true
    let timer: ReturnType<typeof setTimeout>
    async function refresh() {
      const id = ++requests.current
      try {
        const snapshot = await bridge.getSnapshot()
        if (active && id === requests.current) {
          setReadiness((previous) => updateReadiness(previous, snapshot))
          if (!initialized.current) {
            setAccount(snapshot.account)
            initialized.current = true
          }
        }
      } catch {
        if (active && id === requests.current) setReadiness(unavailableReadiness)
      } finally {
        if (active) timer = setTimeout(() => void refresh(), 1000)
      }
    }
    void refresh()
    return () => { active = false; clearTimeout(timer) }
  }, [bridge])

  async function retry() {
    const id = ++requests.current
    try {
      const snapshot = await bridge.retry()
      if (id === requests.current) setReadiness((previous) => updateReadiness(previous, snapshot))
    } catch {
      if (id === requests.current) setReadiness(unavailableReadiness)
    }
  }

  function switchTheme() {
    setPreferences((current) => ({
      ...current, theme: (current.theme === 'system' ? systemTheme() : current.theme) === 'dark' ? 'light' : 'dark',
    }))
  }

  if (!account) return <AuthScreen bridge={bridge} connection={connection} invalidConfig={invalidConfig}
    serverConfigInvalid={serverConfigInvalid} retry={() => void retry()} switchTheme={switchTheme}
    onAuthenticated={(value) => { initialized.current = true; setAccount(value) }} />

  return <Workspace account={account} data={data} bridge={bridge} connection={connection} invalidConfig={invalidConfig}
    serverConfigInvalid={serverConfigInvalid} clientVersion={clientVersion(readiness.clientVersion)} latencyMillis={readiness.latencyMillis}
    retry={() => void retry()} preferences={preferences} setPreferences={setPreferences}
    signOut={async () => { await bridge.signOut(); setAccount(null) }} />
}
