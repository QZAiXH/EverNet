// @vitest-environment jsdom
import { act, fireEvent, render, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { S3Bridge, S3Room, S3TimelineItem } from '@evernet/shared-ts'
import { App } from './app'
import {
  offlineSnapshot, unavailable, encryptedTarget, account, click, currentMessage, observeS3Polling,
  openS3Room, pendingS3, ready, s3Fixture, s3Group, verifiedDirect,
} from './desktop-chat-shell.test-helpers'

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
