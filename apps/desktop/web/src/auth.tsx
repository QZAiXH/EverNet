import { useCallback, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { connectionCopy } from '@evernet/shared-ts'
import type { Account, BootstrapBridge, ConnectionState } from '@evernet/shared-ts'
import { Button, configurationErrorCopy, Field, MountainMark, Status, submitOnEnter } from './ui'

export function AuthScreen({ connection, invalidConfig, serverConfigInvalid, switchTheme, bridge, retry, onAuthenticated }: {
  connection: ConnectionState; invalidConfig: boolean; serverConfigInvalid: boolean; switchTheme(): void; bridge: BootstrapBridge
  retry(): void; onAuthenticated(account: Account): void
}) {
  const [mode, setMode] = useState<'login' | 'signup'>('login')
  const [errors, setErrors] = useState<Record<string, string>>({})
  const [failure, setFailure] = useState('')
  const [pending, setPending] = useState(false)
  const submitting = useRef(false)
  const usernameInput = useRef<HTMLInputElement>(null)
  const retryButton = useCallback((button: HTMLButtonElement | null) => {
    if (!button) return
    return () => {
      if (document.activeElement === button) usernameInput.current?.focus({ preventScroll: true })
    }
  }, [])
  const signup = mode === 'signup'
  const canSubmit = !invalidConfig && !serverConfigInvalid && connection === 'online'
  const blocking = invalidConfig ? configurationErrorCopy.local :
    serverConfigInvalid ? configurationErrorCopy.server : connectionCopy[connection].loginError

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!canSubmit || submitting.current) return
    const form = event.currentTarget
    const data = new FormData(form)
    const username = String(data.get('username') ?? '').trim()
    const password = String(data.get('password') ?? '')
    const displayName = String(data.get('displayName') ?? '').trim() || username
    const next: Record<string, string> = {}
    if (!username) next.username = '请输入用户名'
    if (!password) next.password = '请输入密码'
    setErrors(next)
    setFailure('')
    const first = Object.keys(next)[0]
    if (first) {
      const input = form.elements.namedItem(first)
      requestAnimationFrame(() => { if (input instanceof HTMLInputElement) input.focus() })
      return
    }
    submitting.current = true
    setPending(true)
    try {
      onAuthenticated(await (signup ? bridge.signUp(username, password, displayName) : bridge.signIn(username, password)))
    } catch {
      setFailure('暂时无法登录，请检查填写的信息后重试。')
    } finally {
      submitting.current = false
      setPending(false)
    }
  }

  function clearError(name: string) {
    setErrors((previous) => ({ ...previous, [name]: '' }))
    setFailure('')
  }

  return <main className="welcome-stage" data-auth="logged-out">
    <Button className="welcome-theme" onClick={switchTheme}>切换深浅色</Button>
    <section className="welcome-card" aria-labelledby="welcome-heading">
      <div className="welcome-head">
        <div className="welcome-brand"><MountainMark /><h1 id="welcome-heading">{signup ? '创建 EverNet 账号' : '欢迎使用 EverNet'}</h1></div>
        <p>和朋友聊天、传大文件、一键局域网开黑。</p>
      </div>
      <form noValidate onSubmit={submit} onKeyDown={submitOnEnter}>
        {blocking || failure ? <div className="inline-alert" role="alert">
          <span>{blocking || failure}</span>{blocking && !invalidConfig && <Button ref={retryButton} variant="link" onClick={retry}>重试</Button>}
        </div> : null}
        <div data-slot="field-group">
          <Field ref={usernameInput} label="用户名" name="username" autoComplete="username" placeholder="输入你的用户名"
            required maxLength={64} autoCapitalize="none" autoCorrect="off" spellCheck={false} error={errors.username} onChange={() => clearError('username')} />
          {signup && <Field label="显示名称（选填）" name="displayName" autoComplete="name" placeholder="输入显示名称" maxLength={64} />}
          <Field key={mode} label="密码" name="password" type="password" autoComplete={signup ? 'new-password' : 'current-password'}
            placeholder="输入密码" required maxLength={1024} error={errors.password} onChange={() => clearError('password')} />
        </div>
        <Button type="submit" variant="primary" aria-disabled={!canSubmit || pending}>
          {pending ? '正在登录…' : signup ? '创建并登录' : '登录'}
        </Button>
        <span className="sr-only" aria-live="polite">{Object.values(errors).filter(Boolean).join('。')}</span>
      </form>
      <footer className="welcome-foot">
        <span role="status"><Status state={connection} label={invalidConfig || serverConfigInvalid ? configurationErrorCopy.label : undefined} /></span>
        <Button variant="link" disabled={pending} onClick={() => {
          setMode(signup ? 'login' : 'signup')
          setErrors({})
          setFailure('')
        }}>{signup ? '已有账号？去登录' : '创建新账号'}</Button>
      </footer>
    </section>
  </main>
}
