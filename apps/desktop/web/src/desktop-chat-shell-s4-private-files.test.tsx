// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import type { S4Bridge } from '@evernet/shared-ts'
import { App } from './app'
import {
  account, observeS3Polling, openS3Space, pendingS3, s3SpaceFixture, transferFixture,
} from './desktop-chat-shell.test-helpers'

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

it('S4 private approval preserves focus moved outside the pending form', async () => {
  const approval = pendingS3<Awaited<ReturnType<S4Bridge['approveFileGrant']>>>()
  const bridge = Object.assign(privateFixture(), {
    approveFileGrant: vi.fn<S4Bridge['approveFileGrant']>().mockReturnValue(approval.promise),
  })
  const published = { ...privateCard, origin_mxid: account.mxid, origin_device_ref: 'this-device' }
  const grant = { ...pendingGrant, visitor_device_ref: 'device-a' }
  bridge.listSpaceFiles.mockResolvedValue({ ok: true, value: { items: [published], next_cursor: null } })
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [grant], next_cursor: null } })
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  const deadline = await panel.findByLabelText('固定截止时间')
  const local = '2099-01-03T12:30'
  fireEvent.change(deadline, { target: { value: local } })
  const approve = panel.getByText('批准申请')
  approve.focus()
  fireEvent.click(approve)
  panel.getByText('正在批准…')
  const refresh = panel.getByText('刷新')
  refresh.focus()
  expect(document.activeElement).toBe(refresh)
  const approved = { ...grant, status: 'approved', hard_exp: Date.parse(local) / 1000 } as const
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [approved], next_cursor: null } })
  await act(async () => approval.finish({ ok: true, value: approved }))
  await panel.findByText('已批准')
  expect(deadline.isConnected).toBe(false)
  expect(document.activeElement).toBe(refresh)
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
  const save = await panel.findByText('另存为')
  save.focus()
  const refresh = panel.getByText('刷新')
  refresh.focus()
  bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, revision: 8,
    tasks: [{ ...task, source: privateSource, status: 'revoked' }] } })
  await poll(1000)
  await panel.findByText(/已撤销.*不可恢复/)
  expect(save.isConnected).toBe(false)
  expect(document.activeElement).toBe(refresh)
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

it('S4 private expiry preserves focus moved away from the expiring actions', async () => {
  const bridge = privateFixture()
  render(<App bridge={bridge} />)
  const panel = await openPrivateFiles()
  await panel.findByText('申请访问')
  const grant = { ...approvedGrant, hard_exp: Math.floor(Date.now() / 1000) + 60 }
  bridge.listFileGrants.mockResolvedValue({ ok: true, value: { items: [grant], next_cursor: null } })
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  try {
    const refresh = panel.getByText('刷新')
    await act(async () => fireEvent.click(refresh))
    const save = panel.getByText('另存为')
    save.focus()
    expect(document.activeElement).toBe(save)
    refresh.focus()
    act(() => vi.advanceTimersByTime(61_000))
    panel.getByText('已过期')
    expect(save.isConnected).toBe(false)
    expect(document.activeElement).toBe(refresh)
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
