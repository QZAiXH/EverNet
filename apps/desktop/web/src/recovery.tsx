import { useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent, ReactNode, Ref, RefObject } from 'react'
import { strongLoginPassword } from '@evernet/shared-ts'
import { LoaderCircle } from 'lucide-react'
import type { BootstrapBridge } from '@evernet/shared-ts'
import { devicePasswordRequired, loginRecoveryReason } from './bridge'
import { Button, Dialog, Field, submitOnEnter } from './ui'
import type { SecurityActions } from './device-verification'

export type RecoveryKeyMode = 'setup' | 'rotate'

function useSensitiveField<T extends HTMLInputElement | HTMLTextAreaElement>(step: string | boolean) {
  const field = useRef<T>(null)
  useLayoutEffect(() => {
    const input = field.current
    return () => {
      if (input) input.value = ''
    }
  }, [step])
  return field
}

export function RecoveryKeyDialog({ mode, security, verifySession, lock, onClose }: {
  mode: RecoveryKeyMode; security: SecurityActions; verifySession(): Promise<boolean>
  lock: RefObject<boolean>; onClose(): void
}) {
  const rotating = mode === 'rotate'
  const title = rotating ? '更换恢复密钥' : '设置恢复密钥'
  const body = useRef<HTMLDivElement>(null)
  const issuedThisRound = useRef(false)
  const pending = useRef({ ticket: '', key: '' })
  const [phase, setPhase] = useState<'confirm' | 'pending' | 'shown' | 'unavailable'>('confirm')
  const [key, setKey] = useState('')
  const [error, setError] = useState('')
  const finish = useRef<HTMLButtonElement>(null)
  const keyField = useSensitiveField<HTMLTextAreaElement>(phase)

  useLayoutEffect(() => {
    if (phase === 'shown') keyField.current?.focus()
    if (phase === 'unavailable') finish.current?.focus()
  }, [phase])

  useLayoutEffect(() => () => { pending.current = { ticket: '', key: '' } }, [])

  function close() {
    pending.current = { ticket: '', key: '' }
    setKey('')
    onClose()
  }

  async function generate() {
    const isOpen = () => body.current?.closest('dialog')?.open === true
    if (!isOpen() || security.busy || lock.current || issuedThisRound.current) return
    lock.current = true
    setPhase('pending')
    setError('')
    try {
      if (!await verifySession()) throw new Error('当前设备状态无法确认')
      if (!isOpen()) return
      {
        const ticket = await (rotating ? security.bridge.resetRecoveryKey() : security.bridge.setupRecoveryKey())
        issuedThisRound.current = true
        if (!isOpen()) return
        pending.current.ticket = ticket.revealToken
      }
      if (!await verifySession()) throw new Error('当前设备状态无法确认')
      if (!isOpen()) return
      {
        const claim = security.bridge.claimOneTimeRecoveryKey(pending.current.ticket)
        pending.current.ticket = ''
        const received = await claim
        if (!isOpen()) return
        pending.current.key = received
      }
      if (!await verifySession()) throw new Error('当前设备状态无法确认')
      if (!isOpen()) return
      if (!pending.current.key) throw new Error('Missing recovery key')
      setKey(pending.current.key)
      setPhase('shown')
    } catch {
      if (isOpen()) {
        setError(issuedThisRound.current ? '无法显示本次密钥。关闭后可在安全与设备中更换。' : '无法生成恢复密钥，请重试。')
        setPhase(issuedThisRound.current ? 'unavailable' : 'confirm')
      }
    } finally {
      pending.current = { ticket: '', key: '' }
      lock.current = false
    }
  }

  return <Dialog title={title} onClose={close} className="security-dialog">
    <div className="security-dialog-body" ref={body} data-recovery-key-step={phase}>
      {phase === 'shown' ? <>
        <p>请把密钥保存在你能安全取用的地方。关闭后，这把密钥将无法再次查看。</p>
        <textarea ref={keyField} className="recovery-key-value" data-recovery-key-value aria-label="本次恢复密钥"
          value={key} readOnly rows={3} spellCheck={false} onFocus={(event) => event.currentTarget.select()} />
        <div className="security-actions"><Button variant="primary" onClick={close}>我已保存</Button></div>
      </> : phase === 'unavailable' ? <div className="security-actions">
        <Button ref={finish} onClick={close}>关闭</Button>
      </div> : <>
        <p>{rotating ? '旧密钥将立即失效，新密钥只显示一次。更换不会影响其他已验证设备和现有联机、文件权限。' : '这把密钥可在新设备上恢复加密身份和已备份的消息。它只显示一次。'}</p>
        <div className="security-actions">
          <Button data-initial-focus onClick={close}>取消</Button>
          <Button variant="primary" aria-disabled={phase === 'pending' || security.busy} onClick={() => void generate()}>
            {rotating ? '确认更换' : '生成恢复密钥'}
          </Button>
        </div>
      </>}
      <p className={phase === 'pending' ? 'dialog-note' : 'sr-only'} role="status">{phase === 'pending' ? '正在生成恢复密钥…' : ''}</p>
      <p className={error ? 'field-error' : 'sr-only'} role="alert">{error}</p>
    </div>
  </Dialog>
}

type RecoveryCode = ReturnType<typeof loginRecoveryReason>
  | 'DEVICE_SIGN_OUT_FAILED' | 'DEVICE_SIGN_OUT_PENDING' | 'DEVICE_PASSWORD_REQUIRED'

export function RecoveryDetail({ code, summaryRef }: { code: RecoveryCode; summaryRef?: Ref<HTMLElement> }) {
  return <details key={code}><summary ref={summaryRef}>查看详情</summary><code>{code}</code></details>
}

export function SecurityCredentialDialog({ action, passwordChallenge, title, description, continueLabel, submitLabel, failureCopy, onSubmit, onClose }: {
  action: 'recover' | 'reset' | 'delete'; passwordChallenge?: boolean; title: string; description: ReactNode; continueLabel?: string
  submitLabel: string; failureCopy: string; onSubmit(value: string): Promise<void>; onClose(): void
}) {
  const [confirmed, setConfirmed] = useState(!continueLabel)
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const [detail, setDetail] = useState<RecoveryCode | undefined>(passwordChallenge ? 'DEVICE_PASSWORD_REQUIRED' : undefined)
  const field = useSensitiveField<HTMLInputElement>(confirmed)
  const locked = useRef(false)
  const recovery = action === 'recover'
  const label = recovery ? '恢复密钥' : '登录密码'

  useLayoutEffect(() => {
    if (confirmed) field.current?.focus()
  }, [confirmed, error])

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const input = field.current
    if (locked.current || !input) return
    const value = recovery ? input.value.trim() : input.value
    if (!value) {
      setError(`请输入${label}`)
      input.focus()
      return
    }
    locked.current = true
    input.value = ''
    setDetail(undefined)
    setPending(true)
    setError('')
    try {
      await onSubmit(value)
      if (input.closest('dialog')?.open) onClose()
    } catch (cause) {
      if (input.closest('dialog')?.open) {
        setError(failureCopy)
        if (action === 'delete') {
          setDetail(devicePasswordRequired(cause) ? 'DEVICE_PASSWORD_REQUIRED'
            : passwordChallenge ? 'DEVICE_SIGN_OUT_PENDING' : 'DEVICE_SIGN_OUT_FAILED')
        }
      }
    } finally {
      locked.current = false
      setPending(false)
    }
  }

  return <Dialog title={title} onClose={onClose} className="security-dialog">
    <div className="security-dialog-body">
      <p>{description}</p>
      {confirmed ? <form data-security-form={action} data-slot="field-group" noValidate onKeyDown={submitOnEnter} onSubmit={submit}>
        <Field ref={field} data-initial-focus label={label} name={recovery ? 'recoveryKey' : 'password'} type="password"
          autoComplete={recovery ? 'off' : 'current-password'} spellCheck={false} autoCapitalize="none" autoCorrect="off"
          required readOnly={pending} error={error} announceError onInput={() => setError('')} />
        {detail && <RecoveryDetail code={detail} />}
        <div className="security-actions">
          <Button onClick={onClose}>取消</Button>
          <Button type="submit" variant={recovery ? 'primary' : 'danger'} aria-disabled={pending}>{submitLabel}</Button>
        </div>
      </form> : <div className="security-actions">
        <Button data-initial-focus onClick={onClose}>取消</Button>
        <Button variant="danger" onClick={() => setConfirmed(true)}>{continueLabel}</Button>
      </div>}
      <p className={pending ? 'dialog-note' : 'sr-only'} role="status">{pending ? '正在处理…' : ''}</p>
    </div>
  </Dialog>
}

export function managedServer(url?: string, defaultUrl?: string) {
  if (!url || !defaultUrl || !/^https?:\/\/[^/?#@\s]+(\/[^?#\s]*)?$/i.test(url)) return false
  const normalize = (value: string) => value.replace(/^(https?:\/\/[^/]+)/i, host => host.toLowerCase()).replace(/\/$/, '')
  return normalize(url) === normalize(defaultUrl)
}

type RecoveryTarget = 'mxid' | 'token' | 'password' | 'form'

export function LoginRecovery({ resetPassword, managed, guidance, busy, onClose }: {
  resetPassword: BootstrapBridge['resetLoginPassword']; managed: boolean; guidance?: string; busy: boolean; onClose(): void
}) {
  const technical = guidance && (
    /AccountKeyPin|cross-signing|RevokeDevice|UIAA|Matrix|TUN|Permit|PoP|fail-closed/i.test(guidance) ||
    /Revocation\s+Tombstone|StatusNotifierWatcher|systemd-resolved|[A-Z]+(?:_[A-Z0-9]+)+/i.test(guidance)
  )
  const [done, setDone] = useState(false)
  const [failure, setFailure] = useState<{ field: RecoveryTarget; message: string; code?: RecoveryCode }>()
  const formError = failure?.field === 'form' ? failure : undefined
  const form = useRef<HTMLFormElement>(null)
  const finish = useRef<HTMLButtonElement>(null)
  const submitting = useRef(false)

  useLayoutEffect(() => {
    const element = form.current
    return () => element?.reset()
  }, [managed])

  useLayoutEffect(() => {
    if (done && document.activeElement === document.body) finish.current?.focus()
  }, [done])

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy || submitting.current) return
    const element = event.currentTarget
    const data = new FormData(element)
    const mxid = String(data.get('mxid')).trim()
    const recoveryToken = String(data.get('token')).trim()
    const newPassword = String(data.get('password'))
    const focusAtSubmit = document.activeElement
    function fail(field: RecoveryTarget, message: string, code?: RecoveryCode) {
      setFailure({ field, message, code })
      if (field === 'form' || document.activeElement !== focusAtSubmit) return
      const input = element.elements.namedItem(field)
      if (input instanceof HTMLInputElement) input.focus()
    }
    if (!/^@[^:\s]+:\S+$/.test(mxid)) return fail('mxid', '请输入完整账号，例如 @小明:example.org。')
    if (!recoveryToken) return fail('token', '请输入管理员提供的登录恢复口令。')
    if (!strongLoginPassword(newPassword)) {
      return fail('password', '去掉首尾空格后至少需要 12 个字符，包含字母和数字或符号。总长度上限为 72 字节。')
    }
    submitting.current = true
    setFailure(undefined)
    for (const input of element.querySelectorAll<HTMLInputElement>('input[type=password]')) input.value = ''
    try {
      await resetPassword(mxid, recoveryToken, newPassword, data.has('signOut'))
      if (form.current === element) setDone(true)
    } catch (error) {
      if (form.current !== element) return
      const code = loginRecoveryReason(error)
      switch (code) {
        case 'REASON_LOGIN_RECOVERY_INVALID':
          return fail('token', '账号或口令有误，口令也可能已过期或使用过。请核对后重试或联系管理员重新获取。', code)
        case 'REASON_INVALID_REQUEST':
          return fail('form', '重设信息不符合要求。请核对账号和新密码后重试。', code)
        case 'REASON_RATE_LIMITED':
          return fail('form', '重设次数过多，请稍后再试。', code)
        default:
          return fail('form', '暂时无法确认密码是否已重设。请尝试用新密码登录或联系管理员。', code)
      }
    } finally {
      submitting.current = false
    }
  }

  return <Dialog title="忘记登录密码" onClose={onClose} className="security-dialog">
    <div className="security-dialog-body">
      {done ? <p role="status">登录密码已重设，请用新密码登录。</p> : !managed ?
        <p>请联系当前服务器的管理员找回密码。使用推荐服务的账号可在高级服务设置中切回推荐服务。</p> : <>
        <p>{guidance && !technical ? guidance : '请联系管理员获取一次性登录恢复口令。'}</p>
        {technical && <details><summary>查看详情</summary><p>{guidance}</p></details>}
        <p>重设登录密码不会恢复聊天历史和加密身份。</p>
        <form ref={form} data-slot="field-group" onSubmit={submit} onKeyDown={submitOnEnter} noValidate
          onInput={event => {
            if (event.target instanceof HTMLInputElement && (formError || event.target.name === failure?.field)) {
              setFailure(undefined)
            }
          }}>
          <Field data-initial-focus name="mxid" label="完整账号" autoComplete="username" placeholder="@小明:example.org…"
            spellCheck={false} autoCapitalize="none" autoCorrect="off"
            required readOnly={busy} announceError error={failure?.field === 'mxid' ? failure.message : ''} />
          <Field name="token" spellCheck={false} autoCapitalize="none" autoCorrect="off" label="登录恢复口令" type="password" autoComplete="off" required readOnly={busy}
            announceError error={failure?.field === 'token' ? failure.message : ''} />
          {failure?.field === 'token' && failure.code && <RecoveryDetail code={failure.code} />}
          <Field name="password" label="新登录密码" type="password" autoComplete="new-password" required readOnly={busy}
            announceError error={failure?.field === 'password' ? failure.message : ''} />
          <label>
            <input type="checkbox" name="signOut" aria-disabled={busy}
              onClick={event => { if (busy) event.preventDefault() }} /> 同时退出其他设备（如怀疑密码泄露）
          </label>
          <p className="dialog-note">默认保留其他已验证设备。勾选后会先撤销联机和文件权限，再退出聊天。</p>
          <span role="status" className="sr-only">{busy ? '正在重设密码…' : ''}</span>
          <span role="alert" className={formError ? 'field-error' : 'sr-only'}>{formError?.message}</span>
          {formError?.code && <RecoveryDetail code={formError.code} />}
          <Button type="submit" variant="primary" aria-disabled={busy}>
            {busy && <LoaderCircle aria-hidden size={16} className="motion-safe:animate-spin" />}
            {busy ? '正在重设密码…' : '重设登录密码'}
          </Button>
        </form>
      </>}
      <Button ref={finish} onClick={onClose}>返回登录</Button>
    </div>
  </Dialog>
}
