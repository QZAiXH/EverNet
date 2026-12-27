import type {
  S3ChatAction, S3DepartureResult, S3MatrixEventId, S3Operation, S3Page, S3Reason, S3PrivateUnread, S3Room, S3RoomMember, S3RoomMembership,
  S3SpaceDeparture, S3SpaceMember, S3SpaceRoom, S3TimelineItem,
} from '@evernet/shared-ts'

export type PrivateReadReceipt = { scope: string; revision: number; value: S3PrivateUnread }

export function recordReceipt(current: ReadonlyMap<string, PrivateReadReceipt>, receipt: PrivateReadReceipt) {
  return (current.get(receipt.scope)?.revision ?? -1) > receipt.revision ?
    current : new Map(current).set(receipt.scope, receipt)
}

export function projectUnread(room: S3Room, revision: number | undefined, receipt?: PrivateReadReceipt) {
  return receipt && receipt.revision >= (revision ?? Infinity) ? { ...room, unread: receipt.value } : room
}

export function timelineMessages(visible: readonly S3TimelineItem[]) {
  const messages = new Map<S3MatrixEventId, S3TimelineItem>()
  for (const item of visible) {
    if (!messages.has(item.event_id) || item.kind === 'redacted') messages.set(item.event_id, item)
  }
  return messages
}

export type HiddenEvent = { kind: 'redacted' | 'undecryptable'; revision: number; recovery?: number }

export function sanitizeTimeline(page: S3Page<S3TimelineItem>, hidden: ReadonlyMap<S3MatrixEventId, HiddenEvent>) {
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
}

export type DirectTimeline = { scope: string; peer: string }
export type FirstEvent = { scope: string; sender: string; timestamp: number; decryptedAt?: number }

export function matchesDirectEvent(item: S3TimelineItem, items: readonly S3TimelineItem[], direct: DirectTimeline | undefined, first?: FirstEvent) {
  return direct && item.event_id?.startsWith('$') && item.event_id.length > 1 && item.sender_mxid === direct.peer &&
    (!first || (first.scope === direct.scope && first.sender === item.sender_mxid && first.timestamp === item.timestamp_ms)) &&
    items.filter((entry) => entry.event_id === item.event_id).length === 1
}

export function actionIdentity(action: S3ChatAction) {
  return action.kind === 'text' ? { kind: 'text' as const } :
    { kind: action.kind, target_event_id: action.target_event_id }
}

export type OperationIdentity = {
  scope: string
  operation_id: string
  action: ReturnType<typeof actionIdentity>
}

export type PendingSnapshot = OperationIdentity & {
  revision: number
  request: number
  retryAfter?: number
  state: 'sending' | 'reconciling' | 'failed'
  reason?: S3Reason
}

export function pendingSnapshot(item: S3Operation, scope: string, revision: number, request: number,
  known: PendingSnapshot | undefined, updating: boolean): PendingSnapshot | undefined {
  if (item.state === 'sent' || item.state === 'cancelled') return
  if (known && (revision < known.revision || (revision === known.revision && request < known.request))) return
  if (item.state === 'failed' && revision <= (known?.retryAfter ?? -1)) return
  const retryAfter = item.state === 'reconciling' || (item.state === 'sending' && (updating || known?.retryAfter !== undefined))
    ? revision : undefined
  return {
    scope, operation_id: item.operation_id, action: actionIdentity(item.action), revision, request, retryAfter,
    state: item.state, reason: item.state === 'failed' ? item.reason : undefined,
  }
}

export function sameAction(left: ReturnType<typeof actionIdentity>, right: S3ChatAction) {
  return left.kind === 'text' ? right.kind === 'text' :
    left.kind === right.kind && left.target_event_id === right.target_event_id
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

export function groupScope(room: Exclude<S3Room, { kind: 'dm' }>) {
  return JSON.stringify([roomScope(room), room.send.send_generation])
}

export type SpaceRoom = Extract<S3Room, { kind: 'space_room' }>
export type SpaceInvite = { owner: S3SpaceMember; recipient: S3SpaceMember }
export type RoomInvite = { inviter: string; invitee: string; space?: SpaceInvite }

export function roomAuthorization(room: S3Room, invite?: RoomInvite) {
  if (room.kind === 'dm') return JSON.stringify([roomScope(room), room.trust])
  const { send } = room
  const state = invite && room.permissions.can_invite && send.state === 'rotating_keys' && send.send_generation?.trim()
    ? 'ready' : send.state
  const details = send.state === 'pending_verification' ?
    send.pending_members?.map(({ mxid, reason }) => JSON.stringify([mxid, reason])).sort() :
    send.state === 'frozen' ? send.departure_ids?.slice().sort() : undefined
  return JSON.stringify([roomScope(room), state, send.send_generation, details, room.permissions.can_invite])
}

export function sameAccess(previous: readonly unknown[] | undefined, incoming: readonly unknown[]) {
  return previous !== undefined && previous.length === incoming.length && JSON.stringify(previous) === JSON.stringify(incoming)
}

export function matchesBinding(room: SpaceRoom, items: readonly S3SpaceRoom[]) {
  const matching = items.filter((item) => item.matrix_room_id === room.room_id)
  return matching.length === 1 && matching[0].binding_id === room.binding_id &&
    matching[0].send_generation === room.send.send_generation && matching[0].frozen === false
}

export function matchesInviteMembers(invite: SpaceInvite, items: readonly S3SpaceMember[]) {
  return [invite.owner, invite.recipient].every((expected) => {
    const matching = items.filter((item) => item.mxid === expected.mxid)
    return matching.length === 1 && Boolean(expected.membership_id?.trim()) &&
      matching[0].membership_id === expected.membership_id && matching[0].role === expected.role
  })
}

export function blocksInvite(room: SpaceRoom, invite: SpaceInvite, departure: S3SpaceDeparture) {
  return departure.space_id === room.space_id && (
    [invite.owner, invite.recipient].some((member) => departure.mxid === member.mxid && departure.membership_id === member.membership_id) ||
    departure.rooms.some((target) => target.matrix_room_id === room.room_id &&
      target.binding_id === room.binding_id && target.status === 'pending'))
}

export function sameMembers(previous: readonly S3RoomMember[], incoming: readonly S3RoomMember[]) {
  const saved = new Map(previous.map((member) => [member.mxid, member]))
  return previous.length === incoming.length && incoming.every((member) => {
    const known = saved.get(member.mxid)
    return known?.membership === 'joined' && member.membership === 'joined' ?
      known.join_event_id === member.join_event_id && known.can_remove === member.can_remove :
      known?.membership === 'invited' && member.membership === 'invited' &&
      known.invite_event_id === member.invite_event_id && known.can_revoke_invite === member.can_revoke_invite
  })
}

export type Generation = {
  id: string
  since: number
  revision: number
  retired: ReadonlySet<string>
  revoked: boolean
  revokedAt: number
}

export function nextGeneration(previous: Generation | undefined, id: string, revision: number, revoked: boolean) {
  if (!id?.trim() || previous?.retired.has(id)) return previous
  const same = previous?.id === id
  if (previous && !same && revision < (revoked && !previous.revoked ? previous.since : previous.revision)) {
    return { ...previous, retired: new Set(previous.retired).add(id) }
  }
  if (previous?.revoked && !same && revision === previous.revision) return previous
  const retired = previous && !same ? new Set(previous.retired).add(previous.id) : previous?.retired ?? new Set<string>()
  return {
    id, retired, since: same ? previous.since : revision,
    revision: same ? Math.max(previous.revision, revision) : revision,
    revokedAt: Math.max(previous?.revokedAt ?? -1, revoked ? revision : -1),
    revoked: revoked || (same && previous.revoked),
  }
}

export function restrictMembers(previous: readonly S3SpaceMember[], incoming: readonly S3SpaceMember[]) {
  const members = new Map(incoming.map((member) => [member.mxid, member]))
  return previous.filter((member) => {
    const current = members.get(member.mxid)
    return current?.membership_id === member.membership_id && current.role === member.role
  })
}

export function restrictBindings(previous: readonly S3SpaceRoom[], incoming: readonly S3SpaceRoom[]) {
  const bindings = new Map(incoming.map((binding) => [binding.matrix_room_id, binding]))
  return previous.flatMap((binding) => {
    const current = bindings.get(binding.matrix_room_id)
    if (!current || current.binding_id !== binding.binding_id) return []
    if (binding.frozen || current.frozen) return [{ ...binding, frozen: true }]
    return current.send_generation === binding.send_generation ? [binding] : []
  })
}

export function pendingDepartures(_previous: readonly S3SpaceDeparture[], incoming: readonly S3SpaceDeparture[]) {
  return incoming.map((departure) => ({ ...departure, rooms: departure.rooms.filter((room) => room.status === 'pending') }))
}

export type PendingDeparture = Extract<S3DepartureResult, { state: 'pending_commit' }> & { mxid: string }
export type Departure = PendingDeparture | S3SpaceDeparture
export type DepartureRecord = Departure & { revision: number }

export const membershipKey = (item: Departure) => JSON.stringify([item.space_id, item.mxid, item.membership_id])
export const bindingKey = (room: S3SpaceDeparture['rooms'][number]) => JSON.stringify([room.matrix_room_id, room.binding_id])

export function mergeDeparture(previous: DepartureRecord | undefined, item: Departure, revision: number): DepartureRecord {
  if (!previous || 'state' in previous) return { ...item, revision: previous?.revision ?? revision }
  if ('state' in item || previous.departure_id !== item.departure_id) return previous
  const rooms = new Map(previous.rooms.map((room) => [bindingKey(room), room]))
  for (const room of item.rooms) {
    const key = bindingKey(room)
    if (rooms.get(key)?.status !== 'confirmed') rooms.set(key, room)
  }
  return { ...previous, rooms: [...rooms.values()] }
}

type AcceptsGeneration = (space: string, subject: string, id: string, revision: number) => boolean

export function projectDepartures(records: Iterable<DepartureRecord>, acceptsMembership: AcceptsGeneration,
  acceptsBinding: AcceptsGeneration) {
  const pending: PendingDeparture[] = []
  const items: S3SpaceDeparture[] = []
  for (const entry of records) {
    if (!acceptsMembership(entry.space_id, entry.mxid, entry.membership_id, entry.revision)) continue
    if ('state' in entry) pending.push(entry)
    else items.push({ ...entry, rooms: entry.rooms.filter((room) =>
      acceptsBinding(entry.space_id, room.matrix_room_id, room.binding_id, entry.revision)) })
  }
  return { pending, items }
}
