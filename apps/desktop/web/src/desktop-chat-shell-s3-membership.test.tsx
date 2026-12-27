// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S3Room, S3TimelineItem } from '@evernet/shared-ts'
import { App } from './app'
import { account, click, ok, openS3Room, openS3Space, s3Fixture, s3Group, s3SpaceFixture } from './desktop-chat-shell.test-helpers'

it('邀请事件缺失时不允许接受或拒绝，补齐后须重新选择', async () => {
  const { host, bridge } = s3Fixture()
  host.room = { ...s3Group, membership: 'invited', invite_event_id: '$incomplete' }
  Reflect.deleteProperty(host.room, 'invite_event_id')
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: /临时山友/ }))
  expect(screen.queryByRole('button', { name: '接受邀请' })).toBeNull()
  expect(screen.queryByRole('button', { name: '拒绝邀请' })).toBeNull()
  host.room = { ...s3Group, membership: 'invited', invite_event_id: '$confirmed' }
  host.revision++
  const select = await screen.findByRole('button', { name: '选择当前邀请' }, { timeout: 3000 })
  expect(bridge.acceptRoomInvite).not.toHaveBeenCalled()
  expect(bridge.declineRoomInvite).not.toHaveBeenCalled()
  fireEvent.click(select)
  expect(screen.getByRole('button', { name: '接受邀请' }).matches(':disabled')).toBe(false)
})

it('缺少本人 JOIN 事件时不允许退群或发送', async () => {
  const { host, bridge } = s3Fixture()
  host.room = { ...s3Group }
  Reflect.deleteProperty(host.room, 'join_event_id')
  render(<App bridge={bridge} />)
  await openS3Room()
  expect(screen.queryByRole('button', { name: '退出群聊' })).toBeNull()
  expect(screen.queryByRole('button', { name: '发送消息' })).toBeNull()
  expect(bridge.listTimeline).not.toHaveBeenCalled()
})

it('成员抽屉只允许操作具备原 JOIN 或邀请事件的成员', async () => {
  const { host, bridge } = s3Fixture()
  host.members = [
    { mxid: '@joined:matrix.example', membership: 'joined', join_event_id: '$joined', can_remove: true },
    { mxid: '@invited:matrix.example', membership: 'invited', invite_event_id: '$invited', can_revoke_invite: true },
    { mxid: '@other:matrix.example', membership: 'joined', join_event_id: '$other', can_remove: true },
  ]
  Reflect.deleteProperty(host.members[0], 'join_event_id')
  Reflect.deleteProperty(host.members[1], 'invite_event_id')
  render(<App bridge={bridge} />)
  await openS3Room()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  const valid = (await screen.findByText('@other:matrix.example · 已入群')).closest('li')!
  expect(within(valid).getByRole('button', { name: '移出群聊' })).toBeTruthy()
  expect(screen.getAllByRole('button', { name: '移出群聊' })).toHaveLength(1)
  expect(screen.queryByRole('button', { name: '撤销群邀请' })).toBeNull()
})

it.each(['退群', '移人'])('迟到的%s始终携带原 JOIN ID，重入后须重新选择', async (action) => {
  const { host, bridge } = s3Fixture()
  const otherMxid = '@companion:matrix.example'
  host.members = [{ mxid: otherMxid, membership: 'joined', join_event_id: '$oldMember', can_remove: true }]
  const leaving = action === '退群'
  const target = leaving ? bridge.leaveRoom : bridge.removeRoomMember
  let release!: () => void
  target.mockImplementationOnce(() => new Promise((resolve) => {
    release = () => resolve({ ok: false, reason: 'REASON_NOT_FOUND', session_generation: 42, revision: host.revision })
  }))
  render(<App bridge={bridge} />)
  await openS3Room()
  if (!leaving) {
    click('空间信息')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  }
  const opener = leaving ? '退出群聊' : '移出群聊'
  const confirm = leaving ? '确认退群' : '确认移出群聊'
  fireEvent.click(await screen.findByRole('button', { name: opener }))
  const dialog = await screen.findByRole('dialog', { name: opener })
  expect(within(dialog).getByRole('button', { name: '取消' })).toBe(document.activeElement)
  fireEvent.click(within(dialog).getByRole('button', { name: confirm }))
  const originalId = leaving ? '$firstJoin' : '$oldMember'
  await waitFor(() => expect(target).toHaveBeenCalledWith(expect.objectContaining({ join_event_id: originalId })))

  host.revision++
  if (leaving) host.room = { ...s3Group, join_event_id: '$newJoin' }
  else host.members = [{ ...host.members[0], membership: 'joined', join_event_id: '$newMember', can_remove: true }]
  await act(async () => release())
  expect(await within(dialog).findByRole('alert')).toBeTruthy()
  fireEvent.click(within(dialog).getByRole('button', { name: confirm }))
  expect(await within(dialog).findByText(/所选入群记录已变更/)).toBeTruthy()
  expect(target).toHaveBeenCalledTimes(1)
  fireEvent.click(within(dialog).getByRole('button', { name: '取消' }))
  fireEvent.click(await screen.findByRole('button', { name: opener }))
  fireEvent.click(within(await screen.findByRole('dialog', { name: opener })).getByRole('button', { name: confirm }))
  await waitFor(() => expect(target).toHaveBeenLastCalledWith(expect.objectContaining({
    session_generation: 42, room_id: s3Group.room_id, join_event_id: leaving ? '$newJoin' : '$newMember',
  })))
  expect(target).toHaveBeenCalledTimes(2)
})

it.each(['接受', '拒绝', '撤销'])('重邀后旧邀请的%s不会改用新 ID', async (action) => {
  const { host, bridge, result } = s3Fixture()
  const otherMxid = '@companion:matrix.example'
  const incoming = action !== '撤销'
  const inviteRoom = (id: '$oldInvite' | '$newInvite'): S3Room => ({
    ...s3Group, membership: 'invited', invite_event_id: id,
  })
  if (incoming) host.room = inviteRoom('$oldInvite')
  else host.members = [{ mxid: otherMxid, membership: 'invited', invite_event_id: '$oldInvite', can_revoke_invite: true }]
  bridge.acceptRoomInvite.mockImplementation(async () => result(s3Group))
  bridge.declineRoomInvite.mockImplementation(async () => result(null))
  bridge.revokeRoomInvite.mockImplementation(async () => result(null))
  const invocation = action === '接受' ? bridge.acceptRoomInvite : action === '拒绝' ? bridge.declineRoomInvite : bridge.revokeRoomInvite
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: /临时山友/ }))
  if (!incoming) {
    click('空间信息')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
    fireEvent.click(await screen.findByRole('button', { name: '撤销群邀请' }))
  }
  host.revision++
  if (incoming) host.room = inviteRoom('$newInvite')
  else host.members = [{ mxid: otherMxid, membership: 'invited', invite_event_id: '$newInvite', can_revoke_invite: true }]
  const submitLabel = incoming ? `${action}邀请` : '确认撤销群邀请'
  click(submitLabel)
  await screen.findByText(/所选邀请.*已变更/)
  expect(invocation).not.toHaveBeenCalled()
  if (incoming) fireEvent.click(await screen.findByRole('button', { name: '选择当前邀请' }))
  else {
    click('取消')
    fireEvent.click(await screen.findByRole('button', { name: '撤销群邀请' }))
  }
  click(submitLabel)
  await waitFor(() => expect(invocation).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
    session_generation: 42, room_id: s3Group.room_id, invite_event_id: '$newInvite',
  })))
})

it.each(['temporary_group', 'space_room'] as const)('只显示实际入群区间内的消息：%s', async (kind) => {
  const { host, bridge, result } = s3Fixture()
  const associated = kind === 'space_room'
  const named = { ...s3Group, name: '在群区间' }
  const firstRoom: S3Room = associated ? { ...named, kind, space_id: 'space-a', binding_id: 'binding-a' } : named
  const message = (event_id: '$141' | '$142' | '$143', text: string): S3TimelineItem =>
    ({ event_id, kind: 'message', timestamp_ms: Number(event_id.slice(1)), text, edited: false, sender_mxid: account.mxid })
  const before = message('$141', '第一次在群')
  const absent = message('$142', '缺席期间')
  const after = message('$143', '第二次在群')
  host.room = { ...firstRoom, membership: 'invited', invite_event_id: '$initialInvite' }
  if (associated) {
    bridge.listSpaces.mockResolvedValue(ok([{ spaceId: 'space-a', name: '区间空间' }]))
    bridge.listSpaceMembers.mockImplementation(async () => result([{ mxid: account.mxid, membership_id: 'space-member', role: 'member' }]))
    bridge.listSpaceRooms.mockImplementation(async () => result([{ matrix_room_id: firstRoom.room_id, name: firstRoom.name,
      creator_mxid: '@owner:matrix.example', binding_id: 'binding-a', send_generation: 'first', frozen: false }]))
  }
  const servicesTimeline = [before, absent, after]
  let joinedTwice = false
  bridge.acceptRoomInvite.mockImplementation(async () => {
    const joined = { ...firstRoom, membership: 'joined', join_event_id: joinedTwice ? '$secondJoin' : '$firstJoin' } as const
    host.room = joined
    host.timeline = (joinedTwice ? [servicesTimeline[2], servicesTimeline[0]] : [servicesTimeline[0]])
    host.revision++
    return result(joined)
  })
  bridge.leaveRoom.mockImplementation(async () => {
    joinedTwice = true
    host.timeline = []
    host.room = { ...firstRoom, membership: 'invited', invite_event_id: '$returnInvite' }
    host.operations = [
      { room_id: firstRoom.room_id, operation_id: 'stale-reply', state: 'failed', reason: 'REASON_FORBIDDEN',
        action: { kind: 'reply', target_event_id: absent.event_id, text: '引用缺席时的消息' } },
    ]
    host.revision++
    return result(null)
  })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: associated ? '区间空间' : '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: /在群区间/ }))
  expect(bridge.listTimeline).not.toHaveBeenCalled()
  expect(screen.queryByRole('button', { name: '发送消息' })).toBeNull()
  click('接受邀请')
  expect(await screen.findByText('第一次在群')).toBeTruthy()
  expect(screen.queryByText('缺席期间')).toBeNull()
  fireEvent.click(await screen.findByRole('button', { name: '退出群聊' }))
  fireEvent.click(within(await screen.findByRole('dialog', { name: '退出群聊' })).getByRole('button', { name: '确认退群' }))
  fireEvent.click(await screen.findByRole('button', { name: '选择当前邀请' }))
  expect(screen.queryByText('第一次在群')).toBeNull()
  click('接受邀请')
  expect(await screen.findByText('第二次在群')).toBeTruthy()
  expect(screen.getByText('第一次在群')).toBeTruthy()
  expect(screen.queryByText('缺席期间')).toBeNull()
  expect(screen.queryByText('引用缺席时的消息')).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.queryByText(/分享群历史|入群背景/)).toBeNull()
})

it.each(['member', 'owner'] as const)('空间操作按所有者权限显示：%s', async (role) => {
  const { host, bridge, result } = s3Fixture()
  const peer = { mxid: '@peer:matrix.example', role: 'member', membership_id: 'peer-space' } as const
  host.room = { ...s3Group, kind: 'space_room', space_id: 'space-a', binding_id: 'binding-a' }
  host.members = [{ mxid: account.mxid, membership: 'joined', join_event_id: '$firstJoin', can_remove: false }]
  bridge.listSpaces.mockResolvedValue(ok([{ spaceId: 'space-a', name: '山脊空间' }]))
  bridge.listSpaceMembers.mockImplementation(async () => result([{ mxid: account.mxid, membership_id: 'own-space', role }, peer]))
  bridge.listSpaceRooms.mockImplementation(async () => result([{ matrix_room_id: s3Group.room_id, name: s3Group.name,
    creator_mxid: account.mxid, binding_id: 'binding-a', send_generation: 'first', frozen: false }]))
  bridge.removeSpaceMember.mockImplementation(async () =>
    result({ state: 'pending_commit', space_id: 'space-a', membership_id: peer.membership_id }))
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '山脊空间' }))
  fireEvent.click(await screen.findByRole('button', { name: s3Group.name }))
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  await screen.findByText(`${account.mxid} · ${role === 'owner' ? '所有者' : '成员'}`)
  if (role === 'owner') {
    expect(screen.getByRole('button', { name: '创建关联群' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '空间邀请' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '移出空间' })).toBeTruthy()
    expect(await screen.findByRole('button', { name: '解绑关联群' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '退出群聊' })).toBeNull()
    click('移出空间')
    const dialog = within(await screen.findByRole('dialog', { name: '移出空间' }))
    expect(dialog.getByRole('button', { name: '取消' })).toBe(document.activeElement)
    fireEvent.click(dialog.getByRole('button', { name: '确认移出空间' }))
    expect(await screen.findByText('退出待确认')).toBeTruthy()
    expect(screen.queryByText('空间授权已撤，退群待处理')).toBeNull()
    expect(bridge.removeSpaceMember).toHaveBeenCalledExactlyOnceWith({
      session_generation: 42, space_id: 'space-a', membership_id: 'peer-space', mxid: peer.mxid,
    })
  } else {
    for (const label of ['创建关联群', '空间邀请', '移出空间', '解绑关联群', '邀请入群']) {
      expect(screen.queryByRole('button', { name: label })).toBeNull()
    }
    expect(screen.getByRole('button', { name: '退出群聊' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '退出空间' })).toBeTruthy()
  }
})

it.each(['member', 'owner'] as const)('关联群绑定冻结时仍可按空间身份确认退出或移人 %s', async (role) => {
  const { host, bridge, result, room, own, peer, binding } = s3SpaceFixture()
  const owner = role === 'owner'
  host.members = [{ mxid: own.mxid, membership: 'joined', join_event_id: '$firstJoin', can_remove: false }]
  host.operations = [{ room_id: room.room_id, operation_id: 'frozen', action: { kind: 'text', text: '禁发' },
    state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  bridge.listSpaceRooms.mockResolvedValue(result([{ ...binding, frozen: true }]))
  bridge.listSpaceMembers.mockResolvedValue(result([{ ...own, role }, peer]))
  const space_id = room.space_id
  const membership_id = owner ? peer.membership_id : own.membership_id
  const receipt = result({ state: 'pending_commit', space_id, membership_id } as const)
  bridge.leaveSpace.mockResolvedValue(receipt)
  bridge.removeSpaceMember.mockResolvedValue(receipt)
  render(<App bridge={bridge} />)
  await openS3Space()
  await screen.findByText('此群已冻结，等待退群处理完成。')
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  await screen.findByText(`${peer.mxid} · 成员`)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':disabled')).toBe(true)
  for (const label of ['解绑关联群', '邀请入群', owner ? '退出空间' : '移出空间']) {
    expect(screen.queryByRole('button', { name: label })).toBeNull()
  }
  const label = owner ? '移出空间' : '退出空间'
  click(label)
  expect(bridge.leaveSpace).not.toHaveBeenCalled()
  expect(bridge.removeSpaceMember).not.toHaveBeenCalled()
  click(`确认${label}`)
  await screen.findByText('退出待确认')
  const input = { session_generation: 42, space_id, membership_id }
  if (owner) {
    expect(bridge.removeSpaceMember).toHaveBeenCalledExactlyOnceWith({ ...input, mxid: peer.mxid })
    expect(bridge.leaveSpace).not.toHaveBeenCalled()
  } else {
    expect(bridge.leaveSpace).toHaveBeenCalledExactlyOnceWith(input)
    expect(bridge.removeSpaceMember).not.toHaveBeenCalled()
  }
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it.each(['pending_commit', 'revoked'] as const)('空间移人返回 %s 后逐房确认，待办清空和重入不会恢复旧冻结', async (state) => {
  const { host, bridge, result, room, peer, own } = s3SpaceFixture()
  const departure = { space_id: room.space_id, departure_id: 'exit-a', mxid: peer.mxid, membership_id: peer.membership_id,
    rooms: [{ matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' }] } as const
  bridge.removeSpaceMember.mockImplementation(async () => state === 'revoked' ? result({ state, departure }) :
    result({ state, space_id: room.space_id, membership_id: peer.membership_id }))
  bridge.confirmSpaceDeparture.mockImplementation(async () => {
    host.departures = []
    host.revision++
    bridge.listSpaceMembers.mockImplementation(async () => result([own]))
    return result({ ...departure, rooms: [{ ...departure.rooms[0], status: 'confirmed' }] })
  })
  render(<App bridge={bridge} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: '移出空间' }))
  click('确认移出空间')
  if (state === 'pending_commit') {
    await screen.findByText('退出待确认')
    host.departures = [departure]
    host.revision++
  }
  const summary = await screen.findByText('空间授权已撤，退群待处理', {}, { timeout: 3500 })
  expect(screen.queryByText('退出待确认')).toBeNull()
  const field = screen.getByRole('textbox', { name: '消息' })
  expect(field.matches(':disabled')).toBe(true)
  summary.closest('details')!.open = true
  click('重试退群')
  await waitFor(() => expect(screen.queryByRole('region', { name: '空间退群待办' })).toBeNull())
  expect(bridge.confirmSpaceDeparture).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, space_id: room.space_id,
    departure_id: departure.departure_id, membership_id: peer.membership_id, matrix_room_id: room.room_id, binding_id: room.binding_id })
  expect(field.matches(':disabled')).toBe(false)
  bridge.listSpaceMembers.mockImplementation(async () => result([own, { ...peer, membership_id: 'rejoined' }]))
  host.revision++
  await screen.findByRole('button', { name: '移出空间' }, { timeout: 3500 })
  expect(screen.queryByRole('region', { name: '空间退群待办' })).toBeNull()
  expect(field.matches(':disabled')).toBe(false)
  expect(bridge.removeSpaceMember).toHaveBeenCalledTimes(1)
}, 8000)

it('退出待确认的重试复查所有者，不能将旧操作转移到重新入空间的成员', async () => {
  const { host, bridge, result, room, peer, own } = s3SpaceFixture()
  bridge.removeSpaceMember.mockImplementation(async () =>
    result({ state: 'pending_commit', space_id: room.space_id, membership_id: peer.membership_id }))
  render(<App bridge={bridge} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: '移出空间' }))
  click('确认移出空间')
  await screen.findByText('退出待确认')
  host.revision++
  bridge.listSpaceMembers.mockImplementation(async () => result([{ ...own, role: 'member' }, peer]))
  await act(async () => click('重新确认退出'))
  expect(bridge.removeSpaceMember).toHaveBeenCalledTimes(1)
  expect(screen.getByText('退出待确认')).toBeTruthy()
  host.revision++
  bridge.listSpaceMembers.mockImplementation(async () => result([own, { ...peer, membership_id: 'new-membership' }]))
  await act(async () => click('重新确认退出'))
  expect(bridge.removeSpaceMember).toHaveBeenCalledTimes(1)
  expect(screen.queryByText('退出待确认')).toBeNull()
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(false)
})

it('本人退出后不能使用仍缓存的原空间成员资格，重新加入须有新代次', async () => {
  const { host, bridge, result, room, own } = s3SpaceFixture()
  const member = { ...own, role: 'member' } as const
  bridge.listSpaceMembers.mockImplementation(async () => result([member]))
  bridge.leaveSpace.mockImplementation(async () => result({ state: 'revoked', departure: { space_id: room.space_id,
    departure_id: 'mine', mxid: member.mxid, membership_id: member.membership_id, rooms: [] } }))
  render(<App bridge={bridge} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: '退出空间' }))
  await act(async () => click('确认退出空间'))
  expect(bridge.leaveSpace).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, space_id: room.space_id, membership_id: member.membership_id })
  const field = screen.getByRole('textbox', { name: '消息' })
  expect(field.matches(':disabled')).toBe(true)
  host.revision++
  bridge.listSpaceMembers.mockImplementation(async () => result([{ ...member, membership_id: 'rejoined' }]))
  host.room = { ...room, join_event_id: '$rejoined' }
  await act(async () => click('重新核实授权'))
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(false)
  expect(bridge.leaveSpace).toHaveBeenCalledTimes(1)
})

it('待办列表清空后按原绑定核实，拒绝错误成员代次、退出和绑定的回执', async () => {
  const { host, bridge, result, room, peer } = s3SpaceFixture()
  const departure = { space_id: room.space_id, departure_id: 'exit-a', mxid: peer.mxid, membership_id: peer.membership_id,
    rooms: [{ matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' }] } as const
  const confirmed = { ...departure, rooms: [{ ...departure.rooms[0], status: 'confirmed' }] } as const
  host.departures = [departure]
  const wrong = [{ ...confirmed, membership_id: 'new-member' }, { ...confirmed, departure_id: 'exit-b' },
    { ...confirmed, rooms: [{ ...confirmed.rooms[0], binding_id: 'binding-b' }] }, { ...confirmed, rooms: [] }]
  for (const receipt of wrong) bridge.confirmSpaceDeparture.mockResolvedValueOnce(result(receipt))
  bridge.confirmSpaceDeparture.mockResolvedValue(result(confirmed))
  render(<App bridge={bridge} />)
  await openS3Space()
  const status = await screen.findByText('空间授权已撤，退群待处理')
  status.closest('details')!.open = true
  const field = screen.getByRole('textbox', { name: '消息' })
  host.departures = []
  for (const receipt of wrong) {
    await act(async () => click('重试退群'))
    expect(field.matches(':disabled'), JSON.stringify(receipt)).toBe(true)
    expect(screen.getByRole('region', { name: '空间退群待办' }).contains(status)).toBe(true)
    expect(screen.getByText('请检查输入后重试。')).toBeTruthy()
  }
  await act(async () => click('重试退群'))
  expect(field.matches(':disabled')).toBe(false)
  expect(screen.queryByRole('region', { name: '空间退群待办' })).toBeNull()
  expect(bridge.confirmSpaceDeparture.mock.calls.every(([input]) => input.binding_id === room.binding_id &&
    input.membership_id === peer.membership_id && input.departure_id === departure.departure_id)).toBe(true)
})

it('空间授权已撤时只恢复已确认的房间，并禁止冻结房间发信和重试', async () => {
  const { host, bridge, result } = s3Fixture()
  const first = { ...s3Group, kind: 'space_room', space_id: 'space-a', binding_id: 'binding-a' } as const
  const second = { ...first, room_id: '!second', binding_id: 'binding-b', name: '仍冻结的群' }
  const departure = { space_id: 'space-a', departure_id: 'departure-a', mxid: '@peer:matrix.example', membership_id: 'peer-space',
    rooms: [{ matrix_room_id: first.room_id, binding_id: first.binding_id, status: 'pending' },
      { matrix_room_id: second.room_id, binding_id: second.binding_id, status: 'pending' }] } as const
  host.departures = [departure]
  host.operations = [first, second].map((room) => ({
    action: { kind: 'text', text: '队列正文' }, room_id: room.room_id, operation_id: `failed-${room.room_id}`,
    state: 'failed', reason: 'REASON_FORBIDDEN',
  }))
  bridge.listSpaces.mockResolvedValue(ok([{ spaceId: 'space-a', name: '山脊空间' }]))
  bridge.listRooms.mockImplementation(async () => result({ items: [first, second], next_cursor: null }))
  bridge.listSpaceMembers.mockImplementation(async () => result([{ mxid: account.mxid, role: 'owner', membership_id: 'own-space' }]))
  bridge.listSpaceRooms.mockImplementation(async () => result([first, second].map((entry) => ({
    matrix_room_id: entry.room_id, name: entry.name, creator_mxid: account.mxid,
    binding_id: entry.binding_id, send_generation: entry.send.send_generation, frozen: false,
  }))))
  bridge.listChatOperations.mockImplementation(async ({ room_id }) =>
    result({ items: host.operations.filter((entry) => entry.room_id === room_id), next_cursor: null }))
  bridge.confirmSpaceDeparture.mockImplementation(async () => {
    const updated = { ...departure, rooms: [{ ...departure.rooms[0], status: 'confirmed' }, departure.rooms[1]] } as const
    host.departures = [updated]
    host.revision++
    return result(updated)
  })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '山脊空间' }))
  fireEvent.click(await screen.findByRole('button', { name: first.name }))
  expect(await screen.findByText('此群已冻结，等待退群处理完成。')).toBeTruthy()
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  expect((await screen.findByRole('button', { name: '重试发送' })).matches(':disabled')).toBe(true)
  const summary = screen.getByText('空间授权已撤，退群待处理')
  summary.closest('details')!.open = true
  const firstDeparture = (await screen.findByText(`${first.name} · 退群待处理`)).closest('li')!
  fireEvent.click(within(firstDeparture).getByRole('button', { name: '重试退群' }))
  expect(await screen.findByText(`${first.name} · 退群已确认`)).toBeTruthy()
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(false)
  click(second.name)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  expect((await screen.findByRole('button', { name: '重试发送' })).matches(':disabled')).toBe(true)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(bridge.confirmSpaceDeparture).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, space_id: 'space-a',
    departure_id: 'departure-a', membership_id: 'peer-space', matrix_room_id: first.room_id, binding_id: first.binding_id })
})
