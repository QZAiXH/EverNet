// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://mygo.localhost/"}
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import type { S4Bridge, S4PreviewSession } from '@evernet/shared-ts'
import { App } from './app'
import {
  account, attachmentFixture, click, currentMessage, observeS3Polling, openS3Room, openS3Space, pendingS3,
  picture, s3Group, transferFixture, verifiedDirect,
} from './desktop-chat-shell.test-helpers'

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
const mappedPreviewURL = 'http://mygo.localhost/__evernet_preview/valid'

it('paged attachment closes its source on revocation and discards stale access', async () => {
  // WebView2 122 includes the authority in pathname for non-special schemes.
  vi.stubGlobal('URL', class extends URL {
    override get pathname() {
      return this.protocol === 'mygo:' ? this.href.slice(this.protocol.length) : super.pathname
    }
  })
  const poll = observeS3Polling()
  const bridge = attachmentFixture()
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: preview })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '查看原图' }))
  const dialog = await screen.findByRole('dialog', { name: '山脊.png' })
  expect(within(dialog).getByRole('img').getAttribute('src')).toBe(mappedPreviewURL)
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

it.each([
  { token: 'different', url: preview.url },
  { token: preview.token, url: 'mygo://other/__evernet_preview/valid' },
  { token: preview.token, url: mappedPreviewURL },
] as const)('paged attachment rejects untrusted preview $url for token $token', async ({ token, url }) => {
  const bridge = attachmentFixture()
  // Simulate an invalid IPC response outside the declared URL contract.
  bridge.openFilePreview.mockResolvedValue({ ok: true, value: { ...preview, token, url: url as S4PreviewSession['url'] } })
  render(<App bridge={bridge} />)
  await openS3Room()
  fireEvent.click(await screen.findByRole('button', { name: '查看原图' }))
  await screen.findByText('预览失败，请重试。')
  expect(screen.queryByRole('img', { name: picture.filename })).toBeNull()
  expect(bridge.closeFilePreview).toHaveBeenCalledExactlyOnceWith({ session_generation: 42, token })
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
  expect(fetchAudio).toHaveBeenCalledWith(mappedPreviewURL, expect.objectContaining({ signal: expect.any(AbortSignal) }))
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
