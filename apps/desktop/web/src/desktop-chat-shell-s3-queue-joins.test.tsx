// @vitest-environment jsdom
import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it } from 'vitest'
import type { S3Bridge, S3ChatAction, S3Operation, S3Room } from '@evernet/shared-ts'
import { App } from './app'
import {
  offlineSnapshot, unavailable, queuedMessage, targetActions, account, click, currentMessage,
  observeS3Polling, openS3Room, openS3Space, pendingS3, ready, s3Fixture, s3Group, s3SpaceFixture,
  verifiedDirect,
} from './desktop-chat-shell.test-helpers'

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
