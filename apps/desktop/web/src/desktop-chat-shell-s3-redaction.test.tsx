// @vitest-environment jsdom
import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S3Bridge, S3Operation, S3Result } from '@evernet/shared-ts'
import { App } from './app'
import {
  loseTargetOperation, offlineSnapshot, unavailable, queuedMessage, encryptedTarget, targetActions,
  account, click, currentMessage, observeS3Polling, openS3Room, pendingS3, ready, s3Fixture, s3Group,
} from './desktop-chat-shell.test-helpers'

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
