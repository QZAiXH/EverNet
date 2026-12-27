// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import type { S3Room } from '@evernet/shared-ts'
import { App } from './app'
import {
  queuedMessage, account, click, escapeDialog, observeS3Polling, ok, openS3Room, openS3Space, ready,
  s3Fixture, s3Group, s3SpaceFixture, s3Unread, verifiedDirect,
} from './desktop-chat-shell.test-helpers'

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
