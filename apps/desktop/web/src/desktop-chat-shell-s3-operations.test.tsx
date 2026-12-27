// @vitest-environment jsdom
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S2Registration, S2Result } from '@evernet/shared-ts'
import type { S3Bridge, S3Operation, S3Result, S3Room } from '@evernet/shared-ts'
import { App } from './app'
import {
  unavailable, queuedMessage, encryptedTarget, targetActions, account, click, currentMessage,
  observeS3Polling, openS3Room, openS3Space, pendingS3, ready, s3Fixture, s3Group, s3SpaceFixture,
  verifiedDirect,
} from './desktop-chat-shell.test-helpers'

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
  const { host, bridge } = s3Fixture()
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
