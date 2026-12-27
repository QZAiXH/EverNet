// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { S2Grant, S2NetworkStatus, S2Registration, S2Service, Snapshot } from '@evernet/shared-ts'
import { plainCopy } from './desktop-contract.test-helpers'
import { App } from './app'
import { account, click, mockBridge, mockS2Bridge, ok, pendingS3, ready, writeText } from './desktop-chat-shell.test-helpers'

describe('聊天工作区', () => {
  it('系统组网取消后显示通俗提示，详情默认折叠，重试恢复开关焦点', async () => {
    const bridge = mockS2Bridge()
    bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
    const on = { state: 'on', dns: true, addresses: {} } as const
    bridge.setSystemMesh.mockResolvedValueOnce(ok({ state: 'failed', detail: 'mesh_cancelled', dns: false, addresses: {} }))
      .mockImplementationOnce(async () => {
        bridge.getSystemMesh.mockResolvedValue(ok(on))
        return ok(on)
      })
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '联机状态', description: '当前状态：联机运行中' }))
    const panel = screen.getByRole('dialog', { name: '联机状态' })
    const toggle = within(panel).getByRole('switch', { name: '系统组网' })
    fireEvent.click(toggle)
    await within(panel).findByText('未开启系统组网，聊天和文件仍可正常使用')
    const details = within(panel).getByText('查看详情').closest('details')!
    expect(details.open).toBe(false)
    expect(details.textContent).toContain('mesh_cancelled')
    plainCopy()
    fireEvent.click(within(panel).getByRole('button', { name: '重试' }))
    await waitFor(() => expect(toggle.getAttribute('aria-checked')).toBe('true'))
    expect(document.activeElement).toBe(toggle)
    expect(bridge.setSystemMesh).toHaveBeenCalledWith({ session_generation: 42, enabled: true })
  })

  describe('服务撤权提示', () => {
    const notice = '访问权限已失效，如需继续请重新申请'
    const source = { kind: 'direct_share', visitorDeviceRef: 'this-device', sourceId: 'game', resourceRef: 'service' } as const
    const service = { name: '游戏', providerDeviceRef: 'other', resourceRef: 'service', sources: [source] }
    const grant = { state: 'approved', visitorDeviceRef: 'this-device', grantId: 'current', sourceId: 'game',
      resourceRef: 'service', hardExp: '2099-01-01T00:00:00Z' } as const
    const expired = { ...grant, grantId: 'old', state: 'expired', hardExp: '2020-01-01T00:00:00Z' } as const
    const revoked = { ...grant, state: 'revoked' } as const

    async function open(grants: S2Grant[]) {
      const bridge = mockS2Bridge()
      bridge.listGrants.mockResolvedValue(ok(grants))
      bridge.listServices.mockResolvedValue(ok([service]))
      render(<App bridge={bridge} />)
      fireEvent.click(await screen.findByRole('button', { name: '空间信息' }))
      return bridge
    }

    it('首次读取已撤销授权仅提示一次，重新批准后清除历史提示', async () => {
      const bridge = await open([revoked, expired])
      await screen.findByText('已撤销')
      const region = (await screen.findByText(notice)).closest('[role=status]')!
      expect(region.querySelector('svg[aria-hidden=true]')).toBeTruthy()
      bridge.listGrants.mockResolvedValue(ok([revoked, expired, { ...grant, grantId: 'replacement' }]))
      click('刷新')
      await screen.findByText('已批准')
      expect(screen.queryByText(notice)).toBeNull()
      expect(region.isConnected).toBe(true)
      expect(region.textContent).toBe('')
    })

    it('重新打开抽屉显示已撤销授权，设备切换后清除提示', async () => {
      const bridge = await open([expired, grant])
      await screen.findByText('已批准')
      click('关闭抽屉')
      bridge.listGrants.mockResolvedValue(ok([revoked, expired]))
      click('空间信息')
      await screen.findByText('已撤销')
      expect(screen.getAllByText(notice)).toHaveLength(1)
      bridge.getS2Registration.mockResolvedValue(ok({ state: 'registered', deviceRef: 'other-device' }))
      click('刷新')
      await screen.findByText('暂无联机服务')
      expect(screen.queryByText(notice)).toBeNull()
    })

    it.each(['授权', '来源'])('抽屉关闭期间%s消失，旧授权过期不掩盖撤权', async (loss) => {
      const bridge = await open([expired, grant])
      await screen.findByText('已批准')
      if (loss === '授权') bridge.listGrants.mockResolvedValue(ok([expired]))
      else bridge.listServices.mockResolvedValue(ok([]))
      click('关闭抽屉')
      expect(screen.queryByRole('region', { name: '联机服务操作' })).toBeNull()
      click('空间信息')
      if (loss === '来源') await screen.findByText('暂无联机服务')
      else await screen.findByRole('button', { name: '申请访问' })
      expect(screen.getAllByText(notice)).toHaveLength(1)
    })

    it('忽略其他设备和历史撤销，当前授权正常过期不提示撤权', async () => {
      const history = [{ ...revoked, grantId: 'sibling', visitorDeviceRef: 'other' }, { ...revoked, grantId: 'past' }]
      const bridge = await open([...history, grant])
      await screen.findByText('已批准')
      expect(screen.queryByText(notice)).toBeNull()
      bridge.listGrants.mockResolvedValue(ok([...history, { ...grant, state: 'expired' }]))
      click('刷新')
      await screen.findByText('已过期')
      expect(screen.queryByText(notice)).toBeNull()
    })
  })

  it('系统组网仅显示当前设备有效地址，域名不可用时保留虚拟 IP 和本地连接', async () => {
    const bridge = mockS2Bridge()
    bridge.getSnapshot.mockResolvedValue({ ...ready, account, sessionGeneration: 42 })
    const source = { kind: 'direct_share', visitorDeviceRef: 'this-device', sourceId: 'game', resourceRef: 'service' } as const
    const access = { protocol: 'TCP+UDP' as const, ports: [25565, 25566] }
    const grant = { state: 'approved', visitorDeviceRef: 'this-device', grantId: 'grant', sourceId: 'game',
      resourceRef: 'service', hardExp: '2099-01-01T00:00:00Z', access } as const
    bridge.listGrants.mockResolvedValue(ok([grant]))
    bridge.listServices.mockResolvedValue(ok([{ name: '游戏', providerDeviceRef: 'other', resourceRef: 'service', sources: [source], access }]))
    const address = { sourceId: 'game', ip: '100.118.2.8', hostname: 'svc-game.evernet.internal', hardExp: grant.hardExp, access }
    const on = { state: 'on', dns: true, addresses: { grant: address } } as const
    bridge.getSystemMesh.mockResolvedValue(ok(on))
    render(<App bridge={bridge} />)
    fireEvent.click(await screen.findByRole('button', { name: '空间信息' }))
    const hostname = await screen.findByRole('button', { name: /复制域名/ })
    bridge.getSystemMesh.mockRejectedValueOnce(new Error('mesh_read_failure'))
    fireEvent.click(hostname)
    await screen.findByText('暂时无法读取系统组网状态，请稍后重试。')
    bridge.getSystemMesh.mockResolvedValueOnce(ok({ ...on, addresses: {} }))
    fireEvent.click(hostname)
    await screen.findByText('连接地址已更新，请刷新后重试。')
    bridge.getSystemMesh.mockResolvedValueOnce(ok({ ...on, dns: false }))
    fireEvent.click(hostname)
    await screen.findByText('本地域名暂不可用，请复制虚拟 IP 或稍后重试。')
    expect(writeText).not.toHaveBeenCalled()
    expect(screen.queryByText('访问权限已失效，如需继续请重新申请')).toBeNull()
    expect(hostname.getAttribute('aria-label')).toContain(address.hostname)
    expect(screen.getByRole('textbox', { name: '端口列表', description: /用逗号分隔/ })).toBeTruthy()
    fireEvent.click(hostname)
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(address.hostname))
    expect(screen.getByRole('button', { name: '连接服务' })).toBeTruthy()
    bridge.getSystemMesh.mockResolvedValue(ok({ ...on, dns: false }))
    click('刷新')
    await within(screen.getByRole('region', { name: '联机服务操作' })).findByText('本地域名暂不可用，可直接复制虚拟 IP 访问')
    expect(screen.queryByRole('button', { name: /复制域名/ })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '复制虚拟 IP ' + address.ip }))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(address.ip))
    const drawer = within(screen.getByRole('region', { name: '联机服务操作' }))
    bridge.getSystemMesh.mockRejectedValue(new Error('mesh_read_failure'))
    click('刷新')
    const unavailable = await drawer.findByText('暂时无法读取系统组网状态，正在自动重试。')
    expect(unavailable.closest('[role=status]')?.querySelector('svg[aria-hidden=true]')).toBeTruthy()
    expect(drawer.getByRole('switch', { name: '系统组网' }).getAttribute('aria-checked')).toBe('true')
    expect(drawer.queryByText(address.ip)).toBeNull()
    bridge.getSystemMesh.mockResolvedValue(ok(on))
    click('刷新')
    await drawer.findByText(address.ip)
    const pending = pendingS3<Awaited<ReturnType<typeof bridge.getSystemMesh>>>()
    bridge.getSystemMesh.mockReturnValueOnce(pending.promise)
    const reads = bridge.getSystemMesh.mock.calls.length
    fireEvent.click(drawer.getByRole('button', { name: /复制域名/ }))
    await waitFor(() => expect(bridge.getSystemMesh.mock.calls.length).toBeGreaterThan(reads))
    bridge.listGrants.mockResolvedValue(ok([]))
    bridge.listServices.mockResolvedValue(ok([]))
    bridge.getSystemMesh.mockResolvedValue(ok({ ...on, addresses: {} }))
    click('刷新')
    await drawer.findByText('暂无联机服务')
    const loss = '访问权限已失效，如需继续请重新申请'
    await screen.findByText(loss)
    await act(async () => pending.finish(ok(on)))
    await drawer.findByText('连接地址已更新，请刷新后重试。')
    expect(writeText).toHaveBeenCalledTimes(2)
    expect(screen.getAllByText(loss)).toHaveLength(1)
    expect(screen.queryByText(address.ip)).toBeNull()
    bridge.listGrants.mockResolvedValue(ok([{ ...grant, grantId: 'replacement' }]))
    click('刷新')
    await waitFor(() => expect(screen.queryByText(loss)).toBeNull())
    bridge.getSystemMesh.mockResolvedValue({ ok: false, reason: 'stale_session' })
    click('刷新')
    await waitFor(() => expect(drawer.getByRole('switch', { name: '系统组网' }).getAttribute('aria-checked')).toBe('false'))

  })

  it('原生联机浮层的打开事件晚到时保留开关焦点', async () => {
    // jsdom lacks native popovers. Deliver the opening toggle after focus moves inside.
    Object.defineProperty(HTMLElement.prototype, 'showPopover', { configurable: true, value: vi.fn() })
    render(<App bridge={mockBridge({ account })} />)
    const trigger = await screen.findByRole('button', { name: '联机状态' })
    const panel = document.getElementById(trigger.getAttribute('aria-controls')!)!
    panel.style.display = 'block'
    const toggle = within(panel).getByRole('switch', { name: '系统组网' })
    const matches = panel.matches.bind(panel)
    vi.spyOn(panel, 'matches').mockImplementation((selector) => selector === ':popover-open' || matches(selector))
    toggle.focus()
    fireEvent(panel, new Event('toggle'))
    expect(trigger.getAttribute('aria-expanded')).toBe('true')
    expect(document.activeElement).toBe(toggle)
  })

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
    expect(panel.getByText('本地连接')).toBeTruthy()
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
    fireEvent.change(screen.getByLabelText('协议'), { target: { value: 'TCP+UDP' } })
    fireEvent.change(screen.getByLabelText('端口列表'), { target: { value: '25565,25566' } })
    click('开放服务')
    fireEvent.click(await screen.findByRole('button', { name: '共享到当前空间' }))
    expect(bridge.publishService).toHaveBeenCalledExactlyOnceWith({ name: service.name, localTarget: '127.0.0.1:25565', access: { protocol: 'TCP+UDP', ports: [25565, 25566] } })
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
    fireEvent.change(screen.getByLabelText('本地目标'), { target: { value: '127.0.0.1:25565' } })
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
})
