// @vitest-environment jsdom
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import type { S3Bridge, S3Operation, S3TimelineItem } from '@evernet/shared-ts'
import { App } from './app'
import {
  offlineSnapshot, unavailable, queuedMessage, targetActions, account, click, currentMessage,
  observeS3Polling, openS3Room, openS3Space, pendingS3, ready, s3Fixture, s3Group, s3SpaceFixture,
} from './desktop-chat-shell.test-helpers'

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
