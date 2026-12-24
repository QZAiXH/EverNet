import { useLayoutEffect, useRef, useState, type FormEvent } from 'react'
import { approvalDeadline, atDeadline, formatDeadline } from './s2'
import { useConfirmation, useMessagingAction } from './s3-controls'
import { Preview, previewLimit, audioTypes } from './s4-attachments'
import type { S4FileSelection, S4PrivateResourceRef, S4PrivateFileTarget, S4FileGrant, S2Space, S3Page, S3PageRequest, S4Bridge, S4PrivateFileCard, S4Result } from '@evernet/shared-ts'
import { randomUUID, MessagingError, messagingError, useMessagingQuery, type MessagingSession } from './s3-session'
import { Button, Field, submitOnEnter } from './ui'

class IdentityError extends MessagingError {}

type FileFailure = Extract<S4Result<never>, { ok: false }>
type DesktopFileCard = S4PrivateFileCard & { origin_device_ref?: string }

type Context = { session: MessagingSession; space?: S2Space; deviceRef: string }

function fileValue<T>(result: S4Result<T>, session?: MessagingSession, resourceRef?: S4PrivateResourceRef) {
  if (result.ok) return result.value
  throw fileError(result, session, resourceRef)
}

function fileError(result: FileFailure, session?: MessagingSession, resourceRef?: S4PrivateResourceRef) {
  switch (result.reason) {
    case 'REASON_DEVICE_AUTH_INVALID':
    case 'REASON_FILE_BINDING_PROOF_INVALID':
    case 'REASON_FILE_ENCRYPTION_KEY_CONFLICT':
    case 'REASON_FILE_GRANT_KEY_MISMATCH':
      return new IdentityError('REASON_FORBIDDEN', '身份核验失败，设备未验证或密钥绑定不符。')
    case 'REASON_FILE_MANIFEST_INVALID':
      return new IdentityError('REASON_FORBIDDEN', '发布者身份核验失败，文件清单验签失败。')
    case 'REASON_FILE_CLOSED':
      if (resourceRef) session?.closeFileVersion(resourceRef)
      return new MessagingError('REASON_FORBIDDEN', '版本已关闭。')
    case 'REASON_SOURCE_REVOKED':
    case 'REASON_GRANT_REVOKED':
      return new MessagingError('REASON_GRANT_REVOKED')
    case 'REASON_GRANT_PENDING':
      return new MessagingError(result.reason, '授权待审批。')
    case 'REASON_UNAVAILABLE':
      return new MessagingError(result.reason, '文件服务暂不可用，请稍后重试。')
    case 'REASON_FORBIDDEN':
    case 'REASON_GRANT_EXPIRED':
    case 'stale_session':
      return new MessagingError(result.reason)
    default:
      return new MessagingError('REASON_FORBIDDEN', '文件访问失败，请检查授权和连接后重试。')
  }
}

async function pages<T>(read: (input: S3PageRequest) => Promise<S4Result<S3Page<T>>>, progress: () => void,
  session: MessagingSession, resourceRef?: S4PrivateResourceRef) {
  const items: T[] = []
  const seen = new Set<string>()
  let cursor: string | null = null
  do {
    const result = await read({ limit: 12, max_bytes: 64 * 1024, ...(cursor ? { cursor } : {}) })
    progress()
    const page = fileValue(result, session, resourceRef)
    items.push(...page.items)
    cursor = page.next_cursor
    if (!cursor) break
    if (seen.has(cursor)) throw new MessagingError('REASON_UNAVAILABLE')
    seen.add(cursor)
  } while (true)
  return items
}

export function PrivateFiles({ session, space, deviceRef }: Context) {
  const bridge = session.bridge as S4Bridge
  const session_generation = session.generation
  const [failures, setFailures] = useState(new Map<S4PrivateResourceRef, string>())
  function reportFailure(ref: S4PrivateResourceRef, message: string) {
    setFailures((current) => new Map(current).set(ref, message))
  }
  const files = useMessagingQuery(session, 'private-files', async (_, progress) => {
    const cards = await pages<DesktopFileCard>((input) => space ?
      bridge.listSpaceFiles({ ...input, session_generation, space_id: space.spaceId }) :
      bridge.listDirectFiles({ ...input, session_generation }), progress, session)
    // A read started before a failed verification cannot clear that failure.
    if (failures.size) setFailures((current) => current === failures ? new Map() : current)
    return cards.filter(({ target, origin_device_ref }) => space ?
      target.kind === 'space_file' && target.space_id === space.spaceId :
      target.kind === 'direct_file' && (target.visitor_device_ref === deviceRef || origin_device_ref === deviceRef))
  })
  const panel = useRef<HTMLElement>(null)
  const lastFocus = useRef<HTMLElement>(null)
  useLayoutEffect(() => {
    if (lastFocus.current && !lastFocus.current.isConnected && document.activeElement === document.body) {
      panel.current?.focus({ preventScroll: true })
      lastFocus.current = null
    }
  })
  return <section className="s2-services" aria-label="私有文件" ref={panel} tabIndex={-1}
    onFocusCapture={(event) => { lastFocus.current = event.target }}>
    <div className="s2-service-heading">
      <h3>{space?.name ?? '定向设备'} · 私有文件</h3>
      <Button onClick={() => session.refresh()}>刷新</Button>
    </div>
    <Publication session={session} space={space} />
    {files.error ? <p className="field-error" role="alert">{files.error}</p> :
      !files.value ? <p role="status">正在核验文件…</p> :
      !files.value.length ? <p>暂无私有文件</p> :
      files.value.map((card) => <article tabIndex={-1} className="s2-service private-file" key={JSON.stringify([card.resource_ref, card.source_id])} aria-label={card.filename}>
        <h4>{card.filename}</h4>
        <span>{card.plaintext_size.toLocaleString()}&nbsp;B</span>
        <span translate="no">{card.origin_mxid}</span>
        <span className="s2-address" translate="no">{card.resource_ref}</span>
        <span className="s2-address">来源 <span translate="no">{card.source_id}</span></span>
        {card.target.kind === 'direct_file' && <span translate="no">目标设备 {card.target.visitor_device_ref}</span>}
        {failures.has(card.resource_ref) ?
          <p className="field-error" role="alert">{failures.get(card.resource_ref)}</p> : <>
            <span>发布者已核验</span>
            {card.origin_device_ref === deviceRef && <SourceControls session={session} card={card} />}
            <FileAccess publisher={card.origin_device_ref === deviceRef} session={session} card={card} deviceRef={deviceRef}
              onIdentityFailure={(message) => reportFailure(card.resource_ref, message)} />
          </>}
      </article>)}
  </section>
}

type CardProps = { session: MessagingSession; card: S4PrivateFileCard }

type AccessProps = CardProps & { deviceRef: string; onIdentityFailure(message: string): void }

function FileAccess({ session, card, deviceRef, publisher, onIdentityFailure }: AccessProps & { publisher: boolean }) {
  const bridge = session.bridge as S4Bridge
  const { resource_ref, source_id } = card
  const revoked = session.revokedSources.has(source_id)
  const closed = session.closedFileVersions.has(resource_ref)
  const grants = useMessagingQuery(session, revoked || closed ? undefined : 'grants/' + source_id, async (_, progress) => {
    const all = await pages<S4FileGrant>((input) => bridge.listFileGrants({
      ...input, session_generation: session.generation, resource_ref,
    }), progress, session, resource_ref)
    const matching = all.filter((grant) => grant.resource_ref === resource_ref && grant.source_id === source_id)
    if (matching.some((grant) => grant.visitor_device_ref === deviceRef && grant.status === 'revoked')) {
      session.revokeSource(source_id)
    }
    return matching
  })
  if (closed) return publisher ? null : <p role="status">版本已关闭</p>
  if (revoked) return <p role="status">访问已撤销，此来源不可恢复。</p>
  if (grants.error) return <p role="alert" className="field-error">{grants.error}</p>
  if (!grants.value) return <p role="status">正在检查授权…</p>
  const own = grants.value.filter((grant) => grant.visitor_device_ref === deviceRef)
  const mine = own.find((grant) => grant.status === 'approved' && grant.hard_exp * 1000 > Date.now()) ??
    own.find((grant) => grant.status === 'pending') ?? own[0]
  return <>
    {publisher && grants.value.map((grant) =>
      <Approval key={grant.grant_id} session={session} grant={grant} />)}
    {(!publisher || mine || card.target.visitor_device_ref === deviceRef) &&
      <Visitor deviceRef={deviceRef} onIdentityFailure={onIdentityFailure} key={mine?.grant_id} session={session} card={card} grant={mine} />}
  </>
}

const labels = { pending: '待审批', approved: '已批准', expired: '已过期', revoked: '已撤销' }

function Deadline({ grant }: { grant?: S4FileGrant }) {
  if (!grant?.hard_exp) return null
  const deadline = new Date(grant.hard_exp * 1000)
  return Number.isFinite(deadline.getTime()) ? <span>截止 {formatDeadline(deadline.toISOString())}</span> : null
}

// Ref cleanup runs while the focused control and its nearest fallback are still attached.
function restoreGrantFocus(node: HTMLElement | null) {
  if (!node) return
  return () => {
    if (node.contains(document.activeElement)) {
      node.closest<HTMLElement>('[role="group"], article')?.focus({ preventScroll: true })
    }
  }
}

function useGrantSummary(grant?: S4FileGrant, expired = false) {
  const [, update] = useState(0)
  const expires = grant?.status === 'approved' ? new Date(grant.hard_exp * 1000).getTime() : undefined
  useLayoutEffect(() => {
    if (expires) return atDeadline(expires, () => update((n) => n + 1))
  }, [expires])
  const status = grant?.status === 'approved' && (expired || !expires || expires <= Date.now()) ? 'expired' : grant?.status
  const summary = status && <>
    <span role="status">{labels[status]}</span>
    <Deadline grant={grant} />
  </>
  return { status, summary }
}

function Visitor({ session, card, grant, deviceRef, onIdentityFailure }: AccessProps & { grant?: S4FileGrant }) {
  const action = useMessagingAction()
  const [notice, setNotice] = useState('')
  const [preview, setPreview] = useState(false)
  const bridge = session.bridge as S4Bridge
  const source = { session_generation: session.generation, resource_ref: card.resource_ref, source_id: card.source_id }
  const [denial, setDenial] = useState<{ grant: S4FileGrant; message: string; expired: boolean }>()
  const { status, summary } = useGrantSummary(grant, denial?.expired)
  function accessError(result: FileFailure) {
    if (result.reason === 'REASON_GRANT_REVOKED' || result.reason === 'REASON_SOURCE_REVOKED') {
      session.revokeSource(card.source_id)
    }
    const error = fileError(result, session, card.resource_ref)
    if (error instanceof IdentityError) onIdentityFailure(error.message)
    if (grant && status === 'approved') {
      setPreview(false)
      setDenial({ grant, message: error.message, expired: result.reason === 'REASON_GRANT_EXPIRED' })
    }
    return error
  }
  // An expired immutable grant cannot become valid again on a stale poll.
  if (denial && status === 'approved' && denial.grant === grant) {
    return <p role="alert" className="field-error">{denial.message}</p>
  }
  const image = ['image/png', 'image/jpeg', 'image/gif'].includes(card.mime_type)
  const previewable = (image || audioTypes.has(card.mime_type)) && card.plaintext_size <= previewLimit
  async function perform(kind: 'request' | 'download' | 'save') {
    setNotice('')
    if (kind === 'request') {
      const result = await bridge.requestFileGrant(source)
      if (!result.ok) throw accessError(result)
      const receipt = result.value
      if (receipt.source_id !== source.source_id || receipt.resource_ref !== source.resource_ref ||
        receipt.visitor_device_ref !== deviceRef) throw new MessagingError('REASON_FORBIDDEN')
      if (receipt.status === 'revoked') session.revokeSource(source.source_id)
    } else if (kind === 'download') {
      const result = await bridge.startFileDownload(source)
      if (!result.ok) throw accessError(result)
      setNotice('已加入下载任务')
    } else {
      const result = await bridge.saveS4File(source)
      if (!result.ok) throw accessError(result)
      if (result.value.status === 'saved') setNotice('已保存')
    }
    session.refresh()
  }
  return <>
    {summary}
    {denial?.expired && <p role="alert" className="field-error">{denial.message}</p>}
    {(!grant || status === 'expired') && <Button ref={restoreGrantFocus} aria-disabled={action.busy}
      onClick={() => void action.run(() => perform('request'))}>{grant ? '重新申请' : '申请访问'}</Button>}
    {status === 'approved' && <div ref={restoreGrantFocus} className="s3-actions">
      <Button disabled={action.busy} onClick={() => void action.run(() => perform('download'))}>下载</Button>
      {previewable && <Button onClick={() => setPreview(true)}>预览</Button>}
      <Button disabled={action.busy} onClick={() => void action.run(() => perform('save'))}>另存为</Button>
      {preview && previewable && <Preview card={{ ...card, media_kind: image ? 'image' : 'audio' }}
        session={session} close={() => setPreview(false)} onError={(result) => accessError(result).message} />}
    </div>}
    {status === 'approved' && notice && <p role="status">{notice}</p>}
    {action.error && action.error !== denial?.message && <p className="field-error" role="alert">{action.error}</p>}
  </>
}

function useActionField(action: ReturnType<typeof useMessagingAction>) {
  const ref = useRef<HTMLInputElement>(null)
  useLayoutEffect(() => {
    if (action.error && !action.busy) ref.current?.focus()
  }, [action.error, action.busy])
  return { ref, error: action.error, announceError: true, onChange: () => action.setError('') }
}

function Approval({ session, grant }: { session: MessagingSession; grant: S4FileGrant }) {
  const bridge = session.bridge as S4Bridge
  const { status, summary } = useGrantSummary(grant)
  const action = useMessagingAction()
  const fieldProps = useActionField(action)
  const group = useRef<HTMLDivElement>(null)
  const confirmation = useConfirmation(() => group.current)
  const { grant_id, visitor_device_ref } = grant
  const input = { session_generation: session.generation, grant_id }
  function approve(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const field = event.currentTarget.elements.namedItem('deadline') as HTMLInputElement
    const deadline = approvalDeadline(field.value)
    if (!deadline) {
      action.setError('请选择将来的截止时间。')
      field.focus()
      return
    }
    void action.run(async () => {
      fileValue(await bridge.approveFileGrant({ ...input, visitor_device_ref, hard_exp: Date.parse(deadline) / 1000 }), session, grant.resource_ref)
      session.refresh()
    })
  }
  return <div className="s2-grant" ref={group} role="group" tabIndex={-1} aria-label={`申请设备 ${visitor_device_ref}`}>
    <strong translate="no">申请设备 {visitor_device_ref}</strong>
    {summary}
    {status === 'pending' && <form ref={restoreGrantFocus} className="s2-form" noValidate onSubmit={approve} onKeyDown={submitOnEnter}>
      <Field label="固定截止时间" name="deadline" autoComplete="off" type="datetime-local" required {...fieldProps} />
      <p className="dialog-note">使用本地时间，批准后无法修改。</p>
      <Button type="submit" variant="primary" aria-disabled={action.busy}>{action.busy ? '正在批准…' : '批准申请'}</Button>
    </form>}
    {(status === 'pending' || status === 'approved') && <Button ref={restoreGrantFocus} variant="danger" disabled={action.busy}
      onClick={(event) => confirmation.set({ control: event.currentTarget, title: '撤销授权',
        description: <>撤销设备 <span translate="no">{visitor_device_ref}</span> 对此文件的访问权限？</>, label: '确认撤销',
        async submit() {
          fileValue(await bridge.revokeFileGrant(input), session, grant.resource_ref)
          session.refresh()
        },
      })}>撤销授权</Button>}
    {confirmation.dialog}
  </div>
}

type Destination = { space?: S2Space; session: MessagingSession }

function Publication({ session, space }: Destination) {
  const action = useMessagingAction()
  const chooseButton = useRef<HTMLButtonElement>(null)
  const [selection, setSelection] = useState<S4FileSelection | null>(null)
  const bridge = session.bridge as S4Bridge
  const session_generation = session.generation
  async function choose() {
    const file = fileValue(await bridge.chooseS4File({ session_generation, media_kind: 'file' }))
    if (file) setSelection(file)
  }
  return <div className="s2-form">
    <Button ref={chooseButton} aria-disabled={action.busy} onClick={() => void action.run(choose)}>选择文件</Button>
    {!selection && action.error && <p role="alert" className="field-error">{action.error}</p>}
    {selection && <div key={selection.selection_token} className="s2-form">
      <strong>{selection.filename} · {selection.size.toLocaleString()}&nbsp;B</strong>
      <PublishForm action={action} space={space} submit={async (resource_ref, target) => {
        try {
          fileValue(await bridge.publishPrivateFile({ session_generation, selection_token: selection.selection_token,
            resource_ref, target }), session, resource_ref)
          session.refresh()
        } catch (failure) {
          const reason = failure instanceof MessagingError ? failure.reason : 'REASON_UNAVAILABLE'
          throw new MessagingError(reason, `${messagingError(failure)}请重新选择文件。`)
        } finally {
          setSelection(null)
          chooseButton.current?.focus()
        }
      }} />
      <Button disabled={action.busy} variant="ghost" onClick={() => {
        setSelection(null)
        action.setError('')
      }}>取消选择</Button>
    </div>}
  </div>
}

function PublishForm({ space, submit, action }: {
  action: ReturnType<typeof useMessagingAction>
  space?: S2Space; submit(resourceRef: S4PrivateResourceRef, target: S4PrivateFileTarget): Promise<void>
}) {
  const fieldProps = useActionField(action)
  function publish(target: S4PrivateFileTarget) {
    void action.run(() => submit(`priv:${randomUUID()}`, target))
  }
  function send(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (space) {
      publish({ kind: 'space_file', space_id: space.spaceId })
      return
    }
    const field = event.currentTarget.elements.namedItem('device') as HTMLInputElement
    const visitor_device_ref = field.value.trim()
    if (!visitor_device_ref) {
      action.setError('请输入单台目标设备的标识。')
      field.focus()
      return
    }
    publish({ kind: 'direct_file', visitor_device_ref })
  }
  return <form className="s2-form" aria-label="发布固定版本" onSubmit={send} noValidate onKeyDown={submitOnEnter}>
    {!space && <Field disabled={action.busy} label="目标设备标识" name="device" autoComplete="off" spellCheck={false} required {...fieldProps} />}
    <Button type="submit" aria-disabled={action.busy}>{action.busy ? '正在发布…' : '发布固定版本'}</Button>
    {space && action.error && <p role="alert" className="field-error">{action.error}</p>}
  </form>
}

function SourceControls({ session, card }: CardProps) {
  const bridge = session.bridge as S4Bridge
  const version = { session_generation: session.generation, resource_ref: card.resource_ref }
  const action = useMessagingAction()
  const controls = useRef<HTMLDivElement>(null)
  const confirmation = useConfirmation(() => controls.current)
  const [added, setAdded] = useState(false)
  const closed = session.closedFileVersions.has(card.resource_ref)
  async function addSource() {
    setAdded(false)
    fileValue(await bridge.createFileSource({ ...version, target: card.target }), session, card.resource_ref)
    setAdded(true)
    session.refresh()
  }
  function confirm(control: HTMLElement, close: boolean) {
    confirmation.set({ control, title: close ? '关闭版本' : '撤销来源', label: close ? '确认关闭' : '确认撤销',
      description: close ? `关闭「${card.filename}」的此版本？所有来源和授权将失效。` :
        <>撤销「{card.filename}」的来源 <span translate="no">{card.source_id}</span> 及其设备授权？</>,
      async submit() {
        if (close) {
          fileValue(await bridge.closePrivateFile(version), session, card.resource_ref)
          session.closeFileVersion(card.resource_ref)
        } else {
          fileValue(await bridge.revokeFileSource({ ...version, source_id: card.source_id }), session, card.resource_ref)
          session.revokeSource(card.source_id)
        }
        session.refresh()
      },
    })
  }
  return <div ref={controls} tabIndex={-1} className="s2-form">
    {closed ? <p role="status">版本已关闭</p> : <>
      <Button aria-disabled={action.busy} onClick={() => void action.run(addSource)}>
        {card.target.kind === 'space_file' ? '添加空间来源' : '添加定向来源'}
      </Button>
      {action.error && <p role="alert" className="field-error">{action.error}</p>}
      {added && <p role="status">来源已添加</p>}
      <div className="s3-actions">
        {!session.revokedSources.has(card.source_id) &&
          <Button variant="danger" disabled={action.busy} onClick={(event) => confirm(event.currentTarget, false)}>撤销来源</Button>}
        <Button variant="danger" disabled={action.busy} onClick={(event) => confirm(event.currentTarget, true)}>关闭版本</Button>
      </div>
    </>}
    {confirmation.dialog}
  </div>
}
