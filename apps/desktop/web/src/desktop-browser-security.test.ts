// @vitest-environment node
import type { Page } from 'playwright-core'
import { expect, it } from 'vitest'
import { origin, s3Browser, withDesktop, expectFocus, expectClosed, inputBorderContrast } from './desktop-browser.test-helpers'

it('S5 键盘导出预览、上传和退出确认，解锁后焦点返回设置', async () => {
  await withDesktop({ width: 390, height: 700 }, async page => {
    await page.getByRole('button', { name: '设置' }).press('Enter')
    const trigger = page.getByRole('button', { name: '诊断与帮助' })
    await trigger.press('Enter')
    const dialog = page.getByRole('dialog', { name: '诊断与帮助' })
    await expectFocus(dialog.getByRole('button', { name: '导出诊断包' }))
    await dialog.getByRole('button', { name: '上传诊断包' }).press('Enter')
    await dialog.getByText('diagnostic-41').waitFor()
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)
    await page.evaluate(() => {
      window.hostFixture.keyring = 'awaiting_unlock'
      window.dispatchEvent(new Event('host:state'))
    })
    const retry = page.getByRole('button', { name: '我已解锁，立即重试' })
    await expectFocus(retry)
    const locked = page.getByRole('dialog', { name: '等待解锁' })
    await locked.getByRole('button', { name: '退出登录' }).press('Enter')
    await expectFocus(locked.getByRole('button', { name: '取消' }))
    await page.keyboard.press('Enter')
    await expectFocus(retry)
    await retry.press('Enter')
    await expectFocus(trigger)
    await page.evaluate(() => {
      Object.assign(window.hostFixture, { confirmation: 'one', transfers: true })
      window.dispatchEvent(new Event('host:state'))
    })
    const quit = page.getByRole('dialog', { name: '退出 EverNet？' })
    await expectFocus(quit.getByRole('button', { name: '取消' }))
    await page.keyboard.press('Escape')
    await expectClosed(quit, trigger)
  }, s3Browser)
})

async function openDeviceSettings(page: Page) {
  await page.getByRole('button', { name: '设置' }).press('Enter')
  const settings = page.getByRole('dialog', { name: '设置', exact: true })
  await settings.getByRole('tab', { name: '通用' }).press('ArrowDown')
  await page.clock.runFor(1)
  await expectFocus(settings.getByRole('tab', { name: '账号' }))
  await settings.getByRole('tab', { name: '账号' }).press('ArrowDown')
  await page.clock.runFor(1)
  await expectFocus(settings.getByRole('tab', { name: '安全与设备' }))
  return settings
}

async function finishDeviceRead(page: Page, result: 'keep' | 'remove' | 'fail') {
  await expect.poll(() => page.evaluate(() => Boolean(window.browserFixture.finishDeviceRead))).toBe(true)
  await page.evaluate((outcome) => window.browserFixture.finishDeviceRead!(outcome), result)
}

async function startDevicePoll(page: Page) {
  await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
  await page.clock.runFor(5000)
}

it('320px 待注销设备长编号在设置内换行', async () => {
  const id = 'A'.repeat(160)
  await withDesktop({ width: 320, height: 480 }, async page => {
    const settings = await openDeviceSettings(page)
    await finishDeviceRead(page, 'keep')
    const identifier = settings.getByText(id, { exact: true })
    expect(await identifier.evaluate(node => node.getClientRects().length)).toBeGreaterThan(1)
    expect(await settings.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true)
    const group = settings.getByRole('region', { name: '设备' })
    await group.getByText('查看详情').focus()
    await page.evaluate(() => window.browserFixture.clearPendingSignOuts())
    await page.clock.runFor(1000)
    await identifier.waitFor({ state: 'detached' })
    await expectFocus(group.getByRole('heading', { name: '设备' }))
  }, { controlDeviceReads: true, pendingMatrixSignOuts: [id] })
})

it('320px 重进安全栏后保留旧清单并提示读取失败，成功重试后才允许注销', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const settings = await openDeviceSettings(page)
    await finishDeviceRead(page, 'keep')
    const group = settings.getByRole('region', { name: '设备' })
    const revoke = group.getByRole('button', { name: /注销遗失设备.*OTHER/ })
    await revoke.waitFor()
    await settings.getByRole('tab', { name: '安全与设备' }).press('ArrowUp')
    await page.clock.runFor(1)
    await group.waitFor({ state: 'detached' })
    await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
    await settings.getByRole('tab', { name: '账号' }).press('ArrowDown')
    await page.clock.runFor(1)
    await finishDeviceRead(page, 'fail')
    await group.getByRole('alert').filter({ hasText: '暂时无法读取设备。' }).waitFor()
    expect(await revoke.getAttribute('aria-disabled')).toBe('true')
    await revoke.press('Enter')
    const confirmation = page.getByRole('dialog', { name: '注销其他设备' })
    expect(await confirmation.count()).toBe(0)
    await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
    await group.getByRole('button', { name: '重试读取设备' }).press('Enter')
    await finishDeviceRead(page, 'keep')
    await expectFocus(group.getByRole('heading', { name: '设备' }))
    await revoke.press('Enter')
    await confirmation.waitFor()
  }, { controlDeviceReads: true })
})

it.each(['独立发起', '复用在途轮询'] as const)('320px 手动设备重试返回相同清单时播报成功（%s）', async (scenario) => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const settings = await openDeviceSettings(page)
    const group = settings.getByRole('region', { name: '设备' })
    const status = group.getByRole('status')
    const alert = group.getByRole('alert')
    const retry = group.getByRole('button', { name: '重试读取设备' })
    const revoke = group.getByRole('button', { name: /注销遗失设备.*OTHER/ })
    await finishDeviceRead(page, 'keep')
    await expect.poll(() => revoke.isEnabled()).toBe(true)
    const cached = await group.getByRole('list').innerText()
    await settings.getByRole('tab', { name: '安全与设备' }).press('ArrowUp')
    await page.clock.runFor(1)
    await group.waitFor({ state: 'detached' })
    await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
    await settings.getByRole('tab', { name: '账号' }).press('ArrowDown')
    await page.clock.runFor(1)
    const originalStatus = await status.elementHandle()
    await finishDeviceRead(page, 'fail')
    await retry.waitFor()
    expect(await alert.textContent()).toBe('暂时无法读取设备。')

    if (scenario === '复用在途轮询') {
      await startDevicePoll(page)
      await expect.poll(() => page.evaluate(() => window.browserFixture.deviceReads)).toBe(3)
    } else {
      await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
    }
    await retry.press('Enter')
    expect(await status.textContent()).toBe('正在重试读取设备…')
    expect(await retry.isDisabled()).toBe(true)
    await finishDeviceRead(page, 'keep')
    await retry.waitFor({ state: 'detached' })
    await expectFocus(group.getByRole('heading', { name: '设备', exact: true }))
    expect(await page.evaluate(() => window.browserFixture.deviceReads)).toBe(3)
    expect(await alert.textContent()).toBe('')
    expect(await revoke.isEnabled()).toBe(true)
    expect(await group.getByRole('list').innerText()).toBe(cached)
    expect(await status.textContent()).toBe('设备清单已更新。')
    expect(await status.evaluate((node, previous) => node === previous, originalStatus)).toBe(true)
    expect(await status.evaluate((node) => {
      const box = node.getBoundingClientRect()
      return box.width > 1 && box.height > 1 && box.top >= 0 && box.bottom <= innerHeight
    })).toBe(true)
  }, { controlDeviceReads: true })
})

it.each(['light', 'dark'] as const)('320px %s 主题的手动设备重试播报进度和再次失败，禁用重复键盘激活', async (theme) => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.emulateMedia({ colorScheme: theme })
    const settings = await openDeviceSettings(page)
    const group = settings.getByRole('region', { name: '设备' })
    const status = group.getByRole('status')
    const alert = group.getByRole('alert')
    const retry = group.getByRole('button', { name: '重试读取设备' })
    await finishDeviceRead(page, 'fail')
    await retry.focus()
    expect(await alert.textContent()).toBe('暂时无法读取设备。')
    await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
    await page.keyboard.press('Space')
    await expect.poll(() => page.evaluate(() => window.browserFixture.deviceReads)).toBe(2)
    await expectFocus(retry)
    expect.soft(await status.textContent()).toBe('正在重试读取设备…')
    expect.soft(await alert.textContent()).toBe('')
    expect.soft(await retry.isDisabled()).toBe(true)
    await page.keyboard.press('Enter')
    await page.keyboard.press('Space')
    await finishDeviceRead(page, 'fail')
    await page.clock.runFor(20)
    expect(await page.evaluate(() => window.browserFixture.deviceReads)).toBe(2)
    expect(await status.textContent()).toBe('')
    expect(await alert.textContent()).toBe('暂时无法读取设备。')
    expect(await retry.isEnabled()).toBe(true)
    await expectFocus(retry)
    await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
    await page.keyboard.press('Enter')
    await finishDeviceRead(page, 'keep')
    await expectFocus(group.getByRole('heading', { name: '设备' }))
    expect(await retry.count()).toBe(0)
    expect(await alert.textContent()).toBe('')
    expect(await group.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
    await page.keyboard.press('Tab')
    await expectFocus(group.getByRole('button', { name: /注销遗失设备.*OTHER/ }))
  }, { controlDeviceReads: true })
})

it.each(['手动重试', '自动轮询', '移出设备分组'] as const)('320px 设备读取恢复时处理重试焦点：%s', async (scenario) => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const settings = await openDeviceSettings(page)
    const group = settings.getByRole('region', { name: '设备' })
    await finishDeviceRead(page, 'fail')
    await group.getByRole('alert').filter({ hasText: '暂时无法读取设备。' }).waitFor()
    const retry = group.getByRole('button', { name: '重试读取设备' })
    await retry.focus()
    await expectFocus(retry)
    if (scenario === '自动轮询') {
      await startDevicePoll(page)
    } else {
      await page.evaluate(() => { window.browserFixture.holdNextDeviceRead = true })
      await page.keyboard.press('Enter')
    }
    await expectFocus(retry)
    const outside = settings.getByRole('button', { name: '设置恢复密钥' })
    if (scenario === '移出设备分组') {
      await page.keyboard.press('Shift+Tab')
      await expectFocus(outside)
    }
    await finishDeviceRead(page, 'keep')
    await retry.waitFor({ state: 'detached' })
    await expectFocus(scenario === '移出设备分组' ? outside : group.getByRole('heading', { name: '设备' }))
    if (scenario === '自动轮询') expect(await group.getByRole('status').textContent()).toBe('')
  }, { controlDeviceReads: true })
})

it('320px 定时刷新移除聚焦的设备操作后聚焦设备分组', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const settings = await openDeviceSettings(page)
    await finishDeviceRead(page, 'keep')
    const revoke = settings.getByRole('button', { name: /注销遗失设备.*OTHER/ })
    await revoke.focus()
    await expectFocus(revoke)
    await startDevicePoll(page)
    await finishDeviceRead(page, 'remove')
    await revoke.waitFor({ state: 'detached' })
    await expectFocus(settings.getByRole('heading', { name: '设备', exact: true }))
  }, { controlDeviceReads: true })
})

it.each([
  ['取消', 'keep'], ['取消', 'remove'], ['Escape', 'keep'], ['Escape', 'remove'],
] as const)('320px 注销对话框经 %s 关闭后归还焦点（%s）', async (dismiss, outcome) => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const settings = await openDeviceSettings(page)
    await finishDeviceRead(page, 'keep')
    const revoke = settings.getByRole('button', { name: /注销遗失设备.*OTHER/ })
    await revoke.press('Enter')
    const confirmation = page.getByRole('dialog', { name: '注销其他设备' })
    const cancel = confirmation.getByRole('button', { name: '取消', exact: true })
    await expectFocus(cancel)
    if (dismiss === 'Escape') {
      await page.keyboard.press('Tab')
      await page.keyboard.press('Enter')
    }
    const active = await confirmation.evaluate((element) => element.contains(document.activeElement))
    expect(active).toBe(true)
    await startDevicePoll(page)
    await finishDeviceRead(page, outcome)
    if (outcome === 'remove') await settings.locator('[data-device-id="OTHER"]').waitFor({ state: 'detached' })
    expect(await confirmation.evaluate((element) => element.contains(document.activeElement))).toBe(true)
    if (dismiss === 'Escape') await page.keyboard.press('Escape')
    else await page.keyboard.press('Enter')
    await expectClosed(confirmation, outcome === 'keep' ? revoke : settings.getByRole('heading', { name: '设备', exact: true }))
    expect(await settings.evaluate((element) => element.matches(':modal'))).toBe(true)
  }, { controlDeviceReads: true })
})

it('Chromium 恢复期间保持门禁，设备验证通过后挂载工作区，会话撤销后卸载', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const workspace = page.getByRole('navigation', { name: '空间导航' })
    await page.getByRole('heading', { name: '正在恢复账号' }).waitFor()
    expect(await workspace.count()).toBe(0)
    expect(await page.getByRole('button', { name: '登录', exact: true }).count()).toBe(0)
    await page.evaluate(() => window.browserFixture.setSession('ready', 'unverified'))
    await page.getByRole('heading', { name: '需要验证此设备' }).waitFor()
    expect(await workspace.count()).toBe(0)
    await page.evaluate(() => window.browserFixture.setSession('ready', 'verified'))
    await workspace.waitFor()
    await page.evaluate(() => window.browserFixture.setSession('unavailable'))
    const login = page.getByRole('button', { name: '登录', exact: true })
    await login.waitFor()
    expect(await login.isDisabled()).toBe(true)
    expect(await workspace.count()).toBe(0)
    await page.evaluate(() => window.browserFixture.setSession('ready'))
    await expect.poll(() => login.isEnabled(), { timeout: 2200 }).toBe(true)
    expect(await workspace.count()).toBe(0)
  }, { sessionState: 'restoring' })
}, 8_000)

it('Chromium 在两个应用页面完成发起、接受和双端 SAS 比对，等待宿主解锁', async () => {
  await withDesktop({ width: 1000, height: 760 }, async (first) => {
    await withDesktop({ width: 320, height: 640 }, async (second) => {
      await second.evaluate(() => window.browserFixture.setSession('ready', 'unverified'))
      await second.getByRole('button', { name: '用另一台已验证设备验证' }).click()
      await second.getByText('等待另一台设备接受验证请求。').waitFor()
      const flowId = 'browser-flow'
      await first.evaluate((flowId) => window.browserFixture.setVerification({ flowId, stage: 'requested' }), flowId)
      const accept = first.getByRole('button', { name: '接受验证' })
      await accept.focus()
      await accept.press('Enter')
      await first.getByText('请求已接受。请在发起请求的设备上开始比对。').waitFor()
      expect(await first.getByRole('button', { name: '开始比对' }).count()).toBe(0)
      await second.evaluate((flowId) => window.browserFixture.setVerification({ flowId, stage: 'ready', initiatedHere: true }), flowId)
      await second.getByRole('button', { name: '开始比对' }).press('Space')
      await second.getByText('正在交换比对信息…').waitFor()
      const comparison = { flowId, stage: 'keys_exchanged', decimals: [1234, 2345, 3456],
        emojis: [
          { symbol: '🐶', description: 'Dog' }, { symbol: '🌳', description: 'Tree' }, { symbol: '🎈', description: 'Balloon' },
          { symbol: '🍎', description: 'Apple' }, { symbol: '⚽', description: 'Ball' }, { symbol: '🐱', description: 'Cat' },
          { symbol: '🌵', description: 'Cactus' },
        ] }
      await Promise.all([first, second].map((page) =>
        page.evaluate((flow) => window.browserFixture.setVerification(flow), comparison)))
      const numbers = { name: '比对数字' }
      const emojis = { name: '比对表情' }
      await second.getByRole('list', numbers).waitFor()
      expect(await second.getByRole('list', numbers).textContent()).toBe(await first.getByRole('list', numbers).textContent())
      const emojiRows = (page: Page) => page.getByRole('list', emojis).getByRole('listitem')
      const secondEmojis = await emojiRows(second).allTextContents()
      expect(secondEmojis).toHaveLength(7)
      expect(secondEmojis).toEqual(await emojiRows(first).allTextContents())
      expect(await second.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await Promise.all([first, second].map((page) => page.getByRole('button', { name: '比对一致' }).click()))
      expect(await first.evaluate(() => window.browserFixture.verificationCalls)).toEqual(['AcceptVerification', 'ConfirmSasVerification'])
      expect(await second.evaluate(() => window.browserFixture.verificationCalls)).toEqual(['request', 'StartSasVerification', 'ConfirmSasVerification'])
      expect(await second.getByRole('navigation').count()).toBe(0)
      await second.evaluate((flowId) => {
        window.browserFixture.setVerification({ flowId, stage: 'done', initiatedHere: true })
        window.browserFixture.setSession('ready', 'verified')
      }, flowId)
      await second.getByText('暂无会话').waitFor()
    }, { sessionState: 'restoring' })
  })
}, 14_000)

it('Chromium 320px 深浅主题下完成一次性密钥、四栏设置和指定设备的 UIAA 注销', async () => {
  await withDesktop({ width: 320, height: 640 }, async (page) => {
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin })
    await page.evaluate(() => navigator.clipboard.writeText('clipboard-sentinel'))
    const setup = page.getByRole('button', { name: '立即设置' })
    await setup.press('Enter')
    const reveal = page.getByRole('dialog', { name: '设置恢复密钥' })
    const settingsButton = page.getByRole('button', { name: '设置', exact: true, includeHidden: true })
    await expectFocus(reveal.getByRole('button', { name: '取消', exact: true }))
    await settingsButton.evaluate((node) => node.focus())
    await expectFocus(reveal.getByRole('button', { name: '取消', exact: true }))
    await reveal.getByRole('button', { name: '生成恢复密钥' }).press('Enter')
    const saved = reveal.getByRole('button', { name: '我已保存' })
    const key = reveal.getByRole('textbox', { name: '本次恢复密钥' })
    await expectFocus(key)
    expect(await key.evaluate((node: HTMLTextAreaElement) =>
      node.readOnly && node.value.slice(node.selectionStart, node.selectionEnd) === 'synthetic-browser-recovery-key')).toBe(true)
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('clipboard-sentinel')
    await page.keyboard.press('Tab')
    await expectFocus(saved)
    expect(await page.evaluate(() => window.browserFixture.recoveryClaims)).toBe(1)
    expect(await reveal.locator('[data-recovery-key-value]').count()).toBe(1)
    await saved.press('Escape')
    await expectClosed(reveal, settingsButton)
    expect(await page.locator('[data-recovery-key-value]').count()).toBe(0)
    await settingsButton.press('Enter')
    const settings = page.getByRole('dialog', { name: '设置', exact: true })
    const general = settings.getByRole('tab', { name: '通用' })
    await expectFocus(general)
    await settings.getByLabel('主题').selectOption('dark')
    await general.press('ArrowDown')
    await settings.getByRole('tab', { name: '账号' }).press('ArrowDown')
    const security = settings.getByRole('tab', { name: '安全与设备' })
    await expectFocus(security)
    const backup = settings.locator('[data-backup-state]')
    for (const [state, label] of [
      ['enabled', '备份已启用'], ['enabling', '正在启用备份'], ['incomplete', '备份未完整恢复'], ['error', '备份异常'], ['disabled', '备份未启用'],
    ] as const) {
      await page.evaluate((value) => window.browserFixture.setBackupState(value), state)
      await backup.filter({ hasText: label }).waitFor()
    }
    expect(await settings.getByRole('tab').allTextContents()).toEqual(['通用', '账号', '安全与设备', '联机与传输'])
    expect(await page.locator('html').getAttribute('data-theme')).toBe('dark')
    expect(await settings.getByText('当前设备 · 已验证').count()).toBe(1)
    const revoke = settings.getByRole('button', { name: /注销遗失设备.*OTHER/ })
    await revoke.press('Enter')
    const confirmation = page.getByRole('dialog', { name: '注销其他设备' })
    await expectFocus(confirmation.getByRole('button', { name: '取消', exact: true }))
    await confirmation.getByText(/将注销设备.*OTHER/).waitFor()
    await confirmation.getByRole('button', { name: '继续注销' }).press('Enter')
    const password = confirmation.getByLabel('登录密码')
    await expectFocus(password)
    expect(await password.getAttribute('autocomplete')).toBe('current-password')
    await password.fill('synthetic-wrong-password')
    await password.press('Enter')
    await confirmation.getByRole('alert').filter({ hasText: '无法注销该设备' }).waitFor()
    await expectFocus(password)
    expect(await password.getAttribute('aria-invalid')).toBe('true')
    expect(await password.evaluate((input) =>
      document.getElementById(input.getAttribute('aria-describedby') ?? '')?.textContent)).toContain('无法注销该设备')
    expect(await password.inputValue()).toBe('')
    expect(await page.evaluate(() => window.browserFixture.deletedDevices)).toEqual([])
    await confirmation.getByRole('button', { name: '取消', exact: true }).press('Escape')
    await expectClosed(confirmation, revoke)
    await revoke.click()
    await confirmation.getByRole('button', { name: '继续注销' }).press('Enter')
    await password.fill('synthetic-browser-password')
    await password.press('Enter')
    await confirmation.waitFor({ state: 'detached' })
    await expectFocus(settings.getByRole('heading', { name: '设备', exact: true }))
    expect(await settings.locator('[data-device-id="OTHER"]').count()).toBe(0)
    expect(await page.evaluate(() => window.browserFixture.deletedDevices)).toEqual(['OTHER'])
    expect(await settings.evaluate((dialog) => dialog.scrollWidth <= dialog.clientWidth)).toBe(true)
    await general.press('Home')
    await settings.getByLabel('主题').selectOption('light')
    await security.click()
    expect(await page.locator('html').getAttribute('data-theme')).toBe('light')
    expect(await settings.evaluate((dialog) => dialog.scrollWidth <= dialog.clientWidth)).toBe(true)
    const savedPreferences = await page.evaluate(() => JSON.stringify(localStorage))
    expect(savedPreferences.includes('synthetic-')).toBe(false)
  }, { firstDevice: true })
}, 16_000)

it('Chromium 320px 关闭工作区 SAS 提示后从聊天标题继续导航', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.getByText('暂无会话').waitFor()
    await page.evaluate(() => window.browserFixture.setVerification({
      flowId: 'remote', stage: 'keys_exchanged', decimals: [1234, 2345, 3456],
    }))
    const cancel = page.getByRole('button', { name: '取消验证' })
    await cancel.focus()
    await page.evaluate(() => window.browserFixture.setVerification({ flowId: 'remote', stage: 'cancelled' }))
    const status = page.getByRole('status').filter({ hasText: '验证已取消或过期' })
    await status.waitFor()
    await expectFocus(status)
    await page.keyboard.press('Tab')
    const dismiss = page.getByRole('button', { name: '关闭验证提示' })
    await expectFocus(dismiss)
    await page.keyboard.press('Enter')
    expect(await dismiss.count()).toBe(0)
    await expectFocus(page.getByRole('heading', { level: 1, name: '聊天' }))
    await page.keyboard.press('Tab')
    await expectFocus(page.getByRole('button', { name: '空间信息' }))
  })
}, 8_000)

it.each(['light', 'dark'])('Chromium 320px %s 主题显示名称和自选地址边界清晰', async (theme) => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    if (await page.locator('html').getAttribute('data-theme') !== theme) {
      await page.getByRole('button', { name: '切换深浅色' }).click()
    }
    expect(await page.locator('html').getAttribute('data-theme')).toBe(theme)
    await page.getByRole('button', { name: '创建新账号' }).press('Enter')
    await page.getByText('高级服务设置', { exact: true }).press('Enter')
    for (const label of ['显示名称（选填）', '自选 Homeserver 地址']) {
      const field = page.getByLabel(label)
      expect(await field.isEditable()).toBe(true)
      expect(await field.evaluate((node) => document.activeElement !== node)).toBe(true)
      expect(await inputBorderContrast(field, '.welcome-card')).toBeGreaterThanOrEqual(3)
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(320)
  }, { loggedOut: true, registrationMode: 'token' })
})

it('Chromium 对端 SAS 变更只接管被移除控件的焦点', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.evaluate(() => {
      window.browserFixture.setSession('ready', 'unverified')
      window.browserFixture.setVerification({ flowId: 'remote', stage: 'keys_exchanged', decimals: [1234, 2345, 3456] })
    })
    const cancel = page.getByRole('button', { name: '取消验证' })
    await cancel.focus()
    await expectFocus(cancel)
    await page.evaluate(() => window.browserFixture.setVerification({ flowId: 'remote', stage: 'cancelled' }))
    const status = page.getByRole('status').filter({ hasText: '验证已取消或过期' })
    await status.waitFor()
    await expectFocus(status)
    await page.keyboard.press('Tab')
    await expectFocus(page.getByRole('button', { name: '重新发起验证' }))
    const theme = page.getByRole('button', { name: '切换深浅色' })
    await theme.focus()
    await page.evaluate(() => window.browserFixture.setVerification({ flowId: 'incoming', stage: 'requested' }))
    await page.getByRole('button', { name: '接受验证' }).waitFor()
    await expectFocus(theme)
  })
}, 8_000)
