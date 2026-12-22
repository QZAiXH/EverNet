import { CircleAlert, Send } from 'lucide-react'
import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import type { S3ChatAction, S3MatrixEventId, S3Page, S3PrivateUnread, S3RecoveryResult, S3Room, S3RoomInvite, S3TimelineItem } from '@evernet/shared-ts'
import { AttachmentCard, AttachmentComposer, useAttachments } from './s4-attachments'
import { Button, submitOnEnter } from './ui'
import { useConfirmation, useMessagingAction } from './s3-controls'
import { actionIdentity, hasMembershipEvent, MessagingError, messagingError, readMessagingPages, readRooms, roomScope, s3PageSize, sendBlock, useMessagingQuery } from './s3-session'
import type { MessagingSession, PendingOperation, UnconfirmedOperation } from './s3-session'

const keyRecoveryCopy = {
  local_present: '本机已有密钥',
  restored_from_backup: '已从备份恢复密钥',
  missing_recovery_key: '缺少恢复密钥',
  backup_unavailable: '备份暂不可用',
}

const ciphertextCopy = {
  present_decrypted: '密文存在且已解密',
  present_undecryptable: '密文存在，暂无法解密',
  absent_or_redacted: '密文不存在或消息已撤回',
}

const actionLabel = { text: '消息', reply: '回复', edit: '编辑', redact: '撤回' }
const pendingReason = { unverified: '尚未核验', key_changed: '主公钥已变更', no_trusted_device: '没有可信设备' }
const staleSelection = (label: string) => new MessagingError('REASON_NOT_FOUND', `所选${label}已变更，请重新选择。`)
export type PrivateReadReceipt = { scope: string; revision: number; value: S3PrivateUnread }

function operationId() {
  const bytes = crypto.getRandomValues(new Uint8Array(16))
  bytes[6] = (bytes[6] & 15) | 64
  bytes[8] = (bytes[8] & 63) | 128
  const token = Array.from(bytes, (value) => value.toString(16).padStart(2, '0')).join('')
  return `${token.slice(0, 8)}-${token.slice(8, 12)}-${token.slice(12, 16)}-${token.slice(16, 20)}-${token.slice(20)}`
}

function originalOperation(bridge: MessagingSession['bridge'], scope: string, room_id: string, action: S3ChatAction): UnconfirmedOperation {
  const operation_id = operationId()
  return { scope, operation_id, action: actionIdentity(action), state: 'sending',
    submit: (input) => bridge.sendChatOperation({ ...input, room_id, operation_id, action }) }
}

export function S3RoomStage({ room, invitation, selectedInvitation, selectInvitation, session, mxid, connected, offline, canQueue, authorized, frozen,
  openContact, mayLeave, onPrivateRead, readVisible, getChatHeading, verifiedInvitation }: {
  room: S3Room; invitation?: S3RoomInvite; session: MessagingSession; mxid: string; connected: boolean; frozen: boolean; readVisible: boolean
  offline: boolean; canQueue: boolean; authorized: boolean
  openContact(mxid: string, control: HTMLElement): void; mayLeave: boolean
  selectedInvitation?: S3MatrixEventId; selectInvitation(): void
  onPrivateRead(receipt: PrivateReadReceipt): void
  getChatHeading(): HTMLElement | null
  verifiedInvitation: boolean
}) {
  const feedback = useMessagingAction()
  const heading = useRef<HTMLParagraphElement>(null)
  const confirmation = useConfirmation(() => heading.current ?? getChatHeading())
  const isFrozen = frozen || (room.kind !== 'dm' && room.send.state === 'frozen')
  const block = !isFrozen && !authorized ? '正在核实空间成员资格、群绑定和发送代次，确认前暂不可发送。' :
    sendBlock(room, canQueue, frozen)
  const rotating = canQueue && !isFrozen && room.kind !== 'dm' && room.send.state === 'rotating_keys'
  const { bridge } = session
  const roomId = room.room_id
  const scopeKey = session.rooms.chatScope(room)

  if (!hasMembershipEvent(room)) {
    return <p className="s3-room-status" role="status">正在核实会话成员身份，确认前暂不可操作。</p>
  }

  async function handleInvite(accept: boolean, eventId: S3MatrixEventId) {
    try {
      const current = await readRooms(session)
      const invited = current.items.find((entry) => entry.room_id === roomId)
      if (invited?.membership !== 'invited' || invited.invite_event_id !== eventId) throw staleSelection('邀请')
      session.checkMembershipAction(room, mxid)
      if (accept && !mayAcceptInvite(invited, verifiedInvitation)) throw new MessagingError('REASON_FORBIDDEN')
      const input = { room_id: roomId, invite_event_id: eventId }
      if (accept) await session.call((scope) => bridge.acceptRoomInvite({ ...scope, ...input }))
      else await session.call((scope) => bridge.declineRoomInvite({ ...scope, ...input }))
    } finally { session.refresh() }
  }

  function confirmLeave(control: HTMLElement) {
    if (room.membership !== 'joined') return
    const join = room.join_event_id
    confirmation.set({ title: '退出群聊', description: `确定退出「${room.name || roomId}」？此操作只退出群聊。`, label: '确认退群', control,
      async submit() {
        try {
          const current = (await readRooms(session)).items.find((entry) => entry.room_id === roomId)
          if (!current || roomScope(current) !== roomScope(room)) throw staleSelection('入群记录')
          if (current.kind === 'space_room') await session.members.read(current.space_id)
          session.checkMembershipAction(room, mxid, 'member')
          await session.call((scope) => bridge.leaveRoom({ ...scope, room_id: roomId, join_event_id: join }))
        } finally { session.refresh() }
      },
    })
  }

  return <>
    <section className="s3-room-status" aria-label="会话状态">
      <p ref={heading} tabIndex={-1} role="status">{block}</p>
      {!isFrozen && !authorized && <Button onClick={session.refresh}>重新核实授权</Button>}
      {offline && <p>{canQueue && !block ? '已离线，消息会在本机排队，重连并核验后发出。' : '已离线，重连后更新消息。'}</p>}
      {room.kind === 'space_room' && <p>空间关联群</p>}
      {room.kind === 'temporary_group' && <p>临时群</p>}
      {room.kind === 'dm' && room.trust.state !== 'verified' &&
        <Button onClick={(event) => openContact(room.peer_mxid, event.currentTarget)}>核验对方名片</Button>}
      {room.kind !== 'dm' && !isFrozen && room.send.state === 'pending_verification' &&
        <ul className="s3-checks">{room.send.pending_members.map(({ mxid, reason }) => <li key={mxid}>
          <span>{mxid} · {pendingReason[reason]}</span>
          <Button onClick={(event) => openContact(mxid, event.currentTarget)}>核验 {mxid}</Button>
        </li>)}</ul>}
      {room.membership === 'invited' && <>
        {invitation && invitation.invite_event_id === room.invite_event_id && <p>邀请者 {invitation.inviter_mxid}</p>}
        {selectedInvitation === room.invite_event_id ? <div className="s3-actions" key={room.invite_event_id}>
          <Button variant="primary" disabled={!connected || isFrozen || !mayAcceptInvite(room, verifiedInvitation) || feedback.busy}
            onClick={() => void feedback.run(() => handleInvite(true, room.invite_event_id), () => heading.current?.focus())}>接受邀请</Button>
          <Button disabled={!connected || isFrozen || feedback.busy}
            onClick={() => void feedback.run(() => handleInvite(false, room.invite_event_id), () => heading.current?.focus())}>拒绝邀请</Button>
        </div> : <Button onClick={() => { selectInvitation(); heading.current?.focus() }}>选择当前邀请</Button>}
      </>}
      {room.kind !== 'dm' && room.membership === 'joined' && mayLeave &&
        <Button disabled={!connected || isFrozen} onClick={(event) => confirmLeave(event.currentTarget)}>退出群聊</Button>}
      {feedback.error && <p role="alert" className="field-error">{feedback.error}</p>}
    </section>
    {room.membership === 'joined' && <JoinedChat key={scopeKey} scopeKey={scopeKey} room={room} session={session} mxid={mxid}
      blocked={block} rotating={rotating} offline={offline} readVisible={readVisible} onPrivateRead={onPrivateRead} />}
    {confirmation.dialog}
  </>
}

function mayAcceptInvite(room: S3Room, verifiedInvitation: boolean) {
  return room.kind !== 'dm' || (room.membership === 'invited' && room.trust.state !== 'invalidated' &&
    (room.trust.invite_event_id === undefined || room.trust.invite_event_id === room.invite_event_id) &&
    (room.trust.state === 'pending_join' ||
      (room.trust.state === 'pending_verification' && (room.trust.local_verified || verifiedInvitation))))
}

function HistoryControls({ room, scopeKey, session, mxid, offline, clearing, clearHistory }: {
  room: S3Room; scopeKey: string; session: MessagingSession; mxid: string; offline: boolean; clearing: boolean
  clearHistory(control: HTMLElement, onCleared: () => void): void
}) {
  const roomId = room.room_id
  const history = session.history(roomId)
  const historyVersion = history.version
  const direct = history.direct
  const [recovery, setRecovery] = useState<S3RecoveryResult>()
  const historyAction = useMessagingAction()
  function authorized() {
    return room.kind !== 'dm' || Boolean(direct && direct === history.direct && direct.scope === scopeKey && direct.peer !== mxid &&
      historyVersion === history.version && session.online && session.rooms.confirmedConnection === session.connection &&
      session.currentRoom(room))
  }
  const canRestore = !offline && !clearing && !historyAction.busy && authorized()
  function restoreHistory(cursor?: string) {
    if (!canRestore || !authorized()) return
    void historyAction.run(async () => {
      const finish = history.beginRestore()
      try {
        const { value: result, revision } = await session.read((input) => session.bridge.restoreRoomHistory({
          ...input, ...s3PageSize, room_id: roomId, ...(cursor ? { cursor } : {}),
        }), { resource: `restore/${roomId}`, isCurrent: room.kind === 'dm' ? () => direct === history.direct : undefined })
        if (result.room_id !== roomId) throw new MessagingError('REASON_INVALID_REQUEST')
        if (historyVersion !== history.version || session.clearing.has(roomId) || direct !== history.direct) return
        history.restore(revision, result.ciphertext_status)
        setRecovery(result)
      } finally {
        finish()
      }
    })
  }
  return <div className="s3-history" aria-label="本机历史">
    <div className="s3-actions">
      <Button disabled={clearing || historyAction.busy}
        onClick={(event) => clearHistory(event.currentTarget, () => setRecovery(undefined))}>清理本机历史</Button>
      <Button aria-disabled={!canRestore} onClick={() => restoreHistory()}>恢复本机历史</Button>
      {recovery?.next_cursor && <Button aria-disabled={!canRestore}
        onClick={() => restoreHistory(recovery.next_cursor!)}>继续恢复</Button>}
    </div>
    {recovery && <dl className="s3-recovery" aria-live="polite">
      <dt>密钥状态</dt><dd>{keyRecoveryCopy[recovery.key_recovery] ?? '未确认密钥状态'}</dd>
      <dt>密文状态</dt><dd>{ciphertextCopy[recovery.ciphertext_status]}</dd>
    </dl>}
    {historyAction.error && <p role="alert" className="field-error">{historyAction.error}</p>}
  </div>
}

function JoinedChat({ room, scopeKey, session, mxid, blocked, rotating, offline, readVisible, onPrivateRead }: {
  room: S3Room; scopeKey: string; session: MessagingSession; mxid: string; blocked?: string; rotating: boolean; offline: boolean; readVisible: boolean
  onPrivateRead(receipt: PrivateReadReceipt): void
}) {
  const roomId = room.room_id
  const membershipId = room.kind === 'space_room' ? session.spaceAccess(room, mxid).membershipId : undefined
  const [pages, setPages] = useState(1)
  const history = session.history(roomId)
  const historyVersion = history.version
  const [draft, setDraft] = useState(() => session.drafts.get(scopeKey) ?? '')
  const [queueDraft, setQueueDraft] = useState(false)
  const composingQueued = rotating && queueDraft
  const [target, setTarget] = useState<{ kind: 'reply' | 'edit'; eventId: S3MatrixEventId }>()
  const [queueMessage, setQueueMessage] = useState('')
  const [clearing, setClearing] = useState(() => session.clearing.has(roomId))
  const [focused, setFocused] = useState(() => document.visibilityState === 'visible' && document.hasFocus())
  const [operationError, setOperationError] = useState<{ id: string; message: string }>()
  const field = useRef<HTMLTextAreaElement>(null)
  const chat = useRef<HTMLDivElement>(null)
  const confirmation = useConfirmation(() => field.current?.disabled ? chat.current : field.current)
  const markRequested = useRef<S3MatrixEventId>(undefined)
  const blockId = useId()
  const currentBlock = useRef(Boolean(blocked))
  const retryBlock = useRef(true)
  useLayoutEffect(() => {
    currentBlock.current = Boolean(blocked && !composingQueued)
    retryBlock.current = Boolean(blocked && !rotating)
    if (!rotating) setQueueDraft(false)
    return () => { currentBlock.current = true; retryBlock.current = true }
  }, [blocked, rotating, composingQueued])
  useLayoutEffect(() => {
    if (composingQueued) field.current?.focus()
  }, [composingQueued])
  const { bridge, drafts } = session
  const { operations } = history
  useLayoutEffect(() => {
    if (!clearing) return
    const release = () => {
      if (session.clearing.has(roomId)) return
      setClearing(false)
      if (!target) setDraft(drafts.get(scopeKey) ?? '')
    }
    release()
    return session.subscribe(release)
  }, [clearing, session, roomId, drafts, scopeKey, target])
  const timeline = useMessagingQuery<S3Page<S3TimelineItem>>(session, `${scopeKey}/${historyVersion}`,
    (current, progress) => {
      const connection = current.connection
      const liveRound = history.liveRound
      const direct = history.direct?.scope === scopeKey && history.direct.peer !== mxid ? history.direct : undefined
      const authorizedAtStart = direct && current.online && current.currentRoom(room)
      const seen = pages > 1 ? new Set<S3MatrixEventId>() : undefined
      const groupRead = room.kind !== 'dm' ? history.beginGroupRead(mxid, room, seen) : undefined
      const matchingDirect = () => direct && direct === history.direct && liveRound !== undefined && liveRound === history.liveRound &&
        historyVersion === history.version ? direct : undefined
      function pageAccess() {
        if (room.kind !== 'dm') return 'current'
        if (!current.online || connection !== current.connection) return 'stale'
        return authorizedAtStart && direct === history.direct && current.rooms.confirmedConnection === connection &&
          current.currentRoom(room) ? 'current' : 'restricted'
      }
      const reading = readMessagingPages(current, (input) => bridge.listTimeline({ ...input, room_id: roomId }), {
        resource: `timeline/${roomId}`, pageCount: pages, boundary: (item) => history.atBoundary(item.event_id, room.kind !== 'dm'),
        acceptLate(response, beforeRequest) {
          if (response.ok) history.observe(response.value.items, response.revision, mxid, matchingDirect(), beforeRequest, seen)
          return false
        },
        onPage(items, revision) {
          const scope = matchingDirect()
          const latestGroup = groupRead?.page(items.length, revision)
          history.observe(items, revision, mxid, scope, false, seen, latestGroup)
          progress()
          history.confirm(items, revision, historyVersion, pageAccess(), scope, pages === 1)
        },
        onComplete(items) {
          if (groupRead && current.currentRoom(room)) groupRead.complete(items)
          history.loaded(scopeKey, historyVersion, items)
        },
        onError(error) {
          progress()
          history.failed(historyVersion, error)
        },
      })
      return groupRead ? reading.finally(groupRead.finish) : reading
    },
    { paused: clearing, pages, retainOnUnavailable: true, sanitize: history.sanitize })
  const queue = useMessagingQuery(session, `${scopeKey}/${historyVersion}`, (current) => operations.load(current, scopeKey), { local: true })
  const queueReady = operations.current(queue.value)
  const currentQueue = useRef(queue.value)
  const visible = timeline.value?.items ?? []
  const messages = new Map<S3MatrixEventId, S3TimelineItem>()
  for (const item of visible) {
    if (!messages.has(item.event_id) || item.kind === 'redacted') messages.set(item.event_id, item)
  }
  useLayoutEffect(() => {
    currentQueue.current = queue.value
  }, [queue.value])

  useEffect(() => {
    const update = () => setFocused(document.visibilityState === 'visible' && document.hasFocus())
    window.addEventListener('focus', update)
    window.addEventListener('blur', update)
    document.addEventListener('visibilitychange', update)
    return () => {
      window.removeEventListener('focus', update)
      window.removeEventListener('blur', update)
      document.removeEventListener('visibilitychange', update)
    }
  }, [])

  const attachments = useAttachments(session, roomId, historyVersion, visible, clearing || offline)
  const latest = visible.find((item) => item.kind === 'message')?.event_id
  useEffect(() => {
    if (!readVisible || clearing || confirmation.open || !focused || !latest || !room.unread.unread_count ||
      latest === markRequested.current || latest === room.unread.last_read_event_id) return
    markRequested.current = latest
    void session.read((scope) => bridge.markReadPrivately({ ...scope, room_id: roomId, event_id: latest }),
      { resource: `private-read/${scopeKey}` })
      .then(({ value, revision }) => {
        onPrivateRead({ scope: scopeKey, revision, value })
        session.refresh()
      })
      .catch(() => { if (markRequested.current === latest) markRequested.current = undefined })
  }, [session, bridge, roomId, latest, focused, room.unread.unread_count, room.unread.last_read_event_id,
    timeline.value, scopeKey, onPrivateRead, confirmation.open, clearing, readVisible])

  useLayoutEffect(() => {
    const input = field.current!
    if (!CSS.supports('field-sizing', 'content')) {
      input.style.height = 'auto'
      input.style.height = `${input.scrollHeight + 2}px`
    }
  }, [draft])

  const targetHidden = target && (history.hidden(target.eventId) || (target.kind === 'edit' && attachments.cards.has(target.eventId)))
  const activeTarget = target && !targetHidden && messages.get(target.eventId)?.kind === 'message' ? target : undefined
  useLayoutEffect(() => {
    if (targetHidden) {
      setTarget(undefined)
      setDraft(drafts.get(scopeKey) ?? '')
    } else if (target?.kind === 'edit' && timeline.value && !activeTarget) setDraft('')
  }, [target, timeline.value, activeTarget, targetHidden, drafts, scopeKey])
  function invalidRequest(entry: PendingOperation) {
    return entry.state === 'failed' && entry.reason === 'REASON_INVALID_REQUEST'
  }
  function checkOnly(entry: PendingOperation) {
    return entry.scope !== scopeKey || operations.awaitingOrigin(entry) || invalidRequest(entry) ||
      (entry.action.kind !== 'text' && history.redacted(entry.action.target_event_id))
  }
  function visibleEntry(entry: PendingOperation) {
    if (entry.action.kind === 'edit' && history.redacted(entry.action.target_event_id)) return false
    return operations.visible(entry) && (checkOnly(entry) ? queue.value !== undefined :
      entry.action.kind === 'text' || (queue.value !== undefined && !history.hidden(entry.action.target_event_id)))
  }
  const entries = Array.from(operations.pending.values()).filter(visibleEntry)
  function canSend(action: S3ChatAction) {
    if (currentBlock.current || !session.canSubmit(room, mxid, membershipId, composingQueued) || historyVersion !== history.version ||
      !history.canTarget(scopeKey, mxid, action)) return false
    return action.kind === 'text' ? drafts.get(scopeKey) === action.text :
      operations.current(currentQueue.current) && !operations.hasTarget(action.target_event_id, action.kind)
  }

  function send(action: S3ChatAction) {
    if (!canSend(action)) return
    const entry = originalOperation(bridge, scopeKey, roomId, action)
    if (action.kind === 'text') drafts.delete(scopeKey)
    setDraft(drafts.get(scopeKey) ?? '')
    setTarget(undefined)
    setQueueMessage('')
    setOperationError(undefined)
    void operations.execute(session, entry, false).catch((error) =>
      setOperationError({ id: entry.operation_id, message: messagingError(error) }))
    field.current?.focus()
  }

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!draft.trim() || new TextEncoder().encode(draft).length > 8192 || (target && !activeTarget)) return
    const text = draft
    send(activeTarget ? { kind: activeTarget.kind, target_event_id: activeTarget.eventId, text } : { kind: 'text', text })
  }

  function confirmRedact(eventId: S3MatrixEventId, control: HTMLElement) {
    confirmation.set({
      title: '撤回消息', label: '确认撤回', description: '确定撤回这条消息？', control,
      invalidated: () => history.hidden(eventId) || historyVersion !== history.version || operations.hasTarget(eventId, 'redact'),
      async submit() {
        const action = { kind: 'redact', target_event_id: eventId } as const
        if (!canSend(action)) throw new MessagingError('REASON_FORBIDDEN')
        send(action)
      },
    })
  }

  async function updateOperation(entry: PendingOperation, cancel: boolean) {
    setQueueMessage('')
    setOperationError(undefined)
    try {
      const check = !cancel && operations.rechecking(entry)
      const request = check ? await check : currentQueue.current
      if (!session.currentRoom(room) || historyVersion !== history.version || !operations.current(request) ||
        operations.pending.get(entry.operation_id) !== entry || operations.inFlight.has(entry.operation_id) || !visibleEntry(entry)) return
      if (!cancel && (checkOnly(entry) || (entry.state !== 'failed' && entry.state !== 'unknown') ||
        ('request' in entry && entry.request !== request) || retryBlock.current ||
        !session.canSubmit(room, mxid, membershipId, rotating) ||
        !history.canTarget(scopeKey, mxid, entry.action))) return
      const state = await operations.execute(session, entry, cancel)
      if (cancel) {
        const sent = entry.action.kind === 'redact' ? '撤回已由服务确认。' : '消息已由服务确认，可在时间线上撤回。'
        setQueueMessage(state === 'sent' ? sent : state === 'cancelled' ? '已取消发送。' :
          state === 'missing' ? '未找到对应的发送记录，已移除本机重试项。' : '')
      }
      chat.current?.focus({ preventScroll: true })
    } catch (error) {
      setOperationError({ id: entry.operation_id, message: messagingError(error) })
    }
  }

  function clearHistory(control: HTMLElement, onCleared: () => void) {
    confirmation.set({ title: '清理本机历史', label: '确认清理', control,
      description: '清理本机的聊天记录。之后可以主动尝试恢复仍有权读取的消息。',
      async submit() {
        if (session.clearing.has(roomId)) return
        session.clearing.add(roomId)
        setClearing(true)
        try {
          const { value: result, revision } = await session.read((input) => bridge.clearRoomHistory({ ...input, room_id: roomId }),
            { acceptLate: (response) => response.ok && response.value.room_id === roomId && session.clearing.has(roomId) })
          if (result.room_id !== roomId) throw new MessagingError('REASON_INVALID_REQUEST')
          history.clear(result.boundary_event_id, revision)
          onCleared()
          setTarget(undefined)
          setDraft('')
          drafts.delete(scopeKey)
          setPages(1)
        } finally {
          session.clearing.delete(roomId)
          setClearing(false)
          session.refresh()
        }
      },
    })
  }

  const noSubmit = Boolean((blocked && !composingQueued) || clearing)
  const unique = Array.from(messages.values()).reverse()
  return <>
    <HistoryControls key={`history-${history.directVersion}`} room={room} scopeKey={scopeKey} session={session} mxid={mxid}
      offline={offline} clearing={clearing} clearHistory={clearHistory} />
    <div className="s3-messages" ref={chat} tabIndex={-1} aria-label="会话时间线">
      {attachments.error && <p role="alert" className="field-error">附件读取失败 <Button onClick={attachments.refresh}>重试读取附件</Button></p>}
      {timeline.error && <div role="alert">{timeline.error} <Button disabled={offline || clearing} onClick={timeline.refresh}>重试读取消息</Button></div>}
      {timeline.value?.next_cursor && <Button disabled={offline || clearing} onClick={() => setPages((count) => count + 1)}>加载较早消息</Button>}
      {unique.length > 0 ? <ol className="message-list" aria-label="聊天消息">
        {unique.map((message) => <ChatMessage key={message.event_id} message={message} mxid={mxid}
          attachments={attachments}
          blocked={(kind) => noSubmit || !queueReady || operations.hasTarget(message.event_id, kind)}
          onTarget={(kind) => {
            setTarget({ kind, eventId: message.event_id })
            setDraft(kind === 'edit' && message.kind === 'message' ? message.text : '')
            field.current?.focus()
          }}
          onRedact={(control) => confirmRedact(message.event_id, control)} />)}
      </ol> : <p className="sidebar-empty">{clearing ? '正在清理本机历史…' : timeline.value ? '暂无消息' :
        offline ? '重连后可读取消息。' : timeline.error ? '消息暂不可用。' : '正在读取消息…'}</p>}
      {entries.length > 0 && <ul className="s3-queue" aria-label="发送队列">{entries.map((entry) => {
        const restricted = checkOnly(entry)
        const failed = !restricted && (entry.state === 'unknown' || (entry.state === 'failed' && (!queueReady || entry.request === queue.value)))
        const locked = clearing || operations.inFlight.has(entry.operation_id)
        const retryLocked = locked || (!queueReady && !operations.rechecking(entry))
        const canRetry = history.canTarget(scopeKey, mxid, entry.action)
        const unloaded = entry.action.kind !== 'text' && !history.hidden(entry.action.target_event_id) && !messages.has(entry.action.target_event_id) &&
          timeline.value?.next_cursor !== null
        return <li key={entry.operation_id} className="s3-actions">
          <span role="status" className={failed ? 'field-error' : ''}>{failed && <CircleAlert size={15} aria-hidden />}
            {invalidRequest(entry) ? '原发送请求已失效，可核对或取消。' :
              entry.scope !== scopeKey ? '上次加入时的操作仍未确认，可核对或取消。' : restricted ? '操作仍未确认，可核对或取消。' :
              failed ? `${actionLabel[entry.action.kind]}发送未确认` : entry.state === 'sending' ? `${actionLabel[entry.action.kind]}发送中…` : '正在核对发送状态…'}
          </span>
          {(restricted || entry.state === 'reconciling') &&
            <Button disabled={locked || !queueReady} onClick={queue.refresh}>核对发送状态</Button>}
          {failed && entry.state === 'failed' && entry.reason && <span>{messagingError(new MessagingError(entry.reason))}</span>}
          {failed && !canRetry && <span>{unloaded ? '请先加载目标消息，再重试。' : '目标消息已不可用。'}</span>}
          {failed && (canRetry || unloaded) &&
            <Button disabled={Boolean(blocked) || retryLocked || !canRetry} onClick={() => void updateOperation(entry, false)}>重试发送</Button>}
          {failed && canRetry && rotating &&
            <Button disabled={retryLocked} onClick={() => void updateOperation(entry, false)}>排队重试</Button>}
          <Button disabled={locked || !queueReady} onClick={() => void updateOperation(entry, true)}>取消发送</Button>
        </li>
      })}</ul>}
      {queue.error && <p role="alert">{queue.error} <Button onClick={queue.refresh}>重试读取队列</Button></p>}
      <p role="status">{queueMessage}</p>
      {operationError && entries.some((entry) => entry.operation_id === operationError.id) &&
        <p role="alert" className="field-error">{operationError.message}</p>}
    </div>
    <div className="composer">
      {rotating && <div className="s3-actions">
        <span>可先在本机排队，核验并换钥后发出。</span>
        {!composingQueued && <Button onClick={() => setQueueDraft(true)}>撰写待发消息</Button>}
      </div>}
      {target && <div className="s3-actions">
        <span>{activeTarget ? target.kind === 'edit' ? '正在编辑消息' : '正在回复消息' : '目标消息已不可用'}</span>
        <Button onClick={() => { setTarget(undefined); setDraft(drafts.get(scopeKey) ?? ''); field.current?.focus() }}>取消{target.kind === 'edit' ? '编辑' : '回复'}</Button>
      </div>}
      {attachments.bridge?.chooseS4File && <AttachmentComposer session={session} roomId={roomId} operationId={operationId}
        disabled={Boolean(blocked || offline || clearing || target)}
        canSend={() => session.online && historyVersion === history.version && session.canSubmit(room, mxid, membershipId, false)} />}
      <form aria-label="消息输入" onKeyDown={submitOnEnter} onSubmit={submit}>
        <label className="sr-only" htmlFor={blockId}>{composingQueued ? '待发消息' : '消息'}</label>
        <textarea ref={field} id={blockId} rows={1} placeholder={`发送消息至 ${room.name || roomId}`}
          value={target && !activeTarget && target.kind === 'edit' ? '' : draft}
          disabled={Boolean((blocked && !composingQueued) || clearing)} maxLength={8192}
          onChange={(event) => {
            const value = event.target.value
            if (!target) drafts.set(scopeKey, value)
            setDraft(value)
          }} />
        <Button variant="primary" type="submit" aria-label={composingQueued ? '加入发送队列' : '发送消息'}
          disabled={noSubmit || !draft.trim() || new TextEncoder().encode(draft).length > 8192 ||
            Boolean(target && (!activeTarget || !queueReady || operations.hasTarget(target.eventId, target.kind)))}><Send aria-hidden /></Button>
      </form>
      <p className="composer-hint">{new TextEncoder().encode(draft).length > 8192
        ? '消息过长，最多可发送 8192 字节。' : composingQueued ? 'Enter 加入发送队列 · Shift+Enter 换行' : 'Enter 提交 · Shift+Enter 换行'}</p>
    </div>
    {confirmation.dialog}
  </>
}

function ChatMessage({ message, mxid, blocked, onTarget, onRedact, attachments }: {
  attachments: ReturnType<typeof useAttachments>
  message: S3TimelineItem; mxid: string; blocked(kind: 'reply' | 'edit' | 'redact'): boolean
  onTarget(kind: 'reply' | 'edit'): void; onRedact(control: HTMLElement): void
}) {
  const card = message.kind === 'message' && attachments.cards.get(message.event_id)
  return <li>
    <div><strong>{message.sender_mxid}</strong><span>{new Date(message.timestamp_ms).toLocaleTimeString('zh-CN', {
      hour: '2-digit', minute: '2-digit',
    })}</span>{message.kind === 'message' && message.edited && <span>已编辑</span>}</div>
    {card ? <AttachmentCard key={card.source_id} card={card} session={attachments.session}
      roomId={attachments.roomId} own={message.sender_mxid === mxid} blocked={blocked('redact')} /> :
      <p>{message.kind === 'message' ? message.text : message.kind === 'redacted' ? '消息已撤回' : '消息暂无法解密'}</p>}
    {message.kind === 'message' && <div className="s3-actions">
      <Button variant="ghost" disabled={blocked('reply')} onClick={() => onTarget('reply')}>回复</Button>
      {!card && !attachments.unresolved(message.event_id) && message.sender_mxid === mxid && <>
        <Button variant="ghost" disabled={blocked('edit')} onClick={() => onTarget('edit')}>编辑</Button>
        <Button variant="ghost" disabled={blocked('redact')} onClick={(event) => onRedact(event.currentTarget)}>撤回</Button>
      </>}
    </div>}
  </li>
}
