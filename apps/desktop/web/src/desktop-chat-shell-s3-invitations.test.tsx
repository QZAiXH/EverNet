// @vitest-environment jsdom
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { S3Bridge, S3Operation, S3Result, S3Room, S3RoomMember, S3RoomSendState, S3SpaceDeparture, S3SpaceMember } from '@evernet/shared-ts'
import { App } from './app'
import {
  offlineSnapshot, unavailable, account, click, currentMessage, observeS3Polling, openS3Room, openS3Space,
  pendingS3, s3Group, s3SpaceFixture, s3Unread,
} from './desktop-chat-shell.test-helpers'

it.each(['退群', '移人', '撤邀', '解绑'])('等待成员复核时冻结关联群，原%s确认不得再提交', async (action) => {
  const { host, bridge, result, own, room, peer, binding } = s3SpaceFixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<void>()
  const leaving = action === '退群'
  const self = { ...own, role: leaving ? 'member' as const : 'owner' as const }
  bridge.listSpaceMembers.mockImplementation(async () => result([self, peer]))
  host.members = [{ mxid: own.mxid, membership: 'joined', join_event_id: room.join_event_id, can_remove: false }]
  if (action === '移人') host.members.push({ mxid: peer.mxid, membership: 'joined', join_event_id: '$otherJoin', can_remove: true })
  if (action === '撤邀') host.members.push({ mxid: peer.mxid, membership: 'invited', invite_event_id: '$otherInvite', can_revoke_invite: true })
  const unbindSpaceRoom = vi.fn<S3Bridge['unbindSpaceRoom']>(async () => result(null))
  render(<App bridge={{ ...bridge, unbindSpaceRoom }} />)
  await openS3Space()
  if (!leaving) {
    click('空间信息')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  }
  const opener = leaving ? '退出群聊' : action === '移人' ? '移出群聊' : action === '撤邀' ? '撤销群邀请' : '解绑关联群'
  fireEvent.click(await screen.findByRole('button', { name: opener }))
  if (leaving) bridge.listSpaceMembers.mockClear().mockImplementationOnce(async () => {
    await delayed.promise
    return result([self, peer])
  })
  else bridge.listRoomMembers.mockClear().mockImplementationOnce(async () => {
    await delayed.promise
    return result({ items: host.members, next_cursor: null })
  })
  await act(async () => click(leaving ? '确认退群' : action === '解绑' ? '确认解绑' : `确认${opener}`))
  expect(leaving ? bridge.listSpaceMembers : bridge.listRoomMembers).toHaveBeenCalledTimes(1)
  host.revision++
  bridge.listSpaceRooms.mockImplementation(async () => result([{ ...binding, frozen: true }]))
  await poll(2000)
  await act(async () => delayed.finish())
  expect(bridge.leaveRoom).not.toHaveBeenCalled()
  expect(bridge.removeRoomMember).not.toHaveBeenCalled()
  expect(bridge.revokeRoomInvite).not.toHaveBeenCalled()
  expect(unbindSpaceRoom).not.toHaveBeenCalled()
})

it.each(['创建关联群', '生成邀请', '撤销邀请', '重发邀请'])('所有者资格失效后，旧表单不能继续%s', async (action) => {
  const { host, bridge, result, peer } = s3SpaceFixture()
  const poll = observeS3Polling()
  const createSpaceRoom = vi.fn<S3Bridge['createSpaceRoom']>()
  const revokeSpaceInvite = vi.fn<S3Bridge['revokeSpaceInvite']>()
  const revoke = pendingS3<S3Result<null>>()
  const access = pendingS3<void>()
  const invite = { invite_id: 'active', max_uses: 1, used_count: 0, created_at: '2026-01-01T00:00:00Z',
    expires_at: '2099-01-01T00:00:00Z', status: 'active' } as const
  bridge.listSpaceInvites.mockResolvedValue(result([invite]))
  revokeSpaceInvite.mockImplementationOnce(() => revoke.promise)
  render(<App bridge={{ ...bridge, createSpaceRoom, revokeSpaceInvite }} />)
  await openS3Space()
  const group = action === '创建关联群'
  const resend = action === '重发邀请'
  const title = group ? action : '空间邀请'
  await act(async () => click(title))
  const dialog = within(screen.getByRole('dialog', { name: title }))
  if (group) fireEvent.change(dialog.getByLabelText('群名称'), { target: { value: '新群' } })
  else if (action !== '撤销邀请') fireEvent.click(dialog.getByRole('button', { name: resend ? action : '创建空间邀请' }))
  const submit = dialog.getByRole('button', { name: group ? '创建群聊' : action === '撤销邀请' ? action : '生成邀请' })
  if (resend) {
    await act(async () => fireEvent.click(submit))
    expect(revokeSpaceInvite).toHaveBeenCalledTimes(1)
  }
  host.revision++
  bridge.listSpaceMembers.mockImplementationOnce(async () => { await access.promise; return result([peer]) })
  await poll(2000)
  await act(async () => {
    access.finish()
    for (let turn = 0; turn < 5; turn++) await Promise.resolve()
    if (resend) revoke.finish(result(null))
    else fireEvent.click(submit)
  })
  expect(createSpaceRoom).not.toHaveBeenCalled()
  expect(bridge.createS3SpaceInvite).not.toHaveBeenCalled()
  expect(revokeSpaceInvite).toHaveBeenCalledTimes(resend ? 1 : 0)
})

it.each(['移出群聊', '撤销群邀请', '解绑关联群'])('成员复核与轮询同轮完成，%s提交前必须看到最新事件', async (action) => {
  const { host, bridge, result, own, room, peer } = s3SpaceFixture()
  const poll = observeS3Polling()
  const unbindSpaceRoom = vi.fn<S3Bridge['unbindSpaceRoom']>()
  const revoke = action === '撤销群邀请'
  const unbind = action === '解绑关联群'
  const self = { mxid: own.mxid, membership: 'joined', join_event_id: room.join_event_id, can_remove: false } as const
  const previous: S3RoomMember = revoke ? { mxid: peer.mxid, membership: 'invited', invite_event_id: '$oldInvite', can_revoke_invite: true } :
    { mxid: peer.mxid, membership: 'joined', join_event_id: '$oldJoin', can_remove: true }
  const next: S3RoomMember = revoke ? { mxid: peer.mxid, membership: 'invited', invite_event_id: '$newInvite', can_revoke_invite: true } :
    { mxid: peer.mxid, membership: 'joined', join_event_id: '$newJoin', can_remove: true }
  host.members = unbind ? [self] : [self, previous]
  render(<App bridge={{ ...bridge, unbindSpaceRoom }} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: action }))
  const check = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const refresh = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRoomMembers.mockClear().mockImplementationOnce(() => check.promise).mockImplementationOnce(() => refresh.promise)
  await act(async () => click(unbind ? '确认解绑' : `确认${action}`))
  await poll(2000)
  expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
  await act(async () => {
    host.revision++
    check.finish(result({ items: host.members, next_cursor: null }))
    host.revision++
    host.members = [self, next]
    refresh.finish(result({ items: host.members, next_cursor: null }))
  })
  expect(bridge.removeRoomMember).not.toHaveBeenCalled()
  expect(bridge.revokeRoomInvite).not.toHaveBeenCalled()
  expect(unbindSpaceRoom).not.toHaveBeenCalled()
})

it('所有者可创建关联群，复核仅剩自己后可按原绑定解绑', async () => {
  const { host, bridge, result, own, room } = s3SpaceFixture()
  host.members = [{ mxid: own.mxid, membership: 'joined', join_event_id: room.join_event_id, can_remove: false }]
  const createSpaceRoom = vi.fn<S3Bridge['createSpaceRoom']>(async () => result(room))
  const unbindSpaceRoom = vi.fn<S3Bridge['unbindSpaceRoom']>(async () => result(null))
  render(<App bridge={{ ...bridge, createSpaceRoom, unbindSpaceRoom }} />)
  await openS3Space()
  click('创建关联群')
  fireEvent.change(screen.getByLabelText('群名称'), { target: { value: room.name } })
  await act(async () => click('创建群聊'))
  expect(createSpaceRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, space_id: room.space_id, name: room.name })
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: '解绑关联群' }))
  await act(async () => click('确认解绑'))
  expect(unbindSpaceRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, space_id: room.space_id,
    matrix_room_id: room.room_id, binding_id: room.binding_id })
})

async function openInviteForm(associated = false, other?: S3Room, send: S3RoomSendState = s3Group.send,
  joinedPeer?: Extract<S3RoomMember, { membership: 'joined' }>) {
  const { host, bridge, result, room, own, peer, binding } = s3SpaceFixture()
  const selected = { ...(associated ? room : s3Group), send }
  host.room = selected
  host.revision = 402
  if (other) bridge.listRooms.mockImplementation(async () => result({ items: [selected, other], next_cursor: null }))
  if (other?.kind === 'space_room') bridge.listSpaceRooms.mockImplementation(async () => result([binding, {
    ...binding, matrix_room_id: other.room_id, binding_id: other.binding_id, name: other.name,
    send_generation: other.send.send_generation,
  }]))
  host.members = [{ mxid: own.mxid, membership: 'joined', join_event_id: selected.join_event_id, can_remove: false }]
  if (joinedPeer) {
    host.members.push(joinedPeer)
    bridge.listSpaceMembers.mockImplementation(async () => result([own, peer, {
      mxid: joinedPeer.mxid, role: 'member', membership_id: 'other-space',
    }]))
  }
  const poll = observeS3Polling()
  const inviteToRoom = vi.fn<S3Bridge['inviteToRoom']>(async () => result({ room_id: selected.room_id,
    invite_event_id: '$invite' as const, inviter_mxid: own.mxid, invitee_mxid: peer.mxid }))
  render(<App bridge={{ ...bridge, inviteToRoom }} />)
  if (associated) await openS3Space()
  else await openS3Room()
  const beforeDrawer = vi.mocked(window.setInterval).mock.calls.length
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  await screen.findByText(`${own.mxid} · 已入群`)
  fireEvent.change(screen.getByLabelText('邀请账号'), { target: { value: associated ? peer.membership_id : peer.mxid } })
  const page = (revision: number, items: S3Room[] = [selected], next_cursor: string | null = null) =>
    ({ ...result({ items, next_cursor }), revision })
  return { host, bridge, inviteToRoom, peer, own, binding, room, selected, result, page, poll, beforeDrawer }
}

async function overlapInviteCheck(...args: Parameters<typeof openInviteForm>) {
  const fixture = await openInviteForm(...args)
  const { host, bridge, poll } = fixture
  const check = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const refresh = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.listRooms.mockClear().mockImplementationOnce(() => check.promise).mockImplementationOnce(() => refresh.promise)
  await act(async () => click('邀请入群'))
  expect(bridge.listRooms).toHaveBeenCalledTimes(1)
  async function startPoll() {
    host.revision = 404
    await poll(2000)
    expect(bridge.listRooms).toHaveBeenCalledTimes(2)
    host.revision = 415
  }
  return { ...fixture, check, refresh, startPoll }
}

it.each(['预检先回', '轮询先回', '轮询分页', '预检分页', '关联群'])('邀请预检遇到普通轮询，%s时完整复核后只提交一次', async (order) => {
  const { startPoll, bridge, inviteToRoom, check, refresh, selected, page, peer } = await overlapInviteCheck(order === '关联群')
  await startPoll()
  await act(async () => click('邀请入群'))
  if (order === '轮询先回' || order === '预检分页') await act(async () => refresh.finish(page(413)))
  else await act(async () => check.finish(page(411)))
  expect(inviteToRoom).not.toHaveBeenCalled()
  if (order.endsWith('分页')) {
    const last = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    bridge.listRooms.mockImplementationOnce(() => last.promise)
    await act(async () => order === '轮询分页' ? refresh.finish(page(413, [selected], 'more')) :
      check.finish(page(411, [selected], 'more')))
    expect(bridge.listRooms.mock.calls.at(-1)?.[0].cursor).toBe('more')
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => last.finish(page(415, [])))
  } else if (order === '轮询先回') await act(async () => check.finish(page(411)))
  else await act(async () => refresh.finish(page(413)))
  expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
  expect(screen.queryByText('聊天操作暂未确认，请刷新后重试。')).toBeNull()
})

it.each([
  ['预检先回', false], ['轮询先回', false], ['预检先回', true], ['轮询先回', true],
] as const)('邀请预检期间其他群换钥，%s，轮询仍是旧钥 %s，只邀请目标群一次', async (order, olderPoll) => {
  const other = { ...s3Group, room_id: '!other', name: '另一群' }
  const { startPoll, inviteToRoom, check, refresh, selected, page, peer } = await overlapInviteCheck(false, other)
  const rotating = { ...other, send: { state: 'rotating_keys', send_generation: 'next' } } as const
  const receipt = pendingS3<Awaited<ReturnType<S3Bridge['inviteToRoom']>>>()
  inviteToRoom.mockImplementationOnce(() => receipt.promise)
  await startPoll()
  const preflight = () => check.finish(page(olderPoll ? 415 : 411, [selected, rotating]))
  const poll = () => refresh.finish(page(413, [selected, olderPoll ? other : rotating]))
  await act(async () => order === '预检先回' ? preflight() : poll())
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => order === '预检先回' ? poll() : preflight())
  expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
  await act(async () => click(other.name))
  expect(screen.getByText(/正在更换群密钥/)).toBeTruthy()
  await act(async () => receipt.finish({ ...unavailable, revision: 415 }))
  expect(inviteToRoom).toHaveBeenCalledTimes(1)
})

async function forceInviteRefresh(fixture: Awaited<ReturnType<typeof overlapInviteCheck>>, checked = false) {
  const { bridge, startPoll, host, result, check, page } = fixture
  const sent = pendingS3<S3Result<S3Operation>>()
  const forced = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  bridge.sendChatOperation.mockImplementationOnce(() => sent.promise)
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '并发消息' } })
  await act(async () => click('发送消息'))
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  await startPoll()
  if (checked) await act(async () => check.finish(page(411)))
  bridge.listRooms.mockImplementationOnce(() => forced.promise)
  await act(async () => sent.finish(result({ ...bridge.sendChatOperation.mock.calls[0][0], state: 'sent', event_id: '$ack' })))
  expect(bridge.listRooms).toHaveBeenCalledTimes(3)
  host.revision = 420
  return forced
}

describe.each(['普通先回', '强刷先回'])('邀请预检与空间授权刷新重叠，%s', (order) => {
  it.each(['另一空间待办', '同空间其他群待办', '目标群旧绑定待办', '目标群已确认待办',
    '目标群待办', '新响应含目标群待办', '本人撤权', '受邀人撤权'])(
    '按范围复核%s', async (scenario) => {
      const fixture = await overlapInviteCheck(true)
      const { bridge, room, own, peer, result, refresh, page, inviteToRoom } = fixture
      const older = pendingS3<S3Result<readonly S3SpaceDeparture[]>>()
      const newer = pendingS3<S3Result<readonly S3SpaceDeparture[]>>()
      bridge.listSpaceDepartures.mockImplementationOnce(() => older.promise).mockImplementationOnce(() => newer.promise)
      const forced = await forceInviteRefresh(fixture, true)
      await act(async () => refresh.finish(page(413)))
      await act(async () => forced.finish(page(417)))
      const departing = scenario === '本人撤权' || scenario === '另一空间待办' ? own : scenario === '受邀人撤权' ? peer :
        { mxid: '@other:matrix.example', membership_id: 'other-member' }
      const departure: S3SpaceDeparture = { ...departing, space_id: scenario === '另一空间待办' ? 'space-b' : room.space_id,
        departure_id: 'exit', rooms: scenario.endsWith('撤权') ? [] : [{
          matrix_room_id: scenario === '同空间其他群待办' ? '!other' : room.room_id,
          binding_id: scenario === '目标群旧绑定待办' ? 'old-binding' : room.binding_id,
          status: scenario === '目标群已确认待办' ? 'confirmed' : 'pending',
        }] }
      const equivalent = ['另一空间待办', '同空间其他群待办', '目标群旧绑定待办', '目标群已确认待办'].includes(scenario)
      const newerHasDeparture = equivalent || scenario === '新响应含目标群待办'
      const earlier = () => older.finish({ ...result(newerHasDeparture ? [] : [departure]), revision: 416 })
      const later = () => newer.finish({ ...result(newerHasDeparture ? [departure] : []), revision: 421 })
      await act(async () => order === '普通先回' ? earlier() : later())
      expect(inviteToRoom).not.toHaveBeenCalled()
      await act(async () => order === '普通先回' ? later() : earlier())
      expect(inviteToRoom).toHaveBeenCalledTimes(equivalent ? 1 : 0)
    })

  it.each(['新增其他成员', '成员列表换序', '成员字段换序', '本人缺失', '受邀人缺失', '本人降权', '受邀人换代',
    '重复本人', '重复受邀人'])('按范围复核空间成员%s', async (scenario) => {
    const fixture = await overlapInviteCheck(true)
    const { bridge, own, peer, result, refresh, page, inviteToRoom } = fixture
    const older = pendingS3<S3Result<readonly S3SpaceMember[]>>()
    const newer = pendingS3<S3Result<readonly S3SpaceMember[]>>()
    bridge.listSpaceMembers.mockImplementationOnce(() => older.promise).mockImplementationOnce(() => newer.promise)
    const forced = await forceInviteRefresh(fixture, true)
    const members: S3SpaceMember[] = scenario === '新增其他成员' ?
      [own, peer, { mxid: '@other:matrix.example', role: 'member', membership_id: 'other' }] :
      scenario === '成员列表换序' ? [peer, own] :
      scenario === '成员字段换序' ? [{ role: own.role, membership_id: own.membership_id, mxid: own.mxid }, peer] :
      scenario === '本人缺失' ? [peer] : scenario === '受邀人缺失' ? [own] :
      scenario === '本人降权' ? [{ ...own, role: 'member' }, peer] :
      scenario === '受邀人换代' ? [own, { ...peer, membership_id: 'new' }] :
      scenario === '重复本人' ? [own, own, peer] : [own, peer, peer]
    await act(async () => refresh.finish(page(413)))
    await act(async () => forced.finish(page(417)))
    const equivalent = ['新增其他成员', '成员列表换序', '成员字段换序'].includes(scenario)
    const earlier = () => older.finish({ ...result(equivalent ? [own, peer] : members), revision: 416 })
    const later = () => newer.finish({ ...result(equivalent ? members : [own, peer]), revision: 421 })
    await act(async () => order === '普通先回' ? earlier() : later())
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => order === '普通先回' ? later() : earlier())
    expect(inviteToRoom).toHaveBeenCalledTimes(equivalent ? 1 : 0)
  })
})

it.each(['字段换序', '列表换序', '理由变化', '成员缺失', '成员重复'])(
  '邀请预检逐人核验详情%s时比较账号和理由', async (scenario) => {
    const first = { mxid: '@first:matrix.example', reason: 'unverified' } as const
    const second = { mxid: '@second:matrix.example', reason: 'key_changed' } as const
    const send = { state: 'pending_verification', send_generation: 'first', pending_members: [first, second] } as const
    const { startPoll, check, refresh, page, selected, inviteToRoom } = await overlapInviteCheck(false, undefined, send)
    const pending_members: Extract<S3RoomSendState, { state: 'pending_verification' }>['pending_members'] =
      scenario === '字段换序' ? [{ reason: first.reason, mxid: first.mxid }, second] :
      scenario === '列表换序' ? [second, first] :
      scenario === '理由变化' ? [{ ...first, reason: 'no_trusted_device' }, second] :
      scenario === '成员缺失' ? [second] : [first, second, second]
    await startPoll()
    const preflight = () => check.finish(page(411, [{ ...selected, send: { ...send, pending_members } }]))
    const poll = () => refresh.finish(page(413))
    await act(async () => scenario === '成员重复' ? poll() : preflight())
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => scenario === '成员重复' ? preflight() : poll())
    expect(inviteToRoom).toHaveBeenCalledTimes(scenario.endsWith('换序') ? 1 : 0)
  })

it.each(['普通先回', '强刷先回', '预检最后', '预检已等待'])('邀请预检与发送成功强刷重叠，%s时等到复核完成只提交一次', async (order) => {
  const fixture = await overlapInviteCheck()
  const { check, refresh, page, selected, peer, inviteToRoom } = fixture
  const forced = await forceInviteRefresh(fixture, order === '预检已等待')
  if (order !== '预检最后' && order !== '预检已等待') await act(async () => check.finish(page(411)))
  const poll = () => refresh.finish(page(413))
  const force = () => forced.finish(page(417))
  await act(async () => order === '强刷先回' ? force() : poll())
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => order === '强刷先回' ? poll() : force())
  if (order === '预检最后') {
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => check.finish(page(411)))
  }
  expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
})

it.each(['预检', '轮询', '强刷'])('邀请预检与发送成功强刷重叠，%s仅改变发送字段顺序，成员逆序仍只提交一次', async (source) => {
  const fixture = await overlapInviteCheck()
  const { bridge, host, result, check, refresh, page, selected, peer, inviteToRoom } = fixture
  const older = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const other = { mxid: '@other:matrix.example', membership: 'joined', join_event_id: '$other', can_remove: true } as const
  const self = host.members[0]
  bridge.listRoomMembers.mockImplementationOnce(() => older.promise)
    .mockImplementationOnce(async () => result({ items: [other, self], next_cursor: null }))
  const forced = await forceInviteRefresh(fixture)
  const reordered = { ...selected, send: { send_generation: selected.send.send_generation, state: 'ready' } } as const
  await act(async () => check.finish(page(411, [source === '预检' ? reordered : selected])))
  await act(async () => forced.finish(page(417, [source === '强刷' ? reordered : selected])))
  await act(async () => refresh.finish(page(413, [source === '轮询' ? reordered : selected])))
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => older.finish({ ...result({ items: [self, other], next_cursor: null }), revision: 413 }))
  expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
})

it.each(['普通先回', '强刷先回'])('邀请预检与发送成功强刷重叠，%s时被替代的分页只复核、不覆盖新房间', async (order) => {
  const fixture = await overlapInviteCheck()
  const { bridge, check, refresh, page, selected, inviteToRoom } = fixture
  const forced = await forceInviteRefresh(fixture)
  const tail = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const newer = { ...s3Group, room_id: '!new', name: '新发现的群' }
  bridge.listRooms.mockImplementationOnce(() => tail.promise)
  const receipt = pendingS3<Awaited<ReturnType<S3Bridge['inviteToRoom']>>>()
  inviteToRoom.mockImplementationOnce(() => receipt.promise)
  await act(async () => check.finish(page(411)))
  const poll = () => refresh.finish(page(413, [], 'more'))
  const force = () => forced.finish(page(417, [selected, newer]))
  await act(async () => order === '普通先回' ? poll() : force())
  await act(async () => order === '普通先回' ? force() : poll())
  expect(bridge.listRooms.mock.calls.at(-1)?.[0].cursor).toBe('more')
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => tail.finish(page(419)))
  expect(inviteToRoom).toHaveBeenCalledTimes(1)
  expect(screen.queryByRole('button', { name: newer.name })).toBeTruthy()
  await act(async () => receipt.finish({ ...unavailable, revision: 420 }))
})

it.each(['群成员', '空间成员', '绑定', '待办', '本人重入', '成员换代', '绑定冻结', '退群待办',
  '成员失联', '成员旧会话'])('邀请预检与发送成功强刷重叠，迟到的%s必须完整且授权一致', async (source) => {
  const fixture = await overlapInviteCheck(true)
  const { host, bridge, result, own, peer, binding, room, check, refresh, page, inviteToRoom } = fixture
  const held = pendingS3<void>()
  const delayed = async <Value,>(value: Value) => {
    await held.promise
    if (source === '成员失联') return { ...unavailable, revision: 413 }
    return { ...result(value), revision: 413, session_generation: source === '成员旧会话' ? 41 : 42 }
  }
  if (source === '空间成员' || source === '成员换代') {
    bridge.listSpaceMembers.mockImplementationOnce(() => delayed([own, source === '空间成员' ? peer : { ...peer, membership_id: 'next' }]))
  } else if (source === '绑定' || source === '绑定冻结') {
    bridge.listSpaceRooms.mockImplementationOnce(() => delayed([{ ...binding, frozen: source === '绑定冻结' }]))
  } else if (source === '待办' || source === '退群待办') {
    bridge.listSpaceDepartures.mockImplementationOnce(() => delayed<S3SpaceDeparture[]>(source === '待办' ? [] : [{
      space_id: room.space_id, mxid: peer.mxid, membership_id: peer.membership_id, departure_id: 'exit',
      rooms: [{ matrix_room_id: room.room_id, binding_id: binding.binding_id, status: 'pending' }],
    }]))
  } else {
    const members: S3RoomMember[] = source === '本人重入' ?
      [{ mxid: own.mxid, membership: 'joined', join_event_id: '$next', can_remove: false }] : host.members
    bridge.listRoomMembers.mockImplementationOnce(() => delayed({ items: members, next_cursor: null }))
  }
  const forced = await forceInviteRefresh(fixture)
  await act(async () => check.finish(page(411)))
  await act(async () => forced.finish(page(417)))
  await act(async () => refresh.finish(page(413)))
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => held.finish())
  expect(inviteToRoom).toHaveBeenCalledTimes(['群成员', '空间成员', '绑定', '待办'].includes(source) ? 1 : 0)
})

describe.each(['临时群', '关联群'])('%s邀请预检期间第三人拒邀', (group) => {
  it.each([
    ['串行', '授权不变'], ['旧扫描先回', '授权不变'], ['新扫描先回', '授权不变'],
    ['串行', '目标曾待邀'], ['旧扫描先回', '本人缺失'], ['新扫描先回', '本人旧 JOIN'],
    ['旧扫描先回', '目标曾加入'], ['新扫描先回', '目标曾待邀'], ['新扫描先回', '第三人重复'],
  ])('%s且%s', async (order, scenario) => {
    const fixture = await overlapInviteCheck(group === '关联群')
    const { host, bridge, result, own, peer, selected, refresh, check, page, inviteToRoom } = fixture
    const older = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
    const newer = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
    const third = { mxid: '@third:matrix.example', membership: 'invited', invite_event_id: '$third', can_revoke_invite: true } as const
    const previous: S3RoomMember[] = [third, ...host.members]
    if (scenario === '本人缺失') previous.pop()
    if (scenario === '本人旧 JOIN') previous[1] = { mxid: own.mxid, membership: 'joined', join_event_id: '$old', can_remove: false }
    if (scenario === '目标曾加入') previous.push({ mxid: peer.mxid, membership: 'joined', join_event_id: '$joined', can_remove: true })
    if (scenario === '目标曾待邀') previous.push({ ...third, mxid: peer.mxid, invite_event_id: '$peer' })
    if (scenario === '第三人重复') previous.push(third)
    const poll = () => older.finish({ ...result({ items: previous, next_cursor: null }), revision: 413 })
    const force = () => newer.finish({ ...result({ items: host.members, next_cursor: null }), revision: 418 })
    bridge.listRoomMembers.mockClear().mockImplementationOnce(() => older.promise).mockImplementationOnce(() => newer.promise)
    if (order === '串行') poll()
    const forced = await forceInviteRefresh(fixture)
    expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
    await act(async () => refresh.finish(page(412)))
    await act(async () => forced.finish(page(417)))
    if (order === '旧扫描先回') await act(async () => poll())
    await act(async () => force())
    if (order === '新扫描先回') await act(async () => poll())
    expect(screen.queryByText(`${third.mxid} · 待接受邀请`)).toBeNull()
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => check.finish(page(420)))
    if (scenario === '授权不变') {
      expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
    } else expect(inviteToRoom).not.toHaveBeenCalled()
  })
})

it.each(['一致', '已有邀请', '缺页'])('邀请预检与发送成功强刷重叠，旧群成员分页迟到且%s', async (scenario) => {
  const fixture = await overlapInviteCheck()
  const { bridge, result, host, peer, check, refresh, page, inviteToRoom } = fixture
  const head = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const tail = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRoomMembers.mockImplementationOnce(() => head.promise)
  const forced = await forceInviteRefresh(fixture)
  await act(async () => check.finish(page(411)))
  await act(async () => forced.finish(page(417)))
  await act(async () => refresh.finish(page(413)))
  bridge.listRoomMembers.mockImplementationOnce(() => tail.promise)
  await act(async () => head.finish({ ...result({ items: host.members, next_cursor: 'older' }), revision: 413 }))
  expect(bridge.listRoomMembers.mock.calls.at(-1)?.[0].cursor).toBe('older')
  expect(inviteToRoom).not.toHaveBeenCalled()
  const items: S3RoomMember[] = scenario === '已有邀请' ?
    [{ mxid: peer.mxid, membership: 'invited', invite_event_id: '$other', can_revoke_invite: true }] : []
  await act(async () => tail.finish(scenario === '缺页' ? { ...unavailable, revision: 419 } : result({ items, next_cursor: null })))
  expect(inviteToRoom).toHaveBeenCalledTimes(scenario === '一致' ? 1 : 0)
})

it.each(['一致', '新名单已有邀请', '旧末页有邀请', '旧末页失联', '旧末页会话错误', '旧末页重复成员', '新名单缺页'])(
  '邀请预检与发送成功强刷重叠，旧群成员首页先到，末页后到且%s', async (scenario) => {
    const fixture = await overlapInviteCheck()
    const { bridge, result, host, peer, check, refresh, page, inviteToRoom } = fixture
    const tail = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
    const head = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
    const invited = { mxid: peer.mxid, membership: 'invited', invite_event_id: '$other', can_revoke_invite: true } as const
    bridge.listRoomMembers.mockImplementationOnce(() => head.promise)
    bridge.sendChatOperation.mockImplementationOnce(async (input) => result({ ...input, state: 'sent', event_id: '$ack' }))
    await fixture.startPoll()
    bridge.listRoomMembers.mockImplementationOnce(() => tail.promise)
    await act(async () => head.finish({ ...result({ items: host.members, next_cursor: 'older' }), revision: 413 }))
    expect(bridge.listRoomMembers.mock.calls.at(-1)?.[0].cursor).toBe('older')
    host.revision = 417
    host.members = scenario === '新名单已有邀请' ? [...host.members, invited] : host.members
    if (scenario === '新名单缺页') bridge.listRoomMembers.mockImplementationOnce(async () =>
      result({ items: host.members, next_cursor: 'newer' }))
      .mockResolvedValueOnce({ ...unavailable, revision: 417 })
    await act(async () => check.finish(page(411)))
    await act(async () => refresh.finish(page(413)))
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '触发成员强刷' } })
    await act(async () => click('发送消息'))
    expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
    if (scenario === '新名单已有邀请') expect(screen.getByText(`${peer.mxid} · 待接受邀请`)).toBeTruthy()
    expect(inviteToRoom).not.toHaveBeenCalled()
    const oldTail = scenario === '旧末页有邀请' ? [invited] : scenario === '旧末页重复成员' ? host.members : []
    const lastPage = { ...result({ items: oldTail, next_cursor: null }), revision: 419 }
    await act(async () => tail.finish(scenario === '旧末页失联' ? { ...unavailable, revision: 419 } :
      scenario === '旧末页会话错误' ? { ...lastPage, session_generation: 41 } : lastPage))
    if (scenario === '新名单已有邀请') expect(screen.getByText(`${peer.mxid} · 待接受邀请`)).toBeTruthy()
    expect(inviteToRoom).toHaveBeenCalledTimes(scenario === '一致' ? 1 : 0)
  })

it.each(['一致', '新末页已有邀请', '新末页拒绝'])('邀请预检期间新成员扫描未完成，旧末页先返回，%s', async (scenario) => {
  const fixture = await overlapInviteCheck()
  const { host, bridge, result, peer, refresh, page, inviteToRoom } = fixture
  const older = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const newer = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRoomMembers.mockImplementationOnce(async () => ({ ...result({ items: host.members, next_cursor: 'old' }), revision: 413 }))
    .mockImplementationOnce(() => older.promise)
    .mockImplementationOnce(async () => ({ ...result({ items: host.members, next_cursor: 'new' }), revision: 417 }))
    .mockImplementationOnce(() => newer.promise)
  const forced = await forceInviteRefresh(fixture, true)
  await act(async () => refresh.finish(page(413)))
  await act(async () => forced.finish(page(417)))
  expect(bridge.listRoomMembers.mock.calls.at(-1)?.[0].cursor).toBe('new')
  await act(async () => older.finish({ ...result({ items: [], next_cursor: null }), revision: 419 }))
  expect(inviteToRoom).not.toHaveBeenCalled()
  const members: S3RoomMember[] = scenario === '新末页已有邀请' ?
    [{ mxid: peer.mxid, membership: 'invited', invite_event_id: '$other', can_revoke_invite: true }] : []
  await act(async () => newer.finish(scenario === '新末页拒绝' ? { ...unavailable, reason: 'REASON_FORBIDDEN', revision: 421 } :
    { ...result({ items: members, next_cursor: null }), revision: 421 }))
  expect(inviteToRoom).toHaveBeenCalledTimes(scenario === '一致' ? 1 : 0)
})

describe.each(['旧绑定先回', '新绑定先回'])('邀请关联群与发送成功强刷重叠，%s', (order) => {
  it.each(['同空间其他群换钥', '仅目标名称变更', '目标换绑定', '目标换发送代次', '目标冻结', '目标缺失', '目标绑定重复',
    '新绑定冻结', '拒绝', '失联', '旧会话', '响应早于请求'])(
    '%s时按目标绑定复核', async (scenario) => {
      const otherRoom = { ...s3Group, kind: 'space_room', space_id: 'space-a', room_id: '!other',
        binding_id: 'other', name: '同空间另一群' } as const
      const fixture = await overlapInviteCheck(true, otherRoom)
      const { bridge, binding, check, refresh, page, result, selected, peer, inviteToRoom } = fixture
      const older = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceRooms']>>>()
      const newer = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceRooms']>>>()
      const other = { ...binding, matrix_room_id: otherRoom.room_id, binding_id: otherRoom.binding_id, name: otherRoom.name }
      bridge.listSpaceRooms.mockImplementationOnce(() => older.promise).mockImplementationOnce(() => newer.promise)
      const forced = await forceInviteRefresh(fixture)
      const target = scenario === '目标换绑定' ? { ...binding, binding_id: 'next' } :
        scenario === '目标换发送代次' ? { ...binding, send_generation: 'next' } :
        scenario === '目标冻结' ? { ...binding, frozen: true } :
        scenario === '仅目标名称变更' ? { ...binding, name: '新名称' } : binding
      const oldList = scenario === '目标缺失' ? [other] : scenario === '目标绑定重复' ?
        [binding, { ...binding, binding_id: 'duplicate' }, other] : [scenario === '仅目标名称变更' ? binding : target, other]
      const newList = scenario === '仅目标名称变更' ? [target, other] :
        [{ ...binding, frozen: scenario === '新绑定冻结' }, { ...other, send_generation: 'next', frozen: true }]
      await act(async () => check.finish(page(411)))
      await act(async () => forced.finish(page(417)))
      await act(async () => refresh.finish(page(413)))
      const oldReply = () => older.finish(scenario === '拒绝' ? { ...unavailable, reason: 'REASON_FORBIDDEN', revision: 413 } :
        scenario === '失联' ? { ...unavailable, revision: 413 } : {
          ...result(oldList), revision: scenario === '响应早于请求' ? 401 : 413, session_generation: scenario === '旧会话' ? 41 : 42,
        })
      const newReply = () => newer.finish({ ...result(newList), revision: 417 })
      await act(async () => order === '旧绑定先回' ? oldReply() : newReply())
      expect(inviteToRoom).not.toHaveBeenCalled()
      await act(async () => order === '旧绑定先回' ? newReply() : oldReply())
      if (scenario === '同空间其他群换钥' || scenario === '仅目标名称变更') {
        expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
      } else {
        expect(inviteToRoom).not.toHaveBeenCalled()
      }
    })
})

it('等待旧成员扫描时目标绑定先冻结后恢复，原邀请仍不得提交', async () => {
  const fixture = await overlapInviteCheck(true)
  const { bridge, binding, result, host, refresh, page, inviteToRoom, poll } = fixture
  const older = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRoomMembers.mockImplementationOnce(() => older.promise)
  bridge.listSpaceRooms.mockImplementationOnce(async () => result([binding]))
    .mockImplementationOnce(async () => result([{ ...binding, frozen: true }]))
  const forced = await forceInviteRefresh(fixture, true)
  await act(async () => refresh.finish(page(413)))
  await act(async () => forced.finish(page(417)))
  expect(screen.getByText(/此群已冻结/)).toBeTruthy()
  await poll(2000)
  expect(screen.queryByText(/此群已冻结/)).toBeNull()
  await act(async () => older.finish(result({ items: host.members, next_cursor: null })))
  expect(inviteToRoom).not.toHaveBeenCalled()
})

describe.each(['轮询先回', '强刷先回', '强刷异常'])('邀请预检与发送成功强刷重叠，%s', (order) => {
  it.each(['拒绝', '失联', '旧会话', '旧修订', '撤权', '换 JOIN', '换发送代次',
    '换绑定', '冻结', '目标消失', '缺页'])('返回%s仍拒绝邀请', async (scenario) => {
    const fixture = await overlapInviteCheck(scenario === '换绑定')
    const { bridge, check, refresh, page, selected, inviteToRoom } = fixture
    const forced = await forceInviteRefresh(fixture, order === '强刷异常')
    const changed: S3Room = scenario === '撤权' ? { ...selected, permissions: { can_invite: false } } :
      scenario === '换 JOIN' ? { ...selected, join_event_id: '$next' } :
      scenario === '换发送代次' ? { ...selected, send: { state: 'ready', send_generation: 'next' } } :
      scenario === '换绑定' && selected.kind === 'space_room' ? { ...selected, binding_id: 'next' } :
      scenario === '冻结' ? { ...selected, send: { state: 'frozen', send_generation: 'next', departure_ids: ['exit'] } } : selected
    if (order !== '强刷异常') await act(async () => check.finish(page(411)))
    const revision = order === '强刷异常' ? 417 : 413
    const failed = scenario === '拒绝' ? { ...unavailable, reason: 'REASON_FORBIDDEN' as const, revision } :
      scenario === '失联' ? { ...unavailable, revision } : scenario === '旧会话' ? { ...page(revision), session_generation: 41 } :
      scenario === '旧修订' ? page(401) : page(revision, scenario === '目标消失' ? [] : [changed], scenario === '缺页' ? 'more' : null)
    const poll = () => refresh.finish(order === '强刷异常' ? page(413) : failed)
    const force = () => forced.finish(order === '强刷异常' ? failed : page(417))
    if (scenario === '缺页') bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 419 })
    await act(async () => order === '强刷先回' ? force() : poll())
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => order === '强刷先回' ? poll() : force())
    if (scenario === '缺页') expect(bridge.listRooms.mock.calls.some(([input]) => input.cursor === 'more')).toBe(true)
    expect(inviteToRoom).not.toHaveBeenCalled()
  })
})

const joinedPeer = { mxid: '@other:matrix.example', membership: 'joined', join_event_id: '$other', can_remove: true } as const

describe.each(['临时群', '关联群'])('%s邀请预检同代换钥', (group) => {
  it.each(['预检转就绪', '预检转换钥', '轮询先回', '点击前轮询迟回', '换代', '撤权', '同步成员', '待核验'])('%s', async (scenario) => {
    const rotating = { state: 'rotating_keys', send_generation: s3Group.send.send_generation } as const
    const { host, bridge, selected, page, poll, inviteToRoom, peer } = await openInviteForm(group === '关联群', undefined,
      scenario === '预检转就绪' ? rotating : s3Group.send, joinedPeer)
    const changed: S3Room = { ...selected,
      permissions: { can_invite: scenario !== '撤权' },
      send: scenario === '预检转就绪' ? s3Group.send : scenario === '换代' ? { ...rotating, send_generation: 'next' } :
        scenario === '同步成员' ? { ...rotating, state: 'syncing_members' } : scenario === '待核验' ?
          { ...rotating, state: 'pending_verification', pending_members: [{ mxid: joinedPeer.mxid, reason: 'unverified' }] } : rotating }
    const previous = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const check = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const receipt = pendingS3<Awaited<ReturnType<S3Bridge['inviteToRoom']>>>()
    inviteToRoom.mockImplementationOnce(() => receipt.promise)
    if (scenario === '点击前轮询迟回') {
      bridge.listRooms.mockImplementationOnce(() => previous.promise)
      await poll(2000)
    }
    bridge.listRooms.mockImplementationOnce(() => check.promise)
    await act(async () => click('邀请入群'))
    host.revision = 405
    if (scenario === '轮询先回') {
      host.room = changed
      await poll(2000)
    }
    if (scenario === '点击前轮询迟回') await act(async () => previous.finish(page(403, [changed])))
    expect(inviteToRoom).not.toHaveBeenCalled()
    const pollChanged = scenario === '轮询先回' || scenario === '点击前轮询迟回'
    await act(async () => check.finish(page(404, [pollChanged ? selected : changed])))
    if (pollChanged || scenario.startsWith('预检')) {
      expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
      expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
      expect(bridge.sendChatOperation).not.toHaveBeenCalled()
      await act(async () => receipt.finish({ ok: true, revision: 406, session_generation: 42, value: { room_id: selected.room_id,
        invite_event_id: '$invite', inviter_mxid: account.mxid, invitee_mxid: peer.mxid } }))
    } else {
      expect(inviteToRoom).not.toHaveBeenCalled()
    }
  })
})

it.each(['同代换钥', '换代', '同修订换钥后换代'])('邀请预检等待点击前的成员读取时旧房间轮询返回%s', async (scenario) => {
  const { bridge, selected, host, page, poll, result, peer, inviteToRoom } = await openInviteForm(true, undefined, undefined, joinedPeer)
  const previous = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const members = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRooms.mockImplementationOnce(() => previous.promise)
  bridge.listRoomMembers.mockImplementationOnce(() => members.promise)
  await poll(2000)
  const rotated = { ...selected, send: { ...s3Group.send, state: 'rotating_keys' } } as const
  const changed = { ...selected, send: { ...s3Group.send, send_generation: 'next' } }
  const conflict = scenario === '同修订换钥后换代'
  bridge.listRooms.mockResolvedValueOnce(page(405, [conflict ? rotated : selected]))
  await act(async () => click('邀请入群'))
  await act(async () => previous.finish(page(conflict ? 405 : 404, [scenario === '同代换钥' ? rotated : changed])))
  expect(inviteToRoom).not.toHaveBeenCalled()
  host.revision = 406
  await act(async () => members.finish(result({ items: host.members, next_cursor: null })))
  if (scenario === '同代换钥') {
    expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
  } else expect(inviteToRoom).not.toHaveBeenCalled()
})

it('同代换钥仍中止移出群聊的预检', async () => {
  const { bridge, selected, page } = await openInviteForm(false, undefined, undefined, joinedPeer)
  click('移出群聊')
  bridge.listRooms.mockResolvedValueOnce(page(403, [{ ...selected, send: { ...s3Group.send, state: 'rotating_keys' } }]))
  await act(async () => click('确认移出群聊'))
  expect(bridge.removeRoomMember).not.toHaveBeenCalled()
  expect(within(screen.getByRole('dialog')).getByRole('alert')).toBeTruthy()
})

it.each(['临时群', '关联群', '连续强刷', '目标待邀', '本人换代', '缺页', '旧会话',
  '强刷房间缺页', '强刷绑定冻结', '强刷新名单先回后撤权'])('邀请预检错峰等待成员时私密已读替代扫描，%s', async (scenario) => {
  vi.spyOn(document, 'hasFocus').mockReturnValue(true)
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  const { bridge, host, peer, binding, page, selected, result, inviteToRoom, beforeDrawer } =
    await openInviteForm(scenario !== '临时群', undefined, undefined, joinedPeer)
  const timers = vi.mocked(window.setInterval).mock.calls
  const poll = async (drawer: boolean) => act(async () => {
    for (const [callback, delay] of drawer ? timers.slice(beforeDrawer) : timers.slice(0, beforeDrawer)) {
      if (delay === 2000 && typeof callback === 'function') callback()
    }
  })
  const previous = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const check = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const refresh = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const read = pendingS3<Awaited<ReturnType<S3Bridge['markReadPrivately']>>>()
  const first = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const second = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRooms.mockClear().mockImplementationOnce(() => previous.promise)
    .mockImplementationOnce(() => check.promise).mockImplementationOnce(() => refresh.promise)
  bridge.listRoomMembers.mockClear().mockImplementationOnce(() => first.promise).mockImplementationOnce(() => second.promise)
  bridge.markReadPrivately.mockImplementationOnce(() => read.promise)
  host.timeline = [{ ...currentMessage, event_id: '$100', sender_mxid: joinedPeer.mxid }]
  await poll(false)
  await act(async () => click('邀请入群'))
  await act(async () => previous.finish(page(403)))
  host.revision = 403
  await poll(false)
  expect(bridge.listRooms).toHaveBeenCalledTimes(3)
  expect(bridge.listRoomMembers).not.toHaveBeenCalled()
  await act(async () => check.finish(page(404)))
  await poll(true)
  expect(bridge.listRoomMembers).toHaveBeenCalledTimes(1)
  await act(async () => refresh.finish(page(405, [{ ...selected, unread: { ...s3Unread, unread_count: 1 } }])))
  expect(bridge.markReadPrivately.mock.calls[0]?.[0].event_id).toBe('$100')
  const delayed = pendingS3<void>()
  if (scenario === '强刷绑定冻结') bridge.listSpaceRooms.mockImplementationOnce(async () => {
    await delayed.promise
    return result([{ ...binding, frozen: true }])
  })
  const newerFirst = scenario === '强刷新名单先回后撤权'
  if (newerFirst || scenario === '强刷房间缺页') bridge.listRooms.mockImplementationOnce(async () => {
    await delayed.promise
    return newerFirst ? page(410, [{ ...selected, permissions: { can_invite: false } }]) : page(410, [selected], 'more')
  })
  host.revision = 407
  await act(async () => read.finish({ ...result(s3Unread), revision: 406 }))
  expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
  if (newerFirst) await act(async () => second.finish({ ...result({ items: host.members, next_cursor: null }), revision: 409 }))
  await act(async () => first.finish({ ...result({ items: host.members, next_cursor: null }), revision: 408 }))
  expect(inviteToRoom).not.toHaveBeenCalled()
  expect(within(screen.getByRole('form', { name: '邀请群成员' })).queryByRole('alert')).toBeNull()
  if (scenario === '连续强刷') {
    bridge.sendChatOperation.mockImplementation(async (input) => result({ ...input, state: 'sent', event_id: `$ack${host.revision}` }))
    const roomReads = bridge.listRooms.mock.calls.length
    for (let round = 0; round < 8; round++) {
      host.revision++
      fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: `刷新 ${round}` } })
      await act(async () => click('发送消息'))
    }
    expect(bridge.listRooms).toHaveBeenCalledTimes(roomReads + 8)
    expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
    expect(inviteToRoom).not.toHaveBeenCalled()
  }
  const items: S3RoomMember[] = scenario === '本人换代' ?
    [{ mxid: account.mxid, membership: 'joined', join_event_id: '$new', can_remove: false }, joinedPeer] : host.members.slice()
  if (scenario === '目标待邀') items.push({ mxid: peer.mxid, membership: 'invited', invite_event_id: '$peer', can_revoke_invite: true })
  host.revision = Math.max(411, host.revision + 1)
  if (scenario === '缺页') bridge.listRoomMembers.mockResolvedValueOnce({ ...unavailable, revision: 410 })
  if (!newerFirst) await act(async () => second.finish({ ...result({ items, next_cursor: scenario === '缺页' ? 'tail' : null }),
    revision: 409, session_generation: scenario === '旧会话' ? 41 : 42 }))
  if (scenario.startsWith('强刷')) {
    expect(inviteToRoom).not.toHaveBeenCalled()
    if (scenario === '强刷房间缺页') bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 411 })
    await act(async () => delayed.finish())
    if (scenario === '强刷房间缺页') expect(bridge.listRooms.mock.calls.some(([input]) => input.cursor === 'more')).toBe(true)
  }
  if (scenario.endsWith('群') || scenario === '连续强刷') {
    expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
    expect(screen.queryByRole('alert')).toBeNull()
  } else {
    expect(inviteToRoom).not.toHaveBeenCalled()
    expect(within(screen.getByRole('form', { name: '邀请群成员' })).getByRole('alert')).toBeTruthy()
  }
})

it.each(['末页先回', '末页后回', '目标待邀', '本人换代', '缺页'])('关联群邀请等待房间轮询时，下一次成员扫描跨页且%s', async (scenario) => {
  const { startPoll, poll, bridge, host, result, check, refresh, selected, page, peer, inviteToRoom } =
    await overlapInviteCheck(true, undefined, undefined, joinedPeer)
  const tail = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  await startPoll()
  await act(async () => check.finish(page(411)))
  bridge.listRoomMembers.mockImplementationOnce(async () => result({ items: [joinedPeer], next_cursor: 'more' }))
    .mockImplementationOnce(() => tail.promise)
  await poll(2000)
  expect(bridge.listRoomMembers.mock.calls.at(-1)?.[0].cursor).toBe('more')
  const items: S3RoomMember[] = [scenario === '本人换代' ?
    { mxid: account.mxid, membership: 'joined', join_event_id: '$new', can_remove: false } : host.members[0]]
  if (scenario === '目标待邀') items.push({ mxid: peer.mxid, membership: 'invited', invite_event_id: '$peer', can_revoke_invite: true })
  host.revision = 417
  const finishPage = () => tail.finish(scenario === '缺页' ? { ...unavailable, revision: 416 } :
    { ...result({ items, next_cursor: null }), revision: 416 })
  const finishRoom = () => refresh.finish(page(413))
  await act(async () => scenario === '末页先回' ? finishPage() : finishRoom())
  expect(inviteToRoom).not.toHaveBeenCalled()
  expect(within(screen.getByRole('form', { name: '邀请群成员' })).queryByRole('alert')?.textContent).toBeUndefined()
  await act(async () => scenario === '末页先回' ? finishRoom() : finishPage())
  if (scenario.startsWith('末页')) {
    expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
    expect(screen.queryByRole('alert')).toBeNull()
  } else {
    expect(inviteToRoom).not.toHaveBeenCalled()
    expect(within(screen.getByRole('form', { name: '邀请群成员' })).getByRole('alert')).toBeTruthy()
  }
})

it.each(['先回', '后回', '目标已入群', '旧会话'])('关联群邀请等待成员复核时连续两次私密已读强刷，末次扫描%s', async (scenario) => {
  vi.spyOn(document, 'hasFocus').mockReturnValue(true)
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  const { bridge, host, result, startPoll, check, refresh, page, peer, selected, inviteToRoom } =
    await overlapInviteCheck(true, undefined, undefined, joinedPeer)
  host.timeline = [{ ...currentMessage, event_id: '$99' }]
  const read99 = pendingS3<Awaited<ReturnType<S3Bridge['markReadPrivately']>>>()
  const read100 = pendingS3<Awaited<ReturnType<S3Bridge['markReadPrivately']>>>()
  bridge.markReadPrivately.mockImplementationOnce(() => read99.promise).mockImplementationOnce(() => read100.promise)
  const first = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const second = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  const third = pendingS3<Awaited<ReturnType<S3Bridge['listRoomMembers']>>>()
  bridge.listRoomMembers.mockClear().mockImplementationOnce(() => first.promise)
    .mockImplementationOnce(() => second.promise).mockImplementationOnce(() => third.promise)
  await startPoll()
  await act(async () => check.finish(page(411)))
  await act(async () => refresh.finish(page(413, [{ ...selected, unread: { unread_count: 2, last_read_event_id: null } }])))
  expect(bridge.markReadPrivately.mock.calls[0]?.[0].event_id).toBe('$99')
  host.timeline = [{ ...currentMessage, event_id: '$100', sender_mxid: joinedPeer.mxid }, ...host.timeline]
  const unread = { unread_count: 1, last_read_event_id: '$99' } as const
  host.room = { ...selected, unread }
  host.revision = 417
  await act(async () => read99.finish({ ...result(unread), revision: 416 }))
  expect(bridge.markReadPrivately.mock.calls[1]?.[0].event_id).toBe('$100')
  expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
  const members = (revision: number) => ({ ...result({ items: host.members.slice(), next_cursor: null }), revision })
  await act(async () => first.finish(members(414)))
  expect(inviteToRoom).not.toHaveBeenCalled()
  host.room = selected
  host.revision = 420
  await act(async () => read100.finish({ ...result({ unread_count: 0, last_read_event_id: '$100' as const }), revision: 419 }))
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.listRoomMembers).toHaveBeenCalledTimes(3)
  const earlier = members(418)
  if (scenario === '目标已入群') host.members.push({ mxid: peer.mxid, membership: 'joined', join_event_id: '$peer', can_remove: true })
  host.revision = 422
  const finishSecond = () => second.finish(earlier)
  const finishThird = () => third.finish({ ...members(421), session_generation: scenario === '旧会话' ? 41 : 42 })
  await act(async () => scenario === '先回' ? finishThird() : finishSecond())
  expect(inviteToRoom).not.toHaveBeenCalled()
  expect(within(screen.getByRole('form', { name: '邀请群成员' })).queryByRole('alert')?.textContent).toBeUndefined()
  await act(async () => scenario === '先回' ? finishSecond() : finishThird())
  if (scenario.endsWith('回')) {
    expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
    expect(screen.queryByRole('alert')).toBeNull()
  } else {
    expect(inviteToRoom).not.toHaveBeenCalled()
    expect(within(screen.getByRole('form', { name: '邀请群成员' })).getByRole('alert')).toBeTruthy()
  }
})

describe.each(['群成员先回', '空间授权先回'])('关联群邀请再次替代空间授权，%s', (order) => {
  it.each([
    ['第二批', '绑定', '冻结'], ['第二批', '绑定', '通过'], ['第二批', '绑定', '换绑'], ['第二批', '绑定', '旧会话'],
    ['第二批', '绑定', '读取失败'], ['第二批', '空间成员', '本人降权'], ['第二批', '空间成员', '受邀人换代'],
    ['第二批', '空间成员', '通过'], ['第二批', '空间成员', '旧修订'], ['第二批', '待办', '待退出'], ['第二批', '待办', '通过'],
    ['错峰轮询', '绑定', '冻结'], ['错峰轮询', '空间成员', '本人降权'], ['错峰轮询', '绑定', '通过'],
    ['第二批', '绑定', '同批房间撤权'], ['错峰轮询', '空间成员', '同批房间撤权'],
    ['第二批', '绑定', '连续强刷'], ['错峰轮询', '空间成员', '连续强刷'],
    ['第二批', '房间', '撤权'], ['第二批', '房间', '通过'], ['第二批', '房间', '连续强刷'],
  ])('等待%s时%s被替代，末次%s', async (stage, source, scenario) => {
    const { bridge, host, own, peer, room, binding, result, startPoll, poll, check, refresh, page, inviteToRoom } =
      await overlapInviteCheck(true)
    await startPoll()
    await act(async () => check.finish(page(411)))
    const older = pendingS3<void>()
    const newer = pendingS3<void>()
    const last = pendingS3<void>()
    const rooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const access = async <Item,>(pending: typeof older, items: Item[], revision: number): Promise<S3Result<Item[]>> => {
      await pending.promise
      if (pending === older) return { ...result(items), revision }
      if (scenario === '读取失败') return { ...unavailable, revision }
      return { ...result(items), revision: scenario === '旧修订' ? 419 : revision,
        session_generation: scenario === '旧会话' ? 41 : 42 }
    }
    if (source === '绑定') {
      bridge.listSpaceRooms.mockClear().mockImplementationOnce(() => access(older, [binding], 420))
        .mockImplementationOnce(() => access(newer, [{ ...binding, frozen: scenario === '冻结',
          binding_id: scenario === '换绑' ? 'next' : binding.binding_id }], 424))
    } else if (source === '空间成员') {
      const members: S3SpaceMember[] = [scenario === '本人降权' ? { ...own, role: 'member' } : own,
        scenario === '受邀人换代' ? { ...peer, membership_id: 'next' } : peer]
      bridge.listSpaceMembers.mockClear().mockImplementationOnce(() => access(older, [own, peer], 420))
        .mockImplementationOnce(() => access(newer, members, 423))
    } else if (source === '房间') {
      bridge.listRooms.mockClear().mockImplementationOnce(async () => {
        await older.promise
        return page(420)
      }).mockImplementationOnce(async () => {
        await newer.promise
        return page(422, [{ ...room, permissions: { can_invite: scenario !== '撤权' } }])
      })
    } else {
      const departures: S3SpaceDeparture[] = scenario === '待退出' ?
        [{ ...peer, departure_id: 'exit', space_id: room.space_id, rooms: [] }] : []
      bridge.listSpaceDepartures.mockClear().mockImplementationOnce(() => access(older, [], 420))
        .mockImplementationOnce(() => access(newer, departures, 424))
    }
    const reads = source === '房间' ? bridge.listRooms : source === '绑定' ? bridge.listSpaceRooms :
      source === '空间成员' ? bridge.listSpaceMembers : bridge.listSpaceDepartures
    bridge.listRoomMembers.mockClear().mockImplementationOnce(async () =>
      ({ ...result({ items: host.members, next_cursor: null }), revision: 417 })).mockImplementationOnce(async () => {
      await last.promise
      return { ...result({ items: host.members, next_cursor: null }), revision: 425 }
    })
    bridge.sendChatOperation.mockImplementation(async (input) => result({ ...input, state: 'sent', event_id: `$ack${host.revision}` }))
    async function force(revision: number) {
      host.revision = revision
      fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: `刷新 ${revision}` } })
      await act(async () => click('发送消息'))
    }
    if (stage === '错峰轮询') await poll(2000)
    else await force(416)
    expect(bridge.listRoomMembers).toHaveBeenCalledTimes(1)
    await act(async () => refresh.finish(page(413)))
    expect(inviteToRoom).not.toHaveBeenCalled()
    if (scenario === '同批房间撤权') bridge.listRooms.mockImplementationOnce(() => rooms.promise)
    if (source === '绑定') bridge.listSpaceMembers.mockResolvedValueOnce({ ...result([own, peer]), revision: 423 })
    await force(422)
    expect(reads).toHaveBeenCalledTimes(2)
    expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
    const roomReads = bridge.listRooms.mock.calls.length
    host.revision = 426
    await act(async () => older.finish())
    expect(inviteToRoom).not.toHaveBeenCalled()
    if (scenario === '连续强刷') {
      const other = source === '房间' ? bridge.listSpaceRooms : bridge.listRooms
      const initial = other.mock.calls.length
      for (let round = 0; round < 8; round++) await force(427 + round)
      expect(other).toHaveBeenCalledTimes(initial + 8)
      expect(reads).toHaveBeenCalledTimes(2)
      expect(bridge.listRoomMembers).toHaveBeenCalledTimes(2)
    }
    await act(async () => order === '群成员先回' ? last.finish() : newer.finish())
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => order === '群成员先回' ? newer.finish() : last.finish())
    if (scenario === '同批房间撤权') {
      expect(inviteToRoom).not.toHaveBeenCalled()
      await act(async () => rooms.finish(page(422, [{ ...room, permissions: { can_invite: false } }])))
    }
    if (scenario === '通过' || scenario === '连续强刷') {
      expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: room.room_id, mxid: peer.mxid })
    } else {
      expect(inviteToRoom).not.toHaveBeenCalled()
      expect(bridge.listRooms).toHaveBeenCalledTimes(roomReads + 1)
    }
  })
})

describe.each(['轮询', '第三次强刷'])('关联群邀请预检追赶两次强刷，%s重新读取授权', (trigger) => {
  it.each([
    ['群成员', '末页先回'], ['群成员', '末页后回'], ['群成员', '末页前连续刷新'],
    ['群成员', '缺页'], ['群成员', '本人换代'], ['群成员', '目标待邀'],
    ['房间', '末页后回'], ['房间', '缺页'], ['房间', '撤权'], ['空间成员', '受邀人换代'], ['绑定', '冻结'],
    ['待办', '待退出'], ['待办', '旧会话'],
  ])('%s%s', async (source, scenario) => {
    const { host, bridge, startPoll, poll, result, check, refresh, page, inviteToRoom, selected, own, peer, binding, room } =
      await overlapInviteCheck(true)
    const self = host.members[0]
    const others = Array.from({ length: 12 }, (_, index) => ({
      ...joinedPeer, mxid: `@other${index}:matrix.example`, join_event_id: `$other${index}` as const,
    }))
    host.members = [...others, self]
    const secondTail = pendingS3<void>()
    const late = pendingS3<void>()
    const older = pendingS3<void>()
    const newer = pendingS3<void>()
    bridge.listRoomMembers.mockImplementation(async ({ cursor }) => {
      if (!cursor) return result({ items: others, next_cursor: 'self' })
      if (host.revision === 422) await secondTail.promise
      if (source === '群成员' && host.revision === 428) {
        await late.promise
        if (scenario === '缺页') return { ...unavailable, revision: 430 }
        const items: S3RoomMember[] = scenario === '本人换代' ? [{ ...joinedPeer, mxid: own.mxid, join_event_id: '$next' }] : [self]
        if (scenario === '目标待邀') items.push({ mxid: peer.mxid, membership: 'invited', invite_event_id: '$peer', can_revoke_invite: true })
        return { ...result({ items, next_cursor: null }), revision: 430 }
      }
      return result({ items: [self], next_cursor: null })
    })
    await startPoll()
    await act(async () => check.finish(page(411)))
    async function held<Item>(pending: typeof older, items: Item[]) {
      await pending.promise
      return { ...result(items), revision: pending === older ? 420 : 429 }
    }
    if (source === '待办') {
      bridge.listSpaceRooms.mockImplementationOnce(() => held(older, [binding])).mockImplementationOnce(() => held(newer, [binding]))
    } else {
      bridge.listSpaceDepartures.mockImplementationOnce(() => held(older, [])).mockImplementationOnce(() => held(newer, []))
    }
    bridge.sendChatOperation.mockImplementation(async (input) => result({ ...input, state: 'sent', event_id: `$ack${host.revision}` }))
    async function force(revision: number) {
      host.revision = revision
      fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: `刷新 ${revision}` } })
      await act(async () => click('发送消息'))
    }
    await force(416)
    await act(async () => refresh.finish(page(413)))
    await force(422)
    await act(async () => older.finish())
    host.revision = 427
    await act(async () => secondTail.finish())
    expect(bridge.listRoomMembers.mock.calls.at(-1)?.[0].cursor).toBe('self')
    expect(inviteToRoom).not.toHaveBeenCalled()
    if (source === '房间') {
      bridge.listRooms.mockResolvedValueOnce(page(428, [], 'selected')).mockImplementationOnce(async () => {
        await late.promise
        return scenario === '缺页' ? { ...unavailable, revision: 430 } :
          page(430, [{ ...selected, permissions: { can_invite: scenario !== '撤权' } }])
      })
    } else if (source === '绑定') {
      bridge.listSpaceRooms.mockImplementationOnce(async () => {
        await late.promise
        return result([{ ...binding, frozen: true }])
      })
    } else if (source === '空间成员') {
      bridge.listSpaceMembers.mockImplementationOnce(async () => {
        await late.promise
        return result([own, { ...peer, membership_id: 'next' }])
      })
    } else if (source === '待办') {
      bridge.listSpaceDepartures.mockImplementationOnce(async () => {
        await late.promise
        return { ...result([{ ...peer, space_id: room.space_id, departure_id: 'exit', rooms: [] }]),
          session_generation: scenario === '旧会话' ? 41 : 42 }
      })
    }
    const reads = source === '房间' ? bridge.listRooms : source === '群成员' ? bridge.listRoomMembers :
      source === '绑定' ? bridge.listSpaceRooms : source === '空间成员' ? bridge.listSpaceMembers : bridge.listSpaceDepartures
    const count = reads.mock.calls.length
    host.revision = 428
    if (trigger === '轮询') await poll(2000)
    else await force(428)
    expect(reads).toHaveBeenCalledTimes(count + (source === '房间' || source === '群成员' ? 2 : 1))
    const roomReads = bridge.listRooms.mock.calls.length
    const form = within(screen.getByRole('form', { name: '邀请群成员' }))
    host.revision = 430
    await act(async () => scenario === '末页先回' ? late.finish() : newer.finish())
    expect(inviteToRoom).not.toHaveBeenCalled()
    expect(form.queryByRole('alert')?.textContent).toBeUndefined()
    const receipt = pendingS3<Awaited<ReturnType<S3Bridge['inviteToRoom']>>>()
    if (scenario === '末页前连续刷新') {
      inviteToRoom.mockImplementationOnce(() => receipt.promise)
      const calls = () => [bridge.listRooms, bridge.listRoomMembers, bridge.listSpaceMembers, bridge.listSpaceRooms,
        bridge.listSpaceDepartures].map((read) => read.mock.calls.length)
      const before = calls()
      const sent = bridge.sendChatOperation.mock.calls.length
      for (let round = 0; round < 8; round++) {
        await force(431 + round)
        await poll(2000)
      }
      expect(bridge.sendChatOperation).toHaveBeenCalledTimes(sent + 8)
      expect(calls()).toEqual(before)
      expect(inviteToRoom).not.toHaveBeenCalled()
    }
    await act(async () => scenario === '末页先回' ? newer.finish() : late.finish())
    if (scenario.startsWith('末页')) {
      expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
      expect(form.queryByRole('alert')).toBeNull()
      if (scenario === '末页前连续刷新') {
        expect(bridge.listRooms).toHaveBeenCalledTimes(roomReads + 1)
        await poll(2000)
        expect(bridge.listRooms).toHaveBeenCalledTimes(roomReads + 2)
        await act(async () => receipt.finish({ ...unavailable, revision: host.revision }))
        expect(inviteToRoom).toHaveBeenCalledTimes(1)
      }
    } else {
      expect(inviteToRoom).not.toHaveBeenCalled()
      expect(bridge.listRooms).toHaveBeenCalledTimes(roomReads + 1)
    }
  })
})

it('邀请预检有界等待，后续八轮仍在刷新时只提交一次', async () => {
  const { host, bridge, inviteToRoom, check, refresh, page, startPoll, poll, result } = await overlapInviteCheck()
  const receipt = pendingS3<Awaited<ReturnType<S3Bridge['inviteToRoom']>>>()
  inviteToRoom.mockImplementationOnce(() => receipt.promise)
  const heldMembers = pendingS3<void>()
  bridge.listRoomMembers.mockImplementationOnce(async () => {
    await heldMembers.promise
    return result({ items: host.members, next_cursor: null })
  })
  await startPoll()
  await act(async () => check.finish(page(411)))
  await act(async () => refresh.finish(page(413)))
  expect(inviteToRoom).not.toHaveBeenCalled()

  let members = heldMembers
  for (let round = 0; round < 8; round++) {
    const laterRooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const laterMembers = pendingS3<void>()
    bridge.listRooms.mockImplementationOnce(() => laterRooms.promise)
    await poll(2000)
    expect(bridge.listRooms).toHaveBeenCalledTimes(3 + round)
    await act(async () => members.finish())
    if (round === 7) {
      expect(inviteToRoom).toHaveBeenCalledTimes(1)
    }
    bridge.listRoomMembers.mockImplementationOnce(async () => {
      await laterMembers.promise
      return result({ items: host.members, next_cursor: null })
    })
    host.revision++
    await poll(2000)
    await act(async () => laterRooms.finish(page(host.revision)))
    members = laterMembers
  }
  await act(async () => members.finish())
  expect(inviteToRoom).toHaveBeenCalledTimes(1)
  await act(async () => receipt.finish({ ...unavailable, revision: host.revision }))
})

it.each(['明确拒绝', '旧会话'])('邀请预检等待成员时，后续轮询已经返回%s就禁止写入', async (failure) => {
  const { host, bridge, inviteToRoom, check, refresh, page, startPoll, poll, result } = await overlapInviteCheck()
  const members = pendingS3<void>()
  bridge.listRoomMembers.mockImplementationOnce(async () => {
    await members.promise
    return result({ items: host.members, next_cursor: null })
  })
  await startPoll()
  await act(async () => check.finish(page(411)))
  await act(async () => refresh.finish(page(413)))
  expect(inviteToRoom).not.toHaveBeenCalled()
  bridge.listRooms.mockResolvedValueOnce(failure === '明确拒绝' ?
    { ...unavailable, reason: 'REASON_FORBIDDEN', revision: 415 } : { ...page(415), session_generation: 41 })
  await poll(2000)
  expect(bridge.listRooms).toHaveBeenCalledTimes(3)
  await act(async () => members.finish())
  expect(inviteToRoom).not.toHaveBeenCalled()
})

it.each(['授权一致', '轮询拒绝', '换 JOIN', '换绑定', '换发送代次', '冻结', '旧会话'])(
  '邀请预检两页先完成，轮询随后返回较低修订的首页，%s', async (scenario) => {
    const { startPoll, host, bridge, inviteToRoom, check, refresh, selected, page, peer } =
      await overlapInviteCheck(scenario === '换绑定')
    const checkLast = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const refreshLast = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    await startPoll()
    bridge.listRooms.mockImplementationOnce(() => checkLast.promise)
    await act(async () => check.finish(page(411, [selected], 'check-more')))
    expect(bridge.listRooms.mock.calls.at(-1)?.[0].cursor).toBe('check-more')
    await act(async () => checkLast.finish(page(415, [])))
    expect(inviteToRoom).not.toHaveBeenCalled()
    if (scenario === '轮询拒绝') {
      await act(async () => refresh.finish({ ...unavailable, reason: 'REASON_FORBIDDEN', revision: 413 }))
    } else {
      const changed: S3Room = scenario === '换 JOIN' ? { ...selected, join_event_id: '$next' } :
        scenario === '换绑定' && selected.kind === 'space_room' ? { ...selected, binding_id: 'next' } :
        scenario === '换发送代次' ? { ...selected, send: { state: 'ready', send_generation: 'next' } } :
        scenario === '冻结' ? { ...selected, send: { state: 'frozen', send_generation: 'next', departure_ids: ['exit'] } } : selected
      const head = page(413, [changed], 'refresh-more')
      bridge.listRooms.mockImplementationOnce((input) => input.cursor === 'refresh-more' ? refreshLast.promise : Promise.resolve(page(415)))
      await act(async () => refresh.finish(scenario === '旧会话' ? { ...head, session_generation: 41 } : head))
      expect(inviteToRoom).not.toHaveBeenCalled()
      if (scenario !== '旧会话') {
        expect(bridge.listRooms.mock.calls.at(-1)?.[0].cursor).toBe('refresh-more')
        host.revision = 416
        await act(async () => refreshLast.finish(page(416, [])))
      }
    }
    if (scenario === '授权一致') {
      expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: selected.room_id, mxid: peer.mxid })
    } else {
      expect(inviteToRoom).not.toHaveBeenCalled()
    }
  })

it('邀请预检末页修订更新，保留轮询发现的游标前新房间', async () => {
  const { startPoll, bridge, inviteToRoom, check, refresh, selected, page } = await overlapInviteCheck()
  const checkLast = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const postSubmit = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const newRoom = { ...s3Group, room_id: '!ahead', name: '游标前新增群' }
  await startPoll()
  bridge.listRooms.mockImplementationOnce(() => checkLast.promise).mockImplementationOnce(() => postSubmit.promise)
  await act(async () => check.finish(page(411, [selected], 'check-more')))
  expect(bridge.listRooms.mock.calls.at(-1)?.[0].cursor).toBe('check-more')
  await act(async () => refresh.finish(page(413, [newRoom, selected])))
  expect(screen.queryByRole('button', { name: newRoom.name })).toBeTruthy()
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => checkLast.finish(page(415, [])))
  expect(inviteToRoom).toHaveBeenCalledTimes(1)
  expect(screen.queryByRole('button', { name: newRoom.name })).toBeTruthy()
})

it('邀请预检已通过，写入结果不明时刷新也不重复提交', async () => {
  const { startPoll, poll, check, refresh, page, inviteToRoom } = await overlapInviteCheck()
  inviteToRoom.mockResolvedValueOnce({ ...unavailable, revision: 415 })
  await startPoll()
  await act(async () => check.finish(page(411)))
  await act(async () => refresh.finish(page(413)))
  await poll(2000)
  expect(inviteToRoom).toHaveBeenCalledTimes(1)
})

it.each(['丢失邀请权', '本人重入', '已退群', '群已冻结', '目标已入群', '成员换代', '绑定更换', '房间缺失',
  '轮询拒绝', '轮询缺页', '预检缺页', '旧会话', '更高修订的预检撤权', '早于预检的旧修订', '本人空间换代',
  '断网重连', '本人群成员换代'])('邀请预检与普通轮询重叠，%s时禁止写入', async (scenario) => {
  const attached = scenario === '成员换代' || scenario === '绑定更换' || scenario === '本人空间换代'
  const { startPoll, poll, host, bridge, result, inviteToRoom, check, refresh, selected, page, peer, own, binding } =
    await overlapInviteCheck(attached)
  if (scenario === '目标已入群') host.members.push({ mxid: peer.mxid, membership: 'joined', join_event_id: '$new', can_remove: false })
  if (scenario === '本人群成员换代') host.members = [{ mxid: own.mxid, membership: 'joined', join_event_id: '$next', can_remove: false }]
  if (scenario === '本人空间换代') bridge.listSpaceMembers.mockImplementation(async () => result([{ ...own, membership_id: 'next' }, peer]))
  if (scenario === '成员换代') bridge.listSpaceMembers.mockImplementation(async () => result([own, { ...peer, membership_id: 'next' }]))
  if (scenario === '绑定更换') bridge.listSpaceRooms.mockImplementation(async () => result([{ ...binding, binding_id: 'next' }]))
  await startPoll()
  const denied = { ...selected, permissions: { can_invite: false } }
  const updated: S3Room = scenario === '丢失邀请权' ? denied : scenario === '本人重入' ? { ...selected, join_event_id: '$new' } :
    scenario === '已退群' ? { ...selected, membership: 'left' } : scenario === '群已冻结' ?
      { ...selected, send: { state: 'frozen', send_generation: 'next', departure_ids: ['exit'] } } : selected
  if (scenario === '断网重连') {
    bridge.getSnapshot.mockResolvedValueOnce(offlineSnapshot)
    await poll(1000)
    await poll(1000)
  }
  if (scenario === '更高修订的预检撤权' || scenario === '早于预检的旧修订') {
    await act(async () => refresh.finish(page(413)))
    await act(async () => check.finish(scenario === '早于预检的旧修订' ? page(401) : page(415, [denied])))
  } else {
    if (scenario.endsWith('缺页')) bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 415 })
    await act(async () => check.finish(scenario === '旧会话' ? { ...page(411), session_generation: 41 } :
      page(411, [selected], scenario === '预检缺页' ? 'more' : null)))
    expect(inviteToRoom).not.toHaveBeenCalled()
    await act(async () => refresh.finish(scenario === '轮询拒绝' ?
      { ...unavailable, reason: 'REASON_FORBIDDEN', revision: 413 } :
      page(413, scenario === '房间缺失' ? [] : [updated], scenario === '轮询缺页' ? 'more' : null)))
  }
  if (scenario.endsWith('缺页')) expect(bridge.listRooms.mock.calls.some(([input]) => input.cursor === 'more')).toBe(true)
  expect(inviteToRoom).not.toHaveBeenCalled()
})

it.each(['不变', '已入群', '被撤权', '绑定冻结'])('邀请预检在房间轮询后等待较慢的授权读取，%s', async (scenario) => {
  const { bridge, result, startPoll, check, refresh, inviteToRoom, page, host, peer, own, binding } =
    await overlapInviteCheck(scenario === '被撤权' || scenario === '绑定冻结')
  const slow = pendingS3<void>()
  if (scenario === '绑定冻结') bridge.listSpaceRooms.mockImplementationOnce(async () => {
    await slow.promise
    return result([{ ...binding, frozen: true }])
  })
  else if (scenario === '被撤权') bridge.listSpaceMembers.mockImplementationOnce(async () => {
    await slow.promise
    return result([{ ...own, role: 'member' }, peer])
  })
  else bridge.listRoomMembers.mockImplementationOnce(async () => {
    await slow.promise
    if (scenario === '已入群') host.members.push({ mxid: peer.mxid, membership: 'joined', join_event_id: '$new', can_remove: false })
    return result({ items: host.members, next_cursor: null })
  })
  await startPoll()
  await act(async () => check.finish(page(411)))
  await act(async () => refresh.finish(page(413)))
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => slow.finish())
  expect(inviteToRoom).toHaveBeenCalledTimes(scenario === '不变' ? 1 : 0)
})

it.each(['不变', '先撤权后恢复'])('邀请预检跨两轮普通刷新，%s', async (scenario) => {
  const { startPoll, poll, check, refresh, selected, page, inviteToRoom } = await overlapInviteCheck()
  await startPoll()
  await act(async () => refresh.finish(page(413, [{ ...selected, permissions: { can_invite: scenario === '不变' } }])))
  await poll(2000)
  expect(inviteToRoom).not.toHaveBeenCalled()
  await act(async () => check.finish(page(411)))
  expect(inviteToRoom).toHaveBeenCalledTimes(scenario === '不变' ? 1 : 0)
})

it.each(['已入群', '待接受邀请', '成员缺页'])('邀请预检时成员刷新发现%s，不能重复邀请', async (scenario) => {
  const { host, bridge, result, inviteToRoom, check, page, peer, startPoll, refresh } = await overlapInviteCheck()
  if (scenario === '成员缺页') {
    bridge.listRoomMembers.mockImplementationOnce(async () => result({ items: host.members, next_cursor: 'members' }))
      .mockImplementationOnce(async () => ({ ...unavailable, revision: host.revision }))
  } else {
    host.members.push(scenario === '已入群' ? { mxid: peer.mxid, membership: 'joined', join_event_id: '$new', can_remove: false } :
      { mxid: peer.mxid, membership: 'invited', invite_event_id: '$old', can_revoke_invite: true })
  }
  await startPoll()
  await act(async () => refresh.finish(page(413)))
  await act(async () => check.finish(page(411)))
  if (scenario === '成员缺页') expect(bridge.listRoomMembers.mock.calls.some(([input]) => input.cursor === 'members')).toBe(true)
  expect(inviteToRoom).not.toHaveBeenCalled()
})

it.each(['原成员', '已退出', '同账号重新加入'])('等待邀请入群时复核已选择的空间成员，%s', async (scenario) => {
  const { host, bridge, result, own, peer, room } = s3SpaceFixture()
  const poll = observeS3Polling()
  const check = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const inviteToRoom = vi.fn<S3Bridge['inviteToRoom']>(async () => result({ room_id: room.room_id,
    invite_event_id: '$invite' as const, inviter_mxid: own.mxid, invitee_mxid: peer.mxid }))
  host.members = [{ mxid: own.mxid, membership: 'joined', join_event_id: room.join_event_id, can_remove: false }]
  render(<App bridge={{ ...bridge, inviteToRoom }} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  await screen.findByText(`${own.mxid} · 已入群`)
  const picker = screen.getByRole('combobox', { name: '邀请账号' })
  const option = within(picker).getByRole<HTMLOptionElement>('option', { name: peer.mxid })
  fireEvent.change(picker, { target: { value: option.value } })
  const access = pendingS3<void>()
  bridge.listSpaceMembers.mockImplementation(async () => {
    await access.promise
    return result(scenario === '已退出' ? [own] : [own, scenario === '原成员' ? peer : { ...peer, membership_id: 'next' }])
  })
  await poll(2000)
  bridge.listRooms.mockClear().mockImplementationOnce(() => check.promise)
  await act(async () => click('邀请入群'))
  expect(bridge.listRooms).toHaveBeenCalledTimes(1)
  host.revision++
  await act(async () => access.finish())
  host.revision++
  await act(async () => check.finish(result({ items: [room], next_cursor: null })))
  if (scenario === '原成员') {
    expect(inviteToRoom).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: room.room_id, mxid: peer.mxid })
  } else {
    expect(inviteToRoom).not.toHaveBeenCalled()
    expect(picker).toHaveProperty('value', '')
  }
})
