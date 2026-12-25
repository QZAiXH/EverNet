import { useId, useLayoutEffect, useRef, useState } from 'react'
import type { RefObject } from 'react'
import type { BootstrapBridge, VerificationState } from '@evernet/shared-ts'
import { Button } from './ui'

export interface SecurityActions {
  bridge: BootstrapBridge
  busy: boolean
  canSignOutDevices: boolean
  pendingSignOuts: string[]
  pendingIdentityReset?: boolean
  devicesRevision?: number
  run(operation: () => Promise<unknown>, watchedFlow?: string): Promise<void>
}

const stageCopy: Record<string, string> = {
  created: '等待另一台设备接受验证请求。',
  requested: '另一台设备发来验证请求。请先确认请求来自你的设备。',
  ready: '请求已接受。请在发起请求的设备上开始比对。',
  started: '正在交换比对信息…',
  keys_exchanged: '请比对两台设备上显示的表情或数字。',
  confirmed: '已确认。正在等待另一台设备和服务完成验证…',
  done: '设备比对已完成。',
  cancelled: '验证已取消或过期。可以发起新的验证。',
  error: '验证中断。可以重新发起验证。',
}

export function isActiveVerification(flow?: VerificationState | null) {
  switch (flow?.stage) {
    case 'created': case 'requested': case 'ready': case 'started': case 'keys_exchanged': case 'confirmed': return true
    default: return false
  }
}

export function DeviceVerification({ flow, security, surface, returnFocus }: {
  flow?: VerificationState | null; security: SecurityActions; surface: 'gate' | 'workspace'
  returnFocus?: RefObject<HTMLElement | null>
}) {
  const { bridge, run, busy } = security
  const [dismissed, setDismissed] = useState<string>()
  const [failure, setFailure] = useState<{ flowId?: string; stage?: string; text: string }>()
  const [mismatch, setMismatch] = useState<string>()
  const [pending, setPending] = useState<string>()
  const locked = useRef<{ key: string } | undefined>(undefined)
  const focused = useRef<HTMLElement>(null)
  const status = useRef<HTMLParagraphElement>(null)
  const heading = useId()
  const flowId = flow?.flowId
  const stage = flow?.stage
  const active = isActiveVerification(flow)
  const flowKey = JSON.stringify([flowId, active])
  const error = failure?.flowId === flowId && failure?.stage === stage ? failure?.text : undefined

  useLayoutEffect(() => {
    if (!focused.current || focused.current.isConnected) return
    focused.current = null
    if (document.activeElement === document.body) (status.current ?? returnFocus?.current)?.focus()
  })

  async function act(operation: () => Promise<unknown>, failureCopy: string, isMismatch = false) {
    if (locked.current?.key === flowKey || busy) return
    const request = { key: flowKey }
    locked.current = request
    setPending(flowKey)
    setFailure(undefined)
    try {
      await run(operation, active ? flowId : undefined)
      if (locked.current === request && isMismatch) setMismatch(flowId)
    } catch {
      if (locked.current === request) setFailure({ flowId, stage, text: failureCopy })
    } finally {
      if (locked.current === request) {
        locked.current = undefined
        setPending(undefined)
      }
    }
  }

  if (surface === 'workspace' && (!flow || (!active && dismissed === flowId))) return null
  const emojis = flow?.emojis ?? []
  const decimals = flow?.decimals ?? []
  const comparing = stage === 'keys_exchanged' && (emojis.length > 0 || decimals.length > 0)
  const working = pending === flowKey
  const disabled = busy || working
  let message = stage ? stageCopy[stage] ?? stageCopy.error : '请在同一账号下打开另一台已验证设备。'
  if (stage === 'done' && surface === 'gate') message = '此设备仍需验证。可以重新发起验证。'
  if (stage === 'keys_exchanged' && !comparing) message = '没有收到可比对的表情或数字，请取消后重试。'
  if (stage === 'cancelled' && mismatch === flowId) message = '已因比对结果不一致而取消验证。'
  const request = () => void act(bridge.requestSelfVerification, '暂时无法发送请求。确认另一台设备在线后重试。')
  const failedStep = '暂时无法完成这一步，请重试。请求过期时需要重新发起。'

  return <section className={surface === 'workspace' ? 'security-notice' : 'security-steps'} aria-labelledby={heading}
    data-verification-stage={stage ?? 'idle'}>
    <h2 id={heading}>用另一台设备验证</h2>
    <p ref={status} tabIndex={-1} role="status">{working ? '正在提交验证操作…' : message}</p>
    {comparing && <div className="sas-values">
      {emojis.length > 0 && <ol className="sas-emojis" aria-label="比对表情">
        {emojis.map(({ symbol, description }, index) => <li key={index}>
          <span aria-hidden="true">{symbol}</span><span lang="en">{description}</span>
        </li>)}
      </ol>}
      {decimals.length > 0 && <ol className="sas-decimals" aria-label="比对数字">
        {decimals.map((number, index) => <li key={index}>{number}</li>)}
      </ol>}
    </div>}
    <div className="security-actions" onFocusCapture={(event) => { focused.current = event.target }}
      onBlurCapture={(event) => { if (event.relatedTarget) focused.current = null }}>
      {surface === 'gate' && !active &&
        <Button variant="primary" aria-disabled={disabled} onClick={request}>{flow ? '重新发起验证' : '用另一台已验证设备验证'}</Button>}
      {flowId && stage === 'requested' && <Button variant="primary" aria-disabled={disabled}
        onClick={() => void act(() => bridge.acceptVerification(flowId), failedStep)}>接受验证</Button>}
      {flowId && stage === 'ready' && flow?.initiatedHere === true && <Button variant="primary" aria-disabled={disabled}
        onClick={() => void act(() => bridge.startSasVerification(flowId), failedStep)}>开始比对</Button>}
      {flowId && comparing && <>
        <Button variant="primary" aria-disabled={disabled}
          onClick={() => void act(() => bridge.confirmSasVerification(flowId), failedStep)}>比对一致</Button>
        <Button aria-disabled={disabled}
          onClick={() => void act(() => bridge.mismatchSasVerification(flowId), failedStep, true)}>不匹配</Button>
      </>}
      {flowId && active && <Button aria-disabled={disabled}
        onClick={() => void act(() => bridge.cancelVerification(flowId), '暂时无法取消，请重试。')}>取消验证</Button>}
      {surface === 'workspace' && !active &&
        <Button variant="ghost" onClick={() => {
          returnFocus?.current?.focus()
          setDismissed(flowId)
        }}>关闭验证提示</Button>}
    </div>
    <p className={error ? 'field-error' : 'sr-only'} role="alert">{error}</p>
  </section>
}
