// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { monitorPrimaryCopy, primaryCopyIssues } from './primary-copy.test-helpers'
import { plainCopy, watchForUnexpected } from './desktop-contract.test-helpers'
import { App } from './app'
import { account, click, mockBridge, pendingS3, writeText } from './desktop-chat-shell.test-helpers'
import type { HostState } from '@evernet/shared-ts'

it('文案检查保留已关闭弹窗与可见摘要，排除折叠的技术详情', async () => {
  monitorPrimaryCopy()
  const prompt = document.createElement('dialog')
  prompt.innerHTML = '<p>REASON_UNAVAILABLE</p><details><summary>KEYRING_LOCKED</summary><code>REASON_INTERNAL</code></details>'
  document.body.append(prompt)
  prompt.remove()
  expect(window.finishCopyAudit()).toEqual(['REASON_UNAVAILABLE', 'KEYRING_LOCKED'])
})

it('文案检查拦截瞬态提示的内部错误码，允许联机配置值', () => {
  monitorPrimaryCopy()
  const hint = document.createElement('span')
  hint.textContent = 'TCP / UDP / IP'
  document.body.append(hint)
  hint.setAttribute('aria-label', 'REASON_RATE_LIMITED')
  hint.setAttribute('aria-label', '请稍后重试')
  hint.remove()
  expect(window.finishCopyAudit()).toEqual(['REASON_RATE_LIMITED'])
})

it('文案守卫只允许在折叠详情中显示钥匙串内部状态', () => {
  const { container } = render(<details><summary>查看详情</summary><code>probing_keyring</code></details>)
  plainCopy()
  container.append('probing_keyring / awaiting_unlock')
  expect(primaryCopyIssues()).toEqual(['probing_keyring', 'awaiting_unlock'])
})

function fixture(login = false) {
  const state: HostState = {
    keyring: 'ready', trayUnavailable: true, quitOnClose: false, autoUpload: false,
    diagnosticGeneration: login ? 0 : 4, crashReport: '', draining: false, confirmation: '',
    transfers: false, systemMesh: false, services: false, reconnecting: false,
  }
  let notify = () => {}
  const host = {
    getHostState: async () => ({ ...state }),
    onHostState: (refresh: () => void) => { notify = refresh; return () => {} },
    setQuitOnClose: vi.fn(async (value: boolean) => { state.quitOnClose = value; return true }),
    setCrashUpload: vi.fn(async (_scope, value: boolean) => { state.autoUpload = value; return true }),
    exportDiagnosticBundle: vi.fn().mockResolvedValue({ ok: true }),
    uploadDiagnosticBundle: vi.fn().mockResolvedValue({ ok: true, value: 'short-id' }),
    resolveQuit: vi.fn(async (_token, accept: boolean) => { state.confirmation = ''; state.draining = accept; return true }),
    retryUnlock: vi.fn(async () => ({ ...state, keyring: state.keyring = 'ready' as const })),
  }
  const bridge = { ...mockBridge(login ? {} : { account, sessionGeneration: 4 }), host }
  render(<App bridge={bridge} />)
  return { host, state, update: () => act(async () => notify()) }
}

it('瞬态守卫捕获同一轮更新中出现又消失的弹窗', () => {
  const check = watchForUnexpected('dialog')
  const wrapper = document.createElement('div')
  wrapper.innerHTML = '<div role="dialog">诊断与帮助</div>'
  document.body.append(wrapper)
  wrapper.remove()
  expect(check).toThrow(/dialog/)
})

it('瞬态守卫捕获原生弹窗同步开关', () => {
  const dialog = document.createElement('dialog')
  document.body.append(dialog)
  const check = watchForUnexpected('dialog')
  dialog.open = true
  dialog.open = false
  dialog.remove()
  expect(check).toThrow(/dialog/)
})

it('登录页只允许本地导出，预览后报告取消、失败与成功', async () => {
  const { host } = fixture(true)
  fireEvent.click(await screen.findByText('诊断与帮助'))
  expect(screen.getByText(/不含聊天内容、文件名、密码和密钥/)).toBeTruthy()
  expect(screen.queryByText('上传诊断包')).toBeNull()
  expect(host.exportDiagnosticBundle).not.toHaveBeenCalled()
  host.exportDiagnosticBundle.mockResolvedValueOnce({ ok: false, reason: 'cancelled' }).mockRejectedValueOnce(Error('private-path'))
  for (const message of ['已取消导出。', '导出失败，请换个保存位置重试。', '诊断包已保存。']) {
    await act(async () => click('导出诊断包'))
    expect(screen.getByText(message)).toBeTruthy()
    plainCopy()
  }
})

it('关窗与崩溃偏好、上传限流、错误和可复制编号', async () => {
  const { host } = fixture()
  fireEvent.click(await screen.findByRole('button', { name: '设置' }))
  const background = screen.getByLabelText('关闭窗口时保持后台运行')
  expect(background.getAttribute('aria-checked')).toBe('true')
  expect(screen.getByText(/没有系统托盘/)).toBeTruthy()
  await act(async () => fireEvent.click(background))
  expect(host.setQuitOnClose).toHaveBeenCalledWith(true)
  expect(background.getAttribute('aria-checked')).toBe('false')
  const auto = screen.getByLabelText('崩溃后自动上传脱敏诊断')
  expect(auto.getAttribute('aria-checked')).toBe('false')
  await act(async () => fireEvent.click(auto))
  expect(host.setCrashUpload).toHaveBeenCalledWith({ session_generation: 4 }, true)
  expect(auto.getAttribute('aria-checked')).toBe('true')
  click('诊断与帮助')
  for (const reason of ['REASON_FORBIDDEN', 'REASON_DIAGNOSTIC_TOO_LARGE', 'stale_session', 'REASON_PRIVATE_PATH']) {
    host.uploadDiagnosticBundle.mockResolvedValueOnce({ ok: false, reason })
    await act(async () => click('上传诊断包'))
    plainCopy()
    const details = screen.getByText('查看详情').closest('details')!
    expect(details.open).toBe(false)
    expect(details.textContent).toContain(reason === 'REASON_PRIVATE_PATH' ? 'upload_failed' : reason)
  }
  host.uploadDiagnosticBundle.mockResolvedValueOnce({ ok: false, reason: 'REASON_RATE_LIMITED' }).mockRejectedValueOnce(Error('private-path'))
  for (const message of [/上传次数过多/, /上传失败/, /short-id/]) {
    await act(async () => click('上传诊断包'))
    expect(screen.getByText(message)).toBeTruthy()
    plainCopy()
  }
  await act(async () => click('复制编号'))
  expect(writeText).toHaveBeenCalledWith('short-id')
  host.uploadDiagnosticBundle.mockResolvedValueOnce({ ok: false, reason: 'REASON_RATE_LIMITED' })
  await act(async () => click('上传诊断包'))
  expect(screen.queryByText('short-id')).toBeNull()
  expect(screen.queryByText('复制编号')).toBeNull()
})

it('锁屏恢复与退出确认保留键盘焦点并显示排空进度', async () => {
  const { host, state, update } = fixture()
  await screen.findByRole('button', { name: '设置' })
  state.keyring = 'awaiting_unlock'
  await update()
  expect(screen.getByText(/电脑已锁定，解锁后会自动恢复连接/)).toBeTruthy()
  plainCopy()
  await act(async () => click('我已解锁，立即重试'))
  expect(host.retryUnlock).toHaveBeenCalledOnce()
  state.confirmation = 'private-path'
  state.transfers = state.services = state.systemMesh = true
  await update()
  await waitFor(() => expect(document.activeElement).toBe(screen.getByText('取消')))
  plainCopy()
  await act(async () => click('确认退出'))
  expect(host.resolveQuit).toHaveBeenCalledWith('private-path', true)
  expect(screen.getByText(/正在保存进度/)).toBeTruthy()
  plainCopy()
})

it('偏好保存失败时更新已挂载的状态区域', async () => {
  const { host } = fixture()
  fireEvent.click(await screen.findByRole('button', { name: '设置' }))
  const regions = screen.getAllByRole('status')
  host.setQuitOnClose.mockResolvedValueOnce(false)
  await act(async () => fireEvent.click(screen.getByLabelText('关闭窗口时保持后台运行')))
  expect(regions).toContain(screen.getByText('设置未保存，请重试。'))
})

it('锁屏退出确认将焦点从退出登录移到取消', async () => {
  const { state, update } = fixture()
  await screen.findByRole('button', { name: '设置' })
  state.keyring = 'awaiting_unlock'
  await update()
  const logout = screen.getByRole('button', { name: '退出登录' })
  logout.focus()
  fireEvent.click(logout)
  expect(document.activeElement).toBe(screen.getByText('取消'))
})

it('登录页关闭诊断对话框后仍播报导出完成', async () => {
  const { host } = fixture(true)
  const exporting = pendingS3<{ ok: boolean }>()
  host.exportDiagnosticBundle.mockReturnValueOnce(exporting.promise)
  const trigger = await screen.findByText('诊断与帮助')
  const regions = screen.getAllByRole('status')
  fireEvent.click(trigger)
  click('导出诊断包')
  click('关闭诊断与帮助')
  await waitFor(() => expect(screen.queryByRole('dialog', { name: '诊断与帮助' })).toBeNull())
  const expectNoReopen = watchForUnexpected('dialog', 'alertdialog')
  await act(async () => exporting.finish({ ok: true }))
  expectNoReopen()
  expect(regions).toContain(screen.getByText('诊断包已保存。'))
})
