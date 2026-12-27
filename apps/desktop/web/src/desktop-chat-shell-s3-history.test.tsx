// @vitest-environment jsdom
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S3Bridge, S3Operation, S3Result, S3Room } from '@evernet/shared-ts'
import { App } from './app'
import {
  offlineSnapshot, unavailable, queuedMessage, account, click, currentMessage, observeS3Polling,
  openS3Room, openS3Space, pendingS3, ready, s3Fixture, s3Group, s3SpaceFixture, s3Unread,
} from './desktop-chat-shell.test-helpers'

it.each(['成员撤权', '本人缺失', '绑定冻结', '退群待办'])('队列修订先到时仍采纳空间%s，断网后禁止发送和重试', async (restriction) => {
  const { host, bridge, result, binding, peer, room } = s3SpaceFixture()
  const poll = observeS3Polling()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  expect(field.matches(':enabled') && retry.matches(':enabled')).toBe(true)
  fireEvent.change(field, { target: { value: '授权已变更' } })
  const delayed = pendingS3<void>()
  host.revision = 9
  if (restriction === '成员撤权') bridge.listSpaceMembers.mockImplementationOnce(async () => {
    await delayed.promise
    return { ...unavailable, reason: 'REASON_SPACE_MEMBERSHIP_REVOKED', revision: 9 }
  })
  if (restriction === '本人缺失') bridge.listSpaceMembers.mockImplementationOnce(async () => {
    await delayed.promise
    return { ...result([peer]), revision: 9 }
  })
  if (restriction === '绑定冻结') bridge.listSpaceRooms.mockImplementationOnce(async () => {
    await delayed.promise
    return { ...result([{ ...binding, frozen: true }]), revision: 9 }
  })
  if (restriction === '退群待办') bridge.listSpaceDepartures.mockImplementationOnce(async () => {
    await delayed.promise
    return { ...result([{ space_id: room.space_id, departure_id: 'pending', mxid: peer.mxid, membership_id: peer.membership_id,
      rooms: [{ matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' as const }] }]), revision: 9 }
  })
  bridge.listChatOperations.mockResolvedValueOnce({ ...result({ items: host.operations, next_cursor: null }), revision: 15 })
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => delayed.finish())
  await act(async () => fireEvent.click(retry))
  await act(async () => fireEvent.submit(field.closest('form')!))
  expect([bridge.retryChatOperation.mock.calls.length, bridge.sendChatOperation.mock.calls.length]).toEqual([0, 0])
  expect(field.matches(':disabled') && retry.matches(':disabled')).toBe(true)
  if (restriction === '退群待办') expect(screen.getByText('空间授权已撤，退群待处理')).toBeTruthy()
  if (restriction === '绑定冻结') expect(screen.getByText(/此群已冻结/)).toBeTruthy()
})

it.each(['redacted', 'undecryptable'] as const)('队列修订先到时仍隐藏迟到的 %s 正文、编辑内容和回复重试', async (kind) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  host.operations = [{ ...queuedMessage, action: { kind: 'reply', target_event_id: currentMessage.event_id, text: '原回复' } }]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('编辑')
  const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  expect(field.value).toBe(currentMessage.text)
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  bridge.listTimeline.mockImplementationOnce(() => late.promise)
  bridge.listChatOperations.mockResolvedValueOnce({ ...result({ items: host.operations, next_cursor: null }), revision: 11 })
  await poll(2000)
  const hidden = { kind, event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2 }
  await act(async () => late.finish({ ...result({ items: [hidden], next_cursor: null }), revision: 9 }))
  const retry = screen.queryByRole('button', { name: '重试发送' })
  if (retry) await act(async () => fireEvent.click(retry))
  expect([screen.queryAllByText(currentMessage.text).length, field.value, bridge.retryChatOperation.mock.calls.length])
    .toEqual([0, '', 0])
  expect(screen.getByText(kind === 'redacted' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
  expect(screen.queryByText('正在编辑消息')).toBeNull()
  expect(retry).toBeNull()
})

it.each(['成员', '绑定', '待办', '房间'])('队列定时器先完成再开始其他轮询，按各自修订采纳%s限制和撤回', async (source) => {
  const { host, bridge, result, binding, room, peer } = s3SpaceFixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  click('编辑')
  bridge.listChatOperations.mockResolvedValueOnce({ ...result({ items: host.operations, next_cursor: null }), revision: 15 })
  await poll(2000)
  expect(field.value).toBe(currentMessage.text)
  host.revision = 9
  host.timeline = [{ kind: 'redacted', event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2 }]
  if (source === '成员') bridge.listSpaceMembers.mockResolvedValueOnce(result([peer]))
  if (source === '绑定') bridge.listSpaceRooms.mockResolvedValueOnce(result([{ ...binding, frozen: true }]))
  if (source === '待办') host.departures = [{ space_id: room.space_id, departure_id: 'pending', mxid: peer.mxid,
    membership_id: peer.membership_id, rooms: [{ matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' }] }]
  if (source === '房间') host.room = { ...room, send: { state: 'syncing_members', send_generation: room.send.send_generation } }
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  expect([field.disabled, retry.matches(':disabled'), field.value, screen.queryAllByText(currentMessage.text).length])
    .toEqual([true, true, '', 0])
  host.revision = 12
  host.timeline = [currentMessage]
  host.room = room
  host.departures = []
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(field.disabled).toBe(true)
  expect(screen.getByText('消息已撤回')).toBeTruthy()
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it('早于同一事件已确认正文的旧不可解密状态不覆盖新正文', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.revision = 12
  host.timeline = [currentMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  const old = { kind: 'undecryptable', event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2 } as const
  bridge.listTimeline.mockResolvedValueOnce({ ...result({ items: [old], next_cursor: null }), revision: 9 })
  await poll(2000)
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryByText('消息暂无法解密')).toBeNull()
})

it('同一空间按成员和绑定各自的修订复核，旧授权、旧代撤权和断网后的放宽均不生效', async () => {
  const { host, bridge, result, own, peer, binding } = s3SpaceFixture()
  const poll = observeS3Polling()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const old = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceMembers']>>>()
  bridge.listSpaceMembers.mockImplementationOnce(() => old.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  host.revision = 10
  bridge.listSpaceMembers.mockResolvedValueOnce({ ...result([peer]), revision: 7 })
  bridge.listSpaceRooms.mockResolvedValueOnce({ ...result([binding]), revision: 8 })
  await poll(1000)
  await act(async () => old.finish({ ...result([own, peer]), revision: 6 }))
  expect(field.matches(':disabled') && retry.matches(':disabled')).toBe(true)
  const allow = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceMembers']>>>()
  bridge.listSpaceMembers.mockImplementationOnce(() => allow.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => allow.finish({ ...result([own, peer]), revision: 12 }))
  expect(field.matches(':disabled') && retry.matches(':disabled')).toBe(true)
  host.revision = 16
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  bridge.listSpaceMembers.mockResolvedValueOnce({ ...result([own, peer]), revision: 13 })
  bridge.listSpaceRooms.mockResolvedValueOnce({ ...result([binding]), revision: 14 })
  await poll(1000)
  expect(field.matches(':enabled') && retry.matches(':enabled')).toBe(true)
  bridge.listSpaceMembers.mockResolvedValueOnce({ ...unavailable, reason: 'REASON_FORBIDDEN', session_generation: 41, revision: 999 })
  bridge.listSpaceRooms.mockResolvedValueOnce({ ...result([{ ...binding, frozen: true }]), revision: 8 })
  await poll(2000)
  expect(field.matches(':enabled') && retry.matches(':enabled')).toBe(true)
})

it('并发复核时早先请求携带更新的冻结，不能回退到先返回的旧绑定，其他房间不受影响', async () => {
  const { host, bridge, result, room, binding } = s3SpaceFixture()
  const poll = observeS3Polling()
  const other = { ...room, room_id: '!other', name: '同空间另一群', binding_id: 'other' }
  const otherBinding = { ...binding, matrix_room_id: other.room_id, binding_id: other.binding_id }
  bridge.listRooms.mockImplementation(async () => result({ items: [room, other], next_cursor: null }))
  bridge.listSpaceRooms.mockImplementation(async () => result([binding, otherBinding]))
  render(<App bridge={bridge} />)
  await openS3Space()
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceRooms']>>>()
  bridge.listSpaceRooms.mockImplementationOnce(() => late.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  host.revision = 5
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  host.revision = 15
  await act(async () => late.finish({ ...result([{ ...binding, frozen: true }, otherBinding]), revision: 9 }))
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  click(other.name)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':enabled')).toBe(true)
  click(room.name)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  await poll(2000)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':enabled')).toBe(true)
})

it('本人退出回执晚于本机队列仍撤销原成员资格，待办空列表不算重新入群', async () => {
  const { host, bridge, result, room, own } = s3SpaceFixture()
  const poll = observeS3Polling()
  const member = { ...own, role: 'member' } as const
  const receipt = pendingS3<Awaited<ReturnType<S3Bridge['leaveSpace']>>>()
  bridge.listSpaceMembers.mockImplementation(async () => result([member]))
  bridge.leaveSpace.mockImplementationOnce(() => receipt.promise)
  render(<App bridge={bridge} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: '退出空间' }))
  await act(async () => click('确认退出空间'))
  expect(bridge.leaveSpace).toHaveBeenCalledTimes(1)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  host.revision = 15
  await poll(2000)
  await act(async () => receipt.finish({ ...result({ state: 'revoked' as const, departure: { space_id: room.space_id,
    departure_id: 'mine', mxid: member.mxid, membership_id: member.membership_id, rooms: [] } }), revision: 9 }))
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
})

it('轮换的退群待办按原成员和绑定合并，后批先到不吞掉前批，逐房确认不回退', async () => {
  const { host, bridge, result, room, binding, peer, own } = s3SpaceFixture()
  const poll = observeS3Polling()
  const other = { ...room, room_id: '!other', name: '另一批的群', binding_id: 'binding-b' }
  const first = { matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' } as const
  const second = { matrix_room_id: other.room_id, binding_id: other.binding_id, status: 'pending' } as const
  const departure = { space_id: room.space_id, departure_id: 'rotating', mxid: peer.mxid, membership_id: peer.membership_id }
  bridge.listRooms.mockImplementation(async () => result({ items: [room, other], next_cursor: null }))
  bridge.listSpaceRooms.mockImplementation(async () => result([binding, { ...binding, matrix_room_id: other.room_id,
    binding_id: other.binding_id }]))
  bridge.listSpaceMembers.mockImplementation(async () => result([own]))
  render(<App bridge={bridge} />)
  await openS3Space()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceDepartures']>>>()
  bridge.listSpaceDepartures.mockImplementationOnce(() => delayed.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  host.revision = 15
  host.departures = [{ ...departure, rooms: [second] }]
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  const field = screen.getByRole('textbox', { name: '消息' })
  expect(field.matches(':enabled')).toBe(true)
  await act(async () => delayed.finish({ ...result([{ ...departure, rooms: [first] }]), revision: 9 }))
  expect(field.matches(':disabled')).toBe(true)
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  const row = screen.getByText(`${room.name} · 退群待处理`).closest('li')!
  bridge.confirmSpaceDeparture.mockImplementation(async () =>
    result({ ...departure, rooms: [{ ...first, status: 'confirmed' }] }))
  host.departures = [{ ...departure, rooms: [first, second] }]
  host.revision++
  await act(async () => fireEvent.click(within(row).getByRole('button', { name: '重试退群' })))
  await poll(2000)
  expect(field.matches(':enabled')).toBe(true)
  expect(screen.getByText(`${room.name} · 退群已确认`)).toBeTruthy()
  click(other.name)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
})

it('队列先回时仍处理完整房间列表中已消失的会话', async () => {
  const { bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  render(<App bridge={bridge} />)
  await openS3Room()
  const rooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockImplementationOnce(() => rooms.promise)
  bridge.listChatOperations.mockResolvedValueOnce({ ...result({ items: [], next_cursor: null }), revision: 11 })
  await poll(2000)
  await act(async () => rooms.finish({ ...result({ items: [], next_cursor: null }), revision: 9 }))
  expect(screen.queryByRole('textbox', { name: '消息' })).toBeNull()
  expect(screen.queryByRole('button', { name: s3Group.name })).toBeNull()
})

it.each(['redacted', 'undecryptable'] as const)('跨页的 %s 在切房后到达，只清除原房间原事件及未确认的编辑', async (kind) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const second = { ...currentMessage, text: '其他房间同号事件' }
  const reply = { ...currentMessage, text: '回复自己的正文', event_id: '$reply', reply_to_event_id: currentMessage.event_id } as const
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  bridge.listTimeline.mockImplementation(async ({ room_id, cursor }) => {
    if (room_id === other.room_id) return result({ items: [second], next_cursor: null })
    return cursor ? late.promise : result({ items: [reply, currentMessage], next_cursor: 'older' })
  })
  bridge.sendChatOperation.mockRejectedValue(new Error('lost reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  const original = (await screen.findByText(currentMessage.text)).closest('li')!
  fireEvent.click(within(original).getByRole('button', { name: '编辑' }))
  await act(async () => click('发送消息'))
  await screen.findByRole('button', { name: '重试发送' })
  await act(async () => click('加载较早消息'))
  expect(bridge.listTimeline.mock.calls.at(-1)?.[0].cursor).toBe('older')
  host.revision = 11
  await act(async () => click(other.name))
  const hidden = { kind, event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2 }
  await act(async () => late.finish({ ...result({ items: [hidden], next_cursor: null }), revision: 9 }))
  expect(screen.getByText(second.text)).toBeTruthy()
  await act(async () => click(s3Group.name))
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.getByText(reply.text)).toBeTruthy()
  expect(screen.getByText(kind === 'redacted' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

it('同一事件跨页重复时隐藏正文和正在撰写的回复，清理后只恢复确已解密的消息', async () => {
  const { bridge, result, host } = s3Fixture()
  const encrypted = { ...currentMessage, event_id: '$encrypted', text: '恢复密钥后才可读' } as const
  const hidden = [
    { event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2, kind: 'redacted' as const },
    { event_id: encrypted.event_id, sender_mxid: account.mxid, timestamp_ms: 1, kind: 'undecryptable' as const },
  ]
  bridge.listTimeline.mockImplementation(async ({ cursor }) => cursor ? result({ items: hidden, next_cursor: null }) :
    result({ items: [currentMessage, encrypted], next_cursor: 'older' }))
  render(<App bridge={bridge} />)
  await openS3Room()
  const original = (await screen.findByText(currentMessage.text)).closest('li')!
  fireEvent.click(within(original).getByRole('button', { name: '回复' }))
  const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '引用原消息的草稿' } })
  host.revision++
  await act(async () => click('加载较早消息'))
  expect(field.value).toBe('')
  expect(screen.queryByText('正在回复消息')).toBeNull()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.queryByText(encrypted.text)).toBeNull()
  expect(screen.getByText('消息已撤回')).toBeTruthy()
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, boundary_event_id: currentMessage.event_id }))
  click('清理本机历史')
  await act(async () => click('确认清理'))
  expect(screen.getByText('暂无消息')).toBeTruthy()
  host.revision++
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, key_recovery: 'restored_from_backup',
    ciphertext_status: 'present_decrypted', next_cursor: null }))
  await act(async () => click('恢复本机历史'))
  expect(screen.getByText(encrypted.text)).toBeTruthy()
  expect(screen.getByText('消息已撤回')).toBeTruthy()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(field.value).toBe('')
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it('恢复回执只能解除此前的不可解密状态，之后观察到的限制仍有效', async () => {
  const { bridge, result, host } = s3Fixture()
  const poll = observeS3Polling()
  const earlier = { ...currentMessage, event_id: '$earlier', text: '本次恢复的消息' } as const
  const recovery = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
  const hidden = { kind: 'undecryptable', sender_mxid: account.mxid, timestamp_ms: 1 } as const
  host.timeline = [currentMessage, { ...hidden, event_id: earlier.event_id }]
  bridge.restoreRoomHistory.mockImplementationOnce(() => recovery.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('恢复本机历史')
  host.revision = 12
  host.timeline = [{ ...hidden, event_id: currentMessage.event_id }]
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  host.timeline = [currentMessage, earlier]
  await act(async () => recovery.finish({ ...result({ room_id: s3Group.room_id, key_recovery: 'restored_from_backup' as const,
    ciphertext_status: 'present_decrypted' as const, next_cursor: null }), revision: 9 }))
  expect(screen.getByText('已从备份恢复密钥')).toBeTruthy()
  expect(screen.getByText(earlier.text)).toBeTruthy()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
})

it.each(['redacted', 'undecryptable'] as const)('切回原房间后仍采纳在途的 %s 并关闭旧确认框，另一会话代的限制无效', async (kind) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const hidden = { kind, event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2 }
  const page = result({ items: [hidden], next_cursor: null })
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  host.timeline = [currentMessage]
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  bridge.listTimeline.mockResolvedValueOnce({ ...page, revision: 999, session_generation: 41 })
    .mockImplementationOnce(() => late.promise)
  await poll(2000)
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  await poll(2000)
  host.revision = 11
  await act(async () => click(other.name))
  await act(async () => click(s3Group.name))
  click('撤回')
  const confirm = await screen.findByRole('button', { name: '确认撤回' })
  await act(async () => late.finish({ ...page, revision: 9 }))
  fireEvent.click(confirm)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('dialog', { name: '撤回消息' })).toBeNull()
  expect(screen.getByText(kind === 'redacted' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
})

it.each(['发送', '重试', '取消'])('其他快照先到时按原房间和操作 ID 采纳迟到的%s终态，不再开放重试', async (action) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const receipt = pendingS3<S3Result<S3Operation>>()
  if (action !== '发送') host.operations = [queuedMessage]
  bridge.sendChatOperation.mockImplementationOnce(() => receipt.promise)
  bridge.retryChatOperation.mockImplementationOnce(() => receipt.promise)
  bridge.cancelChatOperation.mockImplementationOnce(() => receipt.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  if (action === '发送') {
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '原操作' } })
    click('发送消息')
  } else fireEvent.click(await screen.findByRole('button', { name: `${action}发送` }))
  const original = action === '发送' ? bridge.sendChatOperation.mock.calls[0][0] : queuedMessage
  const terminal: S3Operation = action === '取消' ? { ...original, state: 'cancelled' } :
    { ...original, state: 'sent', event_id: '$ack' }
  host.revision = 15
  await poll(2000)
  await act(async () => receipt.finish({ ...result(terminal), revision: 9 }))
  await poll(2000)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(action === '发送' ? 1 : 0)
  expect(bridge.retryChatOperation).toHaveBeenCalledTimes(action === '重试' ? 1 : 0)
  expect(bridge.cancelChatOperation).toHaveBeenCalledTimes(action === '取消' ? 1 : 0)
})

it('断网后首页才给出游标时停止远程续页，仍读取本机队列后页并允许原房间排队', async () => {
  const { bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  render(<App bridge={bridge} />)
  await openS3Room()
  const first = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockClear().mockImplementationOnce(() => first.promise)
    .mockResolvedValue({ ...unavailable, reason: 'REASON_FORBIDDEN' })
  bridge.listChatOperations.mockImplementation(async ({ cursor }) => cursor ?
    result({ items: [queuedMessage], next_cursor: null }) : result({ items: [], next_cursor: 'local' }))
  bridge.sendChatOperation.mockImplementation(async (input) => result({ ...input, state: 'sending' }))
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => first.finish(result({ items: [s3Group], next_cursor: 'remote' })))
  bridge.listChatOperations.mockClear()
  await poll(2000)
  expect(bridge.listRooms).toHaveBeenCalledTimes(1)
  expect(bridge.listChatOperations.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, 'local'])
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':enabled')).toBe(true)
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '本机入队' } })
  await act(async () => click('发送消息'))
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.listRooms).toHaveBeenCalledTimes(1)
})

it.each(['frozen', 'left', 'syncing_members'] as const)('分页先观察到 %s 后立即禁止发送和重试，断网续页失败不恢复旧授权', async (state) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  fireEvent.change(field, { target: { value: '拦截此消息' } })
  const restricted: S3Room = state === 'left' ? { ...s3Group, membership: 'left' } :
    { ...s3Group, send: { state, send_generation: 'first', departure_ids: ['departure'] } }
  const next = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  host.revision++
  bridge.listRooms.mockClear().mockResolvedValueOnce(result({ items: [restricted], next_cursor: 'second' }))
    .mockImplementationOnce(() => next.promise)
  await poll(2000)
  expect(bridge.listRooms.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, 'second'])
  const blockedImmediately = !field.isConnected || (field.matches(':disabled') && retry.matches(':disabled'))
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => next.finish({ ...unavailable, revision: ++host.revision }))
  fireEvent.submit(field.closest('form')!)
  fireEvent.click(retry)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(blockedImmediately).toBe(true)
  if (state === 'left') expect(screen.queryByRole('textbox', { name: '消息' })).toBeNull()
  else {
    expect(field.matches(':disabled')).toBe(true)
    expect(retry.matches(':disabled')).toBe(true)
    expect(screen.getByText(state === 'frozen' ? /此群已冻结/ : /正在同步成员/)).toBeTruthy()
  }
})

it.each(['加载较早消息', '清理失败'])('离线%s保留当前正文、草稿和原操作，不空等远程时间线', async (action) => {
  const { bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  bridge.listTimeline.mockResolvedValue(result({ items: [currentMessage], next_cursor: 'older' }))
  bridge.clearRoomHistory.mockResolvedValue(unavailable)
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
    .mockImplementation(async (input) => result({ ...input, state: 'sent', event_id: '$sent' }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '已提交' } })
  await act(async () => click('发送消息'))
  fireEvent.change(field, { target: { value: '未提交' } })
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  bridge.listTimeline.mockClear()
  if (action === '加载较早消息') click(action)
  else {
    click('清理本机历史')
    await act(async () => click('确认清理'))
    const dialog = within(screen.getByRole('dialog', { name: '清理本机历史' }))
    expect(dialog.getByRole('alert')).toBeTruthy()
    fireEvent.click(dialog.getByRole('button', { name: '取消' }))
    expect(document.activeElement).toBe(screen.getByRole('button', { name: '清理本机历史' }))
  }
  expect(screen.queryByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryByText('正在读取消息…')).toBeNull()
  expect(bridge.listTimeline).not.toHaveBeenCalled()
  expect(screen.getByRole('button', { name: '加载较早消息' }).matches(':disabled')).toBe(true)
  click('恢复本机历史')
  expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
  expect(field.value).toBe('未提交')
  await act(async () => click('重试发送'))
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(2)
  expect(bridge.sendChatOperation.mock.calls[1]).toEqual(bridge.sendChatOperation.mock.calls[0])
})

it.each(['末页不可用', '末页过期', '重复游标'] as const)('中间页冻结后%s只限制该房间，完整复核后才按原 ID 重试', async (failure) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const other = { ...s3Group, room_id: '!other', name: '独立群' }
  const frozen = { ...s3Group, send: { state: 'frozen', send_generation: 'first', departure_ids: ['pending'] } } as const
  host.operations = [queuedMessage]
  bridge.listRooms.mockResolvedValue(result({ items: [s3Group, other], next_cursor: null }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '重试发送' })
  host.revision++
  bridge.listRooms.mockClear().mockImplementation(async ({ cursor }) => {
    if (!cursor) return result({ items: [other], next_cursor: 'middle' })
    if (cursor === 'middle') return result({ items: [frozen], next_cursor: 'last' })
    if (failure === '重复游标') return result({ items: [], next_cursor: 'middle' })
    if (failure === '末页过期') return { ...result({ items: [], next_cursor: null }), revision: 1 }
    return { ...unavailable, revision: host.revision }
  })
  await poll(2000)
  expect(bridge.listRooms.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, 'middle', 'last'])
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  expect(screen.getByText(/此群已冻结/)).toBeTruthy()
  click('重试发送')
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  click(other.name)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':enabled')).toBe(true)
  click(s3Group.name)
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const last = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  host.revision++
  bridge.listRooms.mockImplementation(async ({ cursor }) => cursor ? last.promise : result({ items: [s3Group], next_cursor: 'end' }))
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  await act(async () => last.finish(result({ items: [other], next_cursor: null })))
  expect(field.matches(':enabled')).toBe(true)
  bridge.retryChatOperation.mockResolvedValue(result({ ...queuedMessage, state: 'sent', event_id: '$confirmed' }))
  await act(async () => fireEvent.click(retry))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: queuedMessage.operation_id })
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it.each(['冻结', '撤权'] as const)('重连后并发刷新发现%s，未完成的就绪页和迟到的旧末页都不能放行', async (restriction) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockClear().mockResolvedValueOnce(result({ items: [s3Group], next_cursor: 'old' }))
    .mockImplementationOnce(() => late.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  host.revision++
  const blocked = { ...s3Group, send: { state: 'frozen', departure_ids: ['blocked'], send_generation: 'first' } } as const
  bridge.listRooms.mockResolvedValueOnce(result({ items: [blocked], next_cursor: 'new' }))
    .mockResolvedValueOnce({ ...unavailable, revision: host.revision,
      reason: restriction === '撤权' ? 'REASON_SPACE_MEMBERSHIP_REVOKED' : 'REASON_UNAVAILABLE' })
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(screen.getByText(/此群已冻结/)).toBeTruthy()
  const abandoned = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockImplementationOnce(() => abandoned.promise)
    .mockResolvedValueOnce(result({ items: [s3Group], next_cursor: 'partial' }))
    .mockResolvedValueOnce({ ...unavailable, revision: host.revision })
  await act(async () => click('重试读取会话'))
  await act(async () => click('重试读取会话'))
  await act(async () => {
    late.finish(result({ items: [], next_cursor: null }))
    abandoned.finish(result({ items: [s3Group], next_cursor: 'abandoned' }))
  })
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  expect(bridge.listRooms.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, 'old', undefined, 'new', undefined, undefined, 'partial'])
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  expect(screen.getByText(/此群已冻结/)).toBeTruthy()
  fireEvent.click(retry)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it.each(['REASON_FORBIDDEN', 'REASON_SPACE_MEMBERSHIP_REVOKED'] as const)('本机队列先到不吞掉仍比房间授权新的 %s，离线重查失败仍禁发', async (reason) => {
  const { host, bridge } = s3Fixture()
  const poll = observeS3Polling()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const denied = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockImplementationOnce(() => denied.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  host.revision = 3
  await poll(2000)
  await act(async () => denied.finish({ ...unavailable, revision: 2, reason }))
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 4 })
  await act(async () => click('重试读取会话'))
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
})

it('末页明确拒绝后，离线重查的就绪页不能恢复权限，完整在线复核才能放行', async () => {
  const { bridge, result, host } = s3Fixture()
  const poll = observeS3Polling()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const last = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockResolvedValueOnce(result({ items: [s3Group], next_cursor: 'last' })).mockImplementationOnce(() => last.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => last.finish({ ...unavailable, reason: 'REASON_FORBIDDEN' }))
  expect(retry.matches(':disabled')).toBe(true)
  await act(async () => click('重试读取会话'))
  expect(retry.matches(':disabled')).toBe(true)
  expect(field.matches(':disabled')).toBe(true)
  host.revision++
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(field.matches(':enabled')).toBe(true)
  expect(retry.matches(':enabled')).toBe(true)
})

it('私聊换根页晚于队列到达，旧代回包忽略，同代换根立即禁止原操作重试', async () => {
  const { bridge, result, host } = s3Fixture()
  const poll = observeS3Polling()
  const direct = { room_id: s3Group.room_id, kind: 'dm', name: s3Group.name, peer_mxid: '@peer:matrix.example',
    membership: 'joined', join_event_id: '$self', unread: s3Unread } as const
  host.room = { ...direct, trust: { state: 'verified', invite_event_id: '$invite', join_event_id: '$peer' } }
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const changed: S3Room = { ...direct, trust: { state: 'invalidated', reason: 'key_changed' } }
  const page = result({ items: [changed], next_cursor: 'older' })
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockClear().mockResolvedValueOnce({ ...page, revision: 999, session_generation: 41 })
    .mockImplementationOnce(() => late.promise)
  await poll(2000)
  expect(field.matches(':enabled')).toBe(true)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  host.revision = 3
  await poll(2000)
  await act(async () => late.finish({ ...page, revision: 2 }))
  expect(bridge.listRooms).toHaveBeenCalledTimes(2)
  expect(screen.getByText(/对方主公钥已变更/)).toBeTruthy()
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it('翻页首批已收到撤回，后页断网失败也不回显旧编辑或开放原回复重试', async () => {
  const { bridge, result, host } = s3Fixture()
  const poll = observeS3Polling()
  host.operations = [{ ...queuedMessage, action: { kind: 'reply', target_event_id: currentMessage.event_id, text: '原回复' } }]
  bridge.listTimeline.mockResolvedValueOnce(result({ items: [currentMessage], next_cursor: 'older' }))
  const last = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('编辑')
  const withdrawn = { event_id: currentMessage.event_id, kind: 'redacted', sender_mxid: account.mxid, timestamp_ms: 2 } as const
  host.revision++
  bridge.listTimeline.mockResolvedValueOnce(result({ items: [withdrawn], next_cursor: 'older' })).mockImplementationOnce(() => last.promise)
  await act(async () => click('加载较早消息'))
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => last.finish({ ...unavailable, revision: host.revision }))
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.queryByDisplayValue(currentMessage.text)).toBeNull()
  expect(screen.getByText('消息已撤回')).toBeTruthy()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it('清理成功使此前正在加载的时间线游标失效，不续查旧水位', async () => {
  const { bridge, result } = s3Fixture()
  const first = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  const page = result({ items: [currentMessage], next_cursor: 'before-clear' })
  bridge.listTimeline.mockResolvedValueOnce(page).mockImplementationOnce(() => first.promise)
  bridge.clearRoomHistory.mockResolvedValue(result({ room_id: s3Group.room_id, boundary_event_id: currentMessage.event_id }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('加载较早消息')
  click('清理本机历史')
  await act(async () => click('确认清理'))
  await screen.findByText('暂无消息')
  await act(async () => first.finish(page))
  expect(bridge.listTimeline.mock.calls.some(([input]) => input.cursor === 'before-clear')).toBe(false)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
})

it('加载前页时断网保留正文，重连后接续，清理后迟到分页和水位以前的正文不回填', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const older = { ...currentMessage, event_id: '$older', text: '早期正文', timestamp_ms: 1 } as const
  const first = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  const page = result({ items: [currentMessage], next_cursor: 'older' })
  bridge.listTimeline.mockResolvedValueOnce(page).mockImplementationOnce(() => first.promise)
    .mockImplementation(async ({ cursor }) => cursor ? result({ items: [older], next_cursor: null }) : page)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('加载较早消息')
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => first.finish(page))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(bridge.listTimeline.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, undefined])
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(screen.getByText(older.text)).toBeTruthy()
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  bridge.listTimeline.mockImplementationOnce(() => late.promise)
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    return result({ room_id, boundary_event_id: currentMessage.event_id })
  })
  click('清理本机历史')
  await act(async () => click('确认清理'))
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.queryByText(older.text)).toBeNull()
  expect(screen.queryByText('正在读取消息…')).toBeNull()
  const newer = { ...currentMessage, event_id: '$newer', text: '清理后的新消息', timestamp_ms: 3 } as const
  bridge.listTimeline.mockClear().mockResolvedValue(result({ items: [newer, currentMessage, older], next_cursor: 'past' }))
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  await act(async () => late.finish(result({ items: [older], next_cursor: 'stale' })))
  expect(screen.getByText(newer.text)).toBeTruthy()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.queryByText(older.text)).toBeNull()
  expect(screen.queryByRole('button', { name: '加载较早消息' })).toBeNull()
  expect(bridge.listTimeline).toHaveBeenCalledTimes(1)
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, key_recovery: 'local_present',
    ciphertext_status: 'present_decrypted', next_cursor: null }))
  await act(async () => click('恢复本机历史'))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.getByText(older.text)).toBeTruthy()
})

it('清理成功回包晚于更新的本机队列也清除旧正文和草稿，但绝不接受旧代成功', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  const cleared = { ...result({ room_id: s3Group.room_id, boundary_event_id: currentMessage.event_id }), revision: 2 }
  const delayed = pendingS3<typeof cleared>()
  bridge.clearRoomHistory.mockResolvedValueOnce({ ...cleared, session_generation: 41, revision: 999 })
    .mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '待清草稿' } })
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  click('清理本机历史')
  await act(async () => click('确认清理'))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(field.value).toBe('待清草稿')
  click('确认清理')
  host.revision = 3
  await poll(2000)
  await act(async () => delayed.finish(cleared))
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(field.value).toBe('')
  expect(document.activeElement).toBe(screen.getByRole('button', { name: '清理本机历史' }))
})

it.each(['temporary_group', 'space_room'] as const)('换钥时禁止直接发送，空队列首条操作先入队再轮换出站 %s', async (kind) => {
  const { host, bridge, result, room } = s3SpaceFixture()
  const selected = kind === 'space_room' ? room : s3Group
  const generation = selected.send.send_generation
  const events: string[] = []
  let rotated: string | undefined
  bridge.listRooms.mockImplementation(async () => result({ items: [{
    ...selected, send: { state: rotated === generation ? 'ready' : 'rotating_keys', send_generation: generation },
  }], next_cursor: null }))
  let resume!: () => void
  const worker = new Promise<void>((resolve) => { resume = resolve })
  bridge.sendChatOperation.mockImplementation(async (input) => {
    events.push(`enqueue:${input.operation_id}`)
    host.operations.push({ ...input, state: 'sending' })
    await worker
    rotated = generation
    events.push(`rotate:${rotated}`, `send:${input.operation_id}`)
    host.operations = [{ ...input, state: 'sent', event_id: '$first' }]
    host.timeline = [{ event_id: '$first', operation_id: input.operation_id, kind: 'message',
      text: input.action.text!, sender_mxid: account.mxid, timestamp_ms: 1, edited: false }]
    host.revision++
    return result(host.operations[0])
  })
  render(<App bridge={bridge} />)
  if (kind === 'space_room') await openS3Space()
  else await openS3Room()
  expect(await screen.findByText('正在更换群密钥，完成后可重试。')).toBeTruthy()
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  expect(screen.getByRole('button', { name: '发送消息' }).matches(':disabled')).toBe(true)
  expect(host.operations).toHaveLength(0)
  click('撰写待发消息')
  const field = screen.getByRole('textbox', { name: '待发消息' })
  expect(document.activeElement).toBe(field)
  fireEvent.change(field, { target: { value: '换钥后首条消息' } })
  fireEvent.keyDown(field, { key: 'Enter' })
  await screen.findByText('消息发送中…')
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  const operation = host.operations[0]
  expect(operation).toMatchObject({ operation_id: expect.stringMatching(/^[a-f0-9-]{36}$/), room_id: selected.room_id,
    action: { kind: 'text', text: '换钥后首条消息' } })
  expect(events).toEqual([`enqueue:${operation.operation_id}`])
  expect(screen.queryByText('换钥后首条消息')).toBeNull()
  await act(async () => resume())
  await screen.findByText('换钥后首条消息')
  expect(events).toEqual([`enqueue:${operation.operation_id}`, `rotate:${generation}`, `send:${operation.operation_id}`])
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(false)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
})
