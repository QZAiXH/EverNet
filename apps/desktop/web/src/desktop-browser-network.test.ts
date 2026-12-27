// @vitest-environment node
import type { Locator, Page } from 'playwright-core'
import { expect, it } from 'vitest'
import type { Readiness, S2Reason, S2Registration } from '@evernet/shared-ts'
import { expectBusyControl } from './desktop-contract.test-helpers'
import { preferenceKey } from './theme'
import { s3Browser, withDesktop, expectFocus, watchFocusLoss, holdS2, expectHeldS2 } from './desktop-browser.test-helpers'

it('用加入码建立空间、按来源审批服务，并从胶囊切换中继', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
    await page.getByText('当前状态：联机运行中', { exact: true }).waitFor({ state: 'attached' })
    const add = page.getByRole('button', { name: '创建或加入空间' })
    await add.focus()
    await page.keyboard.press('Enter')
    const spaceDialog = page.getByRole('dialog', { name: '创建或加入空间' })
    await expectFocus(spaceDialog.getByRole('tab', { name: '创建' }))
    await spaceDialog.getByLabel('空间名称').fill('联机空间')
    await spaceDialog.getByRole('button', { name: '创建空间' }).click()
    await page.getByRole('heading', { name: '联机空间', level: 1 }).waitFor()
    await expectFocus(add)
    await page.getByRole('button', { name: '生成加入码' }).click()
    const invite = page.getByRole('dialog', { name: '空间加入码' })
    await invite.getByRole('button', { name: '生成加入码' }).click()
    await invite.getByRole('button', { name: '复制加入码' }).click()
    await invite.getByText('已复制加入码。').waitFor()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('short-code')
    await page.keyboard.press('Escape')
    await expectFocus(page.getByRole('button', { name: '生成加入码' }))

    const drawerToggle = page.getByRole('button', { name: '空间信息' })
    await drawerToggle.click()
    const drawer = page.getByRole('dialog', { name: '空间信息' })
    await expectFocus(drawer.getByRole('tab', { name: '联机服务' }))
    await drawer.getByText('暂无联机服务').waitFor()
    await drawer.getByLabel('服务名称').fill('本地服务')
    await drawer.getByLabel('本地目标').fill('invalid')
    await drawer.getByRole('button', { name: '开放服务' }).click()
    await drawer.getByText('请检查输入后重试。').waitFor()
    await expectFocus(drawer.getByLabel('本地目标'))
    expect(await drawer.getByLabel('本地目标').getAttribute('aria-invalid')).toBe('true')
    expect(await drawer.getByLabel('端口列表').getAttribute('aria-invalid')).toBe('false')
    await drawer.getByLabel('本地目标').fill('127.0.0.1:25565')
    expect(await drawer.getByLabel('本地目标').getAttribute('aria-invalid')).toBe('false')
    const protocol = drawer.getByRole('combobox', { name: '协议' })
    await protocol.press('End')
    expect(await drawer.getByLabel('端口列表').getAttribute('placeholder')).toBe('25565,25566…')
    await drawer.getByLabel('端口列表').fill('25565,25566')
    await drawer.getByRole('button', { name: '开放服务' }).click()
    await drawer.getByRole('button', { name: '共享到当前空间' }).click()
    expect(await page.evaluate(() => window.browserFixture.s2Calls.find(({ method }) => method === 'PublishService')?.args))
      .toEqual([{ name: '本地服务', localTarget: '127.0.0.1:25565', access: { protocol: 'TCP+UDP', ports: [25565, 25566] } }])
    const deadline = drawer.getByLabel('固定截止时间')
    await deadline.fill('2000-01-01T12:00')
    await drawer.getByRole('button', { name: '批准申请' }).click()
    await drawer.getByText('请选择将来的截止时间。').waitFor()
    await deadline.fill('2098-03-07T21:30')
    await drawer.getByRole('button', { name: '批准申请' }).click()
    await drawer.getByText('已批准', { exact: true }).waitFor()
    expect(await page.evaluate(() => window.browserFixture.s2Calls.find(({ method }) => method === 'ApproveGrant')?.args))
      .toEqual(['visitor-grant', await page.evaluate(() => new Date('2098-03-07T21:30').toISOString())])
    await drawer.getByRole('button', { name: '撤销授权' }).click()
    await drawer.getByText('已撤销', { exact: true }).waitFor()
    await drawer.getByRole('button', { name: '撤销共享' }).click()
    await drawer.getByText('已撤销此共享来源。').waitFor()
    await drawer.getByRole('button', { name: '关闭服务' }).click()
    await drawer.getByText('暂无联机服务').waitFor()
    await page.keyboard.press('Escape')
    await expectFocus(drawerToggle)

    await add.click()
    await spaceDialog.getByRole('tab', { name: '加入' }).click()
    await spaceDialog.getByLabel('邀请码').fill('expired-code')
    await spaceDialog.getByRole('button', { name: '加入空间', exact: true }).click()
    await expect.poll(() => spaceDialog.getByRole('status').textContent()).toBe('空间加入码已过期。')
    await spaceDialog.getByLabel('邀请码').fill('other-code')
    await spaceDialog.getByRole('button', { name: '加入空间', exact: true }).click()
    await page.getByRole('heading', { name: '朋友空间', level: 1 }).waitFor()
    await drawerToggle.click()
    await drawer.getByRole('button', { name: '申请访问' }).click()
    await drawer.getByRole('button', { name: '连接服务' }).click()
    await drawer.getByRole('button', { name: '复制地址' }).click()
    await drawer.getByText('已复制连接地址。').waitFor()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('127.0.0.1:41235')
    await page.keyboard.press('Escape')
    await expectFocus(drawerToggle)

    const capsule = page.getByRole('button', { name: '联机状态' })
    await capsule.focus()
    await page.keyboard.press('Enter')
    const status = page.getByRole('dialog', { name: '联机状态' })
    await expectFocus(status.getByRole('button', { name: '关闭联机状态' }))
    await status.getByText('直连', { exact: true }).waitFor()
    await status.getByLabel('自建中继地址').fill('tcp://relay.example.test:11010')
    await status.getByRole('button', { name: '切换中继' }).click()
    await status.getByText('tcp://relay.example.test:11010', { exact: true }).waitFor()
    await page.keyboard.press('Escape')
    await expectFocus(capsule)
    await drawerToggle.click()
    await drawer.getByRole('button', { name: '断开连接' }).click()
    await drawer.getByRole('button', { name: '连接服务' }).click()
    await drawer.getByText('中继', { exact: true }).waitFor()
  }, { s2: 'registered' })
}, 20_000)

it('展示账号冻结指纹并由管理员确认后重试登记', async () => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    const details = page.getByRole('button', { name: '查看冻结详情' })
    await details.focus()
    await page.keyboard.press('Enter')
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await expectFocus(dialog.getByRole('button', { name: '关闭账号主密钥变更' }))
    await dialog.getByText('old-fingerprint', { exact: true }).waitFor()
    await dialog.getByText('new-fingerprint', { exact: true }).waitFor()
    await dialog.getByText('等待管理员确认', { exact: true }).waitFor()
    const retry = dialog.getByRole('button', { name: '重试登记' })
    await retry.click()
    await dialog.getByText('仍在等待管理员确认。').waitFor()
    await page.keyboard.press('Escape')
    await expectFocus(details)
    await details.click()
    await page.evaluate(() => window.browserFixture.confirmAccountKey())
    await retry.click()
    await dialog.getByText('设备登记成功。').waitFor()
    await page.keyboard.press('Escape')
    await expectFocus(page.getByRole('heading', { level: 1 }))
    expect(await page.evaluate(() => window.browserFixture.s2Calls.filter(({ method }) => method === 'RegisterS2Device'))).toHaveLength(2)
  }, { s2: 'frozen' })
})

async function openS2Space(page: Page, join = false) {
  await page.getByRole('button', { name: '创建或加入空间' }).click()
  const dialog = page.getByRole('dialog', { name: '创建或加入空间' })
  if (join) {
    await dialog.getByRole('tab', { name: '加入' }).click()
    await dialog.getByLabel('邀请码').fill('other-code')
    await dialog.getByRole('button', { name: '加入空间', exact: true }).click()
    await page.getByRole('heading', { name: '朋友空间', level: 1 }).waitFor()
  } else {
    await dialog.getByLabel('空间名称').fill('联机空间')
    await dialog.getByRole('button', { name: '创建空间' }).click()
    await page.getByRole('heading', { name: '联机空间', level: 1 }).waitFor()
  }
}

async function openVisitorService(page: Page) {
  await openS2Space(page, true)
  await page.getByRole('button', { name: '空间信息' }).click()
  const drawer = page.getByRole('dialog', { name: '空间信息' })
  await drawer.getByRole('button', { name: '申请访问' }).click()
  await drawer.getByRole('button', { name: '连接服务' }).waitFor()
  return drawer
}

it.each(['CreateSpaceInvite', 'ConnectService'])('宿主会话失效时丢弃 %s 的成功回执', async (method) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await holdS2(page, method)
    if (method === 'CreateSpaceInvite') {
      await openS2Space(page)
      await page.getByRole('button', { name: '生成加入码' }).click()
      await page.getByRole('dialog', { name: '空间加入码' }).getByRole('button', { name: '生成加入码' }).click()
    } else {
      const drawer = await openVisitorService(page)
      await drawer.getByRole('button', { name: '连接服务' }).click()
    }
    await expectHeldS2(page, method)
    await page.evaluate((name) => {
      new MutationObserver(() => {
        if (Array.from(document.querySelectorAll('input')).some((input) => input.value === 'short-code') ||
            document.body.textContent?.includes('127.0.0.1:41235') || document.body.textContent?.includes('已建立本地连接。')) {
          window.browserFixture.staleReceiptVisible = true
        }
      }).observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true })
      window.browserFixture.setSession('ready', 'unverified')
      window.browserFixture.finishS2[name]!()
    }, method)
    await expect.poll(() => page.getByRole('button', { name: '创建或加入空间' }).count()).toBe(0)
    expect(await page.getByLabel('加入码', { exact: true }).count()).toBe(0)
    expect(await page.getByText('127.0.0.1:41235', { exact: true }).count()).toBe(0)
    expect(await page.getByText('已建立本地连接。').count()).toBe(0)
    expect(await page.evaluate(() => window.browserFixture.staleReceiptVisible)).toBeUndefined()
  }, { s2: 'registered', controlS2Clock: true })
})

it.each(['device', 'space', 'expiry'])('加入码在 %s 失效后移除且不可复制', async (cause) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await openS2Space(page)
    await page.getByRole('button', { name: '生成加入码' }).click()
    const dialog = page.getByRole('dialog', { name: '空间加入码' })
    if (cause === 'expiry') await page.evaluate(() => {
      window.browserFixture.inviteExpiresAt = new Date(Date.now() + 500).toISOString()
    })
    await dialog.getByRole('button', { name: '生成加入码' }).click()
    const code = dialog.getByLabel('加入码', { exact: true })
    await code.waitFor()
    expect(await code.inputValue()).toBe('short-code')
    if (cause === 'expiry') {
      const copy = dialog.getByRole('button', { name: '复制加入码' })
      await copy.focus()
      await page.clock.setSystemTime(new Date(await page.evaluate(() => Date.now() + 500)))
      await page.keyboard.press('Enter')
      await dialog.getByText('空间加入码已过期。').waitFor()
      await page.clock.runFor(500)
    } else {
      await page.evaluate((kind) => {
        if (kind === 'device') window.browserFixture.setRegistration({ state: 'registered', deviceRef: 'replacement-device' })
        window.browserFixture.clearSpaces()
      }, cause)
      await page.clock.runFor(3000)
    }
    await expect.poll(() => code.count()).toBe(0)
    expect(await dialog.getByRole('button', { name: '复制加入码' }).count()).toBe(0)
    if (cause === 'expiry') await expectFocus(dialog.getByRole('button', { name: '生成加入码' }))
  }, { s2: 'registered', controlS2Clock: true })
})

it.each(['space', 'expiry'])('签发回执到达时加入码已因 %s 失效', async (cause) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await openS2Space(page)
    await page.getByRole('button', { name: '生成加入码' }).click()
    const dialog = page.getByRole('dialog', { name: '空间加入码' })
    const generate = dialog.getByRole('button', { name: '生成加入码' })
    await holdS2(page, 'CreateSpaceInvite')
    await generate.click()
    await expectHeldS2(page, 'CreateSpaceInvite')
    if (cause === 'space') {
      await page.evaluate(() => window.browserFixture.clearSpaces())
      await page.clock.runFor(3000)
      await dialog.getByText('当前无法为此空间生成加入码。').waitFor()
    } else {
      await page.evaluate(() => { window.browserFixture.inviteExpiresAt = new Date(Date.now()).toISOString() })
    }
    const spaceReads = await page.evaluate(() => window.browserFixture.s2Calls.filter(({ method }) => method === 'ListSpaces').length)
    await page.evaluate(() => window.browserFixture.finishS2.CreateSpaceInvite!())
    await expect.poll(() => page.evaluate(() => window.browserFixture.s2Calls.filter(({ method }) => method === 'ListSpaces').length))
      .toBeGreaterThan(spaceReads)
    if (cause === 'expiry') await dialog.getByText('空间加入码已过期。').waitFor()
    expect(await dialog.getByLabel('加入码', { exact: true }).count()).toBe(0)
    expect(await dialog.getByRole('button', { name: '复制加入码' }).count()).toBe(0)
  }, { s2: 'registered', controlS2Clock: true })
})

it('慢服务列表不阻塞撤权，慢操作不阻塞设备冻结', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const drawer = await openVisitorService(page)
    await drawer.getByRole('button', { name: '连接服务' }).click()
    await drawer.getByRole('button', { name: '复制地址' }).waitFor()
    await holdS2(page, 'ListServices', 'ListGrants', 'DisconnectService')
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'ListServices')
    await expectHeldS2(page, 'ListGrants')
    await drawer.getByRole('button', { name: '断开连接' }).click()
    await expectHeldS2(page, 'DisconnectService')
    await page.evaluate(() => {
      window.browserFixture.revokeVisitorGrant()
      window.browserFixture.finishS2.ListGrants!()
    })
    await drawer.getByText('已撤销', { exact: true }).waitFor()
    expect(await drawer.getByRole('button', { name: '复制地址' }).count()).toBe(0)
    await page.evaluate(() => window.browserFixture.setRegistration({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
      previousFingerprint: 'before', currentFingerprint: 'after' }))
    await page.clock.runFor(3000)
    await drawer.getByRole('button', { name: '查看冻结详情' }).waitFor()
    await page.evaluate(() => window.browserFixture.finishS2.DisconnectService!())
    expect(await drawer.getByText('已断开连接。').count()).toBe(0)
  }, { s2: 'registered', controlS2Clock: true })
})

it.each([
  { scope: 'own', reason: 'REASON_ACCOUNT_KEY_FROZEN', delayed: 'ListSpaceServices', notice: '账号主密钥已变更，联机业务已冻结。' },
  { scope: 'space', reason: 'REASON_DEVICE_REVOKED', delayed: 'ListServices', notice: '请先在工作区登记这台设备。' },
] as const)('复审：$scope 服务列表的 $reason 即时清除连接', async ({ scope, reason, delayed, notice }) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const drawer = await openVisitorService(page)
    await drawer.getByRole('button', { name: '连接服务' }).click()
    await drawer.getByRole('button', { name: '复制地址' }).waitFor()
    await holdS2(page, delayed, 'GetS2Registration')
    await page.evaluate((failure) => { window.browserFixture.serviceFailure = failure }, { scope, reason })
    await page.clock.runFor(3000)
    await expectHeldS2(page, delayed)
    await expectHeldS2(page, 'GetS2Registration')
    await drawer.getByText(notice, { exact: true }).waitFor()
    expect(await drawer.getByRole('button', { name: '复制地址' }).count()).toBe(0)
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await page.evaluate((method) => window.browserFixture.finishS2[method]!(), delayed)
    await drawer.getByText(notice, { exact: true }).waitFor()
    expect(await drawer.getByText('127.0.0.1:41235', { exact: true }).count()).toBe(0)
  }, { s2: 'registered', controlS2Clock: true })
})

it.each(['invite-receipt', 'connection-receipt', 'invite-copy', 'connection-copy'])('复审：%s 复核最新 S2 登记', async (action) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const invite = action.startsWith('invite')
    const copying = action.endsWith('copy')
    const method = invite ? 'CreateSpaceInvite' : 'ConnectService'
    const hostRegistration = invite
      ? { state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN', previousFingerprint: 'before', currentFingerprint: 'after' } as const
      : { state: 'registered', deviceRef: 'replacement-device' } as const
    let panel: Locator
    if (invite) {
      await openS2Space(page)
      await page.getByRole('button', { name: '生成加入码' }).click()
      panel = page.getByRole('dialog', { name: '空间加入码' })
    } else panel = await openVisitorService(page)
    if (!copying) await holdS2(page, method)
    await panel.getByRole('button', { name: invite ? '生成加入码' : '连接服务' }).click()
    if (copying) {
      await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
      const copy = panel.getByRole('button', { name: invite ? '复制加入码' : '复制地址' })
      await copy.waitFor()
      await page.evaluate(async (value) => {
        await navigator.clipboard.writeText('保留剪贴板')
        window.browserFixture.setRegistration(value)
      }, hostRegistration)
      await copy.click()
    } else {
      await expectHeldS2(page, method)
      await page.evaluate(({ name, value }) => {
        new MutationObserver(() => {
          if (Array.from(document.querySelectorAll('input')).some((input) => input.value === 'short-code') ||
              document.body.textContent?.includes('127.0.0.1:41235') || document.body.textContent?.includes('已建立本地连接。')) {
            window.browserFixture.staleReceiptVisible = true
          }
        }).observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true })
        window.browserFixture.setRegistration(value)
        window.browserFixture.finishS2[name]!()
      }, { name: method, value: hostRegistration })
    }
    if (invite) await panel.getByText('账号主密钥已变更，联机业务已冻结。', { exact: true }).waitFor()
    else await expect.poll(() => panel.getByRole('button', { name: '连接服务' }).count()).toBe(0)
    expect(await panel.getByLabel('加入码', { exact: true }).count()).toBe(0)
    expect(await panel.getByText('127.0.0.1:41235', { exact: true }).count()).toBe(0)
    expect(await panel.getByText('已建立本地连接。').count()).toBe(0)
    if (copying) expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('保留剪贴板')
    else expect(await page.evaluate(() => window.browserFixture.staleReceiptVisible)).toBeUndefined()
  }, { s2: 'registered', controlS2Clock: true })
})

it('复审：较早的登记查询在管理员确认并重试后到达', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await holdS2(page, 'GetS2Registration')
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    const countReads = () => page.evaluate(() => window.browserFixture.s2Calls.filter(({ method }) => method === 'GetS2Registration').length)
    const beforeRetry = await countReads()
    await page.evaluate(() => window.browserFixture.confirmAccountKey())
    await dialog.getByRole('button', { name: '重试登记' }).click()
    await dialog.getByText('设备登记成功。').waitFor()
    const afterRetry = await countReads()
    expect(afterRetry).toBeGreaterThan(beforeRetry)
    await page.clock.runFor(3000)
    await expect.poll(countReads).toBeGreaterThan(afterRetry)
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: '空间信息' }).click()
    await page.getByRole('dialog', { name: '空间信息' }).getByText('暂无联机服务').waitFor()
  }, { s2: 'frozen', controlS2Clock: true })
})

it('复审：空间表单播报登记读取失败', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await page.getByRole('button', { name: '创建或加入空间' }).click()
    const dialog = page.getByRole('dialog', { name: '创建或加入空间' })
    for (const { tab, label, action } of [
      { tab: '创建', label: '空间名称', action: '创建空间' },
      { tab: '加入', label: '邀请码', action: '加入空间' },
    ]) {
      await dialog.getByRole('tab', { name: tab, exact: true }).click()
      await dialog.getByLabel(label).fill('测试')
      await dialog.getByRole('button', { name: action, exact: true }).click()
      await expect.poll(() => dialog.getByRole('status').textContent()).toBe('暂时无法检查设备登记状态。')
    }
  }, { s2: 'registered', failRegistration: true })
})

it('复审：冻结卸载中继表单后焦点留在浮层', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const capsule = page.getByRole('button', { name: '联机状态' })
    await capsule.click()
    const dialog = page.getByRole('dialog', { name: '联机状态' })
    const relay = dialog.getByLabel('自建中继地址')
    await relay.fill('tcp://relay.example.test:11010')
    await dialog.getByRole('button', { name: '切换中继' }).click()
    await dialog.getByText('tcp://relay.example.test:11010', { exact: true }).waitFor()
    await relay.focus()
    await page.evaluate(() => window.browserFixture.setRegistration({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
      previousFingerprint: 'before', currentFingerprint: 'after' }))
    await page.clock.runFor(3000)
    await relay.waitFor({ state: 'detached' })
    await expectFocus(dialog.getByRole('group', { name: '当前中继设置' }))
    await page.keyboard.press('Escape')
    await expectFocus(capsule)
  }, { s2: 'registered', controlS2Clock: true })
})

it.each(['click', 'receipt', 'connection'])('连接服务在 %s 复核有效截止', async (phase) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await page.evaluate((kind) => {
      const expiry = new Date(Date.now() + 500).toISOString()
      if (kind === 'connection') window.browserFixture.connectionHardExp = expiry
      else window.browserFixture.grantHardExp = expiry
    }, phase)
    const drawer = await openVisitorService(page)
    const connect = drawer.getByRole('button', { name: '连接服务' })
    if (phase !== 'click') {
      await holdS2(page, 'ConnectService')
      await connect.click()
      await expectHeldS2(page, 'ConnectService')
    }
    await page.clock.setSystemTime(new Date(await page.evaluate(() => Date.now() + 500)))
    if (phase === 'click') await connect.click()
    else await page.evaluate(() => window.browserFixture.finishS2.ConnectService!())
    await drawer.getByText('此授权已到固定截止时间。').waitFor()
    expect(await drawer.getByText('已建立本地连接。').count()).toBe(0)
    expect(await drawer.getByRole('button', { name: '复制地址' }).count()).toBe(0)
    expect(await page.evaluate(() => window.browserFixture.s2Calls.filter(({ method }) => method === 'ConnectService')))
      .toHaveLength(phase === 'click' ? 0 : 1)
  }, { s2: 'registered', controlS2Clock: true })
})

it('首次登记读取失败时显示错误，抽屉重试可恢复', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('dialog', { name: '空间信息' })
    await drawer.getByText('暂时无法检查设备登记状态。').waitFor()
    expect(await drawer.getByText('暂无联机服务').count()).toBe(0)
    await page.evaluate(() => { window.browserFixture.failRegistration = false })
    await drawer.getByRole('button', { name: '重试加载' }).click()
    await drawer.getByText('暂无联机服务').waitFor()
  }, { s2: 'registered', failRegistration: true })
})

it.each([false, true])('恢复默认中继后保留浮层内键盘焦点（fallback=%s）', async (fallbackPopover) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const capsule = page.getByRole('button', { name: '联机状态' })
    await capsule.click()
    const status = page.getByRole('dialog', { name: '联机状态' })
    const field = status.getByLabel('自建中继地址')
    await field.fill('tcp://relay.example.test:11010')
    await status.getByRole('button', { name: '切换中继' }).click()
    const reset = status.getByRole('button', { name: '恢复默认' })
    await expect.poll(() => reset.getAttribute('aria-disabled')).toBe('false')
    await reset.focus()
    await page.keyboard.press('Enter')
    await status.getByText('默认设置', { exact: true }).waitFor()
    await expectFocus(status.getByRole('button', { name: '切换中继' }))
    await page.keyboard.press('Escape')
    await expectFocus(capsule)
  }, { s2: 'registered', fallbackPopover })
})

it.each(['invite-receipt', 'connection-receipt', 'invite-copy', 'connection-copy'])('登记复核在途时 S1 失效：%s', async (action) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const invite = action.startsWith('invite')
    const copying = action.endsWith('copy')
    let panel: Locator
    if (invite) {
      await openS2Space(page)
      await page.getByRole('button', { name: '生成加入码' }).click()
      panel = page.getByRole('dialog', { name: '空间加入码' })
    } else panel = await openVisitorService(page)
    const submit = panel.getByRole('button', { name: invite ? '生成加入码' : '连接服务' })
    const copy = panel.getByRole('button', { name: invite ? '复制加入码' : '复制地址' })
    if (copying) {
      await submit.click()
      await copy.waitFor()
      await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
      await page.evaluate(() => navigator.clipboard.writeText('保留剪贴板'))
    }
    await holdS2(page, 'GetS2Registration')
    await (copying ? copy : submit).click()
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate((watchReceipt) => {
      if (watchReceipt) {
        new MutationObserver(() => {
          if (Array.from(document.querySelectorAll('input')).some((input) => input.value === 'short-code') ||
              document.body.textContent?.includes('127.0.0.1:41235')) window.browserFixture.staleReceiptVisible = true
        }).observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true })
      }
      window.browserFixture.setSession('ready', 'unverified')
      window.browserFixture.finishS2.GetS2Registration!()
    }, !copying)
    await expect.poll(() => page.getByRole('button', { name: '创建或加入空间' }).count()).toBe(0)
    if (copying) expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('保留剪贴板')
    else expect(await page.evaluate(() => window.browserFixture.staleReceiptVisible)).toBeUndefined()
  }, { s2: 'registered', controlS2Clock: true })
})

it.each([
  ...['invite-receipt', 'connection-receipt', 'invite-copy', 'connection-copy'].flatMap((action) =>
    (['failure', 'match'] as const).map((laterRead) => ({ action, laterRead }))),
  { action: 'invite-receipt', laterRead: 'failure-then-match' },
])('敏感结果在最终提交前核对较新登记查询（$action / $laterRead）', async ({ action, laterRead }) => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const invite = action.startsWith('invite')
    const copying = action.endsWith('copy')
    const fails = laterRead !== 'match'
    const recoversBeforeCommit = laterRead === 'failure-then-match'
    let panel: Locator
    if (invite) {
      await openS2Space(page)
      await page.getByRole('button', { name: '生成加入码' }).click()
      panel = page.getByRole('dialog', { name: '空间加入码' })
    } else panel = await openVisitorService(page)
    const submit = panel.getByRole('button', { name: invite ? '生成加入码' : '连接服务' })
    const copy = panel.getByRole('button', { name: invite ? '复制加入码' : '复制地址' })
    const payload = invite ? 'short-code' : '127.0.0.1:41235'
    const visible = invite ? panel.getByLabel('加入码', { exact: true }) : panel.getByText(payload, { exact: true })
    if (copying) {
      await submit.click()
      await copy.waitFor()
      await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
      await page.evaluate(() => navigator.clipboard.writeText('保留剪贴板'))
    }
    await holdS2(page, 'GetS2Registration')
    await (copying ? copy : submit).click()
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => {
      window.browserFixture.holdS2.push('GetSnapshot')
      window.browserFixture.finishS2.GetS2Registration!()
    })
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate((fail) => {
      window.browserFixture.failRegistration = fail
      window.browserFixture.holdS2.push('GetS2Registration')
    }, fails)
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    const checkFailure = panel.getByRole('alert').filter({ hasText: '暂时无法检查设备登记状态。' })
    async function recoverRegistration() {
      await page.evaluate(() => { window.browserFixture.failRegistration = false })
      await page.clock.runFor(3000)
      await checkFailure.waitFor({ state: 'hidden' })
    }
    if (recoversBeforeCommit) {
      await checkFailure.waitFor()
      await recoverRegistration()
    }
    await page.evaluate(() => window.browserFixture.finishS2.GetSnapshot!())
    if (fails) {
      if (recoversBeforeCommit) {
        await panel.getByRole('alert').filter({ hasText: '设备登记已失效，请重新登记。' }).waitFor()
      } else await checkFailure.waitFor()
      await visible.waitFor({ state: 'detached' })
      if (!recoversBeforeCommit) {
        await page.evaluate(() => { window.browserFixture.failRegistration = false })
        await page.clock.runFor(3000)
        await expect.poll(() => panel.getByRole('button', {
          name: invite ? '生成加入码' : copying ? '断开连接' : '连接服务',
        }).getAttribute('aria-disabled', { timeout: 250 }).catch(() => undefined)).toBe('false')
      }
      if (invite || !copying) expect(await visible.count()).toBe(0)
      if (copying) {
        expect(await panel.getByText(invite ? '已复制加入码。' : '已复制连接地址。', { exact: true }).count()).toBe(0)
        expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('保留剪贴板')
      } else if (!invite) expect(await panel.getByText('已建立本地连接。', { exact: true }).count()).toBe(0)
    } else {
      await visible.waitFor()
      if (copying) {
        await panel.getByText(invite ? '已复制加入码。' : '已复制连接地址。', { exact: true }).waitFor()
        expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(payload)
      }
    }
  }, { s2: 'registered', controlS2Clock: true })
})

it('登记成功后的撤销会更新仍打开的冻结弹窗', async () => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await page.evaluate(() => window.browserFixture.confirmAccountKey())
    await dialog.getByRole('button', { name: '重试登记' }).click()
    const success = dialog.getByText('设备登记成功。', { exact: true })
    await success.waitFor()
    await page.evaluate(() => {
      window.browserFixture.setRegistration({ state: 'unregistered' })
      window.browserFixture.registrationFailureReason = 'REASON_DEVICE_REVOKED'
    })
    await page.clock.runFor(3000)
    await dialog.getByRole('button', { name: '重试登记' }).waitFor()
    expect(await success.count()).toBe(0)
    await dialog.getByRole('alert').filter({ hasText: '这台设备的登记已撤销，请重新登记。' }).waitFor()
    await page.evaluate(() => {
      delete window.browserFixture.registrationFailureReason
      window.browserFixture.setRegistration({ state: 'registered', deviceRef: 'this-device' })
    })
    await page.clock.runFor(3000)
    await dialog.getByRole('button', { name: '完成' }).waitFor()
    expect(await success.count()).toBe(0)
  }, { s2: 'frozen', controlS2Clock: true })
})

it('登记回执冻结时保留指纹，即使登记查询失败', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    const register = page.getByRole('button', { name: '登记设备' })
    await register.waitFor()
    await page.evaluate(() => {
      window.browserFixture.setRegistration({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
        previousFingerprint: 'receipt-old', currentFingerprint: 'receipt-new' })
      window.browserFixture.failRegistration = true
    })
    await register.click()
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await dialog.getByText('receipt-old', { exact: true }).waitFor()
    await dialog.getByText('receipt-new', { exact: true }).waitFor()
    await page.clock.runFor(3000)
    expect(await dialog.getByText('receipt-new', { exact: true }).count()).toBe(1)
  }, { s2: 'unregistered', controlS2Clock: true })
})

it.each(['指纹更新', '仅原因', '相同指纹'])('第二次 S1 确认期间的新冻结阻止旧登记恢复权限（%s）', async (receipt) => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    const fingerprints = receipt === '指纹更新'
      ? { previousFingerprint: 'new-fingerprint', currentFingerprint: 'latest-fingerprint' }
      : { previousFingerprint: 'old-fingerprint', currentFingerprint: 'new-fingerprint' }
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await dialog.getByText('new-fingerprint', { exact: true }).waitFor()
    await page.evaluate(() => window.browserFixture.confirmAccountKey())
    await holdS2(page, 'GetS2Registration')
    await dialog.getByRole('button', { name: '重试登记' }).click()
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => {
      window.browserFixture.holdS2.push('GetSnapshot')
      window.browserFixture.finishS2.GetS2Registration!()
    })
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate(({ fingerprints, reasonOnly }) => {
      const fixture = window.browserFixture
      fixture.setRegistration({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN', ...fingerprints })
      if (reasonOnly) fixture.registrationFailureReason = 'REASON_ACCOUNT_KEY_FROZEN'
      fixture.holdS2.push('GetS2Registration')
    }, { fingerprints, reasonOnly: receipt === '仅原因' })
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await dialog.getByText(fingerprints.currentFingerprint, { exact: true }).waitFor()
    await page.evaluate(() => window.browserFixture.finishS2.GetSnapshot!())
    await expect.poll(() => dialog.getByRole('button', { name: /重试登记|完成/ }).getAttribute('aria-disabled')).toBe('false')
    expect(await dialog.locator('.s2-fingerprints dd').allTextContents()).toEqual([
      fingerprints.previousFingerprint, fingerprints.currentFingerprint,
    ])
    expect(await dialog.getByText('设备登记成功。').count()).toBe(0)
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    await drawer.getByRole('button', { name: '查看冻结详情' }).waitFor()
    expect(await drawer.getByRole('button', { name: '开放服务' }).count()).toBe(0)
  }, { s2: 'frozen', controlS2Clock: true })
})

const registrationConflicts = [
  { label: '未登记', registration: { state: 'unregistered' }, message: '设备登记已失效，请重新登记。' },
  { label: '未授权', reason: 'REASON_DEVICE_AUTH_REQUIRED', message: '请先登记这台设备。' },
  { label: '登记失效', reason: 'REASON_DEVICE_AUTH_INVALID', message: '设备登记已失效，请重新登记。' },
  { label: '登记撤销', reason: 'REASON_DEVICE_REVOKED', message: '这台设备的登记已撤销，请重新登记。' },
  { label: '设备替换', registration: { state: 'registered', deviceRef: 'replacement-device' }, message: '设备登记已失效，请重新登记。' },
  { label: '查询失败', readFailed: true, message: '暂时无法检查设备登记状态。' },
] satisfies { label: string; registration?: S2Registration; reason?: S2Reason; readFailed?: boolean; message: string }[]

it.each(registrationConflicts.flatMap((receipt) => (['unregistered', 'frozen'] as const).map((initial) => ({
  ...receipt, initial, attempt: initial === 'frozen' ? '冻结后重试' : '首次登记',
}))))('主动复核后拒绝旧成功（$attempt / $label）', async (receipt) => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    const retrying = receipt.initial === 'frozen'
    if (retrying) {
      await page.getByRole('button', { name: '查看冻结详情' }).click()
      await page.evaluate(() => window.browserFixture.confirmAccountKey())
    }
    const surface = retrying ? page.getByRole('dialog', { name: '账号主密钥变更' })
      : page.getByRole('region', { name: '联机设备登记' })
    const submit = surface.getByRole('button', { name: retrying ? '重试登记' : '登记设备' })
    await submit.waitFor()
    await holdS2(page, 'GetS2Registration')
    await submit.click()
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => {
      window.browserFixture.holdS2.push('GetSnapshot')
      window.browserFixture.finishS2.GetS2Registration!()
    })
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate(({ registration, reason, readFailed }) => {
      const fixture = window.browserFixture
      if (registration) fixture.setRegistration(registration)
      fixture.registrationFailureReason = reason
      fixture.failRegistration = Boolean(readFailed)
      fixture.holdS2.push('GetS2Registration')
    }, receipt)
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await page.evaluate(() => window.browserFixture.finishS2.GetSnapshot!())
    const feedback = surface.getByRole('alert').filter({ hasText: receipt.message })
    await feedback.waitFor()
    expect(await feedback.textContent()).toBe(receipt.message)
    expect(await surface.getByText('设备登记成功。', { exact: true }).count()).toBe(0)
    if (retrying) {
      expect(await surface.locator('.s2-fingerprints dd').allTextContents()).toEqual(['old-fingerprint', 'new-fingerprint'])
      await page.keyboard.press('Escape')
    }
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    await drawer.waitFor()
    expect(await drawer.getByRole('button', { name: '开放服务' }).count()).toBe(0)
  }, { s2: receipt.initial, controlS2Clock: true })
})

it.each(['未登记', '登记撤销'])('登记成功后仍接收稍后返回的较新轮询（%s）', async (receipt) => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await page.evaluate(() => window.browserFixture.confirmAccountKey())
    await holdS2(page, 'GetS2Registration')
    await dialog.getByRole('button', { name: '重试登记' }).click()
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => {
      window.browserFixture.holdS2.push('GetSnapshot')
      window.browserFixture.finishS2.GetS2Registration!()
    })
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate((revoked) => {
      const fixture = window.browserFixture
      fixture.setRegistration({ state: 'unregistered' })
      if (revoked) fixture.registrationFailureReason = 'REASON_DEVICE_REVOKED'
      fixture.holdS2.push('GetS2Registration')
    }, receipt === '登记撤销')
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => window.browserFixture.finishS2.GetSnapshot!())
    await dialog.getByRole('button', { name: '完成' }).click()
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    const openService = drawer.getByRole('button', { name: '开放服务' })
    await openService.waitFor()
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await openService.waitFor({ state: 'detached' })
    const notice = receipt === '登记撤销' ? '这台设备的登记已撤销，请重新登记。' : '请先在工作区登记这台设备。'
    await drawer.getByText(notice, { exact: true }).waitFor()
  }, { s2: 'frozen', controlS2Clock: true })
})

it('主动复核读取到更新的已登记状态后允许重试成功', async () => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    await dialog.getByText('new-fingerprint', { exact: true }).waitFor()
    await holdS2(page, 'GetS2Registration')
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => {
      window.browserFixture.confirmAccountKey()
      window.browserFixture.holdS2.push('GetSnapshot')
    })
    await dialog.getByRole('button', { name: '重试登记' }).click()
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await page.evaluate(() => {
      window.browserFixture.holdS2.push('GetS2Registration')
      window.browserFixture.finishS2.GetSnapshot!()
    })
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => window.browserFixture.holdS2.push('GetSnapshot'))
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate(() => window.browserFixture.holdS2.push('GetS2Registration'))
    await page.clock.runFor(3000)
    await expectHeldS2(page, 'GetS2Registration')
    await page.evaluate(() => window.browserFixture.finishS2.GetS2Registration!())
    await page.evaluate(() => window.browserFixture.finishS2.GetSnapshot!())
    await expect.poll(() => dialog.getByRole('button', { name: /重试登记|完成/ }).getAttribute('aria-disabled')).toBe('false')
    expect(await dialog.getByText('设备登记成功。').count()).toBe(1)
    await dialog.getByRole('button', { name: '完成' }).click()
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    await drawer.getByRole('button', { name: '开放服务' }).waitFor()
  }, { s2: 'frozen', controlS2Clock: true })
})

it.each([false, true])('第四轮：冻结原因先到时保留已确认指纹（有更新冻结=%s）', async (newerFreeze) => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    const register = page.getByRole('button', { name: '登记设备' })
    await register.waitFor()
    await page.evaluate(() => {
      window.browserFixture.setRegistration({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
        previousFingerprint: 'receipt-old', currentFingerprint: 'receipt-new' })
      window.browserFixture.holdS2.push('GetSnapshot')
    })
    await register.click()
    await expectHeldS2(page, 'GetSnapshot')
    await page.evaluate(() => { window.browserFixture.registrationFailureReason = 'REASON_ACCOUNT_KEY_FROZEN' })
    await page.clock.runFor(3000)
    await page.getByRole('button', { name: '查看冻结详情' }).click()
    const dialog = page.getByRole('dialog', { name: '账号主密钥变更' })
    expect(await dialog.getByText('等待获取', { exact: true }).count()).toBe(2)
    if (newerFreeze) {
      await page.evaluate(() => {
        window.browserFixture.setRegistration({ state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
          previousFingerprint: 'latest-old', currentFingerprint: 'latest-new' })
        delete window.browserFixture.registrationFailureReason
      })
      await page.clock.runFor(3000)
      await dialog.getByText('latest-new', { exact: true }).waitFor()
    }
    await page.evaluate(() => window.browserFixture.finishS2.GetSnapshot!())
    await expect.poll(() => dialog.getByRole('button', { name: '重试登记' }).getAttribute('aria-disabled')).toBe('false')
    const prefix = newerFreeze ? 'latest' : 'receipt'
    expect(await dialog.locator('.s2-fingerprints dd').allTextContents()).toEqual([`${prefix}-old`, `${prefix}-new`])
  }, { s2: 'unregistered', controlS2Clock: true })
})

it('第四轮：停靠抽屉的复制按钮移除后将焦点交给服务面板', async () => {
  await withDesktop({ width: 1160, height: 780 }, async (page) => {
    await openS2Space(page, true)
    await page.clock.runFor(100)
    await expectFocus(page.getByRole('button', { name: '创建或加入空间' }))
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    await drawer.getByRole('button', { name: '申请访问' }).click()
    await drawer.getByRole('button', { name: '连接服务' }).click()
    const copy = drawer.getByRole('button', { name: '复制地址' })
    await copy.focus()
    await expectFocus(copy)
    await page.evaluate(() => window.browserFixture.revokeVisitorGrant())
    await page.clock.runFor(3000)
    await copy.waitFor({ state: 'detached' })
    await drawer.getByText('已撤销', { exact: true }).waitFor()
    await expectFocus(drawer.getByRole('region', { name: '联机服务操作' }))
  }, { s2: 'registered', controlS2Clock: true })
})

it('两个服务列表都加载完成后才显示空态', async () => {
  await withDesktop({ width: 1000, height: 820 }, async (page) => {
    await openS2Space(page)
    await holdS2(page, 'ListSpaceServices')
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('dialog', { name: '空间信息' })
    await expectHeldS2(page, 'ListSpaceServices')
    await page.clock.runFor(100)
    expect(await drawer.getByText('正在加载联机服务…').count()).toBe(1)
    expect(await drawer.getByText('暂无联机服务').count()).toBe(0)
    await page.evaluate(() => window.browserFixture.finishS2.ListSpaceServices!())
    await drawer.getByText('暂无联机服务').waitFor()
    expect(await drawer.getByText('正在加载联机服务…').count()).toBe(0)
  }, { s2: 'registered', controlS2Clock: true })
})

it('首次打开联机服务前后台撤权，服务列表为空仍提示一次', async () => {
  await withDesktop({ width: 960, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '设置', exact: true }).click()
    const settings = page.getByRole('dialog', { name: '设置' })
    await settings.getByRole('tab', { name: '联机与传输' }).click()
    const toggle = settings.getByRole('switch', { name: '系统组网' })
    await toggle.click()
    await expect.poll(() => toggle.getAttribute('aria-checked')).toBe('true')

    const reads = (name: string) => page.evaluate((method) =>
      window.browserFixture.s2Calls.filter((call) => call.method === method).length, name)
    const pollGrants = async () => {
      const before = await reads('ListGrants')
      await page.clock.runFor(3000)
      await expect.poll(() => reads('ListGrants')).toBeGreaterThan(before)
    }
    await page.evaluate(() => window.browserFixture.grants.push({
      state: 'approved', grantId: 'my-grant', resourceRef: 'their-service', sourceId: 'game',
      visitorDeviceRef: 'this-device', hardExp: window.browserFixture.grantHardExp,
    }))
    await pollGrants()
    await page.evaluate(() => window.browserFixture.revokeVisitorGrant())
    await pollGrants()
    const notice = '访问权限已失效，如需继续请重新申请'
    expect(await page.getByText(notice).count()).toBe(0)
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: '雪线空间' }).press('Enter')
    await page.getByRole('button', { name: '关联营地' }).press('Enter')
    expect(await reads('ListServices')).toBe(0)
    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('dialog', { name: '空间信息' })
    await drawer.getByText('暂无联机服务').waitFor()
    expect(await reads('ListServices')).toBeGreaterThan(0)
    const loss = drawer.getByRole('status').filter({ hasText: notice })
    await loss.waitFor()
    expect(await loss.locator('svg[aria-hidden=true]').count()).toBe(1)
    expect(await drawer.getByText(notice).count()).toBe(1)
  }, { ...s3Browser, controlS2Clock: true })
})

it('系统组网开关支持键盘，在胶囊和设置间共享会话状态，重启关闭', async () => {
  await withDesktop({ width: 1100, height: 780 }, async (page) => {
    const trigger = page.getByRole('button', { name: '联机状态' })
    await trigger.press('Enter')
    const panel = page.getByRole('dialog', { name: '联机状态' })
    const toggle = panel.getByRole('switch', { name: '系统组网' })
    await expect.poll(() => toggle.isEnabled()).toBe(true)
    await holdS2(page, 'SetSystemMesh')
    await toggle.press('Space')
    await expectHeldS2(page, 'SetSystemMesh')
    await panel.getByText('开启中…').waitFor()
    await expectFocus(toggle)
    await page.evaluate(() => window.browserFixture.finishS2.SetSystemMesh())
    await expect.poll(() => toggle.getAttribute('aria-checked')).toBe('true')
    expect(await panel.innerText()).not.toMatch(/TUN|fail-closed|Permit|PoP|systemd-resolved|REASON_|mesh_/i)
    await page.keyboard.press('Escape')
    await expectFocus(trigger)
    await page.getByRole('button', { name: '设置', exact: true }).press('Enter')
    const settings = page.getByRole('dialog', { name: '设置' })
    await settings.getByRole('tab', { name: '联机与传输' }).press('Enter')
    expect(await settings.getByRole('switch', { name: '系统组网' }).getAttribute('aria-checked')).toBe('true')
    await page.reload()
    await trigger.press('Enter')
    await expect.poll(() => toggle.isEnabled()).toBe(true)
    expect(await toggle.getAttribute('aria-checked')).toBe('false')
  }, s3Browser)
})

it('联机浮层内的开关离线后保留焦点并忽略操作', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '联机状态' })
    await trigger.click()
    const panel = page.getByRole('dialog', { name: '联机状态' })
    expect(await panel.evaluate((element) => element.matches(':popover-open'))).toBe(true)
    await expectFocus(panel.getByRole('button', { name: '关闭联机状态' }))
    const toggle = panel.getByRole('switch', { name: '系统组网' })
    await expect.poll(() => toggle.isEnabled()).toBe(true)
    await toggle.focus()
    await expectFocus(toggle)
    await watchFocusLoss(panel)
    expect(await toggle.isEnabled()).toBe(true)
    const checked = await toggle.getAttribute('aria-checked')
    await page.evaluate(() => window.browserFixture.setReadiness({ service: 'degraded' }))
    await expect.poll(() => toggle.getAttribute('aria-disabled')).toBe('true')
    await expectBusyControl(page, toggle, { kind: 'switch', checked })
    expect(await panel.evaluate((element) => element.contains(document.activeElement))).toBe(true)
    expect(await page.evaluate(() => window.browserFixture.lostFocus)).toBe(false)

    // Move focus inside the native popover before its queued opening toggle fires.
    await page.keyboard.press('Escape')
    await panel.waitFor({ state: 'hidden' })
    await trigger.evaluate(async (button: HTMLButtonElement) => {
      const popover = document.getElementById(button.getAttribute('aria-controls')!)!
      const opened = new Promise<void>((resolve) => {
        popover.addEventListener('toggle', () => resolve(), { once: true })
      })
      button.click()
      popover.querySelector<HTMLElement>('[role="switch"]')!.focus()
      await opened
    })
    await expectFocus(toggle)
    await page.keyboard.press('Enter')
    expect(await toggle.getAttribute('aria-checked')).toBe(checked)
  }, s3Browser)
})

it.each([
  { label: '正在检查服务', readiness: { checking: true } },
  { label: '连接已断开', readiness: { service: 'degraded' } },
  { label: '本地组件异常', readiness: { localCore: 'error' } },
] satisfies { label: string; readiness: Partial<Readiness> }[])('$label 时设置和联机浮层均阻止改写联机偏好', async ({ readiness }) => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const capsule = page.getByRole('button', { name: '联机状态' })
    const popover = page.getByRole('dialog', { name: '联机状态' })
    const switchName = '系统组网'
    const capsuleSwitch = popover.getByRole('switch', { name: switchName })
    await capsule.click()
    expect(await capsuleSwitch.getAttribute('aria-checked')).toBe('false')
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })
    const savedPreferences = () => page.evaluate((key) => localStorage.getItem(key), preferenceKey)
    const saved = await savedPreferences()
    expect(saved ?? '').not.toContain('allowGameConnections')

    await page.getByRole('button', { name: '设置', exact: true }).click()
    const settings = page.getByRole('dialog', { name: '设置' })
    await settings.getByRole('tab', { name: '联机与传输' }).click()
    const settingsSwitch = settings.getByRole('switch', { name: switchName })
    expect(await settingsSwitch.isEnabled()).toBe(true)
    await settingsSwitch.focus()
    await page.evaluate((value) => window.browserFixture.setReadiness(value), readiness)
    await expect.poll(() => settingsSwitch.getAttribute('aria-disabled'), { timeout: 2000 }).toBe('true')
    await expectFocus(settingsSwitch)
    await page.keyboard.press('Space')
    await settingsSwitch.click({ force: true })
    expect(await settingsSwitch.getAttribute('aria-checked')).toBe('false')
    expect(await settings.getByRole('switch', { name: '下载完成提醒' }).isEnabled()).toBe(true)

    await page.keyboard.press('Escape')
    await settings.waitFor({ state: 'detached' })
    await capsule.click()
    expect(await popover.getByText('联机运行中', { exact: true }).isVisible()).toBe(true)
    expect(await capsuleSwitch.getAttribute('aria-disabled')).toBe('true')
    await capsuleSwitch.click({ force: true })
    await page.keyboard.press('Enter')
    expect(await capsuleSwitch.getAttribute('aria-checked')).toBe('false')
    expect(await savedPreferences()).toBe(saved)
  }, s3Browser)
})
