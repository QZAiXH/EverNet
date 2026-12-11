// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Account, BootstrapBridge, DeviceInfo, S2Bridge, S2Grant, S2NetworkStatus, S2Registration, S2Result, S2Service, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import { App } from './app'
import { AuthScreen } from './auth'
import { readTheme } from './theme'

const recommended = 'https://matrix.example'
const account: Account = {
  mxid: '@xiaoming:matrix.example', deviceId: 'DEVICE', displayName: '小明', verificationState: 'verified',
  isFirstDevice: false, crossSigningReady: true, recoveryState: 'disabled', backupState: 'disabled', needsRecoveryPrompt: false,
}
const ready: Snapshot = {
  checking: false, localCore: 'healthy', service: 'healthy', configuration: 'valid',
  account: null, sessionState: 'ready', activeVerification: null, homeserver: {
    defaultUrl: recommended, effectiveUrl: recommended, customUrl: '',
    displayName: '', accountRecoveryGuidance: '', registrationMode: 'open',
  },
}
const sample: WorkspaceData = {
  spaces: [{ id: 'space', name: '山友', channels: [{ id: 'lobby', name: '大厅',
    messages: [{ id: 'm', author: '阿川', text: '今晚走山路', time: '20:20' }],
    files: [{ id: 'f', name: '路线.gpx', size: '4 KB' }] }, { id: 'files', name: '分享' }],
    members: [{ id: 'a', name: '阿川', online: true }, { id: 'b', name: '阿青', online: false }] }],
  directMessages: [{ id: 'c', name: '好友', unread: true }],
}

function mockBridge(initial: Partial<Snapshot> = {}) {
  const snapshot = { ...ready, ...initial }
  function authenticate(..._args: string[]) {
    snapshot.account = account
    return Promise.resolve(account)
  }
  return {
    getSnapshot: vi.fn(async () => ({ ...snapshot })),
    retry: vi.fn(async () => ({ ...snapshot, checking: true })),
    getSanitizedDiagnostics: vi.fn(async () => ({ ...ready, service: 'degraded' as const,
      rustVersion: '0.1.0', protocolVersion: 'file:///private/token', rawStderr: '/private/token' })),
    setCustomHomeserver: vi.fn(async (url: string) => {
      snapshot.homeserver = { ...snapshot.homeserver, customUrl: url, effectiveUrl: url, registrationMode: 'unknown' }
      snapshot.serverConfigInvalid = false
      return { ...snapshot }
    }),
    clearCustomHomeserver: vi.fn(async () => {
      snapshot.homeserver = { ...snapshot.homeserver, customUrl: '', effectiveUrl: snapshot.homeserver.defaultUrl, registrationMode: 'unknown' }
      snapshot.serverConfigInvalid = !snapshot.homeserver.effectiveUrl
      return { ...snapshot }
    }),
    probeHomeserver: vi.fn(async () => ({ ...snapshot })),
    signIn: vi.fn(authenticate),
    signUp: vi.fn(authenticate),
    signUpWithToken: vi.fn(authenticate),
    signOut: vi.fn(async () => { snapshot.account = null }),
    requestSelfVerification: vi.fn(),
    acceptVerification: vi.fn(),
    startSasVerification: vi.fn(),
    confirmSasVerification: vi.fn(),
    mismatchSasVerification: vi.fn(),
    cancelVerification: vi.fn(),
    dismissFirstDeviceRecoveryPrompt: vi.fn(async () => {
      if (snapshot.account) snapshot.account = { ...snapshot.account, needsRecoveryPrompt: false }
      return { ...snapshot }
    }),
    setupRecoveryKey: vi.fn(),
    resetRecoveryKey: vi.fn(),
    claimOneTimeRecoveryKey: vi.fn(),
    recoverWithKey: vi.fn(),
    resetCryptoIdentity: vi.fn(),
    listDevices: vi.fn(async (): Promise<DeviceInfo[]> => []),
    deleteDevice: vi.fn(),
  } satisfies BootstrapBridge
}

function click(name: string) {
  fireEvent.click(screen.getByRole('button', { name }))
}

function ok<Value>(value: Value): S2Result<Value> {
  return { ok: true, value }
}

function mockS2Bridge() {
  const unimplemented = async () => ({ ok: false, reason: 'REASON_UNAVAILABLE' }) as const
  return {
    ...mockBridge({ account }),
    getS2Registration: vi.fn<S2Bridge['getS2Registration']>().mockResolvedValue(ok({ state: 'registered', deviceRef: 'this-device' })),
    registerS2Device: vi.fn<S2Bridge['registerS2Device']>(unimplemented),
    getNetworkStatus: vi.fn<S2Bridge['getNetworkStatus']>().mockResolvedValue(ok({ state: 'online', relayUrl: null })),
    listSpaces: vi.fn<S2Bridge['listSpaces']>().mockResolvedValue(ok([])),
    listServices: vi.fn<S2Bridge['listServices']>().mockResolvedValue(ok([])),
    listGrants: vi.fn<S2Bridge['listGrants']>().mockResolvedValue(ok([])),
    revokeS2Device: vi.fn<S2Bridge['revokeS2Device']>(unimplemented),
    createSpace: vi.fn<S2Bridge['createSpace']>(unimplemented),
    createSpaceInvite: vi.fn<S2Bridge['createSpaceInvite']>(unimplemented),
    joinSpace: vi.fn<S2Bridge['joinSpace']>(unimplemented),
    publishService: vi.fn<S2Bridge['publishService']>(unimplemented),
    closeService: vi.fn<S2Bridge['closeService']>(unimplemented),
    createSource: vi.fn<S2Bridge['createSource']>(unimplemented),
    revokeSource: vi.fn<S2Bridge['revokeSource']>(unimplemented),
    requestGrant: vi.fn<S2Bridge['requestGrant']>(unimplemented),
    approveGrant: vi.fn<S2Bridge['approveGrant']>(unimplemented),
    revokeGrant: vi.fn<S2Bridge['revokeGrant']>(unimplemented),
    connectService: vi.fn<S2Bridge['connectService']>(unimplemented),
    disconnectService: vi.fn<S2Bridge['disconnectService']>(unimplemented),
    setRelay: vi.fn<S2Bridge['setRelay']>(unimplemented),
  } satisfies S2Bridge
}

let width: number
let resize: () => void
let writeText: ReturnType<typeof vi.fn>
const overrides: [object, PropertyKey][] = [
  [HTMLElement.prototype, 'scrollIntoView'],
  [HTMLDialogElement.prototype, 'showModal'],
  [HTMLDialogElement.prototype, 'close'],
  [navigator, 'clipboard'],
  [document, 'execCommand'],
]
const originalDescriptors = overrides.map(([target, key]) => Object.getOwnPropertyDescriptor(target, key))
const returnFocus = new WeakMap<HTMLDialogElement, Element | null>()

// JSDOM has no modal top layer or default Escape behavior. Chromium exercises those separately.
function escapeDialog(dialog: HTMLDialogElement) {
  if (dialog.dispatchEvent(new Event('cancel', { cancelable: true }))) dialog.close()
}

beforeEach(() => {
  localStorage.clear()
  width = 1280
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 0, width, 800))
  vi.stubGlobal('ResizeObserver', class {
    constructor(callback: () => void) { resize = callback }
    observe() {}
    disconnect() {}
  })
  vi.stubGlobal('CSS', { supports: () => false })
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', { configurable: true, value: vi.fn() })
  Object.defineProperties(HTMLDialogElement.prototype, {
    showModal: { configurable: true, value(this: HTMLDialogElement) {
      returnFocus.set(this, document.activeElement)
      this.open = true
      this.querySelector<HTMLElement>('button, input')?.focus()
    } },
    close: { configurable: true, value(this: HTMLDialogElement) {
      if (!this.open) return
      this.open = false
      const previous = returnFocus.get(this)
      if (previous instanceof HTMLElement && !previous.closest('[inert]')) previous.focus()
      returnFocus.delete(this)
      setTimeout(() => this.dispatchEvent(new Event('close')), 0)
    } },
  })
  writeText = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  overrides.forEach(([target, key], index) => {
    const original = originalDescriptors[index]
    if (original) Object.defineProperty(target, key, original)
    else Reflect.deleteProperty(target, key)
  })
  delete document.documentElement.dataset.theme
  document.documentElement.style.removeProperty('color-scheme')
})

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

describe('聊天工作区', () => {
  it.each([
    ['online', '联机运行中'], ['connecting', '联机连接中'], ['offline', '联机已离线'], ['error', '联机运行异常'],
  ] as const)('联机胶囊映射宿主 no-TUN 状态 %s，切换中继显示宿主回执', async (state, label) => {
    const bridge = mockS2Bridge()
    let network: S2NetworkStatus = { state, relayUrl: null }
    bridge.getNetworkStatus.mockImplementation(async () => ok(network))
    bridge.setRelay.mockImplementation(async (relayUrl) => {
      network = { state: 'connecting', relayUrl }
      return ok(network)
    })
    render(<App bridge={bridge} />)
    const trigger = await screen.findByRole('button', { name: '联机状态', description: `当前状态：${label}` })
    fireEvent.click(trigger)
    const panel = within(screen.getByRole('dialog', { name: '联机状态' }))
    expect(panel.getByText('no-TUN')).toBeTruthy()
    fireEvent.change(panel.getByLabelText('自建中继地址'), { target: { value: 'bad-relay-value' } })
    fireEvent.click(panel.getByRole('button', { name: '切换中继' }))
    expect(panel.getByText('请输入含协议和主机、且不含账号密码的中继地址。')).toBeTruthy()
    expect(bridge.setRelay).not.toHaveBeenCalled()
    fireEvent.change(panel.getByLabelText('自建中继地址'), { target: { value: 'tcp://relay.example:11010' } })
    fireEvent.click(panel.getByRole('button', { name: '切换中继' }))
    expect(await panel.findByText('tcp://relay.example:11010')).toBeTruthy()
    expect(panel.getByText('联机连接中')).toBeTruthy()
    fireEvent.click(panel.getByRole('button', { name: '恢复默认' }))
    expect(await panel.findByText('默认设置')).toBeTruthy()
    expect(bridge.setRelay.mock.calls).toEqual([['tcp://relay.example:11010'], [null]])
  })

  it('空间表单提交短期加入码，并按来源隔离当前设备和同账号其他设备的授权', async () => {
    const bridge = mockS2Bridge()
    const space = { name: '联机空间', spaceId: 'space1' }
    const source = { kind: 'space_service', spaceId: space.spaceId, sourceId: 'space-source', resourceRef: 'game' } as const
    const direct = { kind: 'direct_share', visitorDeviceRef: 'this-device', sourceId: 'direct-source', resourceRef: 'game' } as const
    const game: S2Service = { name: '游戏服务', resourceRef: 'game', providerDeviceRef: 'provider', sources: [] }
    const approved = { grantId: 'this-grant', visitorDeviceRef: 'this-device', sourceId: direct.sourceId, resourceRef: 'game',
      state: 'approved', hardExp: '2099-01-01T00:00:00Z' } as const
    const grants: S2Grant[] = [approved, { ...approved, grantId: 'other-grant', visitorDeviceRef: 'another-device', sourceId: source.sourceId }]
    bridge.listGrants.mockImplementation(async () => ok(grants))
    bridge.listServices.mockImplementation(async (id) => ok([{ ...game, sources: id ? [source] : [direct] }]))
    bridge.joinSpace.mockImplementation(async (code) => {
      if (code !== 'valid-code') return { ok: false, reason: 'REASON_SPACE_INVITE_EXPIRED' }
      bridge.listSpaces.mockResolvedValue(ok([space]))
      return ok(space)
    })
    bridge.connectService.mockResolvedValue(ok({ grantId: approved.grantId, resourceRef: game.resourceRef, path: 'relay',
      localAddress: '127.0.0.1:45555', hardExp: approved.hardExp }))
    bridge.requestGrant.mockImplementation(async () => {
      const grant = { ...approved, state: 'pending', grantId: 'space-grant', sourceId: source.sourceId } as const
      grants.push(grant)
      return ok(grant)
    })
    render(<App bridge={bridge} />)
    await screen.findByRole('button', { name: '联机状态', description: '当前状态：联机运行中' })
    click('创建或加入空间')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '加入' }), { button: 0 })
    const field = screen.getByLabelText('邀请码')
    fireEvent.change(field, { target: { value: 'expired-code' } })
    click('加入空间')
    const status = within(screen.getByRole('dialog', { name: '创建或加入空间' })).getByRole('status')
    await waitFor(() => expect(status.textContent).toBe('空间加入码已过期。'))
    expect(document.activeElement).toBe(field)
    fireEvent.change(field, { target: { value: ' valid-code ' } })
    click('加入空间')
    expect(await screen.findByRole('heading', { name: space.name, level: 1 })).toBeTruthy()
    expect(bridge.joinSpace.mock.calls).toEqual([['expired-code'], ['valid-code']])
    click('空间信息')
    await screen.findByRole('button', { name: '申请访问' })
    click('申请访问')
    expect(await screen.findByText('待批准')).toBeTruthy()
    expect(bridge.requestGrant).toHaveBeenCalledExactlyOnceWith(source.sourceId)
    click('连接服务')
    const copy = await screen.findByRole('button', { name: '复制地址' })
    fireEvent.click(copy)
    await waitFor(() => expect(writeText).toHaveBeenCalledExactlyOnceWith('127.0.0.1:45555'))
    expect(bridge.connectService).toHaveBeenCalledExactlyOnceWith(approved.grantId)
    click('联机状态')
    expect(within(screen.getByRole('dialog', { name: '联机状态' })).getByText('中继')).toBeTruthy()
  })

  it('WebView 缺少剪贴板 API 时在加入码弹窗内复制，保留焦点', async () => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'space-code', name: '空间码测试' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.createSpaceInvite.mockResolvedValue(ok({ code: 'fixture-code', expiresAt: '2099-01-01T00:00:00Z', maxUses: 1 }))
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    const selected = vi.fn()
    Object.defineProperty(document, 'execCommand', { configurable: true, value: (command: string) => {
      selected(command, document.querySelector<HTMLTextAreaElement>('dialog[open] .clipboard-buffer')?.value)
      return true
    } })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('生成加入码')
    const dialog = within(screen.getByRole('dialog', { name: '空间加入码' }))
    fireEvent.click(dialog.getByRole('button', { name: '生成加入码' }))
    expect(await dialog.findByDisplayValue('fixture-code')).toBeTruthy()
    expect(dialog.getByText(/限用 1 次/)).toBeTruthy()
    const copy = dialog.getByRole('button', { name: '复制加入码' })
    copy.focus()
    fireEvent.click(copy)
    expect(await dialog.findByText('已复制加入码。')).toBeTruthy()
    expect(selected).toHaveBeenCalledExactlyOnceWith('copy', 'fixture-code')
    expect(document.activeElement).toBe(copy)
  })

  it('复制等待首次会话确认时，登记失败后恢复也会拦截重绘前的旧加入码', async () => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'space-code', name: '空间码测试' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.createSpaceInvite.mockResolvedValue(ok({ code: 'fixture-code', expiresAt: '2099-01-01T00:00:00Z', maxUses: 1 }))
    const intervals = vi.spyOn(window, 'setInterval')
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('生成加入码')
    const dialog = within(screen.getByRole('dialog', { name: '空间加入码' }))
    fireEvent.click(dialog.getByRole('button', { name: '生成加入码' }))
    const copy = await dialog.findByRole('button', { name: '复制加入码' })

    const pollRegistration = intervals.mock.calls.find(([, delay]) => delay === 3000)?.[0]
    if (typeof pollRegistration !== 'function') throw new Error('未启动登记轮询')
    const initialReads = bridge.getS2Registration.mock.calls.length
    let finishSession!: (snapshot: Snapshot) => void
    bridge.getSnapshot.mockReturnValueOnce(new Promise((resolve) => { finishSession = resolve }))
    await act(async () => {
      fireEvent.click(copy)
      bridge.getS2Registration.mockRejectedValueOnce(new Error('Synthetic registration read failure'))
      pollRegistration()
      finishSession({ ...ready, account })
      await new Promise<void>((resolve) => setTimeout(resolve, 0))
      expect(bridge.getS2Registration).toHaveBeenCalledTimes(initialReads + 2)
      expect(copy.isConnected).toBe(true)
      expect(writeText).not.toHaveBeenCalled()
    })
    expect(dialog.queryByDisplayValue('fixture-code')).toBeNull()
    expect(dialog.getByRole('alert').textContent).toBe('登记状态已更新，请重试。')
  })

  it.each([
    '有效', '登记查询失败', '会话失去验证', '会话失去验证后恢复',
  ])('原生剪贴板请求失败后，后备复制重新核对加入码（%s）', async (status) => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'space-code', name: '空间码测试' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.createSpaceInvite.mockResolvedValue(ok({ code: 'fixture-code', expiresAt: '2099-01-01T00:00:00Z', maxUses: 1 }))
    let failWrite!: (error: Error) => void
    const pendingWrite = new Promise<void>((_resolve, reject) => { failWrite = reject })
    const write = vi.fn(async ([item]: { data: Record<string, Promise<Blob>> }[]) => {
      await item!.data['text/plain']
      return pendingWrite
    })
    vi.stubGlobal('ClipboardItem', class {
      constructor(readonly data: Record<string, Promise<Blob>>) {}
    })
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { write } })
    const fallbackCopy = vi.fn(() => true)
    Object.defineProperty(document, 'execCommand', { configurable: true, value: fallbackCopy })
    const intervals = vi.spyOn(window, 'setInterval')
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('生成加入码')
    const dialog = within(screen.getByRole('dialog', { name: '空间加入码' }))
    fireEvent.click(dialog.getByRole('button', { name: '生成加入码' }))
    const copy = await dialog.findByRole('button', { name: '复制加入码' })
    fireEvent.click(copy)
    await waitFor(() => expect(write).toHaveBeenCalledTimes(1))
    await write.mock.calls[0]![0][0]!.data['text/plain']

    if (status === '登记查询失败') {
      const pollRegistration = intervals.mock.calls.find(([, delay]) => delay === 3000)?.[0]
      if (typeof pollRegistration !== 'function') throw new Error('未启动登记轮询')
      await act(async () => {
        bridge.getS2Registration.mockRejectedValueOnce(new Error('Synthetic registration read failure'))
        pollRegistration()
      })
      expect(dialog.queryByDisplayValue('fixture-code')).toBeNull()
    }
    await act(async () => {
      if (status.startsWith('会话失去验证')) {
        const pollSession = intervals.mock.calls.find(([, delay]) => delay === 1000)?.[0]
        if (typeof pollSession !== 'function') throw new Error('未启动会话轮询')
        const initialReads = bridge.getSnapshot.mock.calls.length
        bridge.getSnapshot.mockResolvedValueOnce({ ...ready, account: { ...account, verificationState: 'unverified' } })
        pollSession()
        await new Promise<void>((resolve) => setTimeout(resolve, 0))
        if (status === '会话失去验证后恢复') {
          pollSession()
          await new Promise<void>((resolve) => setTimeout(resolve, 0))
        }
        expect(bridge.getSnapshot).toHaveBeenCalledTimes(initialReads + (status === '会话失去验证后恢复' ? 2 : 1))
        expect(copy.isConnected).toBe(true)
      }
      failWrite(new Error('Synthetic clipboard rejection'))
      await new Promise<void>((resolve) => setTimeout(resolve, 0))
    })
    if (status === '有效') {
      expect(fallbackCopy).toHaveBeenCalledExactlyOnceWith('copy')
      expect(dialog.getByText('已复制加入码。')).toBeTruthy()
    } else {
      expect(fallbackCopy).not.toHaveBeenCalled()
      expect(dialog.queryByText('已复制加入码。')).toBeNull()
      if (status.startsWith('会话失去验证')) {
        expect(screen.queryByRole('dialog', { name: '空间加入码' })).toBeNull()
      }
    }
  })

  it('开放服务后按来源显示审批，提交固定截止并仅撤销选中的授权', async () => {
    const bridge = mockS2Bridge()
    const space = { spaceId: 'my-space', name: '我的空间' }
    const service = { name: '本地服务', resourceRef: 'local', providerDeviceRef: 'this-device', sources: [] } as S2Service
    const source = { sourceId: 'local-source', resourceRef: 'local', kind: 'space_service', spaceId: space.spaceId } as const
    const pending = { grantId: 'pending-grant', resourceRef: 'local', sourceId: source.sourceId, visitorDeviceRef: 'visitor',
      state: 'pending' } as const
    const services: S2Service[] = []
    const grants: S2Grant[] = []
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.listServices.mockImplementation(async () => ok(services))
    bridge.listGrants.mockImplementation(async () => ok(grants))
    bridge.publishService.mockImplementation(async () => { services.push(service); return ok(service) })
    bridge.createSource.mockImplementation(async () => { service.sources = [source]; grants.push(pending); return ok(source) })
    bridge.approveGrant.mockImplementation(async (_, hardExp) => {
      const approved = { ...pending, state: 'approved', hardExp } as const
      grants[0] = approved
      return ok(approved)
    })
    bridge.revokeGrant.mockImplementation(async () => { grants[0] = { ...pending, state: 'revoked' }; return ok(null) })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: space.name }))
    click('空间信息')
    expect(await screen.findByText('暂无联机服务')).toBeTruthy()
    fireEvent.change(screen.getByLabelText('服务名称'), { target: { value: service.name } })
    fireEvent.change(screen.getByLabelText('本地目标'), { target: { value: '127.0.0.1:25565' } })
    click('开放服务')
    fireEvent.click(await screen.findByRole('button', { name: '共享到当前空间' }))
    expect(bridge.publishService).toHaveBeenCalledExactlyOnceWith({ name: service.name, localTarget: '127.0.0.1:25565' })
    expect(bridge.createSource).toHaveBeenCalledExactlyOnceWith(service.resourceRef, { kind: 'space_service', spaceId: space.spaceId })
    const deadline = await screen.findByLabelText('固定截止时间')
    fireEvent.change(deadline, { target: { value: '2000-01-01T00:00' } })
    click('批准申请')
    expect(screen.getByText('请选择将来的截止时间。')).toBeTruthy()
    expect(document.activeElement).toBe(deadline)
    expect(bridge.approveGrant).not.toHaveBeenCalled()
    const fixed = '2098-03-07T21:30'
    fireEvent.change(deadline, { target: { value: fixed } })
    click('批准申请')
    expect(await screen.findByText('已批准')).toBeTruthy()
    expect(bridge.approveGrant).toHaveBeenCalledExactlyOnceWith(pending.grantId, new Date(fixed).toISOString())
    expect(screen.queryByLabelText('固定截止时间')).toBeNull()
    click('撤销授权')
    expect(await screen.findByText('已撤销')).toBeTruthy()
    expect(bridge.revokeGrant).toHaveBeenCalledExactlyOnceWith(pending.grantId)
    expect(bridge.revokeSource).not.toHaveBeenCalled()
  })

  it('联机操作发现主密钥变更时收回旧状态，等待管理员确认后才允许重新登记', async () => {
    const bridge = mockS2Bridge()
    const frozen: S2Registration = { state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
      previousFingerprint: 'old-test-fingerprint', currentFingerprint: 'new-test-fingerprint' }
    const space = { name: '旧空间', spaceId: 'old' }
    bridge.listSpaces.mockResolvedValue(ok([space]))
    bridge.publishService.mockImplementation(async () => {
      bridge.getS2Registration.mockResolvedValue(ok(frozen))
      return { ok: false, reason: frozen.reason }
    })
    bridge.registerS2Device.mockResolvedValueOnce(ok(frozen)).mockImplementation(async () => {
      const registered = { state: 'registered', deviceRef: 'new-device' } as const
      bridge.getS2Registration.mockResolvedValue(ok(registered))
      bridge.listSpaces.mockResolvedValue(ok([]))
      return ok(registered)
    })
    render(<App bridge={bridge} />)
    await screen.findByRole('button', { name: space.name })
    click('空间信息')
    fireEvent.change(await screen.findByLabelText('服务名称'), { target: { value: '游戏' } })
    fireEvent.change(screen.getByLabelText('本地目标'), { target: { value: 'localhost:25565' } })
    click('开放服务')
    const banner = await screen.findByRole('region', { name: '联机账号冻结' })
    expect(screen.queryByRole('button', { name: space.name })).toBeNull()
    expect(screen.queryByRole('button', { name: '开放服务' })).toBeNull()
    fireEvent.click(within(banner).getByRole('button', { name: '查看冻结详情' }))
    const dialog = within(screen.getByRole('dialog', { name: '账号主密钥变更' }))
    await dialog.findByText('old-test-fingerprint')
    expect(dialog.getByText('new-test-fingerprint')).toBeTruthy()
    fireEvent.click(dialog.getByRole('button', { name: '重试登记' }))
    expect(await dialog.findByText('仍在等待管理员确认。')).toBeTruthy()
    expect(screen.queryByRole('button', { name: space.name })).toBeNull()
    bridge.getS2Registration.mockResolvedValue(ok({ state: 'unregistered' }))
    fireEvent.click(dialog.getByRole('button', { name: '重试登记' }))
    expect(await dialog.findByText('设备登记成功。')).toBeTruthy()
    expect(bridge.registerS2Device).toHaveBeenCalledTimes(2)
  })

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
      expect(screen.getByText('无法显示本次密钥。关闭后可在安全与设备中轮换。')).toBeTruthy()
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
    const label = state === 'revoked' ? '登录' : '请求设备验证'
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
    click('注销设备 旧电脑（B）')
    click('继续注销')
    fireEvent.input(screen.getByLabelText('Matrix 密码'), { target: { value: 'synthetic-password' } })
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
    const oldAction = screen.getByRole('button', { name: '注销设备 旧电脑（B）' })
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
    fireEvent.click(group.getByRole('button', { name: '注销设备 新电脑（C）' }))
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
    fireEvent.click(await screen.findByRole('button', { name: '注销设备 将注销的电脑（B）' }))
    click('继续注销')
    fireEvent.input(screen.getByLabelText('Matrix 密码'), { target: { value: 'synthetic-password' } })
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
      click('轮换恢复密钥')
    } else {
      fireEvent.click(await screen.findByRole('button', { name: '立即设置' }))
    }
    const button = within(screen.getByRole('dialog', { name: rotate ? '轮换恢复密钥' : '设置恢复密钥' }))
      .getByRole('button', { name: rotate ? '确认轮换' : '生成恢复密钥' })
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
    fireEvent.click(await screen.findByRole('button', { name: '请求设备验证' }))
    await screen.findByText('暂时无法发送请求。确认另一台设备在线后重试。')
    expect(screen.queryByText('internal fixture')).toBeNull()
    await act(async () => click('请求设备验证'))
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
    fireEvent.click(await screen.findByRole('button', { name: '使用恢复密钥' }))
    const key = screen.getByLabelText<HTMLInputElement>('恢复密钥')
    fireEvent.change(key, { target: { value: ' synthetic-input-key ' } })
    fireEvent.keyDown(key, { key: 'Enter', isComposing: true })
    expect(bridge.recoverWithKey).not.toHaveBeenCalled()
    await act(async () => fireEvent.keyDown(key, { key: 'Enter' }))
    expect(bridge.recoverWithKey).toHaveBeenCalledExactlyOnceWith('synthetic-input-key')
    expect(key.value).toBe('')
    expect(screen.getByText('无法用这把密钥恢复，请检查完整密钥后重试。')).toBeTruthy()
    click('取消')
    click('重置加密身份')
    expect(screen.queryByLabelText('Matrix 密码')).toBeNull()
    expect(screen.getByText(/以前的加密消息可能再也无法恢复/)).toBeTruthy()
    click('继续重置')
    const password = screen.getByLabelText<HTMLInputElement>('Matrix 密码')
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
    fireEvent.click(await screen.findByRole('button', { name: '使用恢复密钥' }))
    fireEvent.change(screen.getByLabelText('恢复密钥'), { target: { value: 'synthetic-single-recovery-key' } })
    await act(async () => click('验证恢复密钥'))
    expect(bridge.recoverWithKey).toHaveBeenCalledExactlyOnceWith('synthetic-single-recovery-key')
    expect(await screen.findByText('暂无会话')).toBeTruthy()
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('胶囊浮层独立于抽屉，支持消息、共享文件、未读私聊和成员状态', async () => {
    const { container } = render(<App bridge={mockBridge({ account, latencyMillis: 14 })} data={sample} />)
    await screen.findByRole('heading', { name: '大厅' })
    expect([...container.querySelectorAll('[data-capsule]')].map((node) => node.getAttribute('data-capsule')))
      .toEqual(['status', 'transfers', 'settings'])
    expect(screen.getByRole('list', { name: '聊天消息' }).textContent).toContain('今晚走山路')
    const statusTrigger = screen.getByRole('button', { name: '联机状态', description: '当前状态：服务已就绪' })
    fireEvent.click(statusTrigger)
    const status = screen.getByRole('dialog', { name: '联机状态' })
    expect(within(status).getByText('14 ms')).toBeTruthy()
    const toggle = within(status).getByRole('switch', { name: '允许游戏客户端联机' })
    fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-checked')).toBe('true')
    expect(screen.queryByRole('tab', { name: '联机服务' })).toBeNull()
    fireEvent.keyDown(toggle, { key: 'Escape' })
    expect(screen.queryByRole('dialog', { name: '联机状态' })).toBeNull()
    expect(document.activeElement).toBe(statusTrigger)
    click('传输任务')
    expect(within(screen.getByRole('dialog', { name: '传输任务' })).getByText('暂无传输任务')).toBeTruthy()
    click('空间信息')
    expect(screen.queryByRole('dialog', { name: '传输任务' })).toBeNull()
    expect(screen.getByRole('tab', { name: '联机服务', selected: true })).toBeTruthy()
    fireEvent.mouseDown(screen.getByRole('tab', { name: '文件' }), { button: 0 })
    expect(within(screen.getByRole('tabpanel', { name: '文件' })).getByText('路线.gpx')).toBeTruthy()
    fireEvent.mouseDown(screen.getByRole('tab', { name: '成员' }), { button: 0 })
    const panel = screen.getByRole('tabpanel', { name: '成员' })
    expect(within(panel).getAllByRole('listitem').map((item) => item.textContent)).toEqual(['阿川在线', '阿青离线'])
    expect(screen.getByRole('button', { name: '私聊', description: '有未读消息' })).toBeTruthy()
    click('私聊')
    expect(screen.getByRole('button', { name: '好友', description: '有未读消息' })).toBeTruthy()
    expect(screen.getByRole('heading', { name: '好友', level: 1 })).toBeTruthy()
    expect(screen.queryByRole('tab', { name: '成员' })).toBeNull()
    expect(screen.getByRole('tab', { name: '联机服务', selected: true })).toBeTruthy()
    click('收起会话栏')
    expect(screen.queryByRole('complementary', { name: '会话列表' })).toBeNull()
    click('展开会话栏')
    expect(screen.getByRole('complementary', { name: '会话列表' })).toBeTruthy()
  })

  it('窄窗抽屉使用原生模态，Esc 关闭并恢复触发焦点', async () => {
    const { container } = render(<App bridge={mockBridge({ account })} />)
    await screen.findByText('暂无会话')
    const trigger = screen.getByRole('button', { name: '空间信息' })
    trigger.focus()
    fireEvent.click(trigger)
    expect(screen.getByRole('complementary', { name: '空间信息' })).toBeTruthy()
    width = 960
    act(() => resize())
    const drawer = screen.getByRole<HTMLDialogElement>('dialog', { name: '空间信息' })
    expect(drawer.open).toBe(true)
    expect(container.querySelector('.workspace-primary')?.hasAttribute('inert')).toBe(true)
    expect(document.activeElement).toBe(within(drawer).getByRole('tab', { name: '联机服务' }))
    escapeDialog(drawer)
    await waitFor(() => expect(drawer.isConnected).toBe(false))
    expect(container.querySelector('.workspace-primary')?.hasAttribute('inert')).toBe(false)
    await waitFor(() => expect(document.activeElement).toBe(trigger))
  })

  it.each([
    [{ checking: true }, '正在连接 EverNet 服务。'],
    [{ service: 'degraded' }, '暂时无法连接服务，请检查网络后重试。'],
    [{ localCore: 'error' }, '本地安全组件暂不可用，请重试。'],
  ] as const)('异常状态 %j 显示横幅，允许复制和重试', async (state, description) => {
    const bridge = mockBridge({ ...state, account })
    render(<App bridge={bridge} />)
    await screen.findByRole('button', { name: '复制诊断' })
    expect(within(screen.getByRole('main')).getByText(description)).toBeTruthy()
    click('复制诊断')
    expect(await screen.findByText('已复制')).toBeTruthy()
    expect(JSON.parse(writeText.mock.calls[0][0])).toEqual({ connectionState: 'offline', checking: false, configuration: 'valid', localCore: 'healthy', service: 'degraded',
      rustVersion: '0.1.0', appVersion: '0.1.0-s0a', clientVersion: '0.1.0-s0a' })
    click('重试')
    expect(bridge.retry).toHaveBeenCalledTimes(1)
  })

  it('轮询更新服务配置标志，重试探测期间保留异常和焦点，恢复后焦点回标题栏', async () => {
    const bridge = mockBridge({ account })
    render(<App bridge={bridge} />)
    const titleControl = await screen.findByRole('button', { name: '空间信息' })
    const main = within(screen.getByRole('main'))
    titleControl.focus()
    const announcement = screen.getByRole('status')
    const message = '服务配置异常，请稍后重试'
    expect(announcement.textContent).toBe('')
    expect(main.queryByRole('button', { name: '重试' })).toBeNull()

    const invalid = { ...ready, account, service: 'error', serverConfigInvalid: true } as const
    bridge.getSnapshot.mockResolvedValue(invalid)
    await main.findByText(message, { exact: true }, { timeout: 2500 })
    expect(document.activeElement).toBe(titleControl)
    expect(announcement.textContent).toBe(message)
    expect(screen.getAllByRole('status').filter((region) => region.textContent?.includes(message))).toEqual([announcement])
    const onAnnouncement = vi.fn()
    const updates = new MutationObserver(onAnnouncement)
    updates.observe(announcement, { childList: true, characterData: true, subtree: true })
    const status = screen.getByRole('button', { name: '联机状态', description: '当前状态：服务配置异常' })
    fireEvent.click(status)
    const panel = screen.getByRole('dialog', { name: '联机状态' })
    expect(within(panel).getByText('服务配置异常', { exact: true })).toBeTruthy()
    fireEvent.click(within(panel).getByRole('button', { name: '关闭联机状态' }))
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(3), { timeout: 2500 })
    expect(main.getByText(message, { exact: true })).toBeTruthy()

    bridge.retry.mockResolvedValue({ ...invalid, checking: true })
    const retry = screen.getByRole('button', { name: '重试' })
    retry.focus()
    await act(async () => fireEvent.click(retry))
    expect(bridge.retry).toHaveBeenCalledTimes(1)
    expect(main.getByText(message, { exact: true })).toBeTruthy()
    expect(document.activeElement).toBe(retry)
    expect(announcement.textContent).toBe(message)
    updates.disconnect()
    expect(onAnnouncement).not.toHaveBeenCalled()

    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    await waitFor(() => expect(screen.queryByRole('button', { name: '重试' })).toBeNull(), { timeout: 2500 })
    expect(document.activeElement).toBe(titleControl)
    expect(screen.getByRole('status')).toBe(announcement)
    expect(announcement.textContent).toBe('')
  }, 8000)

  it('工作区本地配置非法时仍能复制诊断，隐藏重试', async () => {
    render(<App bridge={mockBridge({ account, configuration: 'invalid' })} />)
    expect(await screen.findByRole('button', { name: '复制诊断' })).toBeTruthy()
    expect(within(screen.getByRole('main')).getByText('服务配置异常，请联系维护人员。', { exact: true })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()
  })

  it('消息输入保护 IME 选词与换行，普通 Enter 留下本地草稿', async () => {
    render(<App bridge={mockBridge({ account })} data={sample} />)
    const input = await screen.findByRole<HTMLTextAreaElement>('textbox', { name: '消息' })
    fireEvent.change(input, { target: { value: '中文草稿' } })
    fireEvent.keyDown(input, { key: 'Enter', isComposing: true })
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229 })
    fireEvent.keyDown(input, { key: 'Enter', shiftKey: true })
    expect(screen.queryByText('消息功能尚未开放，草稿已保留。')).toBeNull()
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 13 })
    expect(screen.getByText('消息功能尚未开放，草稿已保留。')).toBeTruthy()
    expect(input.value).toBe('中文草稿')
  })

  it('可用快捷键筛选和跳转，空间表单只确认输入并告知后续可用', async () => {
    render(<App bridge={mockBridge({ account })} data={sample} />)
    await screen.findByRole('heading', { name: '大厅' })
    fireEvent.keyDown(document, { key: 'k', ctrlKey: true })
    const search = screen.getByRole('combobox', { name: '搜索会话' })
    fireEvent.keyDown(search, { key: 'ArrowDown' })
    expect(screen.getByRole('option', { selected: true }).textContent).toContain('分享')
    fireEvent.keyDown(search, { key: 'Enter', keyCode: 229 })
    expect(screen.getByRole('dialog', { name: '快速跳转' })).toBeTruthy()
    fireEvent.keyDown(search, { key: 'Enter', keyCode: 13 })
    expect(screen.getByRole('heading', { name: '分享', level: 1 })).toBeTruthy()
    click('创建或加入空间')
    click('创建空间')
    expect(screen.getByLabelText('空间名称').getAttribute('aria-invalid')).toBe('true')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '加入' }), { button: 0 })
    fireEvent.change(screen.getByLabelText('邀请码'), { target: { value: 'invite' } })
    click('加入空间')
    expect(screen.getByText('邀请码将在空间功能上线后可用。')).toBeTruthy()
  })

  it('设置四栏切换主题、查看安全状态、调整偏好，并确认退出回到登录页', async () => {
    const bridge = mockBridge({ account, clientVersion: '1.2.3' })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    click('设置')
    const dialog = screen.getByRole<HTMLDialogElement>('dialog', { name: '设置' })
    expect(dialog.open).toBe(true)
    const tabs = within(dialog).getByRole('tablist', { name: '设置分类' })
    expect(within(tabs).getAllByRole('tab').map((tab) => tab.textContent)).toEqual(['通用', '账号', '安全与设备', '联机与传输'])
    for (const value of ['1.2.3', '⌘K / Ctrl+K', '⌘. / Ctrl+.', 'Enter', 'Shift+Enter']) {
      expect(within(dialog).getByText(value)).toBeTruthy()
    }
    fireEvent.change(within(dialog).getByLabelText('主题'), { target: { value: 'light' } })
    expect(document.documentElement.dataset.theme).toBe('light')
    fireEvent.mouseDown(within(tabs).getByRole('tab', { name: '安全与设备' }), { button: 0 })
    expect(within(dialog).getByText('备份未启用')).toBeTruthy()
    expect(await within(dialog).findByText('暂无设备。')).toBeTruthy()
    fireEvent.mouseDown(within(tabs).getByRole('tab', { name: '联机与传输' }), { button: 0 })
    const toggle = within(dialog).getByRole('switch', { name: '允许游戏客户端联机' })
    fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-checked')).toBe('true')
    expect(within(dialog).getByText('~/Downloads/EverNet')).toBeTruthy()
    expect(within(dialog).getByText('文件传输功能将于后续版本开放')).toBeTruthy()
    expect(within(dialog).queryByText(/诊断|服务器地址|127\.0\.0\.1/)).toBeNull()
    fireEvent.mouseDown(within(tabs).getByRole('tab', { name: '账号' }), { button: 0 })
    expect(within(dialog).getByText('小明')).toBeTruthy()
    const logout = within(dialog).getByRole('button', { name: '退出登录' })
    logout.focus()
    fireEvent.click(logout, { detail: 0 })
    expect(document.activeElement).toBe(within(dialog).getByRole('button', { name: '取消' }))
    fireEvent.click(document.activeElement!, { detail: 0 })
    expect(document.activeElement).toBe(within(dialog).getByRole('button', { name: '退出登录' }))
    click('退出登录')
    expect(bridge.signOut).not.toHaveBeenCalled()
    click('确认退出')
    expect(await screen.findByRole('button', { name: '登录' })).toBeTruthy()
    expect(bridge.signOut).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('退出后忽略先发出的已验证账号快照', async () => {
    const bridge = mockBridge({ account })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    let resolveOld!: (snapshot: Snapshot) => void
    bridge.getSnapshot.mockReturnValueOnce(new Promise((resolve) => { resolveOld = resolve }))
    await waitFor(() => expect(bridge.getSnapshot).toHaveBeenCalledTimes(2), { timeout: 2200 })
    click('设置')
    fireEvent.mouseDown(screen.getByRole('tab', { name: '账号' }), { button: 0 })
    click('退出登录')
    click('确认退出')
    await screen.findByRole('heading', { name: '欢迎使用 EverNet' })
    await act(async () => resolveOld({ ...ready, account }))
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(screen.getByRole('heading', { name: '欢迎使用 EverNet' })).toBeTruthy()
  })
})

it('传输浮层展示进行中、暂停和已完成任务，支持两步取消及撤销', async () => {
  const data: WorkspaceData = { ...sample, transfers: [
    { id: 'a', name: '山地地图', status: 'active', progress: 42 },
    { id: 'b', name: '营地照片', status: 'paused', progress: 20 },
    { id: 'c', name: '徒步视频', status: 'completed', progress: 100 },
  ] }
  render(<App bridge={mockBridge({ account })} data={data} />)
  await screen.findByRole('heading', { name: '大厅' })
  click('传输任务')
  const panel = screen.getByRole('dialog', { name: '传输任务' })
  const [active, paused, complete] = within(panel).getAllByRole('listitem').map((row) => within(row))
  expect(active.getByRole<HTMLProgressElement>('progressbar', { name: '山地地图' }).value).toBe(42)
  expect(paused.getByText('已暂停')).toBeTruthy()
  expect(complete.getByText('已完成')).toBeTruthy()
  expect(complete.queryByRole('button')).toBeNull()
  fireEvent.click(active.getByRole('button', { name: '暂停' }))
  expect(active.getByText('已暂停')).toBeTruthy()
  fireEvent.click(active.getByRole('button', { name: '继续' }))
  expect(active.getByText('下载中')).toBeTruthy()
  fireEvent.click(active.getByRole('button', { name: '取消' }))
  expect(active.getByRole('progressbar')).toBeTruthy()
  const keep = active.getByRole('button', { name: '保留' })
  await waitFor(() => expect(document.activeElement).toBe(keep))
  fireEvent.click(keep)
  expect(active.queryByRole('button', { name: '确认取消' })).toBeNull()
  fireEvent.click(active.getByRole('button', { name: '取消' }))
  fireEvent.click(active.getByRole('button', { name: '确认取消' }))
  expect(active.queryByRole('progressbar')).toBeNull()
  fireEvent.click(active.getByRole('button', { name: '撤销取消' }))
  expect(active.getByRole<HTMLProgressElement>('progressbar').value).toBe(42)
})

it.each(['重试', '复制诊断'] as const)('连接恢复后把 %s 的焦点还给标题栏', async (action) => {
  const bridge = mockBridge({ account, service: 'degraded' })
  render(<App bridge={bridge} />)
  const button = await screen.findByRole('button', { name: action })
  button.focus()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account })
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: '空间信息' })), { timeout: 2500 })
  expect(screen.queryByRole('button', { name: action })).toBeNull()
})

it('320px 默认收起会话栏，可打开并用 Escape 恢复标题栏焦点', async () => {
  width = 320
  render(<App bridge={mockBridge({ account })} data={sample} />)
  const trigger = await screen.findByRole('button', { name: '展开会话栏' })
  expect(screen.queryByRole('complementary', { name: '会话列表' })).toBeNull()
  click('展开会话栏')
  const sidebar = screen.getByRole('complementary', { name: '会话列表' })
  expect(document.activeElement).toBe(within(sidebar).getByRole('button', { name: '收起会话栏' }))
  expect(screen.getByRole('main').hasAttribute('inert')).toBe(true)
  const room = within(sidebar).getByRole('button', { name: '大厅' })
  room.focus()
  fireEvent.keyDown(room, { key: 'Escape' })
  expect(screen.queryByRole('complementary', { name: '会话列表' })).toBeNull()
  expect(screen.getByRole('main').hasAttribute('inert')).toBe(false)
  await waitFor(() => expect(document.activeElement).toBe(trigger))
})
