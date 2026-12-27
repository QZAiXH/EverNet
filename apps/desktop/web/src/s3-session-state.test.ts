import { expect, it } from 'vitest'
import {
  mergeDeparture, nextGeneration, pendingSnapshot, projectUnread, recordReceipt, sanitizeTimeline,
} from './s3-session-state'

it('同代授权快照不能恢复已撤资格，重入后迟到的旧代撤权不影响新代', () => {
  const active = nextGeneration(undefined, 'first', 10, false)
  expect(active?.revoked).toBe(false)
  const revoked = nextGeneration(active, 'first', 12, true)
  expect(nextGeneration(revoked, 'first', 13, false)?.revoked).toBe(true)
  const joined = nextGeneration(revoked, 'second', 14, false)
  expect(nextGeneration(joined, 'first', 15, true)).toMatchObject({ id: 'second', revoked: false })
  expect(active?.retired.size).toBe(0)
})

it('重试后同修订失败页不能重新放行，较新失败页可重试', () => {
  const operation = { room_id: '!room', operation_id: 'send', action: { kind: 'text', text: '正文' } } as const
  const retry = pendingSnapshot({ ...operation, state: 'sending' }, 'joined', 4, 1, undefined, true)
  expect(retry?.state).toBe('sending')
  const failure = { ...operation, state: 'failed', reason: 'REASON_UNAVAILABLE' } as const
  expect(pendingSnapshot(failure, 'joined', 4, 2, retry, false)).toBeUndefined()
  expect(pendingSnapshot(failure, 'joined', 5, 3, retry, false)?.state).toBe('failed')
})

it('隐藏原文和回复引用时保留可读回复，重复投影不再触发刷新', () => {
  const original = { event_id: '$original', sender_mxid: '@peer', timestamp_ms: 1,
    kind: 'message', text: '撤回正文', edited: false } as const
  const reply = { ...original, event_id: '$reply', text: '回复' } as const
  const page = { items: [original, { ...reply, reply_to_event_id: original.event_id }], next_cursor: null }
  const hidden = new Map([[original.event_id, { kind: 'redacted', revision: 2 }]] as const)
  const visible = sanitizeTimeline(page, hidden)
  expect(visible.items).toEqual([{ kind: 'redacted', event_id: '$original', sender_mxid: '@peer', timestamp_ms: 1 }, reply])
  expect(sanitizeTimeline(visible, hidden)).toBe(visible)
  expect(page.items[0].text).toBe('撤回正文')
})

it('私密已读回执拒绝旧修订，只覆盖同修订或更早的房间快照', () => {
  const room = { room_id: '!group', name: '群', kind: 'temporary_group', membership: 'joined', join_event_id: '$join',
    permissions: { can_invite: false }, send: { state: 'ready', send_generation: 'g' },
    unread: { unread_count: 2, last_read_event_id: null } } as const
  const receipt = { scope: 'joined', revision: 3, value: { unread_count: 0, last_read_event_id: '$latest' } } as const
  const current = recordReceipt(new Map(), receipt)
  const delayed = recordReceipt(current, { ...receipt, revision: 2, value: room.unread })
  expect(projectUnread(room, 3, delayed.get('joined')).unread.unread_count).toBe(0)
  expect(projectUnread(room, 4, delayed.get('joined')).unread.unread_count).toBe(2)
})

it('同次退群的迟到待办不能回退已确认绑定，另一绑定保留待办', () => {
  const room = { matrix_room_id: '!room', binding_id: 'first', status: 'pending' } as const
  const departure = { space_id: 'space', mxid: '@peer', membership_id: 'm', departure_id: 'exit',
    rooms: [{ ...room, status: 'confirmed' }] } as const
  const confirmed = mergeDeparture(undefined, departure, 4)
  const second = { ...room, binding_id: 'second' }
  expect(mergeDeparture(confirmed, { ...departure, rooms: [room, second] }, 3)).toMatchObject({
    rooms: [{ binding_id: 'first', status: 'confirmed' }, second], revision: 4,
  })
})
