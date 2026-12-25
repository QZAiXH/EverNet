import { Activity, Download, X } from 'lucide-react'
import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent, ReactNode, RefObject } from 'react'
import { connectionCopy } from '@evernet/shared-ts'
import type { ConnectionState, S2NetworkStatus, TransferTask } from '@evernet/shared-ts'
import type { DesktopCacheBridge } from './bridge'
import type { S4Bridge, S4Result, S4TransferSnapshot, S4TransferTask } from '@evernet/shared-ts'
import { isPrivateResource, useMessagingQuery, type MessagingSession } from './s3-session'
import { type DesktopPolicy, useTransferEditor } from './s4-transfer-settings'
import { closeSource } from './s4-attachments'
import { useMessagingAction } from './s3-controls'
import { s2Error, useS2Feedback } from './s2'
import type { S2Workspace } from './s2'
import { Button, Field, Status, Switch, submitOnEnter } from './ui'
import { S2Feedback } from './workspace-dialogs'

export function MeshControl({ mesh }: { mesh: S2Workspace['mesh'] }) {
  const { status, disabled, toggle } = mesh
  const checked = status.state === 'on' || status.state === 'paused'
  const failed = status.state === 'failed'
  const states = {
    off: ['offline', '已关闭'],
    starting: ['connecting', '开启中…'],
    on: ['online', '已开启'],
    paused: ['connecting', '等待解锁'],
    failed: ['core-error', '未开启系统组网，聊天和文件仍可正常使用'],
    unavailable: ['offline', '暂时无法读取系统组网状态，正在自动重试。'],
    degraded: ['offline', '本地域名暂不可用，可直接复制虚拟 IP 访问'],
  } as const
  const degraded = status.state === 'on' && !status.dns
  const [state, label] = states[mesh.unavailable ? 'unavailable' : degraded ? 'degraded' : status.state]
  const region = useRef<HTMLDivElement>(null)
  return <div ref={region}>
    <Switch label="系统组网" description="用原端口连接已获准的服务。" checked={checked}
      aria-disabled={disabled} onChange={toggle} />
    <p role="status"><Status state={state} label={label} /></p>
    {failed && <>
      <Button aria-disabled={disabled} onClick={() => {
        if (disabled) return
        region.current?.querySelector<HTMLElement>('[role="switch"]')?.focus()
        toggle(true)
      }}>重试</Button>
      <details><summary>查看详情</summary>{status.detail}</details>
    </>}
  </div>
}

function CapsulePopover({ kind, title, description, icon, children, blocked, dismissRef }: {
  dismissRef?: RefObject<HTMLButtonElement | null>
  kind: 'status' | 'transfers'; title: string; description?: string; icon: ReactNode; children: ReactNode; blocked: boolean
}) {
  const id = useId()
  const trigger = useRef<HTMLButtonElement>(null)
  const panel = useRef<HTMLElement>(null)
  const localDismiss = useRef<HTMLButtonElement>(null)
  const dismiss = dismissRef ?? localDismiss
  const [open, setOpen] = useState(false)
  const native = 'showPopover' in HTMLElement.prototype

  function close() {
    if (native) panel.current?.hidePopover()
    else setOpen(false)
    trigger.current?.focus({ preventScroll: true })
  }

  useEffect(() => {
    if (!open) return
    if (blocked) {
      if (native && panel.current?.matches(':popover-open')) panel.current.hidePopover()
      setOpen(false)
      return
    }
    if (native) return
    dismiss.current?.focus({ preventScroll: true })
    function lightDismiss(event: MouseEvent) {
      const path = event.composedPath()
      if (panel.current && trigger.current && !path.includes(panel.current) && !path.includes(trigger.current)) {
        setOpen(false)
        if (panel.current?.contains(document.activeElement)) trigger.current?.focus({ preventScroll: true })
      }
    }
    function onEscape(event: KeyboardEvent) {
      if (event.key !== 'Escape' || event.isComposing || event.keyCode === 229) return
      event.preventDefault()
      setOpen(false)
      trigger.current?.focus({ preventScroll: true })
    }
    document.addEventListener('click', lightDismiss)
    document.addEventListener('keydown', onEscape)
    return () => {
      document.removeEventListener('click', lightDismiss)
      document.removeEventListener('keydown', onEscape)
    }
  }, [blocked, native, open])

  return <>
    <Button ref={trigger} className="rail-capsule rail-tip" variant="icon" data-capsule={kind} data-tip={title}
      aria-label={title} aria-describedby={description ? `${id}-status` : undefined} aria-expanded={open} aria-controls={id}
      popoverTarget={native ? id : undefined} onClick={native ? undefined : () => setOpen((value) => !value)}>
      {icon}
    </Button>
    {description && <span hidden id={`${id}-status`}>{description}</span>}
    <section ref={panel} id={id} role="dialog" aria-labelledby={`${id}-title`} className="capsule-popover" data-anchor={kind}
      data-open={open} popover={native ? 'auto' : undefined} hidden={!native && !open}
      onToggle={native ? (event) => {
        const shown = event.currentTarget.matches(':popover-open')
        setOpen(shown)
        if (shown && !event.currentTarget.contains(document.activeElement)) {
          dismiss.current?.focus({ preventScroll: true })
        }
      } : undefined}>
      <header className="capsule-popover-heading">
        <h2 id={`${id}-title`}>{title}</h2>
        <Button ref={dismiss} variant="icon" aria-label={`关闭${title}`} onClick={close}><X aria-hidden /></Button>
      </header>
      {children}
    </section>
  </>
}

const networkLabels: Record<S2NetworkStatus['state'], { state: ConnectionState; label: string }> = {
  online: { state: 'online', label: '联机运行中' },
  connecting: { state: 'connecting', label: '联机连接中' },
  offline: { state: 'offline', label: '联机已离线' },
  error: { state: 'core-error', label: '联机运行异常' },
}

export function ConnectionPopover({ connection, statusLabel = connectionCopy[connection].label, latencyMillis, blocked, s2 }: {
  connection: ConnectionState; statusLabel?: string; latencyMillis?: number
  blocked: boolean; s2: S2Workspace
}) {
  const display = s2.networkError ? { state: 'core-error' as const, label: '无法读取联机状态' }
    : s2.network ? networkLabels[s2.network.state] : { state: connection, label: statusLabel }
  const paths = [...new Set(s2.usableConnections.map(({ path }) => path === 'direct' ? '直连' : '中继'))]
  return <CapsulePopover kind="status" title="联机状态" description={`当前状态：${display.label}${paths.length ? ` · ${paths.join('、')}` : ''}`} blocked={blocked}
    icon={<><Activity aria-hidden /><span className="capsule-mark" data-state={display.state} aria-hidden /></>}>
    <div className="popover-row"><span>{s2.network || s2.networkError ? '本地连接' : '当前连接'}</span><Status {...display} /></div>
    {(s2.network || s2.networkError) && <RelayControls s2={s2} paths={paths} />}
    {connection === 'online' && latencyMillis !== undefined && <div className="popover-row">
      <span>服务响应耗时</span><strong>{latencyMillis < 1 ? '< 1' : Math.round(latencyMillis)} ms</strong>
    </div>}
    <MeshControl mesh={s2.mesh} />
  </CapsulePopover>
}

function RelayControls({ s2, paths }: { s2: S2Workspace; paths: string[] }) {
  const { feedback, act } = useS2Feedback()
  const { network, networkError, registration, busy } = s2
  const [inputError, setInputError] = useState('')
  const relayLabel = useId()
  const currentRelay = useRef<HTMLDivElement>(null)
  const switchRelay = useRef<HTMLButtonElement>(null)
  const lastFocus = useRef<HTMLElement>(null)
  const registered = registration?.state === 'registered'
  const blocked = busy || !registered
  const reason = networkError || (network?.reason ? s2Error(network.reason) : '')

  useLayoutEffect(() => {
    if (lastFocus.current && !lastFocus.current.isConnected && document.activeElement === document.body) {
      const target = registered ? switchRelay.current : currentRelay.current
      target?.focus({ preventScroll: true })
      lastFocus.current = null
    }
  }, [network?.relayUrl, registered])

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (blocked) return
    const field = event.currentTarget.elements.namedItem('relay') as HTMLInputElement
    const address = field.value.trim()
    try {
      const url = new URL(address)
      if (!url.hostname || url.username || url.password) throw new Error()
    } catch {
      setInputError('请输入含协议和主机、且不含账号密码的中继地址。')
      field.focus()
      return
    }
    setInputError('')
    void act(() => s2.setRelay(address))
  }

  return <div className="s2-form">
    {reason && <p role="status" className="field-error">{reason}</p>}
    <div className="popover-row"><span>最近连接路径</span><strong>{paths.length ? paths.join('、') : '暂无连接'}</strong></div>
    <div className="s2-form" ref={currentRelay} role="group" aria-labelledby={relayLabel} tabIndex={-1}>
      <span id={relayLabel}>当前中继设置</span><strong className="s2-address">{network ? network.relayUrl ?? '默认设置' : '暂不可用'}</strong>
    </div>
    {registered && <form className="s2-form" noValidate onSubmit={submit} onKeyDown={submitOnEnter}
      onFocusCapture={(event) => { lastFocus.current = event.target }}>
      <Field label="自建中继地址" name="relay" type="url" required error={inputError} announceError
        placeholder="tcp://relay.example:11010" autoComplete="off" onChange={() => setInputError('')} />
      <div className="s2-actions">
        <Button ref={switchRelay} type="submit" aria-disabled={blocked}>切换中继</Button>
        {network?.relayUrl && <Button aria-disabled={blocked} onClick={() => {
          if (blocked) return
          setInputError('')
          void act(() => s2.setRelay(null))
        }}>恢复默认</Button>}
      </div>
    </form>}
    <S2Feedback feedback={feedback} />
  </div>
}

export function TransfersPopover({ transfers, tasks, blocked }: {
  transfers?: Transfers; tasks: TransferTask[]; blocked: boolean
}) {
  if (transfers) {
    return <LiveTransfers key={transfers.session.generation} transfers={transfers} blocked={blocked} />
  }
  return <CapsulePopover kind="transfers" title="传输任务" icon={<Download aria-hidden />} blocked={blocked}>
    {tasks.length ? <ul className="transfer-list">{tasks.map((task) => <TransferRow key={task.id} task={task} />)}</ul> : <p>暂无传输任务</p>}
  </CapsulePopover>
}

function TransferRow({ task }: { task: TransferTask }) {
  const [action, setAction] = useState<'confirm' | 'cancelled' | null>(null)
  const [paused, setPaused] = useState<boolean | undefined>()
  const id = useId()
  const isPaused = paused ?? task.status === 'paused'
  const progress = task.status === 'completed' ? 100 : Math.max(0, Math.min(100, task.progress))
  const safeAction = useRef<HTMLButtonElement>(null)
  const cancelAction = useRef<HTMLButtonElement>(null)
  const undo = useRef<HTMLButtonElement>(null)

  function focusAfterRender(ref: typeof safeAction) {
    requestAnimationFrame(() => ref.current?.focus({ preventScroll: true }))
  }

  return <li className="transfer-row">
    <strong id={id}>{task.name}</strong>
    {action === 'cancelled' ? <div className="popover-row">
      <span role="status">已取消</span><Button ref={undo} onClick={() => { setAction(null); focusAfterRender(cancelAction) }}>撤销取消</Button>
    </div> : <>
      <progress aria-labelledby={id} max={100} value={progress} data-paused={isPaused} />
      <div className="popover-row"><span>{task.status === 'completed' ? '已完成' : isPaused ? '已暂停' : '下载中'}</span><span>{progress}%</span></div>
      {task.status !== 'completed' && <div className="transfer-actions">
        {action === 'confirm' ? <>
          <Button ref={safeAction} onClick={() => { setAction(null); focusAfterRender(cancelAction) }}>保留</Button>
          <Button variant="danger" onClick={() => { setAction('cancelled'); focusAfterRender(undo) }}>确认取消</Button>
        </> : <>
          <Button onClick={() => setPaused(!isPaused)}>{isPaused ? '继续' : '暂停'}</Button>
          <Button ref={cancelAction} onClick={() => { setAction('confirm'); focusAfterRender(safeAction) }}>取消</Button>
        </>}
      </div>}
    </>}
  </li>
}

function applyRevocation(session: MessagingSession, task: S4TransferTask, reason?: Extract<S4Result<never>, { ok: false }>['reason']) {
  if (reason === 'REASON_FILE_CLOSED') closeSource(session, task.source)
  else if (task.status === 'revoked' || reason === 'REASON_SOURCE_REVOKED' || reason === 'REASON_GRANT_REVOKED') {
    session.revokeSource(task.source.source_id)
  }
}

const formatCount = new Intl.NumberFormat('zh-CN').format

// Keep the lock for the lifetime of the workspace, including while settings are closed.
function useCacheClear(session: MessagingSession | undefined, refresh: () => void) {
  const action = useMessagingAction()
  const [notice, setNotice] = useState('')
  const [unsupported, setUnsupported] = useState(false)
  const bridge = session?.bridge as DesktopCacheBridge | undefined
  const available = typeof bridge?.clearS4TransferCache === 'function'
  function clear() {
    if (!session || !bridge?.clearS4TransferCache || unsupported) return
    void action.run(async () => {
      setNotice('')
      try {
        const result = await bridge.clearS4TransferCache!({ session_generation: session.generation })
        if (!session.acceptTransferResult(result)) return
        refresh()
        if (result.value) {
          setNotice(`已清理 ${formatCount(result.value.cleared)} 项，跳过 ${formatCount(result.value.skipped)} 项`)
        }
        if (!result.ok) throw new Error()
      } catch (error) {
        // MyGo exposes a generic call function even when the older host lacks this binding.
        if (String(error).includes('method BootstrapBridge.ClearS4TransferCache is not bound')) {
          setUnsupported(true)
          return
        }
        throw error
      }
    })
  }
  return { available, unsupported, clear, notice, busy: action.busy, error: action.error }
}

export function useTransfers(session?: MessagingSession) {
  const bridge: Partial<S4Bridge> | undefined = session?.bridge
  const [latest, setLatest] = useState<S4TransferSnapshot>()
  const revision = useRef(-1)
  useLayoutEffect(() => {
    revision.current = -1
    setLatest(undefined)
  }, [session])
  const query = useMessagingQuery(session, bridge?.getS4TransferSnapshot ? 'transfers' : undefined, async (current) => {
    const result = await (current.bridge as S4Bridge).getS4TransferSnapshot({ session_generation: current.generation })
    if (!current.acceptTransferResult(result)) return
    if (!result.ok) throw new Error()
    const snapshot = result.value
    // Forced refreshes may finish before a poll with a newer host revision.
    if (snapshot.session_generation !== current.generation || snapshot.revision <= revision.current) return
    revision.current = snapshot.revision
    setLatest(snapshot)
    for (const task of snapshot.tasks) applyRevocation(current, task, task.error?.reason)
  }, { interval: 1000, local: true })

  const editor = useTransferEditor()
  const cache = useCacheClear(session, query.refresh)
  return session && bridge?.getS4TransferSnapshot ? { session, cache, editor, latest, error: query.error, refresh: query.refresh } : undefined
}

export type Transfers = NonNullable<ReturnType<typeof useTransfers>>

function useDismissOnRemoval(dismiss: RefObject<HTMLButtonElement | null>) {
  return useCallback((controls: HTMLElement | null) => {
    if (!controls) return
    return () => {
      if (controls.contains(document.activeElement)) dismiss.current?.focus()
    }
  }, [dismiss])
}

function LiveTransfers({ transfers, blocked }: { transfers: Transfers; blocked: boolean }) {
  const dismiss = useRef<HTMLButtonElement>(null)
  const trackRetry = useDismissOnRemoval(dismiss)
  const { session, latest, error, refresh } = transfers
  const counts = latest?.capsule
  const summary = counts && `进行中 ${formatCount(counts.active)} · 已暂停 ${formatCount(counts.paused)} · 失败 ${formatCount(counts.failed)}`
  const state = error || counts?.failed ? 'core-error' : counts?.active ? 'online' : counts?.paused ? 'connecting' : undefined
  const tasks = latest?.tasks
  const policy: DesktopPolicy | undefined = latest?.policy
  return <CapsulePopover kind="transfers" title="传输任务" description={summary} blocked={blocked} dismissRef={dismiss}
    icon={<><Download aria-hidden />{state && <span className="capsule-mark" data-state={state} aria-hidden />}</>}>
    {error && <p role="alert" className="field-error">传输状态更新失败 <Button ref={trackRetry} onClick={refresh}>重新读取</Button></p>}
    <div aria-live="polite" aria-atomic="true">
      {summary && <p>{summary}</p>}
      {!tasks?.length && !error && <p>{tasks ? '暂无传输任务' : '正在读取传输任务…'}</p>}
    </div>
    {tasks?.length ? <ul className="transfer-list">{tasks.map((task) =>
      <LiveTransferRow key={JSON.stringify([task.task_id, task.source.resource_ref, task.source.source_id])}
        session={session} task={task} manualMetered={policy?.manual_metered_network} refresh={refresh} dismiss={dismiss} />)}</ul> : null}
  </CapsulePopover>
}

const pauseReasons = { user: '手动暂停', power: '使用电池', metered_network: '计费网络', cache_quota: '缓存已满' }
const stages = { authorization: '授权', transport: '传输', verification: '校验', save: '保存' }
const directions = { upload: '上传中', download: '下载中', seed: '做种中' }
const states = { queued: '排队中', paused: '已暂停', failed: '失败', revoked: '已撤权', completed: '已完成' }
const commands = { pause: '暂停', resume: '继续', retry: '重试', cancel: '确认取消' }

function LiveTransferRow({ session, task, manualMetered, refresh, dismiss }: {
  manualMetered?: boolean
  session: MessagingSession; task: S4TransferTask; refresh(): void; dismiss: RefObject<HTMLButtonElement | null>
}) {
  const id = useId()
  const action = useMessagingAction()
  const [saveState, setSaveState] = useState<'saving' | 'saved' | 'failed'>()
  const [confirm, setConfirm] = useState(false)
  const confirmCancel = useRef<HTMLButtonElement>(null)
  const cancel = useRef<HTMLButtonElement>(null)
  const keep = useRef<HTMLButtonElement>(null)
  const restoreCancel = useRef(false)
  const trackControls = useDismissOnRemoval(dismiss)
  useLayoutEffect(() => {
    if (confirm) keep.current?.focus()
    else if (restoreCancel.current) {
      restoreCancel.current = false
      cancel.current?.focus()
    }
  }, [confirm])
  const { resource_ref } = task.source
  const closed = isPrivateResource(resource_ref) && session.closedFileVersions.has(resource_ref)
  const versionStatus = <span aria-live="polite" className={closed ? undefined : 'sr-only'}>{closed && '版本已关闭'}</span>
  if (closed) return <li className="transfer-row">{versionStatus}</li>
  const revoked = task.status === 'revoked' || session.revokedSources.has(task.source.source_id)
  if (revoked) return <li className="transfer-row">{versionStatus}已撤权</li>
  const completed = task.status === 'completed'
  const percent = completed ? 100 : task.total_bytes > 0 ? Math.min(100, Math.floor(task.bytes_transferred * 100 / task.total_bytes)) : 0
  const metered = task.direction === 'download' && task.status === 'paused' && task.pause_reason === 'metered_network'
  const command = task.status === 'paused' && !metered ? 'resume' : task.status === 'failed' ? 'retry' : 'pause'
  const bridge = session.bridge as S4Bridge
  function accept(result: S4Result<unknown>) {
    if (!session.acceptTransferResult(result)) return false
    refresh()
    if (result.ok) return true
    applyRevocation(session, task, result.reason)
    throw new Error()
  }
  async function save() {
    setSaveState('saving')
    try {
      const result = await bridge.saveS4File({ session_generation: session.generation, resource_ref, source_id: task.source.source_id })
      setSaveState(accept(result) && result.ok && result.value.status === 'saved' ? 'saved' : undefined)
    } catch (error) {
      setSaveState('failed')
      throw error
    }
  }
  function submit(name: keyof typeof commands) {
    void action.run(async () => {
      setSaveState(undefined)
      const result = await bridge.setFileTaskAction({
        session_generation: session.generation, task_id: task.task_id, action: name,
      })
      if (!accept(result)) return
      if (name === 'cancel') {
        const focused = document.activeElement
        if (focused === keep.current || focused === confirmCancel.current) dismiss.current?.focus()
        setConfirm(false)
      }
    })
  }
  return <li className="transfer-row">
    {versionStatus}
    <strong id={id}>{task.filename}</strong>
    <progress aria-labelledby={id} max={100} value={percent} data-paused={task.status === 'paused'} />
    <div className="popover-row">
      <span>{task.status === 'active' ? directions[task.direction] : states[task.status]}</span>
      <span aria-live="polite" aria-atomic="true" className={task.status === 'paused' && task.pause_reason ? 'pause-reason' : 'sr-only'}>
        {task.status === 'paused' && task.pause_reason && pauseReasons[task.pause_reason]}
      </span>
      <span>{percent}%</span>
    </div>
    {metered && <p>{manualMetered ? '取消手动计费标记或关闭计费限制后自动恢复' : '切换到非计费网络或关闭计费限制后自动恢复'}</p>}
    {task.error && <p role="alert" className="field-error">{stages[task.error.stage]}失败</p>}
    {action.error && <p role="alert" className="field-error">{saveState === 'failed' ? '校验或另存失败，请重试。' : '任务操作失败，请重试。'}</p>}
    {completed && task.direction !== 'seed' && <div key="save" ref={trackControls} className="transfer-actions">
      <Button aria-disabled={action.busy} onClick={() => void action.run(save)}>校验并另存为</Button>
      <span role="status">{saveState === 'saving' ? '正在校验并另存…' : saveState === 'saved' && '已校验并保存'}</span>
    </div>}
    {!completed && <div ref={trackControls} className="transfer-actions">
      {confirm ? <>
        <Button ref={keep} disabled={action.busy} onClick={() => {
          restoreCancel.current = true
          setConfirm(false)
        }}>保留</Button>
        <Button ref={confirmCancel} variant="danger" aria-disabled={action.busy} onClick={() => submit('cancel')}>{commands.cancel}</Button>
      </> : <>
        {task.status !== 'queued' && <Button ref={trackControls} aria-disabled={action.busy} onClick={() => submit(command)}>
          {metered ? '手动暂停' : commands[command]}
        </Button>}
        <Button ref={cancel} disabled={action.busy} onClick={() => setConfirm(true)}>取消</Button>
      </>}
    </div>}
  </li>
}
