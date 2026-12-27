// @vitest-environment jsdom
import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S3Bridge, S3SpaceDeparture } from '@evernet/shared-ts'
import { App } from './app'
import { offlineSnapshot, queuedMessage, click, observeS3Polling, ok, openS3Space, pendingS3, s3SpaceFixture } from './desktop-chat-shell.test-helpers'

function rejoinFixture(self: boolean) {
  const fixture = s3SpaceFixture()
  const { host, bridge, result, own, peer, binding, room } = fixture
  const member = self ? { ...own, role: 'member' as const } : peer
  const pendingRoom = { matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' } as const
  const old = { space_id: room.space_id, departure_id: 'old-exit', mxid: member.mxid,
    membership_id: member.membership_id, rooms: [pendingRoom] }
  const latest = { ...old, membership_id: 'rejoined', departure_id: 'new-exit' }
  const list = (membership_id: string) => self ? [{ ...member, membership_id }] : [own, { ...peer, membership_id }]
  bridge.listSpaceMembers.mockImplementation(async () => result(list(member.membership_id)))
  host.operations = [queuedMessage]
  const poll = observeS3Polling()
  async function rejoin() {
    host.revision = 19
    bridge.listSpaceMembers.mockImplementation(async () => result(list(latest.membership_id)))
    bridge.listSpaceRooms.mockImplementation(async () => result([{ ...binding, send_generation: 'after' }]))
    host.room = { ...room, send: { ...room.send, send_generation: 'after' } }
    await poll(2000)
  }
  return { ...fixture, old, latest, poll, rejoin }
}

it.each(['先断网', '后断网', '已确认', '无关联房间', '同代'])('本人跨代撤权只返回另一房间，%s也不能沿用旧授权', async (scenario) => {
  const { host, bridge, result, old, latest, poll } = rejoinFixture(true)
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceDepartures']>>>()
  host.revision = 10
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  expect(field.matches(':enabled') && retry.matches(':enabled')).toBe(true)
  fireEvent.change(field, { target: { value: '离线前的草稿' } })
  bridge.listSpaceDepartures.mockImplementationOnce(() => delayed.promise)
  await poll(2000)
  const departure: S3SpaceDeparture = { ...(scenario === '同代' ? old : latest), rooms: scenario === '无关联房间' ? [] :
    [{ matrix_room_id: '!other', binding_id: 'binding-b', status: scenario === '已确认' ? 'confirmed' : 'pending' }] }
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  if (scenario === '先断网') await poll(1000)
  host.revision = 19
  await act(async () => delayed.finish(result([departure])))
  if (scenario !== '先断网') await poll(1000)
  await act(async () => fireEvent.click(retry))
  await act(async () => fireEvent.submit(field.closest('form')!))
  expect([bridge.retryChatOperation.mock.calls.length, bridge.sendChatOperation.mock.calls.length]).toEqual([0, 0])
  expect(field.matches(':disabled') && retry.matches(':disabled')).toBe(true)
})

it('本人跨代撤权晚于旧资格的重复快照到达，只有全新成员代次才能恢复', async () => {
  const { host, bridge, result, latest, own, poll } = rejoinFixture(true)
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceDepartures']>>>()
  host.revision = 10
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  bridge.listSpaceDepartures.mockImplementationOnce(() => delayed.promise)
  await poll(2000)
  host.revision = 21
  await poll(2000)
  await act(async () => delayed.finish({ ...result([{ ...latest, rooms: [] }]), revision: 19 }))
  expect(field.matches(':disabled')).toBe(true)
  host.revision++
  await poll(2000)
  expect(field.matches(':disabled')).toBe(true)
  host.revision++
  bridge.listSpaceMembers.mockImplementation(async () => result([{ ...own, role: 'member', membership_id: 'third' }]))
  await poll(2000)
  expect(field.matches(':enabled')).toBe(true)
})

it.each(['先核实成员', '先核实绑定'])('本人跨代撤权后%s，旧成员、空页与未完成的复核均不能放行', async (order) => {
  const { host, bridge, result, old, latest, poll, own, binding } = rejoinFixture(true)
  const member = { ...own, role: 'member', membership_id: 'third' } as const
  const delayed = pendingS3<void>()
  host.revision = 10
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const blocked = () => expect(field.matches(':disabled') && retry.matches(':disabled')).toBe(true)
  host.departures = [{ ...latest, rooms: [{ ...latest.rooms[0], status: 'confirmed' }] }]
  bridge.listSpaceDepartures.mockResolvedValueOnce({ ...result(host.departures), revision: 19 })
  await poll(2000)
  blocked()
  host.revision = 20
  host.departures = []
  bridge.listSpaceRooms.mockImplementationOnce(() => delayed.promise.then(() => result([binding])))
  bridge.listSpaceMembers.mockResolvedValueOnce(result([{ ...member, membership_id: old.membership_id }]))
  await poll(2000)
  blocked()
  host.revision++
  bridge.listSpaceMembers.mockResolvedValueOnce(result([{ ...member, membership_id: latest.membership_id }]))
  await poll(2000)
  blocked()
  host.revision++
  if (order === '先核实成员') {
    bridge.listSpaceMembers.mockImplementation(async () => result([member]))
    await poll(2000)
    blocked()
    await act(async () => delayed.finish())
  } else {
    await act(async () => delayed.finish())
    blocked()
    bridge.listSpaceMembers.mockImplementation(async () => result([member]))
    await poll(2000)
  }
  expect(field.matches(':enabled') && retry.matches(':enabled')).toBe(true)
  host.revision++
  host.departures = [old, latest]
  await poll(2000)
  expect(screen.queryByText('空间授权已撤，退群待处理')).toBeNull()
  expect(field.matches(':enabled') && retry.matches(':enabled')).toBe(true)
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...queuedMessage, state: 'sent', event_id: '$ok' }))
  await act(async () => fireEvent.click(retry))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: queuedMessage.operation_id })
})

it('本人跨代撤权跨房间和空间切换仍生效，其他空间的本人及其他成员互不影响', async () => {
  const { host, bridge, result, room, binding, latest, poll, own, peer } = rejoinFixture(true)
  const sibling = { ...room, room_id: '!sibling', name: '同空间另一群', binding_id: 'sibling' }
  const other = { ...room, space_id: 'space-b', room_id: '!other', name: '其他空间的群', binding_id: 'other' }
  bridge.listSpaces.mockResolvedValue(ok([{ spaceId: room.space_id, name: '山脊空间' }, { spaceId: other.space_id, name: '山谷空间' }]))
  bridge.listRooms.mockImplementation(async () => result({ items: [room, sibling, other], next_cursor: null }))
  bridge.listSpaceRooms.mockImplementation(async ({ space_id }) =>
    result([room, sibling, other].filter((entry) => entry.space_id === space_id).map((entry) =>
      ({ ...binding, binding_id: entry.binding_id, matrix_room_id: entry.room_id }))))
  bridge.listSpaceMembers.mockImplementation(async () => result([own, peer]))
  render(<App bridge={bridge} />)
  await openS3Space()
  const enabled = () => screen.getByRole('textbox', { name: '消息' }).matches(':enabled')
  host.revision++
  host.departures = [{ ...latest, mxid: peer.mxid, rooms: [{ matrix_room_id: sibling.room_id,
    binding_id: sibling.binding_id, status: 'pending' }] }]
  await poll(2000)
  expect(enabled()).toBe(true)
  host.revision++
  host.departures = [{ ...latest, rooms: [] }]
  await poll(2000)
  expect(enabled()).toBe(false)
  host.revision++
  host.departures = []
  await act(async () => click(sibling.name))
  expect(enabled()).toBe(false)
  await act(async () => click('山谷空间'))
  expect(enabled()).toBe(true)
  expect(screen.getByRole('button', { name: '创建关联群' })).toBeTruthy()
  await act(async () => click('山脊空间'))
  expect(enabled()).toBe(false)
  expect(screen.queryByRole('button', { name: '创建关联群' })).toBeNull()
})

it.each(['本人', '其他成员'])('同绑定重入后不再接受%s旧代的迟到待办，断网仍能排队', async (who) => {
  const { host, bridge, result, old, poll, rejoin } = rejoinFixture(who === '本人')
  render(<App bridge={bridge} />)
  await openS3Space()
  const late = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceDepartures']>>>()
  host.revision = 10
  bridge.listSpaceDepartures.mockImplementationOnce(() => late.promise)
  await poll(2000)
  await rejoin()
  const field = screen.getByRole('textbox', { name: '消息' })
  expect(field.matches(':enabled')).toBe(true)
  await act(async () => late.finish({ ...result([old]), revision: 10 }))
  const frozen = field.matches(':disabled')
  const summary = screen.queryByText('空间授权已撤，退群待处理')
  if (summary) {
    summary.closest('details')!.open = true
    await act(async () => click('重试退群'))
  }
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  expect([bridge.confirmSpaceDeparture.mock.calls.length, Boolean(summary), frozen, field.matches(':disabled'),
    screen.getByRole('button', { name: '重试发送' }).matches(':disabled')]).toEqual([0, false, false, false, false])
})

it('首次成员快照已是新代时按修订区分迟到的旧代和当前代待办', async () => {
  const { host, bridge, result, old, latest, own, peer, poll } = rejoinFixture(false)
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceDepartures']>>>()
  bridge.listSpaceDepartures.mockImplementationOnce(() => delayed.promise)
  bridge.listSpaceMembers.mockImplementation(async () => result([own, { ...peer, membership_id: latest.membership_id }]))
  host.revision = 19
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  await act(async () => delayed.finish({ ...result([old]), revision: 10 }))
  await poll(2000)
  expect(field.matches(':enabled')).toBe(true)
  expect(screen.queryByRole('region', { name: '空间退群待办' })).toBeNull()
  host.revision++
  host.departures = [latest]
  await poll(2000)
  expect(field.matches(':disabled')).toBe(true)
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  expect(screen.getAllByRole('button', { name: '重试退群' })).toHaveLength(1)
  bridge.confirmSpaceDeparture.mockResolvedValueOnce(result({ ...latest, rooms: [{ ...latest.rooms[0], status: 'confirmed' }] }))
  await act(async () => click('重试退群'))
  expect(bridge.confirmSpaceDeparture.mock.calls[0][0].membership_id).toBe(latest.membership_id)
  expect(field.matches(':enabled')).toBe(true)
})

it('轮换窗口只见到新代退出时，迟到的上代确认不能重新挂起旧代的其他房间', async () => {
  const { host, bridge, result, old, latest, own, poll } = rejoinFixture(false)
  const receipt = pendingS3<Awaited<ReturnType<S3Bridge['confirmSpaceDeparture']>>>()
  bridge.listSpaceMembers.mockImplementation(async () => result([own]))
  bridge.confirmSpaceDeparture.mockImplementationOnce(() => receipt.promise)
  host.departures = [old]
  render(<App bridge={bridge} />)
  await openS3Space()
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  await act(async () => click('重试退群'))
  host.revision = 20
  host.departures = [latest]
  await poll(2000)
  host.departures = []
  await act(async () => receipt.finish({ ...result({ ...old, rooms: [{ ...old.rooms[0], status: 'confirmed' as const },
    { matrix_room_id: '!expired', binding_id: 'expired', status: 'pending' as const }] }), revision: 10 }))
  expect(screen.queryByText('!expired · 退群待处理')).toBeNull()
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  expect(screen.getAllByRole('button', { name: '重试退群' })).toHaveLength(1)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
})

it.each(['本人待确认', '移人已撤权'])('同绑定重入前发起的%s回执不能冻结新代', async (action) => {
  const self = action === '本人待确认'
  const { bridge, result, old, rejoin, poll } = rejoinFixture(self)
  const late = pendingS3<Awaited<ReturnType<S3Bridge['leaveSpace']>>>()
  const submit = self ? bridge.leaveSpace : bridge.removeSpaceMember
  submit.mockImplementationOnce(() => late.promise)
  render(<App bridge={bridge} />)
  await openS3Space()
  click('空间信息')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
  fireEvent.click(await screen.findByRole('button', { name: self ? '退出空间' : '移出空间' }))
  await act(async () => click(self ? '确认退出空间' : '确认移出空间'))
  expect(submit).toHaveBeenCalledTimes(1)
  await rejoin()
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await act(async () => late.finish({ ...result(self ?
    { state: 'pending_commit' as const, space_id: old.space_id, membership_id: old.membership_id } :
    { state: 'revoked' as const, departure: old }), revision: 10 }))
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':enabled')).toBe(true)
  expect(screen.queryByRole('region', { name: '空间退群待办' })).toBeNull()
})

it('同绑定重入后旧待办和在途确认不覆盖轮换窗口内的新待办，成员缺席也不复活旧代', async () => {
  const { host, bridge, result, old, latest, own, rejoin, poll } = rejoinFixture(false)
  const receipt = pendingS3<Awaited<ReturnType<S3Bridge['confirmSpaceDeparture']>>>()
  host.departures = [old]
  bridge.confirmSpaceDeparture.mockImplementationOnce(() => receipt.promise)
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  await act(async () => click('重试退群'))
  host.departures = []
  await rejoin()
  expect(field.matches(':enabled')).toBe(true)
  host.revision++
  host.departures = [latest]
  bridge.listSpaceMembers.mockImplementation(async () => result([own]))
  await poll(2000)
  host.revision++
  host.departures = [old]
  await act(async () => receipt.finish({ ...result({ ...old, rooms: [{ ...old.rooms[0], status: 'confirmed' as const },
    { matrix_room_id: '!old', binding_id: 'old-binding', status: 'pending' as const }] }), revision: 10 }))
  expect(field.matches(':disabled')).toBe(true)
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  expect(screen.getAllByRole('button', { name: '重试退群' })).toHaveLength(1)
  bridge.confirmSpaceDeparture.mockResolvedValueOnce(result({ ...latest, rooms: [{ ...latest.rooms[0], status: 'confirmed' }] }))
  await act(async () => click('重试退群'))
  expect(bridge.confirmSpaceDeparture.mock.calls.map(([input]) => input.departure_id)).toEqual([old.departure_id, latest.departure_id])
  expect(field.matches(':enabled')).toBe(true)
  expect(screen.queryByRole('region', { name: '空间退群待办' })).toBeNull()
})

it('绑定更替时不呈现旧绑定的退群操作，同一退出在另一绑定的待办仍可确认', async () => {
  const { host, bridge, result, old, room, binding, poll } = rejoinFixture(false)
  const other = { matrix_room_id: '!other', binding_id: 'other', status: 'pending' } as const
  host.departures = [{ ...old, rooms: [...old.rooms, other] }]
  render(<App bridge={bridge} />)
  await openS3Space()
  host.revision++
  host.room = { ...room, binding_id: 'new-binding' }
  bridge.listSpaceRooms.mockImplementation(async () => result([{ ...binding, binding_id: 'new-binding' }]))
  await poll(2000)
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':enabled')).toBe(true)
  screen.getByText('空间授权已撤，退群待处理').closest('details')!.open = true
  expect(screen.getAllByRole('button', { name: '重试退群' })).toHaveLength(1)
  bridge.confirmSpaceDeparture.mockResolvedValueOnce(result({ ...old, rooms: [{ ...other, status: 'confirmed' }] }))
  await act(async () => click('重试退群'))
  expect(bridge.confirmSpaceDeparture.mock.calls[0][0].binding_id).toBe(other.binding_id)
})
