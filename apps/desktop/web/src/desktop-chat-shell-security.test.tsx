// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { DeviceInfo, Snapshot } from '@evernet/shared-ts'
import { App } from './app'
import { account, click, escapeDialog, mockBridge, ready } from './desktop-chat-shell.test-helpers'

describe('聊天工作区', () => {
  it.each(['revoked', 'stale', 'newer', 'reread'] as const)('显示密钥前按宿主快照确认同一会话：%s', async (outcome) => {
    const first = { ...account, isFirstDevice: true, needsRecoveryPrompt: true }
    const current = { ...ready, account: first, sessionRevision: 1 }
    const bridge = mockBridge(current)
    let finishCheck!: (snapshot: Snapshot) => void
    let finishReread!: (snapshot: Snapshot) => void
    bridge.setupRecoveryKey.mockResolvedValue({ revealToken: 'synthetic-ticket' })
    bridge.claimOneTimeRecoveryKey.mockImplementation(async () => {
      bridge.getSnapshot.mockImplementationOnce(() => new Promise((resolve) => { finishCheck = resolve }))
      return 'synthetic-key'
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    await act(async () => click('生成恢复密钥'))
    expect(finishCheck).toBeTypeOf('function')
    const readsBeforeCheck = bridge.getSnapshot.mock.calls.length
    bridge.getSnapshot.mockResolvedValueOnce({ ...current, snapshotSequence: 4 })
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(readsBeforeCheck + 1), { timeout: 2200 })
    const checked = outcome === 'revoked' ? { ...ready, sessionRevision: 2, snapshotSequence: 6 } :
      { ...current, snapshotSequence: outcome === 'newer' ? 5 : 3 }
    if (outcome === 'stale' || outcome === 'reread') {
      bridge.getSnapshot.mockImplementationOnce(() => new Promise((resolve) => { finishReread = resolve }))
    }
    await act(async () => finishCheck(checked))
    if (outcome === 'stale' || outcome === 'reread') {
      expect(finishReread).toBeTypeOf('function')
      expect(screen.queryByLabelText('本次恢复密钥')).toBeNull()
      if (outcome === 'stale') {
        const readsBeforeReread = bridge.getSnapshot.mock.calls.length
        bridge.getSnapshot.mockResolvedValueOnce({ ...current, snapshotSequence: 6 })
        await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(readsBeforeReread + 1), { timeout: 2200 })
      }
      await act(async () => finishReread({ ...current, snapshotSequence: 5 }))
    }
    expect(bridge.claimOneTimeRecoveryKey).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('navigation') !== null).toBe(outcome !== 'revoked')
    expect(screen.queryByLabelText('本次恢复密钥') !== null).toBe(outcome === 'newer' || outcome === 'reread')
    if (outcome === 'stale') {
      expect(screen.getByText('无法显示本次密钥。关闭后可在安全与设备中更换。')).toBeTruthy()
    }
  })

  it('重试的迟到响应不能恢复同一会话已取消的 SAS', async () => {
    const current = { ...ready, account, service: 'degraded', sessionRevision: 1,
      activeVerification: { flowId: 'remote', stage: 'requested' } } as const
    const bridge = mockBridge(current)
    let finishRetry!: (snapshot: Snapshot) => void
    bridge.retry.mockImplementation(() => new Promise((resolve) => { finishRetry = resolve }))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '重试' }))
    const cancelled = { ...current, activeVerification: { flowId: 'remote', stage: 'cancelled' } }
    bridge.getSnapshot.mockResolvedValue(cancelled)
    await screen.findByRole('button', { name: '关闭验证提示' }, { timeout: 2200 })
    await act(async () => finishRetry(current))
    expect(screen.getByRole('button', { name: '关闭验证提示' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '接受验证' })).toBeNull()
  })

  it.each(['revoked', 'untrusted'] as const)('安全操作等待时立即应用 %s 并丢弃旧完成回包', async (state) => {
    const current = { ...ready, account, sessionGeneration: 1, sessionRevision: 1,
      activeVerification: { flowId: 'old', stage: 'requested' } }
    const bridge = mockBridge(current)
    let finish!: (flow: typeof current.activeVerification) => void
    let lateSnapshot!: (snapshot: Snapshot) => void
    bridge.acceptVerification.mockReturnValue(new Promise((resolve) => { finish = resolve }))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '接受验证' }))
    expect(bridge.acceptVerification).toHaveBeenCalledTimes(1)
    const changed = { ...(state === 'revoked' ? ready :
      { ...current, account: { ...account, verificationState: 'unverified' } as const, activeVerification: null }),
      sessionRevision: 2 }
    bridge.getSnapshot.mockResolvedValueOnce(changed)
      .mockImplementationOnce(() => new Promise((resolve) => { lateSnapshot = resolve }))
      .mockResolvedValue(changed)
    const label = state === 'revoked' ? '登录' : '用另一台已验证设备验证'
    const next = await screen.findByRole('button', { name: label }, { timeout: 2200 })
    expect(next.getAttribute('aria-disabled')).toBe('false')
    expect(screen.queryByRole('navigation')).toBeNull()
    await waitFor(() => expect(lateSnapshot).toBeTypeOf('function'), { timeout: 2200 })
    await act(async () => { finish(current.activeVerification); lateSnapshot(current) })
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.getByRole('button', { name: label })).toBe(next)
  })

  it('旧 SAS 已完成后再次失去验证仍可发起，远端取消时无需等待旧回包', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const gate = { ...ready, account: unverified, activeVerification: { flowId: 'old', stage: 'done' } }
    const bridge = mockBridge(gate)
    bridge.requestSelfVerification.mockImplementation(async () => {
      const flow = { flowId: 'new', stage: 'created' }
      bridge.getSnapshot.mockResolvedValue({ ...gate, activeVerification: flow })
      return flow
    })
    let finishCancel!: (flow: { flowId: string; stage: string }) => void
    bridge.cancelVerification.mockReturnValue(new Promise((resolve) => { finishCancel = resolve }))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '重新发起验证' }))
    fireEvent.click(await screen.findByRole('button', { name: '取消验证' }))
    bridge.getSnapshot.mockResolvedValue({ ...gate, activeVerification: { flowId: 'new', stage: 'cancelled' } })
    const retry = await screen.findByRole('button', { name: '重新发起验证' }, { timeout: 2200 })
    expect(retry.getAttribute('aria-disabled')).toBe('false')
    fireEvent.click(retry)
    expect(bridge.requestSelfVerification).toHaveBeenCalledTimes(2)
    await act(async () => finishCancel({ flowId: 'new', stage: 'cancelled' }))
  })

  it.each(['signOut', 'retry'] as const)('工作区等待 %s 回包时仍能观测远端注销', async (action) => {
    const current = { ...ready, account, sessionRevision: 1, service: 'degraded' } as const
    const bridge = mockBridge(current)
    let finish!: () => void
    if (action === 'retry') {
      bridge.retry.mockImplementation(() => new Promise((resolve) => { finish = () => resolve({ ...current, checking: true }) }))
    } else {
      bridge.signOut.mockImplementation(() => new Promise((_, reject) => { finish = () => reject(new Error('late reply')) }))
    }
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    if (action === 'signOut') {
      click('设置')
      fireEvent.mouseDown(screen.getByRole('tab', { name: '账号' }), { button: 0 })
      click('退出登录')
      click('确认退出')
    } else {
      click('重试')
    }
    expect(bridge[action]).toHaveBeenCalledTimes(1)
    bridge.getSnapshot.mockResolvedValue({ ...ready, sessionRevision: 2 })
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' }, { timeout: 2200 })
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.getByRole('button', { name: '登录' }).getAttribute('aria-disabled')).toBe('false')
    await act(async () => finish())
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.queryByText('暂时无法退出，请重试。')).toBeNull()
  })

  it('安全栏打开时按宿主设备变化更新，迟到清单和注销回包不覆盖新清单', async () => {
    const current = { ...ready, account, devicesRevision: 0 }
    const bridge = mockBridge(current)
    const first = { deviceId: 'DEVICE', displayName: '当前电脑', isCurrent: true, verified: true, lastSeenTs: null }
    const second = { ...first, deviceId: 'B', displayName: '旧电脑', isCurrent: false }
    const third = { ...second, deviceId: 'C', displayName: '新电脑' }
    let staleList!: (devices: DeviceInfo[]) => void
    bridge.listDevices.mockResolvedValueOnce([first, second])
      .mockResolvedValueOnce([first, second, third])
      .mockImplementationOnce(() => new Promise((resolve) => { staleList = resolve }))
      .mockResolvedValue([first, third])
    bridge.deleteDevice.mockImplementation(async () => {
      bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 3 })
      return [first]
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    await screen.findByText('旧电脑')
    bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 1 })
    await screen.findByText('新电脑', {}, { timeout: 2200 })
    bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 2 })
    await waitFor(() => expect(staleList).toBeTypeOf('function'), { timeout: 2200 })
    click('注销遗失设备 旧电脑（B）')
    click('继续注销')
    fireEvent.input(screen.getByLabelText('登录密码'), { target: { value: 'synthetic-password' } })
    await act(async () => click('确认注销设备'))
    await act(async () => staleList([first, second]))
    expect(screen.queryByText('旧电脑')).toBeNull()
    expect(await screen.findByText('新电脑')).toBeTruthy()
    expect(bridge.deleteDevice).toHaveBeenCalledExactlyOnceWith('B', 'synthetic-password')
  })

  it('安全栏无设备事件时也会更新，合并在途的设备事件，关闭后停止读取', async () => {
    const current = { ...ready, account, devicesRevision: 0 }
    const bridge = mockBridge(current)
    const first = { deviceId: 'DEVICE', displayName: '当前电脑', isCurrent: true, verified: true, lastSeenTs: null }
    const second = { ...first, deviceId: 'B', displayName: '新电脑', isCurrent: false }
    let finishList!: (devices: DeviceInfo[]) => void
    let finishClosedList!: (devices: DeviceInfo[]) => void
    bridge.listDevices.mockResolvedValueOnce([first])
      .mockImplementationOnce(() => new Promise((resolve) => { finishList = resolve }))
      .mockResolvedValueOnce([first, second])
      .mockImplementationOnce(() => new Promise((resolve) => { finishClosedList = resolve }))
      .mockResolvedValue([first, second])
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    await screen.findByText('当前电脑')
    expect(bridge.listDevices).toHaveBeenCalledTimes(1)
    await waitFor(() => expect(finishList).toBeTypeOf('function'), { timeout: 6500 })
    const readsBeforeEvent = bridge.getSnapshot.mock.calls.length
    bridge.getSnapshot.mockResolvedValue({ ...current, devicesRevision: 1 })
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(readsBeforeEvent + 1), { timeout: 2200 })
    expect(bridge.listDevices).toHaveBeenCalledTimes(2)
    await act(async () => finishList([first]))
    expect(bridge.listDevices).toHaveBeenCalledTimes(3)
    expect(screen.getByText('新电脑')).toBeTruthy()
    await waitFor(() => expect(finishClosedList).toBeTypeOf('function'), { timeout: 6500 })
    fireEvent.mouseDown(screen.getByRole('tab', { name: '通用' }), { button: 0 })
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    expect(bridge.listDevices).toHaveBeenCalledTimes(4)
    expect(screen.getByText('新电脑')).toBeTruthy()
    await act(async () => finishClosedList([first]))
    expect(bridge.listDevices).toHaveBeenCalledTimes(5)
    expect(screen.getByText('新电脑')).toBeTruthy()
    fireEvent.mouseDown(screen.getByRole('tab', { name: '通用' }), { button: 0 })
    await act(async () => new Promise((resolve) => setTimeout(resolve, 5200)))
    expect(bridge.listDevices).toHaveBeenCalledTimes(5)
  }, 22_000)

  it('重进安全栏时保留旧清单，读取成功后才恢复注销入口', async () => {
    const bridge = mockBridge({ account })
    const oldDevice = { deviceId: 'B', displayName: '旧电脑', isCurrent: false, verified: true, lastSeenTs: null }
    const newDevice = { ...oldDevice, deviceId: 'C', displayName: '新电脑' }
    let failRead!: () => void
    let failRetry!: () => void
    let finishRetry!: (devices: DeviceInfo[]) => void
    bridge.listDevices.mockResolvedValueOnce([oldDevice])
      .mockImplementationOnce(() => new Promise((_, reject) => {
        failRead = () => reject(new Error('synthetic list failure'))
      }))
      .mockImplementationOnce(() => new Promise((_, reject) => {
        failRetry = () => reject(new Error('synthetic retry failure'))
      }))
      .mockImplementationOnce(() => new Promise((resolve) => { finishRetry = resolve }))

    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    const selectTab = (name: string) => fireEvent.mouseDown(screen.getByRole('tab', { name }), { button: 0 })
    selectTab('安全与设备')
    await screen.findByText('旧电脑')
    selectTab('通用')
    selectTab('安全与设备')
    expect(failRead).toBeTypeOf('function')
    const oldAction = screen.getByRole('button', { name: '注销遗失设备 旧电脑（B）' })
    fireEvent.click(oldAction)
    expect(screen.queryByRole('dialog', { name: '注销其他设备' })).toBeNull()
    await act(async () => failRead())
    const group = within(screen.getByRole('region', { name: '设备' }))
    expect(group.getByRole('alert').textContent).toBe('暂时无法读取设备。')
    expect(group.getByText('旧电脑')).toBeTruthy()
    fireEvent.click(oldAction)
    expect(screen.queryByRole('dialog', { name: '注销其他设备' })).toBeNull()

    const retry = group.getByRole('button', { name: '重试读取设备' })
    retry.focus()
    fireEvent.click(retry)
    expect(group.getByRole('status').textContent).toBe('正在重试读取设备…')
    expect(group.getByRole('alert').textContent).toBe('')
    expect(retry.getAttribute('aria-disabled')).toBe('true')
    expect(document.activeElement).toBe(retry)
    fireEvent.click(retry)
    await act(async () => failRetry())
    expect(bridge.listDevices).toHaveBeenCalledTimes(3)
    expect(group.getByRole('status').textContent).toBe('')
    expect(group.getByRole('alert').textContent).toBe('暂时无法读取设备。')
    expect(retry.getAttribute('aria-disabled')).toBe('false')
    expect(document.activeElement).toBe(retry)
    fireEvent.click(retry)
    expect(finishRetry).toBeTypeOf('function')
    await act(async () => finishRetry([newDevice]))
    expect(group.queryByText('暂时无法读取设备。')).toBeNull()
    expect(group.queryByText('旧电脑')).toBeNull()
    expect(group.queryByRole('button', { name: '重试读取设备' })).toBeNull()
    fireEvent.click(group.getByRole('button', { name: '注销遗失设备 新电脑（C）' }))
    expect(await screen.findByRole('dialog', { name: '注销其他设备' })).toBeTruthy()
  })

  it.each(['失败', '更新'] as const)('注销使用完整回包，随后设备重查%s', async (outcome) => {
    const current = { ...ready, account, devicesRevision: 0 }
    const bridge = mockBridge(current)
    const first = { deviceId: 'DEVICE', displayName: '当前电脑', isCurrent: true, verified: true, lastSeenTs: null }
    const second = { ...first, deviceId: 'B', displayName: '将注销的电脑', isCurrent: false }
    const third = { ...second, deviceId: 'C', displayName: '刚登录的电脑' }
    const newer = { ...third, displayName: '新名称' }
    let finishProjection!: (snapshot: Snapshot) => void
    let finishList!: (result: '失败' | '更新') => void
    bridge.listDevices.mockResolvedValueOnce([first, second])
      .mockImplementationOnce(() => new Promise((resolve, reject) => {
        finishList = (result) => result === '失败' ? reject(new Error('synthetic list failure')) : resolve([first, newer])
      }))
      .mockResolvedValueOnce([first, newer])
    bridge.deleteDevice.mockImplementation(async () => {
      bridge.getSnapshot.mockImplementationOnce(() => new Promise((resolve) => { finishProjection = resolve }))
      return [first, third]
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '设置' }))
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    fireEvent.click(await screen.findByRole('button', { name: '注销遗失设备 将注销的电脑（B）' }))
    click('继续注销')
    fireEvent.input(screen.getByLabelText('登录密码'), { target: { value: 'synthetic-password' } })
    await act(async () => click('确认注销设备'))
    expect(finishProjection).toBeTypeOf('function')
    await waitFor(() => expect(finishList).toBeTypeOf('function'))
    await act(async () => finishList(outcome))
    await act(async () => finishProjection(current))
    expect(screen.queryByText('将注销的电脑')).toBeNull()
    expect(screen.getByText(outcome === '失败' ? '刚登录的电脑' : '新名称')).toBeTruthy()
    expect(screen.queryByText('正在读取设备…')).toBeNull()
    expect(screen.getByText('设备已注销。')).toBeTruthy()
    const group = within(screen.getByRole('region', { name: '设备' }))
    if (outcome === '失败') {
      expect(group.getByRole('alert').textContent).toBe('暂时无法读取设备。')
      fireEvent.click(group.getByRole('button', { name: '重试读取设备' }))
      await group.findByText('新名称')
      expect(group.queryByText('刚登录的电脑')).toBeNull()
      expect(group.getByRole('status').textContent).toBe('设备清单已更新。')
    }
    expect(group.queryByText('暂时无法读取设备。')).toBeNull()
  })

  it('首设备可以稍后设置，宿主收起提示后仍可从安全与设备设置密钥', async () => {
    const bridge = mockBridge({ account: { ...account, isFirstDevice: true, needsRecoveryPrompt: true } })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    await act(async () => click('稍后设置'))
    expect(bridge.dismissFirstDeviceRecoveryPrompt).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('button', { name: '立即设置' })).toBeNull()
    expect(bridge.setupRecoveryKey).not.toHaveBeenCalled()
    click('设置')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
    expect(screen.getByRole('button', { name: '设置恢复密钥' })).toBeTruthy()
  })

  it.each(['setup', 'rotate'] as const)('恢复密钥 %s 在同一轮双击时只生成和领取一次', async (mode) => {
    const rotate = mode === 'rotate'
    const first = { ...account, isFirstDevice: true, needsRecoveryPrompt: true }
    const protectedAccount = { ...account, recoveryState: 'enabled', backupState: 'enabled' } as const
    const bridge = mockBridge({ account: rotate ? protectedAccount : first })
    let issue!: (value: { revealToken: string }) => void
    const generate = vi.fn(() => new Promise<{ revealToken: string }>((resolve) => { issue = resolve }))
    const claimOneTimeRecoveryKey = vi.fn(async () => 'synthetic-recovery-key')
    Object.assign(bridge, {
      setupRecoveryKey: rotate ? vi.fn() : generate,
      resetRecoveryKey: rotate ? generate : vi.fn(),
      claimOneTimeRecoveryKey,
      listDevices: vi.fn(async () => []),
    })
    render(<App bridge={bridge} />)
    if (rotate) {
      fireEvent.click(await screen.findByRole('button', { name: '设置' }))
      fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
      click('更换恢复密钥')
      expect(screen.getByText(/不会影响其他已验证设备和现有联机、文件权限/)).toBeTruthy()
    } else {
      fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    }
    const button = within(screen.getByRole('dialog', { name: rotate ? '更换恢复密钥' : '设置恢复密钥' }))
      .getByRole('button', { name: rotate ? '确认更换' : '生成恢复密钥' })
    await act(async () => {
      button.click()
      button.click()
    })
    expect(generate).toHaveBeenCalledTimes(1)
    expect(claimOneTimeRecoveryKey).not.toHaveBeenCalled()
    await act(async () => issue({ revealToken: 'synthetic-ticket' }))
    expect(claimOneTimeRecoveryKey).toHaveBeenCalledExactlyOnceWith('synthetic-ticket')
    expect(screen.getByText('synthetic-recovery-key')).toBeTruthy()
    click('我已保存')
    expect(screen.queryByText('synthetic-recovery-key')).toBeNull()
    expect(document.body.textContent).not.toContain('synthetic-ticket')
    expect(JSON.stringify(localStorage)).not.toMatch(/synthetic-(ticket|recovery-key)/)
  })

  it.each(['关闭时仍在生成', '关闭时仍在领取', '同设备换会话', '卸载'] as const)('密钥迟到回包在%s时被丢弃', async (scenario) => {
    const first = { ...account, isFirstDevice: true, needsRecoveryPrompt: true }
    const bridge = mockBridge({ account: first, sessionGeneration: 1 })
    let resolveIssue!: (ticket: { revealToken: string }) => void
    let resolveClaim!: (key: string) => void
    const claiming = scenario !== '关闭时仍在生成'
    if (claiming) bridge.setupRecoveryKey.mockResolvedValue({ revealToken: 'synthetic-late-ticket' })
    else bridge.setupRecoveryKey.mockReturnValue(new Promise((resolve) => { resolveIssue = resolve }))
    bridge.claimOneTimeRecoveryKey.mockReturnValue(new Promise((resolve) => { resolveClaim = resolve }))
    const app = render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    const dialog = screen.getByRole<HTMLDialogElement>('dialog', { name: '设置恢复密钥' })
    await act(async () => click('生成恢复密钥'))
    expect(bridge.setupRecoveryKey).toHaveBeenCalledTimes(1)
    if (claiming) expect(bridge.claimOneTimeRecoveryKey).toHaveBeenCalledTimes(1)
    if (scenario === '卸载') app.unmount()
    else if (scenario === '同设备换会话') {
      bridge.getSnapshot.mockResolvedValue({ ...ready, account: first, sessionGeneration: 2 })
      await waitFor(() => expect(dialog.isConnected).toBe(false), { timeout: 2500 })
    } else {
      escapeDialog(dialog)
      await waitFor(() => expect(dialog.isConnected).toBe(false))
    }
    if (scenario !== '卸载') click('立即设置')
    await act(async () => {
      if (claiming) resolveClaim('synthetic-late-key')
      else resolveIssue({ revealToken: 'synthetic-late-ticket' })
    })
    expect(screen.queryByText('synthetic-late-key')).toBeNull()
    expect(screen.queryByRole('button', { name: '我已保存' })).toBeNull()
    expect(bridge.claimOneTimeRecoveryKey).toHaveBeenCalledTimes(claiming ? 1 : 0)
  })

  it('未验证设备能重试请求、取消过期流程和报告不匹配，宿主快照决定门禁', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const current = { ...ready, account: unverified }
    const bridge = mockBridge(current)
    const comparison = { flowId: 'retry-flow', stage: 'keys_exchanged', initiatedHere: true, decimals: [1234, 2345, 3456] }
    bridge.requestSelfVerification.mockRejectedValueOnce(new Error('internal fixture'))
      .mockImplementationOnce(async () => {
        bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: { flowId: 'old', stage: 'created' } })
        return { flowId: 'old', stage: 'created' }
      })
      .mockImplementationOnce(async () => {
        bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: { ...comparison, stage: 'ready' } })
        return comparison
      })
    bridge.startSasVerification.mockImplementation(async () => {
      bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: comparison })
      return comparison
    })
    bridge.cancelVerification.mockRejectedValueOnce(new Error('expired fixture'))
    bridge.mismatchSasVerification.mockImplementation(async () => {
      const cancelled = { ...comparison, stage: 'cancelled', decimals: undefined }
      bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: cancelled })
      return cancelled
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '用另一台已验证设备验证' }))
    await screen.findByText('暂时无法发送请求。确认另一台设备在线后重试。')
    expect(screen.queryByText('internal fixture')).toBeNull()
    await act(async () => click('用另一台已验证设备验证'))
    await screen.findByText('等待另一台设备接受验证请求。')
    await act(async () => click('取消验证'))
    expect(bridge.cancelVerification).toHaveBeenCalledExactlyOnceWith('old')
    expect(screen.getByText('暂时无法取消，请重试。')).toBeTruthy()
    bridge.getSnapshot.mockResolvedValue({ ...current, activeVerification: { flowId: 'old', stage: 'cancelled' } })
    await screen.findByText('验证已取消或过期。可以发起新的验证。', {}, { timeout: 2500 })
    await act(async () => click('重新发起验证'))
    await act(async () => click('开始比对'))
    expect(screen.getByRole('list', { name: '比对数字' }).textContent).toBe('123423453456')
    await act(async () => click('不匹配'))
    expect(bridge.mismatchSasVerification).toHaveBeenCalledExactlyOnceWith('retry-flow')
    expect(screen.getByText('已因比对结果不一致而取消验证。')).toBeTruthy()
    expect(screen.queryByRole('navigation')).toBeNull()
  })

  it('恢复密钥和重置密码各用一次，宿主快照继续守住门禁', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const bridge = mockBridge({ account: unverified })
    bridge.recoverWithKey.mockRejectedValueOnce(new Error('private mock'))
    bridge.resetCryptoIdentity.mockResolvedValue(account)
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '用恢复密钥恢复聊天记录' }))
    const key = screen.getByLabelText<HTMLInputElement>('恢复密钥')
    fireEvent.change(key, { target: { value: ' synthetic-input-key ' } })
    fireEvent.keyDown(key, { key: 'Enter', isComposing: true })
    expect(bridge.recoverWithKey).not.toHaveBeenCalled()
    await act(async () => fireEvent.keyDown(key, { key: 'Enter' }))
    expect(bridge.recoverWithKey).toHaveBeenCalledExactlyOnceWith('synthetic-input-key')
    expect(key.value).toBe('')
    expect(screen.getByText('无法用这把密钥恢复，请检查完整密钥后重试。')).toBeTruthy()
    click('取消')
    click('忘记全部密钥并重置身份')
    expect(screen.queryByLabelText('登录密码')).toBeNull()
    expect(screen.getByText(/旧聊天记录将无法解密/)).toBeTruthy()
    click('继续重置')
    const password = screen.getByLabelText<HTMLInputElement>('登录密码')
    expect(document.activeElement).toBe(password)
    fireEvent.change(password, { target: { value: 'synthetic-reset-password' } })
    await act(async () => click('确认重置加密身份'))
    expect(bridge.resetCryptoIdentity).toHaveBeenCalledExactlyOnceWith('synthetic-reset-password')
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(JSON.stringify(localStorage)).not.toContain('synthetic-')
    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    await screen.findByText('暂无会话', {}, { timeout: 2500 })
  })

  it('单把恢复密钥提交后，由已验证快照打开工作区', async () => {
    const bridge = mockBridge({ account: { ...account, verificationState: 'unverified' } })
    bridge.recoverWithKey.mockImplementation(async () => {
      bridge.getSnapshot.mockResolvedValue({ ...ready, account })
      return account
    })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '用恢复密钥恢复聊天记录' }))
    fireEvent.change(screen.getByLabelText('恢复密钥'), { target: { value: 'synthetic-single-recovery-key' } })
    await act(async () => click('验证恢复密钥'))
    expect(bridge.recoverWithKey).toHaveBeenCalledExactlyOnceWith('synthetic-single-recovery-key')
    expect(await screen.findByText('暂无会话')).toBeTruthy()
    expect(screen.queryByRole('dialog')).toBeNull()
  })
})
