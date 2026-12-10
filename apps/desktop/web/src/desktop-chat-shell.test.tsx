// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Account, BootstrapBridge, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import { App } from './app'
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
  } satisfies BootstrapBridge
}

function click(name: string) {
  fireEvent.click(screen.getByRole('button', { name }))
}

let width: number
let resize: () => void
let writeText: ReturnType<typeof vi.fn>
const overrides: [object, PropertyKey][] = [
  [HTMLElement.prototype, 'scrollIntoView'],
  [HTMLDialogElement.prototype, 'showModal'],
  [HTMLDialogElement.prototype, 'close'],
  [navigator, 'clipboard'],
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
    expect(bridge.signIn).toHaveBeenCalledExactlyOnceWith('小明', 'local-password')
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
    expect(bridge.signUp).toHaveBeenCalledExactlyOnceWith('local-user', 'local-password', displayName.trim() || 'local-user')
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
    expect(bridge.signUpWithToken).toHaveBeenCalledExactlyOnceWith('user', 'fixture-password', 'user', 'fixture-join-token')
    expect(bridge.signUp).not.toHaveBeenCalled()
    expect(password.value).toBe('')
    expect(token.value).toBe('')
    expect(JSON.stringify(localStorage)).not.toMatch(/fixture-password|fixture-join-token/)
    expect(screen.queryByRole('navigation')).toBeNull()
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
    bridge.retry.mockResolvedValue({ ...ready, serverConfigInvalid: false })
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
    if (action === '登录') expect(bridge.signIn).toHaveBeenCalledExactlyOnceWith('user', 'password')
    else expect(bridge.signUp).toHaveBeenCalledExactlyOnceWith('user', 'password', 'user')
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

  it('设置三分类切换主题、调整偏好，并确认退出回到登录页', async () => {
    const bridge = mockBridge({ account, clientVersion: '1.2.3' })
    render(<App bridge={bridge} />)
    await screen.findByText('暂无会话')
    click('设置')
    const dialog = screen.getByRole<HTMLDialogElement>('dialog', { name: '设置' })
    expect(dialog.open).toBe(true)
    const tabs = within(dialog).getByRole('tablist', { name: '设置分类' })
    expect(within(tabs).getAllByRole('tab').map((tab) => tab.textContent)).toEqual(['通用', '账号', '联机与传输'])
    for (const value of ['1.2.3', '⌘K / Ctrl+K', '⌘. / Ctrl+.', 'Enter', 'Shift+Enter']) {
      expect(within(dialog).getByText(value)).toBeTruthy()
    }
    fireEvent.change(within(dialog).getByLabelText('主题'), { target: { value: 'light' } })
    expect(document.documentElement.dataset.theme).toBe('light')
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
