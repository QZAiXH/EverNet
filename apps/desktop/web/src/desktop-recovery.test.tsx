// @vitest-environment jsdom
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import { expectFormError, plainCopy } from './desktop-contract.test-helpers'
import { App } from './app'
import { account, click, mockBridge, mockS2Bridge, ok, pendingS3, ready, writeText } from './desktop-chat-shell.test-helpers'

it('表单错误守卫拒绝可聚焦播报、单字段误标和焦点跳转', () => {
  render(<form><input /><span role="alert">请稍后再试</span><button>提交</button></form>)
  const alert = screen.getByRole('alert')
  const submit = screen.getByRole('button')
  const field = screen.getByRole('textbox')
  submit.focus()
  const check = () => expectFormError(alert, submit)
  check()
  alert.tabIndex = -1
  expect(check).toThrow(/tabindex/)
  alert.removeAttribute('tabindex')
  field.setAttribute('aria-invalid', 'true')
  expect(check).toThrow(/aria-invalid/)
  field.removeAttribute('aria-invalid')
  field.focus()
  expect(check).toThrow(/focus/)
})

it.each([false, true])('登录找回按用户选择退出其他设备 %s', async (optIn) => {
  const bridge = mockBridge({ homeserver: { ...ready.homeserver, accountRecoveryGuidance: '请联系值班管理员。' } })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记登录密码' }))
  expect(screen.getByText('请联系值班管理员。')).toBeTruthy()
  expect(screen.getByText('重设登录密码不会恢复聊天历史和加密身份。')).toBeTruthy()
  const id = screen.getByLabelText('完整账号')
  expect(document.activeElement).toBe(id)
  fireEvent.input(id, { target: { value: account.mxid } })
  const choice = screen.getByLabelText<HTMLInputElement>('同时退出其他设备（如怀疑密码泄露）')
  expect(choice.checked).toBe(false)
  if (optIn) fireEvent.click(choice)
  const token = screen.getByLabelText<HTMLInputElement>('登录恢复口令')
  const password = screen.getByLabelText<HTMLInputElement>('新登录密码')
  fireEvent.input(token, { target: { value: 'one-time' } })
  fireEvent.input(password, { target: { value: 'weak' } })
  click('重设登录密码')
  expect(document.activeElement).toBe(password)
  expect(bridge.resetLoginPassword).not.toHaveBeenCalled()
  fireEvent.input(token, { target: { value: 'one-time' } })
  expect(password.getAttribute('aria-invalid')).toBe('true')
  fireEvent.input(password, { target: { value: 'new-password1' } })
  expect(password.getAttribute('aria-invalid')).not.toBe('true')
  await act(async () => fireEvent.keyDown(password, { key: 'Enter' }))
  expect(bridge.resetLoginPassword).toHaveBeenCalledExactlyOnceWith(account.mxid, 'one-time', 'new-password1', optIn)
  expect([token.value, password.value]).toEqual(['', ''])
  expect(screen.getByText('登录密码已重设，请用新密码登录。')).toBeTruthy()
  expect(document.activeElement).toBe(screen.getByRole('button', { name: '返回登录' }))
  plainCopy()
})

const rejectedToken = '账号或口令有误，口令也可能已过期或使用过。请核对后重试或联系管理员重新获取。'
const uncertainReset = '暂时无法确认密码是否已重设。请尝试用新密码登录或联系管理员。'
const invalidToken = new Error('登录恢复口令无效，请核对账号和口令或联系管理员重新获取')

it.each([true, false])('重设密码等待时移至关闭按钮，完成后保留焦点 %s', async (success) => {
  const bridge = mockBridge()
  const delayed = pendingS3<void>()
  bridge.resetLoginPassword.mockImplementationOnce(async () => {
    await delayed.promise
    if (!success) throw invalidToken
  })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记登录密码' }))
  fireEvent.input(screen.getByLabelText('完整账号'), { target: { value: account.mxid } })
  fireEvent.input(screen.getByLabelText('登录恢复口令'), { target: { value: 'fixture' } })
  fireEvent.input(screen.getByLabelText('新登录密码'), { target: { value: 'new-password1' } })
  click('重设登录密码')
  const close = screen.getByRole('button', { name: '关闭忘记登录密码' })
  expect(screen.getByRole('button', { name: '正在重设密码…' }).querySelector('svg[aria-hidden="true"]')).toBeTruthy()
  close.focus()
  await act(async () => delayed.finish())
  expect(screen.getByText(success ? '登录密码已重设，请用新密码登录。' : rejectedToken)).toBeTruthy()
  expect(document.activeElement).toBe(close)
})

async function submitRejectedReset(reason: string, error: unknown) {
  const bridge = mockBridge()
  bridge.resetLoginPassword.mockRejectedValue(error)
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记登录密码' }))
  const token = screen.getByLabelText<HTMLInputElement>('登录恢复口令')
  const password = screen.getByLabelText<HTMLInputElement>('新登录密码')
  const id = screen.getByLabelText('完整账号')
  fireEvent.input(id, { target: { value: reason === '错账号' ? '@other:example.org' : account.mxid } })
  fireEvent.input(token, { target: { value: reason } })
  fireEvent.input(password, { target: { value: 'new-password1' } })
  const submit = screen.getByRole('button', { name: '重设登录密码' })
  submit.focus()
  await act(async () => fireEvent.click(submit))
  expect([token.value, password.value]).toEqual(['', ''])
  plainCopy()
  return { token, password, submit }
}

it.each([
  ['错口令', invalidToken],
  ['过期', invalidToken],
  ['重放', invalidToken],
  ['错账号', invalidToken],
  ['明确拒绝', { reason: 'REASON_LOGIN_RECOVERY_INVALID' }],
] as const)('%s 时定位登录恢复口令并在字段下展示详情', async (reason, error) => {
  const { token, password } = await submitRejectedReset(reason, error)
  expect(document.activeElement).toBe(token)
  expect(token.getAttribute('aria-invalid')).toBe('true')
  const alert = screen.getByText(rejectedToken)
  expect(alert.getAttribute('role')).toBe('alert')
  expect(token.getAttribute('aria-describedby')).toBe(alert.id)
  const detail = screen.getByText('REASON_LOGIN_RECOVERY_INVALID').closest('details')
  expect(detail?.open).toBe(false)
  expect(token.parentElement?.nextElementSibling).toBe(detail)
  expect(screen.queryByText(uncertainReset)).toBeNull()
  fireEvent.input(password, { target: { value: 'unused' } })
  expect(alert.textContent).toBe(rejectedToken)
  fireEvent.input(token, { target: { value: 'unused' } })
  expect(token.getAttribute('aria-invalid')).toBe('false')
  expect(alert.textContent).toBe('')
  expect(detail?.isConnected).toBe(false)
  click('返回登录')
  expect([token.value, password.value]).toEqual(['', ''])
})

it.each([
  ['响应丢失', new Error('无法确认密码是否已重设，请尝试登录或联系管理员'), uncertainReset, 'LOGIN_RESET_UNCONFIRMED'],
  ['未知失败', new Error('REASON_PRIVATE_DATA'), uncertainReset, 'LOGIN_RESET_UNCONFIRMED'],
  ['服务不可用', new Error('REASON_UNAVAILABLE'), uncertainReset, 'REASON_UNAVAILABLE'],
  ['请求无效', new Error('REASON_INVALID_REQUEST'), '重设信息不符合要求。请核对账号和新密码后重试。', 'REASON_INVALID_REQUEST'],
  ['操作频繁', new Error('REASON_RATE_LIMITED'), '重设次数过多，请稍后再试。', 'REASON_RATE_LIMITED'],
] as const)('%s 时在表单底部播报并保留提交焦点', async (reason, error, expected, protocolCode) => {
  const { token, submit } = await submitRejectedReset(reason, error)
  expect(token.hasAttribute('aria-describedby')).toBe(false)
  expect(screen.queryByText(rejectedToken)).toBeNull()
  const alert = screen.getByText(expected)
  expectFormError(alert, submit)
  const detail = screen.getByText(protocolCode).closest('details')
  expect(detail?.open).toBe(false)
  expect(alert.nextElementSibling).toBe(detail)
  expect(detail?.nextElementSibling).toBe(submit)
})

it.each(['完整账号', '登录恢复口令', '新登录密码', '同时退出其他设备'])('编辑%s 清空表单播报和展开的详情', async label => {
  await submitRejectedReset('操作频繁', new Error('REASON_RATE_LIMITED'))
  const alert = screen.getByText('重设次数过多，请稍后再试。')
  const detail = screen.getByText('REASON_RATE_LIMITED').closest('details')
  fireEvent.click(screen.getByText('查看详情'))
  expect(detail?.open).toBe(true)
  if (label === '同时退出其他设备') fireEvent.click(screen.getByRole('checkbox', { name: /同时退出其他设备/ }))
  else fireEvent.input(screen.getByLabelText(label), { target: { value: 'edited' } })
  expect(alert.isConnected).toBe(true)
  expect(alert.textContent).toBe('')
  expect(detail?.isConnected).toBe(false)
})

it('新设备优先验证或恢复，确认重置后可复制新旧指纹', async () => {
  const bridge = mockS2Bridge()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: { ...account, verificationState: 'unverified' } })
  bridge.resetCryptoIdentity.mockImplementation(async () => {
    bridge.getSnapshot.mockResolvedValue({ ...ready, account })
    bridge.getS2Registration.mockResolvedValue(ok({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
      previousFingerprint: 'previous', currentFingerprint: 'current' } as const))
    return account
  })
  render(<App bridge={bridge} />)
  await screen.findByRole('button', { name: '用另一台已验证设备验证' })
  expect(screen.getByRole('button', { name: '用恢复密钥恢复聊天记录' })).toBeTruthy()
  expect(screen.getByText(/新设备需重新申请私有文件和联机授权/)).toBeTruthy()
  click('忘记全部密钥并重置身份')
  expect(document.activeElement).toBe(screen.getByRole('button', { name: '取消' }))
  expect(screen.getByText(/联机和文件访问将暂时冻结/)).toBeTruthy()
  plainCopy()
  click('继续重置')
  fireEvent.input(screen.getByLabelText('登录密码'), { target: { value: 'synthetic' } })
  await act(async () => click('确认重置加密身份'))
  await screen.findByText('安全身份已重置，请联系管理员确认后再恢复联机和文件访问。')
  click('查看冻结详情')
  await act(async () => click('复制新旧指纹'))
  expect(writeText).toHaveBeenCalledExactlyOnceWith('旧指纹：previous\n新指纹：current')
  plainCopy()
})

const lost = { deviceId: 'B', displayName: '旧电脑', verified: true, isCurrent: false, lastSeenTs: null }
const managed = { ...account, homeserverUrl: ready.homeserver.defaultUrl }

async function openSecurity(bridge: ReturnType<typeof mockBridge>) {
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '设置' }))
  fireEvent.mouseDown(screen.getByRole('tab', { name: '安全与设备' }), { button: 0 })
  return within(screen.getByRole('region', { name: '设备' }))
}

const passwordChallenge = '聊天服务器要求重新验证，请输入密码完成注销'

it('遗失设备先撤销权限，收到聊天服务器的验证请求后重新收集密码', async () => {
  const bridge = mockBridge({ account: managed })
  bridge.listDevices.mockResolvedValue([lost])
  bridge.deleteDevice.mockImplementationOnce(async () => {
    bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed, pendingMatrixSignOuts: ['B'] })
    bridge.listDevices.mockResolvedValue([])
    throw new Error('业务权限已撤销，聊天会话尚未确认注销，请重试')
  })
  bridge.retryDeviceSignOut.mockRejectedValueOnce(new Error(passwordChallenge))
  bridge.deleteDevice.mockImplementationOnce(async () => {
    bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed })
    return []
  })
  const group = await openSecurity(bridge)
  fireEvent.click(await group.findByRole('button', { name: '注销遗失设备 旧电脑（B）' }))
  expect(screen.getByText(/将注销设备/).querySelector('span[translate="no"]')?.textContent).toBe('B')
  click('继续注销')
  const input = screen.getByLabelText<HTMLInputElement>('登录密码')
  fireEvent.input(input, { target: { value: 'first' } })
  await act(async () => click('确认注销设备'))
  expect(input.value).toBe('')
  expect(group.getByText(/已撤销联机和文件权限，聊天会话仍需注销/).querySelector('[translate="no"]')?.textContent).toBe('B')
  expect(screen.queryByLabelText('登录密码')).toBeNull()
  plainCopy()
  await act(async () => click('重试注销聊天会话 B'))
  expect(screen.getByText('DEVICE_PASSWORD_REQUIRED').closest('details')?.open).toBe(false)
  expect(bridge.retryDeviceSignOut).toHaveBeenCalledExactlyOnceWith('B')
  expect(bridge.deleteDevice).toHaveBeenCalledTimes(1)
  const challenge = screen.getByLabelText<HTMLInputElement>('登录密码')
  expect(screen.getByText(/请再次输入登录密码完成注销/).querySelector('[translate="no"]')?.textContent).toBe('B')
  expect(document.activeElement).toBe(challenge)
  expect(challenge.value).toBe('')
  fireEvent.input(challenge, { target: { value: 'second' } })
  await act(async () => click('确认注销设备'))
  expect(bridge.deleteDevice).toHaveBeenLastCalledWith('B', 'second')
  expect(group.getByText('设备已注销。')).toBeTruthy()
  expect(group.queryByText('重试注销聊天会话')).toBeNull()
})

it.each([undefined, 'https://custom.example'])('非受管设备不提供远程注销 %s', async homeserverUrl => {
  const bridge = mockBridge({ account: { ...account, homeserverUrl }, pendingMatrixSignOuts: ['B'] })
  bridge.listDevices.mockResolvedValue([lost])
  const group = await openSecurity(bridge)
  await group.findByText('旧电脑')
  expect(group.queryByRole('button', { name: /注销/ })).toBeNull()
})

it('切换会话后丢弃旧设备的注销结果和完成提示', async () => {
  const bridge = mockBridge({ account: managed, sessionGeneration: 41, pendingMatrixSignOuts: ['B'] })
  const delayed = pendingS3<typeof lost[]>()
  bridge.retryDeviceSignOut.mockReturnValueOnce(delayed.promise)
  const group = await openSecurity(bridge)
  click('重试注销聊天会话 B')
  expect(group.getByText('正在注销设备…')).toBeTruthy()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed, sessionGeneration: 42 })
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull(), { timeout: 2500 })
  await act(async () => delayed.finish([lost]))
  expect(screen.queryByText('设备已注销。')).toBeNull()
  expect(screen.queryByText('旧电脑')).toBeNull()
  expect(screen.queryByText('重试注销聊天会话')).toBeNull()
})

it.each(['UIAA REASON_UNAVAILABLE', '业务权限已撤销，聊天会话尚未确认注销，请重试', passwordChallenge + '。'])(
  '聊天重试只执行第二步，普通失败保留入口并隐藏错误码 %s', async message => {
    const bridge = mockBridge({ account: managed, pendingMatrixSignOuts: ['B'] })
    bridge.retryDeviceSignOut.mockRejectedValueOnce(new Error(message))
      .mockImplementationOnce(async () => {
        bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed })
        return []
      })
    const group = await openSecurity(bridge)
    await act(async () => click('重试注销聊天会话 B'))
    expect(group.getByText('DEVICE_SIGN_OUT_PENDING').closest('details')?.open).toBe(false)
    expect(group.getByText('暂时无法确认聊天会话是否已注销，请稍后重试。')).toBeTruthy()
    expect(screen.queryByLabelText('登录密码')).toBeNull()
    plainCopy()
    await act(async () => click('重试注销聊天会话 B'))
    expect(bridge.deleteDevice).not.toHaveBeenCalled()
    expect(group.getByText('设备已注销。')).toBeTruthy()
    expect(document.activeElement).toBe(group.getByRole('heading'))
  }
)

it('自选服务不显示推荐服务的找回指引和表单', async () => {
  const bridge = mockBridge({ homeserver: { ...ready.homeserver, effectiveUrl: 'https://other.example', accountRecoveryGuidance: '推荐服务说明' } })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记登录密码' }))
  expect(screen.queryByLabelText('登录恢复口令')).toBeNull()
  expect(screen.queryByText('推荐服务说明')).toBeNull()
  expect(screen.getByText(/请联系当前服务器的管理员/)).toBeTruthy()
})

it('登录找回请求等待时也能切换会话，迟到回包不会打开旧表单', async () => {
  const bridge = mockBridge({ sessionRevision: 1 })
  const delayed = pendingS3<void>()
  bridge.resetLoginPassword.mockReturnValueOnce(delayed.promise)
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记登录密码' }))
  fireEvent.input(screen.getByLabelText('完整账号'), { target: { value: account.mxid } })
  fireEvent.input(screen.getByLabelText('登录恢复口令'), { target: { value: 'fixture' } })
  fireEvent.input(screen.getByLabelText('新登录密码'), { target: { value: 'new-password1' } })
  click('重设登录密码')
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed, sessionRevision: 2, sessionGeneration: 51 })
  await screen.findByRole('button', { name: '设置' }, { timeout: 2300 })
  await act(async () => delayed.finish())
  expect(screen.queryByText('登录密码已重设，请用新密码登录。')).toBeNull()
  expect(screen.queryByLabelText('登录恢复口令')).toBeNull()
})

it.each(['AccountKeyPin', 'cross-signing', 'RevokeDevice', 'UIAA', 'TUN', 'no-TUN', 'Permit', 'PoP', 'fail-closed',
  'KEYRING_LOCKED', 'Revocation Tombstone', 'StatusNotifierWatcher', 'systemd-resolved', 'REASON_UNAVAILABLE']
)('技术指引 %s 仅在查看详情时显示', async term => {
  const bridge = mockBridge({ homeserver: { ...ready.homeserver, accountRecoveryGuidance: `联系管理员核对${term}。` } })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记登录密码' }))
  expect(screen.getByText('请联系管理员获取一次性登录恢复口令。')).toBeTruthy()
  const details = screen.getByText('查看详情').closest('details')
  expect(details?.open).toBe(false)
  expect(details?.textContent).toContain(term)
  const primary = screen.getByRole('dialog').cloneNode(true) as HTMLElement
  primary.querySelector('details')?.remove()
  expect(primary.textContent).not.toContain(term)
})

it.each(['未确认业务权限已撤销，请稍后重试', 'RevokeDevice UIAA'])('注销失败明确权限可能仍有效 %s', async message => {
  const bridge = mockBridge({ account: { ...managed, recoveryState: 'enabled' } })
  bridge.listDevices.mockResolvedValue([lost])
  bridge.resetRecoveryKey.mockRejectedValue(new Error('cross-signing REASON_UNAVAILABLE'))
  bridge.deleteDevice.mockRejectedValue(new Error(message))
  const group = await openSecurity(bridge)
  click('更换恢复密钥')
  await act(async () => click('确认更换'))
  expect(screen.getByText('无法生成恢复密钥，请重试。')).toBeTruthy()
  plainCopy()
  click('取消')
  fireEvent.click(await group.findByRole('button', { name: '注销遗失设备 旧电脑（B）' }))
  expect(screen.getByText(/先撤销联机、文件访问和做种权限，再退出聊天/)).toBeTruthy()
  click('继续注销')
  const password = screen.getByLabelText<HTMLInputElement>('登录密码')
  fireEvent.input(password, { target: { value: 'fixture' } })
  await act(async () => click('确认注销设备'))
  expect(screen.getByText('无法注销该设备，联机和文件权限可能仍然有效。请核对密码并重试，若仍失败请联系管理员。')).toBeTruthy()
  expect(password.value).toBe('')
  plainCopy()
  fireEvent.input(password, { target: { value: 'unused' } })
  click('取消')
  expect(password.value).toBe('')
})

it('重置失败和暂时无法获取指纹时隐藏技术错误', async () => {
  const bridge = mockS2Bridge()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: { ...managed, verificationState: 'unverified' } })
  bridge.resetCryptoIdentity.mockRejectedValueOnce(new Error('UIAA cross-signing')).mockImplementationOnce(async () => {
    bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed, pendingIdentityResetReason: 'REASON_UNAVAILABLE' })
    bridge.getS2Registration.mockResolvedValue({ ok: false, reason: 'REASON_UNAVAILABLE' })
    return managed
  })
  render(<App bridge={bridge} />)
  fireEvent.click(await screen.findByRole('button', { name: '忘记全部密钥并重置身份' }))
  click('继续重置')
  const password = screen.getByLabelText<HTMLInputElement>('登录密码')
  fireEvent.input(password, { target: { value: 'fixture' } })
  await act(async () => click('确认重置加密身份'))
  expect(screen.getByText('无法重置加密身份，请检查登录密码后重试。')).toBeTruthy()
  expect(password.value).toBe('')
  plainCopy()
  fireEvent.input(password, { target: { value: 'fixture' } })
  await act(async () => click('确认重置加密身份'))
  await screen.findByText('安全身份已重置，暂时无法获取核对指纹。请联网后重新检查。')
  plainCopy()
})

it.each([true, false])('重新登记成功时仅在重查按钮仍聚焦时回到工作区标题 %s', async keepFocus => {
  const bridge = mockS2Bridge()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed, pendingIdentityResetReason: 'REASON_UNAVAILABLE' })
  bridge.getS2Registration.mockResolvedValueOnce({ ok: false, reason: 'REASON_UNAVAILABLE' })
  render(<App bridge={bridge} />)
  const retry = await screen.findByRole('button', { name: '重新检查登记状态' })
  const heading = screen.getByRole('heading', { level: 1 })
  const settings = screen.getByRole('button', { name: '设置' })
  retry.focus()
  fireEvent.click(retry)
  if (!keepFocus) settings.focus()
  await waitFor(() => expect(retry.isConnected).toBe(false))
  expect(document.activeElement).toBe(keepFocus ? heading : settings)
})

it('快速重新打开找回对话框时，旧关闭事件不会清空新表单或移走焦点', async () => {
  render(<App bridge={mockBridge()} />)
  const trigger = await screen.findByRole('button', { name: '忘记登录密码' })
  fireEvent.click(trigger)
  const previous = screen.getByRole<HTMLDialogElement>('dialog')
  previous.close()
  fireEvent.click(trigger)
  fireEvent(previous, new Event('close'))
  expect(document.activeElement).toBe(screen.getByLabelText('完整账号'))
  expect(screen.getByRole('dialog')).not.toBe(previous)
})

it('等待聊天注销时移走焦点，迟到的验证请求只在设备栏提示', async () => {
  const bridge = mockBridge({ account: managed, pendingMatrixSignOuts: ['B'] })
  const delayed = pendingS3<void>()
  bridge.retryDeviceSignOut.mockImplementationOnce(async () => {
    await delayed.promise
    throw new Error(passwordChallenge)
  })
  const group = await openSecurity(bridge)
  click('重试注销聊天会话 B')
  const next = screen.getByRole('button', { name: '设置恢复密钥' })
  next.focus()
  await act(async () => delayed.finish())
  expect(document.activeElement).toBe(next)
  expect(screen.queryByLabelText('登录密码')).toBeNull()
  expect(group.getByText('注销聊天会话需要重新验证。请再次点击重试并输入登录密码。').getAttribute('role')).toBe('status')
})

it('业务撤权失败的排障详情仅显示安全错误码', async () => {
  const bridge = mockBridge({ account: managed })
  bridge.listDevices.mockResolvedValue([lost])
  bridge.deleteDevice.mockRejectedValueOnce(new Error('private-path'))
  const group = await openSecurity(bridge)
  fireEvent.click(await group.findByRole('button', { name: '注销遗失设备 旧电脑（B）' }))
  click('继续注销')
  fireEvent.input(screen.getByLabelText('登录密码'), { target: { value: 'secret' } })
  await act(async () => click('确认注销设备'))
  expect(screen.getByText('DEVICE_SIGN_OUT_FAILED').closest('details')?.open).toBe(false)
  expect(document.body.textContent).not.toContain('private-path')
  plainCopy()
})

it('待注销设备被移除后将详情焦点交给设备标题', async () => {
  const bridge = mockBridge({ account: managed, pendingMatrixSignOuts: ['B'] })
  const group = await openSecurity(bridge)
  const summary = group.getByText('查看详情')
  summary.focus()
  bridge.getSnapshot.mockResolvedValue({ ...ready, account: managed })
  await waitFor(() => expect(summary.isConnected).toBe(false), { timeout: 2200 })
  expect(document.activeElement).toBe(group.getByRole('heading'))
})
