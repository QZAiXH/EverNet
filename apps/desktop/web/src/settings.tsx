import { useCallback, useId, useLayoutEffect, useRef, useState } from 'react'
import type { KeyboardEvent, MouseEvent } from 'react'
import type { Account, ConnectionState, Preferences, Theme } from '@evernet/shared-ts'
import { Button, Dialog, Switch, Tabs } from './ui'
import { gameConnectionHint } from './workspace-popovers'

const themeOptions: Record<Theme, string> = { system: '跟随系统', dark: '深色', light: '浅色' }

export type SettingsTab = 'general' | 'account' | 'network'
export type SignOutStatus = 'idle' | 'pending' | 'failed'

export function Settings({ account, clientVersion, connection, preferences, onChange, onClose, tab, onTabChange,
  signOutStatus, onSignOut, onCancelSignOut }: {
  account: Account; clientVersion: string; connection: ConnectionState; preferences: Preferences; onChange(value: Preferences): void
  onClose(): void; tab: SettingsTab; onTabChange(value: SettingsTab): void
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
        <Tabs.Trigger value="network">联机与传输</Tabs.Trigger>
      </Tabs.List>
      <Tabs.Content className="settings-panel" value="general">
        <h3>通用</h3>
        <label className="settings-row">主题
          <select value={preferences.theme} onChange={(event) => onChange({ ...preferences, theme: event.target.value as Theme })}>
            {Object.entries(themeOptions).map(([value, name]) => <option value={value} key={value}>{name}</option>)}
          </select>
        </label>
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
      <Tabs.Content className="settings-panel" value="network">
        <h3>联机与传输</h3>
        <Switch label="允许游戏客户端联机" description={gameConnectionHint} checked={preferences.allowGameConnections}
          aria-disabled={connection !== 'online'} onChange={(allowGameConnections) => onChange({ ...preferences, allowGameConnections })} />
        <div className="settings-row"><span>文件保存位置</span><span>~/Downloads/EverNet</span></div>
        <p className="settings-note">文件传输功能将于后续版本开放</p>
        <Switch label="下载完成提醒" checked={preferences.downloadNotifications}
          onChange={(downloadNotifications) => onChange({ ...preferences, downloadNotifications })} />
      </Tabs.Content>
    </Tabs.Root>
    <p className="settings-signout-feedback dialog-note" role="status">{signingOut ? '正在退出登录…' : ''}</p>
    <p id={errorId} className="settings-signout-feedback field-error" role="alert">{signOutFailed ? '暂时无法退出，请重试。' : ''}</p>
  </Dialog>
}
