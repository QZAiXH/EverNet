import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent, KeyboardEvent, RefObject } from 'react'
import type { S2Space, S2SpaceInvite } from '@evernet/shared-ts'
import { atDeadline, formatDeadline, s2Error, useS2Feedback } from './s2'
import type { S2Workspace } from './s2'
import { Button, Dialog, Field, submitOnEnter, Tabs } from './ui'
import { writeClipboard } from './connection-banner'
import { QrInput, spaceInviteCode } from './s3-invitations'

export interface Destination {
  key: string
  label: string
  context: string
  select(): void
}

export function QuickJump({ destinations, onClose }: { destinations: Destination[]; onClose(): void }) {
  const id = useId()
  const [query, setQuery] = useState('')
  const [index, setIndex] = useState(0)
  const needle = query.trim().toLocaleLowerCase()
  const results = destinations.filter(({ label, context }) => `${label} ${context}`.toLocaleLowerCase().includes(needle))
  const selected = results[Math.min(index, results.length - 1)]

  function select(result: Destination) {
    onClose()
    result.select()
  }

  function keyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (!results.length || (event.key !== 'ArrowDown' && event.key !== 'ArrowUp')) return
    if (event.nativeEvent.isComposing || event.keyCode === 229) return
    event.preventDefault()
    const direction = event.key === 'ArrowDown' ? 1 : -1
    const next = (index + direction + results.length) % results.length
    setIndex(next)
    document.getElementById(`${id}-${results[next].key}`)?.scrollIntoView({ block: 'nearest' })
  }

  return <Dialog title="快速跳转" className="quick-dialog" onClose={onClose}>
    <form className="quick-form" onKeyDown={submitOnEnter} onSubmit={(event) => {
      event.preventDefault()
      if (selected) select(selected)
    }}>
      <input data-initial-focus aria-label="搜索会话" role="combobox" aria-autocomplete="list"
        aria-controls={id} aria-expanded={results.length > 0} aria-activedescendant={selected ? `${id}-${selected.key}` : undefined}
        placeholder="搜索频道或私聊" value={query} onKeyDown={keyDown} onChange={(event) => {
          setQuery(event.target.value)
          setIndex(0)
        }} />
      <Button type="submit" disabled={!selected}>跳转</Button>
    </form>
    <div id={id} role="listbox" aria-label="会话搜索结果" hidden={!results.length}>
      {results.map((result) => <div role="option" aria-selected={result === selected} id={`${id}-${result.key}`} key={result.key}
        onMouseDown={(event) => event.preventDefault()} onClick={() => select(result)}>
        <span>{result.label}</span><small>{result.context}</small>
      </div>)}
    </div>
    {results.length === 0 && <p role="status" className="dialog-note">{needle ? '没有找到匹配的会话。' : '暂无可跳转的会话。'}</p>}
  </Dialog>
}

function SpaceForm({ mode, onClose, s2, select, readQr }: {
  mode: 'create' | 'join'; onClose(): void; s2: S2Workspace; select(space: S2Space): void; readQr?: boolean
}) {
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const creating = mode === 'create'
  const label = creating ? '空间名称' : readQr ? '空间邀请链接或加入码' : '邀请码'
  const fieldRef = useRef<HTMLInputElement>(null)

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (s2.busy || submitting) return
    const field = event.currentTarget.elements.namedItem('space') as HTMLInputElement
    let value = field.value.trim()
    if (!value) {
      setError(`请输入${label}`)
      requestAnimationFrame(() => field.focus())
      return
    }
    if (!creating && readQr) {
      try { value = spaceInviteCode(value) }
      catch (failure) {
        setError((failure as Error).message)
        field.focus()
        return
      }
    }
    if (!s2.available) {
      setNotice(creating ? '空间创建将在空间功能上线后开放。' : '邀请码将在空间功能上线后可用。')
      return
    }
    if (s2.registrationCheckError) {
      setError(s2.registrationCheckError)
      return
    }
    if (!s2.registration) {
      setNotice('正在检查设备登记状态…')
      return
    }
    if (s2.registration.state !== 'registered') {
      setError(s2Error(s2.registration.state === 'frozen' ? s2.registration.reason : 'REASON_DEVICE_AUTH_REQUIRED'))
      return
    }
    setSubmitting(true)
    setError('')
    try {
      const space = await (creating ? s2.createSpace(value) : s2.joinSpace(value))
      if (field.isConnected) { select(space); onClose() }
    } catch (failure) {
      if (field.isConnected) {
        setError(failure instanceof Error ? failure.message : s2Error())
        field.focus()
      }
    } finally { setSubmitting(false) }
  }

  return <form className="space-form" noValidate onSubmit={submit} onKeyDown={submitOnEnter}>
    <Field ref={fieldRef} label={label} name="space" autoComplete="off" required maxLength={!creating && readQr ? 200 : 100} error={error}
      onChange={() => { setError(''); setNotice('') }} />
    {!creating && readQr && <QrInput disabled={submitting} onValue={(value) => {
      const field = fieldRef.current
      if (!field) return
      field.value = value
      setError('')
      setNotice('')
      field.focus()
    }} />}
    <p className={error ? 'sr-only' : 'dialog-note'} role="status">{error || notice}</p>
    <div className="flex justify-end gap-2">
      <Button onClick={onClose}>取消</Button>
      <Button variant="primary" type="submit" aria-disabled={s2.busy || submitting}>{creating ? '创建空间' : '加入空间'}</Button>
    </div>
  </form>
}

export function SpaceDialog({ onClose, s2, select, readQr }: {
  onClose(): void; s2: S2Workspace; select(space: S2Space): void; readQr?: boolean
}) {
  return <Dialog title="创建或加入空间" onClose={onClose} className="space-dialog">
    <Tabs.Root defaultValue="create">
      <Tabs.List className="horizontal-tabs" aria-label="空间操作">
        <Tabs.Trigger value="create" data-initial-focus>创建</Tabs.Trigger>
        <Tabs.Trigger value="join">加入</Tabs.Trigger>
      </Tabs.List>
      <Tabs.Content value="create"><SpaceForm mode="create" onClose={onClose} s2={s2} select={select} /></Tabs.Content>
      <Tabs.Content value="join"><SpaceForm mode="join" onClose={onClose} s2={s2} select={select} readQr={readQr} /></Tabs.Content>
    </Tabs.Root>
  </Dialog>
}

export function SpaceInviteDialog({ space, s2, onClose }: { space?: S2Space; s2: S2Workspace; onClose(): void }) {
  const [issued, setIssued] = useState<{ invite: S2SpaceInvite; spaceId: string; evidence: object; binding: object }>()
  const { feedback, act } = useS2Feedback()
  const scope = useRef<object | undefined>(undefined)
  const generateButton = useRef<HTMLButtonElement>(null)
  const lastFocus = useRef<HTMLElement>(null)
  const spaceId = space?.spaceId
  const deviceRef = s2.registration?.state === 'registered' ? s2.registration.deviceRef : undefined
  const evidence = s2.registrationEvidence
  const blocked = s2.busy || !deviceRef || !spaceId || !!s2.registrationCheckError
  const activeInvite = issued && deviceRef && !s2.registrationCheckError && issued.spaceId === spaceId && issued.evidence === evidence &&
    Date.parse(issued.invite.expiresAt) > Date.now() ? issued : undefined

  useLayoutEffect(() => {
    scope.current = {}
    setIssued(undefined)
    return () => { scope.current = undefined }
  }, [spaceId, deviceRef, evidence])

  useLayoutEffect(() => {
    if (!activeInvite && lastFocus.current && !lastFocus.current.isConnected && document.activeElement === document.body) {
      generateButton.current?.focus({ preventScroll: true })
      lastFocus.current = null
    }
  }, [activeInvite])

  useEffect(() => {
    if (!issued) return
    return atDeadline(Date.parse(issued.invite.expiresAt), () => setIssued((current) => current === issued ? undefined : current))
  }, [issued])

  function generate(control: HTMLButtonElement) {
    const binding = scope.current
    if (blocked || !spaceId || !binding) return
    void act(() => s2.createInvite(spaceId, (value) => {
      if (scope.current !== binding || !control.closest('dialog')?.open) return
      if (!(Date.parse(value.expiresAt) > Date.now())) throw new Error(s2Error('REASON_SPACE_INVITE_EXPIRED'))
      setIssued({ invite: value, spaceId, evidence, binding })
    }))
  }

  function copy({ invite, binding, evidence }: NonNullable<typeof activeInvite>, control: HTMLButtonElement) {
    void act(() => s2.copy(() => {
      if (scope.current !== binding || !control.closest('dialog')?.open) throw new Error(s2Error('REASON_FORBIDDEN'))
      if (!(Date.parse(invite.expiresAt) > Date.now())) throw new Error(s2Error('REASON_SPACE_INVITE_EXPIRED'))
      return invite.code
    }, evidence), '已复制加入码。')
  }

  return <Dialog title="空间加入码" className="space-dialog" onClose={onClose}>
    <div className="space-form" onFocusCapture={(event) => { lastFocus.current = event.target }}>
      <p>{space ? `为「${space.name}」生成限时、限次的加入码。` : '当前无法为此空间生成加入码。'}</p>
      <Button ref={generateButton} variant="primary" aria-disabled={blocked}
        onClick={(event) => generate(event.currentTarget)}>{activeInvite ? '再生成一个加入码' : '生成加入码'}</Button>
      {activeInvite && <>
        <Field label="加入码" value={activeInvite.invite.code} readOnly onFocus={(event) => event.target.select()} />
        <p>截止时间 <time dateTime={activeInvite.invite.expiresAt}>{formatDeadline(activeInvite.invite.expiresAt)}</time> · 限用 {activeInvite.invite.maxUses} 次</p>
        <Button onClick={(event) => copy(activeInvite, event.currentTarget)}>复制加入码</Button>
      </>}
      <S2Feedback feedback={s2.registrationCheckError ? { error: true, text: s2.registrationCheckError }
        : feedback?.error || activeInvite ? feedback : undefined} />
    </div>
  </Dialog>
}

export function S2Feedback({ feedback }: Pick<ReturnType<typeof useS2Feedback>, 'feedback'>) {
  return <>
    <p role="alert" className={feedback?.error ? 'field-error' : 'sr-only'}>{feedback?.error ? feedback.text : ''}</p>
    <p role="status" className={feedback && !feedback.error ? 'dialog-note' : 'sr-only'}>{feedback && !feedback.error ? feedback.text : ''}</p>
  </>
}

export function RegistrationNotice({ s2, openDetails, pendingReset, returnFocus }: {
  pendingReset?: boolean; s2: S2Workspace; openDetails(control: HTMLElement): void
  returnFocus: RefObject<HTMLHeadingElement | null>
}) {
  const trackRefresh = useCallback((button: HTMLButtonElement | null) => {
    if (!button) return
    return () => {
      if (document.activeElement === button) returnFocus.current?.focus()
    }
  }, [returnFocus])
  const { feedback, act } = useS2Feedback()
  if (s2.registration?.state === 'frozen') return <section className="security-notice" aria-label="联机账号冻结">
    <p role="status">安全身份已重置，请联系管理员确认后再恢复联机和文件访问。</p>
    <div><Button onClick={(event) => openDetails(event.currentTarget)}>查看冻结详情</Button></div>
  </section>
  if (pendingReset && s2.registration?.state !== 'registered') return <section className="security-notice" aria-label="等待核对安全身份">
    <p role="status">安全身份已重置，暂时无法获取核对指纹。请联网后重新检查。</p>
    <div><Button ref={trackRefresh} onClick={s2.refresh}>重新检查登记状态</Button></div>
  </section>
  if (s2.registration?.state !== 'unregistered' && !s2.registrationError) return null
  return <section className="security-notice" aria-label="联机设备登记">
    <p>{s2.registrationError || '登记这台设备后，即可加入空间或使用联机服务。'}</p>
    <div>{s2.registration?.state === 'unregistered' ?
      <Button aria-disabled={s2.busy} onClick={() => {
        if (!s2.busy) void act(async () => {
          const device = await s2.register()
          if (device.state === 'unregistered') throw new Error('设备还未登记，请重试。')
        })
      }}>登记设备</Button> : <Button ref={trackRefresh} onClick={s2.refresh}>重新检查登记状态</Button>}</div>
    <S2Feedback feedback={feedback} />
  </section>
}

export function FrozenAccountDialog({ s2, onClose }: { s2: S2Workspace; onClose(): void }) {
  const { feedback, act } = useS2Feedback()
  const [confirmation, setConfirmation] = useState<object>()
  const status = s2.registration
  const registered = status?.state === 'registered' && !s2.registrationCheckError
  const success = registered && confirmation === s2.registrationEvidence
  const registrationProblem = s2.registrationCheckError || (status?.state === 'unregistered' ? '设备还未登记，请重试。' : '')
  return <Dialog title="账号主密钥变更" className="space-dialog" onClose={onClose}>
    <div className="space-form">
      {status?.state === 'frozen' && <>
        <p>安全身份已重置，联机和文件访问已暂停。</p>
        <p><strong>等待管理员确认</strong></p>
        <dl className="s2-fingerprints">
          <dt>旧指纹</dt><dd><code>{status.previousFingerprint ?? '等待获取'}</code></dd>
          <dt>新指纹</dt><dd><code>{status.currentFingerprint ?? '等待获取'}</code></dd>
        </dl>
        {status.previousFingerprint && status.currentFingerprint && <div>
          <Button onClick={() => void act(async () => {
            try {
              await writeClipboard(Promise.resolve(`旧指纹：${status.previousFingerprint}\n新指纹：${status.currentFingerprint}`))
            } catch { throw new Error('复制失败，请手动选择并复制指纹。') }
          }, '已复制新旧指纹。')}>复制新旧指纹</Button>
        </div>}
        <p>请联系管理员核对指纹。确认后可重试登记，原有授权需要重新申请。</p>
      </>}
      <div><Button variant="primary" aria-disabled={s2.busy} onClick={() => {
        if (s2.busy) return
        if (registered) { onClose(); return }
        setConfirmation(undefined)
        void act(async () => {
          const device = await s2.register(setConfirmation)
          if (device.state !== 'registered') throw new Error('仍在等待管理员确认。')
        })
      }}>{registered ? '完成' : '重试登记'}</Button></div>
      <S2Feedback feedback={feedback ?? (registrationProblem ? { error: true, text: registrationProblem }
        : success ? { error: false, text: '设备登记成功。' } : undefined)} />
    </div>
  </Dialog>
}
