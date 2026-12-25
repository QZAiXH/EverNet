import { DiagnosticPanel } from './lifecycle'
import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent, ReactNode, Ref } from 'react'
import { connectionCopy, formatDiagnostics } from '@evernet/shared-ts'
import type { Account, BootstrapBridge, ConnectionState, Homeserver, VerificationState } from '@evernet/shared-ts'
import { writeClipboard } from './connection-banner'
import { DeviceVerification, isActiveVerification } from './device-verification'
import type { SecurityActions } from './device-verification'
import { LoginRecovery, managedServer, SecurityCredentialDialog } from './recovery'
import { Button, configurationErrorCopy, Field, MountainMark, Status, submitOnEnter } from './ui'

type AuthMode = 'login' | 'open' | 'token'
type Authenticate = (mode: AuthMode, username: string, password: string, displayName: string, token: string, homeserver: string) => Promise<void>

function WelcomeScreen({ state, title, switchTheme, children, heading }: {
  state: string; title: string; switchTheme(): void; children: ReactNode; heading?: Ref<HTMLHeadingElement>
}) {
  return <main className="welcome-stage" data-auth={state}>
    <Button className="welcome-theme" onClick={switchTheme}>切换深浅色</Button>
    <section className="welcome-card" aria-labelledby="welcome-heading">
      <div className="welcome-head">
        <div className="welcome-brand"><MountainMark /><h1 id="welcome-heading" ref={heading} tabIndex={heading ? -1 : undefined}>{title}</h1></div>
      </div>
      {children}
    </section>
  </main>
}

export function AuthScreen({ connection, invalidConfig, serverConfigInvalid, switchTheme, homeserver, sessionReady, busy,
  retry, probeRegistration, changeHomeserver, resetPassword, authenticate }: {
  connection: ConnectionState; invalidConfig: boolean; serverConfigInvalid: boolean; switchTheme(): void
  homeserver?: Homeserver; sessionReady: boolean; busy: boolean
  retry(): void; probeRegistration(homeserver: string): Promise<void>; changeHomeserver(url: string): Promise<void>
  authenticate: Authenticate
  resetPassword: BootstrapBridge['resetLoginPassword']
}) {
  const [recoveryRound, setRecoveryRound] = useState(0)
  const [signup, setSignup] = useState(false)
  const [probing, setProbing] = useState(false)
  const probePending = useRef(false)
  const attemptedTarget = useRef<string | undefined>(undefined)
  const usernameInput = useRef<HTMLInputElement>(null)
  const heading = useRef<HTMLHeadingElement>(null)
  const focusMode = useRef(false)
  const focusUsername = useRef(false)
  const retryButton = useCallback((button: HTMLButtonElement | null) => {
    if (!button) return
    return () => {
      if (document.activeElement !== button) return
      if (usernameInput.current) usernameInput.current.focus()
      else {
        focusUsername.current = true
        heading.current?.focus()
      }
    }
  }, [])
  const registerUsername = useCallback((input: HTMLInputElement | null) => {
    usernameInput.current = input
    if (input && focusUsername.current) {
      focusUsername.current = false
      if (document.activeElement === heading.current || document.activeElement === document.body) input.focus()
    }
  }, [])
  const target = homeserver?.effectiveUrl
  const mode = homeserver?.registrationMode
  const canUseService = sessionReady && !invalidConfig && !serverConfigInvalid && connection === 'online' && Boolean(target)
  const blocking = invalidConfig ? configurationErrorCopy.local :
    serverConfigInvalid ? configurationErrorCopy.server :
    connectionCopy[connection].loginError || (!sessionReady ? '暂时无法确认账号状态，请重试。' : '')

  const checkRegistration = useCallback(async () => {
    if (!target || probePending.current) return
    probePending.current = true
    setProbing(true)
    try { await probeRegistration(target) } catch {
      attemptedTarget.current = undefined
    } finally {
      probePending.current = false
      setProbing(false)
    }
  }, [probeRegistration, target])

  useEffect(() => {
    if (attemptedTarget.current !== target) attemptedTarget.current = undefined
    if (!canUseService || !signup || busy || attemptedTarget.current === target) return
    attemptedTarget.current = target
    if (mode === 'unknown') void checkRegistration()
  }, [canUseService, signup, busy, target, mode, checkRegistration])

  const allowsRegistration = mode === 'open' || mode === 'token'
  const registrationMessage = probing ? '正在检查注册方式…' :
    mode === 'disabled' ? '当前服务已关闭注册。' :
    mode === 'token' ? '当前服务需要注册令牌。' :
    mode === 'open' ? '当前服务开放注册。' : '暂时无法确认当前服务的注册方式。'

  useLayoutEffect(() => {
    if (!focusMode.current) return
    focusMode.current = false
    const target = usernameInput.current ?? heading.current
    target?.focus()
  }, [signup])

  return <WelcomeScreen state="logged-out" title={signup ? '创建 EverNet 账号' : '欢迎使用 EverNet'} switchTheme={switchTheme} heading={heading}>
    <div className="welcome-alert">
      <span role="alert" className={blocking ? 'inline-alert' : 'sr-only'}>
        <span>{blocking}</span>
        {blocking && !invalidConfig && <Button ref={retryButton} variant="link" aria-disabled={busy} onClick={retry}>重试</Button>}
      </span>
    </div>
    {signup && canUseService && <div className="welcome-actions">
      <p role="status">{registrationMessage}</p>
      {!allowsRegistration && <Button ref={retryButton} variant="link" aria-disabled={busy || probing}
        onClick={() => { if (!busy) void checkRegistration() }}>重试注册探测</Button>}
    </div>}
    {(!signup || (!invalidConfig && !serverConfigInvalid && target && allowsRegistration && !probing)) && <AuthForm
      key={JSON.stringify([target, signup, signup ? mode : 'login'])}
      mode={signup && allowsRegistration ? mode : 'login'} canSubmit={canUseService && !busy}
      homeserver={target} authenticate={authenticate} usernameInput={registerUsername} />}
    {!signup && <Button variant="link" aria-disabled={busy} onClick={(event) => {
      if (busy) return
      event.currentTarget.focus()
      usernameInput.current?.form?.reset()
      setRecoveryRound(round => round + 1)
    }}>忘记登录密码</Button>}
    {recoveryRound > 0 && <LoginRecovery key={JSON.stringify([target, recoveryRound])} resetPassword={resetPassword} busy={busy}
      managed={managedServer(target, homeserver?.defaultUrl)} guidance={homeserver?.accountRecoveryGuidance}
      onClose={() => setRecoveryRound(0)} />}
    <footer className="welcome-foot">
      <span role="status"><Status state={connection} label={invalidConfig || serverConfigInvalid ? configurationErrorCopy.label : undefined} /></span>
      <Button variant="link" disabled={busy} onClick={() => {
        attemptedTarget.current = undefined
        focusMode.current = true
        setSignup(!signup)
      }}>{signup ? '已有账号？去登录' : '创建新账号'}</Button>
    </footer>
    <DiagnosticPanel />
    <HomeserverSettings homeserver={homeserver} busy={busy || invalidConfig || !sessionReady} changeHomeserver={changeHomeserver}
      registrationMessage={signup ? '' : registrationMessage} probe={canUseService ? checkRegistration : undefined} />
  </WelcomeScreen>
}

function AuthForm({ mode, canSubmit, homeserver, authenticate, usernameInput }: {
  mode: AuthMode; canSubmit: boolean; homeserver?: string; authenticate: Authenticate; usernameInput(input: HTMLInputElement | null): void
}) {
  const [errors, setErrors] = useState<Record<string, string>>({})
  const [failure, setFailure] = useState('')
  const [pending, setPending] = useState(false)
  const formRef = useRef<HTMLFormElement>(null)
  const accountRevision = useRef(0)
  const submitting = useRef(false)
  const failureId = useId()
  const credentialDescription = mode === 'token' && failure ? failureId : undefined
  const signup = mode !== 'login'

  useLayoutEffect(() => {
    if (!credentialDescription || !formRef.current) return
    const credentials = formRef.current.querySelectorAll<HTMLInputElement>('input[type="password"]')
    Array.from(credentials).find((input) => input.name === 'token' ? !input.value.trim() : !input.value)?.focus()
  }, [credentialDescription])

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!canSubmit || !homeserver || submitting.current) return
    const form = event.currentTarget
    const data = new FormData(form)
    const username = String(data.get('username') ?? '').trim()
    const password = String(data.get('password') ?? '')
    const displayName = String(data.get('displayName') ?? '').trim() || username
    const token = String(data.get('token') ?? '').trim()
    const next: Record<string, string> = {}
    if (!username) next.username = '请输入用户名'
    if (!password) next.password = '请输入密码'
    if (mode === 'token' && !token) next.token = '请输入注册令牌'
    setErrors(next)
    setFailure('')
    const first = Object.keys(next)[0]
    if (first) {
      const input = form.elements.namedItem(first)
      requestAnimationFrame(() => { if (input instanceof HTMLInputElement) input.focus() })
      return
    }
    for (const input of form.querySelectorAll<HTMLInputElement>('input[type="password"]')) input.value = ''
    const submittedAccount = accountRevision.current
    submitting.current = true
    setPending(true)
    try {
      await authenticate(mode, username, password, displayName, token, homeserver)
    } catch {
      if (formRef.current !== form) return
      if (mode === 'token') {
        if (submittedAccount !== accountRevision.current) return
        setFailure('暂时无法创建账号，请检查填写的信息，重新输入密码和注册令牌后重试。')
      } else {
        setFailure(signup ? '暂时无法创建账号，请检查填写的信息后重试。' : '暂时无法登录，请检查填写的信息后重试。')
      }
    } finally {
      submitting.current = false
      if (formRef.current === form) setPending(false)
    }
  }

  function clearError(name: string) {
    if (name === 'username') accountRevision.current++
    setErrors((previous) => ({ ...previous, [name]: '' }))
    setFailure('')
  }

  return <form ref={formRef} aria-labelledby="welcome-heading" method="post" noValidate onSubmit={submit} onKeyDown={submitOnEnter}>
    <p id={failureId} className={failure ? 'inline-alert' : 'sr-only'} aria-live="polite">{failure}</p>
    <div data-slot="field-group">
      <Field ref={usernameInput} label="用户名" name="username" autoComplete="username" placeholder="输入你的用户名"
        required maxLength={64} autoCapitalize="none" autoCorrect="off" spellCheck={false} error={errors.username} onChange={() => clearError('username')} />
      {signup && <Field label="显示名称（选填）" name="displayName" autoComplete="name" placeholder="输入显示名称" maxLength={64} />}
      <Field label="密码" name="password" type="password" autoComplete={signup ? 'new-password' : 'current-password'}
        placeholder="输入密码" required maxLength={1024} error={errors.password}
        aria-describedby={credentialDescription} onChange={() => clearError('password')} />
      {mode === 'token' && <Field label="注册令牌" name="token" type="password" autoComplete="off" required maxLength={4096}
        autoCapitalize="none" autoCorrect="off" spellCheck={false} error={errors.token}
        aria-describedby={credentialDescription} onChange={() => clearError('token')} />}
    </div>
    <Button type="submit" variant="primary" aria-disabled={!canSubmit || pending}>
      {pending ? (signup ? '正在创建账号…' : '正在登录…') : signup ? '创建并登录' : '登录'}
    </Button>
    <span className="sr-only" aria-live="polite">{Object.values(errors).filter(Boolean).join('。')}</span>
  </form>
}

function HomeserverSettings({ homeserver, busy, changeHomeserver, registrationMessage, probe }: {
  homeserver?: Homeserver; busy: boolean; changeHomeserver(url: string): Promise<void>
  registrationMessage: string; probe?: () => Promise<void>
}) {
  const [error, setError] = useState('')
  const [feedback, setFeedback] = useState('')
  const [showProbe, setShowProbe] = useState(false)
  const input = useRef<HTMLInputElement>(null)
  const summary = useRef<HTMLElement>(null)

  async function save(url: string) {
    if (busy) return
    setError('')
    setFeedback('')
    setShowProbe(false)
    try {
      await changeHomeserver(url)
      summary.current?.focus({ preventScroll: true })
      setFeedback(url ? '已保存自选服务。' : '已清除自选服务。')
    } catch {
      setError(url ? '无法保存。请检查地址格式或稍后重试。' : '无法清除自选服务，请重试。')
    }
  }

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy || !input.current) return
    const url = input.current.value.trim()
    if (!url || !input.current.validity.valid) {
      setError('请输入完整的服务地址，例如 https://matrix.example。')
      input.current.focus()
      return
    }
    void save(url)
  }

  return <details className="homeserver-settings">
    <summary ref={summary} id="homeserver-heading">高级服务设置</summary>
    <form aria-labelledby="homeserver-heading" method="post" noValidate onSubmit={submit} onKeyDown={submitOnEnter}>
      <p className="homeserver-address">{homeserver?.customUrl ? '自选服务' : '推荐服务'} · {homeserver?.effectiveUrl || '未配置'}</p>
      <Field key={homeserver?.customUrl} ref={input} label="自选 Homeserver 地址" name="homeserverUrl"
        type="url" autoComplete="url" autoCapitalize="none" autoCorrect="off" spellCheck={false}
        defaultValue={homeserver?.customUrl} required disabled={busy} error={error} onChange={() => { setError(''); setFeedback('') }} />
      <div className="welcome-actions">
        <Button type="submit" disabled={busy}>保存自选服务</Button>
        {probe && <Button variant="link" aria-disabled={busy} onClick={() => {
          if (busy) return
          setError('')
          setFeedback('')
          setShowProbe(true)
          void probe()
        }}>重试服务探测</Button>}
        {homeserver?.customUrl && <Button variant="link" disabled={busy} onClick={() => void save('')}>使用推荐服务</Button>}
      </div>
      <p className={showProbe && registrationMessage ? 'session-feedback' : 'sr-only'} role="status">
        {error || feedback || (showProbe ? registrationMessage : '')}
      </p>
    </form>
  </details>
}

export function SessionGate(props: { switchTheme(): void } | {
  switchTheme(): void; account: Account; security: SecurityActions; flow?: VerificationState | null; signOut(): Promise<void>
}) {
  const [feedback, setFeedback] = useState('')
  const [signingOut, setSigningOut] = useState(false)
  const [dialog, setDialog] = useState<'recover' | 'reset' | null>(null)
  if (!('account' in props)) {
    return <WelcomeScreen state="restoring" title="正在恢复账号" switchTheme={props.switchTheme}>
      <p role="status"><Status state="connecting" label="正在确认本机的账号和设备状态…" /></p>
    </WelcomeScreen>
  }
  const { account, security, flow, signOut, switchTheme } = props
  const { bridge, busy, run } = security
  return <WelcomeScreen state="verification-required" title="需要验证此设备" switchTheme={switchTheme}>
    <p className="homeserver-address">{account.mxid} · {account.deviceId}</p>
    <p>验证后即可打开工作区。新设备需重新申请私有文件和联机授权。</p>
    <DeviceVerification flow={flow} security={security} surface="gate" />
    {!isActiveVerification(flow) && <div className="security-actions">
      <Button disabled={busy} onClick={(event) => { event.currentTarget.focus(); setDialog('recover') }}>用恢复密钥恢复聊天记录</Button>
      <Button disabled={busy} variant="link" onClick={(event) => { event.currentTarget.focus(); setDialog('reset') }}>忘记全部密钥并重置身份</Button>
    </div>}
    <div className="welcome-actions">
      <Button variant="danger" disabled={busy} onClick={async () => {
        setFeedback('')
        setSigningOut(true)
        try { await signOut() } catch { setFeedback('暂时无法退出，请重试。') } finally { setSigningOut(false) }
      }}>{signingOut ? '正在退出登录…' : '退出登录'}</Button>
      <Button onClick={async () => {
        try {
          await writeClipboard(bridge.getSanitizedDiagnostics().then(formatDiagnostics))
          setFeedback('已复制诊断。')
        } catch { setFeedback('复制失败，请重试。') }
      }}>复制诊断</Button>
    </div>
    <p className={feedback ? 'session-feedback' : 'sr-only'} role="status">{feedback}</p>
    {dialog === 'recover' && <SecurityCredentialDialog action="recover" title="用恢复密钥恢复聊天记录" submitLabel="验证恢复密钥"
      description="请输入之前保存的恢复密钥，验证这台设备并恢复已备份的聊天记录。"
      failureCopy="无法用这把密钥恢复，请检查完整密钥后重试。" onClose={() => setDialog(null)}
      onSubmit={async (value) => {
        await run(() => bridge.recoverWithKey(value))
        setFeedback('已提交恢复密钥，正在等待设备状态更新。')
      }} />}
    {dialog === 'reset' && <SecurityCredentialDialog action="reset" title="重置加密身份" continueLabel="继续重置"
      submitLabel="确认重置加密身份"
      description="重置会使旧密钥和备份失效，旧聊天记录将无法解密。联机和文件访问将暂时冻结，需联系管理员核对指纹。"
      failureCopy="无法重置加密身份，请检查登录密码后重试。" onClose={() => setDialog(null)}
      onSubmit={async (value) => {
        await run(() => bridge.resetCryptoIdentity(value))
        setFeedback('已提交加密身份重置，正在等待设备状态更新。')
      }} />}
  </WelcomeScreen>
}
