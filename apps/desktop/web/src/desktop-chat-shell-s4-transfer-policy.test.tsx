// @vitest-environment jsdom
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import type { S4Bridge } from '@evernet/shared-ts'
import { App } from './app'
import {
  account, attachmentFixture, click, observeS3Polling, openS3Room, pendingS3, ready, transferFixture,
} from './desktop-chat-shell.test-helpers'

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

it.each(['completed', 'revoked', 'removed', 'cancelled'] as const)(
  'S4 center preserves focus on another task when the first is %s', async (status) => {
    const poll = observeS3Polling()
    const { task, snapshot } = transferFixture()
    const other = { ...task, task_id: 'other', source: { source_id: 'file', resource_ref: 'chat:file' },
      filename: '路线.gpx', status: 'paused', pause_reason: 'user' } as const
    const cancellation = pendingS3<Awaited<ReturnType<S4Bridge['setFileTaskAction']>>>()
    const refresh = pendingS3<Awaited<ReturnType<S4Bridge['getS4TransferSnapshot']>>>()
    const bridge = Object.assign(policyFixture(), {
      setFileTaskAction: vi.fn<S4Bridge['setFileTaskAction']>().mockReturnValue(cancellation.promise),
    })
    bridge.getS4TransferSnapshot.mockResolvedValue({ ok: true, value: { ...snapshot, tasks: [task, other] } })
    render(<App bridge={bridge} />)
    await openS3Room()
    click('传输任务')
    const panel = within(screen.getByRole('dialog', { name: '传输任务' }))
    const pause = await panel.findByRole('button', { name: '暂停' })
    const resume = panel.getByRole('button', { name: '继续' })
    bridge.getS4TransferSnapshot.mockReturnValue(refresh.promise)
    if (status === 'cancelled') {
      fireEvent.click(within(pause.closest('li')!).getByText('取消'))
      const confirm = panel.getByText('确认取消')
      confirm.focus()
      fireEvent.click(confirm)
      expect(bridge.setFileTaskAction).toHaveBeenCalledWith(expect.objectContaining({ task_id: task.task_id, action: 'cancel' }))
    } else {
      pause.focus()
      await poll(1000)
    }
    resume.focus()
    expect(document.activeElement).toBe(resume)
    if (status === 'cancelled') {
      await act(async () => cancellation.finish({ ok: true, value: null }))
      expect(panel.queryByText('确认取消')).toBeNull()
      expect(document.activeElement).toBe(resume)
    }
    const tasks = status === 'removed' || status === 'cancelled' ? [other] : [{ ...task, status }, other]
    await act(async () => refresh.finish({ ok: true, value: { ...snapshot, revision: 8, tasks } }))
    expect(panel.queryByText('暂停')).toBeNull()
    expect(document.activeElement).toBe(resume)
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
  const other = surface === 'settings' ? panel.getByLabelText('密文缓存配额（GiB）') : panel.getByText('取消')
  for (const trigger of ['poll', 'retry']) {
    bridge.getS4TransferSnapshot.mockResolvedValue({ ok: false, reason: 'REASON_UNAVAILABLE' })
    await poll(1000)
    const reload = panel.getByRole('button', { name: '重新读取' })
    reload.focus()
    const pending = pendingS3<Awaited<ReturnType<S4Bridge['getS4TransferSnapshot']>>>()
    bridge.getS4TransferSnapshot.mockReturnValueOnce(pending.promise)
    if (trigger === 'poll') await poll(1000)
    else fireEvent.click(reload)
    other.focus()
    expect(document.activeElement).toBe(other)
    const revision = trigger === 'poll' ? 8 : 9
    await act(async () => pending.finish({ ok: true, value: { ...snapshot, revision } }))
    expect(panel.queryByText('重新读取')).toBeNull()
    expect(document.activeElement).toBe(other)
  }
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
