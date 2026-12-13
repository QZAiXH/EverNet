import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { S3Bridge, S3ChatAction, S3MatrixEventId, S3Operation, S3Page, S3PageRequest, S3Reason, S3Result, S3Room, S3RoomMembership, S3SessionInput } from '@evernet/shared-ts'
import type { S3DepartureResult, S3RecoveryResult, S3RoomMember, S3SpaceDeparture, S3SpaceMember, S3SpaceRoom, S3TimelineItem } from '@evernet/shared-ts'
import { s2Error } from './s2'

export const s3PageSize = { limit: 12, max_bytes: 96 * 1024 }

class Superseded extends Error {}
class ForeignSession extends Superseded {}

export class MessagingError extends Error {
  constructor(readonly reason: S3Reason | 'stale_session', message?: string) {
    super(message ?? (reason === 'stale_session' ? '会话已变更，请重新打开。' :
      reason === 'REASON_SPACE_MEMBERSHIP_REVOKED' ? '空间授权已撤。' : s2Error(reason)))
  }
}

export function messagingError(error: unknown) {
  return error instanceof MessagingError ? error.message : '聊天操作暂未确认，请刷新后重试。'
}

export function actionIdentity(action: S3ChatAction) {
  return action.kind === 'text' ? { kind: 'text' as const } :
    { kind: action.kind, target_event_id: action.target_event_id }
}

type OperationIdentity = {
  scope: string
  operation_id: string
  action: ReturnType<typeof actionIdentity>
}

type QueueRead = {
  scope: string
  request: number
  hiddenThrough: number
  state: 'reading' | 'interrupted' | 'complete' | 'ignored'
  coveredBy?: { scope: string; firstQueueRequest: number; revision: number }
}

type OperationOrigin = {
  scope: string
  firstQueueRequest?: number
  earlierReads?: QueueRead[]
}

type OperationOutcome = 'sent' | 'cancelled' | 'missing'

export type UnconfirmedOperation = OperationIdentity & {
  state: 'sending' | 'unknown'
  submit: ((input: S3SessionInput) => Promise<S3Result<S3Operation>>) | undefined
}

export type PendingOperation = UnconfirmedOperation | (OperationIdentity & {
  revision: number
  request: number
  retryAfter?: number
  state: 'sending' | 'reconciling' | 'failed'
  reason?: S3Reason
})

function sameAction(left: OperationIdentity['action'], right: S3ChatAction) {
  return left.kind === 'text' ? right.kind === 'text' :
    left.kind === right.kind && left.target_event_id === right.target_event_id
}

function trackOperations(roomId: string, changed: () => void, redact: (eventId: S3MatrixEventId, revision: number) => void) {
  const pending = new Map<string, PendingOperation>()
  const settled = new Map<string, OperationOutcome | { echo: S3MatrixEventId }>()
  const confirmations = new Map<S3MatrixEventId, string | null>()
  const inFlight = new Set<string>()
  const unaccepted = new Set<string>()
  const origins = new Map<string, OperationOrigin>()
  const queueReads = new Set<QueueRead>()
  let sequence = 0
  let scan = 0
  let checking: Promise<number> | undefined
  let cleared = 0
  let clearedAt = -1
  let visibility: 'full' | 'cleared' | 'uncertain' = 'full'

  function settle(id: string, outcome: OperationOutcome | { echo: S3MatrixEventId }) {
    settled.set(id, outcome)
    origins.delete(id)
    unaccepted.delete(id)
    if (pending.delete(id)) changed()
  }

  function confirm(eventId: S3MatrixEventId, id: string) {
    if (!id?.trim() || !eventId?.startsWith('$') || eventId.length < 2) return false
    const previous = confirmations.get(eventId)
    if (previous === undefined) confirmations.set(eventId, id)
    else if (previous !== id) confirmations.set(eventId, null)
    return confirmations.get(eventId) === id
  }

  function observe(item: S3Operation, revision: number, request: number, source: OperationOrigin, updating = false) {
    const id = item.operation_id
    if (item.room_id !== roomId) return
    const outcome = settled.get(id)
    if (outcome) {
      if (typeof outcome === 'string') return
      if (item.state === 'cancelled') settle(id, 'cancelled')
      if (item.state === 'sent' && item.event_id === outcome.echo && confirmations.get(outcome.echo) === id) {
        if (item.action.kind === 'redact') redact(item.action.target_event_id, revision)
        settle(id, 'sent')
      }
      return
    }
    const previous = pending.get(id)
    if (previous && !sameAction(previous.action, item.action)) throw new MessagingError('REASON_INVALID_REQUEST')
    if (item.state === 'sent' && !confirm(item.event_id, id) && item.action.kind === 'redact') {
      item = { room_id: roomId, operation_id: id, action: item.action, state: 'reconciling' }
    }
    if (item.state === 'sent' || item.state === 'cancelled') {
      if (item.state === 'sent' && item.action.kind === 'redact') redact(item.action.target_event_id, revision)
      settle(id, item.state)
      return
    }
    let origin = origins.get(id)
    if (!origin || (origin.firstQueueRequest !== undefined && request < origin.firstQueueRequest)) {
      origin = source
      origins.set(id, origin)
      if (previous && previous.scope !== origin.scope) {
        pending.set(id, { ...previous, scope: origin.scope })
        changed()
      }
    }
    if (request <= cleared || revision < clearedAt) return
    const known = previous && 'revision' in previous ? previous : undefined
    if (known && (revision < known.revision || (revision === known.revision && request < known.request))) return
    if (item.state === 'failed' && revision <= (known?.retryAfter ?? -1)) return
    const retryAfter = item.state === 'reconciling' || (item.state === 'sending' && (updating || known?.retryAfter !== undefined))
      ? revision : undefined
    unaccepted.delete(id)
    pending.set(id, { scope: origin.scope, operation_id: id, action: actionIdentity(item.action),
      revision, request, retryAfter, state: item.state,
      reason: item.state === 'failed' ? item.reason : undefined })
    changed()
  }

  async function readQueue(session: MessagingSession, request: number, scope: string): Promise<number> {
    const read: QueueRead = { scope, request, hiddenThrough: visibility === 'full' ? 0 : cleared, state: 'reading' }
    const earlierReads = [...queueReads]
    queueReads.add(read)
    function complete(revision: number) {
      if (session.clearing.has(roomId)) return
      if (request > cleared || revision < clearedAt) read.state = 'complete'
      if (request !== scan || read.hiddenThrough || !earlierReads.length) return
      const completed = { scope, firstQueueRequest: ++sequence, revision }
      for (const prior of earlierReads) {
        if (prior.state === 'reading' && prior.request > cleared) prior.coveredBy ??= completed
      }
    }
    function page(items: readonly S3Operation[], revision: number) {
      const afterClear = visibility === 'cleared' && request > cleared && revision >= clearedAt
      const source = { scope, firstQueueRequest: request,
        earlierReads: afterClear ? earlierReads.filter((prior) => prior.request > cleared) : earlierReads }
      for (const item of items) {
        if (item.room_id === roomId && item.state === 'sent') confirm(item.event_id, item.operation_id)
      }
      const covered = read.coveredBy
      for (const item of items) {
        const first = origins.get(item.operation_id)?.firstQueueRequest
        const addedLater = covered && revision > covered.revision &&
          (first === undefined || first >= covered.firstQueueRequest)
        observe(item, revision, request, addedLater ? covered : source)
      }
    }
    try {
      await readMessagingPages(session, (input) => {
        if (request !== scan) throw new Superseded()
        return session.bridge.listChatOperations({ ...input, room_id: roomId })
      }, {
        local: true, collect: false, resource: `queue/${roomId}`, onPage: page,
        onComplete(_items, revision) { complete(revision) },
        acceptLate(response, beforeRequest) {
          if (response.ok) {
            page(response.value.items, response.revision)
            if (!beforeRequest && response.value.next_cursor === null) complete(response.revision)
          }
          return false
        },
      })
      if (request !== scan) throw new Superseded()
      for (const [id, entry] of pending) {
        if (entry.state === 'unknown' && !inFlight.has(id)) unaccepted.add(id)
      }
      return request
    } catch (error) {
      if (error instanceof ForeignSession) {
        read.state = 'ignored'
        queueReads.delete(read)
      }
      throw error
    } finally {
      if (read.state === 'reading') read.state = 'interrupted'
      if (queueReads.has(read)) {
        for (const prior of queueReads) {
          if (prior.request > request || prior.request <= read.hiddenThrough) continue
          if (read.state === 'complete') queueReads.delete(prior)
          else if (prior !== read && prior.scope === scope && prior.state === 'interrupted') queueReads.delete(prior)
        }
      }
      if (scan === request) checking = undefined
      else changed()
    }
  }

  return {
    pending, inFlight,
    awaitingOrigin(entry: PendingOperation) {
      let firstGap: QueueRead | undefined
      for (const read of origins.get(entry.operation_id)?.earlierReads ?? []) {
        if (read.state === 'complete') {
          if (firstGap && firstGap.request > read.hiddenThrough) firstGap = undefined
        } else if (read.state !== 'ignored' && read.scope !== entry.scope) firstGap ??= read
      }
      return firstGap !== undefined
    },
    targetRedacted(eventId: S3MatrixEventId) {
      for (const [id, entry] of pending) {
        if (entry.action.kind === 'text' || entry.action.target_event_id !== eventId) continue
        if ('submit' in entry && entry.submit) pending.set(id, { ...entry, submit: undefined })
      }
    },
    echo(id: string, eventId: S3MatrixEventId, revision: number) {
      if (!confirm(eventId, id) || settled.has(id)) return
      const action = pending.get(id)?.action
      if (action?.kind === 'redact') redact(action.target_event_id, revision)
      settle(id, action ? 'sent' : { echo: eventId })
    },
    visible(entry: PendingOperation) { return !('request' in entry) || entry.request > cleared },
    hasTarget(eventId: S3MatrixEventId, kind: S3ChatAction['kind']) {
      for (const { action } of pending.values()) {
        if (action.kind !== 'text' && action.kind === kind && action.target_event_id === eventId) return true
      }
      return false
    },
    current(request?: number) { return request === scan },
    rechecking(entry: PendingOperation) {
      return entry.state === 'unknown' && entry.action.kind === 'text' && unaccepted.has(entry.operation_id) ? checking : undefined
    },
    load(session: MessagingSession, scope: string) {
      for (const [id, entry] of pending) {
        if (entry.scope !== scope && 'submit' in entry && entry.submit) pending.set(id, { ...entry, submit: undefined })
      }
      scan = ++sequence
      checking = readQueue(session, scan, scope)
      changed()
      return checking
    },
    async execute(session: MessagingSession, entry: PendingOperation, cancel: boolean) {
      const id = entry.operation_id
      if (settled.has(id) || inFlight.has(id) || (pending.has(id) && pending.get(id) !== entry)) throw new Superseded()
      const request = ++sequence
      unaccepted.delete(id)
      inFlight.add(id)
      if (!cancel && 'submit' in entry) {
        origins.set(id, { scope: entry.scope })
        pending.set(id, { ...entry, state: 'sending' })
      } else if ('revision' in entry) pending.set(id, { ...entry, request, state: 'reconciling', retryAfter: entry.revision, reason: undefined })
      changed()
      try {
        const { value } = await session.read((scope) => {
          const input = { ...scope, operation_id: id }
          if (cancel) return session.bridge.cancelChatOperation(input)
          if ('submit' in entry) {
            if (!entry.submit) throw new Superseded()
            return entry.submit(scope)
          }
          return session.bridge.retryChatOperation(input)
        }, {
          resource: `operation/${roomId}/${id}`, acceptLate: (response) => response.ok,
          onValue(item, revision) {
            if (item.room_id !== roomId || item.operation_id !== id || !sameAction(entry.action, item.action)) {
              throw new MessagingError('REASON_INVALID_REQUEST')
            }
            observe(item, revision, request, { scope: entry.scope }, cancel || entry.state !== 'sending')
          },
        })
        const outcome = settled.get(id)
        return typeof outcome === 'string' ? outcome : pending.get(id)?.state ?? value.state
      } catch (error) {
        const outcome = settled.get(id)
        if (typeof outcome === 'string') return outcome
        const current = pending.get(id)
        if (current && 'submit' in current) {
          if (cancel && current === entry && current.state === 'unknown' &&
            error instanceof MessagingError && error.reason === 'REASON_NOT_FOUND') {
            settle(id, 'missing')
            return 'missing'
          }
          pending.set(id, { ...current, state: 'unknown' })
        }
        throw error
      } finally {
        inFlight.delete(id)
        checking = undefined
        scan = ++sequence
        changed()
        session.refresh()
      }
    },
    clear(revision: number) {
      cleared = ++sequence
      clearedAt = revision
      visibility = 'cleared'
      scan = cleared
      checking = undefined
      unaccepted.clear()
      for (const [id, entry] of pending) if ('submit' in entry) pending.delete(id)
    },
    beginRestore() {
      if (visibility === 'cleared') visibility = 'uncertain'
    },
    restore() { visibility = 'full' },
  }
}

type RoomIndex = {
  items: S3Room[]
  revisions: Map<string, number>
  pending: Set<string>
  denied: boolean
}

type ReadOptions<Value> = {
  resource?: string
  acceptLate?: (response: S3Result<Value>, beforeRequest: boolean) => boolean
  onValue?: (value: Value, revision: number) => void
  onError?: (error: unknown) => void
}

type AccessList<Item> = {
  get(key: string): readonly Item[] | undefined
  read(key: string, observe?: (items: readonly Item[], revision: number) => void): Promise<readonly Item[]>
}

function roomAuthorization(room: S3Room) {
  return JSON.stringify([roomScope(room), room.kind, room.space_id, room.kind === 'dm'
    ? [room.peer_mxid, room.trust] : [room.send, room.permissions.can_invite]])
}

function trackRooms(publish: (index: RoomIndex) => void) {
  let current: RoomIndex | undefined
  let unavailable = false
  const positions = new Map<string, number>()
  const directJoins = new Map<string, string>()
  let confirmedRevision = -1
  let round = 0
  function rememberDirectJoin(room: S3Room) {
    if (room.kind !== 'dm' || room.membership !== 'joined' || !('join_event_id' in room.trust)) return
    const scope = roomScope(room)
    directJoins.set(scope, JSON.stringify([scope, room.trust.invite_event_id, room.trust.join_event_id]))
  }
  function update(index: RoomIndex) {
    current = index
    publish(index)
  }
  return {
    begin() { return ++round },
    chatScope(room: S3Room) {
      const scope = roomScope(room)
      return directJoins.get(scope) ?? scope
    },
    matches(room: S3Room, online: boolean) {
      const position = positions.get(room.room_id)
      return Boolean(current && position !== undefined && !current.denied && !current.pending.has(room.room_id) &&
        !(online && unavailable) && roomAuthorization(current.items[position]) === roomAuthorization(room))
    },
    unavailable(request: number) {
      if (request === round) unavailable = true
    },
    observe(request: number, items: readonly S3Room[], revision: number) {
      if (!current) return
      let updated = current
      for (const next of items) {
        const position = positions.get(next.room_id)
        if (position === undefined || revision < (current.revisions.get(next.room_id) ?? -1)) continue
        const room = updated.items[position]
        if (roomAuthorization(next) === roomAuthorization(room)) continue
        if (updated === current) updated = { ...current, items: current.items.slice(),
          pending: new Set(current.pending), revisions: new Map(current.revisions) }
        updated.pending.add(next.room_id)
        if (room.membership === 'left' || (next.membership === 'joined' && !sendBlock(next, true, false))) continue
        rememberDirectJoin(next)
        updated.revisions.set(next.room_id, revision)
        updated.items[position] = next
      }
      if (updated === current) return
      if (request !== round) round++
      update(updated)
    },
    acceptsDenial(revision: number) { return revision > confirmedRevision },
    deny(request: number) {
      if (request !== round) round++
      if (current) update({ ...current, denied: true })
    },
    current(request: number) { return request === round },
    restrictTo(revisions: Map<string, number>) {
      if (!current) return
      const items = current.items.filter((room) => revisions.has(room.room_id))
      if (items.length === current.items.length) return
      positions.clear()
      items.forEach((room, position) => positions.set(room.room_id, position))
      update({ ...current, items })
    },
    complete(items: S3Room[], revisions: Map<string, number>, revision: number, online: boolean) {
      if (current && !online) throw new Superseded()
      unavailable = false
      confirmedRevision = revision
      positions.clear()
      items.forEach((room, position) => {
        rememberDirectJoin(room)
        positions.set(room.room_id, position)
      })
      update({ items, revisions, pending: new Set(), denied: false })
    },
  }
}

function restrictMembers(previous: readonly S3SpaceMember[], incoming: readonly S3SpaceMember[]) {
  const members = new Map(incoming.map((member) => [member.mxid, member]))
  return previous.filter((member) => {
    const current = members.get(member.mxid)
    return current?.membership_id === member.membership_id && current.role === member.role
  })
}

function restrictBindings(previous: readonly S3SpaceRoom[], incoming: readonly S3SpaceRoom[]) {
  const bindings = new Map(incoming.map((binding) => [binding.matrix_room_id, binding]))
  return previous.flatMap((binding) => {
    const current = bindings.get(binding.matrix_room_id)
    if (!current || current.binding_id !== binding.binding_id) return []
    if (binding.frozen || current.frozen) return [{ ...binding, frozen: true }]
    return current.send_generation === binding.send_generation ? [binding] : []
  })
}

function pendingDepartures(_previous: readonly S3SpaceDeparture[], incoming: readonly S3SpaceDeparture[]) {
  return incoming.map((departure) => ({ ...departure, rooms: departure.rooms.filter((room) => room.status === 'pending') }))
}

export type PendingDeparture = Extract<S3DepartureResult, { state: 'pending_commit' }> & { mxid: string }
type Departure = PendingDeparture | S3SpaceDeparture
type DepartureRecord = Departure & { revision: number }

export const membershipKey = (item: Departure) => JSON.stringify([item.space_id, item.mxid, item.membership_id])
export const bindingKey = (room: S3SpaceDeparture['rooms'][number]) => JSON.stringify([room.matrix_room_id, room.binding_id])

function trackDepartures(acceptsMembership: (space: string, subject: string, id: string, revision: number) => boolean,
  acceptsBinding: (space: string, subject: string, id: string, revision: number) => boolean,
  revoke: (space: string, item: S3SpaceDeparture, revision: number) => void, changed: () => void) {
  const records = new Map<string, DepartureRecord>()
  function observe(incoming: readonly Departure[], revision: number) {
    if (!incoming.length) return
    for (const item of incoming) {
      if (!('state' in item)) revoke(item.space_id, item, revision)
      const key = membershipKey(item)
      const previous = records.get(key)
      if (!previous || 'state' in previous) {
        records.set(key, { ...item, revision: previous?.revision ?? revision })
      } else if (!('state' in item) && previous.departure_id === item.departure_id) {
        const rooms = new Map(previous.rooms.map((room) => [bindingKey(room), room]))
        for (const room of item.rooms) {
          const roomKey = bindingKey(room)
          if (rooms.get(roomKey)?.status !== 'confirmed') rooms.set(roomKey, room)
        }
        records.set(key, { ...previous, rooms: [...rooms.values()] })
      }
    }
    changed()
  }
  function current() {
    const pending: PendingDeparture[] = []
    const items: S3SpaceDeparture[] = []
    for (const entry of records.values()) {
      if (!acceptsMembership(entry.space_id, entry.mxid, entry.membership_id, entry.revision)) continue
      if ('state' in entry) pending.push(entry)
      else items.push({ ...entry, rooms: entry.rooms.filter((room) =>
        acceptsBinding(entry.space_id, room.matrix_room_id, room.binding_id, entry.revision)) })
    }
    return { pending, items }
  }
  function record(result: S3DepartureResult, mxid: string, revision: number) {
    const entry = result.state === 'pending_commit' ? { ...result, mxid } : result.departure
    if (acceptsMembership(entry.space_id, entry.mxid, entry.membership_id, revision)) observe([entry], revision)
  }
  return { observe, current, record }
}

function trackGenerations<Item>(identify: (item: Item) => [string, string]) {
  const known = new Map<string, {
    id: string; since: number; revision: number; retired: Set<string>; revoked: boolean; revokedAt: number
  }>()
  function observe(spaceId: string, item: Item, revision: number, revoked: boolean) {
    const [subject, id] = identify(item)
    if (!id?.trim()) return
    const key = JSON.stringify([spaceId, subject])
    const previous = known.get(key)
    if (previous?.retired.has(id)) return
    const same = previous?.id === id
    if (previous && !same && revision < (revoked && !previous.revoked ? previous.since : previous.revision)) {
      previous.retired.add(id)
      return
    }
    if (previous?.revoked && !same && revision === previous.revision) return
    const retired = previous?.retired ?? new Set<string>()
    if (previous && !same) retired.add(previous.id)
    const revokedAt = Math.max(previous?.revokedAt ?? -1, revoked ? revision : -1)
    known.set(key, { id, since: same ? previous.since : revision,
      revision: same ? Math.max(previous.revision, revision) : revision, retired, revokedAt,
      revoked: revoked || (same && previous.revoked) })
  }
  return {
    confirm(spaceId: string, items: readonly Item[], revision: number) {
      for (const item of items) observe(spaceId, item, revision, false)
    },
    revoke(spaceId: string, item: Item, revision: number) {
      observe(spaceId, item, revision, true)
    },
    active(spaceId: string, item: Item) {
      const [subject, id] = identify(item)
      const current = known.get(JSON.stringify([spaceId, subject]))
      return Boolean(current && current.id === id && !current.revoked)
    },
    get(spaceId: string, subject: string) {
      return known.get(JSON.stringify([spaceId, subject]))
    },
    accepts(spaceId: string, subject: string, id: string, revision: number) {
      const current = known.get(JSON.stringify([spaceId, subject]))
      return !current || current.id === id || (!current.retired.has(id) && revision > current.revision)
    },
  }
}

function trackHistory(roomId: string, changed: () => void) {
  const hidden = new Map<S3MatrixEventId, { kind: 'redacted' | 'undecryptable'; revision: number; recovery?: number }>()
  const readable = new Map<S3MatrixEventId, number>()
  const senders = new Map<S3MatrixEventId, string>()
  const operations = trackOperations(roomId, changed, redact)
  let loadedScope: string | undefined
  let boundary: S3MatrixEventId | null = null
  let version = 0
  let restoredAt = -1
  function redact(eventId: S3MatrixEventId, revision: number) {
    if (hidden.get(eventId)?.kind === 'redacted') return
    readable.delete(eventId)
    hidden.set(eventId, { kind: 'redacted', revision })
    operations.targetRedacted(eventId)
    changed()
  }
  return {
    operations,
    get version() { return version },
    get boundary() { return boundary },
    hidden(eventId: S3MatrixEventId) { return hidden.has(eventId) },
    redacted(eventId: S3MatrixEventId) { return hidden.get(eventId)?.kind === 'redacted' },
    canTarget(scope: string, mxid: string, action: PendingOperation['action']) {
      if (action.kind === 'text') return true
      const id = action.target_event_id
      return loadedScope === scope && !hidden.has(id) && senders.has(id) &&
        (action.kind === 'reply' || senders.get(id) === mxid)
    },
    loaded(scope: string, requestVersion: number, items: readonly S3TimelineItem[]) {
      if (version !== requestVersion) throw new Superseded()
      senders.clear()
      for (const item of items) {
        if (item.kind === 'message' && !senders.has(item.event_id)) senders.set(item.event_id, item.sender_mxid)
      }
      loadedScope = scope
    },
    failed(requestVersion: number, error: unknown) {
      if (version === requestVersion && !(error instanceof MessagingError && error.reason === 'REASON_UNAVAILABLE')) senders.clear()
    },
    confirm(items: readonly S3TimelineItem[], revision: number, requestVersion: number) {
      if (requestVersion !== version) return
      for (const item of items) {
        if (item.kind !== 'message') continue
        const previous = hidden.get(item.event_id)
        if (previous) {
          if (previous.kind === 'redacted' || previous.recovery === undefined || revision < previous.recovery) continue
          hidden.delete(item.event_id)
        }
        readable.set(item.event_id, revision)
      }
    },
    observe(items: readonly S3TimelineItem[], revision: number, mxid: string, beforeRequest = false) {
      let updated = false
      for (const item of items) {
        if (item.operation_id && item.sender_mxid === mxid) operations.echo(item.operation_id, item.event_id, revision)
        if (item.kind === 'redacted') {
          redact(item.event_id, revision)
          continue
        }
        const previous = hidden.get(item.event_id)
        if (item.kind === 'message' || previous?.kind === 'redacted' ||
          (beforeRequest && revision < (readable.get(item.event_id) ?? -1)) ||
          revision < restoredAt || revision < (previous?.revision ?? -1)) continue
        readable.delete(item.event_id)
        hidden.set(item.event_id, { kind: item.kind, revision })
        if (previous?.kind !== item.kind) updated = true
      }
      if (updated) changed()
    },
    sanitize(page: S3Page<S3TimelineItem>) {
      if (!hidden.size) return page
      let updated = false
      const items = page.items.map((item) => {
        if (item.kind === 'message' && item.reply_to_event_id && hidden.has(item.reply_to_event_id) && !hidden.has(item.event_id)) {
          updated = true
          const { reply_to_event_id, ...reply } = item
          return reply
        }
        const kind = hidden.get(item.event_id)?.kind
        if (!kind || (kind === item.kind && !('text' in item))) return item
        updated = true
        const { event_id, sender_mxid, timestamp_ms, operation_id } = item
        return { kind, event_id, sender_mxid, timestamp_ms, operation_id }
      })
      return updated ? { ...page, items } : page
    },
    clear(eventId: S3MatrixEventId | null, revision: number) {
      boundary = eventId
      operations.clear(revision)
      readable.clear()
      senders.clear()
      for (const item of hidden.values()) delete item.recovery
      version++
      changed()
    },
    restore(revision: number, status: S3RecoveryResult['ciphertext_status']) {
      senders.clear()
      if (status === 'present_decrypted') operations.restore()
      if (status === 'present_decrypted' || status === 'present_undecryptable') {
        restoredAt = revision
        for (const item of hidden.values()) {
          if (item.kind === 'undecryptable' && item.revision <= revision) item.recovery = revision
        }
        boundary = null
      }
      version++
      changed()
    },
  }
}

function bindSession(bridge: S3Bridge, generation: number, isVerifiedSession: () => boolean, canQueue: (online: boolean) => boolean,
  invalidate: () => void, publish: (index: RoomIndex) => void, changed: () => void) {
  let active = false
  let online = false
  let connection = 0
  let revision = -1
  const revisions = new Map<string, number>()
  const subscribers = new Set<(reconnected: boolean) => void>()
  const input = { session_generation: generation }
  const drafts = new Map<string, string>()
  const clearing = new Set<string>()
  const histories = new Map<string, ReturnType<typeof trackHistory>>()
  const roomMembers = new Map<string, readonly S3RoomMember[]>()
  const memberships = trackGenerations<Pick<S3SpaceMember, 'mxid' | 'membership_id'>>((member) => [member.mxid, member.membership_id])
  const bindings = trackGenerations<S3SpaceRoom>((room) => [room.matrix_room_id, room.binding_id])
  const rooms = trackRooms(publish)
  const exits = trackDepartures(memberships.accepts, bindings.accepts, memberships.revoke, changed)
  async function receive<Value, Result>(request: (scope: S3SessionInput) => Promise<S3Result<Value>>,
    apply: (response: S3Result<Value>, late: boolean, beforeRequest: boolean) => Result, onError?: (error: unknown) => void) {
    if (!active || !isVerifiedSession()) throw new Superseded()
    const startedAt = revision
    try {
      const response = await request(input)
      if (!active || !isVerifiedSession()) throw new Superseded()
      if (response.session_generation !== generation) throw new ForeignSession()
      if (!response.ok && response.reason === 'stale_session') {
        active = false
        invalidate()
        throw new Superseded()
      }
      if (!Number.isSafeInteger(response.revision) || response.revision < 0) throw new Superseded()
      const late = response.revision < revision
      revision = Math.max(revision, response.revision)
      return apply(response, late, response.revision < startedAt)
    } catch (error) {
      if (!(error instanceof Superseded) && active && isVerifiedSession()) onError?.(error)
      throw error
    }
  }

  function read<Value>(request: (scope: S3SessionInput) => Promise<S3Result<Value>>,
    { resource, acceptLate, onValue, onError }: ReadOptions<Value> = {}) {
    return receive(request, (response, late, beforeRequest) => {
      if (beforeRequest && !resource) throw new Superseded()
      const obsolete = resource ? beforeRequest || response.revision < (revisions.get(resource) ?? -1) : late
      if (obsolete && !acceptLate?.(response, beforeRequest)) throw new Superseded()
      if (resource && !obsolete && (response.ok || response.reason !== 'REASON_UNAVAILABLE')) {
        revisions.set(resource, response.revision)
      }
      if (!response.ok) throw new MessagingError(response.reason)
      onValue?.(response.value, response.revision)
      return response
    }, onError)
  }

  function accessList<Item>(load: (key: string) => Promise<S3Result<readonly Item[]>>,
    restrict: (previous: readonly Item[], incoming: readonly Item[]) => readonly Item[],
    generations?: ReturnType<typeof trackGenerations<Item>>): AccessList<Item> {
    const snapshots = new Map<string, { revision: number; items?: readonly Item[] }>()
    const requests = new Map<string, number>()
    const failed = new Set<string>()
    function activeItems(key: string, items: readonly Item[]) {
      return generations ? items.filter((item) => generations.active(key, item)) : items
    }
    return {
      get(key: string) {
        if (failed.has(key)) return
        const items = snapshots.get(key)?.items
        return items && activeItems(key, items)
      },
      read(key, observe) {
        const request = (requests.get(key) ?? 0) + 1
        requests.set(key, request)
        const started = connection
        return receive(() => load(key), (response, _late, beforeRequest) => {
          const previous = snapshots.get(key)
          const latest = requests.get(key) === request
          const current = latest && !beforeRequest && online && started === connection
          if (previous && (response.revision < previous.revision ||
            ((!latest || beforeRequest) && response.revision === previous.revision))) {
            if (response.ok) observe?.(restrict(previous.items ?? [], response.value), response.revision)
            throw new Superseded()
          }
          if (!response.ok) {
            if (beforeRequest && response.reason === 'REASON_UNAVAILABLE') throw new Superseded()
            if (response.reason !== 'REASON_UNAVAILABLE') {
              snapshots.set(key, { revision: response.revision })
              changed()
            }
            throw new MessagingError(response.reason)
          }
          const items = current ? response.value : restrict(previous?.items ?? [], response.value)
          if (current) {
            failed.delete(key)
            generations?.confirm(key, items, response.revision)
          }
          observe?.(items, response.revision)
          snapshots.set(key, { revision: response.revision, items: current || previous?.items ? items : undefined })
          changed()
          if (!current) throw new Superseded()
          return activeItems(key, response.value)
        }, () => { if (requests.get(key) === request) failed.add(key) })
      },
    }
  }

  const members = accessList((space_id) => bridge.listSpaceMembers({ ...input, space_id }), restrictMembers, memberships)
  const spaceRooms = accessList((space_id) => bridge.listSpaceRooms({ ...input, space_id }), restrictBindings, bindings)
  const departures = accessList(() => bridge.listSpaceDepartures(input), pendingDepartures)
  function spaceAccess(room: Extract<S3Room, { kind: 'space_room' }>, mxid: string) {
    const { space_id, room_id, binding_id } = room
    const member = members.get(space_id)?.find((entry) => entry.mxid === mxid && entry.membership_id?.trim())
    const binding = spaceRooms.get(space_id)?.find((entry) =>
      entry.matrix_room_id === room_id && entry.binding_id === binding_id)
    const membership = memberships.get(space_id, mxid)
    const generation = bindings.get(space_id, room_id)
    const { pending, items } = exits.current()
    const frozen = Boolean(binding?.frozen) || pending.some((entry) => entry.space_id === space_id) ||
      items.some((entry) => entry.space_id === space_id && entry.rooms.some((target) =>
        target.matrix_room_id === room_id && target.binding_id === binding_id && target.status === 'pending'))
    const authorized = Boolean((member?.role === 'owner' || member?.role === 'member') && membership && !membership.revoked &&
      generation && generation.revision > membership.revokedAt && binding_id?.trim() && binding?.frozen === false &&
      binding.send_generation?.trim() && binding.send_generation === room.send.send_generation && departures.get('departures'))
    return { binding, authorized, frozen, membershipId: member?.membership_id, role: member?.role }
  }

  function currentRoom(room: S3Room) {
    return active && isVerifiedSession() && rooms.matches(room, online) && !clearing.has(room.room_id)
  }

  return {
    bridge, drafts, clearing, read, rooms, roomMembers, members, bindings: spaceRooms, departures, exits, spaceAccess,
    currentRoom,
    checkSpaceOwner(spaceId: string, mxid: string, membershipId: string | undefined) {
      if (!active || !isVerifiedSession() || !online || !canQueue(online) || !membershipId ||
        !members.get(spaceId)?.some((member) => member.mxid === mxid && member.membership_id === membershipId && member.role === 'owner')) {
        throw new MessagingError('REASON_FORBIDDEN')
      }
    },
    checkMembershipAction(room: S3Room, mxid: string, requiredRole?: S3SpaceMember['role']) {
      if (!online || !currentRoom(room) || !hasMembershipEvent(room) || (room.kind !== 'dm' && room.send.state === 'frozen')) {
        throw new MessagingError('REASON_FORBIDDEN')
      }
      if (room.kind === 'space_room') {
        const access = spaceAccess(room, mxid)
        if (!access.authorized || access.frozen || (requiredRole && access.role !== requiredRole)) {
          throw new MessagingError('REASON_FORBIDDEN')
        }
      }
    },
    canSubmit(room: S3Room, mxid: string, membershipId: string | undefined, queueRotation: boolean) {
      if (!currentRoom(room) || !canQueue(online) || room.membership !== 'joined' || !hasMembershipEvent(room)) return false
      if (room.kind === 'space_room') {
        const access = spaceAccess(room, mxid)
        if (access.frozen || !access.authorized || access.membershipId !== membershipId) return false
      }
      return !sendBlock(room, true, false) || (queueRotation && room.kind !== 'dm' && room.send.state === 'rotating_keys')
    },
    history(roomId: string) {
      let history = histories.get(roomId)
      if (!history) {
        history = trackHistory(roomId, changed)
        histories.set(roomId, history)
      }
      return history
    },
    enter() { active = true },
    exit() { active = false; drafts.clear(); clearing.clear(); histories.clear(); roomMembers.clear(); revisions.clear() },
    get online() { return online },
    get connection() { return connection },
    setOnline(next: boolean) {
      if (online === next) return
      connection++
      online = next
      if (online) for (const refresh of subscribers) refresh(true)
    },
    async call<Value>(request: (input: S3SessionInput) => Promise<S3Result<Value>>) {
      return (await read(request)).value
    },
    subscribe(refresh: (reconnected: boolean) => void) {
      subscribers.add(refresh)
      return () => { subscribers.delete(refresh) }
    },
    refresh() {
      for (const refresh of subscribers) refresh(false)
    },
  }
}

export type MessagingSession = ReturnType<typeof bindSession>

export function useMessagingSession(bridge: S3Bridge | undefined, generation: number | undefined, online: boolean,
  isVerifiedSession: () => boolean, canQueue: (online: boolean) => boolean) {
  const [invalidated, setInvalidated] = useState<number>()
  const [rooms, setRooms] = useState<RoomIndex>()
  const [, update] = useState(0)
  const stale = generation !== undefined && invalidated === generation
  const session = useMemo(() => bridge && generation !== undefined && !stale ?
    bindSession(bridge, generation, isVerifiedSession, canQueue, () => setInvalidated(generation), setRooms, () => update((version) => version + 1)) :
    undefined, [bridge, generation, stale])
  useLayoutEffect(() => {
    session?.enter()
    return () => session?.exit()
  }, [session])
  useLayoutEffect(() => { session?.setOnline(online) }, [session, online])
  const query = useMessagingQuery(session, 'rooms', (current) => readRooms(current, true),
    { retainOnError: true, readOnceOffline: true })
  return { session, stale, roomIndex: { ...query, value: query.value && rooms } }
}

export function useAccessList<Item>(session: MessagingSession | undefined, key: string | undefined,
  list: AccessList<Item> | undefined, observe?: (items: readonly Item[], revision: number) => void) {
  const query = useMessagingQuery(session, key, async () => {
    await list!.read(key!, observe)
    return true
  })
  return { ...query, value: query.value && key !== undefined ? list?.get(key) : undefined }
}

export function useMessagingQuery<Value>(session: MessagingSession | undefined, key: string | undefined,
  load: (session: MessagingSession, progress: () => void) => Promise<Value>,
  { interval = 2000, retainOnError = false, retainOnUnavailable = false, local = false, readOnceOffline = false,
    paused = false, pages = 1, sanitize }: {
    interval?: number; retainOnError?: boolean; retainOnUnavailable?: boolean; local?: boolean; readOnceOffline?: boolean
    paused?: boolean; pages?: number; sanitize?: (value: Value) => Value
  } = {}) {
  const [result, setResult] = useState<{
    session: MessagingSession; key: string; value?: Value; error?: string; unavailable?: boolean; rechecking?: boolean
  }>()
  const loadRef = useRef(load)
  const refreshRef = useRef<() => void>(undefined)
  useLayoutEffect(() => { loadRef.current = load }, [load])
  useLayoutEffect(() => { setResult(undefined) }, [session, key])
  useEffect(() => {
    if (!session || key === undefined || paused) return
    let active = true
    let order = 0
    let busy = false
    const refresh = async (force = false) => {
      if (!active || (busy && !force)) return
      busy = true
      const request = ++order
      try {
        const value = await loadRef.current(session, () => {
          if (!active || request !== order) throw new Superseded()
        })
        if (active && request === order) setResult({ session, key, value })
      } catch (error) {
        if (active && request === order && !(error instanceof Superseded)) {
          const unavailable = error instanceof MessagingError && error.reason === 'REASON_UNAVAILABLE'
          setResult((previous) => ({ session, key, error: messagingError(error), rechecking: previous?.rechecking,
            unavailable: unavailable && (!previous?.error || previous.unavailable),
            value: (retainOnError || (retainOnUnavailable && unavailable)) && previous?.session === session &&
              previous.key === key ? previous.value : undefined }))
        }
      } finally {
        if (request === order) busy = false
      }
    }
    const requestRefresh = () => { void refresh(true) }
    refreshRef.current = requestRefresh
    const unsubscribe = session.subscribe((reconnected) => {
      if (!local && !session.online) return
      if (reconnected && !local) setResult((previous) => previous && { ...previous, rechecking: true })
      requestRefresh()
    })
    const timer = interval ? setInterval(() => { if (local || session.online) void refresh() }, interval) : undefined
    if (local || session.online || readOnceOffline) void refresh()
    return () => {
      active = false
      refreshRef.current = undefined
      unsubscribe()
      clearInterval(timer)
    }
  }, [session, key, interval, retainOnError, retainOnUnavailable, local, readOnceOffline, paused, pages])
  const refresh = useCallback(() => refreshRef.current?.(), [])
  const current = result?.session === session && result?.key === key ? result : undefined
  const value = current?.value !== undefined && sanitize ? sanitize(current.value) : current?.value
  useLayoutEffect(() => {
    if (current && value !== current.value) setResult((previous) => previous === current ? { ...current, value } : previous)
  }, [current, value])
  return { value, error: current?.error, unavailable: current?.unavailable, rechecking: current?.rechecking, refresh }
}

export async function readMessagingPages<Item>(
  session: MessagingSession, request: (input: S3SessionInput<S3PageRequest>) => Promise<S3Result<S3Page<Item>>>,
  { pageCount = Number.POSITIVE_INFINITY, local = false, collect = true, onPage, onComplete, resource, acceptLate, boundary,
    onError }: Omit<ReadOptions<S3Page<Item>>, 'onValue'> & {
    pageCount?: number; local?: boolean; collect?: boolean; onPage?: (items: readonly Item[], revision: number) => void
    onComplete?: (items: Item[], revision: number) => void
    boundary?: (item: Item) => boolean
  } = {},
) {
  const connection = session.connection
  const items: Item[] = []
  const cursors = new Set<string>()
  let cursor: string | null = null
  for (let index = 0; index < pageCount; index++) {
    if (index && !local && (!session.online || session.connection !== connection)) throw new Superseded()
    const input = { ...s3PageSize, ...(cursor !== null ? { cursor } : {}) }
    await session.read((scope) => request({ ...scope, ...input }), {
      resource, acceptLate, onError,
      onValue(page, revision) {
        const end = boundary ? page.items.findIndex(boundary) : -1
        const visible = end >= 0 ? page.items.slice(0, end) : page.items
        onPage?.(visible, revision)
        if (collect) items.push(...visible)
        cursor = end >= 0 ? null : page.next_cursor
        if (cursor !== null && cursors.has(cursor)) throw new MessagingError('REASON_UNAVAILABLE')
        if (cursor === null || index + 1 === pageCount) onComplete?.(items, revision)
      },
    })
    if (cursor === null) break
    cursors.add(cursor)
  }
  return { items, next_cursor: cursor }
}

export async function readRooms(session: MessagingSession, refresh = false) {
  const { rooms } = session
  const request = rooms.begin()
  const connection = session.connection
  const revisions = new Map<string, number>()
  return readMessagingPages(session, (input) => session.bridge.listRooms(input), {
    resource: 'rooms',
    acceptLate(response) {
      if (!response.ok) return response.reason !== 'REASON_UNAVAILABLE' && rooms.acceptsDenial(response.revision)
      rooms.observe(request, response.value.items, response.revision)
      return false
    },
    onPage(items, revision) {
      rooms.observe(request, items, revision)
      if (!rooms.current(request)) throw new Superseded()
      for (const item of items) {
        if (revisions.has(item.room_id)) throw new MessagingError('REASON_INVALID_REQUEST')
        revisions.set(item.room_id, revision)
      }
    },
    onComplete(items, revision) {
      if (connection !== session.connection) {
        if (refresh) rooms.restrictTo(revisions)
        throw new Superseded()
      }
      if (refresh) rooms.complete(items, revisions, revision, session.online)
      else rooms.restrictTo(revisions)
    },
    onError(error) {
      if (error instanceof MessagingError && error.reason !== 'REASON_UNAVAILABLE') rooms.deny(request)
      else rooms.unavailable(request)
    },
  })
}

export function roomScope(room: S3Room) {
  return JSON.stringify([room.room_id, room.kind, room.kind === 'dm' ? room.peer_mxid : room.space_id, room.binding_id, room.membership,
    room.membership === 'joined' ? room.join_event_id : room.membership === 'invited' ? room.invite_event_id : null])
}

export function hasMembershipEvent(entry: S3RoomMembership) {
  if (entry.membership === 'left') return false
  const eventId = entry.membership === 'joined' ? entry.join_event_id : entry.invite_event_id
  return typeof eventId === 'string' && eventId.startsWith('$') && eventId.length > 1
}

export function sendBlock(room: S3Room, canQueue: boolean, frozen: boolean) {
  if (frozen || (room.kind !== 'dm' && room.send.state === 'frozen')) return '此群已冻结，等待退群处理完成。'
  if (room.membership === 'invited') return '接受邀请后才能发送消息。'
  if (room.membership !== 'joined') return '加入会话后才能发送消息。'
  if (room.kind === 'dm') {
    if (room.trust.state === 'invalidated') {
      if (room.trust.reason === 'key_changed') return '对方主公钥已变更，请重新双向核验名片。'
      if (room.trust.reason === 'untrusted_devices') return '对方尚无可信设备，请核验后重试。'
      return '会话加入状态已变更，请重新核验名片与邀请。'
    }
    if (room.trust.state !== 'verified') return room.trust.state === 'pending_join'
      ? '等待对方接受私聊邀请。' : '等待双方完成名片核验和加入确认。'
  } else {
    if (room.send.state === 'syncing_members') return '正在同步成员，完成后可重试。'
    if (room.send.state === 'rotating_keys') return '正在更换群密钥，完成后可重试。'
    if (room.send.state === 'pending_verification') return '请逐一核验下列成员，完成后可重试。'
  }
  return canQueue ? undefined : '连接暂不可用，恢复后可重试。'
}
