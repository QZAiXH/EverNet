// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S3Bridge, S3ChatAction, S3Operation, S3Room } from '@evernet/shared-ts'
import { App } from './app'
import {
  loseTargetOperation, unavailable, queuedMessage, encryptedTarget, account, click, currentMessage,
  escapeDialog, observeS3Polling, openS3Room, openS3Space, pendingS3, ready, s3Fixture, s3Group,
  s3SpaceFixture, verifiedDirect,
} from './desktop-chat-shell.test-helpers'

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
