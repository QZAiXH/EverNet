import { Activity, Download, X } from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { connectionCopy } from '@evernet/shared-ts'
import type { ConnectionState, TransferTask } from '@evernet/shared-ts'
import { Button, Status, Switch } from './ui'

export const gameConnectionHint = '仅在局域网游戏内搜不到房间时开启。'

function CapsulePopover({ kind, title, description, icon, children, blocked }: {
  kind: 'status' | 'transfers'; title: string; description?: string; icon: ReactNode; children: ReactNode; blocked: boolean
}) {
  const id = useId()
  const trigger = useRef<HTMLButtonElement>(null)
  const panel = useRef<HTMLElement>(null)
  const dismiss = useRef<HTMLButtonElement>(null)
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
      if (event.target instanceof Node && !panel.current?.contains(event.target) && !trigger.current?.contains(event.target)) {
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
        if (shown) dismiss.current?.focus({ preventScroll: true })
      } : undefined}>
      <header className="capsule-popover-heading">
        <h2 id={`${id}-title`}>{title}</h2>
        <Button ref={dismiss} variant="icon" aria-label={`关闭${title}`} onClick={close}><X aria-hidden /></Button>
      </header>
      {children}
    </section>
  </>
}

export function ConnectionPopover({ connection, statusLabel = connectionCopy[connection].label, latencyMillis, checked, setChecked, blocked }: {
  connection: ConnectionState; statusLabel?: string; latencyMillis?: number; checked: boolean; setChecked(value: boolean): void; blocked: boolean
}) {
  return <CapsulePopover kind="status" title="联机状态" description={`当前状态：${statusLabel}`} blocked={blocked}
    icon={<><Activity aria-hidden /><span className="capsule-mark" data-state={connection} aria-hidden /></>}>
    <div className="popover-row"><span>当前连接</span><Status state={connection} label={statusLabel} /></div>
    {connection === 'online' && latencyMillis !== undefined && <div className="popover-row">
      <span>服务响应耗时</span><strong>{latencyMillis < 1 ? '< 1' : Math.round(latencyMillis)} ms</strong>
    </div>}
    <Switch label="允许游戏客户端联机" description={gameConnectionHint} checked={checked} onChange={setChecked}
      aria-disabled={connection !== 'online'} />
  </CapsulePopover>
}

export function TransfersPopover({ tasks, blocked }: { tasks: TransferTask[]; blocked: boolean }) {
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
