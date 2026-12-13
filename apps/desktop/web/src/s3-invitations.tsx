import { useEffect, useId, useMemo, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import type { S3ContactCard, S3CreatedSpaceInvite, S3SpaceInvite } from '@evernet/shared-ts'
import { writeClipboard } from './connection-banner'
import { atDeadline, formatDeadline } from './s2'
import { useMessagingAction } from './s3-controls'
import { readQrImage, qrSvg } from './s3-qr'
import { MessagingError, useMessagingQuery } from './s3-session'
import type { MessagingSession } from './s3-session'
import { Button, Dialog, Field, submitOnEnter } from './ui'

export function spaceInviteCode(value: string) {
  const text = value.trim()
  if (/^[a-zA-Z0-9_-]{1,128}$/.test(text)) return text
  const match = /^evernet:\/\/space-invite\?v=1&code=([a-zA-Z0-9_-]{1,128})$/.exec(text)
  if (!match) throw new Error('请输入有效的空间邀请链接或加入码。')
  return match[1]
}

export function QrInput({ onValue, disabled }: { onValue(value: string): void; disabled?: boolean }) {
  const id = useId()
  const [status, setStatus] = useState('')
  const tokens = useRef(0)
  useEffect(() => () => { tokens.current++ }, [])

  return <div data-slot="field">
    <label htmlFor={id}>导入二维码图片</label>
    <input id={id} type="file" disabled={disabled} accept="image/png,image/svg+xml,.png,.svg" aria-describedby={`${id}-help`}
      onChange={async (event) => {
        const file = event.target.files?.[0]
        event.target.value = ''
        const request = ++tokens.current
        if (!file) return
        setStatus('正在识别…')
        try {
          const value = await readQrImage(file)
          if (tokens.current !== request) return
          onValue(value)
          setStatus('已读取二维码。')
        } catch {
          if (tokens.current === request) setStatus('无法识别二维码。请选择正向、清晰的 PNG 或 SVG。')
        }
      }} />
    <p id={`${id}-help`} className="dialog-note">支持正向 PNG 或 SVG。拍照、旋转和倾斜图像暂不可识别。</p>
    <p role="status" className="dialog-note">{status}</p>
  </div>
}

function SharedCode({ value, label, validate }: { value: string; label: string; validate?(): void }) {
  const [notice, setNotice] = useState('')
  const container = useRef<HTMLDivElement>(null)
  const code = useMemo(() => {
    try { return qrSvg(value) } catch { return undefined }
  }, [value])
  function current() {
    if (!container.current?.closest('dialog')?.open) throw new Error()
    validate?.()
  }

  return <div className="s3-share" ref={container}>
    <Field label={label} readOnly value={value} onFocus={(event) => event.target.select()} />
    {code && <svg className="s3-qr" role="img" aria-label={`${label}二维码`}
      width={code.size * 8} height={code.size * 8} viewBox={`0 0 ${code.size} ${code.size}`} shapeRendering="crispEdges">
      <rect fill="white" width={code.size} height={code.size} /><path fill="black" d={code.path} />
    </svg>}
    <div className="s3-actions">
      <Button onClick={async () => {
        try { await writeClipboard(Promise.resolve(value), current); setNotice(`已复制${label}。`) }
        catch { setNotice('复制失败，请选中文字手动复制。') }
      }}>复制{label}</Button>
      {code && <Button onClick={() => {
        try {
          current()
          const url = URL.createObjectURL(new Blob([code.source], { type: 'image/svg+xml' }))
          const link = document.createElement('a')
          link.href = url
          link.download = 'evernet-qr.svg'
          link.click()
          setTimeout(() => URL.revokeObjectURL(url), 1000)
        } catch { setNotice('暂时无法保存二维码。') }
      }}>保存二维码</Button>}
    </div>
    <p role="status" className="dialog-note">{notice}</p>
  </div>
}

export function ContactDialog({ session, expectedMxid, onClose, onDirect, onVerified }: {
  session: MessagingSession; expectedMxid?: string; onClose(): void; onDirect?: (roomId: string) => void
  onVerified(mxid: string): void
}) {
  const { bridge } = session
  const [uri, setUri] = useState('')
  const [inspected, setInspected] = useState<S3ContactCard>()
  const [verified, setVerified] = useState<S3ContactCard>()
  const [showMine, setShowMine] = useState(false)
  const own = useMessagingQuery(session, showMine ? 'contact-card' : undefined,
    (current) => current.call((input) => bridge.getContactCard(input)), { interval: 0 })
  const [problem, setProblem] = useState('')
  const action = useMessagingAction()
  const field = useRef<HTMLInputElement>(null)
  const selection = useRef(0)
  const confirm = useRef<HTMLButtonElement>(null)
  const next = useRef<HTMLButtonElement>(null)

  function change(value: string) {
    selection.current++
    setUri(value)
    setInspected(undefined)
    setVerified(undefined)
    action.setError('')
    setProblem('')
  }

  useEffect(() => {
    if (verified) next.current?.focus()
    else if (inspected) confirm.current?.focus()
  }, [inspected, verified])

  function inspect(event: FormEvent) {
    event.preventDefault()
    const selected = selection.current
    if (!uri.trim()) return
    setInspected(undefined)
    setVerified(undefined)
    setProblem('')
    void action.run(async () => {
      const card = await session.call((input) => bridge.inspectContactCard({ ...input, uri: uri.trim() }))
      if (selection.current !== selected) return
      if (expectedMxid && card.mxid !== expectedMxid) {
        setProblem(`请选择 ${expectedMxid} 的名片。`)
        field.current?.focus()
      } else setInspected(card)
    })
  }

  return <Dialog title={expectedMxid ? '核验名片' : '名片与私聊'} className="space-dialog" onClose={onClose}>
    <div className="space-form">
      <p>请经可信渠道交换名片，并分别核对对方指纹。</p>
      {expectedMxid && <p>{expectedMxid}</p>}
      <Button aria-expanded={showMine} onClick={() => setShowMine((value) => !value)}>我的名片</Button>
      {showMine && (own.value ? <SharedCode label="名片链接" value={own.value} /> :
        own.error ? <p role="alert">{own.error} <Button onClick={own.refresh}>重试读取名片</Button></p> : <p role="status">正在读取名片…</p>)}
      <form className="s3-form" onSubmit={inspect} onKeyDown={submitOnEnter}>
        <Field ref={field} data-initial-focus label="对方名片链接" value={uri} maxLength={3000} autoComplete="off"
          onChange={(event) => change(event.target.value)} />
        <QrInput disabled={action.busy} onValue={(value) => { change(value); field.current?.focus() }} />
        <Button type="submit" aria-disabled={action.busy || !uri.trim()} disabled={!uri.trim()}>查看指纹</Button>
      </form>
      {inspected && <div className="s3-form">
        <dl className="s3-recovery">
          <dt>账号</dt><dd>{inspected.mxid}</dd>
          <dt>主公钥指纹</dt><dd><code>{inspected.master_key_fingerprint}</code></dd>
        </dl>
        {!verified && <Button ref={confirm} variant="primary" aria-disabled={action.busy} onClick={() => {
          const selected = selection.current
          void action.run(async () => {
            await session.call((input) => bridge.verifyContact({ ...input, contact: inspected }))
            session.refresh()
          }, () => {
            if (selection.current !== selected) return
            setVerified(inspected)
            onVerified(inspected.mxid)
          })
        }}>确认指纹一致</Button>}
      </div>}
      {verified && <>
        <p role="status">已核验 {verified.mxid}。对方也需要独立核验你的名片。</p>
        {onDirect ? <Button ref={next} variant="primary" aria-disabled={action.busy} onClick={() => {
          let roomId: string
          void action.run(async () => {
            const invite = await session.call((input) => bridge.startDirectChat({ ...input, mxid: verified.mxid }))
            roomId = invite.room_id
            session.refresh()
          }, () => onDirect(roomId))
        }}>发送私聊邀请</Button> : <Button ref={next} variant="primary" onClick={onClose}>完成</Button>}
      </>}
      {(problem || action.error) && <p className="field-error" role="alert">{problem || action.error}</p>}
    </div>
  </Dialog>
}

export function GroupCreateDialog({ session, spaceId, checkOwner, onClose, onCreate }: {
  session: MessagingSession; spaceId?: string; onClose(): void; onCreate(roomId: string): void
  checkOwner(spaceId: string): void
}) {
  const [name, setName] = useState('')
  const action = useMessagingAction()
  return <Dialog title={spaceId ? '创建关联群' : '创建临时群'} className="space-dialog" onClose={onClose}>
    <form className="space-form" onKeyDown={submitOnEnter} onSubmit={(event) => {
      event.preventDefault()
      if (!name.trim()) return
      let roomId: string
      void action.run(async () => {
        if (spaceId) checkOwner(spaceId)
        const room = await session.call((input) => spaceId ?
          session.bridge.createSpaceRoom({ ...input, space_id: spaceId, name: name.trim() }) :
          session.bridge.createTemporaryRoom({ ...input, name: name.trim() }))
        roomId = room.room_id
        session.refresh()
      }, () => onCreate(roomId))
    }}>
      <Field data-initial-focus label="群名称" value={name} maxLength={100} autoComplete="off" onChange={(event) => setName(event.target.value)} />
      {action.error && <p role="alert" className="field-error">{action.error}</p>}
      <div className="s3-actions"><Button onClick={onClose}>取消</Button>
        <Button variant="primary" type="submit" disabled={!name.trim()} aria-disabled={action.busy}>创建群聊</Button></div>
    </form>
  </Dialog>
}

const inviteState = { active: '有效', expired: '已过期', exhausted: '已用完', revoked: '已撤销' }

export function SpaceInvitations({ session, spaceId, checkOwner, onClose }: {
  session: MessagingSession; spaceId: string; checkOwner(spaceId: string): void; onClose(): void
}) {
  const { bridge } = session
  const invites = useMessagingQuery(session, spaceId, (current) => current.call((input) =>
    bridge.listSpaceInvites({ ...input, space_id: spaceId })))
  const [issued, setIssued] = useState<S3CreatedSpaceInvite>()
  const [creating, setCreating] = useState(false)
  const [repeat, setRepeat] = useState<S3SpaceInvite>()
  const [uses, setUses] = useState('1')
  const [minutes, setMinutes] = useState(String(7 * 24 * 60))
  const [status, setStatus] = useState('')
  const form = useRef<HTMLInputElement>(null)
  const newButton = useRef<HTMLButtonElement>(null)
  const action = useMessagingAction()
  const issuedProjection = invites.value?.find((entry) => entry.invite_id === issued?.invite_id)
  const mayShow = issued && !invites.error && (!issuedProjection || issuedProjection.status === 'active') &&
    Date.parse(issued.expires_at) > Date.now()

  useEffect(() => {
    if (issued) return atDeadline(Date.parse(issued.expires_at), () => setIssued(undefined))
  }, [issued])
  useEffect(() => { if (creating) form.current?.focus() }, [creating])

  function openForm(invite?: S3SpaceInvite) {
    setUses('1')
    setMinutes(String(7 * 24 * 60))
    setRepeat(invite)
    setStatus('')
    action.setError('')
    setCreating(true)
    form.current?.focus()
  }

  async function revoke(inviteId: string) {
    checkOwner(spaceId)
    await session.call((input) => bridge.revokeSpaceInvite({ ...input, space_id: spaceId, invite_id: inviteId }))
    setIssued((current) => current?.invite_id === inviteId ? undefined : current)
    invites.refresh()
  }

  function create(event: FormEvent) {
    event.preventDefault()
    const maxUses = Number(uses)
    const ttlMinutes = Number(minutes)
    if (!Number.isInteger(maxUses) || maxUses < 1 || maxUses > 100 ||
      !Number.isInteger(ttlMinutes) || ttlMinutes < 10 || ttlMinutes > 43_200) {
      action.setError('使用次数为 1 至 100，时长为 10 分钟至 30 天。')
      return
    }
    void action.run(async () => {
      if (repeat?.status === 'active') {
        await revoke(repeat.invite_id)
        setRepeat(undefined)
        setStatus('旧邀请已撤销。')
      }
      checkOwner(spaceId)
      const next = await session.call((input) => bridge.createS3SpaceInvite({
        ...input, space_id: spaceId, options: { max_uses: maxUses, ttl_seconds: ttlMinutes * 60 },
      }))
      if (!(Date.parse(next.expires_at) > Date.now())) throw new MessagingError('REASON_SPACE_INVITE_EXPIRED')
      setIssued(next)
      invites.refresh()
    }, () => {
      setCreating(false)
      setRepeat(undefined)
      setStatus('已创建邀请。')
      requestAnimationFrame(() => newButton.current?.focus())
    })
  }

  return <Dialog title="空间邀请" className="space-dialog" onClose={onClose}>
    <div className="space-form">
      <Button ref={newButton} data-initial-focus aria-disabled={action.busy} onClick={() => { if (!action.busy) openForm() }}>创建空间邀请</Button>
      {creating && <form className="s3-form" onKeyDown={submitOnEnter} onSubmit={create}>
        {repeat && <p>{repeat.status === 'active' ? '重发会撤销旧邀请并生成新码。' : '重发将生成新码。'}</p>}
        <Field ref={form} label="使用次数" type="number" min={1} max={100} step={1} required value={uses}
          onChange={(event) => setUses(event.target.value)} />
        <Field label="有效分钟数" type="number" min={10} max={43_200} step={1} required value={minutes}
          onChange={(event) => setMinutes(event.target.value)} />
        <div className="s3-actions">
          <Button onClick={() => { setCreating(false); newButton.current?.focus() }}>取消</Button>
          <Button type="submit" variant="primary" aria-disabled={action.busy}>生成邀请</Button>
        </div>
      </form>}
      {mayShow && <SharedCode key={issued.invite_id} label="空间邀请链接"
        value={`evernet://space-invite?v=1&code=${encodeURIComponent(issued.code)}`}
        validate={() => { if (!(Date.parse(issued.expires_at) > Date.now())) throw new Error() }} />}
      <p role="status" className="dialog-note">{status}</p>
      {(action.error || invites.error) && <p role="alert" className="field-error">{action.error || invites.error}</p>}
      {invites.error && <Button onClick={invites.refresh}>重试读取邀请</Button>}
      {invites.value?.length ? <ul className="s3-list" aria-label="空间邀请列表">{invites.value.map((invite) => <li key={invite.invite_id}>
        <p>{inviteState[invite.status]} · {invite.used_count}/{invite.max_uses} 次</p>
        <p>到期 {formatDeadline(invite.expires_at)}</p>
        <div className="s3-actions">
          {invite.status === 'active' && <Button aria-disabled={action.busy} onClick={() => {
            void action.run(() => revoke(invite.invite_id), () => { setStatus('已撤销邀请。'); newButton.current?.focus() })
          }}>撤销邀请</Button>}
          <Button aria-disabled={action.busy} onClick={() => { if (!action.busy) openForm(invite) }}>重发邀请</Button>
        </div>
      </li>)}</ul> : invites.value && <p>暂无空间邀请</p>}
    </div>
  </Dialog>
}
