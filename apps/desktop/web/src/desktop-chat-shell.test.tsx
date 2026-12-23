// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Account, BootstrapBridge, DeviceInfo, S2Bridge, S2Grant, S2NetworkStatus, S2Registration, S2Result, S2Service, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import type { S3Bridge, S3ChatAction, S3Operation, S3Result, S3Room, S3RoomMember, S3RoomSendState, S3SpaceDeparture, S3SpaceMember, S3TimelineItem } from '@evernet/shared-ts'
import type { S4Bridge, S4AttachmentCard, S4TransferSnapshot } from '@evernet/shared-ts'
import { App } from './app'
import { AuthScreen } from './auth'
import { readTheme } from './theme'

const recommended = 'https://matrix.example'
const account: Account = {
  mxid: '@xiaoming:matrix.example', deviceId: 'DEVICE', displayName: '小明', verificationState: 'verified',
  isFirstDevice: false, crossSigningReady: true, recoveryState: 'disabled', backupState: 'disabled', needsRecoveryPrompt: false,
}
const ready: Snapshot = {
  checking: false, localCore: 'healthy', service: 'healthy', configuration: 'valid',
  account: null, sessionState: 'ready', activeVerification: null, homeserver: {
    defaultUrl: recommended, effectiveUrl: recommended, customUrl: '',
    displayName: '', accountRecoveryGuidance: '', registrationMode: 'open',
  },
}
const sample: WorkspaceData = {
  spaces: [{ id: 'space', name: '山友', channels: [{ id: 'lobby', name: '大厅',
    messages: [{ id: 'm', author: '阿川', text: '今晚走山路', time: '20:20' }],
    files: [{ id: 'f', name: '路线.gpx', size: '4 KB' }] }, { id: 'files', name: '分享' }],
    members: [{ id: 'a', name: '阿川', online: true }, { id: 'b', name: '阿青', online: false }] }],
  directMessages: [{ id: 'c', name: '好友', unread: true }],
}

const s3Unread = { unread_count: 0, last_read_event_id: null }
const s3Group = { room_id: '!temporary', name: '临时山友', kind: 'temporary_group',
  membership: 'joined', join_event_id: '$firstJoin', unread: s3Unread,
  permissions: { can_invite: true }, send: { state: 'ready', send_generation: 'first' } } as const satisfies S3Room

function s3Fixture() {
  const host = {
    room: s3Group as S3Room,
    timeline: [] as S3TimelineItem[],
    operations: [] as S3Operation[],
    members: [] as S3RoomMember[],
    departures: [] as S3SpaceDeparture[],
    revision: 1,
  }
  const result = <Value,>(value: Value): S3Result<Value> => ({ ok: true, value, revision: host.revision, session_generation: 42 })
  const page = <Item,>(items: Item[]) => result({ items: items.slice(), next_cursor: null })
  const bridge = {
    ...mockS2Bridge(),
    getSnapshot: vi.fn(async () => ({ ...ready, account, sessionGeneration: 42 })),
    listRooms: vi.fn<S3Bridge['listRooms']>(async () => page([host.room])),
    listRoomMembers: vi.fn<S3Bridge['listRoomMembers']>(async () => page(host.members)),
    listTimeline: vi.fn<S3Bridge['listTimeline']>(async () => page(host.timeline)),
    listChatOperations: vi.fn<S3Bridge['listChatOperations']>(async () => page(host.operations)),
    listSpaceDepartures: vi.fn<S3Bridge['listSpaceDepartures']>(async () => result(host.departures.slice())),
    listSpaceMembers: vi.fn<S3Bridge['listSpaceMembers']>(async () => result([])),
    listSpaceRooms: vi.fn<S3Bridge['listSpaceRooms']>(async () => result([])),
    listSpaceInvites: vi.fn<S3Bridge['listSpaceInvites']>(async () => result([])),
    createS3SpaceInvite: vi.fn<S3Bridge['createS3SpaceInvite']>(),
    getContactCard: vi.fn<S3Bridge['getContactCard']>(),
    inspectContactCard: vi.fn<S3Bridge['inspectContactCard']>(),
    verifyContact: vi.fn<S3Bridge['verifyContact']>(),
    startDirectChat: vi.fn<S3Bridge['startDirectChat']>(),
    leaveSpace: vi.fn<S3Bridge['leaveSpace']>(),
    removeSpaceMember: vi.fn<S3Bridge['removeSpaceMember']>(),
    confirmSpaceDeparture: vi.fn<S3Bridge['confirmSpaceDeparture']>(),
    acceptRoomInvite: vi.fn<S3Bridge['acceptRoomInvite']>(),
    declineRoomInvite: vi.fn<S3Bridge['declineRoomInvite']>(),
    revokeRoomInvite: vi.fn<S3Bridge['revokeRoomInvite']>(),
    markReadPrivately: vi.fn<S3Bridge['markReadPrivately']>(async () => result(s3Unread)),
    sendChatOperation: vi.fn<S3Bridge['sendChatOperation']>(),
    retryChatOperation: vi.fn<S3Bridge['retryChatOperation']>(),
    cancelChatOperation: vi.fn<S3Bridge['cancelChatOperation']>(),
    clearRoomHistory: vi.fn<S3Bridge['clearRoomHistory']>(),
    restoreRoomHistory: vi.fn<S3Bridge['restoreRoomHistory']>(),
    leaveRoom: vi.fn<S3Bridge['leaveRoom']>(async () => result(null)),
    removeRoomMember: vi.fn<S3Bridge['removeRoomMember']>(async () => result(null)),
  }
  return { host, bridge, result }
}

async function openS3Room() {
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: s3Group.name }))
}

function s3SpaceFixture() {
  const fixture = s3Fixture()
  const { host, bridge, result } = fixture
  const room = { ...s3Group, kind: 'space_room', space_id: 'space-a', binding_id: 'binding-a' } as const
  const own = { mxid: account.mxid, role: 'owner', membership_id: 'own-space' } as const
  const peer = { mxid: '@peer:matrix.example', role: 'member', membership_id: 'peer-space' } as const
  const binding = { matrix_room_id: room.room_id, name: room.name, creator_mxid: own.mxid,
    binding_id: room.binding_id, send_generation: room.send.send_generation, frozen: false }
  host.room = room
  bridge.listSpaces.mockResolvedValue(ok([{ spaceId: room.space_id, name: '山脊空间' }]))
  bridge.listSpaceMembers.mockImplementation(async () => result([own, peer]))
  bridge.listSpaceRooms.mockImplementation(async () => result([binding]))
  return { ...fixture, room, own, peer, binding }
}

async function openS3Space() {
  fireEvent.click(await screen.findByRole('button', { name: '山脊空间' }))
  fireEvent.click(await screen.findByRole('button', { name: s3Group.name }))
}

function observeS3Polling() {
  const intervals = vi.spyOn(window, 'setInterval')
  return async (milliseconds: 1000 | 2000 | 3000) => act(async () => {
    const callbacks = intervals.mock.calls.filter(([, delay]) => delay === milliseconds)
    expect(callbacks.length).toBeGreaterThan(0)
    for (const [callback] of callbacks) if (typeof callback === 'function') callback()
  })
}

function pendingS3<Value>() {
  let finish!: (value: Value) => void
  const promise = new Promise<Value>((resolve) => { finish = resolve })
  return { promise, finish }
}

const offlineSnapshot = { ...ready, account, sessionGeneration: 42, service: 'error' } as const
const unavailable = { ok: false, session_generation: 42, revision: 1, reason: 'REASON_UNAVAILABLE' } as const
const queuedMessage = { room_id: s3Group.room_id, operation_id: 'before-page', state: 'failed',
  action: { kind: 'text', text: '待重试' }, reason: 'REASON_UNAVAILABLE' } as const
const currentMessage = { event_id: '$current', kind: 'message', text: '当前可读正文', sender_mxid: account.mxid,
  timestamp_ms: 2, edited: false } as const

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

const encryptedTarget = { event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2,
  kind: 'undecryptable' } as const

it.each(['直接', '切房后', '清理后'])('混合恢复%s按事件显示已解密正文，保留不可解密和撤回', async (mode) => {
  const { host, bridge, result } = s3Fixture()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const missing = { ...encryptedTarget, event_id: '$missing' } as const
  const withdrawn = { ...encryptedTarget, event_id: '$gone', kind: 'redacted' } as const
  host.timeline = [encryptedTarget, missing, withdrawn]
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, boundary_event_id: currentMessage.event_id }))
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage, missing, { ...currentMessage, event_id: withdrawn.event_id, text: '撤回前正文' }]
    return result({ room_id, key_recovery: 'missing_recovery_key', ciphertext_status: 'present_undecryptable', next_cursor: null })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  expect(await screen.findAllByText('消息暂无法解密')).toHaveLength(2)
  if (mode === '清理后') {
    click('清理本机历史')
    await act(async () => click('确认清理'))
    expect(screen.getByText('暂无消息')).toBeTruthy()
  }
  if (mode === '切房后') {
    await act(async () => click(other.name))
    await act(async () => click(s3Group.name))
  }
  await act(async () => click('恢复本机历史'))
  expect(screen.getByText('缺少恢复密钥')).toBeTruthy()
  expect(screen.getByText('密文存在，暂无法解密')).toBeTruthy()
  expect([screen.queryAllByText(currentMessage.text).length, screen.queryAllByText('消息暂无法解密').length,
    screen.queryAllByText('消息已撤回').length, screen.queryAllByText('撤回前正文').length]).toEqual([1, 1, 1, 0])
})

it('混合恢复只认新时间线，旧页、未载入的事件和恢复后的新限制不能回填正文', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const other = { ...encryptedTarget, event_id: '$later' } as const
  const recovered = { ...currentMessage, text: '新时间线正文' }
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  const fresh = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  host.timeline = [encryptedTarget, other]
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, key_recovery: 'backup_unavailable',
    ciphertext_status: 'present_undecryptable', next_cursor: 'next' }))
  render(<App bridge={bridge} />)
  await openS3Room()
  expect(await screen.findAllByText('消息暂无法解密')).toHaveLength(2)
  bridge.listTimeline.mockImplementationOnce(() => delayed.promise).mockImplementation(() => fresh.promise)
  await poll(2000)
  host.revision = 8
  await act(async () => click('恢复本机历史'))
  await act(async () => delayed.finish({ ...result({ items: [currentMessage], next_cursor: null }), revision: 7 }))
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  host.revision = 9
  await act(async () => fresh.finish(result({ items: [recovered], next_cursor: 'older' })))
  expect(screen.queryByText(recovered.text)).toBeTruthy()
  expect(screen.queryByText('消息暂无法解密')).toBeNull()
  host.revision++
  bridge.listTimeline.mockImplementation(async ({ cursor }) => cursor ?
    result({ items: [other], next_cursor: null }) : result({ items: [recovered], next_cursor: 'older' }))
  await act(async () => click('加载较早消息'))
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  host.revision++
  host.timeline = [recovered, { ...currentMessage, event_id: other.event_id, text: '未恢复的正文' }]
  bridge.listTimeline.mockImplementation(async () => result({ items: host.timeline, next_cursor: null }))
  await poll(2000)
  expect(screen.queryByText('未恢复的正文')).toBeNull()
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  await act(async () => click('继续恢复'))
  expect(bridge.restoreRoomHistory.mock.calls.at(-1)?.[0].cursor).toBe('next')
  expect(screen.getByText('未恢复的正文')).toBeTruthy()
})

it('恢复后未返回目标事件时保留限制，过期正文不能激活旧操作', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [encryptedTarget]
  host.operations = [{ ...queuedMessage, action: { kind: 'edit', target_event_id: currentMessage.event_id, text: '旧编辑' } }]
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, key_recovery: 'local_present',
    ciphertext_status: 'present_decrypted', next_cursor: null }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('消息暂无法解密')
  host.revision = 8
  host.timeline = []
  await act(async () => click('恢复本机历史'))
  expect(screen.getByText('暂无消息')).toBeTruthy()
  bridge.listTimeline.mockResolvedValueOnce({ ...result({ items: [currentMessage], next_cursor: null }), revision: 6 })
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  host.revision++
  host.timeline = [currentMessage]
  await poll(2000)
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':enabled')).toBe(true)
})

const targetActions = [
  ['编辑', { kind: 'edit', target_event_id: currentMessage.event_id, text: '原编辑' }],
  ['回复', { kind: 'reply', target_event_id: currentMessage.event_id, text: '原回复' }],
  ['撤回', { kind: 'redact', target_event_id: currentMessage.event_id }],
] as const

const verifiedDirect = { room_id: s3Group.room_id, name: s3Group.name, kind: 'dm', peer_mxid: '@peer:matrix.example',
  membership: 'joined', join_event_id: '$self', unread: s3Unread,
  trust: { state: 'verified', invite_event_id: '$invite', join_event_id: '$peer' } } as const satisfies S3Room

describe('私聊首次解密', () => {
  const incoming = { ...currentMessage, event_id: '$incoming', sender_mxid: verifiedDirect.peer_mxid, text: '对方发来的正文' } as const
  const placeholder = { ...encryptedTarget, event_id: incoming.event_id, sender_mxid: incoming.sender_mxid } as const

  function directFixture() {
    const fixture = s3Fixture()
    fixture.host.room = verifiedDirect
    fixture.host.timeline = [placeholder]
    fixture.host.revision = 5
    return { ...fixture, poll: observeS3Polling() }
  }

  async function openEmptyTimeline() {
    const fixture = directFixture()
    fixture.host.timeline = []
    render(<App bridge={fixture.bridge} />)
    await openS3Room()
    await screen.findByText('暂无消息')
    return fixture
  }

  async function openPlaceholderTimeline() {
    const fixture = directFixture()
    render(<App bridge={fixture.bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    return fixture
  }

  async function unavailableRooms({ host, bridge, result, poll }: ReturnType<typeof directFixture>, items?: S3TimelineItem[]) {
    host.revision = 7
    bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 6 })
    const timeline = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.listTimeline.mockImplementationOnce(() => timeline.promise)
    await poll(2000)
    expect(screen.getByRole('button', { name: '重试读取会话' })).toBeTruthy()
    await act(async () => timeline.finish(items ? result({ items, next_cursor: null }) : { ...unavailable, revision: 7 }))
  }

  async function verifiedPage({ host, bridge, result, poll }: ReturnType<typeof directFixture>, revision: number, items: S3TimelineItem[]) {
    host.revision = revision
    host.timeline = items
    bridge.listRooms.mockResolvedValueOnce({ ...result({ items: [host.room], next_cursor: null }), revision: revision - 1 })
    await poll(2000)
    expect(screen.queryByRole('button', { name: '重试读取会话' })).toBeNull()
  }

  describe('私聊恢复身份', () => {
    const changedRoot = { ...verifiedDirect, trust: { state: 'invalidated', reason: 'key_changed' } } as const
    const first = { room_id: verifiedDirect.room_id, key_recovery: 'missing_recovery_key',
      ciphertext_status: 'present_undecryptable', next_cursor: 'next' } as const
    const last = { ...first, key_recovery: 'restored_from_backup', ciphertext_status: 'present_decrypted', next_cursor: null } as const
    const restore = () => screen.getByRole('button', { name: '恢复本机历史' })
    const more = () => screen.queryByRole('button', { name: '继续恢复' })

    async function firstPage(empty = false) {
      const fixture = await (empty ? openEmptyTimeline() : openPlaceholderTimeline())
      const { bridge, result } = fixture
      bridge.restoreRoomHistory.mockResolvedValueOnce(result(first)).mockImplementation(async () => result(last))
      await act(async () => click('恢复本机历史'))
      expect(bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor)).toEqual([undefined])
      expect(screen.getByText('密文存在，暂无法解密')).toBeTruthy()
      expect(more()?.getAttribute('aria-disabled')).toBe('false')
      return fixture
    }

    it.each(['换根', '名单拒绝'])('%s后旧游标和状态失效，重新核验从首页恢复', async (change) => {
      const fixture = await firstPage(change === '名单拒绝')
      const { host, bridge, result, poll } = fixture
      const next = more()!
      host.revision++
      bridge.listRooms.mockResolvedValueOnce(change === '换根' ? result({ items: [changedRoot], next_cursor: null }) :
        { ...unavailable, revision: host.revision, reason: 'REASON_FORBIDDEN' })
      await poll(2000)
      expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
      await act(async () => fireEvent.click(next))
      await act(async () => fireEvent.click(next))
      expect({
        cursors: bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor),
        disabled: restore().getAttribute('aria-disabled'), more: Boolean(more()),
        previous: Boolean(screen.queryByText('密文存在，暂无法解密')), decrypted: Boolean(screen.queryByText('密文存在且已解密')),
      }).toEqual({ cursors: [undefined], disabled: 'true', more: false, previous: false, decrypted: false })
      await act(async () => click('恢复本机历史'))
      expect(bridge.restoreRoomHistory).toHaveBeenCalledTimes(1)
      await verifiedPage(fixture, 9, [])
      expect(more()).toBeNull()
      expect(screen.queryByText('缺少恢复密钥')).toBeNull()
      await act(async () => click('恢复本机历史'))
      expect(bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, undefined])
      expect(screen.getByText('密文存在且已解密')).toBeTruthy()
    })

    it.each([['换根', '确认清理'], ['换根', '取消'], ['名单拒绝', '确认清理'], ['名单拒绝', '取消']])(
      '清理确认框打开时%s，%s后只保留一套历史控件，重核从首页恢复', async (change, action) => {
        const errors = vi.spyOn(console, 'error')
        const { host, bridge, result, poll } = directFixture()
        host.room = { ...verifiedDirect, trust: { ...verifiedDirect.trust, state: 'pending_join_confirmation' } }
        bridge.restoreRoomHistory.mockImplementationOnce(async () => result(first)).mockImplementation(async () => result(last))
        bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, boundary_event_id: null }))
        render(<App bridge={bridge} />)
        await openS3Room()
        expect(restore().getAttribute('aria-disabled')).toBe('true')
        host.room = verifiedDirect
        host.revision++
        await poll(2000)
        await act(async () => click('恢复本机历史'))
        const next = screen.getByRole('button', { name: '继续恢复' })
        expect(screen.getByText('缺少恢复密钥')).toBeTruthy()
        const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
        fireEvent.change(field, { target: { value: '清理前的草稿' } })
        click('清理本机历史')
        host.revision++
        if (change === '换根') host.room = changedRoot
        else bridge.listRooms.mockResolvedValue({ ...unavailable, revision: host.revision, reason: 'REASON_FORBIDDEN' })
        await poll(2000)
        const historyState = () => ({
          clear: screen.queryAllByRole('button', { name: '清理本机历史' }).length,
          restore: screen.queryAllByRole('button', { name: '恢复本机历史' }).map((button) => button.getAttribute('aria-disabled')),
          more: screen.queryAllByRole('button', { name: '继续恢复' }).length,
          status: screen.queryAllByText(/^(密钥状态|密文状态)$/).length,
        })
        const restricted = { clear: 1, restore: ['true'], more: 0, status: 0 }
        const whileOpen = historyState()
        await act(async () => click(action))
        expect(screen.queryByRole('dialog', { name: '清理本机历史' })).toBeNull()
        expect(bridge.clearRoomHistory).toHaveBeenCalledTimes(action === '确认清理' ? 1 : 0)
        expect(field.value).toBe(action === '确认清理' ? '' : '清理前的草稿')
        await act(async () => fireEvent.click(next))
        const afterClose = historyState()
        host.room = verifiedDirect
        bridge.listRooms.mockImplementation(async () => result({ items: [host.room], next_cursor: null }))
        for (let round = 0; round < 3; round++) {
          host.revision++
          await poll(2000)
        }
        await act(async () => fireEvent.click(next))
        expect(bridge.restoreRoomHistory).toHaveBeenCalledTimes(1)
        expect({ whileOpen, afterClose, reverified: historyState() }).toEqual({
          whileOpen: restricted, afterClose: restricted, reverified: { ...restricted, restore: ['false'] },
        })
        await act(async () => click('恢复本机历史'))
        expect(bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, undefined])
        expect(screen.getByText('已从备份恢复密钥')).toBeTruthy()
        expect(more()).toBeNull()
        expect(errors.mock.calls.filter(([message]) => String(message).includes('same key'))).toHaveLength(0)
      })

    it.each(['待确认', '尚未核验', '对方加入事件缺失'])('%s时不能首次恢复，仍能清理本机历史', async (state) => {
      const fixture = directFixture()
      const { host, bridge, result } = fixture
      host.room = { ...verifiedDirect, trust: state === '待确认' ? { ...verifiedDirect.trust, state: 'pending_join_confirmation' } :
        state === '尚未核验' ? { state: 'pending_verification', local_verified: false, peer_confirmed: false } :
          { ...verifiedDirect.trust, join_event_id: '$' } }
      bridge.restoreRoomHistory.mockImplementation(async () => result(last))
      bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, boundary_event_id: null }))
      render(<App bridge={bridge} />)
      await openS3Room()
      await screen.findByText('消息暂无法解密')
      await act(async () => click('恢复本机历史'))
      expect([restore().getAttribute('aria-disabled'), bridge.restoreRoomHistory.mock.calls.length,
        Boolean(screen.queryByText('密文存在且已解密'))]).toEqual(['true', 0, false])
      click('清理本机历史')
      await act(async () => click('确认清理'))
      expect(bridge.clearRoomHistory).toHaveBeenCalledTimes(1)
      await verifiedPage(fixture, 9, [])
      expect(restore().getAttribute('aria-disabled')).toBe('true')
      host.room = verifiedDirect
      await verifiedPage(fixture, 11, [])
      await act(async () => click('恢复本机历史'))
      expect(bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor)).toEqual([undefined])
      expect(screen.getByText('密文存在且已解密')).toBeTruthy()
    })

    it('名单首页已换根，末页请求中重绘前点击旧按钮也不能提交', async () => {
      const { host, bridge, result, poll } = await firstPage()
      const next = more()!
      host.revision++
      bridge.listRooms.mockResolvedValueOnce(result({ items: [changedRoot], next_cursor: 'last' })).mockImplementationOnce(async () => {
        fireEvent.click(next)
        return { ...unavailable, revision: host.revision }
      })
      await poll(2000)
      expect(bridge.listRooms.mock.calls.at(-1)?.[0].cursor).toBe('last')
      expect(bridge.restoreRoomHistory).toHaveBeenCalledTimes(1)
      expect(more()).toBeNull()
      expect(restore().getAttribute('aria-disabled')).toBe('true')
    })

    it.each(['成功', '无权限', '暂不可用'])('续页中身份失效，旧请求%s不影响同一加入事件重新核验后的首页', async (outcome) => {
      const fixture = await firstPage()
      const { host, bridge, result, poll } = fixture
      const old = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
      const fresh = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
      bridge.restoreRoomHistory.mockImplementationOnce(() => old.promise).mockImplementationOnce(() => fresh.promise)
      await act(async () => click('继续恢复'))
      expect(bridge.restoreRoomHistory.mock.calls.at(-1)?.[0].cursor).toBe('next')
      host.revision++
      bridge.listRooms.mockResolvedValueOnce(outcome === '成功' ? result({ items: [changedRoot], next_cursor: null }) :
        { ...unavailable, revision: host.revision, reason: 'REASON_FORBIDDEN' })
      await poll(2000)
      expect(more()).toBeNull()
      expect(screen.queryByText('密钥状态')).toBeNull()
      await verifiedPage(fixture, 9, [])
      await act(async () => click('恢复本机历史'))
      expect(bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, 'next', undefined])
      host.revision = 11
      await act(async () => old.finish(outcome === '成功' ? result(last) :
        { ...unavailable, revision: 11, reason: outcome === '无权限' ? 'REASON_FORBIDDEN' : 'REASON_UNAVAILABLE' }))
      expect(restore().getAttribute('aria-disabled')).toBe('true')
      expect(screen.queryByText('密钥状态')).toBeNull()
      expect(screen.queryByRole('alert')).toBeNull()
      await act(async () => fresh.finish({ ...result({ ...first, ciphertext_status: 'absent_or_redacted' as const,
        next_cursor: null }), revision: 10 }))
      expect(screen.getByText('密文不存在或消息已撤回')).toBeTruthy()
      expect(screen.queryByRole('alert')).toBeNull()
      expect(more()).toBeNull()
      await verifiedPage(fixture, 13, [incoming])
      expect(screen.queryByText(incoming.text)).toBeNull()
      expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    })

    it.each(['无权限', '暂不可用'])('当前恢复%s显示失败，名单拒绝后不残留错误或游标', async (outcome) => {
      const fixture = await firstPage()
      const { host, bridge, poll } = fixture
      bridge.restoreRoomHistory.mockResolvedValueOnce({ ...unavailable, revision: 5,
        reason: outcome === '无权限' ? 'REASON_FORBIDDEN' : 'REASON_UNAVAILABLE' })
      await act(async () => click('继续恢复'))
      const error = screen.getByRole('alert').textContent!
      expect(error).toBeTruthy()
      host.revision++
      bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 6, reason: 'REASON_FORBIDDEN' })
      await poll(2000)
      expect(more()).toBeNull()
      await verifiedPage(fixture, 9, [])
      expect(screen.queryByText(error)).toBeNull()
      expect(screen.queryByText('密文状态')).toBeNull()
      await act(async () => click('恢复本机历史'))
      expect(bridge.restoreRoomHistory.mock.calls.at(-1)?.[0].cursor).toBeUndefined()
      expect(screen.getByText('密文存在且已解密')).toBeTruthy()
    })

    it.each(['名单暂不可用', '断线重连'])('%s时暂停续页，同一身份复核后可接续', async (scenario) => {
      const fixture = await firstPage()
      const { host, bridge, result, poll } = fixture
      const rooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
      if (scenario === '名单暂不可用') {
        await unavailableRooms(fixture, [placeholder])
        bridge.listRooms.mockImplementationOnce(() => rooms.promise)
        await act(async () => click('重试读取会话'))
      } else {
        bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
        await poll(1000)
        await act(async () => click('继续恢复'))
        expect(bridge.restoreRoomHistory).toHaveBeenCalledTimes(1)
        bridge.listRooms.mockImplementationOnce(() => rooms.promise)
        bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
        await poll(1000)
      }
      expect(restore().getAttribute('aria-disabled')).toBe('true')
      expect(more()?.getAttribute('aria-disabled')).toBe('true')
      await act(async () => click('继续恢复'))
      expect(bridge.restoreRoomHistory).toHaveBeenCalledTimes(1)
      host.revision = 8
      await act(async () => rooms.finish(result({ items: [verifiedDirect], next_cursor: null })))
      expect(more()?.getAttribute('aria-disabled')).toBe('false')
      await act(async () => click('继续恢复'))
      expect(bridge.restoreRoomHistory.mock.calls.map(([input]) => input.cursor)).toEqual([undefined, 'next'])
      expect(screen.getByText('密文存在且已解密')).toBeTruthy()
      expect(more()).toBeNull()
    })
  })

  it.each([
    ['已有占位', '占位'], ['已有占位', '正文'], ['已有占位', '空页'],
    ['不可用时首次占位', '占位'], ['不可用时首次占位', '正文'], ['恢复时首次占位', '占位'],
  ])('名单暂不可用，%s遇到恢复轮的%s，下一轮有效正文可回复', async (start, page) => {
    const fixture = await (start === '已有占位' ? openPlaceholderTimeline() : openEmptyTimeline())
    const { bridge, result } = fixture
    await unavailableRooms(fixture, start === '不可用时首次占位' ? [placeholder] : undefined)
    await verifiedPage(fixture, 9, page === '空页' ? [] : [page === '占位' ? placeholder : incoming])
    if (page === '占位') expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
    for (const revision of [11, 13, 15, 17]) {
      await verifiedPage(fixture, revision, [incoming])
      expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    }
    bridge.sendChatOperation.mockImplementationOnce(async (input) => result({ ...input, state: 'sent', event_id: '$reply' }))
    click('回复')
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '收到' } })
    await act(async () => click('发送消息'))
    expect(bridge.sendChatOperation.mock.calls[0][0].action).toEqual({ kind: 'reply', target_event_id: incoming.event_id, text: '收到' })
    expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
  })

  it.each(['旧占位', '新占位', '首次正文', '占位后正文'])('名单暂不可用时收到%s，名单重试本身不增加可见正文', async (scenario) => {
    const fixture = await (scenario === '占位后正文' ? openPlaceholderTimeline() : openEmptyTimeline())
    const { host, bridge, result, poll } = fixture
    if (scenario === '旧占位' || scenario === '新占位') {
      host.timeline = [incoming]
      host.revision = 6
      await poll(2000)
      expect(screen.getByText(incoming.text)).toBeTruthy()
    }
    if (scenario === '旧占位') {
      const late = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
      bridge.listTimeline.mockImplementationOnce(() => late.promise)
      bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 8 })
      await poll(2000)
      await act(async () => late.finish({ ...result({ items: [placeholder], next_cursor: null }), revision: 5 }))
    } else await unavailableRooms(fixture, [scenario === '新占位' ? placeholder : incoming])
    const visible = scenario === '旧占位'
    expect(screen.queryAllByText(incoming.text)).toHaveLength(visible ? 1 : 0)
    host.revision = 9
    await act(async () => click('重试读取会话'))
    expect(screen.queryAllByText(incoming.text)).toHaveLength(visible ? 1 : 0)
    await verifiedPage(fixture, 11, [incoming])
    expect(screen.queryAllByText(incoming.text)).toHaveLength(scenario === '新占位' ? 0 : 1)
  })

  it.each(['信任失效', '对方加入事件缺失', '邀请事件缺失'])('名单已恢复但%s，不能展示首次正文', async (scenario) => {
    const fixture = await openEmptyTimeline()
    const { host } = fixture
    await unavailableRooms(fixture)
    host.room = { ...verifiedDirect, trust: scenario === '信任失效' ? { state: 'invalidated', reason: 'key_changed' } :
      { ...verifiedDirect.trust, ...(scenario === '对方加入事件缺失' ? { join_event_id: '$' } : { invite_event_id: '$' }) } }
    await verifiedPage(fixture, 9, [])
    await verifiedPage(fixture, 11, [incoming])
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  })

  it.each(['先回正文', '先回占位', '名单拒绝', '名单超时', '旧代名单'])(
    '重连核实名单前%s，只有本连接核实后重新读取才能解除占位', async (scenario) => {
      const fixture = await openPlaceholderTimeline()
      const { host, bridge, result, poll } = fixture
      const rooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
      bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
      await poll(1000)
      bridge.listRooms.mockImplementationOnce(() => rooms.promise)
      bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
      host.revision = 7
      host.timeline = [scenario === '先回占位' ? placeholder : incoming]
      await poll(1000)
      expect(screen.getByText('消息暂无法解密')).toBeTruthy()
      expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
      await act(async () => rooms.finish(scenario === '名单拒绝' ? { ...unavailable, revision: 8, reason: 'REASON_FORBIDDEN' } :
        scenario === '名单超时' ? { ...unavailable, revision: 8 } :
          { ...result({ items: [verifiedDirect], next_cursor: null }), revision: 8, session_generation: scenario === '旧代名单' ? 41 : 42 }))
      expect(screen.queryByText(incoming.text)).toBeNull()
      await verifiedPage(fixture, 10, [placeholder])
      await verifiedPage(fixture, 12, [incoming])
      expect(screen.queryAllByText(incoming.text)).toHaveLength(scenario === '名单拒绝' ? 0 : 1)
    })

  it.each([
    ['占位时间冲突', [{ ...placeholder, timestamp_ms: 22 }]], ['正文时间冲突', [{ ...incoming, timestamp_ms: 22 }]],
    ['正文发送者冲突', [{ ...incoming, sender_mxid: account.mxid }]], ['重复占位', [placeholder, placeholder]],
    ['重复正文', [incoming, incoming]], ['同页冲突', [incoming, placeholder]], ['撤回', [{ ...placeholder, kind: 'redacted' }]],
  ] satisfies [string, S3TimelineItem[]][])('名单暂不可用期间的%s不能在恢复后被忽略', async (scenario, items) => {
    const fixture = await openPlaceholderTimeline()
    await unavailableRooms(fixture, items)
    expect(screen.queryByText(incoming.text)).toBeNull()
    await verifiedPage(fixture, 9, [])
    await verifiedPage(fixture, 11, [incoming])
    expect(screen.getByText(scenario === '撤回' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  })

  it.each(['拒绝', '换根', '本人重入', '对方重入', '重新邀请', '会话移除'])(
    '名单暂不可用后明确%s，旧加入快照再现也不得沿用原首次占位', async (scenario) => {
      const fixture = await openPlaceholderTimeline()
      const { host, bridge, result, poll } = fixture
      await unavailableRooms(fixture)
      const room: S3Room = scenario === '换根' ? { ...verifiedDirect, trust: { state: 'invalidated', reason: 'key_changed' } } :
        scenario === '本人重入' ? { ...verifiedDirect, join_event_id: '$new' } :
          { ...verifiedDirect, trust: { ...verifiedDirect.trust, ...(scenario === '重新邀请' ?
            { invite_event_id: '$newInvite' } : { join_event_id: '$newPeer' }) } }
      host.revision = 9
      host.timeline = []
      bridge.listRooms.mockResolvedValueOnce(scenario === '拒绝' ? { ...unavailable, revision: 9, reason: 'REASON_FORBIDDEN' } :
        result({ items: scenario === '会话移除' ? [] : [room], next_cursor: null }))
      await poll(2000)
      await verifiedPage(fixture, 11, [])
      await verifiedPage(fixture, 13, [incoming, { ...placeholder, event_id: '$new' }])
      await verifiedPage(fixture, 15, [incoming, { ...incoming, event_id: '$new', text: '复核后独立新消息' }])
      expect(screen.getByText('复核后独立新消息')).toBeTruthy()
      expect(screen.queryByText(incoming.text)).toBeNull()
      expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    })

  it.each(['先到', '迟到'])('名单明确换代，旧 JOIN 的恢复回执%s都不能解开原占位', async (order) => {
    const fixture = await openPlaceholderTimeline()
    const { host, bridge, result } = fixture
    const recovery = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
    bridge.restoreRoomHistory.mockImplementationOnce(() => recovery.promise)
    host.timeline = []
    host.revision = 6
    const finish = () => act(async () => recovery.finish(result({ room_id: verifiedDirect.room_id,
      key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })))
    await act(async () => click('恢复本机历史'))
    if (order === '先到') await finish()
    host.room = { ...verifiedDirect, trust: { ...verifiedDirect.trust, join_event_id: '$next' } }
    await verifiedPage(fixture, 8, [])
    if (order === '迟到') await finish()
    await verifiedPage(fixture, 10, [incoming])
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  })

  it.each(['原占位', '首次占位', '冲突占位', '清理成功'])(
    '私聊清理待确认时旧轮询返回%s，按清理结果和事件身份决定后续展示', async (scenario) => {
      const fixture = await (scenario === '首次占位' ? openEmptyTimeline() : openPlaceholderTimeline())
      const { host, bridge, result, poll } = fixture
      const earlier = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
      const clear = pendingS3<Awaited<ReturnType<S3Bridge['clearRoomHistory']>>>()
      bridge.listTimeline.mockImplementationOnce(() => earlier.promise)
      bridge.clearRoomHistory.mockImplementationOnce(() => clear.promise)
      host.revision = 6
      await poll(2000)
      click('清理本机历史')
      await act(async () => click('确认清理'))
      expect(bridge.clearRoomHistory).toHaveBeenCalledTimes(1)
      await act(async () => earlier.finish(result({ items: [scenario === '冲突占位' ? { ...placeholder, timestamp_ms: 30 } : placeholder],
        next_cursor: null })))
      host.revision = 7
      host.timeline = []
      await act(async () => clear.finish(scenario === '清理成功' ?
        result({ room_id: verifiedDirect.room_id, boundary_event_id: '$boundary' }) : { ...unavailable, revision: 7 }))
      await verifiedPage(fixture, 9, [placeholder])
      await verifiedPage(fixture, 11, [incoming])
      const visible = scenario === '原占位' || scenario === '首次占位'
      expect(screen.queryAllByText(incoming.text)).toHaveLength(visible ? 1 : 0)
    })

  it.each(['同一占位', '翻页首次占位', '分页正文', '跨页重复占位', '跨页重复正文', '跨页冲突', '时间戳不同'])(
    '私聊从分页切回单页，%s只在身份唯一且有新证据时解除', async (scenario) => {
      const { host, bridge, result, poll } = directFixture()
      const other = { ...verifiedDirect, room_id: '!other', name: '另一间' }
      const empty = scenario === '翻页首次占位'
      bridge.listRooms.mockImplementation(async () => result({ items: [verifiedDirect, other], next_cursor: null }))
      bridge.listTimeline.mockResolvedValueOnce(result({ items: empty ? [] : [placeholder], next_cursor: 'older' }))
      render(<App bridge={bridge} />)
      await openS3Room()
      await screen.findByText(empty ? '暂无消息' : '消息暂无法解密')
      host.revision = 6
      const first = scenario === '分页正文' || scenario === '跨页重复正文' ? incoming : placeholder
      const second = scenario === '跨页冲突' || scenario === '跨页重复正文' ? [incoming] :
        scenario === '跨页重复占位' ? [placeholder] : []
      bridge.listTimeline.mockResolvedValueOnce(result({ items: [scenario === '时间戳不同' ? { ...first, timestamp_ms: 21 } : first], next_cursor: 'older' }))
        .mockResolvedValueOnce(result({ items: second, next_cursor: null }))
      await act(async () => click('加载较早消息'))
      expect(bridge.listTimeline.mock.calls.at(-1)?.[0].cursor).toBe('older')
      expect(screen.queryByText(incoming.text)).toBeNull()
      await act(async () => click(other.name))
      host.revision = 7
      host.timeline = [incoming]
      await act(async () => click(verifiedDirect.name))
      host.revision++
      await poll(2000)
      const allowed = ['同一占位', '翻页首次占位', '分页正文'].includes(scenario)
      expect(screen.queryAllByText(incoming.text)).toHaveLength(allowed ? 1 : 0)
      expect(screen.queryAllByRole('button', { name: '回复' })).toHaveLength(allowed ? 1 : 0)
    })

  async function overlappingTimeline(openTimeline = openPlaceholderTimeline) {
    const fixture = await openTimeline()
    const { host, bridge, result, poll } = fixture
    const regular = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    const forced = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.sendChatOperation.mockImplementation(async (input) => result({ ...input, state: 'sent', event_id: '$outgoing' }))
    bridge.listTimeline.mockImplementationOnce(() => regular.promise).mockImplementationOnce(() => forced.promise)
    host.revision = 6
    await poll(2000)
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '发出后刷新' } })
    await act(async () => click('发送消息'))
    expect(bridge.listTimeline).toHaveBeenCalledTimes(3)
    const finish = (read: typeof regular, revision: number, items: S3TimelineItem[]) =>
      act(async () => read.finish({ ...result({ items, next_cursor: null }), revision }))
    return { ...fixture, regular, forced, finish }
  }

  it.each(['轮询先回', '强刷先回', '旧连接先回', '旧连接后回'])(
    '名单暂不可用时空私聊%s，旧占位与有效页交错只凭新证据展示', async (order) => {
      const fixture = await overlappingTimeline(async () => {
        const empty = await openEmptyTimeline()
        empty.bridge.listRooms.mockResolvedValueOnce(empty.result({ items: [verifiedDirect], next_cursor: null }))
          .mockResolvedValueOnce({ ...unavailable, revision: 7 })
        return empty
      })
      const { bridge, host, poll, regular, forced, finish } = fixture
      expect(screen.getByRole('button', { name: '重试读取会话' })).toBeTruthy()
      if (order === '轮询先回') await finish(regular, 6, [placeholder])
      await finish(forced, 8, [placeholder])
      if (order === '强刷先回') await finish(regular, 6, [placeholder])
      if (order.startsWith('旧连接')) {
        bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
        await poll(1000)
        if (order === '旧连接先回') await finish(regular, 6, [placeholder])
        host.revision = 9
        host.timeline = [placeholder]
        bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
        await poll(1000)
      } else await verifiedPage(fixture, 10, [placeholder])
      expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
      await verifiedPage(fixture, 12, [incoming])
      if (order === '旧连接后回') await finish(regular, 6, [placeholder])
      expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
      expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
    })

  it.each(['同一占位', '时间冲突', '重复占位', '更新限制'])(
    '名单暂不可用时强刷已展示正文，迟到的%s按原身份和首次可读修订处理', async (scenario) => {
      const fixture = await overlappingTimeline(openEmptyTimeline)
      const { bridge, host, poll, regular, forced, finish } = fixture
      await finish(forced, 7, [incoming])
      expect(screen.getByText(incoming.text)).toBeTruthy()
      host.revision = 10
      bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 9 })
      bridge.listTimeline.mockResolvedValueOnce({ ...unavailable, revision: 10 })
      await poll(2000)
      await finish(regular, scenario === '更新限制' ? 8 : 6, scenario === '时间冲突' ?
        [{ ...placeholder, timestamp_ms: 20 }] : scenario === '重复占位' ? [placeholder, placeholder] : [placeholder])
      const expected = scenario === '同一占位' ? 1 : 0
      expect(screen.queryAllByText(incoming.text)).toHaveLength(expected)
      await verifiedPage(fixture, 12, [incoming])
      await verifiedPage(fixture, 14, [incoming])
      expect(screen.queryAllByText(incoming.text)).toHaveLength(expected)
    })

  it.each([
    ['旧占位先回', '占位'], ['旧占位先回', '正文'], ['旧占位先回', '空页'],
    ['旧占位后回', '占位'], ['旧占位后回', '正文'], ['旧占位后回', '空页'],
    ['旧正文先回', '占位'], ['旧正文后回', '占位'],
  ])('空私聊%s，强刷返回%s后仅凭有效新正文回复原事件', async (order, page) => {
    const { host, bridge, regular, forced, finish, poll } = await overlappingTimeline(openEmptyTimeline)
    const old = order.startsWith('旧正文') ? { ...incoming, text: '过期正文' } : placeholder
    if (order.endsWith('先回')) {
      await finish(regular, 6, [old])
      expect(screen.getByText('暂无消息')).toBeTruthy()
    }
    await finish(forced, 7, page === '空页' ? [] : [page === '正文' ? incoming : placeholder])
    if (page === '正文') expect(screen.getByText(incoming.text)).toBeTruthy()
    if (order.endsWith('后回')) await finish(regular, 6, [old])
    expect(screen.queryByText('过期正文')).toBeNull()
    if (page !== '正文') {
      expect(screen.getByText(page === '占位' ? '消息暂无法解密' : '暂无消息')).toBeTruthy()
      expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
    } else expect(screen.getByText(incoming.text)).toBeTruthy()
    host.timeline = [incoming]
    for (const revision of [8, 9, 10, 11]) {
      host.revision = revision
      await poll(2000)
      expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    }
    click('回复')
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '收到' } })
    await act(async () => click('发送消息'))
    expect(bridge.sendChatOperation.mock.calls.at(-1)?.[0].action)
      .toEqual({ kind: 'reply', target_event_id: incoming.event_id, text: '收到' })
    expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
  })

  it.each([
    ['离线时', '占位', '占位'], ['离线时', '占位', '正文'], ['离线时', '正文', '占位'],
    ['重连后先', '占位', '占位'], ['重连后先', '占位', '正文'], ['重连后先', '正文', '占位'],
    ['重连后较晚', '占位', '正文'], ['重连后较晚', '正文', '占位'],
  ])('空私聊旧连接%s返回%s，新连接返回%s，只展示有效正文', async (order, old, fresh) => {
    const { host, bridge, result, poll } = await openEmptyTimeline()
    const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    const reconnected = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    host.revision = 6
    const previous = result({ items: [old === '占位' ? placeholder : { ...incoming, text: '旧连接正文' }], next_cursor: null })
    bridge.listTimeline.mockImplementationOnce(() => delayed.promise).mockImplementationOnce(() => reconnected.promise)
    await poll(2000)
    bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
    await poll(1000)
    if (order === '离线时') await act(async () => delayed.finish(previous))
    expect(screen.queryByText('旧连接正文')).toBeNull()
    host.revision = 7
    bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
    await poll(1000)
    expect(bridge.listTimeline).toHaveBeenCalledTimes(3)
    if (order === '重连后先') await act(async () => delayed.finish(previous))
    expect(screen.queryByText('旧连接正文')).toBeNull()
    await act(async () => reconnected.finish(result({ items: [fresh === '正文' ? incoming : placeholder], next_cursor: null })))
    if (order === '重连后较晚') await act(async () => delayed.finish(previous))
    expect(screen.queryByText('旧连接正文')).toBeNull()
    expect(screen.getByText(fresh === '正文' ? incoming.text : '消息暂无法解密')).toBeTruthy()
    host.revision++
    host.timeline = [incoming]
    await poll(2000)
    expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  })

  it.each(['旧正文先回', '旧正文后回'])('空私聊多轮轮询与强刷交错，%s也只接受严格更新的有效正文', async (order) => {
    const { host, bridge, regular, forced, finish, poll } = await overlappingTimeline(openEmptyTimeline)
    await finish(regular, 6, [placeholder])
    await finish(forced, 6, [incoming])
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    for (const revision of [7, 9]) {
      const older = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
      const latest = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
      host.revision = revision
      bridge.listTimeline.mockImplementationOnce(() => older.promise).mockImplementationOnce(() => latest.promise)
      await poll(2000)
      fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: `刷新${revision}` } })
      await act(async () => click('发送消息'))
      const old = { ...incoming, text: '被替代的正文' }
      if (order === '旧正文先回') await finish(older, revision, [old])
      expect(screen.getByText('消息暂无法解密')).toBeTruthy()
      await finish(latest, revision + 1, [revision === 7 ? placeholder : incoming])
      if (order === '旧正文后回') await finish(older, revision, [old])
      expect(screen.queryByText(old.text)).toBeNull()
      expect(screen.getByText(revision === 7 ? '消息暂无法解密' : incoming.text)).toBeTruthy()
    }
    host.timeline = [placeholder]
    host.revision = 11
    await poll(2000)
    host.timeline = [incoming]
    host.revision++
    await poll(2000)
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  })

  it.each(['重复旧占位', '重复新占位', '重复正文', '同页冲突', '发送者冲突', '时间冲突', '撤回', '本人重入', '对方重入', '恢复失败', '清理'])(
    '空私聊被替代的首次占位遇到%s，后续普通正文不能解除保护', async (scenario) => {
      const { host, bridge, result, regular, forced, finish, poll } = await overlappingTimeline(openEmptyTimeline)
      await finish(regular, 6, scenario === '重复旧占位' ? [placeholder, placeholder] : [placeholder])
      host.revision = 7
      if (scenario === '恢复失败') {
        bridge.restoreRoomHistory.mockResolvedValueOnce({ ...unavailable, revision: host.revision })
        await act(async () => click('恢复本机历史'))
      } else if (scenario === '清理') {
        bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, boundary_event_id: '$boundary' }))
        click('清理本机历史')
        await act(async () => click('确认清理'))
      } else if (scenario === '本人重入' || scenario === '对方重入') {
        host.room = scenario === '本人重入' ? { ...verifiedDirect, join_event_id: '$next' } :
          { ...verifiedDirect, trust: { ...verifiedDirect.trust, join_event_id: '$next' } }
        await poll(2000)
      }
      const pages: Record<string, S3TimelineItem[]> = {
        重复新占位: [placeholder, placeholder], 重复正文: [incoming, incoming], 同页冲突: [incoming, placeholder],
        发送者冲突: [{ ...incoming, sender_mxid: account.mxid }], 时间冲突: [{ ...incoming, timestamp_ms: 9 }],
        撤回: [{ ...placeholder, kind: 'redacted' }],
      }
      await finish(forced, 7, pages[scenario] ?? [placeholder])
      expect(screen.queryByText(incoming.text)).toBeNull()
      host.timeline = [incoming]
      for (const revision of [8, 9]) {
        host.revision = revision
        await poll(2000)
        expect(screen.getByText(scenario === '撤回' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
        expect(screen.queryByText(incoming.text)).toBeNull()
        expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
      }
    })

  it.each([
    ['迟到的冲突', placeholder, 6, [{ ...placeholder, timestamp_ms: 9 }]],
    ['迟到的重复', placeholder, 6, [placeholder, placeholder]],
    ['迟到的撤回', incoming, 6, [{ ...placeholder, kind: 'redacted' }]],
    ['同修订限制', incoming, 7, [placeholder]],
    ['新修订限制', incoming, 8, [placeholder]],
    ['曾可读后受限', incoming, 8, [placeholder]],
  ] satisfies [string, S3TimelineItem, number, S3TimelineItem[]][])(
    '空私聊强刷先回仍采纳%s', async (scenario, first, revision, items) => {
      const { host, bridge, regular, forced, finish, poll } = await overlappingTimeline(openEmptyTimeline)
      await finish(forced, 7, [first])
      expect(screen.getByText(first.kind === 'message' ? incoming.text : '消息暂无法解密')).toBeTruthy()
      if (scenario === '曾可读后受限') {
        host.revision = 9
        host.timeline = [incoming]
        await poll(2000)
        expect(bridge.listTimeline).toHaveBeenCalledTimes(4)
      }
      await finish(regular, revision, items)
      host.timeline = [incoming]
      host.revision = 10
      await poll(2000)
      expect(screen.getByText(scenario === '迟到的撤回' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
      expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
    })

  it.each(['轮询先回', '强刷先回', '两次占位'])('首次占位并发刷新时%s，相同旧占位不阻塞新正文', async (order) => {
    const { host, regular, forced, finish, poll } = await overlappingTimeline()
    if (order === '轮询先回') {
      await finish(regular, 6, [placeholder])
      expect(screen.queryByText(incoming.text)).toBeNull()
    }
    await finish(forced, 7, [order === '两次占位' ? placeholder : incoming])
    if (order !== '两次占位') expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    if (order !== '轮询先回') await finish(regular, 6, [placeholder])
    if (order === '两次占位') expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    else expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    host.timeline = [incoming]
    for (const revision of [8, 9, 10, 11]) {
      host.revision = revision
      await poll(2000)
      expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    }
    expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  })

  it.each(['旧正文', '发送者冲突', '时间冲突', '重复占位', '撤回', '更新的限制'])(
    '首次占位并发刷新遇到%s，旧请求不增加可见范围', async (scenario) => {
      const { host, regular, forced, finish, poll } = await overlappingTimeline()
      if (scenario === '旧正文') {
        await finish(regular, 6, [incoming])
        expect(screen.queryByText(incoming.text)).toBeNull()
        await finish(forced, 7, [placeholder])
      } else if (scenario === '撤回' || scenario === '更新的限制') {
        await finish(forced, 7, [incoming])
        expect(screen.getByText(incoming.text)).toBeTruthy()
        if (scenario === '撤回') await finish(regular, 6, [{ ...placeholder, kind: 'redacted' }])
        else await finish(regular, 8, [placeholder])
      } else {
        await finish(regular, 6, scenario === '重复占位' ? [placeholder, placeholder] :
          [{ ...placeholder, ...(scenario === '发送者冲突' ? { sender_mxid: account.mxid } : { timestamp_ms: 9 }) }])
        await finish(forced, 7, [incoming])
      }
      if (scenario !== '旧正文') {
        host.revision = 9
        host.timeline = [incoming]
        await poll(2000)
      }
      expect(screen.queryByText(incoming.text)).toBeNull()
      expect(screen.getByText(scenario === '撤回' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
    })

  it.each(['恢复失败', '恢复成功', '无密文', '清理成功', '掉线重连'])(
    '首次占位在%s之后的新来信仍可用新修订解密', async (scenario) => {
      const { host, bridge, result, poll } = directFixture()
      host.timeline = []
      render(<App bridge={bridge} />)
      await openS3Room()
      await screen.findByText('暂无消息')
      host.revision = 6
      if (scenario === '清理成功') {
        bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, boundary_event_id: '$boundary' }))
        click('清理本机历史')
        await act(async () => click('确认清理'))
      } else if (scenario === '掉线重连') {
        bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
        await poll(1000)
        bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
        await poll(1000)
      } else {
        bridge.restoreRoomHistory.mockResolvedValueOnce(scenario === '恢复失败' ? { ...unavailable, revision: host.revision } :
          result({ room_id: verifiedDirect.room_id, key_recovery: 'local_present',
            ciphertext_status: scenario === '无密文' ? 'absent_or_redacted' : 'present_decrypted', next_cursor: null }))
        await act(async () => click('恢复本机历史'))
        expect(bridge.restoreRoomHistory).toHaveBeenCalledTimes(1)
      }
      host.revision = 7
      host.timeline = [placeholder]
      await poll(2000)
      expect(screen.getByText('消息暂无法解密')).toBeTruthy()
      host.timeline = [incoming]
      for (const revision of [8, 9, 10, 11]) {
        host.revision = revision
        await poll(2000)
        expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
      }
    })

  it.each(['恢复前', '恢复中', '恢复中发起并迟到'])('首次占位在%s出现，失败后仅允许独立的新来信解密', async (order) => {
    const { host, bridge, result, poll } = directFixture()
    const recovery = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
    const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.restoreRoomHistory.mockImplementationOnce(() => recovery.promise)
    if (order !== '恢复前') host.timeline = []
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText(order === '恢复前' ? '消息暂无法解密' : '暂无消息')
    await act(async () => click('恢复本机历史'))
    host.revision = 6
    host.timeline = [placeholder]
    if (order === '恢复中发起并迟到') bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
    await poll(2000)
    await act(async () => recovery.finish({ ...unavailable, revision: 6 }))
    if (order === '恢复中发起并迟到') await act(async () => delayed.finish(result({ items: [placeholder], next_cursor: null })))
    host.revision = 7
    host.timeline = [{ ...placeholder, event_id: '$new' }, incoming]
    await poll(2000)
    expect(screen.getAllByText('消息暂无法解密')).toHaveLength(2)
    host.revision++
    host.timeline = [{ ...incoming, event_id: '$new', text: '恢复后新来信' }, incoming]
    await poll(2000)
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.queryAllByText('恢复后新来信')).toHaveLength(1)
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  })

  it('首次占位在清理后只解除水位前方的新事件，不解除已清理的可读事件和旧占位', async () => {
    const { host, bridge, result, poll } = directFixture()
    const old = { ...incoming, event_id: '$old', text: '清理前可读' } as const
    const boundary = { ...incoming, event_id: '$boundary', text: '清理水位' } as const
    host.timeline = [placeholder, old]
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText(old.text)
    host.revision++
    host.timeline = []
    bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, boundary_event_id: boundary.event_id }))
    click('清理本机历史')
    await act(async () => click('确认清理'))
    host.revision++
    host.timeline = [{ ...placeholder, event_id: '$new' }, { ...placeholder, event_id: old.event_id }, placeholder, boundary]
    await poll(2000)
    host.revision++
    host.timeline = [{ ...incoming, event_id: '$new', text: '清理后新来信' }, old, incoming, boundary, currentMessage]
    await poll(2000)
    expect(screen.queryByText(boundary.text)).toBeNull()
    expect(screen.queryByText(currentMessage.text)).toBeNull()
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.queryByText(old.text)).toBeNull()
    expect(screen.queryAllByText('清理后新来信')).toHaveLength(1)
  })

  it.each(['离线时', '重连后'])('首次占位的旧连接相同回包在%s到达，不覆盖新连接的有效正文', async (order) => {
    const { host, bridge, result, poll } = directFixture()
    const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    host.revision = 6
    const old = result({ items: [placeholder], next_cursor: null })
    bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
    await poll(2000)
    bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
    await poll(1000)
    if (order === '离线时') await act(async () => delayed.finish(old))
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    host.revision = 7
    host.timeline = [incoming]
    bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
    await poll(1000)
    expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    if (order === '重连后') await act(async () => delayed.finish(old))
    expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  })

  it('首次占位在混合恢复后只放行新来信，尚未解密的旧事件仍需主动恢复', async () => {
    const { host, bridge, result, poll } = directFixture()
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    host.revision++
    bridge.restoreRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, key_recovery: 'missing_recovery_key',
      ciphertext_status: 'present_undecryptable', next_cursor: 'next' }))
    await act(async () => click('恢复本机历史'))
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    host.revision++
    host.timeline = [{ ...placeholder, event_id: '$new' }, placeholder]
    await poll(2000)
    host.revision++
    host.timeline = [{ ...incoming, event_id: '$new', text: '恢复后新来信' }, incoming]
    await poll(2000)
    expect(screen.getByText('恢复后新来信')).toBeTruthy()
    expect(screen.queryByText(incoming.text)).toBeNull()
    host.revision++
    bridge.restoreRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, key_recovery: 'local_present',
      ciphertext_status: 'present_decrypted', next_cursor: null }))
    await act(async () => click('继续恢复'))
    expect(screen.getByText(incoming.text)).toBeTruthy()
  })

  it('首次占位属于未展示过的清理水位事件时，恢复后仍不能当作新来信', async () => {
    const { host, bridge, result, poll } = directFixture()
    host.timeline = []
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('暂无消息')
    host.revision++
    bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, boundary_event_id: incoming.event_id }))
    click('清理本机历史')
    await act(async () => click('确认清理'))
    host.revision++
    host.timeline = [placeholder]
    bridge.restoreRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, key_recovery: 'missing_recovery_key',
      ciphertext_status: 'present_undecryptable', next_cursor: null }))
    await act(async () => click('恢复本机历史'))
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    host.revision++
    host.timeline = [incoming]
    await poll(2000)
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  })

  it.each(['首条消息', '原文已撤回的回复'])('同一加入期间再次轮询显示%s', async (scenario) => {
    const { host, bridge, poll } = directFixture()
    const reply = scenario === '原文已撤回的回复'
    if (reply) host.timeline.push(currentMessage)
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    host.revision++
    await poll(2000)
    host.revision++
    host.timeline = reply ? [{ ...incoming, reply_to_event_id: currentMessage.event_id },
      { ...encryptedTarget, kind: 'redacted' }] : [incoming]
    await poll(2000)
    if (reply) {
      expect(screen.getByText('消息已撤回')).toBeTruthy()
      expect(screen.queryByText(currentMessage.text)).toBeNull()
    }
    expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    expect(screen.queryByText('消息暂无法解密')).toBeNull()
    expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
    expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
  })

  it.each(['旧修订', '同修订', '旧会话', '本人重入', '对方重入', '重新邀请', '信任失效', '缺少对方加入事件', '发送者变更', '时间变更',
    '重复正文', '重复占位', '同页冲突', '已撤回', '曾可读', '清理后', '临时群'])('%s时保留原限制', async (scenario) => {
    const { host, bridge, result, poll } = directFixture()
    if (scenario === '曾可读') host.timeline = [incoming]
    if (scenario === '临时群') host.room = s3Group
    if (scenario === '缺少对方加入事件') host.room = { ...verifiedDirect, trust: { ...verifiedDirect.trust, join_event_id: '$' } }
    if (scenario === '重复占位') host.timeline = [placeholder, placeholder]
    if (scenario === '同页冲突') host.timeline = [incoming, placeholder]
    render(<App bridge={bridge} />)
    await openS3Room()
    if (scenario === '曾可读') {
      await screen.findByText(incoming.text)
      host.timeline = [placeholder]
      host.revision++
      await poll(2000)
    }
    await screen.findByText('消息暂无法解密')
    if (scenario === '已撤回') {
      host.timeline = [{ ...placeholder, kind: 'redacted' }]
      host.revision++
      await poll(2000)
    }
    if (scenario === '清理后') {
      host.timeline = []
      host.revision++
      bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: verifiedDirect.room_id, boundary_event_id: '$boundary' }))
      click('清理本机历史')
      await act(async () => click('确认清理'))
      expect(screen.getByText('暂无消息')).toBeTruthy()
    }
    if (scenario === '本人重入') host.room = { ...verifiedDirect, join_event_id: '$next' }
    if (scenario === '对方重入') host.room = { ...verifiedDirect, trust: { ...verifiedDirect.trust, join_event_id: '$next' } }
    if (scenario === '重新邀请') host.room = { ...verifiedDirect, trust: { ...verifiedDirect.trust, invite_event_id: '$next' } }
    if (scenario === '信任失效') host.room = { ...verifiedDirect, trust: { state: 'invalidated', reason: 'key_changed' } }
    host.revision++
    host.timeline = [incoming]
    if (scenario === '发送者变更') host.timeline = [{ ...incoming, sender_mxid: account.mxid }]
    if (scenario === '时间变更') host.timeline = [{ ...incoming, timestamp_ms: 3 }]
    if (scenario === '重复正文') host.timeline = [incoming, incoming]
    if (scenario === '旧修订' || scenario === '同修订' || scenario === '旧会话') {
      bridge.listTimeline.mockResolvedValueOnce({ ...result({ items: host.timeline, next_cursor: null }),
        revision: scenario === '旧修订' ? 4 : scenario === '同修订' ? 5 : 6, session_generation: scenario === '旧会话' ? 41 : 42 })
    }
    await poll(2000)
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.getByText(scenario === '已撤回' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  })

  it('手动恢复回执未到时不能借轮询提前解开占位', async () => {
    const { host, bridge, result, poll } = directFixture()
    const recovery = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
    bridge.restoreRoomHistory.mockImplementationOnce(() => recovery.promise)
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    await act(async () => click('恢复本机历史'))
    host.revision++
    host.timeline = [incoming]
    await poll(2000)
    expect(screen.queryByText(incoming.text)).toBeNull()
    host.revision++
    await act(async () => recovery.finish(result({ room_id: verifiedDirect.room_id, key_recovery: 'local_present',
      ciphertext_status: 'present_decrypted', next_cursor: null })))
    expect(screen.getByText(incoming.text)).toBeTruthy()
  })

  it('切房后迟到的高修订正文不能解开原房间占位', async () => {
    const { host, bridge, result, poll } = directFixture()
    const other = { ...verifiedDirect, room_id: '!other', name: '另一间' }
    const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.listRooms.mockImplementation(async () => result({ items: [verifiedDirect, other], next_cursor: null }))
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
    await poll(2000)
    await act(async () => click(other.name))
    host.timeline = [incoming]
    await act(async () => click(verifiedDirect.name))
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    host.revision++
    await act(async () => delayed.finish(result({ items: [incoming], next_cursor: null })))
    bridge.listTimeline.mockResolvedValueOnce({ ...unavailable, revision: host.revision })
    await poll(2000)
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.queryByText(incoming.text)).toBeNull()
  })

  it('跨页的首批正文和次页占位不能解开原限制', async () => {
    const { host, bridge, result, poll } = directFixture()
    const later = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.listTimeline.mockResolvedValueOnce(result({ items: [placeholder], next_cursor: 'older' }))
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    host.revision++
    bridge.listTimeline.mockImplementationOnce(async () => result({ items: [incoming], next_cursor: 'older' }))
      .mockImplementationOnce(() => later.promise)
    await act(async () => click('加载较早消息'))
    expect(bridge.listTimeline.mock.calls.at(-1)?.[0].cursor).toBe('older')
    expect(screen.queryByText(incoming.text)).toBeNull()
    await act(async () => later.finish(result({ items: [placeholder], next_cursor: null })))
    host.revision++
    host.timeline = [incoming]
    await poll(2000)
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.queryByText(incoming.text)).toBeNull()
  })

  it('掉线后收到在途正文仍保留占位，重连后的有效新页才可显示', async () => {
    const { host, bridge, result, poll } = directFixture()
    const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息暂无法解密')
    bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
    host.revision++
    await poll(2000)
    bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
    await poll(1000)
    await act(async () => delayed.finish(result({ items: [incoming], next_cursor: null })))
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.queryByText(incoming.text)).toBeNull()
    host.revision++
    bridge.listTimeline.mockResolvedValueOnce({ ...unavailable, revision: host.revision })
    bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
    await poll(1000)
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    host.revision++
    host.timeline = [incoming]
    await poll(2000)
    expect(screen.queryAllByText(incoming.text)).toHaveLength(1)
    host.revision++
    host.timeline = [placeholder]
    await poll(2000)
    host.revision++
    host.timeline = [incoming]
    await poll(2000)
    bridge.listTimeline.mockResolvedValueOnce({ ...unavailable, revision: ++host.revision })
    await poll(2000)
    bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
    await poll(1000)
    expect(screen.queryByText(incoming.text)).toBeNull()
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  })
})

it.each(['冻结', '离群', '换代', '移除房间', '同步成员', '换钥', '逐人核验', '私聊换根', '私聊重入', '会话失效',
  '关联群冻结', '绑定冻结', '绑定移除', '绑定代次变化', '本人缺失', '空间撤权', '退群待办', '旧会话', '其他房间', '正常'])(
  '等待空队列时同轮收到%s，提交前复核原授权', async (scenario) => {
    const { host, bridge, result, room, binding, peer } = s3SpaceFixture()
    const space = ['关联群冻结', '绑定冻结', '绑定移除', '绑定代次变化', '本人缺失', '空间撤权', '退群待办'].includes(scenario)
    host.room = space ? room : scenario.startsWith('私聊') ? verifiedDirect : s3Group
    const poll = observeS3Polling()
    bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
      .mockImplementationOnce(async (input) => result({ ...input, state: 'sending' }))
    render(<App bridge={bridge} />)
    await (space ? openS3Space() : openS3Room())
    await screen.findByText('暂无消息')
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '核对原操作' } })
    await act(async () => click('发送消息'))
    const original = bridge.sendChatOperation.mock.calls[0][0]
    const access = pendingS3<void>()
    const queue = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
    const frozen = { state: 'frozen', send_generation: 'first', departure_ids: ['pending'] } as const
    host.revision = 8
    if (scenario === '本人缺失' || scenario === '空间撤权') bridge.listSpaceMembers.mockImplementationOnce(async () => {
      await access.promise
      return scenario === '本人缺失' ? result([peer]) : { ...unavailable, revision: 8, reason: 'REASON_SPACE_MEMBERSHIP_REVOKED' }
    })
    else if (scenario.startsWith('绑定')) bridge.listSpaceRooms.mockImplementationOnce(async () => {
      await access.promise
      return result(scenario === '绑定移除' ? [] : [{ ...binding, frozen: scenario === '绑定冻结',
        send_generation: scenario === '绑定代次变化' ? 'changed' : binding.send_generation }])
    })
    else if (scenario === '退群待办') bridge.listSpaceDepartures.mockImplementationOnce(async () => {
      await access.promise
      return result([{ ...peer, space_id: room.space_id, departure_id: 'departure',
        rooms: [{ matrix_room_id: room.room_id, binding_id: room.binding_id, status: 'pending' as const }] }])
    })
    else bridge.listRooms.mockImplementationOnce(async () => {
      await access.promise
      if (scenario === '会话失效') return { ...unavailable, revision: 0, reason: 'stale_session' }
      const restricted: S3Room = scenario === '私聊换根' ? { ...verifiedDirect, trust: { state: 'invalidated', reason: 'key_changed' } } :
        scenario === '私聊重入' ? { ...verifiedDirect, trust: { ...verifiedDirect.trust, join_event_id: '$newPeer' } } :
        scenario === '离群' ? { ...s3Group, membership: 'left' } :
        scenario === '换代' ? { ...s3Group, join_event_id: '$newJoin' } :
        scenario === '同步成员' ? { ...s3Group, send: { ...s3Group.send, state: 'syncing_members' } } :
        scenario === '换钥' ? { ...s3Group, send: { ...s3Group.send, state: 'rotating_keys' } } :
        scenario === '逐人核验' ? { ...s3Group, send: { ...s3Group.send, state: 'pending_verification',
          pending_members: [{ mxid: peer.mxid, reason: 'key_changed' }] } } :
        { ...(space ? room : s3Group), send: frozen }
      const items = scenario === '其他房间' ? [host.room, { ...restricted, room_id: '!other' }] :
        scenario === '正常' ? [host.room] : scenario === '移除房间' ? [] : [restricted]
      return { ...result({ items, next_cursor: null }), session_generation: scenario === '旧会话' ? 41 : 42 }
    })
    bridge.listChatOperations.mockImplementationOnce(() => queue.promise)
    await poll(2000)
    const retry = screen.getByRole('button', { name: '重试发送' })
    expect(retry.matches(':enabled')).toBe(true)
    await act(async () => fireEvent.click(retry))
    expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
    await act(async () => {
      access.finish()
      await access.promise
      queue.finish({ ...result({ items: [], next_cursor: null }), revision: 9 })
    })
    const permitted = ['正常', '其他房间', '旧会话'].includes(scenario)
    expect(bridge.sendChatOperation.mock.calls.map(([input]) => input)).toEqual(permitted ? [original, original] : [original])
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  })

it.each(['直接', '重试', '取消时已发送', '队列', '时间线'])('确认撤回来自%s时立即清除原文，迟到旧页和离线不能恢复', async (source) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const receipt = pendingS3<S3Result<S3Operation>>()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  const pending = { ...queuedMessage, action: targetActions[2][1] }
  const reply = { ...currentMessage, event_id: '$other', sender_mxid: '@peer:matrix.example',
    text: '> 5', reply_to_event_id: currentMessage.event_id } as const
  host.timeline = [{ ...currentMessage, edited: true }, reply]
  if (source === '重试' || source === '取消时已发送') host.operations = [pending]
  bridge.sendChatOperation.mockImplementationOnce(() => receipt.promise)
  bridge.retryChatOperation.mockImplementationOnce(() => receipt.promise)
  bridge.cancelChatOperation.mockImplementationOnce(() => receipt.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  if (source === '直接') {
    click('撤回')
    await act(async () => click('确认撤回'))
  } else if (host.operations.length) await act(async () => click(source === '重试' ? '重试发送' : '取消发送'))
  click('编辑')
  expect(screen.getByDisplayValue(currentMessage.text)).toBeTruthy()
  const original = source === '直接' ? bridge.sendChatOperation.mock.calls[0][0] : pending
  const sent = { ...original, state: 'sent', event_id: '$redaction' } as const
  host.revision = 8
  if (source === '时间线') {
    bridge.listTimeline.mockResolvedValueOnce(result({ items: [{ ...encryptedTarget, kind: 'redacted' }, reply], next_cursor: null }))
    await poll(2000)
  } else {
    bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
    if (source === '队列') {
      host.operations = [sent]
      await poll(2000)
    } else await act(async () => receipt.finish(result(sent)))
  }
  function checkRedaction() {
    expect(screen.queryByText(currentMessage.text)).toBeNull()
    expect(screen.queryByDisplayValue(currentMessage.text)).toBeNull()
    expect(screen.queryByText('已编辑')).toBeNull()
    expect(screen.queryByText('正在编辑消息')).toBeNull()
    expect(screen.getByText('消息已撤回')).toBeTruthy()
    expect(screen.getByText(reply.text)).toBeTruthy()
    expect(screen.getAllByRole('button', { name: '回复' })).toHaveLength(1)
  }
  checkRedaction()
  await act(async () => delayed.finish({ ...result({ items: host.timeline, next_cursor: null }), revision: 7 }))
  host.operations = []
  host.revision++
  await poll(2000)
  checkRedaction()
  bridge.listTimeline.mockResolvedValueOnce({ ...unavailable, revision: host.revision })
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  checkRedaction()
})

it.each(['failed', 'sending', 'reconciling', 'cancelled', '其他房间', '旧会话', '目标不符'] as const)(
  '撤回证据为 %s 时不隐藏原文', async (state) => {
    const { host, bridge, result } = s3Fixture()
    const poll = observeS3Polling()
    host.timeline = [currentMessage]
    const pending = { ...queuedMessage, action: targetActions[2][1] }
    const sent = { ...pending, state: 'sent', event_id: '$receipt' } as const
    if (state === '目标不符') host.operations = [pending]
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText(currentMessage.text)
    host.revision++
    if (state === '目标不符') {
      bridge.retryChatOperation.mockResolvedValueOnce(result({ ...sent, action: { ...sent.action, target_event_id: '$wrong' } }))
      await act(async () => click('重试发送'))
    } else {
      if (state === '旧会话') bridge.listChatOperations.mockResolvedValueOnce({
        ...result({ items: [sent], next_cursor: null }), session_generation: 41,
      })
      else host.operations = [state === '其他房间' ? { ...sent, room_id: '!other' } : { ...pending, state }]
      await poll(2000)
    }
    expect(screen.getByText(currentMessage.text)).toBeTruthy()
    expect(screen.queryByText('消息已撤回')).toBeNull()
  })

it('同一事件的旧撤回页晚于更新的正文到达，切房后仍只隐藏原房间目标', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  host.revision = 10
  host.timeline = [currentMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
  await poll(2000)
  await act(async () => click(other.name))
  host.revision++
  await act(async () => click(s3Group.name))
  click('回复')
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '旧回复草稿' } })
  await act(async () => delayed.finish({ ...result({ items: [{ ...encryptedTarget, kind: 'redacted' as const }], next_cursor: null }),
    revision: 9 }))
  expect(screen.queryByDisplayValue('旧回复草稿')).toBeNull()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  await act(async () => click(other.name))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  await act(async () => click(s3Group.name))
  expect(screen.getByText('消息已撤回')).toBeTruthy()
})

it.each(['先见原操作', '同页先见撤回'])('不同操作共用确认事件时%s，保留正文并等待独立撤回证据', async (order) => {
  const { host, bridge } = s3Fixture()
  const poll = observeS3Polling()
  const text = { ...queuedMessage, state: 'sent', event_id: '$same' } as const
  const redact = { ...text, operation_id: 'redact', action: targetActions[2][1] }
  host.timeline = [currentMessage]
  if (order === '先见原操作') host.operations = [text]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  host.revision++
  host.operations = [redact, text]
  await poll(2000)
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.getByText('正在核对发送状态…')).toBeTruthy()
  expect(screen.getByRole('button', { name: '撤回' }).matches(':disabled')).toBe(true)
  host.revision++
  host.operations = [text, { ...redact, event_id: '$withdrawal' }]
  await poll(2000)
  expect(screen.getByText('消息已撤回')).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
})

it.each(['文本', '编辑', '回复', '确认撤回', '重试', '取消', '移除目标', '更换发送者', '时间线拒绝', '账号切换', '核心失效', '登记冻结'])(
  '重绘前%s也要复核当前会话、房间和目标', async (action) => {
    const { host, bridge, result } = s3Fixture()
    const poll = observeS3Polling()
    const timeline = ['移除目标', '更换发送者', '时间线拒绝'].includes(action)
    host.timeline = [currentMessage]
    if (action === '重试' || action === '取消') host.operations = [queuedMessage]
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText(currentMessage.text)
    const field = screen.getByRole('textbox', { name: '消息' })
    if (action === '编辑' || timeline) click('编辑')
    if (action === '回复') click('回复')
    if (action === '确认撤回') click('撤回')
    const control = action === '确认撤回' ? screen.getByRole('button', { name: '确认撤回' }) :
      action === '重试' || action === '取消' ? screen.getByRole('button', { name: `${action}发送` }) : undefined
    if (!control) fireEvent.change(field, { target: { value: '未提交的内容' } })
    const delayed = pendingS3<void>()
    host.revision++
    if (timeline) bridge.listTimeline.mockImplementationOnce(async () => {
      await delayed.promise
      if (action === '时间线拒绝') return { ...unavailable, revision: host.revision, reason: 'REASON_FORBIDDEN' }
      return result({ items: action === '移除目标' ? [] : [{ ...currentMessage, sender_mxid: '@peer:matrix.example' }], next_cursor: null })
    })
    else if (action === '账号切换' || action === '核心失效') bridge.getSnapshot.mockImplementationOnce(async () => {
      await delayed.promise
      return action === '核心失效' ? { ...ready, account, sessionGeneration: 42, localCore: 'error' } :
        { ...ready, account, sessionGeneration: 43 }
    })
    else if (action === '登记冻结') bridge.getS2Registration.mockImplementationOnce(async () => {
      await delayed.promise
      return { ok: false, reason: 'REASON_ACCOUNT_KEY_FROZEN' }
    })
    else bridge.listRooms.mockImplementationOnce(async () => {
      await delayed.promise
      const room: S3Room = action === '取消' ? { ...s3Group, join_event_id: '$newJoin' } :
        { ...s3Group, send: { ...s3Group.send, state: 'syncing_members' } }
      return result({ items: [room], next_cursor: null })
    })
    await poll(action === '登记冻结' ? 3000 : action === '账号切换' || action === '核心失效' ? 1000 : 2000)
    await act(async () => {
      delayed.finish()
      for (let turn = 0; turn < 10; turn++) await Promise.resolve()
      if (control) fireEvent.click(control)
      else fireEvent.submit(field.closest('form')!)
    })
    expect(bridge.sendChatOperation).not.toHaveBeenCalled()
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    expect(bridge.cancelChatOperation).not.toHaveBeenCalled()
  })

it.each(['临时群', '关联群', '私聊'])('新 JOIN 后%s的旧操作出现在宿主队列也只能按原 ID 核对或取消', async (kind) => {
  const { host, bridge, result, room } = s3SpaceFixture()
  const poll = observeS3Polling()
  host.room = kind === '私聊' ? verifiedDirect : kind === '临时群' ? s3Group : room
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await (kind === '关联群' ? openS3Space() : openS3Room())
  await screen.findByText(currentMessage.text)
  click('回复')
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '旧回复正文' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  host.revision++
  host.room = { ...host.room, membership: 'joined', join_event_id: '$rejoined' }
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  await poll(2000)
  expect(screen.queryByText('旧回复正文')).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.getByRole('button', { name: '回复' }).matches(':disabled')).toBe(true)
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

async function rejoinWithPendingPage(action: S3ChatAction, order: '旧页先到' | '新页先到' | '旧页未到', paged = false) {
  const fixture = s3Fixture()
  const { host, bridge, result } = fixture
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const original = { ...queuedMessage, action }
  const oldPage = result({ items: [original], next_cursor: null })
  host.timeline = [currentMessage]
  if (paged) bridge.listChatOperations.mockResolvedValueOnce(result({ items: [], next_cursor: 'last' }))
  bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  expect(bridge.listChatOperations).toHaveBeenCalledTimes(paged ? 2 : 1)
  if (paged) expect(bridge.listChatOperations.mock.calls[1][0].cursor).toBe('last')
  host.revision++
  host.room = { ...s3Group, membership: 'left' }
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  if (order === '旧页先到') await act(async () => delayed.finish(oldPage))
  host.revision++
  host.room = { ...s3Group, join_event_id: '$rejoined' }
  host.operations = [original]
  await poll(2000)
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  if (order === '新页先到') await act(async () => delayed.finish(oldPage))
  return { ...fixture, original, poll, oldPage, delayed }
}

for (const order of ['旧页先到', '新页先到'] as const) {
  it.each(targetActions)(`跨 JOIN 宿主队列${order}，%s只允许核对和原 ID 取消`, async (label, action) => {
    const { host, bridge, result, original, poll } = await rejoinWithPendingPage(action, order)
    bridge.retryChatOperation.mockResolvedValueOnce(result(original))
    const retry = screen.queryByRole('button', { name: '重试发送' })
    if (retry) await act(async () => fireEvent.click(retry))
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    expect(retry).toBeNull()
    host.revision++
    await poll(2000)
    await act(async () => click('核对发送状态'))
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    expect(screen.getByRole('button', { name: label }).matches(':disabled')).toBe(true)
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    await poll(2000)
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
    expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
    expect(screen.getByRole('button', { name: label }).matches(':enabled')).toBe(true)
    expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  })
}

it.each(['旧操作', '其他操作', '其他房间', '其他会话', '同代失效'])('跨 JOIN 宿主队列旧末页未返回，收到%s前后复核重试资格', async (scenario) => {
  const { host, bridge, result, original, poll, delayed, oldPage } = await rejoinWithPendingPage(targetActions[1][1], '旧页未到', true)
  host.revision++
  await poll(2000)
  bridge.retryChatOperation.mockResolvedValue(result({ ...original, state: 'sent', event_id: '$sent' }))
  const retry = screen.queryByRole('button', { name: '重试发送' })
  if (retry) await act(async () => fireEvent.click(retry))
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(screen.getByRole('button', { name: '取消发送' }).matches(':enabled')).toBe(true)
  await act(async () => delayed.finish(scenario === '同代失效' ? { ...unavailable, revision: 0, reason: 'stale_session' } :
    scenario === '其他会话' ? { ...oldPage, session_generation: 41 } :
    scenario === '其他房间' || scenario === '其他操作' ? { ...oldPage, ok: true, value: { items: [
      scenario === '其他房间' ? { ...original, room_id: '!other' } : { ...queuedMessage, operation_id: 'other' },
    ], next_cursor: null } } : oldPage))
  if (scenario === '同代失效') {
    expect(screen.queryByRole('textbox', { name: '消息' })).toBeNull()
    expect(screen.queryByRole('button', { name: '取消发送' })).toBeNull()
  } else if (scenario === '旧操作') {
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    expect(screen.getByText(/上次加入时的操作仍未确认/)).toBeTruthy()
  } else {
    await act(async () => click('重试发送'))
    expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
  }
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

const sentPage = Array.from({ length: 12 }, (_, index) => ({
  ...queuedMessage, operation_id: `done-${index}`, state: 'sent', event_id: `$done-${index}`,
} as const))

async function holdQueuePage(action: S3ChatAction, page: '首页' | '中页' | '末页') {
  const fixture = s3Fixture()
  const { host, bridge, result } = fixture
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const original = { ...queuedMessage, action }
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const middle = sentPage.map((item) => ({ ...item, operation_id: `middle-${item.operation_id}`,
    event_id: `$middle-${item.operation_id}` as const }))
  host.revision = 2
  host.timeline = [currentMessage]
  host.operations = [original]
  bridge.listRooms.mockImplementation(async () => result({ items: [host.room, other], next_cursor: null }))
  bridge.listChatOperations.mockImplementation(async ({ cursor, room_id }) => {
    if (room_id === other.room_id) return result({ items: [{ ...queuedMessage, room_id }], next_cursor: null })
    if (!cursor) return result({ items: sentPage, next_cursor: '12' })
    if (cursor === '12' && page !== '首页') return result({ items: middle, next_cursor: '24' })
    return result({ items: host.operations, next_cursor: null })
  })
  if (page !== '首页') bridge.listChatOperations.mockResolvedValueOnce(result({ items: sentPage, next_cursor: '12' }))
  if (page === '末页') bridge.listChatOperations.mockResolvedValueOnce(result({ items: middle, next_cursor: '24' }))
  bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  expect(bridge.listChatOperations.mock.calls.at(-1)?.[0].cursor).toBe(page === '首页' ? undefined : page === '中页' ? '12' : '24')
  async function leave() {
    host.revision++
    host.room = { ...s3Group, membership: 'left' }
    await poll(2000)
    expect(screen.queryByText(currentMessage.text)).toBeNull()
  }
  async function changeJoin() {
    host.revision++
    host.room = { ...s3Group, join_event_id: '$rejoined' }
    await poll(2000)
    expect(screen.getByText(currentMessage.text)).toBeTruthy()
  }
  const finish = (response: Awaited<typeof delayed.promise>) => act(async () => delayed.finish(response))
  return { ...fixture, poll, original, other, leave, changeJoin, finish, middle }
}

for (const page of ['首页', '中页', '末页'] as const) {
  it.each(targetActions)(`跨代队列旧${page}迟到，%s仍只核对和取消`, async (label, action) => {
    const { host, bridge, poll, result, original, finish, changeJoin, middle } = await holdQueuePage(action, page)
    const response = result(page === '末页' ? { items: [original], next_cursor: null } :
      page === '首页' ? { items: sentPage, next_cursor: '12' } : { items: middle, next_cursor: '24' })
    await changeJoin()
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    await finish(response)
    host.revision++
    await poll(2000)
    bridge.retryChatOperation.mockResolvedValue(result(original))
    const retry = screen.queryByRole('button', { name: '重试发送' })
    if (retry) await act(async () => fireEvent.click(retry))
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    expect(retry).toBeNull()
    await act(async () => click('核对发送状态'))
    expect(screen.getByRole('button', { name: label }).matches(':disabled')).toBe(true)
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    await poll(2000)
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
    expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
    expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  })
}

for (const order of ['重入前', '重入后离线'] as const) {
  it.each(['首页失败', '续页失败', '空页有游标', '重复游标', '末页过期', '完整末页'])(`跨代队列${order}收到%s，按完整性判断新操作`, async (scenario) => {
    const { host, bridge, poll, result, original, finish, leave, changeJoin } = await holdQueuePage(targetActions[1][1],
      scenario === '首页失败' ? '首页' : scenario.includes('末页') ? '末页' : '中页')
    const complete = scenario === '完整末页'
    const response = scenario.endsWith('失败') ? { ...unavailable, revision: 2 } : {
      ...result({ items: [], next_cursor: scenario === '空页有游标' ? '24' : scenario === '重复游标' ? '12' : null }),
      revision: scenario === '末页过期' ? 1 : 2,
    }
    if (order === '重入前') {
      await leave()
      if (scenario === '空页有游标') bridge.listChatOperations.mockResolvedValueOnce({ ...unavailable, revision: 2 })
      await finish(response)
    }
    await changeJoin()
    if (order === '重入后离线') {
      bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
      await poll(1000)
      await finish(response)
    }
    host.revision++
    await poll(2000)
    expect(screen.queryAllByRole('button', { name: '重试发送' })).toHaveLength(complete ? 1 : 0)
    const input = { operation_id: original.operation_id, session_generation: 42 }
    if (complete) {
      bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$sent' }))
      await act(async () => click('重试发送'))
      expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    } else {
      await act(async () => click('核对发送状态'))
      bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
      await act(async () => click('取消发送'))
      expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith(input)
      expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    }
    expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  })
}

it.each(['同代重读', '旧代已补齐', '另一房间', '本机新建', '本代完整扫描后新增'])('跨代队列中断不阻止%s的原 ID 重试', async (scenario) => {
  const { host, bridge, result, other, leave, changeJoin, finish, original, poll } = await holdQueuePage(queuedMessage.action, '中页')
  if (scenario !== '旧代已补齐' && scenario !== '同代重读') await leave()
  await finish({ ...unavailable, revision: 2 })
  if (scenario === '旧代已补齐') host.operations = []
  if (scenario === '旧代已补齐' || scenario === '同代重读') await act(async () => click('重试读取队列'))
  if (scenario === '旧代已补齐') await leave()
  host.operations = [original]
  if (scenario !== '同代重读') await changeJoin()
  let expected: S3Operation = original
  if (scenario === '另一房间') {
    await act(async () => click(other.name))
    expected = { ...original, room_id: other.room_id }
  } else if (scenario === '本机新建' || scenario === '本代完整扫描后新增') {
    host.revision++
    if (scenario === '本机新建') {
      bridge.sendChatOperation.mockImplementationOnce(async (input) => {
        expected = { ...original, operation_id: input.operation_id, action: input.action }
        host.operations.push(expected)
        return result(expected)
      })
      fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '本次新发' } })
      await act(async () => click('发送消息'))
    } else {
      expected = { ...original, operation_id: 'new' }
      host.operations.push(expected)
      await poll(2000)
    }
    expect(screen.getByRole('button', { name: '核对发送状态' })).toBeTruthy()
  }
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...expected, state: 'sent', event_id: '$new' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: expected.operation_id, session_generation: 42 })
})

it.each(['完整补查先到', '完整补查后到', '补查发现原项', '补查仍有游标', '补查属于其他会话'])(
  '跨代队列中断后原 JOIN %s，补查只覆盖已读完的范围', async (scenario) => {
    const { host, bridge, result, original, finish, leave, changeJoin } = await holdQueuePage(targetActions[1][1], '中页')
    await finish({ ...unavailable, revision: 2 })
    const recheck = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
    const response = { ...result({ items: scenario === '补查发现原项' ? [original] : [],
      next_cursor: scenario === '补查仍有游标' ? '12' : null }), session_generation: scenario === '补查属于其他会话' ? 41 : 42 }
    bridge.listChatOperations.mockImplementationOnce(() => recheck.promise)
    await act(async () => click('重试读取队列'))
    await leave()
    if (scenario === '完整补查先到') await act(async () => recheck.finish(response))
    await changeJoin()
    if (scenario !== '完整补查先到') {
      expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
      await act(async () => recheck.finish(response))
    }
    const input = { operation_id: original.operation_id, session_generation: 42 }
    if (scenario.startsWith('完整补查')) {
      bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$new' }))
      expect(screen.queryByRole('button', { name: '重试发送' })?.matches(':enabled')).toBe(true)
      await act(async () => click('重试发送'))
      expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    } else {
      host.revision++
      await act(async () => click('核对发送状态'))
      expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
      bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
      await act(async () => click('取消发送'))
      expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith(input)
      expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    }
  })

it.each(['清理前', '清理后'])('跨代队列在%s中断，清理后的完整空页不能证明恢复项属于新 JOIN', async (order) => {
  const { host, bridge, result, original, finish, poll } = await holdQueuePage(targetActions[2][1], '中页')
  bridge.clearRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.revision++
    host.timeline = []
    host.operations = []
    return result({ room_id, boundary_event_id: currentMessage.event_id })
  })
  bridge.restoreRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage]
    host.operations = [original]
    return result({ room_id, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  if (order === '清理前') await finish({ ...unavailable, revision: 2 })
  click('清理本机历史')
  await act(async () => click('确认清理'))
  if (order === '清理后') await finish({ ...unavailable, revision: 2 })
  await poll(2000)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  host.revision++
  host.room = { ...s3Group, join_event_id: '$new' }
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  await act(async () => click('恢复本机历史'))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  await act(async () => click('核对发送状态'))
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it.each(['首页', '中页', '末页'] as const)('跨代队列新 JOIN 完整扫描后旧%s才返回，旧游标不再读取新操作', async (page) => {
  const { host, bridge, result, finish, changeJoin, poll, middle } = await holdQueuePage(queuedMessage.action, page)
  host.operations = []
  await changeJoin()
  const requests = bridge.listChatOperations.mock.calls.length
  host.revision++
  const added = { ...queuedMessage, operation_id: 'added-after-scan' }
  host.operations = [added]
  await finish(result(page === '末页' ? { items: [], next_cursor: null } :
    page === '首页' ? { items: sentPage, next_cursor: '12' } : { items: middle, next_cursor: '24' }))
  expect(bridge.listChatOperations).toHaveBeenCalledTimes(requests)
  host.revision++
  await poll(2000)
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...added, state: 'sent', event_id: '$new' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: added.operation_id })
})

it.each(['新增先到', '末页先到', '原项已在队列', '同修订', '旧修订'])('跨代队列旧末页与完整新扫描交叉，%s时核实首次可见的修订', async (order) => {
  const { host, bridge, result, original, finish, changeJoin, poll } = await holdQueuePage(targetActions[1][1], '末页')
  if (order !== '原项已在队列') host.operations = []
  await changeJoin()
  const completed = host.revision
  host.revision++
  host.operations = [original]
  const response = result({ items: [original], next_cursor: null })
  if (order === '新增先到') {
    host.revision++
    await poll(2000)
  }
  await finish({ ...response, revision: order === '同修订' ? completed : order === '旧修订' ? completed - 1 : response.revision })
  host.revision++
  await poll(2000)
  const input = { session_generation: 42, operation_id: original.operation_id }
  if (order.endsWith('先到')) {
    bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$reply' }))
    await act(async () => click('重试发送'))
    expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith(input)
  } else {
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  }
})

it.each(['清理后新增', '清理回执先到', '清理回执迟到', '恢复未返回', '尚未解密', '已解密后新增'])('跨代队列清理前中断，%s时只按已证明的可见范围放行', async (scenario) => {
  const { host, bridge, result, original, finish, poll } = await holdQueuePage(queuedMessage.action, '中页')
  await finish({ ...unavailable, revision: 2 })
  const clearance = pendingS3<void>()
  bridge.clearRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.revision++
    host.timeline = []
    host.operations = []
    const response = result({ room_id, boundary_event_id: currentMessage.event_id })
    if (scenario === '清理回执迟到') await clearance.promise
    return response
  })
  click('清理本机历史')
  await act(async () => click('确认清理'))
  if (scenario.startsWith('清理回执')) {
    const requests = bridge.listChatOperations.mock.calls.length
    host.revision++
    await poll(2000)
    expect(bridge.listChatOperations.mock.calls.length).toBeGreaterThan(requests)
    await act(async () => clearance.finish())
  }
  host.revision++
  host.room = { ...s3Group, join_event_id: '$new' }
  await poll(2000)
  const receipt = pendingS3<void>()
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => {
    if (scenario === '恢复未返回') await receipt.promise
    host.revision++
    return result({ room_id, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  if (scenario === '尚未解密') {
    bridge.restoreRoomHistory.mockResolvedValueOnce(result({ room_id: s3Group.room_id, key_recovery: 'missing_recovery_key',
      ciphertext_status: 'present_undecryptable', next_cursor: 'next' }))
    await act(async () => click('恢复本机历史'))
    await poll(2000)
  } else if (scenario === '恢复未返回' || scenario === '已解密后新增') await act(async () => click('恢复本机历史'))
  host.revision++
  host.operations = [original]
  if (scenario === '尚未解密') await act(async () => click('继续恢复'))
  else if (scenario.startsWith('清理回执')) await act(async () => click('恢复本机历史'))
  else await poll(2000)
  const input = { session_generation: 42, operation_id: original.operation_id }
  if (scenario.endsWith('新增')) {
    bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$new' }))
    await act(async () => click('重试发送'))
    expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith(input)
  } else {
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    await act(async () => receipt.finish())
    await act(async () => click('核对发送状态'))
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  }
})

it('跨 JOIN 宿主队列旧页不能抢占本次加入后新建的操作', async () => {
  const { host, bridge, result, delayed, oldPage } = await rejoinWithPendingPage(targetActions[0][1], '旧页未到')
  bridge.sendChatOperation.mockImplementationOnce(async (input) => {
    const failed = { ...input, state: 'failed', reason: 'REASON_UNAVAILABLE' } as const
    host.operations.push(failed)
    return result(failed)
  })
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '本次加入后新发' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$new' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
  await act(async () => delayed.finish(oldPage))
  expect(screen.getByText(/上次加入时的操作仍未确认/)).toBeTruthy()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(screen.queryByText('本次加入后新发')).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(original.operation_id).not.toBe(queuedMessage.operation_id)
})

it.each(['取消', '本人回显'])('跨 JOIN 宿主队列的文本先收到%s，迟到的失败页不能再开放操作', async (source) => {
  const { host, bridge, result, original, poll, delayed, oldPage } = await rejoinWithPendingPage(queuedMessage.action, '旧页未到')
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  host.revision++
  if (source === '取消') {
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
  } else {
    host.timeline = [{ ...currentMessage, event_id: '$sent', operation_id: original.operation_id, text: '已确认的文本' }]
    await poll(2000)
    expect(screen.getByText('已确认的文本')).toBeTruthy()
    expect(bridge.cancelChatOperation).not.toHaveBeenCalled()
  }
  await act(async () => delayed.finish(oldPage))
  await poll(2000)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it('跨 JOIN 宿主队列返回前已点击重试，换代后旧回调不能提交', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('暂无消息')
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '仍在核对的文本' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  const oldPage = result({ items: [], next_cursor: null })
  bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  await poll(2000)
  const retry = screen.getByRole('button', { name: '重试发送' })
  expect(retry.matches(':enabled')).toBe(true)
  await act(async () => fireEvent.click(retry))
  host.revision++
  host.room = { ...s3Group, join_event_id: '$new' }
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  await poll(2000)
  await act(async () => delayed.finish(oldPage))
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
})

it.each(['恢复前', '恢复后'])('跨 JOIN 宿主队列旧页在%s到达，清理恢复不能重试旧回复', async (order) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const reply = { ...queuedMessage, action: targetActions[1][1] }
  const oldPage = result({ items: [reply], next_cursor: null })
  host.timeline = [currentMessage]
  bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  bridge.clearRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.revision++
    host.timeline = []
    return result({ room_id, boundary_event_id: currentMessage.event_id })
  })
  bridge.restoreRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage]
    host.operations = [reply]
    return result({ room_id, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('清理本机历史')
  await act(async () => click('确认清理'))
  host.revision++
  host.room = { ...s3Group, join_event_id: '$second' }
  await poll(2000)
  if (order === '恢复前') await act(async () => delayed.finish(oldPage))
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  await act(async () => click('恢复本机历史'))
  if (order === '恢复后') await act(async () => delayed.finish(oldPage))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryAllByRole('button', { name: '重试发送' })).toHaveLength(0)
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...reply, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: reply.operation_id, session_generation: 42 })
})

it('同一 JOIN 的旧失败页不覆盖新对账，更新的失败仍可重试', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const reply = { ...queuedMessage, action: targetActions[1][1] }
  const oldPage = result({ items: [reply], next_cursor: null })
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  host.timeline = [currentMessage]
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  await act(async () => click(other.name))
  host.revision++
  host.operations = [{ ...reply, state: 'reconciling' }]
  await act(async () => click(s3Group.name))
  await act(async () => delayed.finish(oldPage))
  host.operations = [reply]
  await poll(2000)
  expect(screen.getByText('正在核对发送状态…')).toBeTruthy()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  host.revision++
  await poll(2000)
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...reply, state: 'sent', event_id: '$reply' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: reply.operation_id, session_generation: 42 })
})

it.each(['直接确认', '时间线同步'])('原消息撤回经%s后，失败回复仍能按原 ID 核对和取消', async (source) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const reply = { ...queuedMessage, action: targetActions[1][1] }
  host.timeline = [currentMessage]
  host.operations = [reply]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('回复发送未确认')
  host.revision++
  if (source === '直接确认') {
    bridge.sendChatOperation.mockImplementationOnce(async (input) => result({ ...input, state: 'sent', event_id: '$withdrawal' }))
    click('撤回')
    await act(async () => click('确认撤回'))
  } else {
    host.timeline = [{ ...encryptedTarget, kind: 'redacted' }]
    await poll(2000)
  }
  function checkPending() {
    expect(screen.getByText('消息已撤回')).toBeTruthy()
    expect(screen.queryByText(/当前可读正文|原回复|回复发送未确认|已取消发送/)).toBeNull()
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    expect(screen.queryByRole('button', { name: '核对发送状态' })?.matches(':enabled')).toBe(true)
    expect(screen.queryByRole('button', { name: '取消发送' })?.matches(':enabled')).toBe(true)
  }
  checkPending()
  host.timeline = [currentMessage]
  host.revision++
  await poll(2000)
  await act(async () => click('核对发送状态'))
  checkPending()
  bridge.cancelChatOperation.mockResolvedValueOnce({ ...unavailable, revision: host.revision })
    .mockResolvedValueOnce(result({ ...reply, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  checkPending()
  host.room = { ...s3Group, join_event_id: '$rejoined' }
  host.revision++
  await poll(2000)
  checkPending()
  await act(async () => click('取消发送'))
  await poll(2000)
  const input = { operation_id: reply.operation_id, session_generation: 42 }
  expect(bridge.cancelChatOperation.mock.calls).toEqual([[input], [input]])
  expect(screen.getByText('已取消发送。')).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(source === '直接确认' ? 1 : 0)
})

it.each(['本人回显', '已发回执', '已取消', '未受理'])('原消息撤回后丢回包的回复离线核对，收到%s才移除原操作', async (source) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '回复' }))
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '未确认的旧回复' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  const own = { ...currentMessage, event_id: '$own', operation_id: original.operation_id, text: '> 5',
    reply_to_event_id: currentMessage.event_id } as const
  host.revision++
  host.timeline = [{ ...encryptedTarget, kind: 'redacted' }, { ...own, event_id: '$other', sender_mxid: '@peer:matrix.example' }]
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
  await poll(1000)
  await poll(2000)
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.queryByText(/当前可读正文|未确认的旧回复|回复发送未确认/)).toBeNull()
  expect(screen.queryByRole('button', { name: '核对发送状态' })?.matches(':enabled')).toBe(true)
  host.revision++
  if (source === '本人回显') {
    host.timeline = [own, currentMessage]
    bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
    await poll(1000)
    expect(screen.getByText(own.text)).toBeTruthy()
    expect(screen.queryByText(currentMessage.text)).toBeNull()
  } else if (source === '未受理') {
    bridge.cancelChatOperation.mockResolvedValueOnce({ ...unavailable, revision: host.revision, reason: 'REASON_NOT_FOUND' })
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: original.operation_id, session_generation: 42 })
  } else {
    const terminal: S3Operation = source === '已发回执' ? { ...original, state: 'sent', event_id: '$sent' } : { ...original, state: 'cancelled' }
    bridge.listChatOperations.mockResolvedValueOnce(result({ items: [], next_cursor: 'last' }))
      .mockResolvedValueOnce(result({ items: [terminal], next_cursor: null }))
    await act(async () => click('核对发送状态'))
    expect(bridge.listChatOperations.mock.calls.at(-1)?.[0].cursor).toBe('last')
  }
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  await poll(2000)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(screen.queryByText('已取消发送。')).toBeNull()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

function expectRedactedQueue(count: number) {
  expect(screen.queryByText(/当前可读正文|原回复|原编辑|已编辑|未确认操作正文|撤回发送|回复发送/)).toBeNull()
  expect(screen.queryByDisplayValue(/当前可读正文|原编辑|未确认操作正文/)).toBeNull()
  expect(screen.queryByRole('button', { name: /^(回复|编辑|撤回|重试发送|排队重试)$/ })).toBeNull()
  expect(screen.queryAllByRole('button', { name: '核对发送状态' })).toHaveLength(count)
  const controls = screen.queryAllByRole('button', { name: '取消发送' })
  expect(controls).toHaveLength(count)
  for (const control of controls) expect(control.matches(':enabled')).toBe(true)
}

it.each(['failed', 'sending', 'reconciling'] as const)('异端撤回后本机 %s 撤回跨重入仍能核对和取消', async (state) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const pending = { ...queuedMessage, state, action: targetActions[2][1] }
  host.timeline = [{ ...currentMessage, edited: true }]
  host.operations = [pending]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '取消发送' })
  click('编辑')
  expect(screen.getByDisplayValue(currentMessage.text)).toBeTruthy()
  host.revision++
  host.timeline = [{ ...encryptedTarget, kind: 'redacted', operation_id: 'original-text' }]
  await poll(2000)
  expect(screen.getByText('消息已撤回')).toBeTruthy()
  expectRedactedQueue(1)
  await act(async () => click('核对发送状态'))
  host.room = { ...s3Group, join_event_id: '$rejoined' }
  host.timeline = [currentMessage]
  host.revision++
  await poll(2000)
  bridge.cancelChatOperation.mockResolvedValueOnce({ ...unavailable, revision: host.revision, reason: 'REASON_NOT_FOUND' })
    .mockResolvedValueOnce(result({ ...pending, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(screen.queryByText('已取消发送。')).toBeNull()
  expectRedactedQueue(1)
  await act(async () => click('取消发送'))
  await poll(2000)
  const input = { session_generation: 42, operation_id: pending.operation_id }
  expect(bridge.cancelChatOperation.mock.calls).toEqual([[input], [input]])
  expect(screen.getByText('已取消发送。')).toBeTruthy()
  expectRedactedQueue(0)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it.each(['时间线先到', '队列先到', '另一撤回先确认', '另一撤回后确认', '另一撤回本人回显'])(
  '异端撤回同目标多个操作，%s只关闭已确认 ID，旧编辑不重现', async (order) => {
    const { host, bridge, result } = s3Fixture()
    const poll = observeS3Polling()
    const reply = { ...queuedMessage, operation_id: 'reply', action: targetActions[1][1] }
    const pending = { ...queuedMessage, operation_id: 'withdraw', action: targetActions[2][1] }
    const edit = { ...queuedMessage, operation_id: 'edit', action: targetActions[0][1] }
    const confirmed = { ...pending, operation_id: 'other-withdraw', state: 'sent', event_id: '$other-withdraw' } as const
    const old = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
    const page = result({ items: [reply, pending, edit], next_cursor: null })
    host.timeline = [currentMessage]
    host.operations = [reply, pending, edit]
    if (order === '时间线先到') bridge.listChatOperations.mockImplementationOnce(() => old.promise)
    if (order === '另一撤回先确认') host.operations.unshift(confirmed)
    if (order === '另一撤回后确认') host.operations.push(confirmed)
    if (order === '另一撤回本人回显') host.operations.push({ ...pending, operation_id: confirmed.operation_id })
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByRole('list', { name: '聊天消息' })
    host.revision++
    if (order === '另一撤回本人回显') {
      host.timeline = [{ ...encryptedTarget, event_id: confirmed.event_id, operation_id: confirmed.operation_id }, currentMessage]
    } else if (order.startsWith('时间线') || order === '队列先到') {
      host.timeline = [{ ...encryptedTarget, kind: 'redacted' }]
    }
    await poll(2000)
    if (order === '时间线先到') await act(async () => old.finish(page))
    expect(screen.getByText('消息已撤回')).toBeTruthy()
    expectRedactedQueue(2)
    host.revision++
    host.room = { ...s3Group, join_event_id: '$again' }
    host.timeline = [currentMessage]
    host.operations = [edit, reply, pending, { ...pending, operation_id: confirmed.operation_id }]
    if (order === '时间线先到' || order === '队列先到') host.operations.pop()
    await poll(2000)
    expectRedactedQueue(2)
    host.operations = [edit, reply, { ...pending, state: 'sent', event_id: '$withdraw' }]
    await poll(2000)
    expectRedactedQueue(1)
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...reply, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: reply.operation_id })
    expectRedactedQueue(0)
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  })

it.each(['未受理', '取消失败', '确认已发', '本人回显', '清理恢复'])('异端撤回时本机撤回丢回包，%s只处理原 ID', async (outcome) => {
  const { host, bridge, result, original, poll } = await loseTargetOperation('撤回')
  host.revision++
  host.timeline = [{ ...encryptedTarget, kind: 'redacted' }]
  await poll(2000)
  expectRedactedQueue(1)
  const pending = { ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' } as const
  const sent = { ...original, state: 'sent', event_id: '$accepted' } as const
  if (outcome === '清理恢复') {
    host.operations = [pending]
    await poll(2000)
    bridge.clearRoomHistory.mockImplementationOnce(async ({ room_id }) => {
      host.revision++
      host.timeline = []
      host.operations = []
      return result({ room_id, boundary_event_id: currentMessage.event_id })
    })
    click('清理本机历史')
    await act(async () => click('确认清理'))
    expectRedactedQueue(0)
    host.operations = [pending]
    await act(async () => click('恢复本机历史'))
    expectRedactedQueue(1)
  }
  if (outcome === '本人回显') {
    host.timeline = [{ ...encryptedTarget, operation_id: original.operation_id, event_id: sent.event_id }, currentMessage]
    await poll(2000)
    expect(bridge.cancelChatOperation).not.toHaveBeenCalled()
  } else {
    bridge.getSnapshot.mockResolvedValue(offlineSnapshot)
    await poll(1000)
    if (outcome === '取消失败') {
      bridge.cancelChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
      await act(async () => click('取消发送'))
      expectRedactedQueue(1)
    }
    bridge.cancelChatOperation.mockResolvedValueOnce(outcome === '未受理' ?
      { ...unavailable, reason: 'REASON_NOT_FOUND', revision: host.revision } :
      result(outcome === '确认已发' ? sent : { ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenLastCalledWith({ session_generation: 42, operation_id: original.operation_id })
    expect(screen.queryAllByText('已取消发送。')).toHaveLength(outcome === '取消失败' || outcome === '清理恢复' ? 1 : 0)
  }
  host.operations = [pending]
  host.revision++
  await poll(2000)
  expectRedactedQueue(0)
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it.each(['本人回显', '宿主已发', '宿主已取消'])('异端撤回后取消未决撤回，%s优先于迟到的相反回执', async (outcome) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const receipt = pendingS3<S3Result<S3Operation>>()
  const pending = { ...queuedMessage, action: targetActions[2][1] }
  const sent = { ...pending, state: 'sent', event_id: '$sent' } as const
  const cancelled = { ...pending, state: 'cancelled' } as const
  host.timeline = [{ ...encryptedTarget, kind: 'redacted' }]
  host.operations = [pending]
  bridge.cancelChatOperation.mockImplementationOnce(() => receipt.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('消息已撤回')
  expectRedactedQueue(1)
  await act(async () => click('取消发送'))
  const late = result(outcome === '宿主已取消' ? sent : cancelled)
  host.revision++
  if (outcome === '本人回显') host.timeline.push({ ...encryptedTarget, event_id: sent.event_id, operation_id: pending.operation_id })
  else host.operations = [outcome === '宿主已取消' ? cancelled : sent]
  await poll(2000)
  expectRedactedQueue(0)
  await act(async () => receipt.finish(late))
  expectRedactedQueue(0)
  expect(screen.queryByText(/可在时间线上撤回/)).toBeNull()
  expect(screen.queryAllByText('撤回已由服务确认。')).toHaveLength(outcome === '宿主已取消' ? 0 : 1)
  expect(screen.queryAllByText('已取消发送。')).toHaveLength(outcome === '宿主已取消' ? 1 : 0)
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: pending.operation_id })
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

for (const [label, action] of targetActions.slice(1)) {
  it.each(['已发', '已取消'])(`异端撤回后取消${label}先丢包，收到原操作%s才清除错误`, async (outcome) => {
    const { host, bridge } = s3Fixture()
    const poll = observeS3Polling()
    const pending = { ...queuedMessage, action }
    const other = { ...pending, operation_id: 'other' }
    host.timeline = [{ ...encryptedTarget, kind: 'redacted' }]
    host.operations = [pending]
    bridge.cancelChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息已撤回')
    await act(async () => click('取消发送'))
    host.revision++
    host.operations = [pending, { ...other, state: 'sent', event_id: '$other' }]
    await poll(2000)
    expectRedactedQueue(1)
    expect(screen.getByText('聊天操作暂未确认，请刷新后重试。')).toBeTruthy()
    host.revision++
    host.operations = [outcome === '已发' ? { ...pending, state: 'sent', event_id: '$sent' } :
      { ...pending, state: 'cancelled' }]
    await poll(2000)
    expectRedactedQueue(0)
    expect(screen.queryByText('聊天操作暂未确认，请刷新后重试。')).toBeNull()
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: pending.operation_id })
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  })

  it.each(['已发', '已取消', '其他操作已发'])(`异端撤回后取消${label}丢回包，按原 ID 区分%s`, async (outcome) => {
    const { host, bridge, result } = s3Fixture()
    const poll = observeS3Polling()
    const receipt = pendingS3<void>()
    const pending = { room_id: s3Group.room_id, operation_id: 'pending', action,
      state: outcome === '已发' ? 'sending' as const : 'reconciling' as const }
    host.timeline = [{ ...encryptedTarget, kind: 'redacted' }]
    host.operations = [pending]
    bridge.cancelChatOperation.mockImplementationOnce(async () => {
      await receipt.promise
      if (outcome === '已取消') return { ...unavailable, reason: 'REASON_NOT_FOUND' }
      throw new Error('lost IPC reply')
    })
    render(<App bridge={bridge} />)
    await openS3Room()
    await screen.findByText('消息已撤回')
    expectRedactedQueue(1)
    await act(async () => click('取消发送'))
    host.revision++
    const sent = { ...pending, state: 'sent', event_id: '$sent' } as const
    host.operations = outcome === '其他操作已发' ? [pending, { ...sent, operation_id: 'other' }] :
      [outcome === '已发' ? sent : { ...pending, state: 'cancelled' }]
    await poll(2000)
    await act(async () => receipt.finish())
    const input = { session_generation: 42, operation_id: pending.operation_id }
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    if (outcome === '其他操作已发') {
      expectRedactedQueue(1)
      expect(screen.getByText('聊天操作暂未确认，请刷新后重试。')).toBeTruthy()
      bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...pending, state: 'cancelled' }))
      await act(async () => click('取消发送'))
      expect(bridge.cancelChatOperation).toHaveBeenLastCalledWith(input)
    }
    expectRedactedQueue(0)
    expect(screen.queryByText(/聊天操作暂未确认|该项目已不存在/)).toBeNull()
    const confirmed = label === '撤回' ? '撤回已由服务确认。' : '消息已由服务确认，可在时间线上撤回。'
    expect(screen.getByText(outcome === '已发' ? confirmed : '已取消发送。')).toBeTruthy()
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
    expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  })
}

it.each(['原加入', '对方重新加入', '重新邀请'])('私聊本人 JOIN 未变，%s时按双方确认的事件隔离未决操作', async (scenario) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.room = verifiedDirect
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('回复')
  const field = screen.getByRole('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '上次加入的回复' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  click('编辑')
  fireEvent.change(field, { target: { value: '上次加入的编辑' } })
  host.revision++
  host.room = { ...verifiedDirect, trust: { state: 'invalidated', reason: 'key_changed' } }
  await poll(2000)
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':disabled')).toBe(true)
  host.revision++
  host.room = { ...verifiedDirect, trust: { ...verifiedDirect.trust,
    invite_event_id: scenario === '重新邀请' ? '$newInvite' : verifiedDirect.trust.invite_event_id,
    join_event_id: scenario === '对方重新加入' ? '$newJoin' : verifiedDirect.trust.join_event_id } }
  await poll(2000)
  if (scenario === '原加入') {
    expect(screen.getByDisplayValue('上次加入的编辑')).toBeTruthy()
    bridge.sendChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$confirmed' }))
    await act(async () => click('重试发送'))
    expect(bridge.sendChatOperation.mock.calls).toEqual([[original], [original]])
  } else {
    expect(screen.queryByDisplayValue('上次加入的编辑')).toBeNull()
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    expect(screen.getByRole('button', { name: '回复' }).matches(':disabled')).toBe(true)
    bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
    expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  }
  expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it.each(['本地核心异常', '设备冻结', '会话失效', '关联群已移除', '关联群绑定冻结', '私聊换根', '原操作回显', '授权不变'])(
  '队列先释放，同轮%s时按最新证据处理原 ID 重试', async (reason) => {
    const { host, result, bridge, binding } = s3SpaceFixture()
    const space = reason.startsWith('关联群')
    if (!space) host.room = reason === '私聊换根' ? verifiedDirect : s3Group
    const poll = observeS3Polling()
    const queue = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
    const room = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const bindings = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceRooms']>>>()
    const timeline = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    const registration = pendingS3<S2Result<S2Registration>>()
    const snapshot = pendingS3<Awaited<ReturnType<typeof bridge.getSnapshot>>>()
    bridge.sendChatOperation.mockRejectedValue(new Error('lost IPC reply'))
    render(<App bridge={bridge} />)
    await (space ? openS3Space() : openS3Room())
    await screen.findByText('暂无消息')
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '等待核对' } })
    await act(async () => click('发送消息'))
    const original = bridge.sendChatOperation.mock.calls[0][0]
    if (reason === '本地核心异常') {
      bridge.getSnapshot.mockImplementationOnce(() => snapshot.promise)
      await poll(1000)
    } else if (reason === '设备冻结') {
      bridge.getS2Registration.mockImplementationOnce(() => registration.promise)
      await poll(3000)
    } else if (reason === '原操作回显') bridge.listTimeline.mockImplementationOnce(() => timeline.promise)
    else if (reason === '关联群绑定冻结') bridge.listSpaceRooms.mockImplementationOnce(() => bindings.promise)
    else bridge.listRooms.mockImplementationOnce(() => room.promise)
    bridge.listChatOperations.mockImplementationOnce(() => queue.promise)
    await poll(2000)
    expect(screen.getByRole('button', { name: '重试发送' }).matches(':enabled')).toBe(true)
    await act(async () => click('重试发送'))
    expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
    host.revision = 8
    await act(async () => {
      queue.finish({ ...result({ items: [], next_cursor: null }), revision: 9 })
      if (reason === '本地核心异常') snapshot.finish({ ...ready, account, sessionGeneration: 42, localCore: 'error' })
      else if (reason === '设备冻结') registration.finish({ ok: false, reason: 'REASON_ACCOUNT_KEY_FROZEN' })
      else if (reason === '原操作回显') timeline.finish(result({ items: [{ ...currentMessage, operation_id: original.operation_id }], next_cursor: null }))
      else if (reason === '关联群绑定冻结') bindings.finish(result([{ ...binding, frozen: true }]))
      else if (reason === '授权不变') room.finish(result({ items: [host.room], next_cursor: null }))
      else room.finish(reason === '会话失效' ? { ...unavailable, reason: 'stale_session', revision: 0 } :
        result({ items: reason === '关联群已移除' ? [] : [{ ...verifiedDirect, trust: { state: 'invalidated' as const, reason: 'key_changed' as const } }],
          next_cursor: null }))
    })
    expect(bridge.sendChatOperation.mock.calls).toEqual(reason === '授权不变' ? [[original], [original]] : [[original]])
    expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  })

it.each(['核对', '取消', '目标不可解密'])('新 JOIN 后原文本或回复未决，%s时只处理原 ID', async (mode) => {
  const { host, result, bridge } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  if (mode === '目标不可解密') click('回复')
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '先前未确认的内容' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  host.revision++
  host.room = { ...s3Group, join_event_id: '$newJoin' }
  host.timeline = [encryptedTarget]
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  expect(screen.queryByText('先前未确认的内容')).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  if (mode === '核对') {
    host.operations = [{ ...original, state: 'sent', event_id: '$done' }]
    await act(async () => click('核对发送状态'))
    expect(bridge.cancelChatOperation).not.toHaveBeenCalled()
  } else {
    bridge.cancelChatOperation.mockResolvedValueOnce({ ...unavailable, revision: host.revision, reason: 'REASON_NOT_FOUND' })
    await act(async () => click('取消发送'))
    expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
    expect(screen.queryByText('已取消发送。')).toBeNull()
  }
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

it.each(['房间消失', '成员撤权', '房间冻结', '原操作回显', '其他房间'])('队列返回后仍在处理分页时收到%s，桥接调用前按已到达的证据判定', async (scenario) => {
  const { host, bridge, result, peer, room } = s3SpaceFixture()
  const poll = observeS3Polling()
  const queue = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const access = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  const members = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceMembers']>>>()
  const timeline = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  bridge.sendChatOperation.mockRejectedValue(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Space()
  await screen.findByText('暂无消息')
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '等待读完队列' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  if (scenario === '成员撤权') bridge.listSpaceMembers.mockImplementationOnce(() => members.promise)
  else if (scenario === '原操作回显') bridge.listTimeline.mockImplementationOnce(() => timeline.promise)
  else bridge.listRooms.mockImplementationOnce(() => access.promise)
  bridge.listChatOperations.mockImplementationOnce(() => queue.promise)
  await poll(2000)
  await act(async () => click('重试发送'))
  const frozen: S3Room = { ...room, send: { ...room.send, state: 'frozen', departure_ids: ['pending'] } }
  const items = scenario === '其他房间' ? [room, { ...frozen, room_id: '!other' }] : scenario === '房间消失' ? [] : [frozen]
  host.revision = 8
  await act(async () => {
    queue.finish({ ...result({ items: [], next_cursor: null }), revision: 9 })
    await queue.promise
    await Promise.resolve()
    expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
    if (scenario === '成员撤权') members.finish(result([peer]))
    else if (scenario === '原操作回显') timeline.finish(result({ items: [{ ...currentMessage, operation_id: original.operation_id }], next_cursor: null }))
    else access.finish(result({ items, next_cursor: null }))
  })
  expect(bridge.sendChatOperation.mock.calls).toEqual(scenario === '其他房间' ? [[original], [original]] : [[original]])
})

it.each(['本人回显', '他人同 ID', '原撤回被取消', '末页失败'])('时间线与队列交叉确认撤回时只采信同房间的有效证据，%s', async (scenario) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click('撤回')
  await act(async () => click('确认撤回'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  host.revision++
  if (scenario === '末页失败') {
    bridge.listChatOperations.mockResolvedValueOnce(result({ items: [{ ...original, state: 'sent', event_id: '$receipt' }], next_cursor: 'last' }))
      .mockResolvedValueOnce({ ...unavailable, revision: host.revision })
  } else if (scenario === '原撤回被取消') host.operations = [{ ...original, state: 'cancelled' }]
  else host.timeline = [{ ...encryptedTarget, event_id: '$receipt', operation_id: original.operation_id,
    sender_mxid: scenario === '本人回显' ? account.mxid : '@peer:matrix.example' }, currentMessage]
  await poll(2000)
  const confirmed = scenario === '本人回显' || scenario === '末页失败'
  expect(screen.queryAllByText('消息已撤回')).toHaveLength(confirmed ? 1 : 0)
  expect(screen.queryAllByText(currentMessage.text)).toHaveLength(confirmed ? 0 : 1)
  expect(screen.queryAllByRole('button', { name: '重试发送' })).toHaveLength(scenario === '他人同 ID' ? 1 : 0)
})

it.each(['匹配', '事件不同', '未确认', '已取消'])('宿主撤回先收到本人回显，再收到%s的队列记录', async (scenario) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const echo = { ...encryptedTarget, event_id: '$receipt', operation_id: 'remote-redact' } as const
  const operation = { room_id: s3Group.room_id, operation_id: echo.operation_id, action: targetActions[2][1] }
  host.timeline = [echo, currentMessage]
  if (scenario === '已取消') host.operations = [{ ...operation, state: 'cancelled' }]
  else bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  expect(await screen.findByText(currentMessage.text)).toBeTruthy()
  host.revision++
  host.operations = [scenario === '未确认' ? { ...operation, state: 'reconciling' } :
    { ...operation, state: 'sent', event_id: scenario === '事件不同' ? '$other' : echo.event_id }]
  if (scenario === '已取消') await poll(2000)
  else await act(async () => delayed.finish(result({ items: host.operations, next_cursor: null })))
  await poll(2000)
  expect(screen.queryAllByText(currentMessage.text)).toHaveLength(scenario === '匹配' ? 0 : 1)
  expect(screen.queryAllByText('消息已撤回')).toHaveLength(scenario === '匹配' ? 1 : 0)
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
})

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

it.each(targetActions)('新 JOIN 后丢回包的%s保留原 ID 取消入口，终态后才解锁', async (label) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click(label)
  if (label === '撤回') await act(async () => click('确认撤回'))
  else {
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '离开前的正文' } })
    await act(async () => click('发送消息'))
  }
  const original = bridge.sendChatOperation.mock.calls[0][0]
  host.revision++
  host.room = { ...s3Group, membership: 'left' }
  await poll(2000)
  expect(screen.queryByText(currentMessage.text)).toBeNull()
  host.revision++
  host.room = { ...s3Group, join_event_id: '$rejoined' }
  await poll(2000)
  await poll(2000)
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryByText('离开前的正文')).toBeNull()
  expect(screen.queryByDisplayValue('离开前的正文')).toBeNull()
  expect(screen.getByRole('button', { name: label }).matches(':disabled')).toBe(true)
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  bridge.cancelChatOperation.mockResolvedValueOnce({ ...unavailable, revision: host.revision })
    .mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(screen.getByRole('button', { name: label }).matches(':disabled')).toBe(true)
  await act(async () => click('取消发送'))
  const input = { operation_id: original.operation_id, session_generation: 42 }
  expect(bridge.cancelChatOperation.mock.calls).toEqual([[input], [input]])
  expect(screen.getByRole('button', { name: label }).matches(':enabled')).toBe(true)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it.each(targetActions)('宿主已有%s，恢复时队列延迟、失败和空页均不能换 ID', async (label, action) => {
  const { host, bridge, result } = s3Fixture()
  const pending = { room_id: s3Group.room_id, operation_id: 'host', state: 'reconciling', action } as const
  const last = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  host.operations = [pending]
  host.timeline = [encryptedTarget]
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage]
    return result({ room_id, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('消息暂无法解密')
  bridge.listChatOperations.mockImplementationOnce(async () => result({ items: [], next_cursor: 'last' }))
    .mockImplementationOnce(() => last.promise)
  await act(async () => click('恢复本机历史'))
  const button = screen.getByRole('button', { name: label })
  const during = button.matches(':disabled')
  await act(async () => last.finish({ ...unavailable, revision: host.revision }))
  const failed = button.matches(':disabled')
  host.operations = []
  await act(async () => click('重试读取队列'))
  fireEvent.click(button)
  if (label === '撤回') {
    const confirm = screen.queryByRole('button', { name: '确认撤回' })
    if (confirm) await act(async () => fireEvent.click(confirm))
  } else {
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '重复操作' } })
    if (screen.queryByText(label === '编辑' ? '正在编辑消息' : '正在回复消息')) await act(async () => click('发送消息'))
  }
  expect([during, failed, button.matches(':disabled'), bridge.sendChatOperation.mock.calls.length]).toEqual([true, true, true, 0])
  expect(screen.getByRole('button', { name: label === '编辑' ? '回复' : '编辑' }).matches(':enabled')).toBe(true)
})

it('宿主已有撤回在确认框打开后出现，旧确认框不能再提交', async () => {
  const { host, bridge } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '撤回' }))
  const confirm = screen.getByRole('button', { name: '确认撤回' })
  host.operations = [{ room_id: s3Group.room_id, operation_id: 'host', state: 'reconciling', action: targetActions[2][1] }]
  host.revision++
  await poll(2000)
  await act(async () => fireEvent.click(confirm))
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('dialog', { name: '撤回消息' })).toBeNull()
})

it('宿主撤回已发出但时间线未更新时，旧确认框不能发起第二次撤回', async () => {
  const { host, bridge } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '撤回' }))
  const confirm = screen.getByRole('button', { name: '确认撤回' })
  host.revision++
  host.operations = [{ room_id: s3Group.room_id, operation_id: 'withdrawn', state: 'sent',
    event_id: '$receipt', action: targetActions[2][1] }]
  await poll(2000)
  await act(async () => fireEvent.click(confirm))
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('dialog', { name: '撤回消息' })).toBeNull()
  expect(screen.queryByRole('button', { name: '撤回' })?.matches(':enabled')).not.toBe(true)
})

it.each(['reconciling', 'sending'] as const)('重试回执为 %s 时立即收起重试，旧队列不得重新开放', async (state) => {
  const { host, bridge, result } = s3Fixture()
  const next = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  const retry = await screen.findByRole('button', { name: '重试发送' })
  bridge.listChatOperations.mockImplementationOnce(() => next.promise)
  host.revision = 9
  bridge.retryChatOperation.mockResolvedValue(result({ ...queuedMessage, state }))
  await act(async () => fireEvent.click(retry))
  await act(async () => fireEvent.click(retry))
  expect(bridge.retryChatOperation).toHaveBeenCalledTimes(1)
  const status = state === 'reconciling' ? '正在核对发送状态…' : '消息发送中…'
  expect(screen.getByText(status)).toBeTruthy()
  await act(async () => next.finish({ ...result({ items: [queuedMessage], next_cursor: null }), revision: 8 }))
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.getByText(status)).toBeTruthy()
})

it.each(targetActions)('首次挂载等到完整队列才开放%s，翻页失败仍保留宿主身份', async (label, action) => {
  const { host, bridge, result } = s3Fixture()
  const first = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  const pending = { room_id: s3Group.room_id, operation_id: 'before-restart', state: 'failed',
    action, reason: 'REASON_UNAVAILABLE' } as const
  host.timeline = [currentMessage]
  bridge.listChatOperations.mockImplementationOnce(() => first.promise).mockResolvedValueOnce(unavailable)
  render(<App bridge={bridge} />)
  await openS3Room()
  const button = await screen.findByRole('button', { name: label })
  expect(button.matches(':disabled')).toBe(true)
  await act(async () => first.finish(result({ items: [pending], next_cursor: 'last' })))
  expect(button.matches(':disabled')).toBe(true)
  expect(screen.queryByRole('button', { name: '重试发送' })?.matches(':enabled')).not.toBe(true)
  await act(async () => click('重试读取队列'))
  expect(button.matches(':disabled')).toBe(true)
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.queryByText(/原回复|原编辑/)).toBeNull()
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...pending, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: pending.operation_id, session_generation: 42 })
  expect(button.matches(':enabled')).toBe(true)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it.each(targetActions.slice(0, 2))('编辑器打开后出现宿主%s，旧草稿按 Enter 不生成新操作', async (label, action) => {
  const { host, bridge } = s3Fixture()
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: label }))
  const input = screen.getByRole('textbox', { name: '消息' })
  fireEvent.change(input, { target: { value: '未提交的草稿' } })
  host.revision++
  host.operations = [{ operation_id: 'host', room_id: host.room.room_id, state: 'sending', action }]
  await poll(2000)
  expect(screen.getByRole('button', { name: '发送消息' }).matches(':disabled')).toBe(true)
  fireEvent.keyDown(input, { key: 'Enter' })
  fireEvent.submit(input.closest('form')!)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it('未决操作只阻止同房间同目标同类动作，切回后仍核对原 ID', async () => {
  const { host, bridge, result } = s3Fixture()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const second = { ...currentMessage, event_id: '$second', text: '第二条' } as const
  const delayed = pendingS3<S3Result<S3Operation>>()
  host.timeline = [currentMessage, second]
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  bridge.sendChatOperation.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  const control = (text: string, name: string) => within(screen.getByText(text).closest('li')!).getByRole('button', { name })
  fireEvent.click(control(currentMessage.text, '撤回'))
  await act(async () => click('确认撤回'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  expect(control(currentMessage.text, '撤回').matches(':disabled')).toBe(true)
  expect(control(currentMessage.text, '回复').matches(':enabled')).toBe(true)
  expect(control(second.text, '撤回').matches(':enabled')).toBe(true)
  await act(async () => click(other.name))
  expect(control(currentMessage.text, '撤回').matches(':enabled')).toBe(true)
  await act(async () => click(s3Group.name))
  expect(control(currentMessage.text, '撤回').matches(':disabled')).toBe(true)
  host.revision++
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  await act(async () => delayed.finish(result(host.operations[0])))
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$sent' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

it.each(targetActions)('清理后恢复宿主未决%s，保留身份直到明确终态', async (label, action) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const pending = { ...queuedMessage, action }
  host.timeline = [currentMessage]
  host.operations = [pending]
  bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    host.timeline = []
    host.operations = []
    return result({ room_id, boundary_event_id: currentMessage.event_id })
  })
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage]
    return result({ room_id, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '重试发送' })
  click('清理本机历史')
  await act(async () => click('确认清理'))
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  await act(async () => click('恢复本机历史'))
  expect(screen.getByRole('button', { name: label }).matches(':disabled')).toBe(true)
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  host.operations = [pending]
  host.revision++
  await poll(2000)
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...pending, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: pending.operation_id, session_generation: 42 })
  expect(screen.getByRole('button', { name: label }).matches(':enabled')).toBe(true)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it.each(['重试', '取消'])('%s期间切房，重新挂载的失败投影不能越过在途操作和对账回执', async (label) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const delayed = pendingS3<S3Result<S3Operation>>()
  const pending = { ...queuedMessage, action: targetActions[0][1] }
  host.timeline = [currentMessage]
  host.operations = [pending]
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  const update = label === '重试' ? bridge.retryChatOperation : bridge.cancelChatOperation
  update.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: `${label}发送` }))
  await act(async () => click(other.name))
  await act(async () => click(s3Group.name))
  for (const name of ['重试发送', '取消发送', '编辑']) {
    expect(screen.queryByRole('button', { name })?.matches(':enabled')).not.toBe(true)
  }
  host.revision = 8
  bridge.listChatOperations.mockResolvedValueOnce({ ...result({ items: [pending], next_cursor: null }), revision: 7 })
  await act(async () => delayed.finish(result({ ...pending, state: 'reconciling' })))
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.getByText('正在核对发送状态…')).toBeTruthy()
  host.revision++
  await poll(2000)
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':enabled')).toBe(true)
  expect(update).toHaveBeenCalledTimes(1)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it.each(['sending', 'reconciling'] as const)('重试直接回执 %s 与队列逆序，同修订的旧失败不能重开，更新的失败可重试', async (state) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<S3Result<S3Operation>>()
  const pending = { ...queuedMessage, action: targetActions[1][1] }
  host.operations = [pending]
  host.timeline = [currentMessage]
  bridge.retryChatOperation.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '重试发送' }))
  host.revision = 10
  await poll(2000)
  host.revision = 12
  await act(async () => delayed.finish(result({ ...pending, state })))
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.getByText(state === 'sending' ? '回复发送中…' : '正在核对发送状态…')).toBeTruthy()
  host.revision++
  await poll(2000)
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':enabled')).toBe(true)
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...pending, state: 'sent', event_id: '$ok' }))
  await act(async () => click('重试发送'))
  await poll(2000)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.retryChatOperation.mock.calls.map(([input]) => input.operation_id)).toEqual([pending.operation_id, pending.operation_id])
})

it.each(['重试', '取消'])('%s的旧失败回执不得覆盖队列更新的对账状态，终态也不被旧页复活', async (label) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<S3Result<S3Operation>>()
  const pending = { ...queuedMessage, action: targetActions[2][1] }
  host.operations = [pending]
  host.timeline = [currentMessage]
  const update = label === '重试' ? bridge.retryChatOperation : bridge.cancelChatOperation
  update.mockImplementationOnce(() => delayed.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: `${label}发送` }))
  host.revision = 10
  host.operations = [{ ...pending, state: 'reconciling' }]
  await poll(2000)
  const last = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  bridge.listChatOperations.mockImplementationOnce(() => last.promise)
  await act(async () => delayed.finish({ ...result(pending), revision: 8 }))
  expect(screen.getByText('正在核对发送状态…')).toBeTruthy()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  host.revision++
  await act(async () => last.finish(result({ items: [{ ...pending, state: 'cancelled' }], next_cursor: null })))
  host.revision++
  host.operations = [pending]
  await poll(2000)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(screen.getByRole('button', { name: '撤回' }).matches(':enabled')).toBe(true)
  expect(update).toHaveBeenCalledTimes(1)
})

it.each(['重试', '取消'])('%s丢回包后相同修订的失败快照不能证明操作未发，等新修订才可重试', async (label) => {
  const { host, bridge } = s3Fixture()
  const poll = observeS3Polling()
  const update = label === '重试' ? bridge.retryChatOperation : bridge.cancelChatOperation
  update.mockRejectedValueOnce(new Error('lost IPC reply'))
  host.operations = [queuedMessage]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: `${label}发送` })
  await act(async () => click(`${label}发送`))
  expect(screen.queryByRole('button', { name: '重试发送' })?.matches(':enabled')).not.toBe(true)
  host.revision++
  await poll(2000)
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':enabled')).toBe(true)
  expect(update).toHaveBeenCalledTimes(1)
})

it.each(['发送中', '对账中', '已发送', '已取消', '读取失败'])('本机文本切房后点击原重试，等待队列返回%s后不再重提', async (status) => {
  const { bridge, result } = s3Fixture()
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '未确认文本' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  await act(async () => click(other.name))
  bridge.listChatOperations.mockImplementationOnce(() => delayed.promise)
  await act(async () => click(s3Group.name))
  await act(async () => click('重试发送'))
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  const item: S3Operation = status === '已发送' ? { ...original, state: 'sent', event_id: '$sent' } :
    { ...original, state: status === '已取消' ? 'cancelled' : status === '发送中' ? 'sending' : 'reconciling' }
  await act(async () => delayed.finish(status === '读取失败' ? unavailable : result({ items: [item], next_cursor: null })))
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('button', { name: '重试发送' })?.matches(':enabled')).not.toBe(true)
})

async function loseTargetOperation(label: '编辑' | '回复' | '撤回') {
  const fixture = s3Fixture()
  const { host, bridge, result } = fixture
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage]
    return result({ room_id, key_recovery: 'restored_from_backup', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click(label)
  if (label === '撤回') await act(async () => click('确认撤回'))
  else {
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '未确认操作正文' } })
    await act(async () => click('发送消息'))
  }
  const original = bridge.sendChatOperation.mock.calls[0][0]
  expect(screen.getByRole('button', { name: '重试发送' })).toBeTruthy()
  host.revision++
  host.timeline = [encryptedTarget]
  await poll(2000)
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(screen.queryByDisplayValue(/未确认操作正文|当前可读正文/)).toBeNull()
  expect(screen.queryByText(/未确认操作正文|当前可读正文/)).toBeNull()
  return { ...fixture, poll, original }
}

it.each(['编辑', '撤回', '回复'] as const)('丢回包的%s暂不可解密，恢复并核对空队列后按原 ID 重试', async (label) => {
  const { bridge, original, result } = await loseTargetOperation(label)
  bridge.listChatOperations.mockClear()
  bridge.sendChatOperation.mockImplementationOnce(async (input) => result({ ...input, state: 'sent', event_id: '$done' }))
  await act(async () => click('恢复本机历史'))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(bridge.listChatOperations).toHaveBeenCalled()
  expect(screen.queryByText('未确认操作正文')).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeTruthy()
  await act(async () => click('重试发送'))
  expect(bridge.sendChatOperation.mock.calls.map(([input]) => input)).toEqual([original, original])
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
})

it.each(['sent', 'cancelled', 'failed', 'reconciling', 'sending'] as const)(
  '恢复原编辑后等队列末页核对 %s，拒绝重复提交和旧回包', async (state) => {
    const { host, bridge, result, original, poll } = await loseTargetOperation('编辑')
    const last = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
    const projection: S3Operation = state === 'sent' ? { ...original, state, event_id: '$done' } :
      state === 'failed' ? { ...original, state, reason: 'REASON_UNAVAILABLE' } : { ...original, state }
    bridge.listChatOperations.mockImplementation(async ({ cursor }) =>
      cursor ? last.promise : result({ items: [], next_cursor: 'last' }))
    await act(async () => click('恢复本机历史'))
    expect(screen.getByText(currentMessage.text)).toBeTruthy()
    expect(bridge.listChatOperations.mock.calls.at(-1)?.[0].cursor).toBe('last')
    expect(screen.getByRole('button', { name: '编辑' }).matches(':disabled')).toBe(true)
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    expect(screen.queryByRole('button', { name: '取消发送' })).toBeNull()
    await act(async () => last.finish(result({ items: [projection], next_cursor: null })))
    expect(screen.queryByText('未确认操作正文')).toBeNull()
    expect(screen.queryByDisplayValue('未确认操作正文')).toBeNull()
    const input = { operation_id: original.operation_id, session_generation: 42 }
    if (state === 'failed') {
      bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$sent' }))
      await act(async () => click('重试发送'))
      expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    } else if (state === 'reconciling' || state === 'sending') {
      expect(screen.getByText(state === 'reconciling' ? '正在核对发送状态…' : '编辑发送中…')).toBeTruthy()
      expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
      bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
      await act(async () => click('取消发送'))
      expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith(input)
    }
    host.revision++
    bridge.listChatOperations.mockImplementation(async () =>
      result({ items: [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }], next_cursor: null }))
    await poll(2000)
    expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
    expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  })

it('恢复原撤回后读取队列失败不能换 ID，复核后允许按原 ID 取消', async () => {
  const { bridge, result, original } = await loseTargetOperation('撤回')
  bridge.listChatOperations.mockResolvedValueOnce({ ...unavailable, revision: 3 })
  await act(async () => click('恢复本机历史'))
  expect(screen.getByRole('button', { name: '撤回' }).matches(':disabled')).toBe(true)
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.queryByRole('button', { name: '取消发送' })).toBeNull()
  await act(async () => click('重试读取队列'))
  bridge.cancelChatOperation.mockResolvedValueOnce(result({ ...original, state: 'cancelled' }))
  await act(async () => click('取消发送'))
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
})

it('空队列下取消原回复，宿主明确未找到才移除本机未确认项', async () => {
  const { bridge, original, poll } = await loseTargetOperation('回复')
  bridge.cancelChatOperation.mockResolvedValueOnce({ ...unavailable, revision: 3 })
    .mockResolvedValueOnce({ ...unavailable, revision: 3, reason: 'REASON_NOT_FOUND' })
  await act(async () => click('恢复本机历史'))
  await act(async () => click('取消发送'))
  expect(screen.getByText('回复发送未确认')).toBeTruthy()
  await act(async () => click('取消发送'))
  await poll(2000)
  expect(bridge.cancelChatOperation.mock.calls.map(([input]) => input.operation_id))
    .toEqual([original.operation_id, original.operation_id])
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(screen.queryByText('已取消发送。')).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

it.each(['队列', '时间线'])('恢复后切房期间迟到的%s终态也能按原 ID 停止重试', async (source) => {
  const { bridge, result, original, host, poll } = await loseTargetOperation('回复')
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  await poll(2000)
  const delayed = pendingS3<void>()
  if (source === '队列') bridge.listChatOperations.mockImplementationOnce(async () => {
    await delayed.promise
    return { ...result({ items: [{ ...original, state: 'sent' as const, event_id: '$echo' as const }], next_cursor: null }), revision: 4 }
  })
  else bridge.listTimeline.mockImplementationOnce(async () => {
    await delayed.promise
    return { ...result({ items: [{ ...currentMessage, event_id: '$echo' as const, operation_id: original.operation_id }],
      next_cursor: null }), revision: 4 }
  })
  await act(async () => click('恢复本机历史'))
  await act(async () => click(other.name))
  host.revision = 8
  await act(async () => click(s3Group.name))
  await act(async () => delayed.finish())
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

it('已在隐藏期间受理的操作等恢复后重新核对，投影缺失也不再重提原正文', async () => {
  const { bridge, result, original, host, poll } = await loseTargetOperation('编辑')
  host.operations = [{ ...original, state: 'reconciling' }]
  await poll(2000)
  const queue = pendingS3<Awaited<ReturnType<S3Bridge['listChatOperations']>>>()
  bridge.listChatOperations.mockImplementationOnce(() => queue.promise)
  await act(async () => click('恢复本机历史'))
  expect(screen.getByRole('button', { name: '编辑' }).matches(':disabled')).toBe(true)
  await act(async () => queue.finish(result({ items: [], next_cursor: null })))
  expect(screen.queryByText('未确认操作正文')).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.getByRole('button', { name: '编辑' }).matches(':disabled')).toBe(true)
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  await poll(2000)
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...original, state: 'sent', event_id: '$done' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

it('恢复原回复时先切房，目标未加载时不重试，加载后只重提原动作', async () => {
  const { bridge, result, original, host, poll } = await loseTargetOperation('回复')
  const other = { ...s3Group, room_id: '!other', name: '另一间' }
  bridge.listRooms.mockImplementation(async () => result({ items: [s3Group, other], next_cursor: null }))
  bridge.listTimeline.mockImplementation(async ({ room_id, cursor }) => room_id === other.room_id || cursor ?
    result({ items: [currentMessage], next_cursor: null }) : result({ items: [], next_cursor: 'older' }))
  await poll(2000)
  await act(async () => click(other.name))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  await act(async () => click(s3Group.name))
  await act(async () => click('恢复本机历史'))
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  host.revision++
  await act(async () => click('加载较早消息'))
  expect(screen.getByText(currentMessage.text)).toBeTruthy()
  bridge.sendChatOperation.mockImplementationOnce(async (input) => result({ ...input, state: 'sent', event_id: '$done' }))
  await act(async () => click('重试发送'))
  expect(bridge.sendChatOperation.mock.calls.map(([input]) => input)).toEqual([original, original])
})

it.each(['清理', '撤回', '回显'])('暂不可解密期间收到%s后，恢复不再开放丢回包的原操作', async (transition) => {
  const { bridge, result, original, host, poll } = await loseTargetOperation('编辑')
  host.revision++
  if (transition === '清理') {
    bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, boundary_event_id: currentMessage.event_id }))
    click('清理本机历史')
    await act(async () => click('确认清理'))
  } else {
    host.timeline = transition === '回显' ? [{ ...encryptedTarget, operation_id: original.operation_id }] :
      [{ ...encryptedTarget, kind: 'redacted' }]
    await poll(2000)
  }
  await act(async () => click('恢复本机历史'))
  expect(screen.queryAllByText(currentMessage.text)).toHaveLength(transition === '撤回' ? 0 : 1)
  expect(screen.queryByText('未确认操作正文')).toBeNull()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
})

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

const groupIncoming = { ...currentMessage, event_id: '$groupIncoming', text: '群内首次解密正文',
  sender_mxid: '@peer:matrix.example' } as const
const groupPlaceholder = { event_id: groupIncoming.event_id, kind: 'undecryptable',
  sender_mxid: groupIncoming.sender_mxid, timestamp_ms: groupIncoming.timestamp_ms } as const

describe('群首次解密 · 最新页', () => {
  const older = Array.from({ length: 18 }, (_, index) => ({ ...currentMessage,
    event_id: `$older${index}` as const, timestamp_ms: 1, text: `较早的消息 ${index}` }))

  async function openGroup(kind: '临时群' | '关联群', paged = false) {
    const space = kind === '关联群' ? s3SpaceFixture() : undefined
    const fixture = space ?? s3Fixture()
    const { host, bridge, result } = fixture
    const poll = observeS3Polling()
    const other = { ...host.room, room_id: '!other', name: '另一间' }
    const previous: S3TimelineItem[] = []
    host.revision = 5
    bridge.listRooms.mockImplementation(async () => result({ items: [host.room, other], next_cursor: null }))
    bridge.listTimeline.mockImplementation(async ({ room_id, cursor, limit }) => {
      if (room_id === other.room_id) return result({ items: [], next_cursor: null })
      if (!paged) return result({ items: host.timeline.slice(), next_cursor: null })
      const items = [...host.timeline, ...older, ...previous]
      return cursor ? result({ items: items.slice(limit), next_cursor: null }) :
        result({ items: items.slice(0, limit), next_cursor: 'older' })
    })
    render(<App bridge={bridge} />)
    await (space ? openS3Space() : openS3Room())
    await screen.findByText(paged ? older[0].text : '暂无消息')
    if (paged) {
      await act(async () => click('加载较早消息'))
      expect(bridge.listTimeline.mock.calls.at(-1)?.[0]).toMatchObject({ cursor: 'older', limit: 12 })
      expect(screen.getByText(older[17].text)).toBeTruthy()
    }
    async function switchBack() {
      await act(async () => click(other.name))
      await act(async () => click(s3Group.name))
      expect(bridge.listTimeline.mock.calls.at(-1)?.[0].cursor).toBeUndefined()
      expect(screen.queryByText(older[17].text)).toBeNull()
    }
    async function advance(items: S3TimelineItem[]) {
      host.timeline = items
      host.revision++
      await poll(2000)
    }
    async function expectDecryption(allowed = true) {
      await advance([groupIncoming])
      expect(screen.queryByText(groupIncoming.text)).toBeNull()
      for (let round = 0; round < 5; round++) {
        await advance([groupIncoming])
        if (!allowed) expect(screen.queryByText(groupIncoming.text)).toBeNull()
      }
      const messages = screen.queryAllByText(groupIncoming.text)
      expect(messages).toHaveLength(allowed ? 1 : 0)
      if (allowed) {
        const row = within(messages[0].closest('li')!)
        expect(row.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
        expect(screen.queryByText('消息暂无法解密')).toBeNull()
      }
      expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
    }
    return { ...fixture, space, previous, poll, switchBack, advance, expectDecryption }
  }

  it.each(['临时群', '关联群'] as const)('%s名单暂不可用时首次占位，连续两轮相同占位后自动解密', async (kind) => {
    const { bridge, advance, expectDecryption } = await openGroup(kind)
    bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 6 })
    await advance([groupPlaceholder])
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.getByRole('button', { name: '重试读取会话' })).toBeTruthy()
    await advance([groupPlaceholder])
    await advance([groupPlaceholder])
    await expectDecryption()
  })

  it.each([
    ['临时群', '持续多页'], ['关联群', '持续多页'], ['临时群', '切回单页'], ['关联群', '切回单页'],
  ] as const)('%s在多页时首次占位，%s仍可复核解密', async (kind, mode) => {
    const { advance, switchBack, expectDecryption } = await openGroup(kind, true)
    await advance([groupPlaceholder])
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    if (mode === '切回单页') {
      await switchBack()
      for (let round = 0; round < 3; round++) await advance([groupPlaceholder])
    }
    await expectDecryption()
    if (mode === '持续多页') expect(screen.getByText(older[17].text)).toBeTruthy()
  })

  it.each([
    ['临时群', '名单先失败'], ['临时群', '时间线先回'], ['临时群', '恢复轮首次占位'],
    ['关联群', '名单先失败'], ['关联群', '时间线先回'], ['关联群', '恢复轮首次占位'],
    ['关联群', '成员'], ['关联群', '绑定'], ['关联群', '退出记录'],
  ] as const)('%s遇到%s，首次占位后直接返回正文', async (kind, order) => {
    const { bridge, advance, expectDecryption } = await openGroup(kind)
    const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    const error = { ...unavailable, revision: 6 }
    if (order === '成员') bridge.listSpaceMembers.mockResolvedValueOnce(error)
    else if (order === '绑定') bridge.listSpaceRooms.mockResolvedValueOnce(error)
    else if (order === '退出记录') bridge.listSpaceDepartures.mockResolvedValueOnce(error)
    else if (order === '时间线先回') bridge.listRooms.mockImplementationOnce(() => delayed.promise)
    else bridge.listRooms.mockResolvedValueOnce(error)
    if (order === '恢复轮首次占位' || order === '名单先失败') await advance([])
    if (order === '名单先失败') bridge.listRooms.mockResolvedValueOnce({ ...error, revision: 7 })
    await advance([groupPlaceholder])
    if (order === '时间线先回') await act(async () => delayed.finish(error))
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    await expectDecryption()
  })

  it.each(['旧页首次占位', '跨页重复', '跨页正文', '跨页撤回'] as const)('%s不能在切回后升级为首次证据', async (scenario) => {
    const { previous, advance, switchBack, expectDecryption } = await openGroup('临时群', true)
    previous.push(scenario === '跨页正文' ? groupIncoming : scenario === '跨页撤回' ?
      { ...groupPlaceholder, kind: 'redacted' } : groupPlaceholder)
    await advance(scenario === '旧页首次占位' ? [] : [groupPlaceholder])
    expect(screen.getByText(scenario === '跨页撤回' ? '消息已撤回' : '消息暂无法解密')).toBeTruthy()
    previous.length = 0
    await switchBack()
    await advance([groupPlaceholder])
    await expectDecryption(false)
  })

  it.each(['临时群', '关联群'] as const)('%s逐次增加修订，授权先返回且始终比在途时间线更新', async (kind) => {
    const { host, bridge, result, poll } = await openGroup(kind)
    for (let round = 0; round < 7; round++) {
      const timeline = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
      bridge.listTimeline.mockImplementationOnce(() => timeline.promise)
      host.revision++
      const page = result({ items: [round === 0 ? groupPlaceholder : groupIncoming], next_cursor: null })
      host.revision++
      await poll(2000)
      await act(async () => timeline.finish(page))
      if (round < 2) expect(screen.queryByText(groupIncoming.text)).toBeNull()
    }
    expect(screen.queryAllByText(groupIncoming.text)).toHaveLength(1)
    expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  })

  it.each(['临时群', '关联群'] as const)('%s多页轮询逐次增加修订，首次占位遇到名单暂不可用后可回复原消息', async (kind) => {
    const { bridge, host, result, space, advance, expectDecryption } = await openGroup(kind, true)
    const next = <Value,>(value: Value) => ({ ...result(value), revision: ++host.revision })
    bridge.listRooms.mockImplementationOnce(async () => ({ ...unavailable, revision: ++host.revision }))
      .mockImplementation(async () => next({ items: [host.room], next_cursor: null }))
    bridge.listSpaceDepartures.mockImplementation(async () => next([]))
    if (space) {
      bridge.listSpaceMembers.mockImplementation(async () => next([space.own, space.peer]))
      bridge.listSpaceRooms.mockImplementation(async () => next([space.binding]))
    }
    bridge.listRoomMembers.mockImplementation(async () => next({ items: [], next_cursor: null }))
    bridge.listChatOperations.mockImplementation(async () => next({ items: [], next_cursor: null }))
    bridge.listTimeline.mockImplementation(async ({ cursor, limit }) => {
      const all = [...host.timeline, ...older]
      return cursor ? next({ items: all.slice(limit), next_cursor: null }) :
        next({ items: all.slice(0, limit), next_cursor: 'older' })
    })
    await advance([groupPlaceholder])
    expect(screen.getByText('消息暂无法解密')).toBeTruthy()
    expect(screen.getByRole('button', { name: '重试读取会话' })).toBeTruthy()
    await expectDecryption()
    bridge.sendChatOperation.mockImplementationOnce(async (input) => next({ ...input, state: 'sent', event_id: '$reply' }))
    fireEvent.click(within(screen.getByText(groupIncoming.text).closest('li')!).getByRole('button', { name: '回复' }))
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '已收到' } })
    await act(async () => click('发送消息'))
    expect(bridge.sendChatOperation).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      action: { kind: 'reply', target_event_id: groupIncoming.event_id, text: '已收到' },
    }))
  })

  it.each(['成员', '绑定'] as const)('关联群首屏%s暂不可用，首次占位等同一房间资料齐全后复核', async (source) => {
    const { host, bridge } = s3SpaceFixture()
    const poll = observeS3Polling()
    host.revision = 5
    host.timeline = [groupPlaceholder]
    if (source === '成员') bridge.listSpaceMembers.mockResolvedValueOnce({ ...unavailable, revision: 5 })
    else bridge.listSpaceRooms.mockResolvedValueOnce({ ...unavailable, revision: 5 })
    render(<App bridge={bridge} />)
    await openS3Space()
    await screen.findByText('消息暂无法解密')
    host.timeline = [groupIncoming]
    for (const revision of [6, 7, 8, 9, 10]) {
      host.revision = revision
      await poll(2000)
      if (revision === 6) expect(screen.queryByText(groupIncoming.text)).toBeNull()
    }
    expect(screen.queryAllByText(groupIncoming.text)).toHaveLength(1)
  })

  it.each(['临时群', '关联群'] as const)('%s授权恢复回包晚于多次正文，仍需重新读正文和独立复核', async (kind) => {
    const { host, bridge, result, space, advance, expectDecryption } = await openGroup(kind)
    const members = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceMembers']>>>()
    const rooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
    bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 6 })
    await advance([groupPlaceholder])
    if (space) bridge.listSpaceMembers.mockImplementationOnce(() => members.promise)
    else bridge.listRooms.mockImplementationOnce(() => rooms.promise)
    for (let round = 0; round < 3; round++) {
      await advance([groupIncoming])
      expect(screen.queryByText(groupIncoming.text)).toBeNull()
    }
    await act(async () => {
      if (space) members.finish(result([space.own, space.peer]))
      else rooms.finish(result({ items: [host.room], next_cursor: null }))
    })
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
    await expectDecryption()
  })

  it.each(['名单', '成员', '绑定', '退出记录'] as const)('首次占位时请求的%s在正文之后才返回暂不可用，丢弃未确认正文后重新核验', async (source) => {
    const { bridge, advance, expectDecryption } = await openGroup(source === '名单' ? '临时群' : '关联群')
    const failure = { ...unavailable, revision: 6 }
    const late = pendingS3<typeof failure>()
    const delayed = () => late.promise
    if (source === '名单') bridge.listRooms.mockImplementationOnce(delayed)
    if (source === '成员') bridge.listSpaceMembers.mockImplementationOnce(delayed)
    if (source === '绑定') bridge.listSpaceRooms.mockImplementationOnce(delayed)
    if (source === '退出记录') bridge.listSpaceDepartures.mockImplementationOnce(delayed)
    await advance([groupPlaceholder])
    await advance([groupIncoming])
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
    await act(async () => late.finish(failure))
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
    await expectDecryption()
  })

  it.each(['无冲突', '跨页冲突'] as const)('首次占位的旧页在切回后才返回，%s须等该事件排重完成', async (scenario) => {
    const { bridge, result, advance, switchBack, expectDecryption } = await openGroup('临时群', true)
    const last = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.listTimeline.mockImplementationOnce(async () => result({ items: [groupPlaceholder], next_cursor: 'older' }))
      .mockImplementationOnce(() => last.promise)
    await advance([groupPlaceholder])
    expect(bridge.listTimeline.mock.calls.at(-1)?.[0].cursor).toBe('older')
    await switchBack()
    for (let round = 0; round < 3; round++) {
      await advance([groupIncoming])
      expect(screen.queryByText(groupIncoming.text)).toBeNull()
    }
    const items = scenario === '跨页冲突' ? [groupIncoming] : []
    await act(async () => last.finish({ ...result({ items, next_cursor: null }), revision: 6 }))
    await expectDecryption(scenario === '无冲突')
  })

  it.each(['正常', '重复正文', '新占位', '换身份'] as const)('多页确认时旧页迟到，%s只在扫描完成后按最新页决定', async (scenario) => {
    const { host, bridge, result, space, advance } = await openGroup('关联群', true)
    await advance([groupPlaceholder])
    await advance([groupIncoming])
    const last = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
    bridge.listTimeline.mockImplementationOnce(async () => result({ items: [groupIncoming], next_cursor: 'older' }))
      .mockImplementationOnce(() => last.promise)
    await advance([groupIncoming])
    expect(bridge.listTimeline.mock.calls.at(-1)?.[0].cursor).toBe('older')
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
    if (scenario === '换身份') {
      host.room = { ...space!.room, join_event_id: '$replacement' }
      await advance([groupIncoming])
    }
    const items = scenario === '重复正文' ? [groupIncoming] : scenario === '新占位' ? [groupPlaceholder] : []
    await act(async () => last.finish(result({ items, next_cursor: null })))
    for (let round = 0; round < 4; round++) {
      await advance([groupIncoming])
      if (scenario !== '正常') expect(screen.queryByText(groupIncoming.text)).toBeNull()
    }
    expect(screen.queryAllByText(groupIncoming.text)).toHaveLength(scenario === '正常' ? 1 : 0)
  })

  it.each(['拒绝', '换 JOIN', '换发送代次', '换绑定', '换成员', '撤权', '冻结', '换发送人', '换时间', '重连'] as const)(
    '关联群名单暂不可用时首次占位，%s使这条证据失效', async (scenario) => {
      const { host, bridge, result, space, poll, advance, expectDecryption } = await openGroup('关联群')
      bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 6 })
      await advance([groupPlaceholder])
      const { room, own, peer, binding } = space!
      let item: S3TimelineItem = groupPlaceholder
      switch (scenario) {
        case '拒绝': bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 7, reason: 'REASON_FORBIDDEN' }); break
        case '换 JOIN': host.room = { ...room, join_event_id: '$newJoin' }; break
        case '换发送代次': host.room = { ...room, send: { ...room.send, send_generation: 'other' } }; break
        case '换绑定': host.room = { ...room, binding_id: 'other' }; break
        case '换成员': bridge.listSpaceMembers.mockImplementationOnce(async () => result([{ ...own, membership_id: 'other' }, peer])); break
        case '撤权': bridge.listSpaceMembers.mockImplementationOnce(async () => result([peer])); break
        case '冻结': bridge.listSpaceRooms.mockImplementationOnce(async () => result([{ ...binding, frozen: true }])); break
        case '换发送人': item = { ...groupPlaceholder, sender_mxid: account.mxid }; break
        case '换时间': item = { ...groupPlaceholder, timestamp_ms: 9 }; break
        case '重连':
          bridge.getSnapshot.mockResolvedValueOnce(offlineSnapshot)
          await poll(1000)
          await poll(1000)
          break
      }
      await advance([item])
      host.room = room
      await advance([groupPlaceholder])
      await expectDecryption(false)
      expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
    })
})

it.each([
  ['临时群', [6, 7, 8]],
  ['关联群', [6, 7, 8]],
  ['临时群', [6, 6, 6]],
  ['关联群', [6, 6, 6]],
] as const)('群首次解密 · %s在独立复核后显示正文并允许回复，轮询修订 %j', async (kind, revisions) => {
  const { host, bridge, result } = kind === '关联群' ? s3SpaceFixture() : s3Fixture()
  const poll = observeS3Polling()
  host.revision = 5
  host.timeline = [groupPlaceholder]
  render(<App bridge={bridge} />)
  await (kind === '关联群' ? openS3Space() : openS3Room())
  await screen.findByText('消息暂无法解密')

  host.revision = revisions[0]
  host.timeline = [groupIncoming]
  await poll(2000)
  expect(screen.queryByText(groupIncoming.text)).toBeNull()
  expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  for (const revision of revisions.slice(1)) {
    host.revision = revision
    await poll(2000)
  }
  expect(screen.queryAllByText(groupIncoming.text)).toHaveLength(1)
  expect(screen.queryByText('消息暂无法解密')).toBeNull()
  expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  bridge.sendChatOperation.mockImplementationOnce(async (input) => result({ ...input, state: 'sent', event_id: '$groupReply' }))
  click('回复')
  fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '收到' } })
  await act(async () => click('发送消息'))
  expect(bridge.sendChatOperation).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
    action: { kind: 'reply', target_event_id: groupIncoming.event_id, text: '收到' },
  }))
  expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
})

it('群首次解密 · 关联群首屏成员资料晚到后仍能确认同一条来信', async () => {
  const { host, bridge, result, own, peer } = s3SpaceFixture()
  const poll = observeS3Polling()
  const members = pendingS3<Awaited<ReturnType<S3Bridge['listSpaceMembers']>>>()
  bridge.listSpaceMembers.mockImplementationOnce(() => members.promise)
  host.revision = 5
  host.timeline = [groupPlaceholder]
  render(<App bridge={bridge} />)
  await openS3Space()
  await screen.findByText('消息暂无法解密')
  await act(async () => members.finish(result([own, peer])))
  host.timeline = [groupIncoming]
  for (const revision of [6, 7, 8]) {
    host.revision = revision
    await poll(2000)
  }
  expect(screen.getByText(groupIncoming.text)).toBeTruthy()
  expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
})

it('群首次解密 · 房间复核未完成时，同修订正文反复到达也保持隐藏', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const rooms = pendingS3<Awaited<ReturnType<S3Bridge['listRooms']>>>()
  host.revision = 5
  host.timeline = [groupPlaceholder]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('消息暂无法解密')
  bridge.listRooms.mockImplementationOnce(() => rooms.promise)
  host.revision = 6
  host.timeline = [groupIncoming]
  for (const round of [1, 2, 3]) {
    const calls = bridge.listTimeline.mock.calls.length
    await poll(2000)
    expect(bridge.listTimeline).toHaveBeenCalledTimes(calls + 1)
    expect(screen.queryByText(groupIncoming.text), `第 ${round} 次正文`).toBeNull()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  }
  await act(async () => rooms.finish(result({ items: [host.room], next_cursor: null })))
  expect(screen.queryByText(groupIncoming.text)).toBeNull()
  await poll(2000)
  expect(screen.getByText(groupIncoming.text)).toBeTruthy()
})

it.each(['临时群', '关联群'] as const)('群首次解密 · %s清理后只回传的新事件可以首次解密', async (kind) => {
  const space = kind === '关联群' ? s3SpaceFixture() : undefined
  const { host, bridge, result } = space ?? s3Fixture()
  const poll = observeS3Polling()
  const fresh = { ...groupIncoming, event_id: '$afterClear', timestamp_ms: 3, text: '清理后收到的新正文' } as const
  const cleared = { ...groupIncoming, event_id: '$watermark', text: '已清理的旧正文' } as const
  const older = { ...groupIncoming, event_id: '$older', text: '已清理的较早正文' } as const
  host.revision = 5
  host.timeline = [groupPlaceholder, cleared, older]
  render(<App bridge={bridge} />)
  await (space ? openS3Space() : openS3Room())
  await screen.findByText(cleared.text)
  host.revision = 6
  host.timeline = []
  bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: host.room.room_id, boundary_event_id: cleared.event_id }))
  click('清理本机历史')
  await act(async () => click('确认清理'))
  expect(screen.getByText('暂无消息')).toBeTruthy()

  host.revision = 7
  host.timeline = [{ ...groupPlaceholder, event_id: fresh.event_id, timestamp_ms: fresh.timestamp_ms }]
  await poll(2000)
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  host.timeline = [fresh]
  host.revision = 8
  await poll(2000)
  expect(screen.queryByText(fresh.text)).toBeNull()
  for (const revision of [9, 10]) {
    host.revision = revision
    await poll(2000)
  }
  expect(screen.getByText(fresh.text)).toBeTruthy()
  host.timeline = [fresh, groupIncoming, older]
  host.revision = 11
  await poll(2000)
  expect(screen.queryByText(cleared.text)).toBeNull()
  expect(screen.queryByText(older.text)).toBeNull()
  expect(screen.queryByText(groupIncoming.text)).toBeNull()
  expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
})

it.each(['临时群房间', '临时群时间线', '关联群房间', '关联群绑定'] as const)('群首次解密 · %s暂不可用后复核身份，再确认首次正文', async (source) => {
  const space = source.startsWith('关联群') ? s3SpaceFixture() : undefined
  const { host, bridge } = space ?? s3Fixture()
  const poll = observeS3Polling()
  host.revision = 5
  host.timeline = [groupPlaceholder]
  render(<App bridge={bridge} />)
  await (space ? openS3Space() : openS3Room())
  await screen.findByText('消息暂无法解密')
  host.revision = 6
  const transient = { ...unavailable, revision: 6 }
  if (source === '关联群绑定') bridge.listSpaceRooms.mockResolvedValueOnce(transient)
  else if (source === '临时群时间线') bridge.listTimeline.mockResolvedValueOnce(transient)
  else bridge.listRooms.mockResolvedValueOnce(transient)
  await poll(2000)
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  host.revision = 7
  host.timeline = [groupIncoming]
  await poll(2000)
  expect(screen.queryByText(groupIncoming.text)).toBeNull()
  expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  for (const revision of [8, 9, 10]) {
    host.revision = revision
    await poll(2000)
  }
  expect(screen.getByText(groupIncoming.text)).toBeTruthy()
  expect(screen.getByRole('button', { name: '回复' }).matches(':enabled')).toBe(true)
  expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
})

it.each(['明确拒绝', '换 JOIN', '撤权', '已有正文待复核'] as const)('群首次解密 · 暂不可用前后出现%s时保留限制', async (scenario) => {
  const space = scenario === '撤权' ? s3SpaceFixture() : undefined
  const { host, bridge, result } = space ?? s3Fixture()
  const poll = observeS3Polling()
  host.revision = 5
  host.timeline = [groupPlaceholder]
  render(<App bridge={bridge} />)
  await (space ? openS3Space() : openS3Room())
  await screen.findByText('消息暂无法解密')
  host.revision = 6
  if (scenario === '已有正文待复核') {
    host.timeline = [groupIncoming]
    await poll(2000)
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
  }
  host.revision = 7
  bridge.listRooms.mockResolvedValueOnce({ ...unavailable, revision: 7 })
  await poll(2000)
  host.revision = 8
  host.timeline = [groupIncoming]
  if (scenario === '明确拒绝') bridge.listRooms.mockResolvedValueOnce({ ...unavailable, reason: 'REASON_FORBIDDEN', revision: 8 })
  if (scenario === '换 JOIN') host.room = { ...s3Group, join_event_id: '$otherJoin' }
  if (space) bridge.listSpaceMembers.mockResolvedValueOnce(result([space.peer]))
  await poll(2000)
  for (const revision of [9, 10, 11]) {
    host.revision = revision
    await poll(2000)
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  }
})

it.each([
  ['临时群', '换 JOIN'], ['临时群', '发送代次变化'], ['关联群', '发送代次变化'],
  ['关联群', '换绑定'], ['关联群', '换空间成员身份'], ['关联群', '撤权'], ['关联群', '绑定冻结'],
  ['临时群', '发送者变化'], ['关联群', '时间变化'], ['临时群', '重复冲突'], ['关联群', '正文冲突'],
  ['临时群', '撤回'], ['关联群', '曾可读'], ['临时群', '清理水位'], ['关联群', '恢复窗口'], ['关联群', '重连'],
] as const)('群首次解密 · %s遇到%s后，后续多次有效正文仍保持限制', async (kind, scenario) => {
  const space = kind === '关联群' ? s3SpaceFixture() : undefined
  const { host, bridge, result } = space ?? s3Fixture()
  const room = space?.room ?? s3Group
  const poll = observeS3Polling()
  host.revision = 5
  host.timeline = [scenario === '曾可读' ? groupIncoming : groupPlaceholder]
  render(<App bridge={bridge} />)
  await (space ? openS3Space() : openS3Room())
  await screen.findByText(scenario === '曾可读' ? groupIncoming.text : '消息暂无法解密')
  host.revision = 6
  host.timeline = [scenario === '曾可读' ? groupPlaceholder : groupIncoming]
  await poll(2000)
  expect(screen.queryByText(groupIncoming.text)).toBeNull()

  host.revision = 7
  switch (scenario) {
    case '换 JOIN': host.room = { ...room, join_event_id: '$newJoin' }; break
    case '发送代次变化':
      host.room = { ...room, send: { ...room.send, send_generation: 'next' } }
      if (space) bridge.listSpaceRooms.mockImplementation(async () => result([{ ...space.binding, send_generation: 'next' }]))
      break
    case '换绑定':
      host.room = { ...space!.room, binding_id: 'new-binding' }
      bridge.listSpaceRooms.mockImplementation(async () => result([{ ...space!.binding, binding_id: 'new-binding' }]))
      break
    case '换空间成员身份':
      bridge.listSpaceMembers.mockImplementation(async () => result([{ ...space!.own, membership_id: 'new-membership' }, space!.peer]))
      break
    case '撤权': bridge.listSpaceMembers.mockImplementation(async () => result([space!.peer])); break
    case '绑定冻结': bridge.listSpaceRooms.mockImplementation(async () => result([{ ...space!.binding, frozen: true }])); break
    case '发送者变化': host.timeline = [{ ...groupIncoming, sender_mxid: account.mxid }]; break
    case '时间变化': host.timeline = [{ ...groupIncoming, timestamp_ms: 9 }]; break
    case '重复冲突': host.timeline = [groupIncoming, groupPlaceholder]; break
    case '正文冲突': host.timeline = [groupIncoming, { ...groupIncoming, text: '同事件的其他正文' }]; break
    case '撤回': host.timeline = [{ ...groupPlaceholder, kind: 'redacted' }]; break
    case '清理水位':
      host.timeline = []
      bridge.clearRoomHistory.mockResolvedValueOnce(result({ room_id: room.room_id, boundary_event_id: '$watermark' }))
      click('清理本机历史')
      await act(async () => click('确认清理'))
      break
    case '恢复窗口': {
      const recovery = pendingS3<Awaited<ReturnType<S3Bridge['restoreRoomHistory']>>>()
      bridge.restoreRoomHistory.mockImplementationOnce(() => recovery.promise)
      await act(async () => click('恢复本机历史'))
      await poll(2000)
      expect(screen.queryByText(groupIncoming.text)).toBeNull()
      await act(async () => recovery.finish({ ...unavailable, revision: host.revision }))
      break
    }
    case '重连':
      bridge.getSnapshot.mockResolvedValueOnce(offlineSnapshot)
      await poll(1000)
      bridge.getSnapshot.mockResolvedValueOnce({ ...ready, account, sessionGeneration: 42 })
      await poll(1000)
      break
  }
  await poll(2000)
  expect(screen.queryByText(groupIncoming.text)).toBeNull()
  expect(screen.queryByText('同事件的其他正文')).toBeNull()
  if (scenario === '清理水位') {
    host.timeline = [{ ...groupIncoming, event_id: '$watermark', text: '清理水位正文' }, groupIncoming]
  } else host.timeline = [groupIncoming]
  if (scenario === '撤权' || scenario === '绑定冻结') {
    bridge.listSpaceMembers.mockImplementation(async () => result([space!.own, space!.peer]))
    bridge.listSpaceRooms.mockImplementation(async () => result([space!.binding]))
  }
  for (const revision of [8, 9, 10]) {
    host.revision = revision
    await poll(2000)
    expect(screen.queryByText(groupIncoming.text)).toBeNull()
    expect(screen.queryByText('清理水位正文')).toBeNull()
    expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
  }
  if (scenario === '撤回') expect(screen.getByText('消息已撤回')).toBeTruthy()
})

it.each(['迟到旧页', '翻页', '与占位同修订'] as const)('群首次解密 · %s不能完成确认', async (scenario) => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const delayed = pendingS3<Awaited<ReturnType<S3Bridge['listTimeline']>>>()
  host.revision = 5
  host.timeline = [groupPlaceholder]
  bridge.listTimeline.mockImplementationOnce(async () => result({ items: host.timeline, next_cursor: 'older' }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('消息暂无法解密')
  host.timeline = [groupIncoming]
  if (scenario === '迟到旧页') {
    host.revision = 6
    await poll(2000)
    const old = result({ items: [groupIncoming], next_cursor: null })
    host.revision = 7
    bridge.listTimeline.mockImplementationOnce(() => delayed.promise)
    await poll(2000)
    await act(async () => delayed.finish(old))
  } else if (scenario === '翻页') {
    host.revision = 6
    bridge.listTimeline.mockImplementation(async ({ cursor }) =>
      result({ items: cursor ? [groupIncoming] : [], next_cursor: cursor ? null : 'older' }))
    await act(async () => click('加载较早消息'))
    host.revision = 7
    await poll(2000)
    expect(bridge.listTimeline).toHaveBeenCalledWith(expect.objectContaining({ cursor: 'older' }))
  } else {
    await poll(2000)
    await poll(2000)
  }
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  expect(screen.queryByText(groupIncoming.text)).toBeNull()
  expect(screen.queryByRole('button', { name: '回复' })).toBeNull()
})

it.each(['临时群', '关联群'])('%s重入后冷启，三条原请求失效的操作只能核对或取消，清理恢复后仍受限', async (kind) => {
  const { host, bridge, room, result } = kind === '关联群' ? s3SpaceFixture() : { ...s3Fixture(), room: s3Group }
  const open = kind === '关联群' ? openS3Space : openS3Room
  const poll = observeS3Polling()
  host.room = { ...room, join_event_id: '$secondJoin', send: { ...room.send, state: 'rotating_keys' } }
  const expired = { ...queuedMessage, reason: 'REASON_INVALID_REQUEST' } as const
  const old = [
    { ...expired, operation_id: 'old-join' },
    { ...expired, operation_id: 'old-join-before-keys' },
    { ...expired, operation_id: 'old-join-edit', action: targetActions[0][1] },
  ]
  const queue: S3Operation[] = [
    { ...queuedMessage, operation_id: 'edit-control', state: 'sent', event_id: '$previous' },
    { ...queuedMessage, operation_id: 'cross-boundary-edit', action: targetActions[0][1], state: 'cancelled' },
    { ...queuedMessage, operation_id: 'editable-all', state: 'sent', event_id: currentMessage.event_id },
    { ...queuedMessage, operation_id: 'edit-control-all', action: targetActions[0][1], state: 'sent', event_id: '$edited' },
    ...old,
  ]
  host.operations = queue
  host.timeline = [{ ...currentMessage, operation_id: 'editable-all', edited: true }]
  bridge.clearRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.operations = []
    host.timeline = []
    host.revision++
    return result({ room_id, boundary_event_id: currentMessage.event_id })
  })
  bridge.restoreRoomHistory.mockImplementationOnce(async ({ room_id }) => {
    host.operations = queue
    host.timeline = [currentMessage]
    host.revision++
    return result({ room_id, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  function restrictedRows(count: number) {
    const rows = [...document.querySelectorAll<HTMLElement>('.s3-queue > li')]
    expect(rows).toHaveLength(count)
    for (const row of rows) {
      expect(within(row).getAllByRole('button').map((button) => button.textContent)).toEqual(['核对发送状态', '取消发送'])
      expect(row.querySelector('button:disabled')).toBeNull()
    }
    expect(screen.queryByText(/待重试|原编辑/)).toBeNull()
  }
  const first = render(<App bridge={bridge} />)
  await open()
  await screen.findByText(currentMessage.text)
  restrictedRows(3)
  click('清理本机历史')
  await act(async () => click('确认清理'))
  restrictedRows(0)
  first.unmount()
  render(<App bridge={bridge} />)
  await open()
  restrictedRows(0)
  await act(async () => click('恢复本机历史'))
  restrictedRows(3)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  bridge.sendChatOperation.mockImplementationOnce(async (input) => {
    const pending = { ...input, state: 'reconciling' } as const
    host.operations = [...queue, pending]
    host.revision++
    return result(pending)
  })
  click('撰写待发消息')
  fireEvent.change(screen.getByRole('textbox', { name: '待发消息' }), { target: { value: '重新入群后的新消息' } })
  await act(async () => click('加入发送队列'))
  const [fresh] = bridge.sendChatOperation.mock.calls[0]
  expect(fresh.action).toEqual({ kind: 'text', text: '重新入群后的新消息' })
  expect(old.map((item) => item.operation_id)).not.toContain(fresh.operation_id)
  restrictedRows(4)
  host.room = { ...room, join_event_id: '$secondJoin' }
  host.operations = [...queue, { ...fresh, state: 'sent', event_id: '$new' }]
  host.timeline = [{ ...currentMessage, event_id: '$new', operation_id: fresh.operation_id, text: '重新入群后的新消息' }, currentMessage]
  host.revision++
  await poll(2000)
  expect(screen.getByText('重新入群后的新消息')).toBeTruthy()
  restrictedRows(3)
  for (const [index, entry] of old.entries()) {
    const reads = bridge.listChatOperations.mock.calls.length
    await act(async () => fireEvent.click(screen.getAllByRole('button', { name: '核对发送状态' })[0]))
    expect(bridge.listChatOperations.mock.calls.length).toBeGreaterThan(reads)
    bridge.cancelChatOperation.mockImplementationOnce(async () => {
      const cancelled = { ...entry, state: 'cancelled' } as const
      host.operations = host.operations.map((item) => item.operation_id === entry.operation_id ? cancelled : item)
      host.revision++
      return result(cancelled)
    })
    await act(async () => fireEvent.click(screen.getAllByRole('button', { name: '取消发送' })[0]))
    expect(bridge.cancelChatOperation).toHaveBeenLastCalledWith({ session_generation: 42, operation_id: entry.operation_id })
    restrictedRows(old.length - index - 1)
  }
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it('冷启未决操作可核对到已发，同次加入的临时准入失败保留原 ID 重试', async () => {
  const { host, bridge, result } = s3Fixture()
  const pending = { ...queuedMessage, operation_id: 'unresolved', state: 'reconciling' } as const
  const retryable = { ...queuedMessage, reason: 'REASON_FORBIDDEN' } as const
  host.operations = [pending, retryable]
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '重试发送' })
  expect(screen.queryAllByRole('button', { name: '核对发送状态' })).toHaveLength(1)
  host.operations = [{ ...pending, state: 'sent', event_id: '$confirmed' }, retryable]
  host.revision++
  await act(async () => click('核对发送状态'))
  expect(screen.queryAllByRole('button', { name: '取消发送' })).toHaveLength(1)
  bridge.retryChatOperation.mockResolvedValueOnce(result({ ...retryable, state: 'sent', event_id: '$next' }))
  await act(async () => click('重试发送'))
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: retryable.operation_id })
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
})

it('换钥时重试只能按原 ID 排队，成员同步未完成时连排队也禁止', async () => {
  const { host, bridge, result } = s3Fixture()
  host.room = { ...s3Group, send: { state: 'rotating_keys', send_generation: 'next' } }
  host.operations = [{ room_id: s3Group.room_id, operation_id: 'pending-key', state: 'failed',
    action: { kind: 'text', text: '待换钥' }, reason: 'REASON_UNAVAILABLE' }]
  bridge.retryChatOperation.mockImplementation(async () => {
    host.room = { ...s3Group, send: { state: 'syncing_members', send_generation: 'later' } }
    host.revision++
    return result(host.operations[0])
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  const retry = await screen.findByRole('button', { name: '重试发送' })
  expect(retry.matches(':disabled')).toBe(true)
  fireEvent.click(retry)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  click('排队重试')
  await screen.findByText('正在同步成员，完成后可重试。')
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: 'pending-key' })
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(screen.queryByRole('button', { name: '排队重试' })).toBeNull()
  expect(screen.queryByRole('button', { name: '撰写待发消息' })).toBeNull()
  expect(retry.matches(':disabled')).toBe(true)
})

it.each(['成员缺失', '绑定缺失', '代次不一致', '仍在加载'])('关联群%s时阻止发送和重试，刷新授权后恢复', async (scenario) => {
  const { host, bridge, result, own, peer, binding } = s3SpaceFixture()
  host.operations = [{ room_id: host.room.room_id, operation_id: 'failed', action: { kind: 'text', text: '原消息' },
    state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  if (scenario === '成员缺失') bridge.listSpaceMembers.mockResolvedValue(result([peer]))
  if (scenario === '绑定缺失') bridge.listSpaceRooms.mockResolvedValue(result([]))
  if (scenario === '代次不一致') bridge.listSpaceRooms.mockResolvedValue(result([{ ...binding, send_generation: 'other' }]))
  if (scenario === '仍在加载') bridge.listSpaceMembers.mockImplementationOnce(() => new Promise(() => {}))
  render(<App bridge={bridge} />)
  await openS3Space()
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const field = screen.getByRole('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '禁止提交' } })
  fireEvent.submit(field.closest('form')!)
  fireEvent.click(retry)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  bridge.listSpaceMembers.mockResolvedValue(result([own, peer]))
  bridge.listSpaceRooms.mockResolvedValue(result([binding]))
  click('重新核实授权')
  await waitFor(() => expect(field.matches(':disabled')).toBe(false))
  expect(retry.matches(':disabled')).toBe(false)
})

it('服务离线但本地核心健康时按原 ID 入队，重新打开后只恢复同一项', async () => {
  const { host, bridge, result } = s3Fixture()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42, service: 'degraded' })
  bridge.sendChatOperation.mockImplementation(async (input) => {
    host.operations = [{ ...input, state: 'sending' }]
    return result(host.operations[0])
  })
  const first = render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  expect(field.matches(':disabled')).toBe(false)
  fireEvent.change(field, { target: { value: '离线写入' } })
  click('发送消息')
  await screen.findByText('消息发送中…')
  const original = bridge.sendChatOperation.mock.calls[0][0]
  expect(original.operation_id).toMatch(/^[a-f0-9-]{36}$/)
  first.unmount()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  bridge.retryChatOperation.mockImplementation(async ({ operation_id }) => {
    host.operations = [{ ...original, state: 'sent', event_id: '$received' }]
    host.timeline = [{ kind: 'message', operation_id, event_id: '$received', sender_mxid: account.mxid,
      text: '离线写入', edited: false, timestamp_ms: 1 }]
    return result(host.operations[0])
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '重试发送' }))
  await screen.findByText('离线写入')
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(screen.getAllByText('离线写入')).toHaveLength(1)
})

it.each(['error', 'unconfigured'] as const)('本地核心为 %s 时即使服务离线也禁止入队', async (localCore) => {
  const { bridge } = s3Fixture()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42, service: 'degraded', localCore })
  render(<App bridge={bridge} />)
  await openS3Room()
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it.each(['temporary_group', 'space_room'] as const)('中途断网后暂停远程轮询，跨多轮本机入队并在重连核实后按原 ID 重试 %s', async (kind) => {
  const { host, bridge, result, room } = s3SpaceFixture()
  const poll = observeS3Polling()
  const selected = kind === 'space_room' ? room : s3Group
  host.room = selected
  bridge.sendChatOperation.mockImplementation(async (input) => {
    host.operations.push({ ...input, state: 'sending' })
    return result(host.operations[0])
  })
  render(<App bridge={bridge} />)
  if (kind === 'space_room') await openS3Space()
  else await openS3Room()
  await screen.findByText('暂无消息')
  const field = screen.getByRole('textbox', { name: '消息' })
  expect(field.matches(':disabled')).toBe(false)
  const remote = [bridge.listRooms, bridge.listTimeline, bridge.listSpaceMembers, bridge.listSpaceRooms, bridge.listSpaceDepartures]
  const before = remote.map((request) => request.mock.calls.length)
  const localReads = bridge.listChatOperations.mock.calls.length
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42, service: 'error' })
  await poll(1000)
  const admissionFailure = { ok: false, session_generation: 42, revision: host.revision, reason: 'REASON_FORBIDDEN' } as const
  bridge.listRooms.mockResolvedValue(admissionFailure)
  bridge.listTimeline.mockResolvedValue(admissionFailure)
  await poll(2000)
  await poll(2000)
  expect(field.matches(':disabled')).toBe(false)
  fireEvent.change(field, { target: { value: '断网期间的消息' } })
  await act(async () => click('发送消息'))
  const original = bridge.sendChatOperation.mock.calls[0][0]
  expect(original).toMatchObject({ room_id: selected.room_id, operation_id: expect.stringMatching(/^[a-f0-9-]{36}$/) })
  host.operations = [{ ...original, state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  await poll(2000)
  expect(bridge.listChatOperations.mock.calls.length).toBeGreaterThan(localReads)
  expect(remote.map((request) => request.mock.calls.length)).toEqual(before)
  expect(screen.getByText('已离线，消息会在本机排队，重连并核验后发出。')).toBeTruthy()
  const retry = screen.getByRole('button', { name: '重试发送' })
  let resolveCheck!: () => void
  const check = new Promise<void>((resolve) => { resolveCheck = resolve })
  bridge.listRooms.mockImplementation(async () => {
    await check
    return result({ items: [selected], next_cursor: null })
  })
  bridge.listTimeline.mockImplementation(async () => result({ items: host.timeline, next_cursor: null }))
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(bridge.listRooms).toHaveBeenCalledTimes(before[0] + 1)
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  fireEvent.click(retry)
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  await act(async () => resolveCheck())
  expect(field.matches(':disabled')).toBe(false)
  bridge.retryChatOperation.mockImplementation(async ({ operation_id }) => {
    host.operations = [{ ...original, state: 'sent', event_id: '$reconnected' }]
    host.timeline = [{ kind: 'message', operation_id, event_id: '$reconnected', sender_mxid: account.mxid,
      text: '断网期间的消息', edited: false, timestamp_ms: 1 }]
    return result(host.operations[0])
  })
  fireEvent.click(retry)
  await screen.findByText('断网期间的消息')
  expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, operation_id: original.operation_id })
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(1)
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
})

it('同代 revision 为零的 stale_session 立即停止离线提交，旧代失效回包不影响新会话', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  host.revision = 12
  host.operations = [{ room_id: host.room.room_id, operation_id: 'original', action: { kind: 'text', text: '原消息' },
    state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  render(<App bridge={bridge} />)
  await openS3Room()
  const retry = await screen.findByRole('button', { name: '重试发送' })
  const field = screen.getByRole('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '未发送草稿' } })
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42, service: 'degraded' })
  await poll(1000)
  const stale = { ok: false, session_generation: 42, revision: 0, reason: 'stale_session' } as const
  bridge.listChatOperations.mockResolvedValueOnce({ ...stale, session_generation: 41 }).mockResolvedValueOnce(stale)
  await poll(2000)
  expect(field.matches(':disabled')).toBe(false)
  const previousReads = bridge.getSnapshot.mock.calls.length
  await poll(2000)
  fireEvent.submit(field.closest('form')!)
  fireEvent.click(retry)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  expect(bridge.getSnapshot.mock.calls.length).toBeGreaterThan(previousReads)
  expect(screen.getByText(/聊天会话已失效/)).toBeTruthy()
  expect(screen.queryByText(/消息会在本机排队/)).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
  expect(screen.queryByRole('textbox', { name: '消息' })).toBeNull()
  const reads = bridge.listChatOperations.mock.calls.length
  await poll(2000)
  expect(bridge.listChatOperations).toHaveBeenCalledTimes(reads)
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 43 })
  bridge.listRooms.mockResolvedValue({ ...result({ items: [host.room], next_cursor: null }), session_generation: 43 })
  bridge.listChatOperations.mockResolvedValue({ ...result({ items: [], next_cursor: null }), session_generation: 43 })
  await poll(1000)
  await openS3Room()
  const next = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  expect(next.value).toBe('')
  expect(next.matches(':disabled')).toBe(false)
  bridge.listRooms.mockResolvedValueOnce(stale)
  await poll(2000)
  expect(next.matches(':disabled')).toBe(false)
  expect(screen.queryByText(/聊天会话已失效/)).toBeNull()
})

it.each(['拒绝准入', '成员资格撤销', '绑定冻结'])('重连等待关联群逐项复核，%s后再次离线也不能提交', async (reason) => {
  const { host, bridge, result, peer, binding } = s3SpaceFixture()
  const poll = observeS3Polling()
  host.operations = [{ room_id: host.room.room_id, operation_id: 'failed', action: { kind: 'text', text: '原消息' },
    state: 'failed', reason: 'REASON_UNAVAILABLE' }]
  render(<App bridge={bridge} />)
  await openS3Space()
  const field = screen.getByRole('textbox', { name: '消息' })
  const retry = await screen.findByRole('button', { name: '重试发送' })
  fireEvent.change(field, { target: { value: '不能发出' } })
  const offline = { ...ready, account, sessionGeneration: 42, service: 'error' } as const
  bridge.getSnapshot.mockResolvedValue(offline)
  await poll(1000)
  expect(field.matches(':disabled')).toBe(false)
  let finish!: () => void
  const pending = new Promise<void>((resolve) => { finish = resolve })
  if (reason === '拒绝准入') bridge.listRooms.mockImplementation(async () => {
    await pending
    return { ok: false, session_generation: 42, revision: host.revision, reason: 'REASON_FORBIDDEN' }
  })
  if (reason === '成员资格撤销') bridge.listSpaceMembers.mockImplementation(async () => {
    await pending
    return result([peer])
  })
  if (reason === '绑定冻结') bridge.listSpaceRooms.mockImplementation(async () => {
    await pending
    return result([{ ...binding, frozen: true }])
  })
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
  await poll(1000)
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  await act(async () => finish())
  expect(field.matches(':disabled')).toBe(true)
  bridge.getSnapshot.mockResolvedValue(offline)
  await poll(1000)
  await poll(2000)
  expect(field.matches(':disabled')).toBe(true)
  expect(retry.matches(':disabled')).toBe(true)
  fireEvent.submit(field.closest('form')!)
  fireEvent.click(retry)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
})

it('离线期间只允许沿用网络暂不可用前的会话，授权失效后不再沿用', async () => {
  const { host, bridge, result } = s3Fixture()
  const poll = observeS3Polling()
  const offline = { ok: false, session_generation: 42, revision: 1, reason: 'REASON_UNAVAILABLE' } as const
  let finish!: () => void
  const pending = new Promise<void>((resolve) => { finish = resolve })
  bridge.listRooms.mockResolvedValueOnce(result({ items: [host.room], next_cursor: null }))
    .mockImplementationOnce(async () => { await pending; return offline })
    .mockResolvedValueOnce({ ...offline, reason: 'REASON_FORBIDDEN' }).mockResolvedValue(offline)
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole('textbox', { name: '消息' })
  await poll(2000)
  bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42, service: 'degraded' })
  await poll(1000)
  await act(async () => finish())
  await screen.findByRole('button', { name: '重试读取会话' }, { timeout: 3500 })
  expect(field.matches(':disabled')).toBe(false)
  await act(async () => click('重试读取会话'))
  expect(field.matches(':disabled')).toBe(true)
  await act(async () => click('重试读取会话'))
  expect(field.matches(':disabled')).toBe(true)
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
})

it('先检查并确认同一名片，再发私聊邀请，双向确认前保留禁发', async () => {
  const { host, bridge, result } = s3Fixture()
  const peer = '@peer:matrix.example'
  const card = { mxid: peer, master_key_fingerprint: 'independent-fingerprint' }
  const uri = 'evernet://contact?v=1&mxid=%40peer%3Amatrix.example&mk=independent-fingerprint'
  bridge.inspectContactCard.mockImplementation(async () => result(card))
  bridge.verifyContact.mockImplementation(async () => result(null))
  bridge.startDirectChat.mockImplementation(async () => {
    host.room = { room_id: '!dm', kind: 'dm', name: '新私聊', peer_mxid: peer,
      membership: 'joined', join_event_id: '$ownJoin', trust: { state: 'pending_join', invite_event_id: '$peerInvite' },
      unread: s3Unread }
    host.revision++
    return result({ room_id: '!dm', invite_event_id: '$peerInvite', inviter_mxid: account.mxid, invitee_mxid: peer })
  })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  click('名片与私聊')
  const contact = within(await screen.findByRole('dialog', { name: '名片与私聊' }))
  fireEvent.change(contact.getByLabelText('对方名片链接'), { target: { value: uri } })
  fireEvent.click(contact.getByRole('button', { name: '查看指纹' }))
  expect(await contact.findByText(card.master_key_fingerprint)).toBeTruthy()
  expect(bridge.verifyContact).not.toHaveBeenCalled()
  expect(bridge.startDirectChat).not.toHaveBeenCalled()
  fireEvent.click(contact.getByRole('button', { name: '确认指纹一致' }))
  fireEvent.click(await contact.findByRole('button', { name: '发送私聊邀请' }))
  expect(await screen.findByText('等待对方接受私聊邀请。')).toBeTruthy()
  expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(true)
  expect(bridge.inspectContactCard).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, uri })
  expect(bridge.verifyContact).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, contact: card })
  expect(bridge.startDirectChat).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, mxid: peer })
  if (host.room.kind !== 'dm') throw new Error('Expected a direct room')
  host.room = { ...host.room, trust: { state: 'verified', invite_event_id: '$peerInvite', join_event_id: '$peerJoin' } }
  host.revision++
  await waitFor(() => expect(screen.getByRole('textbox', { name: '消息' }).matches(':disabled')).toBe(false), { timeout: 3000 })
})

it('等待入群时用本次核验回执放行接受，换邀请后回到核验前', async () => {
  const { host, bridge, result } = s3Fixture()
  const peer = '@peer:matrix.example'
  const invited = (invite_event_id: '$oldDirect' | '$newDirect'): S3Room => ({
    room_id: '!peer-dm', kind: 'dm', name: '待核验私聊', peer_mxid: peer, membership: 'invited',
    invite_event_id, unread: s3Unread, trust: { state: 'pending_verification', local_verified: false, peer_confirmed: false, invite_event_id },
  })
  host.room = invited('$oldDirect')
  bridge.inspectContactCard.mockImplementation(async () => result({ mxid: peer, master_key_fingerprint: 'fresh-fingerprint' }))
  bridge.verifyContact.mockImplementation(async () => result(null))
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: /待核验私聊/ }))
  const accept = screen.getByRole('button', { name: '接受邀请' })
  expect(accept.matches(':disabled')).toBe(true)
  click('核验对方名片')
  const contact = within(await screen.findByRole('dialog', { name: '核验名片' }))
  fireEvent.change(contact.getByLabelText('对方名片链接'), { target: { value: 'evernet://contact?v=1&mxid=peer&mk=fixture' } })
  fireEvent.click(contact.getByRole('button', { name: '查看指纹' }))
  fireEvent.click(await contact.findByRole('button', { name: '确认指纹一致' }))
  fireEvent.click(await contact.findByRole('button', { name: '完成' }))
  expect(accept.matches(':disabled')).toBe(false)
  host.room = invited('$newDirect')
  host.revision++
  fireEvent.click(accept)
  expect(await screen.findByText(/所选邀请已变更/)).toBeTruthy()
  expect(bridge.acceptRoomInvite).not.toHaveBeenCalled()
  fireEvent.click(await screen.findByRole('button', { name: '选择当前邀请' }))
  expect(screen.getByRole('button', { name: '接受邀请' }).matches(':disabled')).toBe(true)
})

it.each(['关闭事件前', '关闭事件后'])('Esc 关闭核验名片，%s移到接受邀请都不会被下一帧抢走焦点', async (timing) => {
  const { host, bridge, result } = s3Fixture()
  const invite = { room_id: verifiedDirect.room_id, invite_event_id: verifiedDirect.trust.invite_event_id }
  host.room = { ...invite, name: '向导私聊', kind: 'dm', peer_mxid: verifiedDirect.peer_mxid, membership: 'invited',
    unread: s3Unread, trust: { state: 'pending_verification', local_verified: false, peer_confirmed: false } }
  bridge.inspectContactCard.mockResolvedValue(result({ mxid: verifiedDirect.peer_mxid, master_key_fingerprint: 'fixture' }))
  bridge.verifyContact.mockResolvedValue(result(null))
  bridge.acceptRoomInvite.mockResolvedValue(result(verifiedDirect))
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: /向导私聊/ }))
  const trigger = screen.getByRole('button', { name: '核验对方名片' })
  const accept = screen.getByRole('button', { name: '接受邀请' })
  trigger.focus()
  fireEvent.click(trigger)
  const dialog = screen.getByRole<HTMLDialogElement>('dialog', { name: '核验名片' })
  fireEvent.change(within(dialog).getByLabelText('对方名片链接'), { target: { value: 'evernet://contact?v=1&mxid=peer&mk=fixture' } })
  await act(async () => click('查看指纹'))
  await act(async () => click('确认指纹一致'))
  expect(document.activeElement).toBe(within(dialog).getByRole('button', { name: '完成' }))
  const closed = new Promise((resolve) => dialog.addEventListener('close', resolve, { once: true }))
  act(() => escapeDialog(dialog))
  expect(document.activeElement).toBe(trigger)
  if (timing === '关闭事件前') accept.focus()
  await act(async () => { await closed })
  if (timing === '关闭事件后') accept.focus()
  await new Promise(requestAnimationFrame)
  expect(document.activeElement).toBe(accept)
  await act(async () => fireEvent.click(accept))
  expect(bridge.acceptRoomInvite).toHaveBeenCalledExactlyOnceWith({ ...invite, session_generation: 42 })
})

it('接受私聊后等到房间同步确认才可发送，换根后再次禁发', async () => {
  const { host, bridge, result } = s3Fixture()
  const direct = { room_id: '!dm', kind: 'dm', name: '向导私聊', peer_mxid: '@peer:matrix.example', unread: s3Unread } as const
  const events = { invite_event_id: '$invite', join_event_id: '$join' } as const
  const joined = { ...direct, membership: 'joined', join_event_id: events.join_event_id } as const
  host.room = { ...direct, membership: 'invited', invite_event_id: events.invite_event_id,
    trust: { state: 'pending_verification', local_verified: true, peer_confirmed: false } }
  bridge.acceptRoomInvite.mockImplementation(async () => {
    host.room = { ...joined, trust: { state: 'pending_join_confirmation', ...events } }
    host.revision++
    return result(host.room)
  })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: /向导私聊/ }))
  click('接受邀请')
  const waiting = '等待双方完成名片核验和加入确认。'
  await screen.findByText(waiting)
  const input = screen.getByRole('textbox', { name: '消息' })
  expect(input.matches(':disabled')).toBe(true)
  const reads = bridge.listRooms.mock.calls.length
  host.room = { ...joined, trust: { state: 'verified', ...events } }
  host.revision++
  await waitFor(() => expect(screen.queryByText(waiting)).toBeNull(), { timeout: 3500 })
  expect(bridge.listRooms.mock.calls.length).toBeGreaterThan(reads)
  expect(input.matches(':enabled')).toBe(true)
  host.room = { ...joined, trust: { state: 'invalidated', reason: 'key_changed' } }
  host.revision++
  await screen.findByText('对方主公钥已变更，请重新双向核验名片。', {}, { timeout: 3500 })
  expect(input.matches(':disabled')).toBe(true)
}, 7500)

it('空间邀请链接和二维码有独立标签，页面二维码可序列化为合法 SVG', async () => {
  const { bridge, result } = s3Fixture()
  const space = { spaceId: 'space-a', name: '雪线空间' }
  bridge.listSpaces.mockResolvedValue(ok([space]))
  bridge.listSpaceMembers.mockImplementation(async () => result([{ mxid: account.mxid, membership_id: 'mine', role: 'owner' }]))
  bridge.createS3SpaceInvite.mockImplementation(async () => result({
    invite_id: 'created', code: 'other-code', max_uses: 1, created_at: new Date().toISOString(),
    expires_at: new Date(Date.now() + 604_800_000).toISOString(),
  }))
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: space.name }))
  fireEvent.click(await screen.findByRole('button', { name: '空间邀请' }))
  const dialog = within(screen.getByRole('dialog', { name: '空间邀请' }))
  fireEvent.click(dialog.getByRole('button', { name: '创建空间邀请' }))
  fireEvent.click(dialog.getByRole('button', { name: '生成邀请' }))
  const image = await dialog.findByRole('img', { name: '空间邀请链接二维码' })
  expect(bridge.createS3SpaceInvite).toHaveBeenCalledExactlyOnceWith({
    session_generation: 42, space_id: space.spaceId, options: { max_uses: 1, ttl_seconds: 604800 },
  })
  expect(dialog.getByRole('textbox', { name: '空间邀请链接' })).toHaveProperty('value', 'evernet://space-invite?v=1&code=other-code')
  const svg = new XMLSerializer().serializeToString(image)
  const parsed = new DOMParser().parseFromString(svg, 'image/svg+xml')
  expect(parsed.documentElement.localName).toBe('svg')
  expect(parsed.documentElement.namespaceURI).toBe('http://www.w3.org/2000/svg')
  expect(parsed.querySelector('path')?.getAttribute('d')).toBe(image.querySelector('path')!.getAttribute('d'))
})

it('四种操作丢回包时重提原 ID 与原动作，回显后只显示权威时间线', async () => {
  const { host, bridge, result } = s3Fixture()
  host.timeline = [{ event_id: '$target', kind: 'message', text: '原消息', edited: false, sender_mxid: account.mxid, timestamp_ms: 1 }]
  bridge.sendChatOperation.mockImplementation(async (input) => {
    const previous = bridge.sendChatOperation.mock.calls.filter(([call]) => call.operation_id === input.operation_id).length
    if (previous === 1) throw new Error('lost IPC reply')
    host.revision++
    return result({ ...input, state: 'sent', event_id: '$sent' })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText('原消息')
  const expected: S3ChatAction[] = [
    { kind: 'text', text: '文字' },
    { kind: 'reply', target_event_id: '$target', text: '回复正文' },
    { kind: 'edit', target_event_id: '$target', text: '编辑正文' },
    { kind: 'redact', target_event_id: '$target' },
  ]
  for (const action of expected) {
    if (action.kind === 'reply') click('回复')
    if (action.kind === 'edit') click('编辑')
    if (action.kind === 'redact') {
      click('撤回')
      fireEvent.click(within(await screen.findByRole('dialog', { name: '撤回消息' })).getByRole('button', { name: '确认撤回' }))
    } else {
      fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: action.text } })
      click('发送消息')
    }
    fireEvent.click(await screen.findByRole('button', { name: '重试发送' }))
    await waitFor(() => expect(bridge.sendChatOperation.mock.calls.filter(([call]) => call.action.kind === action.kind)).toHaveLength(2))
    const [first, second] = bridge.sendChatOperation.mock.calls.filter(([call]) => call.action.kind === action.kind).map(([call]) => call)
    expect(first).toMatchObject({ session_generation: 42, action, room_id: s3Group.room_id, operation_id: expect.any(String) })
    expect(second).toEqual(first)
    await waitFor(() => expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull())
  }
  expect(new Set(bridge.sendChatOperation.mock.calls.map(([input]) => input.operation_id)).size).toBe(4)
  expect(screen.getAllByText('原消息')).toHaveLength(1)
})

it('清理失败时保留草稿和丢回包的原操作，仍可用同一 ID 重试', async () => {
  const { host, bridge, result } = s3Fixture()
  host.timeline = [{ event_id: '$original', kind: 'message', text: '已确认正文', sender_mxid: account.mxid, timestamp_ms: 1, edited: false }]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply')).mockImplementation(async (input) =>
    result({ ...input, state: 'sent', event_id: '$sent' }))
  bridge.clearRoomHistory.mockResolvedValue({ ok: false, reason: 'REASON_FORBIDDEN', session_generation: 42, revision: host.revision })
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  fireEvent.change(field, { target: { value: '丢失回包' } })
  click('发送消息')
  await screen.findByRole('button', { name: '重试发送' })
  fireEvent.change(field, { target: { value: '下一条草稿' } })
  click('清理本机历史')
  click('确认清理')
  const dialog = within(screen.getByRole('dialog', { name: '清理本机历史' }))
  await dialog.findByRole('alert')
  fireEvent.click(dialog.getByRole('button', { name: '取消' }))
  await screen.findByText('已确认正文')
  expect(field.value).toBe('下一条草稿')
  click('重试发送')
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(2)
  expect(bridge.sendChatOperation.mock.calls[1]).toEqual(bridge.sendChatOperation.mock.calls[0])
  await waitFor(() => expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull())
})

it.each(['成功', '失败'])('清理未完成时切房再返回仍锁定原房间，迟到的%s回包不影响其他房间和后续操作', async (outcome) => {
  const { bridge, result } = s3Fixture()
  const second = { ...s3Group, room_id: '!second', name: '另一间群聊' }
  bridge.listRooms.mockResolvedValue(result({ items: [s3Group, second], next_cursor: null }))
  let finish!: () => void
  const pending = new Promise<void>((resolve) => { finish = resolve })
  bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => {
    await pending
    return outcome === '成功' ? result({ room_id, boundary_event_id: null }) :
      { ok: false, reason: 'REASON_FORBIDDEN', revision: 1, session_generation: 42 }
  })
  bridge.sendChatOperation.mockRejectedValue(new Error('lost IPC reply'))
  render(<App bridge={bridge} />)
  await openS3Room()
  const field = () => screen.getByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
  const write = (value: string) => fireEvent.change(field(), { target: { value } })
  write('清理前的操作')
  await act(async () => click('发送消息'))
  write('清理前的草稿')
  click('清理本机历史')
  click('确认清理')
  click('取消')
  click(second.name)
  expect(field().matches(':disabled')).toBe(false)
  write('其他房间的操作')
  await act(async () => click('发送消息'))
  write('其他房间的草稿')
  click(s3Group.name)
  expect(field().matches(':disabled')).toBe(true)
  expect(screen.getByRole('button', { name: '重试发送' }).matches(':disabled')).toBe(true)
  expect(screen.getByRole('button', { name: '清理本机历史' }).matches(':disabled')).toBe(true)
  fireEvent.submit(field().closest('form')!)
  click('恢复本机历史')
  expect(bridge.restoreRoomHistory).not.toHaveBeenCalled()
  expect(bridge.sendChatOperation).toHaveBeenCalledTimes(2)
  await act(async () => finish())
  expect(field().matches(':disabled')).toBe(false)
  expect(bridge.clearRoomHistory).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: s3Group.room_id })
  if (outcome === '成功') {
    expect(field().value).toBe('')
    expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
    write('清理后的操作')
    await act(async () => click('发送消息'))
    write('清理后的草稿')
  } else {
    expect(field().value).toBe('清理前的草稿')
  }
  click(second.name)
  expect(field().value).toBe('其他房间的草稿')
  await act(async () => click('重试发送'))
  expect(bridge.sendChatOperation.mock.calls.at(-1)).toEqual(bridge.sendChatOperation.mock.calls[1])
  click(s3Group.name)
  expect(field().value).toBe(outcome === '成功' ? '清理后的草稿' : '清理前的草稿')
  await act(async () => click('重试发送'))
  expect(bridge.sendChatOperation.mock.calls.at(-1)).toEqual(bridge.sendChatOperation.mock.calls[outcome === '成功' ? 2 : 0])
})

it('失败回复的目标在下一页时可先取消，核实可读前不能重试', async () => {
  const { host, bridge, result } = s3Fixture()
  const earlier = { event_id: '$earlier', kind: 'message', text: '上一页正文', edited: false,
    timestamp_ms: 1, sender_mxid: account.mxid } as const
  host.operations = ['cancel', 'retry'].map((operation_id) => ({ room_id: s3Group.room_id, operation_id,
    action: { kind: 'reply', target_event_id: earlier.event_id, text: '未核实回复正文' }, state: 'failed', reason: 'REASON_UNAVAILABLE' }))
  bridge.listTimeline.mockImplementation(async ({ cursor }) => cursor === 'older' ?
    result({ items: [earlier], next_cursor: null }) : result({ items: [], next_cursor: 'older' }))
  bridge.cancelChatOperation.mockImplementation(async () => result({ ...host.operations[0], state: 'cancelled', event_id: undefined }))
  bridge.retryChatOperation.mockImplementation(async () => result({ ...host.operations[1], state: 'sent', event_id: '$sent' }))
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '加载较早消息' })
  expect(screen.queryByText('未核实回复正文')).toBeNull()
  const cancel = screen.getAllByRole('button', { name: '取消发送' })
  expect(cancel).toHaveLength(2)
  const retry = screen.getAllByRole('button', { name: '重试发送' })
  expect(retry.every((button) => button.matches(':disabled'))).toBe(true)
  fireEvent.click(retry[1])
  expect(bridge.retryChatOperation).not.toHaveBeenCalled()
  fireEvent.click(cancel[0])
  await screen.findByText('已取消发送。')
  expect(bridge.cancelChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: 'cancel', session_generation: 42 })
  click('加载较早消息')
  await screen.findByText('上一页正文')
  expect(bridge.listTimeline).toHaveBeenCalledWith({ cursor: 'older', room_id: s3Group.room_id,
    limit: 12, max_bytes: 96 * 1024, session_generation: 42 })
  click('重试发送')
  await waitFor(() => expect(bridge.retryChatOperation).toHaveBeenCalledExactlyOnceWith({ operation_id: 'retry', session_generation: 42 }))
  expect(screen.queryByText('未核实回复正文')).toBeNull()
})

it('Esc 取消清理后立即重开，前一次的关闭事件不影响新的确认框', async () => {
  const { bridge } = s3Fixture()
  render(<App bridge={bridge} />)
  await openS3Room()
  const clear = screen.getByRole('button', { name: '清理本机历史' })
  clear.focus()
  fireEvent.click(clear)
  const first = screen.getByRole<HTMLDialogElement>('dialog', { name: '清理本机历史' })
  expect(document.activeElement).toBe(within(first).getByRole('button', { name: '取消' }))
  const closed = new Promise((resolve) => first.addEventListener('close', resolve, { once: true }))
  act(() => escapeDialog(first))
  expect(document.activeElement).toBe(clear)
  fireEvent.click(clear)
  await act(async () => { await closed })
  const reopened = screen.getByRole('dialog', { name: '清理本机历史' })
  expect(document.activeElement).toBe(within(reopened).getByRole('button', { name: '取消' }))
  expect(bridge.clearRoomHistory).not.toHaveBeenCalled()
})

it('确认清理后焦点回到触发按钮，下一帧不会抢走恢复按钮的焦点', async () => {
  const { bridge, result } = s3Fixture()
  bridge.clearRoomHistory.mockImplementation(async ({ room_id }) => result({ room_id, boundary_event_id: null }))
  render(<App bridge={bridge} />)
  await openS3Room()
  const clear = screen.getByRole('button', { name: '清理本机历史' })
  const restore = screen.getByRole('button', { name: '恢复本机历史' })
  clear.focus()
  fireEvent.click(clear)
  await act(async () => click('确认清理'))
  expect(bridge.clearRoomHistory).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, room_id: s3Group.room_id })
  expect(document.activeElement).toBe(clear)
  restore.focus()
  await new Promise(requestAnimationFrame)
  expect(document.activeElement).toBe(restore)
})

it('设备 A 同步设备 B 的撤回后，清理并重启仅恢复另一条授权消息', async () => {
  const deviceA = s3Fixture()
  const deviceB = s3Fixture()
  deviceB.bridge.getSnapshot.mockResolvedValue({ ...ready, account: { ...account, deviceId: 'DEVICE_B' }, sessionGeneration: 42 })
  const withdrawn = { event_id: '$withdrawn', sender_mxid: account.mxid, timestamp_ms: 2 } as const
  const legitimate = { event_id: '$legitimate', sender_mxid: account.mxid, timestamp_ms: 1,
    kind: 'message', edited: false, text: '另一条授权消息' } as const
  const original = { ...withdrawn, kind: 'message', text: '旧原文', edited: false } as const
  const edited = { ...original, text: '旧编辑', edited: true }
  deviceA.host.timeline = [edited, legitimate]
  deviceB.host.timeline = [edited, legitimate]
  deviceB.bridge.sendChatOperation.mockImplementation(async ({ operation_id, room_id, action }) => {
    const redacted = { ...withdrawn, kind: 'redacted' } as const
    deviceB.host.timeline = [redacted, legitimate]
    deviceA.host.timeline = [redacted, legitimate]
    deviceB.host.revision++
    deviceA.host.revision++
    return deviceB.result({ operation_id, room_id, action, state: 'sent', event_id: '$withdrawal' })
  })
  deviceA.bridge.clearRoomHistory.mockImplementation(async () => {
    deviceA.host.timeline = []
    deviceA.host.revision++
    return deviceA.result({ room_id: s3Group.room_id, boundary_event_id: '$withdrawn' })
  })
  const first = render(<App bridge={deviceA.bridge} />)
  await openS3Room()
  expect(await within(first.container).findByText('旧编辑')).toBeTruthy()
  const second = render(<App bridge={deviceB.bridge} />)
  const other = within(second.container)
  fireEvent.click(await other.findByRole('button', { name: '私聊' }))
  fireEvent.click(await other.findByRole('button', { name: s3Group.name }))
  const deviceBMessage = (await other.findByText('旧编辑')).closest('li')!
  fireEvent.click(within(deviceBMessage).getByRole('button', { name: '撤回' }))
  fireEvent.click(within(await other.findByRole('dialog', { name: '撤回消息' })).getByRole('button', { name: '确认撤回' }))
  await waitFor(() => expect(deviceB.bridge.sendChatOperation).toHaveBeenCalledWith(expect.objectContaining({
    action: { kind: 'redact', target_event_id: '$withdrawn' },
  })))
  second.unmount()
  expect(await screen.findByText('消息已撤回', {}, { timeout: 3500 })).toBeTruthy()
  click('清理本机历史')
  fireEvent.click(within(await screen.findByRole('dialog', { name: '清理本机历史' })).getByRole('button', { name: '确认清理' }))
  await waitFor(() => expect(screen.queryByText(legitimate.text)).toBeNull())
  first.unmount()

  const restarted = s3Fixture()
  restarted.host.operations = [
    { operation_id: 'old-text', room_id: s3Group.room_id, state: 'sent', event_id: '$withdrawn', action: { kind: 'text', text: '旧原文' } },
    { operation_id: 'old-edit', room_id: s3Group.room_id, state: 'failed', reason: 'REASON_FORBIDDEN',
      action: { kind: 'edit', target_event_id: '$withdrawn', text: '旧编辑' } },
  ]
  restarted.bridge.restoreRoomHistory.mockImplementation(async () => {
    restarted.host.timeline = [legitimate]
    restarted.host.revision++
    return restarted.result({ room_id: s3Group.room_id, key_recovery: 'restored_from_backup',
      ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  render(<App bridge={restarted.bridge} />)
  await openS3Room()
  click('恢复本机历史')
  expect(await screen.findByText('已从备份恢复密钥')).toBeTruthy()
  expect(screen.getByText('密文存在且已解密')).toBeTruthy()
  expect(await screen.findByText(legitimate.text)).toBeTruthy()
  expect(screen.queryByText(/旧原文|旧编辑/)).toBeNull()
  expect(screen.queryByRole('button', { name: '重试发送' })).toBeNull()
}, 10_000)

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

it('只写私密读标记，旧修订和旧会话的回包不能恢复未读角标', async () => {
  const { host, bridge, result } = s3Fixture()
  const latest = { event_id: '$visible', sender_mxid: '@other:matrix.example', kind: 'message',
    timestamp_ms: 1, text: '可读消息', edited: false } as const
  host.room = { ...s3Group, unread: { unread_count: 2, last_read_event_id: null } }
  host.timeline = [latest]
  const oldRooms = result({ items: [host.room], next_cursor: null })
  let release!: (data: typeof oldRooms) => void
  bridge.listRooms.mockResolvedValueOnce(oldRooms).mockImplementationOnce(() => new Promise((resolve) => { release = resolve }))
  vi.spyOn(document, 'hasFocus').mockReturnValue(true)
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  bridge.markReadPrivately.mockImplementation(async () => {
    host.revision++
    return result({ unread_count: 0, last_read_event_id: latest.event_id })
  })
  render(<App bridge={bridge} />)
  await waitFor(() => expect(screen.getByRole('button', { name: '私聊' }).hasAttribute('aria-describedby')).toBe(true))
  fireEvent.click(screen.getByRole('button', { name: '私聊' }))
  await screen.findByText(latest.text)
  await waitFor(() => expect(bridge.markReadPrivately).toHaveBeenCalledExactlyOnceWith({
    session_generation: 42, room_id: s3Group.room_id, event_id: latest.event_id,
  }))
  await waitFor(() => expect(screen.queryByLabelText('2 条未读')).toBeNull())
  await waitFor(() => expect(release).toBeTypeOf('function'))
  await act(async () => release({ ...oldRooms, session_generation: 41, revision: 999 }))
  expect(screen.queryByLabelText('2 条未读')).toBeNull()
  bridge.listRooms.mockResolvedValue(oldRooms)
  await waitFor(() => expect(bridge.listRooms).toHaveBeenCalledTimes(3), { timeout: 3000 })
  expect(screen.queryByLabelText('2 条未读')).toBeNull()
}, 7500)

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

function mockBridge(initial: Partial<Snapshot> = {}) {
  const snapshot = { ...ready, ...initial }
  function authenticate(..._args: string[]) {
    snapshot.account = account
    return Promise.resolve(account)
  }
  return {
    getSnapshot: vi.fn(async () => ({ ...snapshot })),
    retry: vi.fn(async () => ({ ...snapshot, checking: true })),
    getSanitizedDiagnostics: vi.fn(async () => ({ ...ready, service: 'degraded' as const,
      rustVersion: '0.1.0', protocolVersion: 'file:///private/token', rawStderr: '/private/token' })),
    setCustomHomeserver: vi.fn(async (url: string) => {
      snapshot.homeserver = { ...snapshot.homeserver, customUrl: url, effectiveUrl: url, registrationMode: 'unknown' }
      snapshot.serverConfigInvalid = false
      return { ...snapshot }
    }),
    clearCustomHomeserver: vi.fn(async () => {
      snapshot.homeserver = { ...snapshot.homeserver, customUrl: '', effectiveUrl: snapshot.homeserver.defaultUrl, registrationMode: 'unknown' }
      snapshot.serverConfigInvalid = !snapshot.homeserver.effectiveUrl
      return { ...snapshot }
    }),
    probeHomeserver: vi.fn(async () => ({ ...snapshot })),
    signIn: vi.fn(authenticate),
    signUp: vi.fn(authenticate),
    signUpWithToken: vi.fn(authenticate),
    signOut: vi.fn(async () => { snapshot.account = null }),
    requestSelfVerification: vi.fn(),
    acceptVerification: vi.fn(),
    startSasVerification: vi.fn(),
    confirmSasVerification: vi.fn(),
    mismatchSasVerification: vi.fn(),
    cancelVerification: vi.fn(),
    dismissFirstDeviceRecoveryPrompt: vi.fn(async () => {
      if (snapshot.account) snapshot.account = { ...snapshot.account, needsRecoveryPrompt: false }
      return { ...snapshot }
    }),
    setupRecoveryKey: vi.fn(),
    resetRecoveryKey: vi.fn(),
    claimOneTimeRecoveryKey: vi.fn(),
    recoverWithKey: vi.fn(),
    resetCryptoIdentity: vi.fn(),
    listDevices: vi.fn(async (): Promise<DeviceInfo[]> => []),
    deleteDevice: vi.fn(),
  } satisfies BootstrapBridge
}

function click(name: string) {
  fireEvent.click(screen.getByRole('button', { name }))
}

function ok<Value>(value: Value): S2Result<Value> {
  return { ok: true, value }
}

function mockS2Bridge() {
  const unimplemented = async () => ({ ok: false, reason: 'REASON_UNAVAILABLE' }) as const
  return {
    ...mockBridge({ account }),
    getS2Registration: vi.fn<S2Bridge['getS2Registration']>().mockResolvedValue(ok({ state: 'registered', deviceRef: 'this-device' })),
    registerS2Device: vi.fn<S2Bridge['registerS2Device']>(unimplemented),
    getNetworkStatus: vi.fn<S2Bridge['getNetworkStatus']>().mockResolvedValue(ok({ state: 'online', relayUrl: null })),
    listSpaces: vi.fn<S2Bridge['listSpaces']>().mockResolvedValue(ok([])),
    listServices: vi.fn<S2Bridge['listServices']>().mockResolvedValue(ok([])),
    listGrants: vi.fn<S2Bridge['listGrants']>().mockResolvedValue(ok([])),
    revokeS2Device: vi.fn<S2Bridge['revokeS2Device']>(unimplemented),
    createSpace: vi.fn<S2Bridge['createSpace']>(unimplemented),
    createSpaceInvite: vi.fn<S2Bridge['createSpaceInvite']>(unimplemented),
    joinSpace: vi.fn<S2Bridge['joinSpace']>(unimplemented),
    publishService: vi.fn<S2Bridge['publishService']>(unimplemented),
    closeService: vi.fn<S2Bridge['closeService']>(unimplemented),
    createSource: vi.fn<S2Bridge['createSource']>(unimplemented),
    revokeSource: vi.fn<S2Bridge['revokeSource']>(unimplemented),
    requestGrant: vi.fn<S2Bridge['requestGrant']>(unimplemented),
    approveGrant: vi.fn<S2Bridge['approveGrant']>(unimplemented),
    revokeGrant: vi.fn<S2Bridge['revokeGrant']>(unimplemented),
    connectService: vi.fn<S2Bridge['connectService']>(unimplemented),
    disconnectService: vi.fn<S2Bridge['disconnectService']>(unimplemented),
    setRelay: vi.fn<S2Bridge['setRelay']>(unimplemented),
  } satisfies S2Bridge
}

let width: number
let resize: () => void
let writeText: ReturnType<typeof vi.fn>
const overrides: [object, PropertyKey][] = [
  [HTMLElement.prototype, 'scrollIntoView'],
  [HTMLElement.prototype, 'showPopover'],
  [HTMLDialogElement.prototype, 'showModal'],
  [HTMLDialogElement.prototype, 'close'],
  [navigator, 'clipboard'],
  [document, 'execCommand'],
]
const originalDescriptors = overrides.map(([target, key]) => Object.getOwnPropertyDescriptor(target, key))
const returnFocus = new WeakMap<HTMLDialogElement, Element | null>()

// JSDOM has no modal top layer or default Escape behavior. Chromium exercises those separately.
function escapeDialog(dialog: HTMLDialogElement) {
  if (dialog.dispatchEvent(new Event('cancel', { cancelable: true }))) dialog.close()
}

beforeEach(() => {
  localStorage.clear()
  width = 1280
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 0, width, 800))
  vi.stubGlobal('ResizeObserver', class {
    constructor(callback: () => void) { resize = callback }
    observe() {}
    unobserve() {}
    disconnect() {}
  })
  vi.stubGlobal('CSS', { supports: () => false })
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', { configurable: true, value: vi.fn() })
  Object.defineProperties(HTMLDialogElement.prototype, {
    showModal: { configurable: true, value(this: HTMLDialogElement) {
      returnFocus.set(this, document.activeElement)
      this.open = true
      this.querySelector<HTMLElement>('button, input')?.focus()
    } },
    close: { configurable: true, value(this: HTMLDialogElement) {
      if (!this.open) return
      this.open = false
      const previous = returnFocus.get(this)
      if (previous instanceof HTMLElement && !previous.closest('[inert]')) previous.focus()
      returnFocus.delete(this)
      setTimeout(() => this.dispatchEvent(new Event('close')), 0)
    } },
  })
  writeText = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  overrides.forEach(([target, key], index) => {
    const original = originalDescriptors[index]
    if (original) Object.defineProperty(target, key, original)
    else Reflect.deleteProperty(target, key)
  })
  delete document.documentElement.dataset.theme
  document.documentElement.style.removeProperty('color-scheme')
})

describe('独立登录页', () => {
  it('只显示登录卡，加载真实就绪状态与自动填充字段', async () => {
    const { container } = render(<App bridge={mockBridge()} />)
    expect(container.querySelector('[data-auth="restoring"]')).not.toBeNull()
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' })
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.queryByRole('banner')).toBeNull()
    expect(screen.queryByRole('complementary')).toBeNull()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.getByLabelText('用户名').getAttribute('autocomplete')).toBe('username')
    expect(screen.getByLabelText('密码').getAttribute('autocomplete')).toBe('current-password')
    expect(await screen.findByText('服务已就绪')).toBeTruthy()
    click('切换深浅色')
    expect(document.documentElement.dataset.theme).toBe('dark')
  })

  it('提交失败后关联字段错误，随后仅使用当前所填内容进入空白工作区', async () => {
    const bridge = mockBridge()
    const { container } = render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    const username = screen.getByLabelText('用户名')
    const password = screen.getByLabelText('密码')
    expect(username.getAttribute('aria-invalid')).toBe('false')
    click('登录')
    expect(username.getAttribute('aria-invalid')).toBe('true')
    expect(document.getElementById(username.getAttribute('aria-describedby')!)?.textContent).toBe('请输入用户名')
    await waitFor(() => expect(document.activeElement).toBe(username))
    fireEvent.change(username, { target: { value: ' 小明 ' } })
    fireEvent.change(password, { target: { value: 'local-password' } })
    fireEvent.keyDown(password, { key: 'Enter', isComposing: true })
    fireEvent.keyDown(password, { key: 'Enter', keyCode: 229 })
    expect(bridge.signIn).not.toHaveBeenCalled()
    fireEvent.keyDown(password, { key: 'Enter', keyCode: 13 })
    await screen.findByText('暂无会话')
    expect(bridge.signIn).toHaveBeenCalledExactlyOnceWith('小明', 'local-password', recommended)
    expect(container.querySelector('[data-auth="logged-in"]')).not.toBeNull()
    expect(screen.queryByLabelText('密码')).toBeNull()
    expect(screen.queryByText('复制诊断')).toBeNull()
    expect(screen.getByLabelText<HTMLTextAreaElement>('消息').disabled).toBe(true)
  })

  it.each(['', ' 小明 '])('注册允许显示名称为 %j，使用 name 自动填充', async (displayName) => {
    const bridge = mockBridge()
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    expect(screen.getByLabelText('密码').getAttribute('autocomplete')).toBe('new-password')
    const nameField = screen.getByLabelText<HTMLInputElement>('显示名称（选填）')
    expect(nameField.autocomplete).toBe('name')
    expect(nameField.required).toBe(false)
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'local-user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'local-password' } })
    if (displayName) fireEvent.change(nameField, { target: { value: displayName } })
    click('创建并登录')
    await screen.findByText('暂无会话')
    expect(bridge.signUp).toHaveBeenCalledExactlyOnceWith('local-user', 'local-password', displayName.trim() || 'local-user', recommended)
  })

  it('启动恢复期间隐藏登录与工作区，恢复后仍等待宿主验证', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const bridge = mockBridge({ account: unverified })
    let finishProbe!: (snapshot: Snapshot) => void
    bridge.getSnapshot.mockReturnValueOnce(new Promise((resolve) => { finishProbe = resolve }))
    render(<App bridge={bridge} />)
    expect(screen.getByRole('heading', { name: '正在恢复账号' })).toBeTruthy()
    expect(screen.queryByLabelText('密码')).toBeNull()
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(bridge.signIn).not.toHaveBeenCalled()
    await act(async () => finishProbe({ ...ready, account, sessionState: 'restoring' }))
    expect(screen.queryByRole('navigation')).toBeNull()
    await screen.findByRole('heading', { name: '需要验证此设备' }, { timeout: 2200 })
    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    await screen.findByText('暂无会话', {}, { timeout: 2200 })
    bridge.getSnapshot.mockResolvedValue({ ...ready, account: unverified })
    await screen.findByRole('heading', { name: '需要验证此设备' }, { timeout: 2200 })
    expect(screen.queryByRole('navigation')).toBeNull()
    bridge.getSnapshot.mockResolvedValue(ready)
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' }, { timeout: 2200 })
    expect(screen.queryByText(account.mxid)).toBeNull()
  }, 7000)

  it('注册和登录凭据仅用于本次调用，只有后续宿主快照可以解锁', async () => {
    const bridge = mockBridge({ homeserver: { ...ready.homeserver, registrationMode: 'token' } })
    bridge.getSnapshot.mockResolvedValue({ ...ready, homeserver: { ...ready.homeserver, registrationMode: 'token' } })
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    const password = screen.getByLabelText<HTMLInputElement>('密码')
    const token = screen.getByLabelText<HTMLInputElement>('注册令牌')
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'user' } })
    fireEvent.change(password, { target: { value: 'fixture-password' } })
    click('创建并登录')
    expect(token.getAttribute('aria-invalid')).toBe('true')
    expect(bridge.signUpWithToken).not.toHaveBeenCalled()
    fireEvent.change(token, { target: { value: 'fixture-join-token' } })
    await act(async () => click('创建并登录'))
    expect(bridge.signUpWithToken).toHaveBeenCalledExactlyOnceWith('user', 'fixture-password', 'user', 'fixture-join-token', recommended)
    expect(bridge.signUp).not.toHaveBeenCalled()
    expect(password.value).toBe('')
    expect(token.value).toBe('')
    expect(JSON.stringify(localStorage)).not.toMatch(/fixture-password|fixture-join-token/)
    expect(screen.queryByRole('navigation')).toBeNull()
  })

  it('宿主拒绝令牌注册后清空凭据，并向两项输入关联同一原因', async () => {
    const bridge = mockBridge({ homeserver: { ...ready.homeserver, registrationMode: 'token' } })
    let rejectRegistration!: () => void
    bridge.signUpWithToken.mockImplementationOnce(() => new Promise((_, reject) => {
      rejectRegistration = () => reject(new Error('fixture-password fixture-join-token'))
    }))
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    const password = screen.getByLabelText<HTMLInputElement>('密码')
    const token = screen.getByLabelText<HTMLInputElement>('注册令牌')
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'user' } })
    fireEvent.change(password, { target: { value: 'fixture-password' } })
    fireEvent.change(token, { target: { value: 'fixture-join-token' } })
    click('创建并登录')
    expect(password.value).toBe('')
    expect(token.value).toBe('')
    await act(async () => rejectRegistration())
    const reason = screen.getByText(/^暂时无法创建账号/)
    expect(reason.textContent).not.toMatch(/fixture-password|fixture-join-token/)
    expect(reason.id).toBeTruthy()
    expect(password.getAttribute('aria-describedby')).toBe(reason.id)
    expect(token.getAttribute('aria-describedby')).toBe(reason.id)
    expect(document.activeElement).toBe(password)
    expect(JSON.stringify(localStorage)).not.toMatch(/fixture-password|fixture-join-token/)

    click('创建并登录')
    expect(password.getAttribute('aria-invalid')).toBe('true')
    expect(token.getAttribute('aria-invalid')).toBe('true')
    expect(document.getElementById(password.getAttribute('aria-describedby')!)?.textContent).toBe('请输入密码')
    expect(document.getElementById(token.getAttribute('aria-describedby')!)?.textContent).toBe('请输入注册令牌')
    expect(bridge.signUpWithToken).toHaveBeenCalledTimes(1)
  })

  it.each(['更换用户名', '切到登录', '更换服务', '卸载表单'] as const)('旧注册回包不影响当前焦点：%s', async (scenario) => {
    let rejectRegistration!: () => void
    const props = {
      connection: 'online' as const, invalidConfig: false, serverConfigInvalid: false, sessionReady: true, busy: false,
      homeserver: { ...ready.homeserver, registrationMode: 'token' as const },
      switchTheme: vi.fn(), retry: vi.fn(), probeRegistration: vi.fn(), changeHomeserver: vi.fn(),
      authenticate: vi.fn(() => new Promise<void>((_, reject) => {
        rejectRegistration = () => reject(new Error('synthetic registration failure'))
      })),
    }
    const renderAuth = render(<AuthScreen {...props} />)
    click('创建新账号')
    const username = screen.getByLabelText('用户名')
    fireEvent.change(username, { target: { value: 'original-user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'fixture-password' } })
    fireEvent.change(screen.getByLabelText('注册令牌'), { target: { value: 'fixture-join-token' } })
    click('创建并登录')
    expect(props.authenticate).toHaveBeenCalledTimes(1)
    if (scenario === '更换用户名') fireEvent.change(username, { target: { value: 'next-user' } })
    if (scenario === '切到登录') click('已有账号？去登录')
    if (scenario === '更换服务') {
      renderAuth.rerender(<AuthScreen {...props} homeserver={{ ...props.homeserver, effectiveUrl: 'https://other.example' }} />)
    }
    if (scenario === '卸载表单') renderAuth.rerender(<button>新的界面</button>)
    const current = scenario === '卸载表单' ? screen.getByRole('button', { name: '新的界面' }) : screen.getByLabelText('用户名')
    current.focus()
    await act(async () => rejectRegistration())
    expect(screen.queryByText(/^暂时无法创建账号/)).toBeNull()
    expect(document.activeElement).toBe(current)
  })

  it('在保存自选服务后探测当前目标，失败或关闭注册时隐藏凭据字段', async () => {
    const bridge = mockBridge({ homeserver: { ...ready.homeserver, registrationMode: 'disabled' } })
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    expect(screen.getByText('当前服务已关闭注册。')).toBeTruthy()
    expect(screen.queryByLabelText('密码')).toBeNull()
    fireEvent.click(screen.getByText('高级服务设置'))
    const url = 'https://custom.example'
    fireEvent.change(screen.getByLabelText('自选 Homeserver 地址'), { target: { value: url } })
    click('保存自选服务')
    await screen.findByText(`自选服务 · ${url}`)
    await screen.findByText('暂时无法确认当前服务的注册方式。')
    await waitFor(() => expect(bridge.probeHomeserver).toHaveBeenCalledTimes(1))
    expect(screen.queryByRole('button', { name: '创建并登录' })).toBeNull()
    click('重试注册探测')
    expect(bridge.probeHomeserver).toHaveBeenCalledTimes(2)
    await screen.findByText('暂时无法确认当前服务的注册方式。')
    click('使用推荐服务')
    await screen.findByText(`推荐服务 · ${recommended}`)
  })

  it('先应用保存的主题，并兼容旧版偏好和系统主题', async () => {
    localStorage.setItem('evernet.desktop.preferences.v1', JSON.stringify({ theme: 'light' }))
    expect(readTheme()).toBe('light')
    localStorage.setItem('evernet.theme', 'dark')
    await import('./theme-init')
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(document.documentElement.style.colorScheme).toBe('dark')
    localStorage.setItem('evernet.theme', 'system')
    expect(readTheme()).toBe('system')
  })

  it.each([
    [{ service: 'degraded' }, '暂时无法连接服务'],
    [{ localCore: 'error' }, '本地安全组件暂不可用'],
    [{ configuration: 'invalid' }, '服务配置异常'],
  ] as const)('阻断异常状态 %j 下的登录', async (state, error) => {
    const bridge = mockBridge(state)
    render(<App bridge={bridge} />)
    expect((await screen.findByRole('alert')).textContent).toContain(error)
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'password' } })
    click('登录')
    expect(bridge.signIn).not.toHaveBeenCalled()
  })

  it.each(['登录', '创建并登录'])('服务端配置异常时拦截%s，重试恢复后允许提交', async (action) => {
    const bridge = mockBridge({ service: 'error', serverConfigInvalid: true })
    const readHost = bridge.getSnapshot.getMockImplementation()!
    bridge.retry.mockImplementation(async () => {
      bridge.getSnapshot.mockImplementation(async () => ({ ...await readHost(), service: 'healthy', serverConfigInvalid: false }))
      return bridge.getSnapshot()
    })
    render(<App bridge={bridge} />)
    const alert = await screen.findByRole('alert')
    expect(within(alert).getByText('服务配置异常，请稍后重试', { exact: true })).toBeTruthy()
    expect(screen.getAllByRole('status').some((region) => region.textContent === '服务配置异常')).toBe(true)
    if (action === '创建并登录') click('创建新账号')
    if (action === '登录') {
      const password = screen.getByLabelText('密码')
      password.focus()
      expect(screen.getByRole('button', { name: action }).getAttribute('aria-disabled')).toBe('true')
      click(action)
      fireEvent.keyDown(password, { key: 'Enter' })
      fireEvent.submit(password.closest('form')!)
      expect(document.activeElement).toBe(password)
    } else expect(screen.queryByRole('button', { name: action })).toBeNull()
    expect(bridge.signIn).not.toHaveBeenCalled()
    expect(bridge.signUp).not.toHaveBeenCalled()

    const retry = within(alert).getByRole('button', { name: '重试' })
    expect(retry.getAttribute('type')).toBe('button')
    retry.focus()
    fireEvent.click(retry)
    await screen.findByText('服务已就绪')
    expect(bridge.retry).toHaveBeenCalledTimes(1)
    expect(screen.getByRole('alert').textContent).toBe('')
    const username = screen.getByLabelText('用户名')
    expect(document.activeElement).toBe(username)
    fireEvent.change(username, { target: { value: 'user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'password' } })
    fireEvent.keyDown(username, { key: 'Enter' })
    await screen.findByText('暂无会话')
    if (action === '登录') expect(bridge.signIn).toHaveBeenCalledExactlyOnceWith('user', 'password', recommended)
    else expect(bridge.signUp).toHaveBeenCalledExactlyOnceWith('user', 'password', 'user', recommended)
  })

  it('重试期间移到密码框后，服务恢复时保留密码框焦点', async () => {
    const bridge = mockBridge({ service: 'error', serverConfigInvalid: true })
    let finishRetry!: (snapshot: Snapshot) => void
    bridge.retry.mockReturnValue(new Promise((resolve) => { finishRetry = resolve }))
    render(<App bridge={bridge} />)
    const retry = within(await screen.findByRole('alert')).getByRole('button', { name: '重试' })
    retry.focus()
    fireEvent.click(retry)
    const password = screen.getByLabelText('密码')
    password.focus()
    bridge.getSnapshot.mockResolvedValue(ready)
    finishRetry(ready)
    await screen.findByText('服务已就绪')
    expect(screen.getByRole('alert').textContent).toBe('')
    expect(document.activeElement).toBe(password)
  })

  it('同一轮重复重试只发起一次请求，账号状态未确认时高级入口只读', async () => {
    const bridge = mockBridge({ sessionState: 'unavailable' })
    let finishRetry!: (snapshot: Snapshot) => void
    bridge.retry.mockReturnValue(new Promise((resolve) => { finishRetry = resolve }))
    render(<App bridge={bridge} />)
    const retry = within(await screen.findByRole('alert')).getByRole('button', { name: '重试' })
    act(() => {
      retry.click()
      retry.click()
    })
    expect(bridge.retry).toHaveBeenCalledTimes(1)
    const address = screen.getByLabelText<HTMLInputElement>('自选 Homeserver 地址')
    expect(address.disabled).toBe(true)
    fireEvent.submit(address.closest('form')!)
    expect(bridge.setCustomHomeserver).not.toHaveBeenCalled()
    bridge.getSnapshot.mockResolvedValue(ready)
    await act(async () => finishRetry(ready))
    expect(address.disabled).toBe(false)
  })

  it('本地配置非法时提示联系维护人员，隐藏重试', async () => {
    render(<App bridge={mockBridge({ configuration: 'invalid', serverConfigInvalid: true })} />)
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toBe('服务配置异常，请联系维护人员。')
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()
  })
})

describe('聊天工作区', () => {
  it('原生联机浮层的打开事件晚到时保留开关焦点', async () => {
    // jsdom lacks native popovers. Deliver the opening toggle after focus moves inside.
    Object.defineProperty(HTMLElement.prototype, 'showPopover', { configurable: true, value: vi.fn() })
    render(<App bridge={mockBridge({ account })} />)
    const trigger = await screen.findByRole('button', { name: '联机状态' })
    const panel = document.getElementById(trigger.getAttribute('aria-controls')!)!
    panel.style.display = 'block'
    const toggle = within(panel).getByRole('switch', { name: '允许游戏客户端联机' })
    const matches = panel.matches.bind(panel)
    vi.spyOn(panel, 'matches').mockImplementation((selector) => selector === ':popover-open' || matches(selector))
    toggle.focus()
    fireEvent(panel, new Event('toggle'))
    expect(trigger.getAttribute('aria-expanded')).toBe('true')
    expect(document.activeElement).toBe(toggle)
  })

  it.each([
    ['online', '联机运行中'], ['connecting', '联机连接中'], ['offline', '联机已离线'], ['error', '联机运行异常'],
  ] as const)('联机胶囊映射宿主 no-TUN 状态 %s，切换中继显示宿主回执', async (state, label) => {
    const bridge = mockS2Bridge()
    let network: S2NetworkStatus = { state, relayUrl: null }
    bridge.getNetworkStatus.mockImplementation(async () => ok(network))
    bridge.setRelay.mockImplementation(async (relayUrl) => {
      network = { state: 'connecting', relayUrl }
      return ok(network)
    })
    render(<App bridge={bridge} />)
    const trigger = await screen.findByRole('button', { name: '联机状态', description: `当前状态：${label}` })
    fireEvent.click(trigger)
    const panel = within(screen.getByRole('dialog', { name: '联机状态' }))
    expect(panel.getByText('no-TUN')).toBeTruthy()
    fireEvent.change(panel.getByLabelText('自建中继地址'), { target: { value: 'bad-relay-value' } })
    fireEvent.click(panel.getByRole('button', { name: '切换中继' }))
    expect(panel.getByText('请输入含协议和主机、且不含账号密码的中继地址。')).toBeTruthy()
    expect(bridge.setRelay).not.toHaveBeenCalled()
    fireEvent.change(panel.getByLabelText('自建中继地址'), { target: { value: 'tcp://relay.example:11010' } })
    fireEvent.click(panel.getByRole('button', { name: '切换中继' }))
    expect(await panel.findByText('tcp://relay.example:11010')).toBeTruthy()
    expect(panel.getByText('联机连接中')).toBeTruthy()
    fireEvent.click(panel.getByRole('button', { name: '恢复默认' }))
    expect(await panel.findByText('默认设置')).toBeTruthy()
    expect(bridge.setRelay.mock.calls).toEqual([['tcp://relay.example:11010'], [null]])
  })

  it('空间表单提交短期加入码，并按来源隔离当前设备和同账号其他设备的授权', async () => {
    const bridge = mockS2Bridge()
    const space = { name: '联机空间', spaceId: 'space1' }
    const source = { kind: 'space_service', spaceId: space.spaceId, sourceId: 'space-source', resourceRef: 'game' } as const
    const direct = { kind: 'direct_share', visitorDeviceRef: 'this-device', sourceId: 'direct-source', resourceRef: 'game' } as const
    const game: S2Service = { name: '游戏服务', resourceRef: 'game', providerDeviceRef: 'provider', sources: [] }
    const approved = { grantId: 'this-grant', visitorDeviceRef: 'this-device', sourceId: direct.sourceId, resourceRef: 'game',
      state: 'approved', hardExp: '2099-01-01T00:00:00Z' } as const
    const grants: S2Grant[] = [approved, { ...approved, grantId: 'other-grant', visitorDeviceRef: 'another-device', sourceId: source.sourceId }]
    bridge.listGrants.mockImplementation(async () => ok(grants))
    bridge.listServices.mockImplementation(async (id) => ok([{ ...game, sources: id ? [source] : [direct] }]))
    bridge.joinSpace.mockImplementation(async (code) => {
      if (code !== 'valid-code') return { ok: false, reason: 'REASON_SPACE_INVITE_EXPIRED' }
      bridge.listSpaces.mockResolvedValue(ok([space]))
      return ok(space)
    })
    bridge.connectService.mockResolvedValue(ok({ grantId: approved.grantId, resourceRef: game.resourceRef, path: 'relay',
      localAddress: '127.0.0.1:45555', hardExp: approved.hardExp }))
    bridge.requestGrant.mockImplementation(async () => {
      const grant = { ...approved, state: 'pending', grantId: 'space-grant', sourceId: source.sourceId } as const
      grants.push(grant)
      return ok(grant)
    })
    render(<App bridge={bridge} />)
    await screen.findByRole('button', { name: '联机状态', description: '当前状态：联机运行中' })
    click('创建或加入空间')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '加入' }), { button: 0 })
    const field = screen.getByLabelText('邀请码')
    fireEvent.change(field, { target: { value: 'expired-code' } })
    click('加入空间')
    const status = within(screen.getByRole('dialog', { name: '创建或加入空间' })).getByRole('status')
    await waitFor(() => expect(status.textContent).toBe('空间加入码已过期。'))
    expect(document.activeElement).toBe(field)
    fireEvent.change(field, { target: { value: ' valid-code ' } })
    click('加入空间')
    expect(await screen.findByRole('heading', { name: space.name, level: 1 })).toBeTruthy()
    expect(bridge.joinSpace.mock.calls).toEqual([['expired-code'], ['valid-code']])
    click('空间信息')
    await screen.findByRole('button', { name: '申请访问' })
    click('申请访问')
    expect(await screen.findByText('待批准')).toBeTruthy()
    expect(bridge.requestGrant).toHaveBeenCalledExactlyOnceWith(source.sourceId)
    click('连接服务')
    const copy = await screen.findByRole('button', { name: '复制地址' })
    fireEvent.click(copy)
    await waitFor(() => expect(writeText).toHaveBeenCalledExactlyOnceWith('127.0.0.1:45555'))
    expect(bridge.connectService).toHaveBeenCalledExactlyOnceWith(approved.grantId)
    click('联机状态')
    expect(within(screen.getByRole('dialog', { name: '联机状态' })).getByText('中继')).toBeTruthy()
  })

  it('WebView 缺少剪贴板 API 时在加入码弹窗内复制，保留焦点', async () => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'space-code', name: '空间码测试' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.createSpaceInvite.mockResolvedValue(ok({ code: 'fixture-code', expiresAt: '2099-01-01T00:00:00Z', maxUses: 1 }))
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    const selected = vi.fn()
    Object.defineProperty(document, 'execCommand', { configurable: true, value: (command: string) => {
      selected(command, document.querySelector<HTMLTextAreaElement>('dialog[open] .clipboard-buffer')?.value)
      return true
    } })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('生成加入码')
    const dialog = within(screen.getByRole('dialog', { name: '空间加入码' }))
    fireEvent.click(dialog.getByRole('button', { name: '生成加入码' }))
    expect(await dialog.findByDisplayValue('fixture-code')).toBeTruthy()
    expect(dialog.getByText(/限用 1 次/)).toBeTruthy()
    const copy = dialog.getByRole('button', { name: '复制加入码' })
    copy.focus()
    fireEvent.click(copy)
    expect(await dialog.findByText('已复制加入码。')).toBeTruthy()
    expect(selected).toHaveBeenCalledExactlyOnceWith('copy', 'fixture-code')
    expect(document.activeElement).toBe(copy)
  })

  it('复制等待首次会话确认时，登记失败后恢复也会拦截重绘前的旧加入码', async () => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'space-code', name: '空间码测试' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.createSpaceInvite.mockResolvedValue(ok({ code: 'fixture-code', expiresAt: '2099-01-01T00:00:00Z', maxUses: 1 }))
    const intervals = vi.spyOn(window, 'setInterval')
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('生成加入码')
    const dialog = within(screen.getByRole('dialog', { name: '空间加入码' }))
    fireEvent.click(dialog.getByRole('button', { name: '生成加入码' }))
    const copy = await dialog.findByRole('button', { name: '复制加入码' })

    const pollRegistration = intervals.mock.calls.find(([, delay]) => delay === 3000)?.[0]
    if (typeof pollRegistration !== 'function') throw new Error('未启动登记轮询')
    const initialReads = bridge.getS2Registration.mock.calls.length
    let finishSession!: (snapshot: Snapshot) => void
    bridge.getSnapshot.mockReturnValueOnce(new Promise((resolve) => { finishSession = resolve }))
    await act(async () => {
      fireEvent.click(copy)
      bridge.getS2Registration.mockRejectedValueOnce(new Error('Synthetic registration read failure'))
      pollRegistration()
      finishSession({ ...ready, account })
      await new Promise<void>((resolve) => setTimeout(resolve, 0))
      expect(bridge.getS2Registration).toHaveBeenCalledTimes(initialReads + 2)
      expect(copy.isConnected).toBe(true)
      expect(writeText).not.toHaveBeenCalled()
    })
    expect(dialog.queryByDisplayValue('fixture-code')).toBeNull()
    expect(dialog.getByRole('alert').textContent).toBe('登记状态已更新，请重试。')
  })

  it.each([
    '有效', '登记查询失败', '会话失去验证', '会话失去验证后恢复',
  ])('原生剪贴板请求失败后，后备复制重新核对加入码（%s）', async (status) => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'space-code', name: '空间码测试' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.createSpaceInvite.mockResolvedValue(ok({ code: 'fixture-code', expiresAt: '2099-01-01T00:00:00Z', maxUses: 1 }))
    let failWrite!: (error: Error) => void
    const pendingWrite = new Promise<void>((_resolve, reject) => { failWrite = reject })
    const write = vi.fn(async ([item]: { data: Record<string, Promise<Blob>> }[]) => {
      await item!.data['text/plain']
      return pendingWrite
    })
    vi.stubGlobal('ClipboardItem', class {
      constructor(readonly data: Record<string, Promise<Blob>>) {}
    })
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { write } })
    const fallbackCopy = vi.fn(() => true)
    Object.defineProperty(document, 'execCommand', { configurable: true, value: fallbackCopy })
    const intervals = vi.spyOn(window, 'setInterval')
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('生成加入码')
    const dialog = within(screen.getByRole('dialog', { name: '空间加入码' }))
    fireEvent.click(dialog.getByRole('button', { name: '生成加入码' }))
    const copy = await dialog.findByRole('button', { name: '复制加入码' })
    fireEvent.click(copy)
    await waitFor(() => expect(write).toHaveBeenCalledTimes(1))
    await write.mock.calls[0]![0][0]!.data['text/plain']

    if (status === '登记查询失败') {
      const pollRegistration = intervals.mock.calls.find(([, delay]) => delay === 3000)?.[0]
      if (typeof pollRegistration !== 'function') throw new Error('未启动登记轮询')
      await act(async () => {
        bridge.getS2Registration.mockRejectedValueOnce(new Error('Synthetic registration read failure'))
        pollRegistration()
      })
      expect(dialog.queryByDisplayValue('fixture-code')).toBeNull()
    }
    await act(async () => {
      if (status.startsWith('会话失去验证')) {
        const pollSession = intervals.mock.calls.find(([, delay]) => delay === 1000)?.[0]
        if (typeof pollSession !== 'function') throw new Error('未启动会话轮询')
        const initialReads = bridge.getSnapshot.mock.calls.length
        bridge.getSnapshot.mockResolvedValueOnce({ ...ready, account: { ...account, verificationState: 'unverified' } })
        pollSession()
        await new Promise<void>((resolve) => setTimeout(resolve, 0))
        if (status === '会话失去验证后恢复') {
          pollSession()
          await new Promise<void>((resolve) => setTimeout(resolve, 0))
        }
        expect(bridge.getSnapshot).toHaveBeenCalledTimes(initialReads + (status === '会话失去验证后恢复' ? 2 : 1))
        expect(copy.isConnected).toBe(true)
      }
      failWrite(new Error('Synthetic clipboard rejection'))
      await new Promise<void>((resolve) => setTimeout(resolve, 0))
    })
    if (status === '有效') {
      expect(fallbackCopy).toHaveBeenCalledExactlyOnceWith('copy')
      expect(dialog.getByText('已复制加入码。')).toBeTruthy()
    } else {
      expect(fallbackCopy).not.toHaveBeenCalled()
      expect(dialog.queryByText('已复制加入码。')).toBeNull()
      if (status.startsWith('会话失去验证')) {
        expect(screen.queryByRole('dialog', { name: '空间加入码' })).toBeNull()
      }
    }
  })

  it('开放服务后按来源显示审批，提交固定截止并仅撤销选中的授权', async () => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'my-space', name: '我的空间' }
    const service = { name: '本地服务', resourceRef: 'local', providerDeviceRef: 'this-device', sources: [] } as S2Service
    const source = { sourceId: 'local-source', resourceRef: 'local', kind: 'space_service', spaceId: space.spaceId } as const
    const pending = { grantId: 'pending-grant', resourceRef: 'local', sourceId: source.sourceId, visitorDeviceRef: 'visitor',
      state: 'pending' } as const
    const services: S2Service[] = []
    const grants: S2Grant[] = []
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.listServices.mockImplementation(async () => ok(services))
    bridge.listGrants.mockImplementation(async () => ok(grants))
    bridge.publishService.mockImplementation(async () => { services.push(service); return ok(service) })
    bridge.createSource.mockImplementation(async () => { service.sources = [source]; grants.push(pending); return ok(source) })
    bridge.approveGrant.mockImplementation(async (_, hardExp) => {
      const approved = { ...pending, state: 'approved', hardExp } as const
      grants[0] = approved
      return ok(approved)
    })
    bridge.revokeGrant.mockImplementation(async () => { grants[0] = { ...pending, state: 'revoked' }; return ok(null) })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('空间信息')
    expect(await screen.findByText('暂无联机服务')).toBeTruthy()
    fireEvent.change(screen.getByLabelText('服务名称'), { target: { value: service.name } })
    fireEvent.change(screen.getByLabelText('本地目标'), { target: { value: '127.0.0.1:25565' } })
    click('开放服务')
    fireEvent.click(await screen.findByRole('button', { name: '共享到当前空间' }))
    expect(bridge.publishService).toHaveBeenCalledExactlyOnceWith({ name: service.name, localTarget: '127.0.0.1:25565' })
    expect(bridge.createSource).toHaveBeenCalledExactlyOnceWith(service.resourceRef, { kind: 'space_service', spaceId: space.spaceId })
    const deadline = await screen.findByLabelText('固定截止时间')
    fireEvent.change(deadline, { target: { value: '2000-01-01T00:00' } })
    click('批准申请')
    expect(screen.getByText('请选择将来的截止时间。')).toBeTruthy()
    expect(document.activeElement).toBe(deadline)
    expect(bridge.approveGrant).not.toHaveBeenCalled()
    const fixed = '2098-03-07T21:30'
    fireEvent.change(deadline, { target: { value: fixed } })
    click('批准申请')
    expect(await screen.findByText('已批准')).toBeTruthy()
    expect(bridge.approveGrant).toHaveBeenCalledExactlyOnceWith(pending.grantId, new Date(fixed).toISOString())
    expect(screen.queryByLabelText('固定截止时间')).toBeNull()
    click('撤销授权')
    expect(await screen.findByText('已撤销')).toBeTruthy()
    expect(bridge.revokeGrant).toHaveBeenCalledExactlyOnceWith(pending.grantId)
    expect(bridge.revokeSource).not.toHaveBeenCalled()
  })

  it('联机操作发现主密钥变更时收回旧状态，等待管理员确认后才允许重新登记', async () => {
    const bridge = mockS2Bridge()
    const frozen: S2Registration = { state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
      previousFingerprint: 'old-test-fingerprint', currentFingerprint: 'new-test-fingerprint' }
    const space = { name: '旧空间', spaceId: 'old' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.publishService.mockImplementation(async () => {
      bridge.getS2Registration.mockResolvedValue(ok(frozen))
      return { ok: false, reason: frozen.reason }
    })
    bridge.registerS2Device.mockResolvedValueOnce(ok(frozen)).mockImplementation(async () => {
      const registered = { state: 'registered', deviceRef: 'new-device' } as const
      bridge.getS2Registration.mockResolvedValue(ok(registered))
      bridge.listSpaces.mockResolvedValue(ok([]))
      return ok(registered)
    })
    render(<App bridge={bridge} />)
    await screen.findByRole('button', { name: space.name })
    click('空间信息')
    fireEvent.change(await screen.findByLabelText('服务名称'), { target: { value: '游戏' } })
    fireEvent.change(screen.getByLabelText('本地目标'), { target: { value: 'localhost:25565' } })
    click('开放服务')
    const banner = await screen.findByRole('region', { name: '联机账号冻结' })
    expect(screen.queryByRole('button', { name: space.name })).toBeNull()
    expect(screen.queryByRole('button', { name: '开放服务' })).toBeNull()
    fireEvent.click(within(banner).getByRole('button', { name: '查看冻结详情' }))
    const dialog = within(screen.getByRole('dialog', { name: '账号主密钥变更' }))
    await dialog.findByText('old-test-fingerprint')
    expect(dialog.getByText('new-test-fingerprint')).toBeTruthy()
    fireEvent.click(dialog.getByRole('button', { name: '重试登记' }))
    expect(await dialog.findByText('仍在等待管理员确认。')).toBeTruthy()
    expect(screen.queryByRole('button', { name: space.name })).toBeNull()
    bridge.getS2Registration.mockResolvedValue(ok({ state: 'unregistered' }))
    fireEvent.click(dialog.getByRole('button', { name: '重试登记' }))
    expect(await dialog.findByText('设备登记成功。')).toBeTruthy()
    expect(bridge.registerS2Device).toHaveBeenCalledTimes(2)
  })

  it.each(['revoked', 'stale', 'newer', 'reread'] as const)('显示密钥前按宿主快照确认同一会话：%s', async (outcome) => {
    const first = { ...account, isFirstDevice: true, needsRecoveryPrompt: true }
    const current = { ...ready, account: first, sessionRevision: 1 }
    const bridge = mockBridge(current)
    let finishCheck!: (snapshot: Snapshot) => void
    let finishReread!: (snapshot: Snapshot) => void
    bridge.setupRecoveryKey.mockResolvedValue({ revealToken: 'synthetic-ticket' })
    bridge.claimOneTimeRecoveryKey.mockImplementation(async () => {
      bridge.getSnapshot.mockImplementationOnce(() => new Promise((resolve) => { finishCheck = resolve }))
      return 'synthetic-key'
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    await act(async () => click('生成恢复密钥'))
    expect(finishCheck).toBeTypeOf('function')
    const readsBeforeCheck = bridge.getSnapshot.mock.calls.length
    bridge.getSnapshot.mockResolvedValueOnce({ ...current, snapshotSequence: 4 })
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(readsBeforeCheck + 1), { timeout: 2200 })
    const checked = outcome === 'revoked' ? { ...ready, sessionRevision: 2, snapshotSequence: 6 } :
      { ...current, snapshotSequence: outcome === 'newer' ? 5 : 3 }
    if (outcome === 'stale' || outcome === 'reread') {
      bridge.getSnapshot.mockImplementationOnce(() => new Promise((resolve) => { finishReread = resolve }))
    }
    await act(async () => finishCheck(checked))
    if (outcome === 'stale' || outcome === 'reread') {
      expect(finishReread).toBeTypeOf('function')
      expect(screen.queryByLabelText('本次恢复密钥')).toBeNull()
      if (outcome === 'stale') {
        const readsBeforeReread = bridge.getSnapshot.mock.calls.length
        bridge.getSnapshot.mockResolvedValueOnce({ ...current, snapshotSequence: 6 })
        await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(readsBeforeReread + 1), { timeout: 2200 })
      }
      await act(async () => finishReread({ ...current, snapshotSequence: 5 }))
    }
    expect(bridge.claimOneTimeRecoveryKey).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('navigation') !== null).toBe(outcome !== 'revoked')
    expect(screen.queryByLabelText('本次恢复密钥') !== null).toBe(outcome === 'newer' || outcome === 'reread')
    if (outcome === 'stale') {
      expect(screen.getByText('无法显示本次密钥。关闭后可在安全与设备中轮换。')).toBeTruthy()
    }
  })

  it('重试的迟到响应不能恢复同一会话已取消的 SAS', async () => {
    const current = { ...ready, account, service: 'degraded', sessionRevision: 1,
      activeVerification: { flowId: 'remote', stage: 'requested' } } as const
    const bridge = mockBridge(current)
    let finishRetry!: (snapshot: Snapshot) => void
    bridge.retry.mockImplementation(() => new Promise((resolve) => { finishRetry = resolve }))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '重试' }))
    const cancelled = { ...current, activeVerification: { flowId: 'remote', stage: 'cancelled' } }
    bridge.getSnapshot.mockResolvedValue(cancelled)
    await screen.findByRole('button', { name: '关闭验证提示' }, { timeout: 2200 })
    await act(async () => finishRetry(current))
    expect(screen.getByRole('button', { name: '关闭验证提示' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '接受验证' })).toBeNull()
  })

  it.each(['revoked', 'untrusted'] as const)('安全操作等待时立即应用 %s 并丢弃旧完成回包', async (state) => {
    const current = { ...ready, account, sessionGeneration: 1, sessionRevision: 1,
      activeVerification: { flowId: 'old', stage: 'requested' } }
    const bridge = mockBridge(current)
    let finish!: (flow: typeof current.activeVerification) => void
    let lateSnapshot!: (snapshot: Snapshot) => void
    bridge.acceptVerification.mockReturnValue(new Promise((resolve) => { finish = resolve }))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '接受验证' }))
    expect(bridge.acceptVerification).toHaveBeenCalledTimes(1)
    const changed = { ...(state === 'revoked' ? ready :
      { ...current, account: { ...account, verificationState: 'unverified' } as const, activeVerification: null }),
      sessionRevision: 2 }
    bridge.getSnapshot.mockResolvedValueOnce(changed)
      .mockImplementationOnce(() => new Promise((resolve) => { lateSnapshot = resolve }))
      .mockResolvedValue(changed)
    const label = state === 'revoked' ? '登录' : '请求设备验证'
    const next = await screen.findByRole('button', { name: label }, { timeout: 2200 })
    expect(next.getAttribute('aria-disabled')).toBe('false')
    expect(screen.queryByRole('navigation')).toBeNull()
    await waitFor(() => expect(lateSnapshot).toBeTypeOf('function'), { timeout: 2200 })
    await act(async () => { finish(current.activeVerification); lateSnapshot(current) })
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.getByRole('button', { name: label })).toBe(next)
  })

  it('旧 SAS 已完成后再次失去验证仍可发起，远端取消时无需等待旧回包', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const gate = { ...ready, account: unverified, activeVerification: { flowId: 'old', stage: 'done' } }
    const bridge = mockBridge(gate)
    bridge.requestSelfVerification.mockImplementation(async () => {
      const flow = { flowId: 'new', stage: 'created' }
      bridge.getSnapshot.mockResolvedValue({ ...gate, activeVerification: flow })
      return flow
    })
    let finishCancel!: (flow: { flowId: string; stage: string }) => void
    bridge.cancelVerification.mockReturnValue(new Promise((resolve) => { finishCancel = resolve }))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '重新发起验证' }))
    fireEvent.click(await screen.findByRole('button', { name: '取消验证' }))
    bridge.getSnapshot.mockResolvedValue({ ...gate, activeVerification: { flowId: 'new', stage: 'cancelled' } })
    const retry = await screen.findByRole('button', { name: '重新发起验证' }, { timeout: 2200 })
    expect(retry.getAttribute('aria-disabled')).toBe('false')
    fireEvent.click(retry)
    expect(bridge.requestSelfVerification).toHaveBeenCalledTimes(2)
    await act(async () => finishCancel({ flowId: 'new', stage: 'cancelled' }))
  })

  it.each(['signOut', 'retry'] as const)('工作区等待 %s 回包时仍能观测远端注销', async (action) => {
    const current = { ...ready, account, sessionRevision: 1, service: 'degraded' } as const
    const bridge = mockBridge(current)
    let finish!: () => void
    if (action === 'retry') {
      bridge.retry.mockImplementation(() => new Promise((resolve) => { finish = () => resolve({ ...current, checking: true }) }))
    } else {
      bridge.signOut.mockImplementation(() => new Promise((_, reject) => { finish = () => reject(new Error('late reply')) }))
    }
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    if (action === 'signOut') {
      click('设置')
      fireEvent.mouseDown(screen.getByRole('tab', { name: '账号' }), { button: 0 })
      click('退出登录')
      click('确认退出')
    } else {
      click('重试')
    }
    expect(bridge[action]).toHaveBeenCalledTimes(1)
    bridge.getSnapshot.mockResolvedValue({ ...ready, sessionRevision: 2 })
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' }, { timeout: 2200 })
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.getByRole('button', { name: '登录' }).getAttribute('aria-disabled')).toBe('false')
    await act(async () => finish())
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.queryByText('暂时无法退出，请重试。')).toBeNull()
  })

  it('安全栏打开时按宿主设备变化更新，迟到清单和注销回包不覆盖新清单', async () => {
    const current = { ...ready, account, devicesRevision: 0 }
    const bridge = mockBridge(current)
    const first = { deviceId: 'DEVICE', displayName: '当前电脑', isCurrent: true, verified: true, lastSeenTs: null }
    const second = { ...first, deviceId: 'B', displayName: '旧电脑', isCurrent: false }
    const third = { ...second, deviceId: 'C', displayName: '新电脑' }
    let staleList!: (devices: DeviceInfo[]) => void
    bridge.listDevices.mockResolvedValueOnce([first, second])
      .mockResolvedValueOnce([first, second, third])
      .mockImplementationOnce(() => new Promise((resolve) => { staleList = resolve }))
      .mockResolvedValue([first, third])
    bridge.deleteDevice.mockImplementation(async () => {
      bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 3 })
      return [first]
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    await screen.findByText('旧电脑')
    bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 1 })
    await screen.findByText('新电脑', {}, { timeout: 2200 })
    bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 2 })
    await waitFor(() => expect(staleList).toBeTypeOf('function'), { timeout: 2200 })
    click('注销设备 旧电脑（B）')
    click('继续注销')
    fireEvent.input(screen.getByLabelText('Matrix 密码'), { target: { value: 'synthetic-password' } })
    await act(async () => click('确认注销设备'))
    await act(async () => staleList([first, second]))
    expect(screen.queryByText('旧电脑')).toBeNull()
    expect(await screen.findByText('新电脑')).toBeTruthy()
    expect(bridge.deleteDevice).toHaveBeenCalledExactlyOnceWith('B', 'synthetic-password')
  })

  it('安全栏无设备事件时也会更新，合并在途的设备事件，关闭后停止读取', async () => {
    const current = { ...ready, account, devicesRevision: 0 }
    const bridge = mockBridge(current)
    const first = { deviceId: 'DEVICE', displayName: '当前电脑', isCurrent: true, verified: true, lastSeenTs: null }
    const second = { ...first, deviceId: 'B', displayName: '新电脑', isCurrent: false }
    let finishList!: (devices: DeviceInfo[]) => void
    let finishClosedList!: (devices: DeviceInfo[]) => void
    bridge.listDevices.mockResolvedValueOnce([first])
      .mockImplementationOnce(() => new Promise((resolve) => { finishList = resolve }))
      .mockResolvedValueOnce([first, second])
      .mockImplementationOnce(() => new Promise((resolve) => { finishClosedList = resolve }))
      .mockResolvedValue([first, second])
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    await screen.findByText('当前电脑')
    expect(bridge.listDevices).toHaveBeenCalledTimes(1)
    await waitFor(() => expect(finishList).toBeTypeOf('function'), { timeout: 6500 })
    const readsBeforeEvent = bridge.getSnapshot.mock.calls.length
    bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 1 })
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(readsBeforeEvent + 1), { timeout: 2200 })
    expect(bridge.listDevices).toHaveBeenCalledTimes(2)
    await act(async () => finishList([first]))
    expect(bridge.listDevices).toHaveBeenCalledTimes(3)
    expect(screen.getByText('新电脑')).toBeTruthy()
    await waitFor(() => expect(finishClosedList).toBeTypeOf('function'), { timeout: 6500 })
    fireEvent.mouseDown(screen.getByRole('tab', { name: '通用' }), { button: 0 })
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    expect(bridge.listDevices).toHaveBeenCalledTimes(4)
    expect(screen.getByText('新电脑')).toBeTruthy()
    await act(async () => finishClosedList([first]))
    expect(bridge.listDevices).toHaveBeenCalledTimes(5)
    expect(screen.getByText('新电脑')).toBeTruthy()
    fireEvent.mouseDown(screen.getByRole('tab', { name: '通用' }), { button: 0 })
    await act(async () => new Promise((resolve) => setTimeout(resolve, 5200)))
    expect(bridge.listDevices).toHaveBeenCalledTimes(5)
  }, 22_000)

  it('重进安全栏时保留旧清单，读取成功后才恢复注销入口', async () => {
    const bridge = mockBridge({ account })
    const oldDevice = { deviceId: 'B', displayName: '旧电脑', isCurrent: false, verified: true, lastSeenTs: null }
    const newDevice = { ...oldDevice, deviceId: 'C', displayName: '新电脑' }
    let failRead!: () => void
    let failRetry!: () => void
    let finishRetry!: (devices: DeviceInfo[]) => void
    bridge.listDevices.mockResolvedValueOnce([oldDevice])
      .mockImplementationOnce(() => new Promise((_, reject) => {
        failRead = () => reject(new Error('synthetic list failure'))
      }))
      .mockImplementationOnce(() => new Promise((_, reject) => {
        failRetry = () => reject(new Error('synthetic retry failure'))
      }))
      .mockImplementationOnce(() => new Promise((resolve) => { finishRetry = resolve }))

    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    const selectTab = (name: string) => fireEvent.mouseDown(screen.getByRole('tab', { name }), { button: 0 })
    selectTab('安全与设备')
    await screen.findByText('旧电脑')
    selectTab('通用')
    selectTab('安全与设备')
    expect(failRead).toBeTypeOf('function')
    const oldAction = screen.getByRole('button', { name: '注销设备 旧电脑（B）' })
    fireEvent.click(oldAction)
    expect(screen.queryByRole('dialog', { name: '注销其他设备' })).toBeNull()
    await act(async () => failRead())
    const group = within(screen.getByRole('region', { name: '设备' }))
    expect(group.getByRole('alert').textContent).toBe('暂时无法读取设备。')
    expect(group.getByText('旧电脑')).toBeTruthy()
    fireEvent.click(oldAction)
    expect(screen.queryByRole('dialog', { name: '注销其他设备' })).toBeNull()

    const retry = group.getByRole('button', { name: '重试读取设备' })
    retry.focus()
    fireEvent.click(retry)
    expect(group.getByRole('status').textContent).toBe('正在重试读取设备…')
    expect(group.getByRole('alert').textContent).toBe('')
    expect(retry.getAttribute('aria-disabled')).toBe('true')
    expect(document.activeElement).toBe(retry)
    fireEvent.click(retry)
    await act(async () => failRetry())
    expect(bridge.listDevices).toHaveBeenCalledTimes(3)
    expect(group.getByRole('status').textContent).toBe('')
    expect(group.getByRole('alert').textContent).toBe('暂时无法读取设备。')
    expect(retry.getAttribute('aria-disabled')).toBe('false')
    expect(document.activeElement).toBe(retry)
    fireEvent.click(retry)
    expect(finishRetry).toBeTypeOf('function')
    await act(async () => finishRetry([newDevice]))
    expect(group.queryByText('暂时无法读取设备。')).toBeNull()
    expect(group.queryByText('旧电脑')).toBeNull()
    expect(group.queryByRole('button', { name: '重试读取设备' })).toBeNull()
    fireEvent.click(group.getByRole('button', { name: '注销设备 新电脑（C）' }))
    expect(await screen.findByRole('dialog', { name: '注销其他设备' })).toBeTruthy()
  })

  it.each(['失败', '更新'] as const)('注销使用完整回包，随后设备重查%s', async (outcome) => {
    const current = { ...ready, account, devicesRevision: 0 }
    const bridge = mockBridge(current)
    const first = { deviceId: 'DEVICE', displayName: '当前电脑', isCurrent: true, verified: true, lastSeenTs: null }
    const second = { ...first, deviceId: 'B', displayName: '将注销的电脑', isCurrent: false }
    const third = { ...second, deviceId: 'C', displayName: '刚登录的电脑' }
    const newer = { ...third, displayName: '新名称' }
    let finishProjection!: (snapshot: Snapshot) => void
    let finishList!: (result: '失败' | '更新') => void
    bridge.listDevices.mockResolvedValueOnce([first, second])
      .mockImplementationOnce(() => new Promise((resolve, reject) => {
        finishList = (result) => result === '失败' ? reject(new Error('synthetic list failure')) : resolve([first, newer])
      }))
      .mockResolvedValueOnce([first, newer])
    bridge.deleteDevice.mockImplementation(async () => {
      bridge.getSnapshot.mockImplementationOnce(() => new Promise((resolve) => { finishProjection = resolve }))
      return [first, third]
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    fireEvent.click(await screen.findByRole('button', { name: '注销设备 将注销的电脑（B）' }))
    click('继续注销')
    fireEvent.input(screen.getByLabelText('Matrix 密码'), { target: { value: 'synthetic-password' } })
    await act(async () => click('确认注销设备'))
    expect(finishProjection).toBeTypeOf('function')
    await waitFor(() => expect(finishList).toBeTypeOf('function'))
    await act(async () => finishList(outcome))
    await act(async () => finishProjection(current))
    expect(screen.queryByText('将注销的电脑')).toBeNull()
    expect(screen.getByText(outcome === '失败' ? '刚登录的电脑' : '新名称')).toBeTruthy()
    expect(screen.queryByText('正在读取设备…')).toBeNull()
    expect(screen.getByText('设备已注销。')).toBeTruthy()
    const group = within(screen.getByRole('region', { name: '设备' }))
    if (outcome === '失败') {
      expect(group.getByRole('alert').textContent).toBe('暂时无法读取设备。')
      fireEvent.click(group.getByRole('button', { name: '重试读取设备' }))
      await group.findByText('新名称')
      expect(group.queryByText('刚登录的电脑')).toBeNull()
      expect(group.getByRole('status').textContent).toBe('设备清单已更新。')
    }
    expect(group.queryByText('暂时无法读取设备。')).toBeNull()
  })

  it('首设备可以稍后设置，宿主收起提示后仍可从安全与设备设置密钥', async () => {
    const bridge = mockBridge({ account: { ...account, isFirstDevice: true, needsRecoveryPrompt: true } })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    await act(async () => click('稍后设置'))
    expect(bridge.dismissFirstDeviceRecoveryPrompt).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('button', { name: '立即设置' })).toBeNull()
    expect(bridge.setupRecoveryKey).not.toHaveBeenCalled()
    click('设置')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    expect(screen.getByRole('button', { name: '设置恢复密钥' })).toBeTruthy()
  })

  it.each(['setup', 'rotate'] as const)('恢复密钥 %s 在同一轮双击时只生成和领取一次', async (mode) => {
    const rotate = mode === 'rotate'
    const first = { ...account, isFirstDevice: true, needsRecoveryPrompt: true }
    const protectedAccount = { ...account, recoveryState: 'enabled', backupState: 'enabled' } as const
    const bridge = mockBridge({ account: rotate ? protectedAccount : first })
    let issue!: (value: { revealToken: string }) => void
    const generate = vi.fn(() => new Promise<{ revealToken: string }>((resolve) => { issue = resolve }))
    const claimOneTimeRecoveryKey = vi.fn(async () => 'synthetic-recovery-key')
    Object.assign(bridge, {
      setupRecoveryKey: rotate ? vi.fn() : generate,
      resetRecoveryKey: rotate ? generate : vi.fn(),
      claimOneTimeRecoveryKey,
      listDevices: vi.fn(async () => []),
    })
    render(<App bridge={bridge} />)
    if (rotate) {
      fireEvent.click(await screen.findByRole('button', { name: '设置' }))
      fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
      click('轮换恢复密钥')
    } else {
      fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    }
    const button = within(screen.getByRole('dialog', { name: rotate ? '轮换恢复密钥' : '设置恢复密钥' }))
      .getByRole('button', { name: rotate ? '确认轮换' : '生成恢复密钥' })
    await act(async () => {
      button.click()
      button.click()
    })
    expect(generate).toHaveBeenCalledTimes(1)
    expect(claimOneTimeRecoveryKey).not.toHaveBeenCalled()
    await act(async () => issue({ revealToken: 'synthetic-ticket' }))
    expect(claimOneTimeRecoveryKey).toHaveBeenCalledExactlyOnceWith('synthetic-ticket')
    expect(screen.getByText('synthetic-recovery-key')).toBeTruthy()
    click('我已保存')
    expect(screen.queryByText('synthetic-recovery-key')).toBeNull()
    expect(document.body.textContent).not.toContain('synthetic-ticket')
    expect(JSON.stringify(localStorage)).not.toMatch(/synthetic-(ticket|recovery-key)/)
  })

  it.each(['关闭时仍在生成', '关闭时仍在领取', '同设备换会话', '卸载'] as const)('密钥迟到回包在%s时被丢弃', async (scenario) => {
    const first = { ...account, isFirstDevice: true, needsRecoveryPrompt: true }
    const bridge = mockBridge({ account: first, sessionGeneration: 1 })
    let resolveIssue!: (ticket: { revealToken: string }) => void
    let resolveClaim!: (key: string) => void
    const claiming = scenario !== '关闭时仍在生成'
    if (claiming) bridge.setupRecoveryKey.mockResolvedValue({ revealToken: 'synthetic-late-ticket' })
    else bridge.setupRecoveryKey.mockReturnValue(new Promise((resolve) => { resolveIssue = resolve }))
    bridge.claimOneTimeRecoveryKey.mockReturnValue(new Promise((resolve) => { resolveClaim = resolve }))
    const app = render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    const dialog = screen.getByRole<HTMLDialogElement>('dialog', { name: '设置恢复密钥' })
    await act(async () => click('生成恢复密钥'))
    expect(bridge.setupRecoveryKey).toHaveBeenCalledTimes(1)
    if (claiming) expect(bridge.claimOneTimeRecoveryKey).toHaveBeenCalledTimes(1)
    if (scenario === '卸载') app.unmount()
    else if (scenario === '同设备换会话') {
      bridge.getSnapshot.mockResolvedValue({ ...ready, account: first, sessionGeneration: 2 })
      await waitFor(() => expect(dialog.isConnected).toBe(false), { timeout: 2500 })
    } else {
      escapeDialog(dialog)
      await waitFor(() => expect(dialog.isConnected).toBe(false))
    }
    if (scenario !== '卸载') click('立即设置')
    await act(async () => {
      if (claiming) resolveClaim('synthetic-late-key')
      else resolveIssue({ revealToken: 'synthetic-late-ticket' })
    })
    expect(screen.queryByText('synthetic-late-key')).toBeNull()
    expect(screen.queryByRole('button', { name: '我已保存' })).toBeNull()
    expect(bridge.claimOneTimeRecoveryKey).toHaveBeenCalledTimes(claiming ? 1 : 0)
  })

  it('未验证设备能重试请求、取消过期流程和报告不匹配，宿主快照决定门禁', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const current = { ...ready, account: unverified }
    const bridge = mockBridge(current)
    const comparison = { flowId: 'retry-flow', stage: 'keys_exchanged', initiatedHere: true, decimals: [1234, 2345, 3456] }
    bridge.requestSelfVerification.mockRejectedValueOnce(new Error('internal fixture'))
      .mockImplementationOnce(async () => {
        bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: { flowId: 'old', stage: 'created' } })
        return { flowId: 'old', stage: 'created' }
      })
      .mockImplementationOnce(async () => {
        bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: { ...comparison, stage: 'ready' } })
        return comparison
      })
    bridge.startSasVerification.mockImplementation(async () => {
      bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: comparison })
      return comparison
    })
    bridge.cancelVerification.mockRejectedValueOnce(new Error('expired fixture'))
    bridge.mismatchSasVerification.mockImplementation(async () => {
      const cancelled = { ...comparison, stage: 'cancelled', decimals: undefined }
      bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: cancelled })
      return cancelled
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '请求设备验证' }))
    await screen.findByText('暂时无法发送请求。确认另一台设备在线后重试。')
    expect(screen.queryByText('internal fixture')).toBeNull()
    await act(async () => click('请求设备验证'))
    await screen.findByText('等待另一台设备接受验证请求。')
    await act(async () => click('取消验证'))
    expect(bridge.cancelVerification).toHaveBeenCalledExactlyOnceWith('old')
    expect(screen.getByText('暂时无法取消，请重试。')).toBeTruthy()
    bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: { flowId: 'old', stage: 'cancelled' } })
    await screen.findByText('验证已取消或过期。可以发起新的验证。', {}, { timeout: 2500 })
    await act(async () => click('重新发起验证'))
    await act(async () => click('开始比对'))
    expect(screen.getByRole('list', { name: '比对数字' }).textContent).toBe('123423453456')
    await act(async () => click('不匹配'))
    expect(bridge.mismatchSasVerification).toHaveBeenCalledExactlyOnceWith('retry-flow')
    expect(screen.getByText('已因比对结果不一致而取消验证。')).toBeTruthy()
    expect(screen.queryByRole('navigation')).toBeNull()
  })

  it('恢复密钥和重置密码各用一次，宿主快照继续守住门禁', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const bridge = mockBridge({ account: unverified })
    bridge.recoverWithKey.mockRejectedValueOnce(new Error('private mock'))
    bridge.resetCryptoIdentity.mockResolvedValue(account)
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '使用恢复密钥' }))
    const key = screen.getByLabelText<HTMLInputElement>('恢复密钥')
    fireEvent.change(key, { target: { value: ' synthetic-input-key ' } })
    fireEvent.keyDown(key, { key: 'Enter', isComposing: true })
    expect(bridge.recoverWithKey).not.toHaveBeenCalled()
    await act(async () => fireEvent.keyDown(key, { key: 'Enter' }))
    expect(bridge.recoverWithKey).toHaveBeenCalledExactlyOnceWith('synthetic-input-key')
    expect(key.value).toBe('')
    expect(screen.getByText('无法用这把密钥恢复，请检查完整密钥后重试。')).toBeTruthy()
    click('取消')
    click('重置加密身份')
    expect(screen.queryByLabelText('Matrix 密码')).toBeNull()
    expect(screen.getByText(/以前的加密消息可能再也无法恢复/)).toBeTruthy()
    click('继续重置')
    const password = screen.getByLabelText<HTMLInputElement>('Matrix 密码')
    expect(document.activeElement).toBe(password)
    fireEvent.change(password, { target: { value: 'synthetic-reset-password' } })
    await act(async () => click('确认重置加密身份'))
    expect(bridge.resetCryptoIdentity).toHaveBeenCalledExactlyOnceWith('synthetic-reset-password')
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(JSON.stringify(localStorage)).not.toContain('synthetic-')
    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    await screen.findByText('暂无会话', {}, { timeout: 2500 })
  })

  it('单把恢复密钥提交后，由已验证快照打开工作区', async () => {
    const bridge = mockBridge({ account: { ...account, verificationState: 'unverified' } })
    bridge.recoverWithKey.mockImplementation(async () => {
      bridge.getSnapshot.mockResolvedValue({ ...ready, account })
      return account
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '使用恢复密钥' }))
    fireEvent.change(screen.getByLabelText('恢复密钥'), { target: { value: 'synthetic-single-recovery-key' } })
    await act(async () => click('验证恢复密钥'))
    expect(bridge.recoverWithKey).toHaveBeenCalledExactlyOnceWith('synthetic-single-recovery-key')
    expect(await screen.findByText('暂无会话')).toBeTruthy()
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('胶囊浮层独立于抽屉，支持消息、共享文件、未读私聊和成员状态', async () => {
    const { container } = render(<App bridge={mockBridge({ account, latencyMillis: 14 })} data={sample} />)
    await screen.findByRole('heading', { name: '大厅' })
    expect([...container.querySelectorAll('[data-capsule]')].map((node) => node.getAttribute('data-capsule')))
      .toEqual(['status', 'transfers', 'settings'])
    expect(screen.getByRole('list', { name: '聊天消息' }).textContent).toContain('今晚走山路')
    const statusTrigger = screen.getByRole('button', { name: '联机状态', description: '当前状态：服务已就绪' })
    fireEvent.click(statusTrigger)
    const status = screen.getByRole('dialog', { name: '联机状态' })
    expect(within(status).getByText('14 ms')).toBeTruthy()
    const toggle = within(status).getByRole('switch', { name: '允许游戏客户端联机' })
    fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-checked')).toBe('true')
    expect(screen.queryByRole('tab', { name: '联机服务' })).toBeNull()
    fireEvent.keyDown(toggle, { key: 'Escape' })
    expect(screen.queryByRole('dialog', { name: '联机状态' })).toBeNull()
    expect(document.activeElement).toBe(statusTrigger)
    click('传输任务')
    expect(within(screen.getByRole('dialog', { name: '传输任务' })).getByText('暂无传输任务')).toBeTruthy()
    click('空间信息')
    expect(screen.queryByRole('dialog', { name: '传输任务' })).toBeNull()
    expect(screen.getByRole('tab', { name: '联机服务', selected: true })).toBeTruthy()
    fireEvent.mouseDown(screen.getByRole('tab', { name: '文件' }), { button: 0 })
    expect(within(screen.getByRole('tabpanel', { name: '文件' })).getByText('路线.gpx')).toBeTruthy()
    fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
    const panel = screen.getByRole('tabpanel', { name: '成员' })
    expect(within(panel).getAllByRole('listitem').map((item) => item.textContent)).toEqual(['阿川在线', '阿青离线'])
    expect(screen.getByRole('button', { name: '私聊', description: '有未读消息' })).toBeTruthy()
    click('私聊')
    expect(screen.getByRole('button', { name: '好友', description: '有未读消息' })).toBeTruthy()
    expect(screen.getByRole('heading', { name: '好友', level: 1 })).toBeTruthy()
    expect(screen.queryByRole('tab', { name: '成员' })).toBeNull()
    expect(screen.getByRole('tab', { name: '联机服务', selected: true })).toBeTruthy()
    click('收起会话栏')
    expect(screen.queryByRole('complementary', { name: '会话列表' })).toBeNull()
    click('展开会话栏')
    expect(screen.getByRole('complementary', { name: '会话列表' })).toBeTruthy()
  })

  it('窄窗抽屉使用原生模态，Esc 关闭并恢复触发焦点', async () => {
    const { container } = render(<App bridge={mockBridge({ account })} />)
    await screen.findByText('暂无会话')
    const trigger = screen.getByRole('button', { name: '空间信息' })
    trigger.focus()
    fireEvent.click(trigger)
    expect(screen.getByRole('complementary', { name: '空间信息' })).toBeTruthy()
    width = 960
    act(() => resize())
    const drawer = screen.getByRole<HTMLDialogElement>('dialog', { name: '空间信息' })
    expect(drawer.open).toBe(true)
    expect(container.querySelector('.workspace-primary')?.hasAttribute('inert')).toBe(true)
    expect(document.activeElement).toBe(within(drawer).getByRole('tab', { name: '联机服务' }))
    escapeDialog(drawer)
    await waitFor(() => expect(drawer.isConnected).toBe(false))
    expect(container.querySelector('.workspace-primary')?.hasAttribute('inert')).toBe(false)
    await waitFor(() => expect(document.activeElement).toBe(trigger))
  })

  it.each([
    [{ checking: true }, '正在连接 EverNet 服务。'],
    [{ service: 'degraded' }, '暂时无法连接服务，请检查网络后重试。'],
    [{ localCore: 'error' }, '本地安全组件暂不可用，请重试。'],
  ] as const)('异常状态 %j 显示横幅，允许复制和重试', async (state, description) => {
    const bridge = mockBridge({ ...state, account })
    render(<App bridge={bridge} />)
    await screen.findByRole('button', { name: '复制诊断' })
    expect(within(screen.getByRole('main')).getByText(description)).toBeTruthy()
    click('复制诊断')
    expect(await screen.findByText('已复制')).toBeTruthy()
    expect(JSON.parse(writeText.mock.calls[0][0])).toEqual({ connectionState: 'offline', checking: false, configuration: 'valid', localCore: 'healthy', service: 'degraded',
      rustVersion: '0.1.0', appVersion: '0.1.0-s0a', clientVersion: '0.1.0-s0a' })
    click('重试')
    expect(bridge.retry).toHaveBeenCalledTimes(1)
  })

  it('轮询更新服务配置标志，重试探测期间保留异常和焦点，恢复后焦点回标题栏', async () => {
    const bridge = mockBridge({ account })
    render(<App bridge={bridge} />)
    const titleControl = await screen.findByRole('button', { name: '空间信息' })
    const main = within(screen.getByRole('main'))
    titleControl.focus()
    const announcement = screen.getByRole('status')
    const message = '服务配置异常，请稍后重试'
    expect(announcement.textContent).toBe('')
    expect(main.queryByRole('button', { name: '重试' })).toBeNull()

    const invalid = { ...ready, account, service: 'error', serverConfigInvalid: true } as const
    bridge.getSnapshot.mockResolvedValue(invalid)
    await main.findByText(message, { exact: true }, { timeout: 2500 })
    expect(document.activeElement).toBe(titleControl)
    expect(announcement.textContent).toBe(message)
    expect(screen.getAllByRole('status').filter((region) => region.textContent?.includes(message))).toEqual([announcement])
    const onAnnouncement = vi.fn()
    const updates = new MutationObserver(onAnnouncement)
    updates.observe(announcement, { childList: true, characterData: true, subtree: true })
    const status = screen.getByRole('button', { name: '联机状态', description: '当前状态：服务配置异常' })
    fireEvent.click(status)
    const panel = screen.getByRole('dialog', { name: '联机状态' })
    expect(within(panel).getByText('服务配置异常', { exact: true })).toBeTruthy()
    fireEvent.click(within(panel).getByRole('button', { name: '关闭联机状态' }))
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(3), { timeout: 2500 })
    expect(main.getByText(message, { exact: true })).toBeTruthy()

    bridge.retry.mockResolvedValue({ ...invalid, checking: true })
    const retry = screen.getByRole('button', { name: '重试' })
    retry.focus()
    await act(async () => fireEvent.click(retry))
    expect(bridge.retry).toHaveBeenCalledTimes(1)
    expect(main.getByText(message, { exact: true })).toBeTruthy()
    expect(document.activeElement).toBe(retry)
    expect(announcement.textContent).toBe(message)
    updates.disconnect()
    expect(onAnnouncement).not.toHaveBeenCalled()

    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    await waitFor(() => expect(screen.queryByRole('button', { name: '重试' })).toBeNull(), { timeout: 2500 })
    expect(document.activeElement).toBe(titleControl)
    expect(screen.getByRole('status')).toBe(announcement)
    expect(announcement.textContent).toBe('')
  }, 8000)

  it('工作区本地配置非法时仍能复制诊断，隐藏重试', async () => {
    render(<App bridge={mockBridge({ account, configuration: 'invalid' })} />)
    expect(await screen.findByRole('button', { name: '复制诊断' })).toBeTruthy()
    expect(within(screen.getByRole('main')).getByText('服务配置异常，请联系维护人员。', { exact: true })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()
  })

  it('消息输入保护 IME 选词与换行，普通 Enter 留下本地草稿', async () => {
    render(<App bridge={mockBridge({ account })} data={sample} />)
    const input = await screen.findByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
    fireEvent.change(input, { target: { value: '中文草稿' } })
    fireEvent.keyDown(input, { key: 'Enter', isComposing: true })
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229 })
    fireEvent.keyDown(input, { key: 'Enter', shiftKey: true })
    expect(screen.queryByText('消息功能尚未开放，草稿已保留。')).toBeNull()
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 13 })
    expect(screen.getByText('消息功能尚未开放，草稿已保留。')).toBeTruthy()
    expect(input.value).toBe('中文草稿')
  })

  it('可用快捷键筛选和跳转，空间表单只确认输入并告知后续可用', async () => {
    render(<App bridge={mockBridge({ account })} data={sample} />)
    await screen.findByRole('heading', { name: '大厅' })
    fireEvent.keyDown(document, { key: 'k', ctrlKey: true })
    const search = screen.getByRole('combobox', { name: '搜索会话' })
    fireEvent.keyDown(search, { key: 'ArrowDown' })
    expect(screen.getByRole('option', { selected: true }).textContent).toContain('分享')
    fireEvent.keyDown(search, { key: 'Enter', keyCode: 229 })
    expect(screen.getByRole('dialog', { name: '快速跳转' })).toBeTruthy()
    fireEvent.keyDown(search, { key: 'Enter', keyCode: 13 })
    expect(screen.getByRole('heading', { name: '分享', level: 1 })).toBeTruthy()
    click('创建或加入空间')
    click('创建空间')
    expect(screen.getByLabelText('空间名称').getAttribute('aria-invalid')).toBe('true')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '加入' }), { button: 0 })
    fireEvent.change(screen.getByLabelText('邀请码'), { target: { value: 'invite' } })
    click('加入空间')
    expect(screen.getByText('邀请码将在空间功能上线后可用。')).toBeTruthy()
  })

  it('设置四栏切换主题、查看安全状态、调整偏好，并确认退出回到登录页', async () => {
    const bridge = mockBridge({ account, clientVersion: '1.2.3' })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    click('设置')
    const dialog = screen.getByRole<HTMLDialogElement>('dialog', { name: '设置' })
    expect(dialog.open).toBe(true)
    const tabs = within(dialog).getByRole('tablist', { name: '设置分类' })
    expect(within(tabs).getAllByRole('tab').map((tab) => tab.textContent)).toEqual(['通用', '账号', '安全与设备', '联机与传输'])
    for (const value of ['1.2.3', '⌘K / Ctrl+K', '⌘. / Ctrl+.', 'Enter', 'Shift+Enter']) {
      expect(within(dialog).getByText(value)).toBeTruthy()
    }
    fireEvent.change(within(dialog).getByLabelText('主题'), { target: { value: 'light' } })
    expect(document.documentElement.dataset.theme).toBe('light')
    fireEvent.mouseDown(within(tabs).getByRole('tab', { name: '安全与设备' }), { button: 0 })
    expect(within(dialog).getByText('备份未启用')).toBeTruthy()
    expect(await within(dialog).findByText('暂无设备。')).toBeTruthy()
    fireEvent.mouseDown(within(tabs).getByRole('tab', { name: '联机与传输' }), { button: 0 })
    const toggle = within(dialog).getByRole('switch', { name: '允许游戏客户端联机' })
    fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-checked')).toBe('true')
    expect(within(dialog).getByText('~/Downloads/EverNet')).toBeTruthy()
    expect(within(dialog).getByText('文件传输功能将于后续版本开放')).toBeTruthy()
    expect(within(dialog).queryByText(/诊断|服务器地址|127\.0\.0\.1/)).toBeNull()
    fireEvent.mouseDown(within(tabs).getByRole('tab', { name: '账号' }), { button: 0 })
    expect(within(dialog).getByText('小明')).toBeTruthy()
    const logout = within(dialog).getByRole('button', { name: '退出登录' })
    logout.focus()
    fireEvent.click(logout, { detail: 0 })
    expect(document.activeElement).toBe(within(dialog).getByRole('button', { name: '取消' }))
    fireEvent.click(document.activeElement!, { detail: 0 })
    expect(document.activeElement).toBe(within(dialog).getByRole('button', { name: '退出登录' }))
    click('退出登录')
    expect(bridge.signOut).not.toHaveBeenCalled()
    click('确认退出')
    expect(await screen.findByRole('button', { name: '登录' })).toBeTruthy()
    expect(bridge.signOut).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('退出后忽略先发出的已验证账号快照', async () => {
    const bridge = mockBridge({ account })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    let resolveOld!: (snapshot: Snapshot) => void
    bridge.getSnapshot.mockReturnValueOnce(new Promise((resolve) => { resolveOld = resolve }))
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(2), { timeout: 2200 })
    click('设置')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '账号' }), { button: 0 })
    click('退出登录')
    click('确认退出')
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' })
    await act(async () => resolveOld({ ...ready, account }))
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.getByRole('heading', { name: '欢迎使用 EverNet' })).toBeTruthy()
  })
})

it('传输浮层展示进行中、暂停和已完成任务，支持两步取消及撤销', async () => {
  const data: WorkspaceData = { ...sample, transfers: [
    { id: 'a', name: '山地地图', status: 'active', progress: 42 },
    { id: 'b', name: '营地照片', status: 'paused', progress: 20 },
    { id: 'c', name: '徒步视频', status: 'completed', progress: 100 },
  ] }
  render(<App bridge={mockBridge({ account })} data={data} />)
  await screen.findByRole('heading', { name: '大厅' })
  click('传输任务')
  const panel = screen.getByRole('dialog', { name: '传输任务' })
  const [active, paused, complete] = within(panel).getAllByRole('listitem').map((row) => within(row))
  expect(active.getByRole<HTMLProgressElement>('progressbar', { name: '山地地图' }).value).toBe(42)
  expect(paused.getByText('已暂停')).toBeTruthy()
  expect(complete.getByText('已完成')).toBeTruthy()
  expect(complete.queryByRole('button')).toBeNull()
  fireEvent.click(active.getByRole('button', { name: '暂停' }))
  expect(active.getByText('已暂停')).toBeTruthy()
  fireEvent.click(active.getByRole('button', { name: '继续' }))
  expect(active.getByText('下载中')).toBeTruthy()
  fireEvent.click(active.getByRole('button', { name: '取消' }))
  expect(active.getByRole('progressbar')).toBeTruthy()
  const keep = active.getByRole('button', { name: '保留' })
  await waitFor(() => expect(document.activeElement).toBe(keep))
  fireEvent.click(keep)
  expect(active.queryByRole('button', { name: '确认取消' })).toBeNull()
  fireEvent.click(active.getByRole('button', { name: '取消' }))
  fireEvent.click(active.getByRole('button', { name: '确认取消' }))
  expect(active.queryByRole('progressbar')).toBeNull()
  fireEvent.click(active.getByRole('button', { name: '撤销取消' }))
  expect(active.getByRole<HTMLProgressElement>('progressbar').value).toBe(42)
})

it.each(['重试', '复制诊断'] as const)('连接恢复后把 %s 的焦点还给标题栏', async (action) => {
  const bridge = mockBridge({ account, service: 'degraded' })
  render(<App bridge={bridge} />)
  const button = await screen.findByRole('button', { name: action })
  button.focus()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account })
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: '空间信息' })), { timeout: 2500 })
  expect(screen.queryByRole('button', { name: action })).toBeNull()
})

it('320px 默认收起会话栏，可打开并用 Escape 恢复标题栏焦点', async () => {
  width = 320
  render(<App bridge={mockBridge({ account })} data={sample} />)
  const trigger = await screen.findByRole('button', { name: '展开会话栏' })
  expect(screen.queryByRole('complementary', { name: '会话列表' })).toBeNull()
  click('展开会话栏')
  const sidebar = screen.getByRole('complementary', { name: '会话列表' })
  expect(document.activeElement).toBe(within(sidebar).getByRole('button', { name: '收起会话栏' }))
  expect(screen.getByRole('main').hasAttribute('inert')).toBe(true)
  const room = within(sidebar).getByRole('button', { name: '大厅' })
  room.focus()
  fireEvent.keyDown(room, { key: 'Escape' })
  expect(screen.queryByRole('complementary', { name: '会话列表' })).toBeNull()
  expect(screen.getByRole('main').hasAttribute('inert')).toBe(false)
  await waitFor(() => expect(document.activeElement).toBe(trigger))
})

const picture = { event_id: '$photo', resource_ref: 'chat:photo', source_id: 'source', access: 'available',
  media_kind: 'image', filename: '山脊.png', mime_type: 'image/png', plaintext_size: 4096 } as const satisfies S4AttachmentCard

function attachmentFixture(room: S3Room = s3Group) {
  const { bridge, host } = s3SpaceFixture()
  host.room = room
  host.timeline = [picture.event_id, '$file', '$audio'].map((event_id) => ({
    event_id, sender_mxid: account.mxid, timestamp_ms: 10, kind: 'message', text: '[附件]', edited: false,
  } as S3TimelineItem))
  const cards: S4AttachmentCard[] = [picture,
    { ...picture, event_id: '$file', resource_ref: 'chat:file', source_id: 'file', media_kind: 'file', filename: '路线.gpx', mime_type: 'application/gpx+xml' },
    { ...picture, event_id: '$audio', resource_ref: 'chat:audio', source_id: 'audio', media_kind: 'audio', filename: '风声.mp3', mime_type: 'audio/mpeg', duration_ms: 63000 }]
  return Object.assign(bridge, {
    listAttachmentCards: vi.fn<S4Bridge['listAttachmentCards']>(async ({ cursor }) => ({ ok: true,
      value: { items: cursor ? cards.slice(1) : cards.slice(0, 1), next_cursor: cursor ? null : 'more' } })),
    openFilePreview: vi.fn<S4Bridge['openFilePreview']>(),
    closeFilePreview: vi.fn<S4Bridge['closeFilePreview']>().mockResolvedValue({ ok: true, value: null }),
  })
}

it.each([s3Group, verifiedDirect, { ...s3Group, kind: 'space_room', space_id: 'space-a', binding_id: 'binding-a' } as const])(
  'renders paged attachment metadata without edit actions in $kind', async (room) => {
    const bridge = attachmentFixture(room)
    render(<App bridge={bridge} />)
    if (room.kind === 'space_room') await openS3Space()
    else await openS3Room()
    await screen.findByText('山脊.png')
    screen.getByText('路线.gpx')
    screen.getByText(/1:03/)
    expect(screen.queryByRole('button', { name: '编辑' })).toBeNull()
    expect(bridge.listAttachmentCards).toHaveBeenCalledWith(expect.objectContaining({ session_generation: 42, room_id: room.room_id, cursor: 'more' }))
  })

it.each([30 << 20, (30 << 20) + 1])('preview limits at %i bytes preserve save and revoke', async (plaintext_size) => {
  const bridge = attachmentFixture()
  bridge.listAttachmentCards.mockResolvedValue({ ok: true, value: { next_cursor: null, items: [
    { ...picture, plaintext_size },
    { ...picture, event_id: '$audio', source_id: 'voice', media_kind: 'audio', duration_ms: 60000, mime_type: 'audio/mpeg', plaintext_size },
    { ...picture, event_id: '$file', source_id: 'file', media_kind: 'file', mime_type: 'audio/wave', plaintext_size },
  ] } })
  render(<App bridge={bridge} />)
  await openS3Room()
  for (const name of ['图片', '语音', '文件']) {
    const card = within(await screen.findByRole('region', { name }))
    card.getByRole('button', { name: '另存为' })
    card.getByRole('button', { name: '撤回附件' })
    const button = card.queryByRole('button', { name: name === '图片' ? '查看原图' : '播放音频' })
    if (plaintext_size === 30 << 20) expect(button).toBeTruthy()
    else {
      expect(button).toBeNull()
      card.getByText(name === '图片' ? '超过 30 MiB，请另存为查看' : '超过 30 MiB，请另存为播放')
    }
  }
})

const preview = { session_generation: 42, token: 'valid', url: 'mygo://localhost/__evernet_preview/valid',
  mime_type: 'image/png', expires_at: 2000000000 } as const

it('paged attachment closes its source on revocation and discards stale access', async () => {
  const poll = observeS3Polling()
  const bridge = attachmentFixture()
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: preview })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '查看原图' }))
  const dialog = await screen.findByRole('dialog', { name: '山脊.png' })
  expect(within(dialog).getByRole('img').getAttribute('src')).toBe(preview.url)
  bridge.listAttachmentCards.mockResolvedValueOnce({ ok: true, value: { items: [{ ...picture, access: 'revoked' }], next_cursor: null } })
  await poll(2000)
  await poll(2000)
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(screen.queryByText(picture.filename)).toBeNull()
  expect(bridge.closeFilePreview).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, token: 'valid' })
})

it('paged attachment releases a preview returned after leaving the room', async () => {
  const bridge = attachmentFixture()
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['openFilePreview']>>>()
  bridge.openFilePreview.mockReturnValue(pending.promise)
  const view = render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '播放音频' }))
  view.unmount()
  await act(async () => pending.finish({ ok: true, value: { ...preview, mime_type: 'audio/mpeg' } }))
  expect(bridge.closeFilePreview).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, token: 'valid' })
})

it('paged attachment rejects a URL for another token', async () => {
  const bridge = attachmentFixture()
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: { ...preview, token: 'different' } })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '查看原图' }))
  await screen.findByText('预览失败，请重试。')
  expect(screen.queryByRole('img', { name: picture.filename })).toBeNull()
  expect(bridge.closeFilePreview).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, token: 'different' })
})

it('paged attachment uses native tokens and source-bound save and revoke', async () => {
  const bridge = Object.assign(attachmentFixture(), {
    chooseS4File: vi.fn<S4Bridge['chooseS4File']>(async ({ media_kind }) => ({ ok: true,
      value: { selection_token: media_kind, filename: 'local', size: 55 } })),
    sendChatAttachment: vi.fn<S4Bridge['sendChatAttachment']>(async ({ room_id, operation_id }) => ({ ok: true,
      value: { room_id, operation_id, action: { kind: 'text', text: '[附件]' }, state: 'sent', event_id: '$new' } })),
    saveS4File: vi.fn<S4Bridge['saveS4File']>().mockResolvedValue({ ok: true, value: { status: 'saved' } }),
    revokeChatAttachment: vi.fn<S4Bridge['revokeChatAttachment']>().mockResolvedValue({ ok: true, value: null }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(picture.filename)
  expect(screen.queryByRole('button', { name: /发送音频|发送语音/ })).toBeNull()
  await act(async () => click('语音'))
  await screen.findByText('麦克风不可用，请检查设备和录音权限。')
  for (const [name, media_kind] of [['发送图片', 'image'], ['发送文件', 'file']]) {
    await act(async () => click(name))
    expect(bridge.chooseS4File).toHaveBeenLastCalledWith({ session_generation: 42, media_kind })
    expect(bridge.sendChatAttachment).toHaveBeenLastCalledWith({ session_generation: 42, media_kind,
      room_id: s3Group.room_id, operation_id: expect.any(String), selection_token: media_kind })
  }
  const image = within(screen.getByRole('region', { name: '图片' }))
  fireEvent.click(image.getByRole('button', { name: '另存为' }))
  await image.findByText('已保存')
  const source = { session_generation: 42, resource_ref: picture.resource_ref, source_id: picture.source_id }
  expect(bridge.saveS4File).toHaveBeenCalledExactlyOnceWith(source)
  fireEvent.click(image.getByRole('button', { name: '撤回附件' }))
  await act(async () => click('确认撤回'))
  expect(bridge.revokeChatAttachment).toHaveBeenCalledExactlyOnceWith({ ...source, room_id: s3Group.room_id, event_id: picture.event_id })
  expect(bridge.sendChatOperation).not.toHaveBeenCalled()
  screen.getByText('附件已撤回')
})

it('paged attachment discards a native selection after a room switch', async () => {
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['chooseS4File']>>>()
  const bridge = Object.assign(attachmentFixture(), {
    chooseS4File: vi.fn<S4Bridge['chooseS4File']>().mockReturnValue(pending.promise),
    sendChatAttachment: vi.fn<S4Bridge['sendChatAttachment']>(),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(picture.filename)
  click('发送图片')
  expect(bridge.chooseS4File).toHaveBeenCalledOnce()
  await act(async () => click('空间'))
  await act(async () => pending.finish({ ok: true, value: { filename: 'x', selection_token: 'old', size: 2 } }))
  expect(bridge.sendChatAttachment).not.toHaveBeenCalled()
})

it('paged attachment transfer capsule accepts only newer session snapshots and sends task actions', async () => {
  const poll = observeS3Polling()
  const { task, snapshot } = transferFixture()
  let current = snapshot
  const bridge = Object.assign(attachmentFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>(async () => ({ ok: true, value: current })),
    setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>().mockResolvedValue({ ok: true, value: null }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  await screen.findByText(task.filename)
  for (const [session_generation, revision] of [[41, 99], [42, 6], [42, 7]]) {
    current = { ...snapshot, session_generation, revision, tasks: [] }
    await poll(1000)
    screen.getByText('31%')
  }
  const command = async (label: string, action: string) => {
    await act(async () => click(label))
    expect(bridge.setFileTaskAction).toHaveBeenLastCalledWith({ session_generation: 42, task_id: 'download', action })
  }
  await command('暂停', 'pause')
  screen.getByText('下载中')
  current = { ...snapshot, revision: 8, tasks: [{ ...task, status: 'paused' }], capsule: { active: 0, paused: 1, failed: 0 } }
  await poll(1000)
  await command('继续', 'resume')
  click('取消')
  expect(document.activeElement).toBe(screen.getByRole('button', { name: '保留' }))
  click('保留')
  expect(bridge.setFileTaskAction).toHaveBeenCalledTimes(2)
  click('取消')
  await command('确认取消', 'cancel')
  expect(document.activeElement).toBe(screen.getByRole('button', { name: '关闭传输任务' }))
  current = { ...snapshot, revision: 9, capsule: { active: 0, failed: 1, paused: 0 },
    tasks: [{ ...task, status: 'failed', error: { stage: 'verification', reason: 'REASON_FILE_CONTENT_INVALID' } }] }
  await poll(1000)
  screen.getByText('校验失败')
  await command('重试', 'retry')
  current = { ...snapshot, revision: 10, tasks: [{ ...task, status: 'revoked' }] }
  await poll(1000)
  screen.getByText('附件已撤回')
  expect(screen.queryByText(task.filename)).toBeNull()
})

it('paged attachment resolves literal text separately and hides edit and redact during same-size page replacement', async () => {
  const poll = observeS3Polling()
  const bridge = attachmentFixture()
  const literal = { event_id: '$literal', sender_mxid: account.mxid, timestamp_ms: 10,
    kind: 'message', text: '[附件]', edited: false } as const
  bridge.listTimeline.mockResolvedValue({ ok: true, session_generation: 42, revision: 1,
    value: { items: [literal], next_cursor: null } })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '编辑' })
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['listAttachmentCards']>>>()
  bridge.listAttachmentCards.mockReturnValue(pending.promise)
  bridge.listTimeline.mockResolvedValue({ ok: true, session_generation: 42, revision: 2,
    value: { items: [{ ...literal, event_id: picture.event_id }], next_cursor: null } })
  await poll(2000)
  expect(screen.queryByRole('button', { name: '编辑' })).toBeNull()
  expect(screen.queryByRole('button', { name: '撤回' })).toBeNull()
  await act(async () => pending.finish({ ok: true, value: { items: [picture], next_cursor: null } }))
  await screen.findByText(picture.filename)
})

it.each(['snapshot', 'action'])('paged attachment closes a preview for REASON_FILE_CLOSED from %s', async (origin) => {
  const poll = observeS3Polling()
  const task = { task_id: 'active', source: { resource_ref: picture.resource_ref, source_id: picture.source_id },
    direction: 'download', filename: picture.filename, bytes_transferred: 1, total_bytes: 100 } as const
  let failed = false
  const bridge = Object.assign(attachmentFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>(async () => ({ ok: true, value: {
      session_generation: 42, revision: failed ? 2 : 1, capsule: { active: failed ? 0 : 1, paused: 0, failed: failed ? 1 : 0 },
      tasks: [failed ? { ...task, status: 'failed', error: { stage: 'authorization', reason: 'REASON_FILE_CLOSED' } } :
        { ...task, status: 'active' }], policy: { contribute: false, rate_limit_bytes_per_second: null, cache_quota_bytes: 100,
        allow_on_battery: false, allow_metered_network: false },
    } })),
    setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>(),
  })
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['setFileTaskAction']>>>()
  bridge.setFileTaskAction.mockReturnValue(pending.promise)
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: preview })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByRole('button', { name: '查看原图' })
  if (origin === 'action') {
    click('传输任务')
    click('暂停')
    click('关闭传输任务')
  }
  click('查看原图')
  await screen.findByRole('img', { name: picture.filename })
  if (origin === 'snapshot') {
    failed = true
    await poll(1000)
  } else await act(async () => pending.finish({ ok: false, reason: 'REASON_FILE_CLOSED' }))
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(bridge.closeFilePreview).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, token: preview.token })
  screen.getByText('附件已撤回')
})

it.each(['reject', 'result'])('paged attachment sanitizes preview close failure via %s', async (mode) => {
  const warning = vi.spyOn(console, 'warn').mockImplementation(() => {})
  const bridge = attachmentFixture()
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: preview })
  if (mode === 'reject') bridge.closeFilePreview.mockRejectedValue(new Error(preview.url))
  else bridge.closeFilePreview.mockResolvedValue({ ok: false, reason: 'REASON_UNAVAILABLE' })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '查看原图' }))
  await screen.findByRole('img', { name: picture.filename })
  click('关闭山脊.png')
  await waitFor(() => expect(warning).toHaveBeenCalledExactlyOnceWith('附件预览关闭未确认。'))
  expect(screen.queryByRole('dialog')).toBeNull()
})

function transferFixture() {
  const task = { task_id: 'download', source: { source_id: picture.source_id, resource_ref: picture.resource_ref },
    direction: 'download', status: 'active', filename: '雪峰.png', bytes_transferred: 31, total_bytes: 100 } as const
  const snapshot: S4TransferSnapshot = { session_generation: 42, revision: 7, capsule: { active: 1, paused: 0, failed: 0 },
    tasks: [task], policy: { contribute: false, rate_limit_bytes_per_second: null, cache_quota_bytes: 100,
      allow_on_battery: false, allow_metered_network: false } }
  return { task, snapshot }
}

it('paged attachment applies a higher revoked revision from an earlier poll after a forced refresh', async () => {
  const poll = observeS3Polling()
  const { task, snapshot } = transferFixture()
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['getS4TransferSnapshot']>>>()
  const bridge = Object.assign(attachmentFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>().mockResolvedValue({ ok: true, value: snapshot }),
    setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>().mockResolvedValue({ ok: true, value: null }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  await screen.findByText(task.filename)
  bridge.getS4TransferSnapshot.mockReturnValueOnce(pending.promise).mockResolvedValue({ ok: true,
    value: { ...snapshot, revision: 8, tasks: [{ ...task, status: 'paused' }] } })
  await poll(1000)
  await act(async () => click('暂停'))
  screen.getByText('已暂停')
  await act(async () => pending.finish({ ok: true, value: { ...snapshot, revision: 9, tasks: [{ ...task, status: 'revoked' }] } }))
  screen.getByText('已撤权')
  screen.getByText('附件已撤回')
})

function memoryAudio(response = Promise.resolve(new Response('mp3', { headers: { 'Content-Type': 'audio/mpeg' } }))) {
  const fetchAudio = vi.fn<typeof fetch>().mockReturnValue(response)
  vi.stubGlobal('fetch', fetchAudio)
  const create = vi.fn(() => 'blob:voice')
  const revoke = vi.fn()
  vi.stubGlobal('URL', class extends URL {
    static createObjectURL = create
    static revokeObjectURL = revoke
  })
  const pause = vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {})
  const load = vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {})
  return { fetchAudio, create, revoke, pause, load }
}

async function openVoicePreview() {
  const bridge = attachmentFixture()
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: { ...preview, mime_type: 'audio/mpeg' } })
  const view = render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '播放音频' }))
  return { bridge, view }
}

it.each(['close', 'unmount', 'local revoke'] as const)('memory audio releases the player on %s', async (reason) => {
  const { fetchAudio, create, revoke, pause, load } = memoryAudio()
  const poll = observeS3Polling()
  const { bridge, view } = await openVoicePreview()
  const player = await screen.findByLabelText('风声.mp3', { selector: 'audio' })
  expect(player.getAttribute('src')).toBe('blob:voice')
  expect(create).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type: 'audio/mpeg', size: 3 }))
  expect(fetchAudio).toHaveBeenCalledWith(preview.url, expect.objectContaining({ signal: expect.any(AbortSignal) }))
  if (reason === 'unmount') view.unmount()
  else if (reason === 'close') fireEvent.click(screen.getByRole('button', { name: '关闭风声.mp3' }))
  else {
    bridge.listAttachmentCards.mockResolvedValue({ ok: true, value: { next_cursor: null, items: [
      { ...picture, event_id: '$audio', source_id: 'audio', access: 'revoked' },
    ] } })
    await poll(2000)
  }
  await waitFor(() => expect(player.hasAttribute('src')).toBe(false))
  expect(pause).toHaveBeenCalledOnce()
  expect(load).toHaveBeenCalledOnce()
  expect(revoke).toHaveBeenCalledExactlyOnceWith('blob:voice')
  expect(bridge.closeFilePreview).toHaveBeenCalledOnce()
})

it.each([
  { token: 'valid', source_id: 'other', session_generation: 42 },
  { token: 'other', source_id: 'audio', session_generation: 42 },
  { token: '', source_id: '', session_generation: 42 },
  { token: '', source_id: '', session_generation: 43 },
])('memory audio aborts an in-flight fetch on host revocation token=$token source=$source_id generation=$session_generation', async (event) => {
  const pending = pendingS3<Response>()
  const { fetchAudio, create } = memoryAudio(pending.promise)
  const off = vi.fn()
  const on = vi.fn((_name: string, _listener: (payload: typeof event) => void) => off)
  vi.stubGlobal('mygo', { on })
  await openVoicePreview()
  await waitFor(() => expect(fetchAudio).toHaveBeenCalledOnce())
  expect(on).toHaveBeenCalledWith('s4:preview-revoked', expect.any(Function))
  const emit = on.mock.calls[0][1]
  const signal = fetchAudio.mock.calls[0][1]?.signal
  act(() => emit({ token: 'other', source_id: 'other', session_generation: 42 }))
  expect(signal?.aborted).toBe(false)
  act(() => emit(event))
  expect(signal?.aborted).toBe(true)
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(off).toHaveBeenCalledOnce()
  await act(async () => pending.finish(new Response('late', { headers: { 'Content-Type': 'audio/mpeg' } })))
  expect(create).not.toHaveBeenCalled()
})

it('memory audio accepts exactly 30 MiB without a declared length', async () => {
  const body = new Uint8Array(30 << 20)
  const { create } = memoryAudio(Promise.resolve(new Response(body, { headers: { 'Content-Type': 'audio/mpeg' } })))
  await openVoicePreview()
  await screen.findByLabelText('风声.mp3', { selector: 'audio' })
  expect(create).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ size: 31457280 }))
})

it.each(['unsafe', 'too large', 'oversized stream'] as const)('memory audio rejects %s responses', async (failure) => {
  const headers = new Headers({ 'Content-Type': failure === 'unsafe' ? 'text/html' : 'audio/mpeg' })
  if (failure === 'too large') headers.set('Content-Length', '31457281')
  const body = failure === 'oversized stream' ? new Uint8Array(31457281) : 'test'
  const { create } = memoryAudio(Promise.resolve(new Response(body, { headers })))
  const { bridge } = await openVoicePreview()
  await screen.findByText('预览失败，请重试。')
  expect(create).not.toHaveBeenCalled()
  expect(bridge.closeFilePreview).toHaveBeenCalledOnce()
})

it('paged attachment keeps playing visible audio while another attachment resolves', async () => {
  memoryAudio()
  const poll = observeS3Polling()
  const bridge = attachmentFixture()
  const audio = { ...currentMessage, event_id: '$audio', text: '[附件]' } as const
  bridge.listTimeline.mockResolvedValue({ ok: true, session_generation: 42, revision: 1,
    value: { items: [audio], next_cursor: null } })
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: { ...preview, mime_type: 'audio/mpeg' } })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '播放音频' }))
  const player = await screen.findByLabelText('风声.mp3', { selector: 'audio' })
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['listAttachmentCards']>>>()
  bridge.listAttachmentCards.mockReturnValue(pending.promise)
  bridge.listTimeline.mockResolvedValue({ ok: true, session_generation: 42, revision: 2,
    value: { items: [{ ...audio, event_id: picture.event_id }, audio], next_cursor: null } })
  await poll(2000)
  expect(player.isConnected).toBe(true)
  expect(bridge.closeFilePreview).not.toHaveBeenCalled()
  await act(async () => pending.finish({ ok: true, value: { items: [picture, {
    ...picture, event_id: '$audio', resource_ref: 'chat:audio', source_id: 'audio', media_kind: 'audio',
    filename: '风声.mp3', mime_type: 'audio/mpeg', duration_ms: 63000 }], next_cursor: null } }))
  expect(player.isConnected).toBe(true)
  expect(bridge.openFilePreview).toHaveBeenCalledOnce()
})

it.each(['completed', 'revoked', 'removed'] as const)(
  'paged attachment restores focus when the focused transfer is %s', async (status) => {
    const poll = observeS3Polling()
    const { task, snapshot } = transferFixture()
    const bridge = Object.assign(attachmentFixture(), {
      getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>().mockResolvedValue({ ok: true, value: snapshot }),
    })
    render(<App bridge={bridge} />)
    await openS3Room()
    click('传输任务')
    const pause = await screen.findByRole('button', { name: '暂停' })
    pause.focus()
    bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 8,
      tasks: status === 'removed' ? [] : [{ ...task, status }] } })
    await poll(1000)
    expect(document.activeElement).toBe(screen.getByRole('button', { name: '关闭传输任务' }))
  })

const privateCard = {
  resource_ref: 'priv:29804427-3431-4692-84a7-0e12081e33c4', source_id: 'ridge',
  target: { kind: 'space_file', space_id: 'space-a' }, filename: '雪线.png',
  plaintext_size: 512, mime_type: 'image/png', origin_mxid: '@peer:matrix.example', published_at: 100,
} as const

function privateFixture() {
  return Object.assign(s3SpaceFixture().bridge, {
    listSpaceFiles: vi.fn<S4Bridge['listSpaceFiles']>(async ({ cursor }) => ({ ok: true,
      value: cursor ? { items: [privateCard, { ...privateCard, source_id: 'other', filename: '湖泊.png',
        target: { kind: 'space_file', space_id: 'space-b' } }], next_cursor: null } : { items: [], next_cursor: 'more' } })),
    listDirectFiles: vi.fn<S4Bridge['listDirectFiles']>().mockResolvedValue({ ok: true, value: { items: [], next_cursor: null } }),
    listFileGrants: vi.fn<S4Bridge['listFileGrants']>().mockResolvedValue({ ok: true, value: { items: [], next_cursor: null } }),
  })
}

async function openPrivateFiles() {
  await openS3Space()
  fireEvent.click(screen.getByRole('button', { name: '空间信息' }))
  fireEvent.mouseDown(screen.getByRole('tab', { name: '文件' }), { button: 0 })
  return within(await screen.findByRole('tabpanel', { name: '文件' }))
}

it('S4 private files show verified cards only for the selected space and fail closed on manifest errors', async () => {
  const bridge = privateFixture()
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  await panel.findByText(privateCard.filename)
  panel.getByText(/发布者已核验/)
  panel.getByText(/512 B/)
  panel.getByText(privateCard.resource_ref)
  expect(panel.queryByText('湖泊.png')).toBeNull()
  expect(bridge.listSpaceFiles).toHaveBeenCalledWith(expect.objectContaining({ session_generation: 42, space_id: 'space-a', cursor: 'more' }))
  expect(bridge.listDirectFiles).not.toHaveBeenCalled()
  bridge.listSpaceFiles.mockResolvedValue({ ok: false, reason: 'REASON_FILE_MANIFEST_INVALID' })
  fireEvent.click(panel.getByText('刷新'))
  await panel.findByText(/清单验签失败/)
  expect(panel.queryByText(privateCard.filename)).toBeNull()
})

const privateSource = { resource_ref: privateCard.resource_ref, source_id: privateCard.source_id }
const pendingGrant = { ...privateSource, grant_id: 'a', visitor_device_ref: 'this-device', status: 'pending', hard_exp: null } as const
const approvedGrant = { ...pendingGrant, status: 'approved', hard_exp: 4102444800 } as const

it('S4 private grant follows this device through request, download, preview, save, expiry and permanent revocation', async () => {
  const bridge = Object.assign(privateFixture(), {
    requestFileGrant: vi.fn<S4Bridge['requestFileGrant']>(async () => {
      bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [pendingGrant], next_cursor: null } })
      return { ok: true, value: pendingGrant }
    }),
    startFileDownload: vi.fn<S4Bridge['startFileDownload']>().mockResolvedValue({ ok: true, value: { task_id: 'download' } }),
    saveS4File: vi.fn<S4Bridge['saveS4File']>().mockResolvedValue({ ok: true, value: { status: 'saved' } }),
    openFilePreview: vi.fn<S4Bridge['openFilePreview']>().mockResolvedValue({ ok: true, value: {
      token: 'peak', session_generation: 42, url: 'mygo://localhost/__evernet_preview/peak', mime_type: 'image/png', expires_at: 4102444800 } }),
    closeFilePreview: vi.fn<S4Bridge['closeFilePreview']>().mockResolvedValue({ ok: true, value: null }),
  })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [{ ...approvedGrant, visitor_device_ref: 'other' }], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  fireEvent.click(await panel.findByText('申请访问'))
  const input = { ...privateSource, session_generation: 42 }
  expect(bridge.requestFileGrant).toHaveBeenCalledWith(input)
  await panel.findByText('待审批')
  expect(panel.queryByText('另存为')).toBeNull()
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [{ ...approvedGrant, hard_exp: 1 }], next_cursor: null } })
  fireEvent.click(panel.getByText('刷新'))
  await panel.findByText('已过期')
  expect(panel.queryByText('下载')).toBeNull()
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant], next_cursor: null } })
  fireEvent.click(panel.getByText('刷新'))
  fireEvent.click(await panel.findByText('下载'))
  expect(bridge.startFileDownload).toHaveBeenCalledWith(input)
  await panel.findByText('已加入下载任务')
  fireEvent.click(panel.getByText('另存为'))
  expect(bridge.saveS4File).toHaveBeenCalledWith(input)
  await panel.findByText('已保存')
  fireEvent.click(panel.getByText('预览'))
  expect((await screen.findByAltText(privateCard.filename)).getAttribute('src')).toBe('mygo://localhost/__evernet_preview/peak')
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant,
    { ...pendingGrant, status: 'revoked' }], next_cursor: null } })
  fireEvent.click(panel.getByText('刷新'))
  await panel.findByText(/已撤销.*不可恢复/)
  expect(bridge.closeFilePreview).toHaveBeenCalledWith({ token: 'peak', session_generation: 42 })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant], next_cursor: null } })
  await act(async () => fireEvent.click(panel.getByText('刷新')))
  expect(panel.queryByText('另存为')).toBeNull()
  expect(panel.queryByText('预览')).toBeNull()
})

it('S4 private space files let a sibling device request access without publisher controls', async () => {
  const bridge = Object.assign(privateFixture(), {
    requestFileGrant: vi.fn<S4Bridge['requestFileGrant']>().mockResolvedValue({ ok: true, value: pendingGrant }),
  })
  const sibling = { ...privateCard, origin_mxid: account.mxid, origin_device_ref: 'other-device' }
  bridge.listSpaceFiles.mockResolvedValue({ ok: true, value: { items: [sibling], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  await panel.findByText(privateCard.filename)
  expect(panel.queryByText('关闭版本')).toBeNull()
  expect(panel.queryByText('撤销来源')).toBeNull()
  fireEvent.click(await panel.findByText('申请访问'))
  await waitFor(() => expect(bridge.requestFileGrant).toHaveBeenCalledWith({ ...privateSource, session_generation: 42 }))
})

it('S4 private approval binds one device and immutable Unix deadline, handles binding failures and isolates revocation', async () => {
  const bridge = Object.assign(privateFixture(), {
    approveFileGrant: vi.fn<S4Bridge['approveFileGrant']>().mockResolvedValueOnce({ ok: false, reason: 'REASON_FILE_BINDING_PROOF_INVALID' }),
    revokeFileGrant: vi.fn<S4Bridge['revokeFileGrant']>().mockResolvedValue({ ok: true, value: null }),
  })
  const published = { ...privateCard, origin_mxid: account.mxid, origin_device_ref: 'this-device' }
  bridge.listSpaceFiles.mockResolvedValue({ ok: true, value: { items: [published], next_cursor: null } })
  const other = { ...approvedGrant, grant_id: 'b', visitor_device_ref: 'device-b' }
  const pending = { ...pendingGrant, visitor_device_ref: 'device-a' }
  const approved = { ...approvedGrant, visitor_device_ref: 'device-a' }
  bridge.listFileGrants.mockImplementation(async ({ cursor }) => ({ ok: true,
    value: { items: cursor ? [pending] : [other], next_cursor: cursor ? null : 'more' } }))
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  const deadline = await panel.findByLabelText('固定截止时间')
  fireEvent.click(panel.getByText('批准申请'))
  expect(document.activeElement).toBe(deadline)
  expect(bridge.approveFileGrant).not.toHaveBeenCalled()
  const local = '2099-01-03T12:30'
  fireEvent.change(deadline, { target: { value: local } })
  fireEvent.click(panel.getByText('批准申请'))
  await panel.findByText(/身份核验失败.*绑定不符/)
  expect(bridge.approveFileGrant).toHaveBeenCalledWith({ session_generation: 42, grant_id: 'a', visitor_device_ref: 'device-a',
    hard_exp: Date.parse(local) / 1000 })
  bridge.approveFileGrant.mockImplementation(async ({ hard_exp }) => {
    const grant = { ...approved, hard_exp }
    bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [grant, other], next_cursor: null } })
    return { ok: true, value: grant }
  })
  fireEvent.click(panel.getByText('批准申请'))
  await waitFor(() => expect(panel.queryByLabelText('固定截止时间')).toBeNull())
  expect(panel.getAllByText('已批准')).toHaveLength(2)
  fireEvent.click(within(panel.getByRole('group', { name: '申请设备 device-a' })).getByText('撤销授权'))
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [{ ...approved, status: 'revoked' }, other], next_cursor: null } })
  fireEvent.click(screen.getByText('确认撤销'))
  await panel.findByText('已撤销')
  expect(bridge.revokeFileGrant).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, grant_id: 'a' })
  within(panel.getByRole('group', { name: '申请设备 device-b' })).getByText('已批准')
})

it('S4 private publishing creates an immutable version and confines source management to its space', async () => {
  const card = { ...privateCard, origin_mxid: account.mxid, origin_device_ref: 'this-device' }
  const bridge = Object.assign(privateFixture(), {
    chooseS4File: vi.fn<S4Bridge['chooseS4File']>().mockResolvedValue({ ok: true, value: {
      selection_token: 'selection', filename: card.filename, size: 512 } }),
    publishPrivateFile: vi.fn<S4Bridge['publishPrivateFile']>(),
    createFileSource: vi.fn<S4Bridge['createFileSource']>().mockResolvedValue({ ok: true, value: { ...card, source_id: 'new' } }),
    revokeFileSource: vi.fn<S4Bridge['revokeFileSource']>().mockResolvedValue({ ok: true, value: null }),
    closePrivateFile: vi.fn<S4Bridge['closePrivateFile']>().mockResolvedValue({ ok: true, value: null }),
  })
  bridge.listSpaceFiles.mockResolvedValue({ ok: true, value: { items: [], next_cursor: null } })
  bridge.publishPrivateFile.mockImplementation(async ({ resource_ref }) => {
    const published = { ...card, resource_ref }
    bridge.listSpaceFiles.mockResolvedValue({ ok: true, value: { items: [published], next_cursor: null } })
    return { ok: true, value: published }
  })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  fireEvent.click(panel.getByText('选择文件'))
  fireEvent.click(await panel.findByText('发布固定版本'))
  expect(bridge.chooseS4File).toHaveBeenCalledWith({ session_generation: 42, media_kind: 'file' })
  expect(bridge.publishPrivateFile).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, selection_token: 'selection',
    resource_ref: expect.stringMatching(/^priv:[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/), target: card.target })
  const resource_ref = bridge.publishPrivateFile.mock.calls[0][0].resource_ref
  const input = { session_generation: 42, resource_ref }
  fireEvent.click(await panel.findByText('添加空间来源'))
  expect(bridge.createFileSource).toHaveBeenCalledWith({ ...input, target: card.target })
  await panel.findByText('来源已添加')
  fireEvent.click(panel.getByText('撤销来源'))
  within(screen.getByRole('dialog', { name: '撤销来源' })).getByText(card.source_id)
  fireEvent.click(screen.getByText('确认撤销'))
  await waitFor(() => expect(bridge.revokeFileSource).toHaveBeenCalledWith({ ...input, source_id: card.source_id }))
  fireEvent.click(panel.getByText('关闭版本'))
  fireEvent.click(screen.getByText('确认关闭'))
  await waitFor(() => expect(bridge.closePrivateFile).toHaveBeenCalledWith(input))
})

it('S4 private task revocation overrides approved grants across drawer remounts', async () => {
  const poll = observeS3Polling()
  const { task, snapshot } = transferFixture()
  const bridge = Object.assign(privateFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>().mockResolvedValue({ ok: true, value: snapshot }),
  })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  await panel.findByText('另存为')
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 8,
    tasks: [{ ...task, source: privateSource, status: 'revoked' }] } })
  await poll(1000)
  await panel.findByText(/已撤销.*不可恢复/)
  fireEvent.mouseDown(screen.getByRole('tab', { name: '联机服务' }), { button: 0 })
  fireEvent.mouseDown(screen.getByRole('tab', { name: '文件' }), { button: 0 })
  const reopened = within(await screen.findByRole('tabpanel', { name: '文件' }))
  await reopened.findByText(/已撤销.*不可恢复/)
  expect(reopened.queryByText('预览')).toBeNull()
  expect(reopened.queryByText('另存为')).toBeNull()
})

it('S4 private publication consumes each native selection once and requires a fresh choice after failure', async () => {
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['publishPrivateFile']>>>()
  const available = new Set<string>()
  let choices = 0
  const bridge = Object.assign(privateFixture(), {
    chooseS4File: vi.fn<S4Bridge['chooseS4File']>(async () => {
      const selection_token = 'selection-' + ++choices
      available.add(selection_token)
      return { ok: true, value: { selection_token, filename: '营地.png', size: 512 } }
    }),
    publishPrivateFile: vi.fn<S4Bridge['publishPrivateFile']>(async ({ selection_token, resource_ref }) => {
      if (!available.delete(selection_token)) return { ok: false, reason: 'REASON_FORBIDDEN' }
      if (choices === 1) return pending.promise
      return { ok: true, value: { ...privateCard, resource_ref } }
    }),
  })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  const choose = panel.getByText('选择文件')
  fireEvent.click(choose)
  fireEvent.click(await panel.findByText('发布固定版本'))
  fireEvent.click(panel.getByText('取消选择'))
  fireEvent.click(choose)
  expect(bridge.chooseS4File).toHaveBeenCalledOnce()
  panel.getByText('正在发布…')
  await act(async () => pending.finish({ ok: false, reason: 'REASON_UNAVAILABLE' }))
  expect(panel.queryByText('发布固定版本')).toBeNull()
  panel.getByText(/请重新选择文件/)
  expect(document.activeElement).toBe(choose)
  fireEvent.click(choose)
  fireEvent.click(await panel.findByText('发布固定版本'))
  await waitFor(() => expect(panel.queryByText('取消选择')).toBeNull())
  expect(bridge.publishPrivateFile.mock.calls.map(([input]) => input.selection_token)).toEqual(['selection-1', 'selection-2'])
  expect(available.size).toBe(0)
})

it('S4 private download denial suspends stale approved actions until a fresh grant check', async () => {
  const bridge = Object.assign(privateFixture(), {
    startFileDownload: vi.fn<S4Bridge['startFileDownload']>().mockResolvedValue({ ok: false, reason: 'REASON_GRANT_EXPIRED' }),
  })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  fireEvent.click(await panel.findByText('下载'))
  await panel.findByText(/授权已到固定截止时间/)
  panel.getByText('重新申请')
  expect(panel.queryByText('另存为')).toBeNull()
  expect(panel.queryByText('预览')).toBeNull()
  bridge.listFileGrants.mockResolvedValue({ ok: false, reason: 'REASON_FORBIDDEN' })
  fireEvent.click(panel.getByText('刷新'))
  await panel.findByText(/这台设备没有执行此操作的权限/)
  expect(panel.queryByText('另存为')).toBeNull()
  expect(panel.queryByText('申请访问')).toBeNull()
})

it('S4 private FILE_CLOSED invalidates all sources and closes a sibling preview across stale refreshes', async () => {
  const bridge = Object.assign(privateFixture(), {
    startFileDownload: vi.fn<S4Bridge['startFileDownload']>().mockResolvedValue({ ok: false, reason: 'REASON_FILE_CLOSED' }),
    openFilePreview: vi.fn<S4Bridge['openFilePreview']>().mockResolvedValue({ ok: true, value: {
      token: 'snow', session_generation: 42, url: 'mygo://localhost/__evernet_preview/snow', mime_type: 'image/png', expires_at: 4102444800 } }),
    closeFilePreview: vi.fn<S4Bridge['closeFilePreview']>().mockResolvedValue({ ok: true, value: null }),
  })
  bridge.listSpaceFiles.mockResolvedValue({ ok: true, value: { items: [privateCard,
    { ...privateCard, source_id: 'valley' }], next_cursor: null } })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant,
    { ...approvedGrant, grant_id: 'b', source_id: 'valley' }], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  await waitFor(() => expect(panel.getAllByText('预览')).toHaveLength(2))
  fireEvent.click(panel.getAllByText('预览')[1])
  await screen.findByAltText(privateCard.filename)
  await act(async () => fireEvent.click(panel.getAllByText('下载')[0]))
  expect(panel.queryByText('另存为')).toBeNull()
  expect(bridge.closeFilePreview).toHaveBeenCalledWith({ session_generation: 42, token: 'snow' })
  await act(async () => fireEvent.click(panel.getByText('刷新')))
  expect(panel.getAllByText('版本已关闭')).toHaveLength(2)
  expect(panel.queryByText('预览')).toBeNull()
  expect(panel.queryByText('申请访问')).toBeNull()
})

it.each(['下载', '预览'])('S4 private %s manifest failure supersedes the verified badge until a new list verifies it', async (operation) => {
  const invalid = { ok: false, reason: 'REASON_FILE_MANIFEST_INVALID' } as const
  const bridge = Object.assign(privateFixture(), {
    startFileDownload: vi.fn<S4Bridge['startFileDownload']>().mockResolvedValue(invalid),
    openFilePreview: vi.fn<S4Bridge['openFilePreview']>().mockResolvedValue(invalid),
  })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  const control = await panel.findByText(operation)
  panel.getByText(/发布者已核验/)
  const earlier = pendingS3<Awaited<ReturnType<S4Bridge['listSpaceFiles']>>>()
  bridge.listSpaceFiles.mockReturnValueOnce(earlier.promise)
  fireEvent.click(panel.getByText('刷新'))
  fireEvent.click(control)
  await panel.findByText(/清单验签失败/)
  await act(async () => earlier.finish({ ok: true, value: { items: [privateCard], next_cursor: null } }))
  expect(panel.queryByText(/发布者已核验/)).toBeNull()
  expect(panel.queryByText('另存为')).toBeNull()
  fireEvent.click(panel.getByText('刷新'))
  await panel.findByText(/发布者已核验/)
  await panel.findByText('另存为')
  expect(panel.queryByText(/清单验签失败/)).toBeNull()
})

it('S4 private natural expiry immediately returns focus to the card and allows a new grant, revocation is permanent', async () => {
  const old = { ...approvedGrant, hard_exp: Math.floor(Date.now() / 1000) + 60 }
  const next = { ...pendingGrant, grant_id: 'replacement' }
  const bridge = Object.assign(privateFixture(), {
    requestFileGrant: vi.fn<S4Bridge['requestFileGrant']>(async () => {
      bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [{ ...old, status: 'expired' }, next], next_cursor: null } })
      return { ok: true, value: next }
    }),
  })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  await panel.findByText('申请访问')
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [old], next_cursor: null } })
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  try {
    await act(async () => fireEvent.click(panel.getByText('刷新')))
    panel.getByText('另存为').focus()
    act(() => vi.advanceTimersByTime(61_000))
    panel.getByText('已过期')
    expect(document.activeElement === panel.getByRole('article')).toBe(true)
    expect(panel.queryByText('预览')).toBeNull()
    await act(async () => fireEvent.click(panel.getByText('重新申请')))
    panel.getByText('待审批')
    expect(bridge.requestFileGrant).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, ...privateSource })
    bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [old, { ...next, status: 'revoked' }], next_cursor: null } })
    await act(async () => fireEvent.click(panel.getByText('刷新')))
    panel.getByText(/已撤销.*不可恢复/)
    expect(panel.queryByText(/申请/)).toBeNull()
  } finally {
    vi.useRealTimers()
  }
})

it('S4 private revoked request receipt cannot be revived by a subsequent stale approved list', async () => {
  const bridge = Object.assign(privateFixture(), {
    requestFileGrant: vi.fn<S4Bridge['requestFileGrant']>().mockResolvedValue({ ok: true, value: { ...pendingGrant, status: 'revoked' } }),
  })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  const request = await panel.findByText('申请访问')
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approvedGrant], next_cursor: null } })
  await act(async () => fireEvent.click(request))
  expect(panel.queryByText('另存为')).toBeNull()
  panel.getByText(/已撤销.*不可恢复/)
  expect(panel.queryByText(/申请/)).toBeNull()
})

it('S4 center distinguishes pause reasons and verifies and saves only the selected completed source', async () => {
  const { task, snapshot } = transferFixture()
  const reasons = ['user', 'power', 'metered_network', 'cache_quota'] as const
  const saving = pendingS3<Awaited<ReturnType<S4Bridge['saveS4File']>>>()
  const completed = { ...task, status: 'completed' as const, source: { ...task.source, source_id: 'other' } }
  const bridge = Object.assign(attachmentFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>().mockResolvedValue({ ok: true, value: {
      ...snapshot, tasks: [...reasons.map((pause_reason) => ({ ...task, task_id: pause_reason, status: 'paused' as const, pause_reason })),
        completed, { ...task, task_id: 'waiting', status: 'queued' }],
    } }),
    saveS4File: vi.fn<S4Bridge['saveS4File']>().mockReturnValueOnce(saving.promise)
      .mockResolvedValue({ ok: false, reason: 'REASON_GRANT_REVOKED' }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  const panel = within(screen.getByRole('dialog', { name: '传输任务' }))
  for (const label of ['使用电池', '计费网络', '缓存已满', '排队中']) panel.getByText(label)
  within(panel.getAllByRole('listitem')[0]).getByText('手动暂停')
  await act(async () => click('校验并另存为'))
  panel.getByText('正在校验并另存…')
  await act(async () => saving.finish({ ok: true, value: { status: 'saved' } }))
  expect(bridge.saveS4File).toHaveBeenCalledWith({ session_generation: 42, ...completed.source })
  panel.getByText('已校验并保存')
  await act(async () => click('校验并另存为'))
  panel.getByText('已撤权')
  expect(panel.queryByText('校验并另存为')).toBeNull()
  expect(panel.getAllByText('继续')).toHaveLength(3)
  const metered = within(panel.getByText('计费网络').closest('li')!)
  expect(metered.queryByText('继续')).toBeNull()
  metered.getByText('切换到非计费网络或关闭计费限制后自动恢复')
  metered.getByRole('button', { name: '手动暂停' })
  expect(metered.getByText('计费网络').closest('[aria-live="polite"]')).toBeTruthy()
  fireEvent.click(metered.getByRole('button', { name: '取消' }))
  metered.getByRole('button', { name: '确认取消' })
})

async function openTransferSettings() {
  click('设置')
  fireEvent.mouseDown(screen.getByRole('tab', { name: '联机与传输' }), { button: 0 })
  return within(screen.getByRole('dialog', { name: '设置' }))
}

function policyFixture() {
  const { snapshot } = transferFixture()
  return Object.assign(attachmentFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>().mockResolvedValue({ ok: true, value: {
      ...snapshot, policy: { ...snapshot.policy, cache_quota_bytes: 2147483648 },
    } }),
    setS4TransferPolicy: vi.fn<S4Bridge['setS4TransferPolicy']>().mockResolvedValue({ ok: true, value: null }),
  })
}

it('S4 center does not announce saving when a poll completes a task during a pause request', async () => {
  const poll = observeS3Polling()
  const { task, snapshot } = transferFixture()
  const pending = pendingS3<Awaited<ReturnType<S4Bridge['setFileTaskAction']>>>()
  const bridge = Object.assign(policyFixture(), {
    setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>().mockReturnValue(pending.promise),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  const panel = within(screen.getByRole('dialog', { name: '传输任务' }))
  click('暂停')
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 8,
    tasks: [{ ...task, status: 'completed' }],
  } })
  await poll(1000)
  panel.getByText('校验并另存为')
  expect(panel.queryByText('正在校验并另存…')).toBeNull()
  await act(async () => pending.finish({ ok: true, value: null }))
})

it('S4 center lets a user prevent automatic recovery of a manually metered download', async () => {
  const { snapshot, task } = transferFixture()
  const bridge = Object.assign(policyFixture(), {
    setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>().mockResolvedValue({ ok: true, value: null }),
  })
  const policy = { ...snapshot.policy, manual_metered_network: true }
  const paused = { ...task, total_bytes: 11 * 1024 ** 2, status: 'paused' as const }
  const capsule = { active: 0, paused: 1, failed: 0 }
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, capsule, policy,
    tasks: [{ ...paused, pause_reason: 'metered_network' }],
  } })
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  const panel = within(screen.getByRole('dialog', { name: '传输任务' }))
  panel.getByText('取消手动计费标记或关闭计费限制后自动恢复')
  expect(panel.queryByText(/切换到非计费网络/)).toBeNull()
  expect(panel.queryByText('继续')).toBeNull()
  panel.getByRole('button', { name: '取消' })
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, capsule, revision: 8,
    tasks: [{ ...paused, pause_reason: 'user' }],
  } })
  await act(async () => click('手动暂停'))
  expect(bridge.setFileTaskAction).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, task_id: 'download', action: 'pause' })
  panel.getByRole('button', { name: '继续' })
  expect(panel.queryByText(/自动恢复/)).toBeNull()
})

it('S4 center announces loading and empty states and resumes metered downloads without a command', async () => {
  const poll = observeS3Polling()
  const { snapshot, task } = transferFixture()
  const bridge = policyFixture()
  const loading = pendingS3<Awaited<ReturnType<S4Bridge['getS4TransferSnapshot']>>>()
  bridge.getS4TransferSnapshot.mockReturnValue(loading.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  const panel = within(screen.getByRole('dialog', { name: '传输任务' }))
  const live = panel.getByText('正在读取传输任务…').closest('[aria-live="polite"]')!
  await act(async () => loading.finish({ ok: true, value: { ...snapshot, capsule: { active: 0, paused: 0, failed: 0 }, tasks: [] } }))
  expect(live.textContent).toContain('暂无传输任务')
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 8,
    capsule: { active: 0, paused: 1, failed: 0 },
    tasks: [{ ...task, total_bytes: 11 * 1024 ** 2, status: 'paused', pause_reason: 'metered_network' }],
  } })
  await poll(1000)
  expect(live.textContent).toContain('已暂停 1')
  expect(panel.queryByText('继续')).toBeNull()
  const cancel = panel.getByText('取消')
  cancel.focus()
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 9,
    tasks: [{ ...task, total_bytes: 11 * 1024 ** 2 }],
  } })
  await poll(1000)
  panel.getByText('暂停')
  expect(panel.queryByText(/自动恢复/)).toBeNull()
  expect(document.activeElement).toBe(cancel)
})

it.each(['settings', 'center'])('S4 %s restores focus only when the focused retry disappears', async (surface) => {
  const poll = observeS3Polling()
  const bridge = policyFixture()
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: false, reason: 'REASON_UNAVAILABLE' })
  render(<App bridge={bridge} />)
  await openS3Room()
  if (surface === 'settings') await openTransferSettings()
  else click('传输任务')
  const panel = within(screen.getByRole('dialog', { name: surface === 'settings' ? '设置' : '传输任务' }))
  const retry = await panel.findByRole('button', { name: '重新读取' })
  retry.focus()
  const { snapshot } = transferFixture()
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: snapshot })
  await act(async () => fireEvent.click(retry))
  expect(document.activeElement).toBe(surface === 'settings' ? panel.getByRole('tab', { name: '联机与传输' }) :
    panel.getByRole('button', { name: '关闭传输任务' }))
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: false, reason: 'REASON_UNAVAILABLE' })
  await poll(1000)
  panel.getByText('重新读取')
  const other = surface === 'settings' ? panel.getByLabelText('密文缓存配额（GiB）') : panel.getByText('取消')
  other.focus()
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 8 } })
  await poll(1000)
  expect(panel.queryByText('重新读取')).toBeNull()
  expect(document.activeElement).toBe(other)
})

it('S4 policy keeps the Enter field focused and read-only throughout a single save', async () => {
  const bridge = policyFixture()
  const saving = pendingS3<Awaited<ReturnType<S4Bridge['setS4TransferPolicy']>>>()
  bridge.setS4TransferPolicy.mockReturnValue(saving.promise)
  render(<App bridge={bridge} />)
  await openS3Room()
  const panel = await openTransferSettings()
  const quota = panel.getByLabelText('密文缓存配额（GiB）')
  quota.focus()
  fireEvent.keyDown(quota, { key: 'Enter' })
  fireEvent.keyDown(quota, { key: 'Enter' })
  expect(bridge.setS4TransferPolicy).toHaveBeenCalledTimes(1)
  expect(panel.getByText('保存传输设置').getAttribute('aria-busy')).toBe('true')
  for (const field of [quota, panel.getByLabelText('上下行限速（KiB/s）')]) {
    expect(field.hasAttribute('readonly')).toBe(true)
    expect(field.hasAttribute('disabled')).toBe(false)
  }
  await act(async () => saving.finish({ ok: true, value: null }))
  expect(document.activeElement).toBe(quota)
  expect(quota.hasAttribute('readonly')).toBe(false)
})

it('S4 policy applies the bidirectional cap, quota and independent manual network override', async () => {
  const bridge = policyFixture()
  render(<App bridge={bridge} />)
  await openS3Room()
  const panel = await openTransferSettings()
  const toggle = (name: string) => panel.getByRole('switch', { name })
  expect(toggle('自愿贡献做种').getAttribute('aria-checked')).toBe('false')
  for (const label of ['自愿贡献做种', '使用电池时暂停贡献', '计费网络下暂停贡献和后台大文件下载', '手动标记当前网络为计费网络']) {
    fireEvent.click(toggle(label))
  }
  const quota = panel.getByLabelText('密文缓存配额（GiB）') as HTMLInputElement
  expect(quota.value).toBe('2')
  fireEvent.change(quota, { target: { value: '1.5' } })
  fireEvent.change(panel.getByLabelText('上下行限速（KiB/s）'), { target: { value: '256' } })
  await act(async () => click('保存传输设置'))
  expect(bridge.setS4TransferPolicy).toHaveBeenCalledWith({ session_generation: 42, policy: {
    contribute: true, rate_limit_bytes_per_second: 262144, cache_quota_bytes: 1610612736,
    allow_on_battery: true, allow_metered_network: true, manual_metered_network: true,
  } })
  panel.getByText('传输设置已保存')
})

it('S4 cache clearing confirms once, preserves unsaved policy and reports counts and retryable failures', async () => {
  const pending = pendingS3<{ ok: true; value: { cleared: number; skipped: number } }>()
  const bridge = Object.assign(policyFixture(), {
    clearS4TransferCache: vi.fn().mockReturnValueOnce(pending.promise)
      .mockResolvedValueOnce({ ok: false, reason: 'REASON_UNAVAILABLE', value: { cleared: 1, skipped: 1 } })
      .mockResolvedValue({ ok: false, reason: 'REASON_INTERNAL' }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  const panel = await openTransferSettings()
  const quota = panel.getByLabelText('密文缓存配额（GiB）') as HTMLInputElement
  fireEvent.change(quota, { target: { value: '3' } })
  click('清理密文缓存')
  expect(bridge.clearS4TransferCache).not.toHaveBeenCalled()
  const confirm = screen.getByRole('button', { name: '确认清理' })
  await act(async () => {
    fireEvent.click(confirm)
    fireEvent.click(confirm)
  })
  click('清理密文缓存')
  expect(bridge.clearS4TransferCache).toHaveBeenCalledExactlyOnceWith({ session_generation: 42 })
  expect(screen.queryByText('确认清理')).toBeNull()
  await act(async () => pending.finish({ ok: true, value: { cleared: 12345, skipped: 2345 } }))
  panel.getByText('已清理 12,345 项，跳过 2,345 项')
  click('清理密文缓存')
  await act(async () => click('确认清理'))
  panel.getByText('已清理 1 项，跳过 1 项')
  panel.getByText('清理失败，请重试。')
  click('清理密文缓存')
  await act(async () => click('确认清理'))
  expect(panel.queryByText(/已清理/)).toBeNull()
  panel.getByText('清理失败，请重试。')
  expect(quota.value).toBe('3')
  expect(bridge.setS4TransferPolicy).not.toHaveBeenCalled()
})

it('S4 cache is unavailable on a host missing the optional method', async () => {
  render(<App bridge={policyFixture()} />)
  await openS3Room()
  const panel = await openTransferSettings()
  panel.getByText('当前版本不支持清理密文缓存。')
  expect(panel.queryByRole('button', { name: '清理密文缓存' })).toBeNull()
})

it.each(['account', 'device', 'generation'])('S4 cache ignores a late result after changing %s', async (change) => {
  const poll = observeS3Polling()
  const pending = pendingS3<unknown>()
  const bridge = Object.assign(policyFixture(), { clearS4TransferCache: vi.fn().mockReturnValue(pending.promise) })
  render(<App bridge={bridge} />)
  await openS3Room()
  const panel = await openTransferSettings()
  fireEvent.change(panel.getByLabelText('密文缓存配额（GiB）'), { target: { value: '17' } })
  click('清理密文缓存')
  await act(async () => click('确认清理'))
  const sessionGeneration = change === 'generation' ? 43 : 42
  const nextAccount = { ...account, mxid: change === 'account' ? '@next:example.org' : account.mxid,
    deviceId: change === 'device' ? 'another' : account.deviceId }
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: nextAccount, sessionGeneration })
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: {
    ...transferFixture().snapshot, session_generation: sessionGeneration,
  } })
  await poll(1000)
  expect(screen.queryByRole('dialog', { name: '设置' })).toBeNull()
  const next = await openTransferSettings()
  await act(async () => pending.finish(change === 'generation' ? { ok: false, reason: 'stale_session' } :
    change === 'device' ? { ok: false, reason: 'REASON_UNAVAILABLE', value: { cleared: 73, skipped: 2 } } :
      { ok: true, value: { cleared: 73, skipped: 2 } }))
  expect(next.queryByDisplayValue('17')).toBeNull()
  expect(next.queryByText(/已清理|清理失败|正在清理/)).toBeNull()
  expect(next.getByRole('button', { name: '清理密文缓存' }).getAttribute('aria-disabled')).toBe('false')
})

it('S4 cache stale_session invalidates transfer settings immediately', async () => {
  const bridge = Object.assign(policyFixture(), {
    clearS4TransferCache: vi.fn().mockResolvedValue({ ok: false, reason: 'stale_session' }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await openTransferSettings()
  click('清理密文缓存')
  await act(async () => click('确认清理'))
  expect(screen.queryByText(/已清理|清理失败|正在清理|清理密文缓存|保存传输设置/)).toBeNull()
})

it('S4 center isolates failure stages and stops retry after a source denial', async () => {
  const { task, snapshot } = transferFixture()
  const stages = ['authorization', 'transport', 'verification', 'save'] as const
  const bridge = Object.assign(attachmentFixture(), {
    getS4TransferSnapshot: vi.fn<S4Bridge['getS4TransferSnapshot']>().mockResolvedValue({ ok: true, value: {
      ...snapshot, tasks: stages.map((stage) => ({ ...task, filename: stage, task_id: stage,
        source: { ...task.source, source_id: stage }, status: 'failed', error: { stage, reason: 'REASON_INTERNAL' },
      })),
    } }),
    setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>().mockResolvedValue({ ok: false, reason: 'REASON_SOURCE_REVOKED' }),
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  click('传输任务')
  const panel = within(screen.getByRole('dialog', { name: '传输任务' }))
  expect(panel.getAllByRole('alert').map((node) => node.textContent)).toEqual(['授权失败', '传输失败', '校验失败', '保存失败'])
  await act(async () => fireEvent.click(panel.getAllByRole('button', { name: '重试' })[0]))
  panel.getByText('已撤权')
  expect(panel.getAllByRole('button', { name: '重试' })).toHaveLength(3)
})

it('S4 policy keeps a manual override and accepts zero quota while rejecting negative limits', async () => {
  const bridge = policyFixture()
  const { snapshot } = transferFixture()
  const policy = { ...snapshot.policy, manual_metered_network: true, cache_quota_bytes: 0 }
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, policy } })
  render(<App bridge={bridge} />)
  await openS3Room()
  const panel = await openTransferSettings()
  const rate = panel.getByLabelText('上下行限速（KiB/s）')
  fireEvent.change(rate, { target: { value: '-1' } })
  click('保存传输设置')
  expect(bridge.setS4TransferPolicy).not.toHaveBeenCalled()
  fireEvent.change(rate, { target: { value: '' } })
  await act(async () => click('保存传输设置'))
  expect(bridge.setS4TransferPolicy).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, policy })
})
