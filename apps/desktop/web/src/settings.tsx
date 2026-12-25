import { DiagnosticPanel } from './lifecycle'
import { useCallback, useId, useLayoutEffect, useRef, useState } from 'react'
import type { KeyboardEvent, MouseEvent } from 'react'
import type { Account, ConnectionState, DeviceInfo, Preferences, Theme } from '@evernet/shared-ts'
import type { SecurityActions } from './device-verification'
import { devicePasswordRequired } from './bridge'
import { RecoveryDetail, SecurityCredentialDialog } from './recovery'
import type { RecoveryKeyMode } from './recovery'
import { Button, Dialog, Switch, Tabs } from './ui'
import { TransferSettings } from './s4-transfer-settings'
import { MeshControl, type Transfers } from './workspace-popovers'

const themeOptions: Record<Theme, string> = { system: '跟随系统', dark: '深色', light: '浅色' }
const deviceRefreshMillis = 5000

export type SettingsTab = 'general' | 'account' | 'security' | 'network'
export type SignOutStatus = 'idle' | 'pending' | 'failed'

export function useDeviceList({ bridge, run, devicesRevision, canSignOutDevices, pendingSignOuts }: SecurityActions, active: boolean) {
  const [list, setList] = useState<{
    devices?: DeviceInfo[]; readStatus: 'checking' | 'ready' | 'failed' | 'retrying' | 'retry-succeeded'
  }>({ readStatus: 'checking' })
  const loader = useRef<{ reading: boolean; deleting: boolean; version: number; refresh?: () => void; retry?: () => void }>({
    reading: false, deleting: false, version: 0,
  })
  const lastRevision = useRef(devicesRevision)

  useLayoutEffect(() => {
    if (!active) return
    const state = loader.current
    let open = true
    let queued = false
    let timer: number | undefined

    async function read() {
      if (state.reading || state.deleting) return
      state.reading = true
      queued = false
      const version = state.version
      try {
        const devices = await bridge.listDevices()
        if (open && version === state.version) {
          setList((previous) => ({
            devices: devices ?? [],
            readStatus: previous.readStatus === 'retrying' || previous.readStatus === 'retry-succeeded' ? 'retry-succeeded' : 'ready',
          }))
        }
      } catch {
        if (open && version === state.version) {
          setList((previous) => ({ ...previous, readStatus: 'failed' }))
        }
      } finally {
        state.reading = false
        if (!open) state.refresh?.()
        else if (queued) void read()
        else timer = window.setTimeout(refresh, deviceRefreshMillis)
      }
    }

    function refresh() {
      clearTimeout(timer)
      queued = true
      void read()
    }
    state.refresh = refresh
    state.retry = () => {
      setList((previous) => ({ ...previous, readStatus: 'retrying' }))
      if (!state.reading) refresh()
    }
    setList((previous) => ({ ...previous, readStatus: 'checking' }))
    refresh()
    return () => {
      open = false
      clearTimeout(timer)
      state.refresh = undefined
      state.retry = undefined
    }
  }, [active, bridge])

  useLayoutEffect(() => {
    if (lastRevision.current === devicesRevision) return
    lastRevision.current = devicesRevision
    loader.current.refresh?.()
  }, [devicesRevision])

  const [signingOutId, setSigningOutId] = useState<string>()
  async function remove(deviceId: string, password?: string) {
    if (!canSignOutDevices) throw new Error('请使用推荐服务的已验证设备。')
    await run(async () => {
      const state = loader.current
      setSigningOutId(deviceId)
      state.deleting = true
      state.version++
      try {
        const devices = password === undefined
          ? await bridge.retryDeviceSignOut(deviceId)
          : await bridge.deleteDevice(deviceId, password)
        setList({ devices: devices ?? [], readStatus: 'ready' })
      } finally {
        setSigningOutId(undefined)
        state.deleting = false
        state.refresh?.()
      }
    })
  }

  return { ...list, signingOutId, canSignOutDevices, pendingSignOuts, retry: () => loader.current.retry?.(), remove }
}

export function Settings({ mesh, transfers, account, clientVersion, connection, preferences, onChange, onClose, tab, onTabChange, security, openRecovery,
  deviceList, signOutStatus, onSignOut, onCancelSignOut }: {
  transfers?: Transfers
  mesh: import('./s2').S2Workspace['mesh']
  account: Account; clientVersion: string; connection: ConnectionState; preferences: Preferences; onChange(value: Preferences): void
  onClose(): void; tab: SettingsTab; onTabChange(value: SettingsTab): void
  security: SecurityActions; openRecovery(mode: RecoveryKeyMode): void; deviceList: ReturnType<typeof useDeviceList>
  signOutStatus: SignOutStatus; onSignOut(): void; onCancelSignOut(): void
}) {
  const [confirming, setConfirming] = useState(false)
  const signingOut = signOutStatus === 'pending'
  const signOutFailed = signOutStatus === 'failed'
  const showConfirmation = confirming || signOutStatus !== 'idle'
  const errorId = useId()

  const logoutButton = useRef<HTMLButtonElement>(null)
  const cancelButton = useRef<HTMLButtonElement>(null)
  const moveFocus = useRef(false)
  const focusRetry = useCallback((button: HTMLButtonElement | null) => {
    // Radix mounts the account panel when it becomes active.
    if (signOutFailed) button?.focus({ preventScroll: true })
  }, [signOutFailed])
  useLayoutEffect(() => {
    if (!moveFocus.current) return
    moveFocus.current = false
    const target = showConfirmation ? cancelButton : logoutButton
    target.current?.focus({ preventScroll: true })
  }, [showConfirmation])

  function changeConfirmation(next: boolean) {
    moveFocus.current = true
    setConfirming(next)
    if (!next) onCancelSignOut()
  }

  function guardPendingActivation(event: KeyboardEvent<HTMLButtonElement>) {
    if (signingOut && (event.key === 'Enter' || event.key === ' ')) event.preventDefault()
  }

  function signOut(event: MouseEvent<HTMLButtonElement>) {
    if (signingOut) return
    event.currentTarget.focus({ preventScroll: true })
    onSignOut()
  }

  return <Dialog title="设置" onClose={onClose} className="settings-dialog">
    <Tabs.Root className="settings-layout" value={tab} orientation="vertical" onValueChange={(value) => {
      setConfirming(false)
      onTabChange(value as SettingsTab)
    }}>
      <Tabs.List className="settings-tabs" aria-label="设置分类">
        <Tabs.Trigger value="general" data-initial-focus={tab === 'general' ? '' : undefined}>通用</Tabs.Trigger>
        <Tabs.Trigger value="account" data-initial-focus={tab === 'account' && !signOutFailed ? '' : undefined}>账号</Tabs.Trigger>
        <Tabs.Trigger value="security" data-initial-focus={tab === 'security' ? '' : undefined}>安全与设备</Tabs.Trigger>
        <Tabs.Trigger value="network">联机与传输</Tabs.Trigger>
      </Tabs.List>
      <Tabs.Content className="settings-panel" value="general">
        <h3>通用</h3>
        <label className="settings-row">主题
          <select value={preferences.theme} onChange={(event) => onChange({ ...preferences, theme: event.target.value as Theme })}>
            {Object.entries(themeOptions).map(([value, name]) => <option value={value} key={value}>{name}</option>)}
          </select>
        </label>
        <DiagnosticPanel settings />
        <div className="settings-row"><span>快速跳转频道或私聊</span><kbd>⌘K / Ctrl+K</kbd></div>
        <div className="settings-row"><span>收起或展开右侧面板</span><kbd>⌘. / Ctrl+.</kbd></div>
        <div className="settings-row"><span>发送聊天消息</span><kbd>Enter</kbd></div>
        <div className="settings-row"><span>换行</span><kbd>Shift+Enter</kbd></div>
        <div className="settings-row"><span>桌面客户端版本</span><strong>{clientVersion}</strong></div>
      </Tabs.Content>
      <Tabs.Content className="settings-panel" value="account">
        <h3>账号</h3>
        <div className="settings-row"><span>显示名称</span><strong>{account.displayName}</strong></div>
        {!showConfirmation
          ? <Button ref={logoutButton} variant="danger" onClick={() => changeConfirmation(true)}>退出登录</Button>
          : <div className="signout-confirm">
              <p>确认退出当前会话？</p>
              <div className="flex flex-wrap gap-2">
                <Button ref={cancelButton} aria-disabled={signingOut} onKeyDown={guardPendingActivation}
                  onClick={() => { if (!signingOut) changeConfirmation(false) }}>取消</Button>
                <Button ref={focusRetry} variant="danger" aria-disabled={signingOut}
                  data-initial-focus={signOutFailed ? '' : undefined}
                  aria-describedby={signOutFailed ? errorId : undefined}
                  onKeyDown={guardPendingActivation} onClick={signOut}>确认退出</Button>
              </div>
            </div>}
      </Tabs.Content>
      <Tabs.Content className="settings-panel" value="security">
        {tab === 'security' && <SecuritySettings account={account} busy={security.busy} deviceList={deviceList} openRecovery={openRecovery} />}
      </Tabs.Content>
      <Tabs.Content className="settings-panel" value="network">
        <h3>联机与传输</h3>
        <MeshControl mesh={mesh} />
        {transfers ? <TransferSettings key={transfers.session.generation} transfers={transfers} /> : <>
          <div className="settings-row"><span>文件保存位置</span><span>~/Downloads/EverNet</span></div>
          <p className="settings-note">文件传输功能将于后续版本开放</p>
        </>}
        <Switch label="下载完成提醒" checked={preferences.downloadNotifications}
          onChange={(downloadNotifications) => onChange({ ...preferences, downloadNotifications })} />
      </Tabs.Content>
    </Tabs.Root>
    <p className="settings-signout-feedback dialog-note" role="status">{signingOut ? '正在退出登录…' : ''}</p>
    <p id={errorId} className="settings-signout-feedback field-error" role="alert">{signOutFailed ? '暂时无法退出，请重试。' : ''}</p>
  </Dialog>
}

const backupCopy = {
  disabled: '备份未启用',
  enabling: '正在启用备份',
  enabled: '备份已启用',
  incomplete: '备份未完整恢复',
  error: '备份异常',
} satisfies Record<Account['backupState'], string>

function SecuritySettings({ account, busy, deviceList, openRecovery }: {
  account: Account; busy: boolean; deviceList: ReturnType<typeof useDeviceList>; openRecovery(mode: RecoveryKeyMode): void
}) {
  const { devices, readStatus, retry, remove, signingOutId, canSignOutDevices, pendingSignOuts } = deviceList
  const pending = canSignOutDevices ? pendingSignOuts.filter(id => id !== account.deviceId) : []
  const [selected, setSelected] = useState<{ deviceId: string; displayName?: string; challenge: boolean }>()
  const [feedback, setFeedback] = useState('')
  const deviceHeading = useRef<HTMLHeadingElement>(null)
  const revokeTrigger = useRef<HTMLButtonElement>(null)
  const detachedAction = useRef<HTMLElement>(null)
  const backupHeading = useId()
  const deviceHeadingId = useId()
  const rotating = account.recoveryState === 'enabled' || account.recoveryState === 'incomplete'
  const recoveryUnavailable = busy || account.backupState === 'enabling'
  const loadFailed = readStatus === 'failed'
  const retrying = readStatus === 'retrying'
  const retrySucceeded = readStatus === 'retry-succeeded'
  const listReady = readStatus === 'ready' || retrySucceeded
  const revokeUnavailable = busy || !listReady
  const retryFeedback = retrying ? '正在重试读取设备…' : retrySucceeded ? '设备清单已更新。' : ''
  const deviceStatus = signingOutId ? '正在注销设备…' : feedback || retryFeedback || (readStatus === 'checking' ? '正在读取设备…' : '')

  async function retryChat(deviceId: string, trigger: HTMLButtonElement) {
    if (busy) return
    setFeedback('')
    trigger.focus()
    try {
      await remove(deviceId)
      setFeedback('设备已注销。')
    } catch (error) {
      if (!devicePasswordRequired(error)) {
        setFeedback('暂时无法确认聊天会话是否已注销，请稍后重试。')
        return
      }
      if (trigger.ownerDocument.activeElement !== trigger) {
        setFeedback('注销聊天会话需要重新验证。请再次点击重试并输入登录密码。')
        return
      }
      revokeTrigger.current = trigger
      setSelected({ deviceId, challenge: true })
    }
  }

  const trackDeviceAction = useCallback((action: HTMLElement | null) => {
    if (!action) return
    return () => {
      if (action.ownerDocument.activeElement === action) detachedAction.current = action
    }
  }, [])

  useLayoutEffect(() => {
    const action = detachedAction.current
    detachedAction.current = null
    if (selected) {
      if (!canSignOutDevices || (!busy && pending.includes(selected.deviceId) !== selected.challenge)) setSelected(undefined)
      return
    }
    const trigger = revokeTrigger.current
    if (trigger) {
      revokeTrigger.current = null
      if (trigger.isConnected) {
        if (trigger.ownerDocument.activeElement !== trigger) trigger.focus()
      } else {
        deviceHeading.current?.focus()
      }
    } else if (action && !action.isConnected && action.ownerDocument.activeElement === action.ownerDocument.body) {
      deviceHeading.current?.focus()
    }
  })

  return <div className="security-settings">
    <section className="security-steps" aria-labelledby={backupHeading}>
      <h3 id={backupHeading}>恢复密钥与备份</h3>
      <p role="status" data-backup-state={account.backupState}>{backupCopy[account.backupState]}</p>
      <div className="security-actions"><Button aria-disabled={recoveryUnavailable}
        onClick={(event) => {
          if (recoveryUnavailable) return
          event.currentTarget.focus()
          openRecovery(rotating ? 'rotate' : 'setup')
        }}>
        {rotating ? '更换恢复密钥' : '设置恢复密钥'}
      </Button></div>
    </section>
    <section className="security-steps" aria-labelledby={deviceHeadingId}>
      <h3 id={deviceHeadingId} tabIndex={-1} ref={deviceHeading}>设备</h3>
      <p className={deviceStatus ? 'dialog-note' : 'sr-only'} role="status">{deviceStatus}</p>
      <p role="alert" className={loadFailed ? 'field-error' : 'sr-only'}>{loadFailed ? '暂时无法读取设备。' : ''}</p>
      {loadFailed || retrying ? <div className="security-actions">
        <Button ref={trackDeviceAction} aria-disabled={retrying} onClick={() => {
          if (retrying) return
          setFeedback('')
          retry()
        }}>重试读取设备</Button>
      </div> :
        listReady && !pending.length && devices?.length === 0 ? <p className="dialog-note">暂无设备。</p> : null}
      {pending.map(id => <div key={id} className="security-steps">
        <p role="status">设备 <span className="wrap-anywhere" translate="no">{id}</span> 已撤销联机和文件权限，聊天会话仍需注销。请重试。</p>
        <RecoveryDetail code="DEVICE_SIGN_OUT_PENDING" summaryRef={trackDeviceAction} />
        <div className="security-actions">
          <Button ref={trackDeviceAction} aria-disabled={busy} aria-label={`重试注销聊天会话 ${id}`}
            onClick={event => void retryChat(id, event.currentTarget)}>重试注销聊天会话</Button>
        </div>
      </div>)}
      {!!devices?.length && <ul className="security-device-list">
        {devices.map((device) => {
          const current = device.isCurrent || device.deviceId === account.deviceId
          const name = device.displayName || device.deviceId
          return <li key={device.deviceId} data-device-id={device.deviceId}>
            <div>
              <strong>{name}</strong>
              {name !== device.deviceId && <span className="dialog-note">{device.deviceId}</span>}
              <span className="dialog-note">{current ? '当前设备 · ' : ''}{(current ? account.verificationState === 'verified' : device.verified) ? '已验证' : '未验证'}</span>
            </div>
            {current ? <span className="dialog-note">在账号栏退出</span> :
              canSignOutDevices && !pending.includes(device.deviceId) && <Button ref={trackDeviceAction} variant="danger" aria-disabled={revokeUnavailable} aria-label={`注销遗失设备 ${name}（${device.deviceId}）`}
                onClick={(event) => {
                  if (revokeUnavailable) return
                  revokeTrigger.current = event.currentTarget
                  event.currentTarget.focus()
                  setSelected({ ...device, challenge: false })
                  setFeedback('')
                }}>注销遗失设备</Button>}
          </li>
        })}
      </ul>}
    </section>
    {selected && <SecurityCredentialDialog action="delete" title="注销其他设备" continueLabel={selected.challenge ? undefined : '继续注销'}
      description={selected.challenge
        ? <>设备 <span translate="no">{selected.deviceId}</span> 的联机和文件权限已撤销，聊天会话仍未确认注销。请再次输入登录密码完成注销。</>
        : <>将注销设备 <strong translate="no">{selected.displayName || selected.deviceId}</strong>（<span translate="no">{selected.deviceId}</span>）。将先撤销联机、文件访问和做种权限，再退出聊天。</>}
      passwordChallenge={selected.challenge}
      submitLabel="确认注销设备"
      failureCopy={selected.challenge ? '无法确认聊天会话是否已注销，请核对密码或稍后重试。' : '无法注销该设备，联机和文件权限可能仍然有效。请核对密码并重试，若仍失败请联系管理员。'}
      onClose={() => setSelected(undefined)} onSubmit={async (password) => {
        await remove(selected.deviceId, password)
        setFeedback('设备已注销。')
      }} />}
  </div>
}
