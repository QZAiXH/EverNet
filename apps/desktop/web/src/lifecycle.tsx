import { createContext, useCallback, useContext, useLayoutEffect, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { diagnosticReason } from '@evernet/shared-ts'
import type { DesktopHost, HostState } from '@evernet/shared-ts'
import { Button, Dialog, Switch } from './ui'
import { writeClipboard } from './connection-banner'

type Desktop = { host: DesktopHost; state?: HostState; generation: number; refresh(): Promise<void> }
const DesktopContext = createContext<Desktop | undefined>(undefined)

export function Lifecycle({ host, generation, children, signOut }: {
  host?: DesktopHost; generation: number; children: ReactNode; signOut(): Promise<void>
}) {
  const [current, setCurrent] = useState<{ host: DesktopHost; state: HostState }>()
  const sequence = useRef(0)
  const refresh = useCallback(async () => {
    if (!host) return
    const request = ++sequence.current
    try {
      const state = await host.getHostState()
      if (state && request === sequence.current) setCurrent({ host, state })
    } catch { /* Polling recovers missed native events and startup races. */ }
  }, [host])
  useLayoutEffect(() => {
    if (!host) return
    const off = host.onHostState(refresh)
    void refresh()
    const timer = setInterval(refresh, 1000)
    return () => { sequence.current++; off?.(); clearInterval(timer) }
  }, [host, refresh])
  const state = current && current.host === host ? current.state : undefined
  const value = host && { host, state, generation, refresh }
  const mode = state?.draining ? 'drain' : state?.confirmation ? 'quit'
    : state?.keyring === 'awaiting_unlock' || state?.keyring === 'probing_keyring' ? 'locked' : undefined
  return <DesktopContext.Provider value={value}>
    {children}
    {value && mode && state && <HostDialog key={state.confirmation || mode}
      desktop={value} state={state} mode={mode} signOut={signOut} />}
  </DesktopContext.Provider>
}

function HostDialog({ desktop: { host, refresh }, state, mode, signOut }: {
  desktop: Desktop; state: HostState; mode: 'drain' | 'quit' | 'locked'; signOut(): Promise<void>
}) {
  const [pending, setPending] = useState(false)
  const [failed, setFailed] = useState(false)
  const [logout, setLogout] = useState(false)
  const cancelLogout = useRef<HTMLButtonElement>(null)
  useLayoutEffect(() => {
    if (logout) cancelLogout.current?.focus()
  }, [logout])
  const busy = pending || state.keyring === 'probing_keyring' && mode === 'locked'
  async function run(action: () => Promise<unknown>) {
    if (busy) return
    setPending(true)
    setFailed(false)
    try {
      if (await action() === false) setFailed(true)
    } catch { setFailed(true) }
    finally { await refresh(); setPending(false) }
  }
  const resolve = (accept: boolean) => run(() => host.resolveQuit(state.confirmation, accept))
  const impact = [state.transfers && '暂停文件传输', state.services && '停止对外服务', state.systemMesh && '关闭系统组网'].filter(Boolean)
  if (mode === 'drain') return <Dialog title="正在退出" persistent onClose={() => {}}>
    <div className="lifecycle-body" role="status" tabIndex={-1} data-initial-focus="">
      正在保存进度并断开连接，请稍候。
      <progress aria-label="正在退出" />
    </div>
  </Dialog>
  return <Dialog title={mode === 'quit' ? '退出 EverNet？' : '等待解锁'} persistent onClose={() => {}}>
    <div className="lifecycle-body" onKeyDown={event => {
      if (event.key !== 'Escape') return
      // A fast host reply can remove this modal before native Escape dismissal.
      event.preventDefault()
      event.stopPropagation()
      if (mode === 'quit') void resolve(false)
      else setLogout(false)
    }}>
      {mode === 'quit' ? <>
        <p>退出将{impact.join('、')}。要继续吗？</p>
        <div className="flex flex-wrap gap-2">
          <Button data-initial-focus="" aria-disabled={busy} onClick={() => resolve(false)}>取消</Button>
          <Button variant="danger" aria-disabled={busy} onClick={() => resolve(true)}>确认退出</Button>
        </div>
      </> : logout ? <>
        <p>确认退出当前会话？</p>
        <div className="flex flex-wrap gap-2">
          <Button ref={cancelLogout} onClick={() => setLogout(false)}>取消</Button>
          <Button variant="danger" aria-disabled={busy} onClick={() => run(signOut)}>确认退出登录</Button>
        </div>
      </> : <>
        <p>电脑已锁定，解锁后会自动恢复连接。</p>
        <div className="flex flex-wrap gap-2">
          <Button variant="primary" data-initial-focus="" aria-disabled={busy}
            onClick={() => run(() => host.retryUnlock())}>{busy ? '正在恢复连接…' : '我已解锁，立即重试'}</Button>
          <Button onClick={() => setLogout(true)}>退出登录</Button>
        </div>
        <details><summary>查看详情</summary><code>{state.keyring === 'probing_keyring' ? 'probing_keyring' : 'KEYRING_LOCKED'}</code></details>
      </>}
      {failed && <p role="alert">操作未完成，请重试。</p>}
    </div>
  </Dialog>
}

export function DiagnosticPanel({ settings = false }: { settings?: boolean }) {
  const desktop = useContext(DesktopContext)
  if (!desktop) return null
  return <Diagnostics key={desktop.generation} desktop={desktop} settings={settings} />
}

function Diagnostics({ desktop: { state, host, generation, refresh }, settings }: { desktop: Desktop; settings: boolean }) {
  const [open, setOpen] = useState(false)
  const [busy, setBusy] = useState(false)
  const [notice, setNotice] = useState('')
  const [detail, setDetail] = useState('')
  const authenticated = settings && generation > 0
  const scoped = state?.diagnosticGeneration === generation
  const [report, setReport] = useState<string>()
  const id = report ?? (scoped ? state?.crashReport : '')
  const scope = { session_generation: generation }
  async function change(action: () => Promise<boolean>) {
    if (busy) return
    setBusy(true)
    setNotice('')
    try {
      if (!await action()) setNotice('设置未保存，请重试。')
      await refresh()
    } catch { setNotice('设置未保存，请重试。') }
    finally { setBusy(false) }
  }
  async function send(upload: boolean) {
    if (busy) return
    setBusy(true)
    setDetail('')
    if (upload) setReport('')
    setNotice(upload ? '正在上传…' : '正在导出…')
    function failure(reason = '') {
      setDetail(diagnosticReason(reason, upload ? 'upload_failed' : 'export_failed'))
      setNotice(upload ? '上传失败，请检查连接后重试。' : '导出失败，请换个保存位置重试。')
    }
    try {
      const result = await (upload ? host.uploadDiagnosticBundle(scope) : host.exportDiagnosticBundle(scope))
      if (!result.ok) {
        if (result.reason === 'cancelled') return setNotice('已取消导出。')
        if (result.reason === 'REASON_RATE_LIMITED') {
          setDetail('REASON_RATE_LIMITED')
          return setNotice('上传次数过多，请稍后再试。')
        }
        return failure(result.reason)
      }
      if (upload) {
        if (!result.value || !/^[A-Za-z0-9_-]{1,32}$/.test(result.value)) return failure()
        setReport(result.value)
      }
      setNotice(upload ? '上传成功，请把编号告诉支持人员。' : '诊断包已保存。')
    } catch {
      failure()
    } finally { setBusy(false) }
  }
  return <>
    {settings && state && <>
      <Switch label="关闭窗口时保持后台运行" checked={!state.quitOnClose} aria-disabled={busy}
        description={state.trayUnavailable && !state.quitOnClose ? '当前没有系统托盘，关闭窗口会最小化。可从任务栏重新打开。' : undefined}
        onChange={enabled => change(() => host.setQuitOnClose(!enabled))} />
      {authenticated && scoped && <Switch label="崩溃后自动上传脱敏诊断" checked={state.autoUpload}
        description="下次登录时发送运行状态和脱敏记录，不含聊天内容、文件名、密码和密钥。"
        aria-disabled={busy} onChange={enabled => change(() => host.setCrashUpload(scope, enabled))} />}
    </>}
    <Button variant="link" onClick={() => { setOpen(true); setNotice(''); setDetail('') }}>诊断与帮助</Button>
    {settings && <p className={open || !notice ? 'sr-only' : undefined} role="status">{open ? '' : notice}</p>}
    {open && <Dialog title="诊断与帮助" onClose={() => setOpen(false)}>
      <div className="lifecycle-body">
        <p>诊断包包含运行状态，以及应用、聊天、联机和系统组网的脱敏记录。</p>
        <strong>不含聊天内容、文件名、密码和密钥。</strong>
        <div className="flex flex-wrap gap-2">
          <Button data-initial-focus="" aria-disabled={busy} onClick={() => send(false)}>导出诊断包</Button>
          {authenticated && <Button aria-disabled={busy} onClick={() => send(true)}>上传诊断包</Button>}
        </div>
        <p role="status">{notice}</p>
        {detail && <details><summary>查看详情</summary><code>{detail}</code></details>}
        {authenticated && id && <div>诊断编号：<code>{id}</code>
          <Button variant="link" onClick={async () => {
            try { await writeClipboard(Promise.resolve(id)); setNotice('已复制编号。') }
            catch { setNotice('复制失败，请手动复制编号。') }
          }}>复制编号</Button>
        </div>}
      </div>
    </Dialog>}
  </>
}
