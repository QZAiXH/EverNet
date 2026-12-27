// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { Snapshot } from '@evernet/shared-ts'
import { App } from './app'
import { AuthScreen } from './auth'
import { readTheme } from './theme'
import { account, click, mockBridge, ready, recommended } from './desktop-chat-shell.test-helpers'

describe('独立登录页', () => {
  it('只显示登录卡，加载真实就绪状态与自动填充字段', async () => {
    const { container } = render(<App bridge={mockBridge()} />)
    expect(container.querySelector('[data-auth="restoring"]')).not.toBeNull()
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' })
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.queryByRole('banner')).toBeNull()
    expect(screen.queryByRole('complementary')).toBeNull()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.getByLabelText('用户名').getAttribute('autocomplete')).toBe('username')
    expect(screen.getByLabelText('密码').getAttribute('autocomplete')).toBe('current-password')
    expect(await screen.findByText('服务已就绪')).toBeTruthy()
    click('切换深浅色')
    expect(document.documentElement.dataset.theme).toBe('dark')
  })

  it('提交失败后关联字段错误，随后仅使用当前所填内容进入空白工作区', async () => {
    const bridge = mockBridge()
    const { container } = render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    const username = screen.getByLabelText('用户名')
    const password = screen.getByLabelText('密码')
    expect(username.getAttribute('aria-invalid')).toBe('false')
    click('登录')
    expect(username.getAttribute('aria-invalid')).toBe('true')
    expect(document.getElementById(username.getAttribute('aria-describedby')!)?.textContent).toBe('请输入用户名')
    await waitFor(() => expect(document.activeElement).toBe(username))
    fireEvent.change(username, { target: { value: ' 小明 ' } })
    fireEvent.change(password, { target: { value: 'local-password' } })
    fireEvent.keyDown(password, { key: 'Enter', isComposing: true })
    fireEvent.keyDown(password, { key: 'Enter', keyCode: 229 })
    expect(bridge.signIn).not.toHaveBeenCalled()
    fireEvent.keyDown(password, { key: 'Enter', keyCode: 13 })
    await screen.findByText('暂无会话')
    expect(bridge.signIn).toHaveBeenCalledExactlyOnceWith('小明', 'local-password', recommended)
    expect(container.querySelector('[data-auth="logged-in"]')).not.toBeNull()
    expect(screen.queryByLabelText('密码')).toBeNull()
    expect(screen.queryByText('复制诊断')).toBeNull()
    expect(screen.getByLabelText<HTMLTextAreaElement>('消息').disabled).toBe(true)
  })

  it.each(['', ' 小明 '])('注册允许显示名称为 %j，使用 name 自动填充', async (displayName) => {
    const bridge = mockBridge()
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    expect(screen.getByLabelText('密码').getAttribute('autocomplete')).toBe('new-password')
    const nameField = screen.getByLabelText<HTMLInputElement>('显示名称（选填）')
    expect(nameField.autocomplete).toBe('name')
    expect(nameField.required).toBe(false)
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'local-user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'local-password' } })
    if (displayName) fireEvent.change(nameField, { target: { value: displayName } })
    click('创建并登录')
    await screen.findByText('暂无会话')
    expect(bridge.signUp).toHaveBeenCalledExactlyOnceWith('local-user', 'local-password', displayName.trim() || 'local-user', recommended)
  })

  it('启动恢复期间隐藏登录与工作区，恢复后仍等待宿主验证', async () => {
    const unverified = { ...account, verificationState: 'unverified' } as const
    const bridge = mockBridge({ account: unverified })
    let finishProbe!: (snapshot: Snapshot) => void
    bridge.getSnapshot.mockReturnValueOnce(new Promise((resolve) => { finishProbe = resolve }))
    render(<App bridge={bridge} />)
    expect(screen.getByRole('heading', { name: '正在恢复账号' })).toBeTruthy()
    expect(screen.queryByLabelText('密码')).toBeNull()
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(bridge.signIn).not.toHaveBeenCalled()
    await act(async () => finishProbe({ ...ready, account, sessionState: 'restoring' }))
    expect(screen.queryByRole('navigation')).toBeNull()
    await screen.findByRole('heading', { name: '需要验证此设备' }, { timeout: 2200 })
    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    await screen.findByText('暂无会话', {}, { timeout: 2200 })
    bridge.getSnapshot.mockResolvedValue({ ...ready, account: unverified })
    await screen.findByRole('heading', { name: '需要验证此设备' }, { timeout: 2200 })
    expect(screen.queryByRole('navigation')).toBeNull()
    bridge.getSnapshot.mockResolvedValue(ready)
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' }, { timeout: 2200 })
    expect(screen.queryByText(account.mxid)).toBeNull()
  }, 7000)

  it('注册和登录凭据仅用于本次调用，只有后续宿主快照可以解锁', async () => {
    const bridge = mockBridge({ homeserver: { ...ready.homeserver, registrationMode: 'token' } })
    bridge.getSnapshot.mockResolvedValue({ ...ready, homeserver: { ...ready.homeserver, registrationMode: 'token' } })
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    const password = screen.getByLabelText<HTMLInputElement>('密码')
    const token = screen.getByLabelText<HTMLInputElement>('注册令牌')
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'user' } })
    fireEvent.change(password, { target: { value: 'fixture-password' } })
    click('创建并登录')
    expect(token.getAttribute('aria-invalid')).toBe('true')
    expect(bridge.signUpWithToken).not.toHaveBeenCalled()
    fireEvent.change(token, { target: { value: 'fixture-join-token' } })
    await act(async () => click('创建并登录'))
    expect(bridge.signUpWithToken).toHaveBeenCalledExactlyOnceWith('user', 'fixture-password', 'user', 'fixture-join-token', recommended)
    expect(bridge.signUp).not.toHaveBeenCalled()
    expect(password.value).toBe('')
    expect(token.value).toBe('')
    expect(JSON.stringify(localStorage)).not.toMatch(/fixture-password|fixture-join-token/)
    expect(screen.queryByRole('navigation')).toBeNull()
  })

  it('宿主拒绝令牌注册后清空凭据，并向两项输入关联同一原因', async () => {
    const bridge = mockBridge({ homeserver: { ...ready.homeserver, registrationMode: 'token' } })
    let rejectRegistration!: () => void
    bridge.signUpWithToken.mockImplementationOnce(() => new Promise((_, reject) => {
      rejectRegistration = () => reject(new Error('fixture-password fixture-join-token'))
    }))
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    const password = screen.getByLabelText<HTMLInputElement>('密码')
    const token = screen.getByLabelText<HTMLInputElement>('注册令牌')
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'user' } })
    fireEvent.change(password, { target: { value: 'fixture-password' } })
    fireEvent.change(token, { target: { value: 'fixture-join-token' } })
    click('创建并登录')
    expect(password.value).toBe('')
    expect(token.value).toBe('')
    await act(async () => rejectRegistration())
    const reason = screen.getByText(/^暂时无法创建账号/)
    expect(reason.textContent).not.toMatch(/fixture-password|fixture-join-token/)
    expect(reason.id).toBeTruthy()
    expect(password.getAttribute('aria-describedby')).toBe(reason.id)
    expect(token.getAttribute('aria-describedby')).toBe(reason.id)
    expect(document.activeElement).toBe(password)
    expect(JSON.stringify(localStorage)).not.toMatch(/fixture-password|fixture-join-token/)

    click('创建并登录')
    expect(password.getAttribute('aria-invalid')).toBe('true')
    expect(token.getAttribute('aria-invalid')).toBe('true')
    expect(document.getElementById(password.getAttribute('aria-describedby')!)?.textContent).toBe('请输入密码')
    expect(document.getElementById(token.getAttribute('aria-describedby')!)?.textContent).toBe('请输入注册令牌')
    expect(bridge.signUpWithToken).toHaveBeenCalledTimes(1)
  })

  it.each(['更换用户名', '切到登录', '更换服务', '卸载表单'] as const)('旧注册回包不影响当前焦点：%s', async (scenario) => {
    let rejectRegistration!: () => void
    const props = {
      connection: 'online' as const, invalidConfig: false, serverConfigInvalid: false, sessionReady: true, busy: false,
      homeserver: { ...ready.homeserver, registrationMode: 'token' as const },
      switchTheme: vi.fn(), retry: vi.fn(), probeRegistration: vi.fn(), changeHomeserver: vi.fn(),
      resetPassword: vi.fn(),
      authenticate: vi.fn(() => new Promise<void>((_, reject) => {
        rejectRegistration = () => reject(new Error('synthetic registration failure'))
      })),
    }
    const renderAuth = render(<AuthScreen {...props} />)
    click('创建新账号')
    const username = screen.getByLabelText('用户名')
    fireEvent.change(username, { target: { value: 'original-user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'fixture-password' } })
    fireEvent.change(screen.getByLabelText('注册令牌'), { target: { value: 'fixture-join-token' } })
    click('创建并登录')
    expect(props.authenticate).toHaveBeenCalledTimes(1)
    if (scenario === '更换用户名') fireEvent.change(username, { target: { value: 'next-user' } })
    if (scenario === '切到登录') click('已有账号？去登录')
    if (scenario === '更换服务') {
      renderAuth.rerender(<AuthScreen {...props} homeserver={{ ...props.homeserver, effectiveUrl: 'https://other.example' }} />)
    }
    if (scenario === '卸载表单') renderAuth.rerender(<button>新的界面</button>)
    const current = scenario === '卸载表单' ? screen.getByRole('button', { name: '新的界面' }) : screen.getByLabelText('用户名')
    current.focus()
    await act(async () => rejectRegistration())
    expect(screen.queryByText(/^暂时无法创建账号/)).toBeNull()
    expect(document.activeElement).toBe(current)
  })

  it('在保存自选服务后探测当前目标，失败或关闭注册时隐藏凭据字段', async () => {
    const bridge = mockBridge({ homeserver: { ...ready.homeserver, registrationMode: 'disabled' } })
    render(<App bridge={bridge} />)
    await screen.findByText('服务已就绪')
    click('创建新账号')
    expect(screen.getByText('当前服务已关闭注册。')).toBeTruthy()
    expect(screen.queryByLabelText('密码')).toBeNull()
    fireEvent.click(screen.getByText('高级服务设置'))
    const url = 'https://custom.example'
    fireEvent.change(screen.getByLabelText('自选 Homeserver 地址'), { target: { value: url } })
    click('保存自选服务')
    await screen.findByText(`自选服务 · ${url}`)
    await screen.findByText('暂时无法确认当前服务的注册方式。')
    await waitFor(() => expect(bridge.probeHomeserver).toHaveBeenCalledTimes(1))
    expect(screen.queryByRole('button', { name: '创建并登录' })).toBeNull()
    click('重试注册探测')
    expect(bridge.probeHomeserver).toHaveBeenCalledTimes(2)
    await screen.findByText('暂时无法确认当前服务的注册方式。')
    click('使用推荐服务')
    await screen.findByText(`推荐服务 · ${recommended}`)
  })

  it('先应用保存的主题，并兼容旧版偏好和系统主题', async () => {
    localStorage.setItem('evernet.desktop.preferences.v1', JSON.stringify({ theme: 'light' }))
    expect(readTheme()).toBe('light')
    localStorage.setItem('evernet.theme', 'dark')
    await import('./theme-init')
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(document.documentElement.style.colorScheme).toBe('dark')
    localStorage.setItem('evernet.theme', 'system')
    expect(readTheme()).toBe('system')
  })

  it.each([
    [{ service: 'degraded' }, '暂时无法连接服务'],
    [{ localCore: 'error' }, '本地安全组件暂不可用'],
    [{ configuration: 'invalid' }, '服务配置异常'],
  ] as const)('阻断异常状态 %j 下的登录', async (state, error) => {
    const bridge = mockBridge(state)
    render(<App bridge={bridge} />)
    expect((await screen.findByRole('alert')).textContent).toContain(error)
    fireEvent.change(screen.getByLabelText('用户名'), { target: { value: 'user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'password' } })
    click('登录')
    expect(bridge.signIn).not.toHaveBeenCalled()
  })

  it.each(['登录', '创建并登录'])('服务端配置异常时拦截%s，重试恢复后允许提交', async (action) => {
    const bridge = mockBridge({ service: 'error', serverConfigInvalid: true })
    const readHost = bridge.getSnapshot.getMockImplementation()!
    bridge.retry.mockImplementation(async () => {
      bridge.getSnapshot.mockImplementation(async () => ({ ...await readHost(), service: 'healthy', serverConfigInvalid: false }))
      return bridge.getSnapshot()
    })
    render(<App bridge={bridge} />)
    const alert = await screen.findByRole('alert')
    expect(within(alert).getByText('服务配置异常，请稍后重试', { exact: true })).toBeTruthy()
    expect(screen.getAllByRole('status').some((region) => region.textContent === '服务配置异常')).toBe(true)
    if (action === '创建并登录') click('创建新账号')
    if (action === '登录') {
      const password = screen.getByLabelText('密码')
      password.focus()
      expect(screen.getByRole('button', { name: action }).getAttribute('aria-disabled')).toBe('true')
      click(action)
      fireEvent.keyDown(password, { key: 'Enter' })
      fireEvent.submit(password.closest('form')!)
      expect(document.activeElement).toBe(password)
    } else expect(screen.queryByRole('button', { name: action })).toBeNull()
    expect(bridge.signIn).not.toHaveBeenCalled()
    expect(bridge.signUp).not.toHaveBeenCalled()

    const retry = within(alert).getByRole('button', { name: '重试' })
    expect(retry.getAttribute('type')).toBe('button')
    retry.focus()
    fireEvent.click(retry)
    await screen.findByText('服务已就绪')
    expect(bridge.retry).toHaveBeenCalledTimes(1)
    expect(screen.getByRole('alert').textContent).toBe('')
    const username = screen.getByLabelText('用户名')
    expect(document.activeElement).toBe(username)
    fireEvent.change(username, { target: { value: 'user' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'password' } })
    fireEvent.keyDown(username, { key: 'Enter' })
    await screen.findByText('暂无会话')
    if (action === '登录') expect(bridge.signIn).toHaveBeenCalledExactlyOnceWith('user', 'password', recommended)
    else expect(bridge.signUp).toHaveBeenCalledExactlyOnceWith('user', 'password', 'user', recommended)
  })

  it('重试期间移到密码框后，服务恢复时保留密码框焦点', async () => {
    const bridge = mockBridge({ service: 'error', serverConfigInvalid: true })
    let finishRetry!: (snapshot: Snapshot) => void
    bridge.retry.mockReturnValue(new Promise((resolve) => { finishRetry = resolve }))
    render(<App bridge={bridge} />)
    const retry = within(await screen.findByRole('alert')).getByRole('button', { name: '重试' })
    retry.focus()
    fireEvent.click(retry)
    const password = screen.getByLabelText('密码')
    password.focus()
    bridge.getSnapshot.mockResolvedValue(ready)
    finishRetry(ready)
    await screen.findByText('服务已就绪')
    expect(screen.getByRole('alert').textContent).toBe('')
    expect(document.activeElement).toBe(password)
  })

  it('同一轮重复重试只发起一次请求，账号状态未确认时高级入口只读', async () => {
    const bridge = mockBridge({ sessionState: 'unavailable' })
    let finishRetry!: (snapshot: Snapshot) => void
    bridge.retry.mockReturnValue(new Promise((resolve) => { finishRetry = resolve }))
    render(<App bridge={bridge} />)
    const retry = within(await screen.findByRole('alert')).getByRole('button', { name: '重试' })
    act(() => {
      retry.click()
      retry.click()
    })
    expect(bridge.retry).toHaveBeenCalledTimes(1)
    const address = screen.getByLabelText<HTMLInputElement>('自选 Homeserver 地址')
    expect(address.disabled).toBe(true)
    fireEvent.submit(address.closest('form')!)
    expect(bridge.setCustomHomeserver).not.toHaveBeenCalled()
    bridge.getSnapshot.mockResolvedValue(ready)
    await act(async () => finishRetry(ready))
    expect(address.disabled).toBe(false)
  })

  it('本地配置非法时提示联系维护人员，隐藏重试', async () => {
    render(<App bridge={mockBridge({ configuration: 'invalid', serverConfigInvalid: true })} />)
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toBe('服务配置异常，请联系维护人员。')
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()
  })
})
