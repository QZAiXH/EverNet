// @vitest-environment node
/// <reference types="node" />
import { globSync } from 'node:fs'
import { readFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import type { Server } from 'node:http'
import { once } from 'node:events'
import { homedir } from 'node:os'
import { delimiter, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { build } from 'esbuild'
import { chromium } from 'playwright-core'
import type { Browser, Locator, Page, ViewportSize } from 'playwright-core'
import { afterAll, beforeAll, expect, it } from 'vitest'
import type { Account, DeviceInfo, Readiness, S2Grant, S2NetworkStatus, S2Reason, S2Registration, S2Service, S2Space, S2SpaceInvite, Snapshot, VerificationState, WorkspaceData } from '@evernet/shared-ts'
import { executableChromiumPaths, launchFirstChromium, launchTimeout } from './chromium-launch.mjs'
import { preferenceKey } from './theme'

declare global {
  interface Window {
    browserFixture: {
      setReadiness(value: Partial<Readiness>): void
      setSession(state: Snapshot['sessionState'], verification?: 'verified' | 'unverified'): void
      setVerification(value: VerificationState | null): void
      setBackupState(value: Account['backupState']): void
      verificationCalls: string[]
      deletedDevices: string[]
      deviceReads: number
      holdNextDeviceRead: boolean
      finishDeviceRead?: (result: 'keep' | 'remove' | 'fail') => void
      recoveryClaims: number
      signInCalls: number
      signUpCalls: number
      tokenSignUpCalls: number
      rejectTokenSignUp?: () => void
      probes: string[]
      finishProbe?: () => void
      retryCalls: number
      rejectSignOut?: () => void
      resolveSignOut?: () => void
      signOutCalls: number
      lostFocus?: boolean
      nativeCancel?: boolean
      s2Calls: { method: string; args: unknown[] }[]
      confirmAccountKey(): void
      setRegistration(value: S2Registration): void
      failRegistration: boolean
      registrationFailureReason?: S2Reason
      serviceFailure?: { scope: 'own' | 'space'; reason: S2Reason }
      clearSpaces(): void
      inviteExpiresAt: string
      grantHardExp: string
      connectionHardExp: string
      revokeVisitorGrant(): void
      holdS2: string[]
      finishS2: Record<string, () => void>
      staleReceiptVisible?: boolean
    }
  }
}

const dist = new URL('../dist/', import.meta.url)
const chromiumPaths = findChromiumPaths()
const hookTimeout = 15_000 + Math.max(0, chromiumPaths.length - 1) * launchTimeout
let httpServer: Server | undefined
let browserStartup: Promise<Browser> | undefined
let origin: string

const populatedWorkspace: WorkspaceData = {
  spaces: [{
    id: 'trails', name: '山友',
    channels: [
      { id: 'lobby', name: '大厅' },
      { id: 'routes', name: '路线', messages: [{ id: 'm1', author: '阿川', text: '今晚一起看路线。' }] },
    ],
    members: [{ id: 'a', name: '阿川', online: true }, { id: 'b', name: '阿青', online: false }],
  }],
  directMessages: [{
    id: 'dm1', name: '阿青', unread: true,
    messages: [{ id: 'm2', author: '阿青', text: '周末见。' }],
    files: [{ id: 'f1', name: '路线.gpx', size: '4 KB' }],
  }],
}

function findChromiumPaths(): string[] {
  const chromeInApp = 'Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing'
  const caches = [
    join(homedir(), 'Library/Caches/ms-playwright'),
    join(process.env.XDG_CACHE_HOME ?? join(homedir(), '.cache'), 'ms-playwright'),
  ]
  if (process.env.LOCALAPPDATA) caches.push(join(process.env.LOCALAPPDATA, 'ms-playwright'))
  const cached = caches.flatMap((cwd) => globSync([
    `chromium-*/chrome-mac*/${chromeInApp}`,
    'chromium-*/chrome-linux*/chrome',
    'chromium-*/chrome-win*/chrome.exe',
    'chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell',
    'chromium_headless_shell-*/chrome-headless-shell-win*/chrome-headless-shell.exe',
  ], { cwd }).sort().reverse().map((path) => join(cwd, path)))
  const system = [
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
    '/Applications/Chromium.app/Contents/MacOS/Chromium',
    ...[process.env.PROGRAMFILES, process.env['PROGRAMFILES(X86)'], process.env.LOCALAPPDATA]
      .filter((path): path is string => Boolean(path))
      .map((path) => join(path, 'Google/Chrome/Application/chrome.exe')),
    ...(process.env.PATH ?? '').split(delimiter).filter(Boolean)
      .flatMap((dir) => ['chromium', 'chromium-browser', 'google-chrome', 'google-chrome-stable', 'chrome.exe']
        .map((name) => join(dir, name))),
  ]
  return executableChromiumPaths([process.env.CHROMIUM_PATH ?? '', chromium.executablePath(), ...cached, ...system])
}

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
    await drawer.getByLabel('本地目标').fill('127.0.0.1:25565')
    await drawer.getByRole('button', { name: '开放服务' }).click()
    await drawer.getByRole('button', { name: '共享到当前空间' }).click()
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

async function holdS2(page: Page, ...methods: string[]) {
  await page.evaluate((names) => window.browserFixture.holdS2.push(...names), methods)
}

async function expectHeldS2(page: Page, method: string) {
  await expect.poll(() => page.evaluate((name) => Boolean(window.browserFixture.finishS2[name]), method)).toBe(true)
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

beforeAll(async () => {
  const assets = new Map<string, { type: string; body: Buffer }>(await Promise.all([
    ['index.html', 'text/html; charset=utf-8'],
    ['styles.css', 'text/css'],
    ['app.js', 'text/javascript'],
    ['theme-init.js', 'text/javascript'],
  ].map(async ([file, type]) => {
    const body = await readFile(new URL(file, dist)).catch((cause: unknown) => {
      throw new Error(`Cannot read dist/${file}. Run npm run build before the Chromium tests.`, { cause })
    })
    return [`/${file}`, { type, body }] as const
  })))
  httpServer = createServer((request, response) => {
    const asset = assets.get(request.url === '/' ? '/index.html' : request.url ?? '')
    if (!asset) {
      response.writeHead(404).end()
      return
    }
    response.writeHead(200, { 'Content-Type': asset.type }).end(asset.body)
  }).listen(0, '127.0.0.1')
  await once(httpServer, 'listening')
  const address = httpServer.address()
  if (!address || typeof address === 'string') throw new Error('Expected a loopback TCP address')
  origin = `http://127.0.0.1:${address.port}`
  browserStartup = launchFirstChromium(chromiumPaths).then(({ browser, executablePath }) => {
    console.info(`Chromium ${browser.version()} (${executablePath})`)
    return browser
  })
  await browserStartup
}, hookTimeout)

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

afterAll(async () => {
  try {
    // The hook may end before launch settles. Close even a browser returned
    // after that deadline, and let beforeAll report any launch failure.
    const browser = await browserStartup?.catch(() => undefined)
    await browser?.close()
  } finally {
    const server = httpServer
    if (server?.listening) {
      await new Promise<void>((resolve, reject) => server.close((error) => error ? reject(error) : resolve()))
    }
  }
}, hookTimeout)

async function withDesktop(viewport: ViewportSize, exercise: (page: Page) => Promise<void>, options: {
  offline?: boolean; loggedOut?: boolean; recoverOnRetry?: boolean; data?: WorkspaceData; fallbackPopover?: boolean
  readiness?: Partial<Readiness>; missingDefault?: boolean; sessionState?: Snapshot['sessionState']; firstDevice?: boolean
  registrationMode?: Snapshot['homeserver']['registrationMode']
  holdProbe?: boolean; controlDeviceReads?: boolean; holdTokenSignUp?: boolean
  s2?: 'registered' | 'unregistered' | 'frozen'; failRegistration?: boolean; controlS2Clock?: boolean; bootstrapOnly?: boolean
} = {}) {
  const browser = await browserStartup!
  const page = await browser.newPage({ viewport })
  page.setDefaultTimeout(2_000)
  const pageErrors: Error[] = []
  page.on('pageerror', (error) => pageErrors.push(error))
  try {
    if (options.controlDeviceReads || options.controlS2Clock) {
      await page.clock.install({ time: 0 })
      await page.clock.pauseAt(60_000)
    }
    await page.addInitScript(({ offline, loggedOut, recoverOnRetry, fallbackPopover, readiness, missingDefault, sessionState, firstDevice, registrationMode, holdProbe, controlDeviceReads, holdTokenSignUp, s2, failRegistration }) => {
      if (fallbackPopover) Reflect.deleteProperty(HTMLElement.prototype, 'showPopover')
      const recommended = 'https://recommended.example'
      const account = {
        mxid: '@browser-fixture:recommended.example', deviceId: 'BROWSER', displayName: '浏览器测试账号',
        verificationState: 'verified', isFirstDevice: !!firstDevice, crossSigningReady: true,
        recoveryState: 'disabled', backupState: 'disabled', needsRecoveryPrompt: !!firstDevice,
      } as const
      let devices = [
        { deviceId: 'BROWSER', displayName: '这台电脑', isCurrent: true, verified: true, lastSeenTs: null },
        { deviceId: 'OTHER', displayName: '另一台电脑', isCurrent: false, verified: false, lastSeenTs: null },
      ]
      let defaultUrl = missingDefault ? '' : recommended
      const snapshot: Snapshot = {
        checking: false, configuration: 'valid', localCore: 'healthy',
        service: offline ? 'degraded' : 'healthy', latencyMillis: 8,
        account: loggedOut ? null : account, sessionState: sessionState ?? 'ready', activeVerification: null,
        homeserver: { defaultUrl, effectiveUrl: defaultUrl, customUrl: '', displayName: '',
          accountRecoveryGuidance: '', registrationMode: registrationMode ?? 'open' },
        ...readiness,
      }
      function changeServer(customUrl: string) {
        snapshot.homeserver = { ...snapshot.homeserver, defaultUrl, customUrl, effectiveUrl: customUrl || defaultUrl,
          registrationMode: 'unknown' }
        snapshot.serverConfigInvalid = !snapshot.homeserver.effectiveUrl
        snapshot.service = snapshot.serverConfigInvalid ? 'error' : 'healthy'
        return { ...snapshot }
      }
      let registration: S2Registration = { state: 'registered', deviceRef: 'this-device' }
      if (s2 === 'unregistered') registration = { state: 'unregistered' }
      if (s2 === 'frozen') registration = { state: 'frozen', reason: 'REASON_ACCOUNT_KEY_FROZEN',
        previousFingerprint: 'old-fingerprint', currentFingerprint: 'new-fingerprint' }
      let network: S2NetworkStatus = { state: 'online', relayUrl: null }
      const spaces: S2Space[] = []
      const services: S2Service[] = []
      const grants: S2Grant[] = []
      window.browserFixture = {
        setReadiness: (value) => { Object.assign(snapshot, value) },
        setSession: (state, verificationState) => {
          snapshot.sessionState = state
          snapshot.account = verificationState ? { ...account, verificationState } : null
        },
        setVerification: (value) => { snapshot.activeVerification = value },
        setBackupState: (backupState) => {
          if (snapshot.account) snapshot.account = { ...snapshot.account, backupState }
        },
        verificationCalls: [],
        deletedDevices: [],
        deviceReads: 0,
        holdNextDeviceRead: Boolean(controlDeviceReads),
        recoveryClaims: 0,
        signInCalls: 0,
        signUpCalls: 0,
        tokenSignUpCalls: 0,
        probes: [],
        retryCalls: 0,
        signOutCalls: 0,
        s2Calls: [],
        confirmAccountKey: () => { registration = { state: 'unregistered' } },
        setRegistration: (value) => { registration = value },
        failRegistration: Boolean(failRegistration),
        clearSpaces: () => { spaces.length = 0 },
        inviteExpiresAt: '2099-01-01T00:00:00Z',
        grantHardExp: '2099-01-01T00:00:00Z',
        connectionHardExp: '2099-01-01T00:00:00Z',
        revokeVisitorGrant: () => {
          const index = grants.findIndex(({ grantId }) => grantId === 'my-grant')
          grants[index] = { ...grants[index]!, state: 'revoked' }
        },
        holdS2: [],
        finishS2: {},
      }
      function holdBridgeCall(name: string) {
        const fixture = window.browserFixture
        const hold = fixture.holdS2.indexOf(name)
        if (hold < 0) return
        fixture.holdS2.splice(hold, 1)
        return new Promise<void>((resolve) => {
          fixture.finishS2[name] = () => { delete fixture.finishS2[name]; resolve() }
        })
      }
      Object.assign(window, {
        mygo: {
          async call(method: string, ...args: string[]) {
            switch (method) {
              case 'BootstrapBridge.GetSnapshot': {
                const held = holdBridgeCall('GetSnapshot')
                if (held) await held
                return { ...snapshot }
              }
              case 'BootstrapBridge.Retry':
                window.browserFixture.retryCalls += 1
                if (recoverOnRetry) {
                  snapshot.service = 'healthy'
                  delete snapshot.serverConfigInvalid
                  if (!defaultUrl) {
                    defaultUrl = recommended
                    changeServer(snapshot.homeserver.customUrl)
                  }
                }
                return { ...snapshot }
              case 'BootstrapBridge.SetCustomHomeserver':
                return changeServer(args[0]!)
              case 'BootstrapBridge.ClearCustomHomeserver':
                return changeServer('')
              case 'BootstrapBridge.ProbeHomeserverFor':
                if (args[0] !== snapshot.homeserver.effectiveUrl) throw new Error('Probe target changed')
                window.browserFixture.probes.push(snapshot.homeserver.effectiveUrl)
                if (holdProbe) await new Promise<void>((resolve) => { window.browserFixture.finishProbe = resolve })
                snapshot.homeserver = { ...snapshot.homeserver, registrationMode: snapshot.homeserver.customUrl ? 'token' : 'open' }
                return { ...snapshot }
              case 'BootstrapBridge.SignInForHomeserver':
                window.browserFixture.signInCalls += 1
                if (args.join('|') !== `${snapshot.homeserver.effectiveUrl}|browser-fixture|s0a-test-only`) throw new Error('Unexpected sign-in input')
                snapshot.account = account
                return snapshot.account
              case 'BootstrapBridge.SignUpForHomeserver':
                if (!args[4]) {
                  window.browserFixture.signUpCalls += 1
                  throw new Error('Unexpected sign-up call')
                }
                window.browserFixture.tokenSignUpCalls += 1
                if (args.join('|') !== `${snapshot.homeserver.effectiveUrl}|browser-fixture|fixture-password|browser-fixture|fixture-token`) {
                  throw new Error('Unexpected token registration input')
                }
                if (holdTokenSignUp) await new Promise<never>((_, reject) => {
                  window.browserFixture.rejectTokenSignUp = () => reject(new Error('fixture-password fixture-token'))
                })
                snapshot.account = { ...account, verificationState: 'unverified' }
                return snapshot.account
              case 'BootstrapBridge.GetSanitizedDiagnostics':
                return { ...snapshot, rustVersion: '0.1.0', diagnosticsText: 'raw browser fixture',
                  componentVersions: { protocol: '0.1.0', extraFixture: '9.9.9' } }
              case 'BootstrapBridge.SignOut':
                window.browserFixture.signOutCalls += 1
                return new Promise<void>((resolve, reject) => {
                  window.browserFixture.rejectSignOut = () => reject(new Error('Sign-out fixture failure'))
                  window.browserFixture.resolveSignOut = () => {
                    snapshot.account = null
                    resolve()
                  }
                })
              case 'BootstrapBridge.RequestSelfVerification':
                window.browserFixture.verificationCalls.push('request')
                snapshot.activeVerification = { flowId: 'browser-flow', stage: 'created', initiatedHere: true }
                return snapshot.activeVerification
              case 'BootstrapBridge.AcceptVerification':
              case 'BootstrapBridge.StartSasVerification':
              case 'BootstrapBridge.ConfirmSasVerification':
                if (snapshot.activeVerification?.flowId !== args[0]) throw new Error('Wrong verification flow')
                window.browserFixture.verificationCalls.push(method.split('.')[1]!)
                snapshot.activeVerification = {
                  ...snapshot.activeVerification!, stage: method.endsWith('AcceptVerification') ? 'ready'
                    : method.endsWith('StartSasVerification') ? 'started' : 'confirmed',
                }
                return snapshot.activeVerification
              case 'BootstrapBridge.SetupRecoveryKey':
                if (!snapshot.account) throw new Error('Expected verified fixture')
                snapshot.account = { ...snapshot.account, recoveryState: 'enabled', backupState: 'enabled', needsRecoveryPrompt: false }
                return { revealToken: 'synthetic-browser-ticket' }
              case 'BootstrapBridge.ClaimOneTimeRecoveryKey':
                if (args[0] !== 'synthetic-browser-ticket' || window.browserFixture.recoveryClaims !== 0) throw new Error('Unexpected recovery claim')
                window.browserFixture.recoveryClaims++
                return 'synthetic-browser-recovery-key'
              case 'BootstrapBridge.ListDevices':
                window.browserFixture.deviceReads++
                if (window.browserFixture.holdNextDeviceRead) {
                  window.browserFixture.holdNextDeviceRead = false
                  return new Promise<DeviceInfo[]>((resolve, reject) => {
                    window.browserFixture.finishDeviceRead = (result) => {
                      delete window.browserFixture.finishDeviceRead
                      if (result === 'remove') devices = devices.filter((device) => device.isCurrent)
                      if (result === 'fail') reject(new Error('Synthetic device read failure'))
                      else resolve(devices.slice())
                    }
                  })
                }
                return devices.slice()
              case 'BootstrapBridge.RecoverWithKey':
                throw new Error('Fixture recovery key rejected')
              case 'BootstrapBridge.DeleteDevice':
                if (args[0] !== 'OTHER') throw new Error('Wrong device selection')
                if (args[1] !== 'synthetic-browser-password') throw new Error('Fixture password rejected')
                window.browserFixture.deletedDevices.push(args[0])
                devices = devices.filter((device) => device.deviceId !== args[0])
                return devices.slice()
              default:
                if (s2) {
                  const name = method.replace('BootstrapBridge.', '')
                  const fixture = window.browserFixture
                  fixture.s2Calls.push({ method: name, args })
                  const registrationAtStart = registration
                  const held = holdBridgeCall(name === 'ListServices' && args[0] ? 'ListSpaceServices' : name)
                  if (held) await held
                  switch (name) {
                    case 'GetS2Registration':
                      if (fixture.failRegistration) throw new Error('Synthetic registration read failure')
                      if (fixture.registrationFailureReason) return { ok: false, reason: fixture.registrationFailureReason }
                      return { ok: true, value: registrationAtStart }
                    case 'RegisterS2Device':
                      if (registration.state === 'unregistered') registration = { state: 'registered', deviceRef: 'this-device' }
                      return { ok: true, value: registration }
                    case 'GetNetworkStatus': return { ok: true, value: network }
                    case 'SetRelay':
                      network = { state: 'online', relayUrl: args[0] ?? null }
                      return { ok: true, value: network }
                    case 'ListSpaces': return { ok: true, value: spaces.slice() }
                    case 'CreateSpace': {
                      const space = { spaceId: 'space-1', name: args[0]! }
                      spaces.push(space)
                      return { ok: true, value: space }
                    }
                    case 'CreateSpaceInvite': {
                      const value: S2SpaceInvite = { code: 'short-code', expiresAt: fixture.inviteExpiresAt, maxUses: 1 }
                      return { ok: true, value }
                    }
                    case 'JoinSpace': {
                      if (args[0] !== 'other-code') return { ok: false, reason: 'REASON_SPACE_INVITE_EXPIRED' }
                      const space = { spaceId: 'space-2', name: '朋友空间' }
                      spaces.push(space)
                      services.push({
                        name: '朋友服务', resourceRef: 'their-service', providerDeviceRef: 'their-device',
                        sources: [{ kind: 'space_service', spaceId: space.spaceId, sourceId: 'their-source', resourceRef: 'their-service' }],
                      })
                      return { ok: true, value: space }
                    }
                    case 'ListServices': {
                      const failure = fixture.serviceFailure
                      if (failure?.scope === (args[0] ? 'space' : 'own')) return { ok: false, reason: failure.reason }
                      return { ok: true, value: args[0] ? services.map((service) => ({
                        ...service, sources: service.sources.filter((source) => source.kind === 'space_service' && source.spaceId === args[0]),
                      })).filter((service) => service.sources.length) : services.filter((service) => service.providerDeviceRef === 'this-device') }
                    }
                    case 'ListGrants': return { ok: true, value: grants.slice() }
                    case 'PublishService': {
                      const input = args[0] as unknown as { name: string; localTarget: string }
                      if (input.localTarget === 'invalid') return { ok: false, reason: 'REASON_INVALID_REQUEST' }
                      const service = { name: input.name, resourceRef: 'my-service', providerDeviceRef: 'this-device', sources: [] }
                      services.push(service)
                      return { ok: true, value: service }
                    }
                    case 'CreateSource': {
                      const service = services.find(({ resourceRef }) => resourceRef === args[0])!
                      const scope = args[1] as unknown as { kind: 'space_service'; spaceId: string }
                      const source = { ...scope, sourceId: 'my-source', resourceRef: service.resourceRef }
                      service.sources.push(source)
                      grants.push({ state: 'pending', grantId: 'visitor-grant', resourceRef: service.resourceRef,
                        sourceId: source.sourceId, visitorDeviceRef: 'visitor-device' })
                      return { ok: true, value: source }
                    }
                    case 'RequestGrant': {
                      const grant = { state: 'approved' as const, grantId: 'my-grant', resourceRef: 'their-service',
                        sourceId: args[0]!, visitorDeviceRef: 'this-device', hardExp: fixture.grantHardExp }
                      grants.push(grant)
                      return { ok: true, value: grant }
                    }
                    case 'RevokeSource':
                      for (const service of services) service.sources = service.sources.filter(({ sourceId }) => sourceId !== args[0])
                      return { ok: true, value: null }
                    case 'ApproveGrant':
                    case 'RevokeGrant': {
                      const index = grants.findIndex(({ grantId }) => grantId === args[0])
                      const next = { ...grants[index]!, state: method.endsWith('ApproveGrant') ? 'approved' : 'revoked', hardExp: args[1]! } as S2Grant
                      grants[index] = next
                      return { ok: true, value: method.endsWith('ApproveGrant') ? next : null }
                    }
                    case 'CloseService':
                      services.splice(services.findIndex(({ resourceRef }) => resourceRef === args[0]), 1)
                      return { ok: true, value: null }
                    case 'ConnectService': return { ok: true, value: { grantId: args[0], resourceRef: 'their-service',
                      path: network.relayUrl ? 'relay' : 'direct', localAddress: '127.0.0.1:41235', hardExp: fixture.connectionHardExp } }
                    case 'DisconnectService': return { ok: true, value: null }
                  }
                }
                throw new Error(`Unexpected MyGo call: ${method}`)
            }
          },
        },
      })
    }, {
      offline: options.offline, loggedOut: options.loggedOut,
      recoverOnRetry: options.recoverOnRetry, fallbackPopover: options.fallbackPopover,
      readiness: options.readiness, missingDefault: options.missingDefault, sessionState: options.sessionState,
      firstDevice: options.firstDevice, registrationMode: options.registrationMode,
      holdProbe: options.holdProbe, controlDeviceReads: options.controlDeviceReads, holdTokenSignUp: options.holdTokenSignUp,
      s2: options.s2, failRegistration: options.failRegistration,
    })
    if (options.data || options.bootstrapOnly) {
      // The shipped entry starts with an empty workspace. Seed App through its
      // existing data prop for this scenario, using the real bridge and dist CSS.
      const fixture = await build({
        stdin: {
          contents: `
            import { createRoot } from 'react-dom/client'
            import { App } from './src/app'
            import { desktopBridge } from './src/bridge'
            const { getS2Registration, ...bootstrapBridge } = desktopBridge
            createRoot(document.getElementById('root')!).render(<App bridge={${options.bootstrapOnly ? 'bootstrapBridge' : 'desktopBridge'}} data={${JSON.stringify(options.data)}} />)
          `,
          loader: 'tsx',
          resolveDir: fileURLToPath(new URL('..', dist)),
        },
        bundle: true,
        jsx: 'automatic',
        minify: true,
        write: false,
      })
      await page.route(`${origin}/app.js`, (route) => route.fulfill({
        contentType: 'text/javascript',
        body: fixture.outputFiles[0].text,
      }))
    }
    await page.goto(origin)
    if (!options.loggedOut && options.sessionState !== 'restoring') await page.getByRole('button', { name: '空间信息' }).waitFor()
    await exercise(page)
  } finally {
    await page.close()
    expect(pageErrors).toEqual([])
  }
}

async function expectFocus(control: Locator) {
  await expect.poll(() => control.evaluate((element) => {
    const focused = document.activeElement
    return element === focused ? 'expected control' : focused?.outerHTML.slice(0, 200)
  })).toBe('expected control')
}

async function expectClosed(dialog: Locator, trigger: Locator) {
  await dialog.waitFor({ state: 'detached' })
  await expectFocus(trigger)
}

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

it('320px 重进安全栏后保留旧清单并提示读取失败，成功重试后才允许注销', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const settings = await openDeviceSettings(page)
    await finishDeviceRead(page, 'keep')
    const group = settings.getByRole('region', { name: '设备' })
    const revoke = group.getByRole('button', { name: /注销设备.*OTHER/ })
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
    const revoke = group.getByRole('button', { name: /注销设备.*OTHER/ })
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
    await expectFocus(group.getByRole('button', { name: /注销设备.*OTHER/ }))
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
    const revoke = settings.getByRole('button', { name: /注销设备.*OTHER/ })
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
    const revoke = settings.getByRole('button', { name: /注销设备.*OTHER/ })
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

async function clickBackdrop(page: Page, dialog: Locator) {
  const point = { x: 5, y: 5 }
  const bounds = await dialog.boundingBox()
  expect(bounds).not.toBeNull()
  expect(point.x < bounds!.x || point.y < bounds!.y).toBe(true)
  await page.mouse.click(point.x, point.y)
}

async function watchFocusLoss(control: Locator) {
  await control.evaluate((element) => {
    window.browserFixture.lostFocus = false
    const panel = element as HTMLElement
    panel.addEventListener('focusout', (event) => {
      if (!event.relatedTarget || event.relatedTarget === document.body) {
        window.browserFixture.lostFocus = true
      }
    })
  })
}

it('独立登录页延迟校验空字段，提交后进入真实构建的空工作区', async () => {
  await withDesktop({ width: 1080, height: 720 }, async (page) => {
    const welcome = page.getByRole('main')
    await welcome.getByText('服务已就绪').waitFor()
    expect(await welcome.getByRole('heading', { name: '欢迎使用 EverNet' }).isVisible()).toBe(true)
    expect(await page.getByRole('navigation', { name: '空间导航' }).count()).toBe(0)
    expect(await page.getByRole('complementary', { name: '会话列表' }).count()).toBe(0)
    expect(await page.getByRole('button', { name: '空间信息' }).count()).toBe(0)
    expect(await page.getByRole('dialog').count()).toBe(0)

    const username = welcome.getByLabel('用户名')
    const password = welcome.getByLabel('密码')
    const login = welcome.getByRole('button', { name: '登录', exact: true })
    expect(await username.getAttribute('autocomplete')).toBe('username')
    expect(await password.getAttribute('autocomplete')).toBe('current-password')
    expect(await username.getAttribute('aria-invalid')).toBe('false')
    expect(await password.getAttribute('aria-invalid')).toBe('false')
    await login.click()
    await expectFocus(username)
    for (const [field, error] of [[username, '请输入用户名'], [password, '请输入密码']] as const) {
      expect(await field.getAttribute('aria-invalid')).toBe('true')
      expect(await field.evaluate((input) => document.getElementById(input.getAttribute('aria-describedby')!)?.textContent)).toBe(error)
    }
    expect(await welcome.locator('[aria-live="polite"]').filter({ hasText: '请输入用户名。请输入密码' }).textContent()).toBe('请输入用户名。请输入密码')
    expect(await page.evaluate(() => window.browserFixture.signInCalls)).toBe(0)

    await username.fill(' browser-fixture ')
    await password.fill('s0a-test-only')
    await login.click()
    await page.getByRole('heading', { name: '暂无会话' }).waitFor()
    expect(await page.getByRole('button', { name: '空间信息' }).isVisible()).toBe(true)
    expect(await page.getByRole('textbox', { name: '消息' }).isDisabled()).toBe(true)
    expect(await page.getByRole('button', { name: '登录', exact: true }).count()).toBe(0)
    expect(await page.evaluate(() => window.browserFixture.signInCalls)).toBe(1)
  }, { loggedOut: true })
})

it('登录页断网时阻断键盘和点击提交，重试恢复后允许登录', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const alert = page.getByRole('alert')
    await alert.getByText('暂时无法连接服务，请重试后再登录。').waitFor()
    const login = page.getByRole('button', { name: '登录', exact: true })
    const password = page.getByLabel('密码')
    await page.getByLabel('用户名').fill('browser-fixture')
    await password.fill('s0a-test-only')
    expect(await login.isDisabled()).toBe(true)
    await password.press('Enter')
    await login.click({ force: true })
    expect(await page.evaluate(() => window.browserFixture.signInCalls)).toBe(0)
    expect(await page.getByRole('navigation', { name: '空间导航' }).count()).toBe(0)

    await alert.getByRole('button', { name: '重试' }).click()
    await page.getByText('服务已就绪').waitFor()
    expect(await page.evaluate(() => window.browserFixture.retryCalls)).toBe(1)
    await password.press('Enter')
    await page.getByRole('heading', { name: '暂无会话' }).waitFor()
    expect(await page.evaluate(() => window.browserFixture.signInCalls)).toBe(1)
  }, { loggedOut: true, offline: true, recoverOnRetry: true })
})

it.each([
  { action: '登录', retryKey: 'Space' },
  { action: '创建并登录', retryKey: 'Enter' },
] as const)('$action 遇到服务配置异常时阻断提交，按 $retryKey 重试后归还焦点', async ({ action, retryKey }) => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const alert = page.getByRole('alert')
    await alert.getByText('服务配置异常，请稍后重试', { exact: true }).waitFor()
    expect(await page.getByRole('status').getByText('服务配置异常', { exact: true }).isVisible()).toBe(true)
    if (action === '创建并登录') await page.getByRole('button', { name: '创建新账号' }).click()
    const username = page.getByLabel('用户名')
    const password = page.getByLabel('密码')
    const submit = page.getByRole('button', { name: action, exact: true })
    if (action === '登录') {
      await username.fill('browser-fixture')
      await password.fill('s0a-test-only')
      expect(await submit.isDisabled()).toBe(true)
      await password.press('Enter')
      await submit.click({ force: true })
    } else expect(await submit.count()).toBe(0)
    expect(await page.evaluate(() => [window.browserFixture.signInCalls, window.browserFixture.signUpCalls])).toEqual([0, 0])
    expect(await page.getByLabel(/Homeserver/i).isVisible()).toBe(false)

    await page.getByRole('button', { name: '切换深浅色' }).focus()
    await page.keyboard.press('Tab')
    const retry = alert.getByRole('button', { name: '重试' })
    await expectFocus(retry)
    expect(await retry.getAttribute('type')).toBe('button')
    await page.keyboard.press(retryKey)
    await page.getByText('服务已就绪').waitFor()
    await alert.getByText('服务配置异常，请稍后重试', { exact: true }).waitFor({ state: 'hidden' })
    await expectFocus(username)
    expect(await submit.isEnabled()).toBe(true)
    expect(await page.evaluate(() => [window.browserFixture.retryCalls, window.browserFixture.signInCalls])).toEqual([1, 0])
    if (action === '登录') {
      await page.keyboard.press('Enter')
      await page.getByRole('heading', { name: '暂无会话' }).waitFor()
      expect(await page.evaluate(() => window.browserFixture.signInCalls)).toBe(1)
    }
  }, { loggedOut: true, readiness: { service: 'error', serverConfigInvalid: true }, recoverOnRetry: true })
})

it('320px 登录页在默认服务异常时可保存自选，按当前探测显示令牌并清除自选', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    const notice = page.getByText('服务配置异常，请稍后重试', { exact: true })
    await notice.waitFor()
    expect(await page.getByRole('button', { name: '登录', exact: true }).isDisabled()).toBe(true)
    await page.getByRole('button', { name: '创建新账号' }).click()
    expect(await page.getByLabel('注册令牌').count()).toBe(0)
    const advanced = page.getByText('高级服务设置', { exact: true })
    await advanced.focus()
    await page.keyboard.press('Enter')
    const custom = 'https://custom.example'
    const url = page.getByLabel('自选 Homeserver 地址')
    const save = page.getByRole('button', { name: '保存自选服务' })
    await url.fill(custom)
    await save.click()
    await page.getByText('当前服务需要注册令牌。').waitFor()
    await expectFocus(advanced)
    expect(await page.getByLabel('注册令牌').isVisible()).toBe(true)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(320)
    await page.getByRole('button', { name: '使用推荐服务' }).click()
    await notice.waitFor()
    expect(await page.getByLabel('注册令牌').count()).toBe(0)
    await notice.locator('..').getByRole('button', { name: '重试', exact: true }).click()
    await page.getByText('当前服务开放注册。').waitFor()
    expect(await page.getByLabel('注册令牌').count()).toBe(0)
    await url.fill(custom)
    await save.click()
    await page.getByLabel('注册令牌').waitFor()
    await page.getByLabel('用户名').fill('browser-fixture')
    await page.getByLabel('密码').fill('fixture-password')
    await page.getByLabel('注册令牌').fill('fixture-token')
    await page.getByRole('button', { name: '创建并登录' }).click()
    await page.getByRole('heading', { name: '需要验证此设备' }).waitFor()
    expect(await page.evaluate(() => window.browserFixture.probes)).toEqual([custom, 'https://recommended.example', custom])
    expect(await page.evaluate(() => window.browserFixture.tokenSignUpCalls)).toBe(1)
    expect(await page.getByLabel('注册令牌').count()).toBe(0)
    expect(await page.getByRole('navigation', { name: '空间导航' }).count()).toBe(0)
  }, { loggedOut: true, missingDefault: true, readiness: { service: 'error', serverConfigInvalid: true }, recoverOnRetry: true })
})

it('320px 键盘提交令牌注册，宿主拒绝后恢复密码焦点与凭据描述', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.getByRole('button', { name: '创建新账号' }).press('Enter')
    await page.getByLabel('用户名').fill('browser-fixture')
    const password = page.getByLabel('密码', { exact: true })
    const token = page.getByLabel('注册令牌')
    await password.fill('fixture-password')
    await token.fill('fixture-token')
    await page.keyboard.press('Tab')
    await expectFocus(page.getByRole('button', { name: '创建并登录' }))
    await page.keyboard.press('Enter')
    await expect.poll(() => page.evaluate(() => Boolean(window.browserFixture.rejectTokenSignUp))).toBe(true)
    expect(await password.inputValue()).toBe('')
    expect(await token.inputValue()).toBe('')
    await page.evaluate(() => window.browserFixture.rejectTokenSignUp!())
    const reason = page.getByText(/^暂时无法创建账号/)
    await reason.waitFor()
    expect(await password.getAttribute('aria-describedby')).toBeTruthy()
    expect(await password.getAttribute('aria-describedby')).toBe(await reason.getAttribute('id'))
    expect(await token.getAttribute('aria-describedby')).toBe(await reason.getAttribute('id'))
    expect(await reason.textContent()).toContain('重新输入密码和注册令牌')
    await expectFocus(password)
    await page.keyboard.press('Tab')
    await expectFocus(token)
    expect(await page.evaluate(() => document.body.textContent + JSON.stringify(localStorage))).not.toMatch(/fixture-password|fixture-token/)
  }, { loggedOut: true, registrationMode: 'token', holdTokenSignUp: true })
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
      await second.getByRole('button', { name: '请求设备验证' }).click()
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
    const revoke = settings.getByRole('button', { name: /注销设备.*OTHER/ })
    await revoke.press('Enter')
    const confirmation = page.getByRole('dialog', { name: '注销其他设备' })
    await expectFocus(confirmation.getByRole('button', { name: '取消', exact: true }))
    await confirmation.getByText(/将注销设备.*OTHER/).waitFor()
    await confirmation.getByRole('button', { name: '继续注销' }).press('Enter')
    const password = confirmation.getByLabel('Matrix 密码')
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

it('Chromium 注册表单切换和重试时跟随键盘焦点', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.getByRole('button', { name: '创建新账号' }).press('Enter')
    await expectFocus(page.getByRole('heading', { name: '创建 EverNet 账号' }))
    await page.getByRole('button', { name: '重试注册探测' }).press('Enter')
    const username = page.getByLabel('用户名')
    await expectFocus(username)
    await page.keyboard.press('Tab')
    await expectFocus(page.getByLabel('显示名称（选填）'))
    await page.getByRole('button', { name: '已有账号？去登录' }).press('Enter')
    await expectFocus(username)
    await page.getByRole('button', { name: '创建新账号' }).press('Enter')
    await expectFocus(username)
  }, { loggedOut: true, registrationMode: 'disabled' })
})

it('Chromium 320px 高级服务探测等待和完成后保留键盘焦点', async () => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.getByText('高级服务设置', { exact: true }).press('Enter')
    const probe = page.getByRole('button', { name: '重试服务探测' })
    await probe.press('Enter')
    await expect.poll(() => page.evaluate(() => Boolean(window.browserFixture.finishProbe))).toBe(true)
    expect(await probe.isDisabled()).toBe(true)
    await expectFocus(probe)
    await page.keyboard.press('Space')
    expect(await page.evaluate(() => window.browserFixture.probes.length)).toBe(1)
    await page.evaluate(() => window.browserFixture.finishProbe?.())
    await expect.poll(() => probe.isEnabled()).toBe(true)
    await expectFocus(probe)
    await page.keyboard.press('Shift+Tab')
    await expectFocus(page.getByRole('button', { name: '保存自选服务' }))
    await page.keyboard.press('Tab')
    await expectFocus(probe)
  }, { loggedOut: true, holdProbe: true })
})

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

function inputBorderContrast(field: Locator, panelSelector: string) {
  return field.evaluate((node, panelSelector) => {
    const luminance = (color: string) => color.match(/[\d.]+/g)!.slice(0, 3)
      .map((channel) => Number(channel) / 255)
      .map((channel) => channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4)
      .reduce((sum, channel, index) => sum + channel * [0.2126, 0.7152, 0.0722][index]!, 0)
    const border = luminance(getComputedStyle(node).borderTopColor)
    const panel = luminance(getComputedStyle(node.closest(panelSelector)!).backgroundColor)
    return (Math.max(border, panel) + 0.05) / (Math.min(border, panel) + 0.05)
  }, panelSelector)
}

it.each(['light', 'dark'])('Chromium %s 主题恢复凭据边界和异步错误可辨识', async (theme) => {
  await withDesktop({ width: 320, height: 480 }, async (page) => {
    await page.evaluate(() => window.browserFixture.setSession('ready', 'unverified'))
    const toggle = page.getByRole('button', { name: '切换深浅色' })
    if (await page.locator('html').getAttribute('data-theme') !== theme) await toggle.click()
    expect(await page.locator('html').getAttribute('data-theme')).toBe(theme)
    await page.getByRole('button', { name: '使用恢复密钥' }).click()
    const dialog = page.getByRole('dialog', { name: '使用恢复密钥' })
    const field = dialog.getByLabel('恢复密钥', { exact: true })
    await dialog.getByRole('button', { name: '取消', exact: true }).focus()
    const contrast = await inputBorderContrast(field, 'dialog')
    expect(contrast).toBeGreaterThanOrEqual(3)
    await field.fill('synthetic-wrong-key')
    await dialog.getByRole('button', { name: '验证恢复密钥' }).press('Enter')
    await dialog.getByRole('alert').filter({ hasText: '无法用这把密钥恢复' }).waitFor()
    await expectFocus(field)
    expect(await field.getAttribute('aria-invalid')).toBe('true')
    expect(await field.evaluate((node) =>
      document.getElementById(node.getAttribute('aria-describedby') ?? '')?.textContent)).toContain('无法用这把密钥恢复')
    expect(await field.inputValue()).toBe('')
  })
})

it('Chromium 的中文合成确认和 229 回车保留草稿，普通回车提交', async () => {
  await withDesktop({ width: 1080, height: 720 }, async (page) => {
    const input = page.getByRole('textbox', { name: '消息' })
    const notice = page.getByRole('status').filter({ hasText: '消息功能尚未开放' })
    await input.focus()
    const events = await input.evaluateHandle((element) => {
      const seen: string[] = []
      for (const type of ['compositionstart', 'compositionupdate', 'compositionend']) {
        element.addEventListener(type, (event) => seen.push(`${event.type}:${event.isTrusted}`))
      }
      element.addEventListener('keydown', (event) => {
        if (event instanceof KeyboardEvent && event.key === 'Enter') {
          seen.push(`Enter:${event.isComposing}:${event.keyCode}:${event.isTrusted}`)
        }
      })
      return seen
    })
    const cdp = await page.context().newCDPSession(page)
    await cdp.send('Input.imeSetComposition', { text: '中文草稿', selectionStart: 4, selectionEnd: 4 })
    await expect.poll(() => input.inputValue()).toBe('中文草稿')
    await page.keyboard.press('Enter')
    expect(await notice.count()).toBe(0)
    await cdp.send('Input.insertText', { text: '中文草稿' })
    await cdp.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 229 })
    await cdp.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 229 })
    expect(await notice.count()).toBe(0)
    expect(await input.inputValue()).toBe('中文草稿')
    const seen = await events.jsonValue()
    const enterDuringComposition = 'Enter:true:13:true'
    const enterAfterComposition = 'Enter:false:229:true'
    expect(seen.filter((event) => event.startsWith('Enter:'))).toEqual([enterDuringComposition, enterAfterComposition])
    expect(seen.slice(0, seen.indexOf(enterDuringComposition))).toEqual(expect.arrayContaining([
      'compositionstart:true', 'compositionupdate:true',
    ]))
    expect(seen.slice(seen.indexOf(enterDuringComposition), seen.indexOf(enterAfterComposition))
      .some((event) => event.startsWith('compositionend:'))).toBe(true)

    await page.keyboard.press('Shift+Enter')
    expect(await input.inputValue()).toBe('中文草稿\n')
    expect(await notice.count()).toBe(0)
    await page.keyboard.press('Enter')
    await notice.waitFor()
    expect(await input.inputValue()).toBe('中文草稿\n')
    await expectFocus(input)
  }, { data: populatedWorkspace })
})

it('选择频道和未读私聊会更新消息、共享文件和精简在线离线成员', async () => {
  await withDesktop({ width: 1080, height: 720 }, async (page) => {
    const sidebar = page.getByRole('complementary', { name: '会话列表' })
    await sidebar.getByRole('button', { name: '路线' }).click()
    expect(await page.getByRole('heading', { name: '路线', level: 1 }).isVisible()).toBe(true)
    expect(await page.getByRole('list', { name: '聊天消息' }).getByText('今晚一起看路线。').isVisible()).toBe(true)

    await page.getByRole('button', { name: '空间信息' }).click()
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    await drawer.getByRole('tab', { name: '成员' }).click()
    const memberText = await drawer.getByRole('tabpanel', { name: '成员' }).getByRole('listitem')
      .evaluateAll((items) => items.map((item) => (item as HTMLElement).innerText.trim().split(/\s+/)))
    expect(memberText).toEqual([['阿川', '在线'], ['阿青', '离线']])

    const directMessages = page.getByRole('button', { name: '私聊', exact: true })
    expect(await directMessages.getAttribute('aria-describedby')).toBeTruthy()
    await directMessages.click()
    await sidebar.getByRole('button', { name: '阿青' }).click()
    expect(await page.getByRole('heading', { name: '阿青', level: 1 }).isVisible()).toBe(true)
    expect(await page.getByRole('list', { name: '聊天消息' }).getByText('周末见。').isVisible()).toBe(true)
    const dmDrawer = page.getByRole('complementary', { name: '联机与文件' })
    expect(await dmDrawer.getByRole('tab', { name: '成员' }).count()).toBe(0)
    await dmDrawer.getByRole('tab', { name: '文件' }).click()
    expect(await dmDrawer.getByRole('tabpanel', { name: '文件' }).getByText('路线.gpx').isVisible()).toBe(true)
  }, { data: populatedWorkspace })
})

it('异常静默横幅用 Chromium 剪贴板复制脱敏诊断，重试成功后消失', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const warning = page.getByRole('main').getByText('暂时无法连接服务，请检查网络后重试。')
    await warning.waitFor()
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin })
    expect(await page.evaluate(() => window.isSecureContext && typeof navigator.clipboard.write === 'function'
      && typeof ClipboardItem === 'function')).toBe(true)
    const copy = page.getByRole('button', { name: '复制诊断' })
    await copy.click()
    await page.getByRole('status').filter({ hasText: '已复制' }).waitFor()
    expect(JSON.parse(await page.evaluate(() => navigator.clipboard.readText()))).toEqual({
      checking: false, localCore: 'healthy', service: 'degraded', configuration: 'valid',
      appVersion: '0.1.0-s0a', clientVersion: '0.1.0-s0a', connectionState: 'offline',
      rustVersion: '0.1.0', componentVersions: { protocol: '0.1.0' },
    })
    await expectFocus(copy)
    await page.getByRole('button', { name: '重试' }).click()
    await warning.waitFor({ state: 'detached' })
    expect(await page.evaluate(() => window.browserFixture.retryCalls)).toBe(1)
    await expectFocus(page.getByRole('button', { name: '空间信息' }))
  }, { offline: true, recoverOnRetry: true })
})

it('工作区轮询显示服务配置异常，点击重试后收起横幅并归还焦点', async () => {
  await withDesktop({ width: 320, height: 640 }, async (page) => {
    const banner = page.locator('.connection-banner')
    const message = '服务配置异常，请稍后重试'
    const warning = banner.getByText(message, { exact: true })
    const titleControl = page.getByRole('button', { name: '空间信息' })
    await titleControl.focus()
    const status = page.getByRole('status', { exact: true })
    expect(await banner.count()).toBe(0)
    expect(await status.count()).toBe(1)
    expect(await status.textContent()).toBe('')
    const original = await status.elementHandle()
    const cdp = await page.context().newCDPSession(page)
    const { nodes } = await cdp.send('Accessibility.getFullAXTree')
    expect(nodes.some((node) => !node.ignored && node.role?.value === 'status'
      && node.properties?.some((property) => property.name === 'live' && property.value.value === 'polite'))).toBe(true)

    await page.evaluate(() => window.browserFixture.setReadiness({ service: 'error', serverConfigInvalid: true }))
    await warning.waitFor()
    await expectFocus(titleControl)
    const announcement = status.filter({ hasText: message })
    expect(await announcement.count()).toBe(1)
    expect(await announcement.evaluate((node, previous) => node === previous, original)).toBe(true)
    expect(await banner.getByText('服务配置异常', { exact: true }).isVisible()).toBe(true)
    expect(await banner.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
    const capsule = page.getByRole('button', { name: '联机状态' })
    await capsule.click()
    const panel = page.getByRole('dialog', { name: '联机状态' })
    expect(await panel.getByText('服务配置异常', { exact: true }).isVisible()).toBe(true)
    await page.keyboard.press('Escape')
    await expectFocus(capsule)
    await banner.getByRole('button', { name: '重试' }).click()
    await banner.waitFor({ state: 'detached' })
    expect(await status.textContent()).toBe('')
    expect(await status.evaluate((node, previous) => node === previous, original)).toBe(true)
    expect(await page.evaluate(() => window.browserFixture.retryCalls)).toBe(1)
    await expectFocus(titleControl)
  }, { recoverOnRetry: true })
})

it('左下角三胶囊纵向排列，联机和传输用原生 Popover，设置用居中模态', async () => {
  await withDesktop({ width: 1080, height: 720 }, async (page) => {
    const nav = page.getByRole('navigation', { name: '空间导航' })
    const connection = nav.getByRole('button', { name: '联机状态' })
    const transfers = nav.getByRole('button', { name: '传输任务' })
    const settings = nav.getByRole('button', { name: '设置', exact: true })
    const [first, second, third] = await Promise.all([connection, transfers, settings].map((button) => button.boundingBox()))
    expect(first!.x).toBe(second!.x)
    expect(second!.x).toBe(third!.x)
    expect(first!.y + first!.height).toBeLessThan(second!.y)
    expect(second!.y + second!.height).toBeLessThan(third!.y)
    expect(first!.y).toBeGreaterThan(720 / 2)

    await connection.click()
    const connectionPanel = page.getByRole('dialog', { name: '联机状态' })
    expect(await connectionPanel.evaluate((element) => element.matches(':popover-open'))).toBe(true)
    expect(await connectionPanel.getByText('服务已就绪').isVisible()).toBe(true)
    await transfers.click()
    await connectionPanel.waitFor({ state: 'hidden' })
    const transferPanel = page.getByRole('dialog', { name: '传输任务' })
    expect(await transferPanel.evaluate((element) => element.matches(':popover-open'))).toBe(true)
    expect(await transferPanel.getByText('暂无传输任务').isVisible()).toBe(true)
    await page.keyboard.press('Escape')
    await transferPanel.waitFor({ state: 'hidden' })
    await expectFocus(transfers)
    await settings.click()
    const dialog = page.getByRole('dialog', { name: '设置' })
    expect(await dialog.evaluate((element) => element.matches(':modal'))).toBe(true)
    const bounds = (await dialog.boundingBox())!
    expect(bounds.x + bounds.width / 2).toBeCloseTo(1080 / 2, 0)
    expect(bounds.y + bounds.height / 2).toBeCloseTo(720 / 2, 0)
    await expectFocus(dialog.getByRole('tab', { name: '通用' }))
  })
})

it.each(['联机状态', '传输任务'])('从%s浮层打开快速跳转，Escape 将焦点归还给胶囊', async (name) => {
  for (const fallbackPopover of [false, true]) {
    await withDesktop({ width: fallbackPopover ? 320 : 1080, height: 720 }, async (page) => {
      const trigger = page.getByRole('button', { name, exact: true })
      const panel = page.getByRole('dialog', { name, exact: true })
      await trigger.press('Enter')
      await expectFocus(panel.getByRole('button', { name: `关闭${name}` }))
      expect(await panel.getAttribute('popover')).toBe(fallbackPopover ? null : 'auto')

      await page.keyboard.press('Control+k')
      const dialog = page.getByRole('dialog', { name: '快速跳转' })
      await expectFocus(dialog.getByRole('combobox', { name: '搜索会话' }))
      await page.keyboard.press('Escape')
      await expectClosed(dialog, trigger)
      await panel.waitFor({ state: 'hidden' })
    }, { fallbackPopover })
  }
})

it('窄窗原生抽屉隔离背景，支持 Escape、遮罩和双向快捷键', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '空间信息', exact: true, includeHidden: true })
    const dialog = page.getByRole('dialog', { name: '空间信息' })
    const services = dialog.getByRole('tab', { name: '联机服务' })
    await trigger.click()
    await expectFocus(services)
    expect(await dialog.evaluate((element) => element.matches(':modal'))).toBe(true)
    await trigger.evaluate((element) => element.focus())
    await expectFocus(services)
    await page.keyboard.press('Tab')
    expect(await dialog.evaluate((element) => element.contains(document.activeElement))).toBe(true)
    await dialog.evaluate((element) => {
      element.addEventListener('cancel', (event) => { window.browserFixture.nativeCancel = event.isTrusted }, { once: true })
    })
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)
    expect(await page.evaluate(() => window.browserFixture.nativeCancel)).toBe(true)

    await trigger.click()
    await dialog.getByText('暂无联机服务').click()
    expect(await dialog.isVisible()).toBe(true)
    await clickBackdrop(page, dialog)
    await expectClosed(dialog, trigger)

    await page.keyboard.press('Control+.')
    await expectFocus(services)
    await page.keyboard.press('Control+.')
    await expectClosed(dialog, trigger)
  }, { s2: 'registered' })
})

it('1079px 容器覆盖并隔离背景，1080px 容器停靠并保留主界面交互', async () => {
  await withDesktop({ width: 1079, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '空间信息', exact: true, includeHidden: true })
    const sidebar = page.getByRole('complementary', { name: '会话列表', includeHidden: true })
    const primary = page.locator('.workspace-primary')
    const dialog = page.getByRole('dialog', { name: '空间信息' })

    await trigger.click()
    const services = dialog.getByRole('tab', { name: '联机服务' })
    await expectFocus(services)
    const overlayBounds = (await dialog.boundingBox())!
    const backgroundBounds = (await primary.boundingBox())!
    expect(overlayBounds.x).toBeGreaterThan(backgroundBounds.x)
    expect(overlayBounds.x + overlayBounds.width).toBe(1079)
    expect(backgroundBounds.width).toBe(1079)
    expect(await primary.evaluate((element) => (element as HTMLElement).inert)).toBe(true)
    await trigger.evaluate((element) => element.focus())
    await expectFocus(services)
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)

    // A wider viewport leaves the container exactly at the docked threshold.
    await page.setViewportSize({ width: 1280, height: 720 })
    await page.locator('.workspace').evaluate((element) => { element.style.width = '1080px' })
    await trigger.click()
    const docked = page.getByRole('complementary', { name: '空间信息' })
    await docked.waitFor({ timeout: 2_000 })
    const dockedBounds = (await docked.boundingBox())!
    const primaryBounds = (await primary.boundingBox())!
    expect(dockedBounds.x).toBe(primaryBounds.x + primaryBounds.width)
    expect(dockedBounds.x + dockedBounds.width).toBe(1080)
    expect((await sidebar.boundingBox())?.width).toBe(236)
    expect(await primary.evaluate((element) => (element as HTMLElement).inert)).toBe(false)
    expect(await dialog.count()).toBe(0)
    const sidebarToggle = page.getByRole('button', { name: '收起会话栏' })
    await sidebarToggle.focus()
    await expectFocus(sidebarToggle)
    await page.keyboard.press('Escape')
    await expectClosed(docked, trigger)

    await page.locator('.workspace').evaluate((element) => { element.style.width = '1079px' })
    await trigger.click()
    await expectFocus(services)
    expect(await primary.evaluate((element) => (element as HTMLElement).inert)).toBe(true)
  })
})

it('设置原生对话框关闭后恢复焦点，退出失败时保留重试焦点', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '设置', exact: true })
    const dialog = page.getByRole('dialog', { name: '设置' })
    await trigger.click()
    await expectFocus(dialog.getByRole('tab', { name: '通用' }))
    await page.keyboard.press('Control+.')
    expect(await page.getByRole('dialog', { name: '空间信息' }).count()).toBe(0)
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)

    await trigger.click()
    await dialog.getByRole('heading', { name: '设置' }).click()
    expect(await dialog.isVisible()).toBe(true)
    await clickBackdrop(page, dialog)
    await expectClosed(dialog, trigger)

    await trigger.click()
    await dialog.getByRole('tab', { name: '账号' }).click()
    await dialog.getByRole('button', { name: '退出登录' }).click()
    const cancel = dialog.getByRole('button', { name: '取消' })
    const confirm = dialog.getByRole('button', { name: '确认退出' })
    await expectFocus(cancel)
    await page.keyboard.press('Tab')
    await expectFocus(confirm)
    await watchFocusLoss(dialog)
    await page.keyboard.press('Enter')
    await expect.poll(() => confirm.getAttribute('aria-disabled')).toBe('true')
    expect(await cancel.getAttribute('aria-disabled')).toBe('true')
    await expectFocus(confirm)
    await page.keyboard.press('Space')
    await cancel.click({ force: true })
    expect(await page.evaluate(() => window.browserFixture.signOutCalls)).toBe(1)
    await confirm.focus()
    await page.evaluate(() => window.browserFixture.rejectSignOut!())
    const error = dialog.getByRole('alert')
    await error.waitFor()
    expect(await error.textContent()).toContain('暂时无法退出，请重试。')
    await expectFocus(confirm)
    expect(await confirm.isEnabled()).toBe(true)
    expect(await page.evaluate(() => window.browserFixture.lostFocus)).toBe(false)
    await page.keyboard.press('Enter')
    await expect.poll(() => page.evaluate(() => window.browserFixture.signOutCalls)).toBe(2)
  })
})

it('设置打开时从 1080px 缩到 1079px，关闭设置后抽屉才覆盖并接管焦点', async () => {
  await withDesktop({ width: 1080, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '空间信息', exact: true, includeHidden: true })
    await trigger.click()
    const docked = page.getByRole('complementary', { name: '空间信息' })
    await docked.getByRole('tab', { name: '成员' }).click()
    await page.getByRole('button', { name: '设置', exact: true }).click()
    const settings = page.getByRole('dialog', { name: '设置' })
    const theme = settings.getByLabel('主题')
    await theme.focus()
    await watchFocusLoss(settings)

    await page.setViewportSize({ width: 1079, height: 720 })
    await expect.poll(() => page.locator('.workspace').getAttribute('data-drawer-mode')).toBe('overlay')
    await expectFocus(theme)
    expect(await page.locator('dialog:modal').count()).toBe(1)
    await settings.getByRole('tab', { name: '账号' }).click()
    expect(await settings.getByText('浏览器测试账号').isVisible()).toBe(true)
    expect(await page.evaluate(() => window.browserFixture.lostFocus)).toBe(false)

    await page.keyboard.press('Escape')
    await settings.waitFor({ state: 'detached' })
    const overlay = page.getByRole('dialog', { name: '空间信息' })
    const members = overlay.getByRole('tab', { name: '成员' })
    await expectFocus(members)
    expect(await members.getAttribute('aria-selected')).toBe('true')
    await page.keyboard.press('Escape')
    await expectClosed(overlay, trigger)
  })
})

it('创建和加入空间的空播报区已在无障碍树中，首次提交更新原节点', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    await page.getByRole('button', { name: '创建或加入空间' }).click()
    const dialog = page.getByRole('dialog', { name: '创建或加入空间' })
    const cdp = await page.context().newCDPSession(page)
    for (const { tab, label, value, notice } of [
      { tab: '创建', label: '空间名称', value: '测试空间', notice: '空间创建将在空间功能上线后开放。' },
      { tab: '加入', label: '邀请码', value: '', notice: '请输入邀请码' },
    ]) {
      await dialog.getByRole('tab', { name: tab, exact: true }).click()
      const input = dialog.getByRole('textbox', { name: label })
      await input.fill(value)
      const status = dialog.getByRole('status')
      const { nodes } = await cdp.send('Accessibility.getFullAXTree')
      expect(nodes.some((node) => !node.ignored && node.role?.value === 'status'
        && node.properties?.some((property) => property.name === 'live' && property.value.value === 'polite'))).toBe(true)
      expect(await status.textContent()).toBe('')
      const original = await status.elementHandle()
      await input.press('Enter')
      await expect.poll(() => status.textContent()).toBe(notice)
      expect(await status.evaluate((node, previous) => node === previous, original)).toBe(true)
      expect(await input.getAttribute('aria-invalid')).toBe(String(!value))
    }
  }, { bootstrapOnly: true })
})

it('退出等待期间关闭并重开设置仍阻止重复请求，通用页收到失败后可以重试', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '设置', exact: true })
    const dialog = page.getByRole('dialog', { name: '设置' })
    const account = dialog.getByRole('tab', { name: '账号' })
    const general = dialog.getByRole('tab', { name: '通用' })
    const logout = dialog.getByRole('button', { name: '退出登录' })
    const confirm = dialog.getByRole('button', { name: '确认退出' })
    const waiting = dialog.getByRole('status').filter({ hasText: '正在退出登录' })

    await trigger.click()
    await account.click()
    await logout.click()
    await confirm.click()
    await expect.poll(() => page.evaluate(() => window.browserFixture.signOutCalls)).toBe(1)
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)

    await trigger.click()
    await account.click()
    await expect.poll(() => waiting.isVisible()).toBe(true)
    expect(await logout.count()).toBe(0)
    expect(await confirm.isDisabled()).toBe(true)
    await confirm.focus()
    await page.keyboard.press('Enter')
    await confirm.click({ force: true })
    expect(await page.evaluate(() => window.browserFixture.signOutCalls)).toBe(1)

    await general.click()
    expect(await general.getAttribute('aria-selected')).toBe('true')
    expect(await waiting.isVisible()).toBe(true)
    await page.evaluate(() => window.browserFixture.rejectSignOut!())
    const error = dialog.getByRole('alert').filter({ hasText: '暂时无法退出，请重试。' })
    await error.waitFor()
    expect(await error.evaluate((element) => element.closest('[role="tabpanel"]'))).toBeNull()
    await expectFocus(confirm)
    expect(await confirm.isEnabled()).toBe(true)
    await page.keyboard.press('Enter')
    await expect.poll(() => page.evaluate(() => window.browserFixture.signOutCalls)).toBe(2)
    await page.evaluate(() => window.browserFixture.resolveSignOut!())
    await page.getByRole('button', { name: '登录', exact: true }).waitFor()
    expect(await dialog.count()).toBe(0)
  })
})

it('设置关闭期间退出失败，重开后显示弹窗级错误并聚焦确认退出', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const trigger = page.getByRole('button', { name: '设置', exact: true })
    const dialog = page.getByRole('dialog', { name: '设置' })
    const logout = dialog.getByRole('button', { name: '退出登录' })
    const confirm = dialog.getByRole('button', { name: '确认退出' })

    await trigger.click()
    await dialog.getByRole('tab', { name: '账号' }).click()
    await logout.click()
    await confirm.click()
    await expect.poll(() => page.evaluate(() => window.browserFixture.signOutCalls)).toBe(1)
    await dialog.getByRole('button', { name: '关闭设置' }).click()
    await expectClosed(dialog, trigger)
    await page.evaluate(() => window.browserFixture.rejectSignOut!())

    await trigger.click()
    const error = dialog.getByRole('alert').filter({ hasText: '暂时无法退出，请重试。' })
    await error.waitFor()
    await expectFocus(confirm)
    const description = await confirm.getAttribute('aria-describedby')
    expect(description).toBeTruthy()
    expect(await error.getAttribute('id')).toBe(description)
    expect(await confirm.isEnabled()).toBe(true)
    await dialog.getByRole('button', { name: '取消' }).click()
    await expectFocus(logout)
    expect(await error.count()).toBe(0)
    expect(await page.evaluate(() => window.browserFixture.signOutCalls)).toBe(1)
  })
})

it('320px 空间轨不横向溢出，展开会话栏后遮挡的重试按钮无法获得焦点', async () => {
  const space = 'AlpineTrailAtlas'.repeat(5)
  await withDesktop({ width: 320, height: 640 }, async (page) => {
    const longName = page.getByRole('button', { name: space, exact: true })
    await longName.waitFor()
    const scrollWidth = () => page.evaluate(() => document.documentElement.scrollWidth)
    expect(await scrollWidth()).toBeLessThanOrEqual(320)
    await longName.hover()
    expect(await scrollWidth()).toBeLessThanOrEqual(320)
  }, { data: {
    spaces: [{ id: 'long-space', name: space, channels: [], members: [] }], directMessages: [],
  } })

  await withDesktop({ width: 320, height: 640 }, async (page) => {
    const retry = page.getByRole('button', { name: '重试', includeHidden: true })
    expect(await retry.isVisible()).toBe(true)
    const headerToggle = page.locator('.chat-heading').getByRole('button', { name: '展开会话栏' })
    const sidebar = page.getByRole('complementary', { name: '会话列表' })
    await headerToggle.click()
    await expectFocus(sidebar.getByRole('button', { name: '收起会话栏' }))
    expect(await retry.evaluate((element) => Boolean(element.closest('main[inert]')))).toBe(true)
    await retry.evaluate((element) => element.focus())
    await expectFocus(sidebar.getByRole('button', { name: '收起会话栏' }))
    await page.keyboard.press('Tab')
    expect(await sidebar.evaluate((element) => element.contains(document.activeElement))).toBe(true)
    await page.keyboard.press('Escape')
    await expectClosed(sidebar, headerToggle)
    await retry.focus()
    await expectFocus(retry)

    await headerToggle.click()
    await page.mouse.click(300, 120)
    await expectClosed(sidebar, headerToggle)
    await headerToggle.click()
    await sidebar.getByRole('button', { name: '收起会话栏' }).click()
    await expectClosed(sidebar, headerToggle)

    await headerToggle.click()
    await expectFocus(sidebar.getByRole('button', { name: '收起会话栏' }))
    await page.setViewportSize({ width: 421, height: 640 })
    const dockedToggle = page.locator('.chat-heading').getByRole('button', { name: '收起会话栏' })
    await expectFocus(dockedToggle)
    expect(await retry.evaluate((element) => Boolean(element.closest('main[inert]')))).toBe(false)
    await retry.click()
    await expectFocus(retry)
  }, { offline: true })
})

it('联机浮层内的开关离线后保留焦点并忽略操作', async () => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    await page.getByRole('button', { name: '联机状态' }).click()
    const panel = page.getByRole('dialog', { name: '联机状态' })
    expect(await panel.evaluate((element) => element.matches(':popover-open'))).toBe(true)
    await expectFocus(panel.getByRole('button', { name: '关闭联机状态' }))
    const toggle = panel.getByRole('switch', { name: '允许游戏客户端联机' })
    await page.keyboard.press('Tab')
    await expectFocus(toggle)
    await watchFocusLoss(panel)
    expect(await toggle.isEnabled()).toBe(true)
    const checked = await toggle.getAttribute('aria-checked')
    await page.evaluate(() => window.browserFixture.setReadiness({ service: 'degraded' }))
    await expect.poll(() => toggle.getAttribute('aria-disabled')).toBe('true')
    await expectFocus(toggle)
    expect(await panel.evaluate((element) => element.contains(document.activeElement))).toBe(true)
    await toggle.click({ force: true })
    expect(await toggle.getAttribute('aria-checked')).toBe(checked)
    await page.keyboard.press('Space')
    await expectFocus(toggle)
    expect(await toggle.getAttribute('aria-checked')).toBe(checked)
    expect(await page.evaluate(() => window.browserFixture.lostFocus)).toBe(false)
  })
})

it.each([
  { label: '正在检查服务', readiness: { checking: true } },
  { label: '连接已断开', readiness: { service: 'degraded' } },
  { label: '本地组件异常', readiness: { localCore: 'error' } },
] satisfies { label: string; readiness: Partial<Readiness> }[])('$label 时设置和联机浮层均阻止改写联机偏好', async ({ label, readiness }) => {
  await withDesktop({ width: 960, height: 720 }, async (page) => {
    const capsule = page.getByRole('button', { name: '联机状态' })
    const popover = page.getByRole('dialog', { name: '联机状态' })
    const switchName = '允许游戏客户端联机'
    const capsuleSwitch = popover.getByRole('switch', { name: switchName })
    await capsule.click()
    await capsuleSwitch.click()
    expect(await capsuleSwitch.getAttribute('aria-checked')).toBe('true')
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })
    const savedPreferences = () => page.evaluate((key) => localStorage.getItem(key), preferenceKey)
    const saved = await savedPreferences()
    expect(JSON.parse(saved!).allowGameConnections).toBe(true)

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
    expect(await settingsSwitch.getAttribute('aria-checked')).toBe('true')
    expect(await settings.getByRole('switch', { name: '下载完成提醒' }).isEnabled()).toBe(true)

    await page.keyboard.press('Escape')
    await settings.waitFor({ state: 'detached' })
    await capsule.click()
    expect(await popover.getByText(label, { exact: true }).isVisible()).toBe(true)
    expect(await capsuleSwitch.getAttribute('aria-disabled')).toBe('true')
    await capsuleSwitch.click({ force: true })
    await page.keyboard.press('Enter')
    expect(await capsuleSwitch.getAttribute('aria-checked')).toBe('true')
    expect(await savedPreferences()).toBe(saved)
  })
})
