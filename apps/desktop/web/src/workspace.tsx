import { Hash, MessageCircle, PanelLeft, PanelRight, Plus, Search, Send, Settings as SettingsIcon, X } from 'lucide-react'
import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { connectionCopy } from '@evernet/shared-ts'
import type { Account, BootstrapBridge, ConnectionState, Conversation, DrawerTab, Member, Preferences, S2Bridge, S2Space, SharedFile, VerificationState, WorkspaceData } from '@evernet/shared-ts'
import { ConnectionBanner } from './connection-banner'
import { DeviceVerification } from './device-verification'
import type { SecurityActions } from './device-verification'
import { RecoveryKeyDialog } from './recovery'
import type { RecoveryKeyMode } from './recovery'
import { Settings, useDeviceList } from './settings'
import type { SettingsTab, SignOutStatus } from './settings'
import { Button, configurationErrorCopy, Dialog, MountainMark, Status, Tabs, submitOnEnter } from './ui'
import { useS2 } from './s2'
import type { S2Workspace } from './s2'
import { FrozenAccountDialog, QuickJump, RegistrationNotice, SpaceDialog, SpaceInviteDialog } from './workspace-dialogs'
import { ConnectionPopover, TransfersPopover } from './workspace-popovers'
import { S2Services } from './workspace-services'

const emptyWorkspace: WorkspaceData = { spaces: [], directMessages: [] }

type Selection = { mode: 'space'; spaceId?: string; channelId?: string; s2SpaceId?: string } | { mode: 'dm'; channelId?: string }
type Modal = 'settings' | 'quick' | 'space' | 'invite' | 'frozen'
const drawerWidth = 1080
const compactWidth = 420

export function Workspace({ account, connection, invalidConfig, serverConfigInvalid, bridge, s2Bridge, retry, preferences, setPreferences, signOut,
  clientVersion, latencyMillis, data = emptyWorkspace, security, flow, verifyKeySession, isVerifiedSession }: {
  account: Account; clientVersion: string; latencyMillis?: number; connection: ConnectionState; invalidConfig: boolean
  serverConfigInvalid: boolean; bridge: BootstrapBridge; s2Bridge?: S2Bridge; retry(): void
  preferences: Preferences; setPreferences(value: Preferences): void; signOut(): Promise<void>; data?: WorkspaceData
  security: SecurityActions; flow?: VerificationState | null; verifyKeySession(): Promise<boolean>; isVerifiedSession(): boolean
}) {
  const statusLabel = invalidConfig || serverConfigInvalid ? configurationErrorCopy.label : undefined
  const connectionDescription = invalidConfig ? configurationErrorCopy.local :
    serverConfigInvalid ? configurationErrorCopy.server : connectionCopy[connection].description
  const [selection, setSelection] = useState<Selection>({ mode: 'space' })
  const [collapsed, setCollapsed] = useState(false)
  const [drawer, setDrawer] = useState<DrawerTab | null>(null)
  const [overlay, setOverlay] = useState(false)
  const [compact, setCompact] = useState(false)
  const [compactSidebar, setCompactSidebar] = useState(false)
  const compactSidebarOpen = compact && compactSidebar
  const sidebarOpen = compact ? compactSidebarOpen : !collapsed
  const unreadDescription = useId()
  const [modal, setModal] = useState<Modal | null>(null)
  const [settingsTab, setSettingsTab] = useState<SettingsTab>('general')
  const deviceList = useDeviceList(security, modal === 'settings' && settingsTab === 'security')
  const [signOutStatus, setSignOutStatus] = useState<SignOutStatus>('idle')
  const [recoveryDialog, setRecoveryDialog] = useState<RecoveryKeyMode | null>(null)
  const recoveryLock = useRef(false)
  const recoveryOpener = useRef<HTMLElement | null>(null)
  const settingsOpener = useRef<HTMLButtonElement>(null)
  const [recoveryPromptError, setRecoveryPromptError] = useState(false)
  const signOutInFlight = useRef(false)
  const drafts = useRef(new Map<string, string>())
  const frame = useRef<HTMLDivElement>(null)
  const chatHeading = useRef<HTMLHeadingElement>(null)
  const drawerToggle = useRef<HTMLButtonElement>(null)
  const sidebarToggle = useRef<HTMLButtonElement>(null)
  const sidebarClose = useRef<HTMLButtonElement>(null)
  const restoreSidebarFocus = useRef(false)
  const modalOpener = useRef<HTMLElement | null>(null)
  const dm = selection.mode === 'dm'
  const activeDrawer = dm && drawer === 'members' ? 'services' : drawer
  // Keep the selected drawer tab while another dialog owns the top layer.
  const visibleDrawer = overlay && modal !== null ? null : activeDrawer
  const overlayOpen = overlay && visibleDrawer !== null
  const s2SpaceId = dm ? undefined : selection.s2SpaceId
  const s2 = useS2(s2Bridge, s2SpaceId, visibleDrawer === 'services', verifyKeySession, isVerifiedSession)
  const s2Space = s2.spaces.find(({ spaceId }) => spaceId === s2SpaceId)
  const space = dm || s2Space ? undefined : data.spaces.find(({ id }) => id === selection.spaceId) ?? data.spaces[0]
  const conversations = dm ? data.directMessages : space?.channels ?? []
  const conversation = conversations.find(({ id }) => id === selection.channelId) ?? conversations[0]
  const files = conversation?.files ?? space?.files ?? []
  const hasUnread = data.directMessages.some(({ unread }) => unread)
  const draftKey = JSON.stringify([selection.mode, space?.id, s2Space?.spaceId, conversation?.id])
  const title = conversation?.name ?? (dm ? '私聊' : s2Space?.name ?? space?.name ?? '聊天')

  useLayoutEffect(() => {
    const element = frame.current!
    const resize = () => {
      const width = element.getBoundingClientRect().width
      setOverlay(width < drawerWidth)
      setCompact(width <= compactWidth)
      if (width > compactWidth) {
        if (document.activeElement === sidebarClose.current) restoreSidebarFocus.current = true
        setCompactSidebar(false)
      }
    }
    resize()
    const observer = new ResizeObserver(resize)
    observer.observe(element)
    return () => observer.disconnect()
  }, [])

  useLayoutEffect(() => {
    if (compactSidebarOpen) sidebarClose.current?.focus({ preventScroll: true })
    else if (restoreSidebarFocus.current) {
      restoreSidebarFocus.current = false
      sidebarToggle.current?.focus({ preventScroll: true })
    }
  }, [compactSidebarOpen])

  function closeCompactSidebar() {
    setCompactSidebar(false)
    requestAnimationFrame(() => sidebarToggle.current?.focus({ preventScroll: true }))
  }

  function closeDrawer() {
    setDrawer(null)
    requestAnimationFrame(() => drawerToggle.current?.focus({ preventScroll: true }))
  }

  function openModal(next: Modal, control: HTMLElement | null = document.activeElement instanceof HTMLElement ? document.activeElement : null) {
    // Opening a modal closes the capsule panel, so restore focus to its trigger.
    const panel = control?.closest('.capsule-popover')
    modalOpener.current = panel
      ? frame.current?.querySelector<HTMLButtonElement>(`button[aria-controls="${CSS.escape(panel.id)}"]`) ?? null
      : control
    if (next === 'settings') setSettingsTab(signOutStatus === 'idle' ? 'general' : 'account')
    setModal(next)
  }

  async function confirmSignOut() {
    if (signOutInFlight.current) return
    signOutInFlight.current = true
    setSignOutStatus('pending')
    try {
      await signOut()
    } catch {
      setSettingsTab('account')
      setSignOutStatus('failed')
    } finally {
      signOutInFlight.current = false
    }
  }

  function closeModal() {
    setModal(null)
    if (overlay && activeDrawer) return
    requestAnimationFrame(() => {
      const opener = modalOpener.current?.isConnected ? modalOpener.current : modal === 'frozen' ? chatHeading.current : sidebarToggle.current
      opener?.focus({ preventScroll: true })
    })
  }

  function openRecovery(mode: RecoveryKeyMode) {
    recoveryOpener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null
    setRecoveryDialog(mode)
  }

  function closeRecovery() {
    setRecoveryDialog(null)
    requestAnimationFrame(() => {
      const control = recoveryOpener.current
      const opener = control?.isConnected && !control.matches(':disabled') ? control : settingsOpener.current
      opener?.focus({ preventScroll: true })
    })
  }

  useEffect(() => {
    function handleKey(event: KeyboardEvent) {
      if (modal || recoveryDialog || event.defaultPrevented || event.isComposing || event.keyCode === 229) return
      if (event.key === 'Escape') {
        const openPopover = 'showPopover' in HTMLElement.prototype
          ? '.capsule-popover:popover-open' : '.capsule-popover[data-open="true"]'
        if (frame.current?.querySelector(openPopover)) return
      }
      if (event.key === 'Escape' && compactSidebarOpen && !overlayOpen) {
        event.preventDefault()
        closeCompactSidebar()
        return
      }
      if (event.key === 'Escape' && activeDrawer && !overlay) {
        if ((event.target instanceof HTMLTextAreaElement || event.target instanceof HTMLInputElement) &&
          !event.target.closest('#context-drawer')) return
        event.preventDefault()
        closeDrawer()
      }
      if (!(event.metaKey || event.ctrlKey)) return
      if (event.key === '.') {
        event.preventDefault()
        if (event.repeat) return
        if (activeDrawer) closeDrawer()
        else {
          setCompactSidebar(false)
          setDrawer('services')
        }
        return
      }
      if (!overlayOpen && event.key.toLowerCase() === 'k') {
        event.preventDefault()
        openModal('quick')
      }
    }
    document.addEventListener('keydown', handleKey)
    return () => document.removeEventListener('keydown', handleKey)
  }, [activeDrawer, compactSidebarOpen, modal, overlay, overlayOpen, recoveryDialog])

  function selectMode(next: Selection) {
    setSelection(next)
    if (compactSidebarOpen) {
      if (document.activeElement?.closest('.conversation-sidebar')) closeCompactSidebar()
      else setCompactSidebar(false)
    }
    if (next.mode === 'dm') setDrawer((tab) => tab === 'members' ? 'services' : tab)
  }

  const destinations = [
    ...data.spaces.flatMap((entry) => entry.channels.map((channel) => ({
      key: `space-${entry.id}-${channel.id}`, label: channel.name, context: entry.name,
      select: () => selectMode({ mode: 'space', spaceId: entry.id, channelId: channel.id }),
    }))),
    ...data.directMessages.map((entry) => ({
      key: `dm-${entry.id}`, label: entry.name, context: '私聊',
      select: () => selectMode({ mode: 'dm', channelId: entry.id }),
    })),
  ]

  function openFrozen(control: HTMLElement) {
    openModal('frozen', control)
  }

  return <div ref={frame} className="workspace" data-auth="logged-in" data-drawer-mode={overlay ? 'overlay' : 'docked'}>
    <span className="sr-only" role="status" aria-atomic="true">{connectionDescription}</span>
    <div className="workspace-layout">
      <div className="workspace-primary" inert={overlayOpen}>
        <nav className="space-rail" aria-label="空间导航">
          <Button className="rail-brand rail-tip" variant="icon" aria-label="空间" data-tip="空间"
            aria-pressed={!dm && !space && !s2Space} onClick={() => selectMode({ mode: 'space' })}><MountainMark /></Button>
          <div className="rail-divider" />
          <Button className="rail-space rail-tip" variant="icon" aria-label="私聊" data-tip="私聊"
            aria-pressed={dm} aria-describedby={hasUnread ? unreadDescription : undefined} onClick={() => selectMode({ mode: 'dm' })}>
            <MessageCircle aria-hidden />{hasUnread && <span className="unread-dot" aria-hidden />}
          </Button>
          {hasUnread && <span id={unreadDescription} hidden>有未读消息</span>}
          <div className="rail-spaces">
            {data.spaces.map((entry) => <Button className="rail-space rail-tip" variant="icon" key={entry.id}
              aria-label={entry.name} data-tip={entry.name} aria-pressed={space?.id === entry.id}
              onClick={() => selectMode({ mode: 'space', spaceId: entry.id })}>{Array.from(entry.name)[0]}</Button>)}
            {s2.spaces.map((entry) => <Button className="rail-space rail-tip" variant="icon" key={`s2-${entry.spaceId}`}
              aria-label={entry.name} data-tip={entry.name} aria-pressed={s2SpaceId === entry.spaceId}
              onClick={() => selectMode({ mode: 'space', s2SpaceId: entry.spaceId })}>{Array.from(entry.name)[0]}</Button>)}
          </div>
          <Button className="rail-add rail-tip" variant="icon" aria-label="创建或加入空间" data-tip="创建或加入空间"
            onClick={(event) => openModal('space', event.currentTarget)}><Plus aria-hidden /></Button>
          <div className="rail-capsules">
            <ConnectionPopover s2={s2} connection={connection} statusLabel={statusLabel} latencyMillis={latencyMillis} checked={preferences.allowGameConnections}
              setChecked={(allowGameConnections) => setPreferences({ ...preferences, allowGameConnections })} blocked={overlayOpen || modal !== null} />
            <TransfersPopover tasks={data.transfers ?? []} blocked={overlayOpen || modal !== null} />
            <Button ref={settingsOpener} className="rail-capsule rail-tip" variant="icon" data-capsule="settings" data-tip="设置" aria-label="设置"
              aria-haspopup="dialog" onClick={(event) => openModal('settings', event.currentTarget)}><SettingsIcon aria-hidden /></Button>
          </div>
        </nav>
        {compactSidebarOpen && <div className="sidebar-backdrop" aria-hidden="true" onClick={closeCompactSidebar} />}
        {sidebarOpen && <aside id="conversation-sidebar" className="conversation-sidebar" aria-label="会话列表">
          <div className="sidebar-heading">
            <h2 className="truncate">{dm ? '私聊' : s2Space?.name ?? space?.name ?? '空间'}</h2>
            {compactSidebarOpen && <Button ref={sidebarClose} variant="icon" aria-label="收起会话栏"
              onClick={closeCompactSidebar}><X aria-hidden /></Button>}
          </div>
          <Button className="quick-trigger" onClick={(event) => openModal('quick', event.currentTarget)}>
            <Search aria-hidden /><span>快速跳转</span><kbd>⌘K</kbd>
          </Button>
          {s2Space && <Button className="space-invite-trigger" onClick={(event) => openModal('invite', event.currentTarget)}>生成加入码</Button>}
          {s2.spacesError && !dm && <div className="sidebar-empty">
            <p role="alert">读取空间失败。{s2.spacesError}</p>
            <Button onClick={s2.refresh}>重试加载空间</Button>
          </div>}
          <h3>{dm ? '好友' : '频道'}</h3>
          {conversations.length === 0 ? <p className="sidebar-empty">{dm ? '暂无私聊会话' : '暂无频道'}</p> :
            <ul className="conversation-list">{conversations.map((entry) => <li key={entry.id}>
              <Button variant="ghost" aria-current={conversation?.id === entry.id ? 'true' : undefined}
                aria-describedby={dm && entry.unread ? unreadDescription : undefined}
                onClick={() => selectMode(dm ? { mode: 'dm', channelId: entry.id } : { mode: 'space', spaceId: space?.id, channelId: entry.id })}>
                {dm ? <MessageCircle aria-hidden /> : <Hash aria-hidden />}<span className="truncate">{entry.name}</span>
                {dm && entry.unread && <span className="unread-dot" aria-hidden />}
              </Button>
            </li>)}</ul>}
        </aside>}
        <main className="chat-stage" inert={compactSidebarOpen}>
          <header className="chat-heading">
            <Button ref={sidebarToggle} variant="icon" aria-label={sidebarOpen ? '收起会话栏' : '展开会话栏'}
              aria-controls={sidebarOpen ? 'conversation-sidebar' : undefined} aria-expanded={sidebarOpen}
              onClick={compact ? () => setCompactSidebar(true) : () => setCollapsed((value) => !value)}><PanelLeft aria-hidden /></Button>
            <h1 className="truncate" ref={chatHeading} tabIndex={-1}>{title}</h1>
            <Button ref={drawerToggle} onClick={() => activeDrawer ? closeDrawer() : setDrawer('services')}
              aria-expanded={visibleDrawer !== null} aria-controls={visibleDrawer ? 'context-drawer' : undefined}>
              <PanelRight aria-hidden />{dm ? '联机与文件' : '空间信息'}
            </Button>
          </header>
          {connection !== 'online' && <ConnectionBanner state={connection} invalidConfig={invalidConfig} statusLabel={statusLabel}
            description={connectionDescription} retry={retry} bridge={bridge} returnFocus={drawerToggle} />}
          <div className="workspace-security">
            <RegistrationNotice s2={s2} openDetails={openFrozen} />
            <DeviceVerification flow={flow} security={security} surface="workspace" returnFocus={chatHeading} />
            {account.needsRecoveryPrompt && <section className="security-notice" aria-label="首次设置恢复密钥">
              <h2>设置恢复密钥</h2>
              <p>换设备或重装后，可用这把密钥恢复加密身份和已备份的消息。</p>
              <div className="security-actions">
                <Button variant="primary" disabled={security.busy || account.backupState === 'enabling'}
                  onClick={(event) => {
                    event.currentTarget.focus()
                    openRecovery(account.recoveryState === 'incomplete' ? 'rotate' : 'setup')
                  }}>立即设置</Button>
                <Button disabled={security.busy} onClick={async () => {
                  setRecoveryPromptError(false)
                  try {
                    await security.run(bridge.dismissFirstDeviceRecoveryPrompt)
                    settingsOpener.current?.focus({ preventScroll: true })
                  } catch { setRecoveryPromptError(true) }
                }}>稍后设置</Button>
              </div>
              <p className={recoveryPromptError ? 'field-error' : 'sr-only'} role="alert">
                {recoveryPromptError ? '暂时无法收起提示，请重试。' : ''}
              </p>
            </section>}
          </div>
          {conversation?.messages?.length ? <ol className="message-list" aria-label="聊天消息">
            {conversation.messages.map((message) => <li key={message.id}>
              <div><strong>{message.author}</strong>{message.time && <span>{message.time}</span>}</div>
              <p>{message.text}</p>
            </li>)}
          </ol> : <div className="chat-empty">
            <MessageCircle size={28} aria-hidden />
            <h2>{conversation ? '暂无消息' : dm ? '暂无私聊' : '暂无会话'}</h2>
            <p>{conversation ? '消息功能上线后，会话消息将在这里显示。' : dm ? '好友会话将在这里显示。' : '空间和频道将在这里显示。'}</p>
          </div>}
          <Composer key={draftKey} conversation={conversation} initialDraft={drafts.current.get(draftKey) ?? ''}
            onDraftChange={(value) => drafts.current.set(draftKey, value)} />
        </main>
      </div>
      {visibleDrawer && (overlay ? <Dialog title={dm ? '联机与文件' : '空间信息'} className="drawer-overlay drawer-container" onClose={closeDrawer}>
        <div id="context-drawer"><DrawerPanels dm={dm} tab={visibleDrawer} setTab={setDrawer} members={space?.members ?? []}
          files={files} connection={connection} statusLabel={statusLabel} s2={s2} space={s2Space} openFrozen={openFrozen} /></div>
      </Dialog> : <aside id="context-drawer" className="context-drawer drawer-container" aria-label={dm ? '联机与文件' : '空间信息'}>
        <header><h2>{dm ? '联机与文件' : '空间信息'}</h2><Button variant="icon" aria-label="关闭抽屉" onClick={closeDrawer}><X aria-hidden /></Button></header>
        <DrawerPanels dm={dm} tab={visibleDrawer} setTab={setDrawer} members={space?.members ?? []}
          files={files} connection={connection} statusLabel={statusLabel} s2={s2} space={s2Space} openFrozen={openFrozen} />
      </aside>)}
    </div>
    {modal === 'settings' && <Settings account={account} clientVersion={clientVersion} connection={connection} preferences={preferences}
      onChange={setPreferences} onClose={closeModal} tab={settingsTab} onTabChange={setSettingsTab} security={security} openRecovery={openRecovery}
      deviceList={deviceList} signOutStatus={signOutStatus} onSignOut={() => void confirmSignOut()} onCancelSignOut={() => setSignOutStatus('idle')} />}
    {modal === 'quick' && <QuickJump destinations={destinations} onClose={closeModal} />}
    {modal === 'space' && <SpaceDialog onClose={closeModal} s2={s2}
      select={(entry) => selectMode({ mode: 'space', s2SpaceId: entry.spaceId })} />}
    {modal === 'invite' && <SpaceInviteDialog space={s2Space} s2={s2} onClose={closeModal} />}
    {modal === 'frozen' && <FrozenAccountDialog s2={s2} onClose={closeModal} />}
    {recoveryDialog && <RecoveryKeyDialog mode={recoveryDialog} security={security} verifySession={verifyKeySession}
      lock={recoveryLock} onClose={closeRecovery} />}
  </div>
}

function DrawerPanels({ dm, tab, setTab, members, files, connection, statusLabel, s2, space, openFrozen }: {
  dm: boolean; tab: DrawerTab; setTab(tab: DrawerTab): void; members: Member[]; files: SharedFile[]; connection: ConnectionState; statusLabel?: string
  s2: S2Workspace; space?: S2Space; openFrozen(control: HTMLElement): void
}) {
  return <Tabs.Root className="drawer-tabs" value={tab} onValueChange={(value) => setTab(value as DrawerTab)}>
    <Tabs.List className="horizontal-tabs" aria-label="会话详情">
      <Tabs.Trigger value="services" data-initial-focus={tab === 'services' ? '' : undefined}>联机服务</Tabs.Trigger>
      <Tabs.Trigger value="files" data-initial-focus={tab === 'files' ? '' : undefined}>文件</Tabs.Trigger>
      {!dm && <Tabs.Trigger value="members" data-initial-focus={tab === 'members' ? '' : undefined}>成员</Tabs.Trigger>}
    </Tabs.List>
    <Tabs.Content className="drawer-panel" value="services">
      {s2.available ? <S2Services s2={s2} space={space} openDetails={openFrozen} />
        : <><Status state={connection} label={statusLabel} /><p>暂无联机服务</p></>}
    </Tabs.Content>
    <Tabs.Content className="drawer-panel" value="files">
      {files.length ? <ul className="file-list">{files.map((file) => <li key={file.id}>
        <span>{file.name}</span><span>{file.size}</span>
      </li>)}</ul> : <p>暂无共享文件</p>}
    </Tabs.Content>
    {!dm && <Tabs.Content className="drawer-panel" value="members">
      {members.length === 0 ? <p>暂无成员</p> : <ul className="member-list">{members.map((member) => <li key={member.id}>
        <span>{member.name}</span><span className="member-state" data-presence={member.online ? 'online' : 'offline'}>{member.online ? '在线' : '离线'}</span>
      </li>)}</ul>}
    </Tabs.Content>}
  </Tabs.Root>
}

function Composer({ conversation, initialDraft, onDraftChange }: {
  conversation?: Conversation; initialDraft: string; onDraftChange(value: string): void
}) {
  const input = useRef<HTMLTextAreaElement>(null)
  const [draft, setDraft] = useState(initialDraft)
  const [notice, setNotice] = useState('')
  useLayoutEffect(() => {
    const field = input.current!
    if (CSS.supports('field-sizing', 'content')) return
    field.style.height = 'auto'
    field.style.height = `${field.scrollHeight + 2}px`
  }, [draft])

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!conversation || !draft.trim()) return
    setNotice('消息功能尚未开放，草稿已保留。')
  }

  return <div className="composer">
    <form aria-label="消息输入" onKeyDown={submitOnEnter} onSubmit={submit}>
      <label className="sr-only" htmlFor="chat-message">消息</label>
      <textarea ref={input} id="chat-message" rows={1} placeholder={conversation ? `发送消息至 ${conversation.name}` : '选择会话后输入消息'}
        value={draft} disabled={!conversation} onChange={(event) => {
          setDraft(event.target.value)
          onDraftChange(event.target.value)
          setNotice('')
        }} />
      <Button variant="primary" type="submit" aria-label="发送消息" disabled={!conversation || !draft.trim()}><Send aria-hidden /></Button>
    </form>
    {conversation && <p role="status" className="composer-hint">{notice || 'Enter 提交 · Shift+Enter 换行'}</p>}
  </div>
}
