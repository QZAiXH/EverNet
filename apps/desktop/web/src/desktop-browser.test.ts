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
import type { S3ChatAction, S3DirectTrust, S3Operation, S3Room, S3SpaceDeparture, S3SpaceInvite, S3TimelineItem } from '@evernet/shared-ts'
import { executableChromiumPaths, launchFirstChromium, launchTimeout } from './chromium-launch.mjs'
import { s4DesktopCSP } from '@evernet/shared-ts'
import { expectBusyControl } from './desktop-contract.test-helpers'
import { monitorPrimaryCopy } from './primary-copy.test-helpers'
import { preferenceKey } from './theme'

declare global {
  interface Window {
    hostFixture: { confirmation: string; transfers: boolean; draining: boolean; keyring: string }
    tracks: MediaStreamTrack[]
    encodedFrames: number
    desktopSeed: { data?: WorkspaceData; bootstrapOnly?: boolean }
    messagingFixture: {
      calls: { method: string; input: Record<string, unknown> }[]
      setTrust(trust: S3DirectTrust): void
      requireVerification(): void
      groupEvents: string[]
      setDeparture(): void
      loadFailedReply(): void
      syncRedaction(): void
      rejoinTemporary(): void
      sendMode: 'drop' | 'queue' | 'sent' | 'unaccepted'
    }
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
      rejectLoginReset?: () => void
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
      clearPendingSignOuts(): void
      inviteExpiresAt: string
      grantHardExp: string
      connectionHardExp: string
      grants: S2Grant[]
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

const s3Browser = { s2: 'registered', s3: true } as const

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

it('S3 键盘核验私聊邀请，双方确认前禁止发送，换根后重新核验', async () => {
  await withDesktop({ width: 1024, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: /向导私聊/ }).press('Enter')
    await page.getByText('接受邀请后才能发送消息。').waitFor()
    expect(await page.getByRole('button', { name: '接受邀请' }).isDisabled()).toBe(true)
    expect(await page.getByRole('button', { name: '发送消息' }).count()).toBe(0)
    const trigger = page.getByRole('button', { name: '核验对方名片' })
    await trigger.press('Enter')
    const dialog = page.getByRole('dialog', { name: '核验名片' })
    const field = dialog.getByLabel('对方名片链接')
    await expectFocus(field)
    await field.fill('evernet://contact?v=1&mxid=%40xiangdao%3Arecommended.example&mk=fixture')
    await field.press('Enter')
    await dialog.getByText('pUXZR7CNXRu07/fFPkNQ8dVbVbkPnrDB5Y4AJzbN/nk').waitFor()
    const confirm = dialog.getByRole('button', { name: '确认指纹一致' })
    await expectFocus(confirm)
    await page.keyboard.press('Enter')
    await expectFocus(dialog.getByRole('button', { name: '完成' }))
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)
    const accept = page.getByRole('button', { name: '接受邀请' })
    await expect.poll(() => accept.isEnabled()).toBe(true)
    await page.keyboard.press('Tab')
    await page.evaluate(() => new Promise(requestAnimationFrame))
    await expectFocus(accept)
    await accept.press('Enter')
    const waiting = page.getByText('等待双方完成名片核验和加入确认。')
    await waiting.waitFor()
    expect(await page.getByRole('textbox', { name: '消息' }).isDisabled()).toBe(true)
    await page.evaluate(() => window.messagingFixture.setTrust({ state: 'verified', invite_event_id: '$invite-dm', join_event_id: '$join-dm' }))
    await waiting.waitFor({ state: 'detached', timeout: 4000 })
    await expect.poll(() => page.getByRole('textbox', { name: '消息' }).isEnabled()).toBe(true)
    const message = page.getByRole('textbox', { name: '消息' })
    await message.fill('上山')
    await message.press('Shift+Enter')
    await page.keyboard.insertText('见面')
    await message.press('Enter')
    await page.getByText('上山\n见面').waitFor()
    expect(await page.evaluate(() => window.messagingFixture.calls.find(({ method }) =>
      method === 'SendChatOperation')?.input.action)).toEqual({ kind: 'text', text: '上山\n见面' })
    await page.evaluate(() => window.messagingFixture.setTrust({ state: 'invalidated', reason: 'key_changed' }))
    await page.getByText('对方主公钥已变更，请重新双向核验名片。').waitFor({ timeout: 4000 })
    expect(await message.isDisabled()).toBe(true)
    expect(await page.getByText(/已送达|已读|正在输入|最后在线/).count()).toBe(0)
    expect(await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      ['VerifyContact', 'AcceptRoomInvite', 'SendChatOperation'].includes(method)).map(({ method, input }) =>
      [method, input.session_generation]))).toEqual([['VerifyContact', 41], ['AcceptRoomInvite', 41], ['SendChatOperation', 41]])
  }, s3Browser)
}, 15_000)

it('S3 快速跳转至临时群，丢回包后按原 ID 重试并取消未确认发送', async () => {
  await withDesktop({ width: 390, height: 760 }, async (page) => {
    await page.getByRole('button', { name: '展开会话栏' }).focus()
    await page.keyboard.press('Control+k')
    const jump = page.getByRole('dialog', { name: '快速跳转' })
    const search = jump.getByRole('combobox')
    await expectFocus(search)
    await search.fill('临时路线')
    await jump.getByRole('option', { name: /临时路线/ }).waitFor()
    await search.press('Enter')
    await page.getByRole('heading', { name: '临时路线', level: 1 }).waitFor()
    await expectFocus(page.getByRole('button', { name: '展开会话栏' }))
    const input = page.getByRole('textbox', { name: '消息' })
    await page.evaluate(() => { window.messagingFixture.sendMode = 'drop' })
    await input.fill('发送回包丢失')
    await input.press('Enter')
    await page.getByText('消息发送未确认').waitFor()
    await page.getByRole('button', { name: '重试发送' }).press('Enter')
    await page.getByText('发送回包丢失', { exact: true }).waitFor()
    expect(await page.getByText('发送回包丢失', { exact: true }).count()).toBe(1)
    const receipt = await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      ['SendChatOperation', 'RetryChatOperation'].includes(method)).map(({ input }) => input.operation_id))
    expect(receipt).toHaveLength(2)
    expect(receipt[0]).toMatch(/^[a-f0-9-]{36}$/)
    expect(receipt[1]).toBe(receipt[0])
    await page.evaluate(() => { window.messagingFixture.sendMode = 'queue' })
    await input.fill('这条会取消')
    await input.press('Enter')
    const cancel = page.getByRole('button', { name: '取消发送' })
    await expect.poll(() => cancel.isEnabled()).toBe(true)
    await cancel.press('Enter')
    await page.getByText('已取消发送。').waitFor()
    expect(await page.getByText('这条会取消', { exact: true }).count()).toBe(0)
  }, s3Browser)
})

it('S3 键盘回复丢回包，混合恢复只开放可读目标的原 ID 重试', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    await page.getByRole('button', { name: '回复' }).press('Enter')
    const input = page.getByRole('textbox', { name: '消息' })
    await expectFocus(input)
    await page.evaluate(() => { window.messagingFixture.sendMode = 'unaccepted' })
    await input.fill('原回复正文')
    await input.press('Enter')
    const encrypted = page.getByText('消息暂无法解密', { exact: true })
    await expect.poll(() => encrypted.count()).toBe(2)
    expect(await input.inputValue()).toBe('')
    expect(await page.getByText('原回复正文', { exact: true }).count()).toBe(0)
    const retry = page.getByRole('button', { name: '重试发送' })
    expect(await retry.count()).toBe(0)
    const restore = page.getByRole('button', { name: '恢复本机历史' })
    await restore.press('Enter')
    await page.getByText('密文存在，暂无法解密').waitFor()
    await page.getByText('另一条已授权消息').waitFor()
    await expectFocus(restore)
    expect(await encrypted.count()).toBe(1)
    expect(await page.getByRole('button', { name: '回复' }).isDisabled()).toBe(true)
    await page.evaluate(() => { window.messagingFixture.sendMode = 'sent' })
    await retry.press('Enter')
    await page.getByText('原回复正文', { exact: true }).waitFor()
    const sends = await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      method === 'SendChatOperation').map(({ input }) => input))
    expect(sends).toHaveLength(2)
    expect(sends[1]).toEqual(sends[0])
    expect(sends[0]).toMatchObject({ operation_id: expect.stringMatching(/^[a-f0-9-]{36}$/),
      action: { kind: 'reply', target_event_id: '$old', text: '原回复正文' } })
    expect(await encrypted.count()).toBe(1)
  }, s3Browser)
})

it('S3 键盘恢复宿主未决回复，队列迟到时不能重复提交或提前重试', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.evaluate(() => window.messagingFixture.loadFailedReply())
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    await page.getByText('消息暂无法解密', { exact: true }).waitFor()
    const restore = page.getByRole('button', { name: '恢复本机历史' })
    await restore.press('Enter')
    await expectHeldS2(page, 'ListChatOperations')
    await page.getByText('另一条已授权消息').waitFor()
    await expectFocus(restore)
    const reply = page.getByRole('button', { name: '回复', exact: true })
    const retry = page.getByRole('button', { name: '重试发送' })
    expect(await reply.isDisabled()).toBe(true)
    expect(await retry.count()).toBe(0)
    await page.evaluate(() => window.browserFixture.finishS2.ListChatOperations())
    await expect.poll(() => retry.isEnabled()).toBe(true)
    await retry.press('Enter')
    await expectHeldS2(page, 'ListChatOperations')
    await page.getByText('正在核对发送状态…', { exact: true }).waitFor()
    expect(await retry.count()).toBe(0)
    expect(await reply.isDisabled()).toBe(true)
    expect(await page.getByText('宿主原回复', { exact: true }).count()).toBe(0)
    await page.evaluate(() => window.browserFixture.finishS2.ListChatOperations())
    const cancel = page.getByRole('button', { name: '取消发送' })
    await expect.poll(() => cancel.isEnabled()).toBe(true)
    await cancel.press('Enter')
    await page.getByText('已取消发送。').waitFor()
    await expect.poll(() => reply.isEnabled()).toBe(true)
    expect(await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      ['SendChatOperation', 'RetryChatOperation', 'CancelChatOperation'].includes(method)).map(({ method, input }) =>
      [method, input.session_generation, input.operation_id]))).toEqual([
      ['RetryChatOperation', 41, 'host-reply'], ['CancelChatOperation', 41, 'host-reply'],
    ])
  }, s3Browser)
})

it('S3 键盘撤回立即遮住迟到原文，新 JOIN 后按原 ID 取消旧回复', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    const input = page.getByRole('textbox', { name: '消息' })
    await input.fill('待撤回的正文')
    await input.press('Enter')
    await page.getByText('待撤回的正文', { exact: true }).waitFor()
    const redact = page.getByRole('button', { name: '撤回', exact: true })
    await expect.poll(() => redact.isEnabled()).toBe(true)
    await redact.press('Enter')
    const dialog = page.getByRole('dialog', { name: '撤回消息' })
    await expectFocus(dialog.getByRole('button', { name: '取消', exact: true }))
    await page.keyboard.press('Tab')
    await expectFocus(dialog.getByRole('button', { name: '确认撤回' }))
    await page.keyboard.press('Enter')
    await expectClosed(dialog, input)
    await page.getByText('消息已撤回', { exact: true }).waitFor()
    expect(await page.getByText('待撤回的正文', { exact: true }).count()).toBe(0)
    await page.getByText('另一条已授权消息', { exact: true }).waitFor()
    const reply = page.getByRole('button', { name: '回复', exact: true })
    await expect.poll(() => reply.isEnabled()).toBe(true)
    await reply.press('Enter')
    await expectFocus(input)
    await page.evaluate(() => { window.messagingFixture.sendMode = 'drop' })
    await input.fill('上次加入的未确认回复')
    await input.press('Enter')
    await page.getByText('回复发送未确认', { exact: true }).waitFor()
    await page.evaluate(() => window.messagingFixture.rejoinTemporary())
    await page.getByText(/上次加入时的操作仍未确认/).waitFor({ timeout: 5000 })
    expect(await page.getByRole('button', { name: '重试发送' }).count()).toBe(0)
    expect(await page.getByText('上次加入的未确认回复', { exact: true }).count()).toBe(0)
    expect(await reply.isDisabled()).toBe(true)
    const cancel = page.getByRole('button', { name: '取消发送' })
    await expect.poll(() => cancel.isEnabled()).toBe(true)
    await cancel.press('Enter')
    await page.getByText('已取消发送。').waitFor()
    await expect.poll(() => reply.isEnabled()).toBe(true)
    expect(await page.getByText('待撤回的正文', { exact: true }).count()).toBe(0)
    const calls = await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      ['SendChatOperation', 'RetryChatOperation', 'CancelChatOperation'].includes(method)))
    expect(calls.map(({ method }) => method)).toEqual(['SendChatOperation', 'SendChatOperation', 'SendChatOperation', 'CancelChatOperation'])
    expect(calls[3].input.operation_id).toBe(calls[2].input.operation_id)
    expect(new Set(calls.map(({ input }) => input.operation_id)).size).toBe(3)
  }, s3Browser)
}, 15_000)

it('S3 键盘撤回原消息后仍可核对和取消失败回复', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    const input = page.getByRole('textbox', { name: '消息' })
    await input.fill('回复的目标')
    await input.press('Enter')
    const original = page.getByRole('listitem').filter({ has: page.getByText('回复的目标', { exact: true }) })
    const reply = original.getByRole('button', { name: '回复' })
    await expect.poll(() => reply.isEnabled()).toBe(true)
    await reply.press('Enter')
    await expectFocus(input)
    await page.evaluate(() => { window.messagingFixture.sendMode = 'drop' })
    await input.fill('尚未发出的回复')
    await input.press('Enter')
    await page.getByText('回复发送未确认', { exact: true }).waitFor()
    await page.evaluate(() => { window.messagingFixture.sendMode = 'sent' })
    const redact = original.getByRole('button', { name: '撤回' })
    await expect.poll(() => redact.isEnabled()).toBe(true)
    await redact.press('Enter')
    const dialog = page.getByRole('dialog', { name: '撤回消息' })
    await dialog.getByRole('button', { name: '确认撤回' }).press('Enter')
    await expectClosed(dialog, input)
    await page.getByText('消息已撤回', { exact: true }).waitFor()
    const check = page.getByRole('button', { name: '核对发送状态' })
    await expect.poll(() => check.isEnabled()).toBe(true)
    await check.press('Enter')
    const cancel = page.getByRole('button', { name: '取消发送' })
    await expect.poll(() => cancel.isEnabled()).toBe(true)
    expect(await page.getByText(/回复的目标|尚未发出的回复|回复发送未确认/).count()).toBe(0)
    expect(await page.getByRole('button', { name: '重试发送' }).count()).toBe(0)
    await cancel.press('Enter')
    await page.getByText('已取消发送。').waitFor()
    expect(await page.getByRole('list', { name: '发送队列' }).count()).toBe(0)
    const calls = await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      ['SendChatOperation', 'RetryChatOperation', 'CancelChatOperation'].includes(method)))
    expect(calls.map(({ method }) => method)).toEqual(['SendChatOperation', 'SendChatOperation', 'SendChatOperation', 'CancelChatOperation'])
    expect(calls[3].input.operation_id).toBe(calls[1].input.operation_id)
  }, s3Browser)
}, 15_000)

it('S3 键盘核对并取消另一设备撤回后仍未确认的本机撤回', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    const input = page.getByRole('textbox', { name: '消息' })
    await input.fill('另一设备将撤回的消息')
    await input.press('Enter')
    const redact = page.getByRole('button', { name: '撤回', exact: true })
    await expect.poll(() => redact.isEnabled()).toBe(true)
    await page.evaluate(() => { window.messagingFixture.sendMode = 'drop' })
    await redact.press('Enter')
    const dialog = page.getByRole('dialog', { name: '撤回消息' })
    await dialog.getByRole('button', { name: '确认撤回' }).press('Enter')
    await expectClosed(dialog, input)
    await page.getByText('撤回发送未确认', { exact: true }).waitFor()
    await page.evaluate(() => window.messagingFixture.syncRedaction())
    await page.clock.runFor(2000)
    await page.getByText('消息已撤回', { exact: true }).waitFor()
    const check = page.getByRole('button', { name: '核对发送状态' })
    const cancel = page.getByRole('button', { name: '取消发送' })
    await expect.poll(() => check.isEnabled()).toBe(true)
    await check.focus()
    await page.keyboard.press('Tab')
    await expectFocus(cancel)
    await page.keyboard.press('Shift+Tab')
    await expectFocus(check)
    await page.keyboard.press('Enter')
    await expect.poll(() => cancel.isEnabled()).toBe(true)
    expect(await page.getByText(/另一设备将撤回的消息|撤回发送未确认/).count()).toBe(0)
    expect(await page.getByRole('button', { name: /^(撤回|编辑|重试发送)$/ }).count()).toBe(0)
    await cancel.press('Enter')
    await page.getByText('已取消发送。').waitFor()
    await expectFocus(page.getByLabel('会话时间线'))
    const calls = await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      ['SendChatOperation', 'RetryChatOperation', 'CancelChatOperation'].includes(method)))
    expect(calls.map(({ method }) => method)).toEqual(['SendChatOperation', 'SendChatOperation', 'CancelChatOperation'])
    expect(calls[2].input).toEqual({ session_generation: 41, operation_id: calls[1].input.operation_id })
  }, { ...s3Browser, controlS2Clock: true })
})

it('S3 创建空间邀请，真实识别 SVG 和 PNG，再从粘贴链接与裸码加入', async () => {
  await withDesktop({ width: 1050, height: 840 }, async (page) => {
    await page.getByRole('button', { name: '雪线空间' }).press('Enter')
    const trigger = page.getByRole('button', { name: '空间邀请', exact: true })
    await trigger.press('Enter')
    const invite = page.getByRole('dialog', { name: '空间邀请', exact: true })
    const create = invite.getByRole('button', { name: '创建空间邀请' })
    await expectFocus(create)
    await page.keyboard.press('Enter')
    const uses = invite.getByRole('spinbutton', { name: '使用次数' })
    await expectFocus(uses)
    expect(await uses.inputValue()).toBe('1')
    expect(await invite.getByRole('spinbutton', { name: '有效分钟数' }).inputValue()).toBe('10080')
    await invite.getByRole('button', { name: '生成邀请' }).press('Enter')
    const image = invite.getByRole('img', { name: '空间邀请链接二维码' })
    await image.waitFor()
    const svg = await image.evaluate((node) => new XMLSerializer().serializeToString(node))
    const png = await image.screenshot()
    const link = await invite.getByLabel('空间邀请链接', { exact: true }).inputValue()
    expect(link).toBe('evernet://space-invite?v=1&code=other-code')
    await invite.getByRole('button', { name: '撤销邀请' }).waitFor()
    expect(await invite.getByRole('list', { name: '空间邀请列表' }).getByRole('button').allTextContents()).toEqual(['撤销邀请', '重发邀请'])
    await invite.getByRole('button', { name: '重发邀请' }).press('Enter')
    await uses.fill('100')
    await invite.getByRole('spinbutton', { name: '有效分钟数' }).fill('10')
    await invite.getByRole('button', { name: '生成邀请' }).press('Enter')
    await expect.poll(() => page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      method === 'CreateS3SpaceInvite').map(({ input }) => input.options))).toEqual([
      { max_uses: 1, ttl_seconds: 604800 }, { max_uses: 100, ttl_seconds: 600 },
    ])
    await page.keyboard.press('Escape')
    await expectClosed(invite, trigger)
    const add = page.getByRole('button', { name: '创建或加入空间' })
    for (const source of [{ name: 'invite.svg', mimeType: 'image/svg+xml', buffer: Buffer.from(svg) },
      { name: 'invite.png', mimeType: 'image/png', buffer: png }, link, 'other-code']) {
      await add.press('Enter')
      const dialog = page.getByRole('dialog', { name: '创建或加入空间' })
      await expectFocus(dialog.getByRole('tab', { name: '创建' }))
      await page.keyboard.press('ArrowRight')
      const field = dialog.getByLabel('空间邀请链接或加入码')
      await field.waitFor()
      if (typeof source === 'string') await field.fill(source)
      else {
        await dialog.getByLabel('导入二维码图片').setInputFiles(source)
        await dialog.getByText('已读取二维码。').waitFor()
        await expectFocus(field)
        expect(await field.inputValue()).toBe(link)
      }
      await field.press('Enter')
      await expectClosed(dialog, add)
    }
    expect(await page.evaluate(() => window.browserFixture.s2Calls.filter(({ method }) => method === 'JoinSpace')
      .map(({ args }) => args))).toEqual([['other-code'], ['other-code'], ['other-code'], ['other-code']])
  }, s3Browser)
}, 20_000)

it('S3 关联群冻结后逐房核对，换钥和逐人核验完成才恢复发送', async () => {
  await withDesktop({ width: 1040, height: 820 }, async (page) => {
    await page.getByRole('button', { name: '雪线空间' }).press('Enter')
    await page.getByRole('button', { name: '关联营地' }).press('Enter')
    const toggle = page.getByRole('button', { name: '空间信息' })
    await toggle.press('Enter')
    const drawer = page.getByRole('dialog', { name: '空间信息' })
    await expectFocus(drawer.getByRole('tab', { name: '联机服务' }))
    await page.keyboard.press('ArrowRight')
    await expectFocus(drawer.getByRole('tab', { name: '文件', selected: true }))
    await page.keyboard.press('ArrowRight')
    await expectFocus(drawer.getByRole('tab', { name: '成员' }))
    await drawer.getByRole('heading', { name: '群成员' }).waitFor()
    expect(await drawer.getByText(/分享历史|入群背景/).count()).toBe(0)
    await page.keyboard.press('Escape')
    await expectClosed(drawer, toggle)
    await page.evaluate(() => window.messagingFixture.setDeparture())
    await page.getByText('此群已冻结，等待退群处理完成。').waitFor({ timeout: 4500 })
    const input = page.getByRole('textbox', { name: '消息' })
    expect(await input.isDisabled()).toBe(true)
    await page.getByText('空间授权已撤，退群待处理', { exact: true }).press('Enter')
    await page.getByRole('button', { name: '重试退群' }).press('Enter')
    await page.getByText('正在更换群密钥，完成后可重试。').waitFor()
    expect(await input.isDisabled()).toBe(true)
    expect(await page.getByText('空间授权已撤，退群待处理').count()).toBe(0)
    await page.evaluate(() => window.messagingFixture.requireVerification())
    await page.getByText('@xiangdao:recommended.example · 主公钥已变更').waitFor({ timeout: 4500 })
    expect(await input.isDisabled()).toBe(true)
    expect(await page.getByRole('button', { name: '撰写待发消息' }).count()).toBe(0)
    await page.getByRole('button', { name: '核验 @xiangdao:recommended.example' }).press('Enter')
    const contact = page.getByRole('dialog', { name: '核验名片' })
    const card = contact.getByLabel('对方名片链接')
    await expectFocus(card)
    await card.fill('evernet://contact?v=1&mxid=%40xiangdao%3Arecommended.example&mk=fixture')
    await card.press('Enter')
    await expectFocus(contact.getByRole('button', { name: '确认指纹一致' }))
    await page.keyboard.press('Enter')
    await expectFocus(contact.getByRole('button', { name: '完成' }))
    await page.getByText('正在更换群密钥，完成后可重试。').waitFor()
    await page.keyboard.press('Enter')
    await expectClosed(contact, page.getByRole('button', { name: '收起会话栏' }))
    await page.getByText('正在更换群密钥，完成后可重试。').waitFor()
    expect(await input.isDisabled()).toBe(true)
    expect(await page.evaluate(() => window.messagingFixture.groupEvents)).toEqual([])
    await page.getByRole('button', { name: '撰写待发消息' }).press('Enter')
    const queued = page.getByRole('textbox', { name: '待发消息' })
    await expectFocus(queued)
    await queued.fill('换钥后的第一条消息')
    await queued.press('Enter')
    await page.getByText('换钥后的第一条消息', { exact: true }).waitFor()
    await page.getByText('正在更换群密钥，完成后可重试。').waitFor({ state: 'detached', timeout: 4500 })
    await expect.poll(() => input.isEnabled(), { timeout: 4500 }).toBe(true)
    const submitted = await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) => method === 'SendChatOperation'))
    expect(submitted).toHaveLength(1)
    expect(submitted[0].input).toMatchObject({ room_id: '!linked', operation_id: expect.stringMatching(/^[a-f0-9-]{36}$/),
      action: { kind: 'text', text: '换钥后的第一条消息' } })
    expect(await page.evaluate(() => window.messagingFixture.groupEvents)).toEqual([
      `enqueue:${submitted[0].input.operation_id}`, 'rotate:2', `send:${submitted[0].input.operation_id}`,
    ])
    expect(await page.evaluate(() => window.messagingFixture.calls.find(({ method }) => method === 'ConfirmSpaceDeparture')?.input))
      .toMatchObject({ session_generation: 41, space_id: 's3-space', departure_id: 'departure', membership_id: 'peer-member',
        matrix_room_id: '!linked', binding_id: 'binding' })
  }, s3Browser)
}, 15_000)

it('S3 清理确认从取消开始，恢复播报密钥与密文两层状态', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    await page.getByText('另一条已授权消息').waitFor()
    const clear = page.getByRole('button', { name: '清理本机历史' })
    await clear.press('Enter')
    const dialog = page.getByRole('dialog', { name: '清理本机历史' })
    await expectFocus(dialog.getByRole('button', { name: '取消' }))
    await page.keyboard.press('Escape')
    await expectClosed(dialog, clear)
    await clear.press('Enter')
    await expectFocus(dialog.getByRole('button', { name: '取消' }))
    expect(await page.evaluate(() => window.messagingFixture.calls.some(({ method }) => method === 'ClearRoomHistory'))).toBe(false)
    await dialog.getByRole('button', { name: '确认清理' }).press('Enter')
    await page.getByText('另一条已授权消息').waitFor({ state: 'detached' })
    await expectClosed(dialog, clear)
    const restore = page.getByRole('button', { name: '恢复本机历史' })
    await page.keyboard.press('Tab')
    await expectFocus(restore)
    await restore.press('Enter')
    await page.getByText('本机已有密钥').waitFor()
    await page.getByText('密文存在且已解密').waitFor()
    await page.getByText('另一条已授权消息').waitFor()
    expect(await page.evaluate(() => window.messagingFixture.calls.filter(({ method }) =>
      method === 'ClearRoomHistory' || method === 'RestoreRoomHistory').map(({ method, input }) =>
      [method, input.session_generation, input.room_id]))).toEqual([['ClearRoomHistory', 41, '!temp'], ['RestoreRoomHistory', 41, '!temp']])
  }, s3Browser)
})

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

let seededApp: string
beforeAll(async () => {
  // Bundle the alternate entry once. Each isolated page supplies its own App props.
  const fixture = await build({
    stdin: {
      contents: `
        import { createRoot } from 'react-dom/client'
        import { App } from './src/app'
        import { desktopBridge } from './src/bridge'
        const { getS2Registration, ...bootstrapBridge } = desktopBridge
        const { data, bootstrapOnly } = window.desktopSeed
        createRoot(document.getElementById('root')!).render(<App bridge={bootstrapOnly ? bootstrapBridge : desktopBridge} data={data} />)
      `,
      loader: 'tsx',
      resolveDir: fileURLToPath(new URL('..', dist)),
    },
    bundle: true,
    jsx: 'automatic',
    minify: true,
    write: false,
  })
  seededApp = fixture.outputFiles[0].text
}, 30_000)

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
  pendingMatrixSignOuts?: string[]; holdProbe?: boolean; controlDeviceReads?: boolean; holdTokenSignUp?: boolean; holdLoginReset?: boolean
  s2?: 'registered' | 'unregistered' | 'frozen'; failRegistration?: boolean; controlS2Clock?: boolean; bootstrapOnly?: boolean
  s3?: boolean; s4?: boolean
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
    await page.addInitScript(({ offline, loggedOut, recoverOnRetry, fallbackPopover, readiness, missingDefault, sessionState, firstDevice, registrationMode, pendingMatrixSignOuts, holdProbe, controlDeviceReads, holdTokenSignUp, holdLoginReset, s2, failRegistration, s3, s4 }) => {
      if (fallbackPopover) Reflect.deleteProperty(HTMLElement.prototype, 'showPopover')
      function expectReset(args: unknown[]) {
        if (args[0] !== '@test:recommended.example' || args[1] !== 'fixture-code' ||
            args[2] !== 'fixture-password1' || args[3] !== true) throw new Error('Invalid reset request')
      }
      const recommended = 'https://recommended.example'
      const account = {
        homeserverUrl: recommended, mxid: '@browser-fixture:recommended.example', deviceId: 'BROWSER', displayName: '浏览器测试账号',
        verificationState: 'verified', isFirstDevice: !!firstDevice, crossSigningReady: true,
        recoveryState: 'disabled', backupState: 'disabled', needsRecoveryPrompt: !!firstDevice,
      } as const
      let devices = [
        { deviceId: 'BROWSER', displayName: '这台电脑', isCurrent: true, verified: true, lastSeenTs: null },
        { deviceId: 'OTHER', displayName: '另一台电脑', isCurrent: false, verified: false, lastSeenTs: null },
      ]
      let defaultUrl = missingDefault ? '' : recommended
      const snapshot: Snapshot = {
        checking: false, configuration: 'valid', localCore: 'healthy', pendingMatrixSignOuts,
        service: offline ? 'degraded' : 'healthy', latencyMillis: 8,
        account: loggedOut ? null : account, sessionState: sessionState ?? 'ready', activeVerification: null,
        homeserver: { defaultUrl, effectiveUrl: defaultUrl, customUrl: '', displayName: '',
          accountRecoveryGuidance: '', registrationMode: registrationMode ?? 'open' },
        ...readiness, ...(s3 ? { sessionGeneration: 41 } : {}),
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
      let meshState = 'off'
      let network: S2NetworkStatus = { state: 'online', relayUrl: null }
      const spaces: S2Space[] = []
      const services: S2Service[] = []
      const grants: S2Grant[] = []
      const unread = { unread_count: 0, last_read_event_id: null }
      const peer = '@xiangdao:recommended.example'
      const inviteEvent = '$invite-dm'
      const joinEvent = '$join-dm'
      const fingerprint = 'pUXZR7CNXRu07/fFPkNQ8dVbVbkPnrDB5Y4AJzbN/nk'
      const s3Rooms: S3Room[] = [
        { room_id: '!dm', name: '向导私聊', kind: 'dm', peer_mxid: peer, unread,
          membership: 'invited', invite_event_id: inviteEvent,
          trust: { state: 'pending_verification', peer_confirmed: false, local_verified: false, invite_event_id: inviteEvent } },
        { room_id: '!temp', name: '临时路线', kind: 'temporary_group', unread, membership: 'joined',
          join_event_id: '$first-temp', permissions: { can_invite: true }, send: { state: 'ready', send_generation: '1' } },
        { room_id: '!linked', name: '关联营地', kind: 'space_room', space_id: 's3-space', binding_id: 'binding', unread,
          membership: 'joined', join_event_id: '$first-linked', permissions: { can_invite: true }, send: { state: 'ready', send_generation: '1' } },
      ]
      const operations = new Map<string, S3Operation>()
      const s3Timeline: Record<string, S3TimelineItem[]> = { '!temp': [{
        event_id: '$old', kind: 'message', text: '另一条已授权消息', timestamp_ms: 1, sender_mxid: peer, edited: false,
      }] }
      if (s4) s3Timeline['!temp'] = (['$photo', '$sound'] as const).map((event_id) => ({
        event_id, kind: 'message', text: '[附件]', timestamp_ms: 1, sender_mxid: peer, edited: false,
      }))
      const originalTimeline = s3Timeline['!temp'].slice()
      let s3Revision = 1
      let departure: S3SpaceDeparture | undefined
      let generation = '1'
      let rotated = generation
      let needsVerification = false
      const s3Invites: S3SpaceInvite[] = []
      window.messagingFixture = {
        calls: [],
        groupEvents: [],
        sendMode: 'sent',
        setTrust(trust) {
          const room = s3Rooms[0]
          if (room.kind === 'dm') s3Rooms[0] = { ...room, trust }
          s3Revision++
        },
        requireVerification() {
          needsVerification = true
          s3Revision++
        },
        setDeparture() {
          departure = { space_id: 's3-space', departure_id: 'departure', mxid: peer, membership_id: 'peer-member',
            rooms: [{ matrix_room_id: '!linked', binding_id: 'binding', status: 'pending' }] }
          s3Revision++
        },
        loadFailedReply() {
          operations.set('host-reply', { operation_id: 'host-reply', room_id: '!temp', state: 'failed', reason: 'REASON_UNAVAILABLE',
            action: { kind: 'reply', target_event_id: '$old', text: '宿主原回复' } })
          s3Timeline['!temp'] = [{ event_id: '$old', kind: 'undecryptable', timestamp_ms: 1, sender_mxid: peer }]
        },
        syncRedaction() {
          const { event_id, operation_id, timestamp_ms, sender_mxid } = s3Timeline['!temp'][0]
          s3Timeline['!temp'][0] = { kind: 'redacted', event_id, operation_id, timestamp_ms, sender_mxid }
          s3Revision++
        },
        rejoinTemporary() {
          s3Rooms[1] = { ...s3Rooms[1], membership: 'joined', join_event_id: '$next-temp' }
          s3Revision++
        },
      }
      if (s3) spaces.push({ spaceId: 's3-space', name: '雪线空间' })
      let selections = 0
      const directFiles: unknown[] = []
      const source = { resource_ref: 'priv:cb86a8a4-67fe-4182-8a33-0faa44ad00a4', source_id: 'pass' }
      let privateGrant = { ...source, grant_id: 'pass-a', visitor_device_ref: 'device-a',
        status: 'pending', hard_exp: null as number | null }
      function s3Call(method: string, input: Record<string, unknown>) {
        if (method === 'GetSystemMesh' || method === 'SetSystemMesh') {
          if (method === 'SetSystemMesh') meshState = input.enabled ? 'on' : 'off'
          return { ok: true, value: { state: meshState, dns: true, addresses: {} } }
        }
        if (typeof input.max_bytes === 'number' && input.max_bytes > 96 * 1024) throw new Error('RPC page byte limit exceeded')
        const roomId = String(input.room_id)
        const response = (value: unknown) => ({ ok: true, value: structuredClone(value), session_generation: 41, revision: ++s3Revision })
        const page = (items: unknown[]) => response({ items, next_cursor: null })
        function complete(operation: S3Operation) {
          const eventId = `$message-${operation.operation_id}` as const
          const state = { ...operation, state: 'sent', event_id: eventId } as const
          operations.set(operation.operation_id, state)
          if (operation.action.kind === 'redact') return response(state)
          s3Timeline[operation.room_id] = [{
            event_id: eventId, kind: 'message', text: operation.action.text ?? '', edited: false, timestamp_ms: 2,
            operation_id: operation.operation_id, sender_mxid: account.mxid,
          }, ...(s3Timeline[operation.room_id] ?? [])]
          s3Revision++
          return response(state)
        }
        switch (method) {
          case 'ListRooms': return page(s3Rooms.map((room) => room.kind !== 'space_room' ? room : {
            ...room, send: needsVerification ?
              { state: 'pending_verification', send_generation: generation, pending_members: [{ mxid: peer, reason: 'key_changed' }] } :
              { state: rotated === generation ? 'ready' : 'rotating_keys', send_generation: generation },
          }))
          case 'ListRoomInvites': return page(s3Rooms[0].membership === 'invited' ?
            [{ room_id: '!dm', invite_event_id: inviteEvent, inviter_mxid: peer, invitee_mxid: account.mxid }] : [])
          case 'ListSpaceFiles': return page([{ ...source, target: { kind: 'space_file', space_id: 's3-space' },
            origin_mxid: account.mxid, origin_device_ref: 'this-device', filename: '山口.png', plaintext_size: 512, mime_type: 'image/png', published_at: 100 }])
          case 'ListDirectFiles': return page(directFiles)
          case 'ListFileGrants': return page(input.resource_ref === source.resource_ref ? [privateGrant] : [])
          case 'ApproveFileGrant':
            if (Number(input.hard_exp) < Date.parse('2090-01-01') / 1000) {
              return { ok: false, reason: 'REASON_FILE_BINDING_PROOF_INVALID' }
            }
            privateGrant = { ...privateGrant, status: 'approved', hard_exp: Number(input.hard_exp) }
            return response(privateGrant)
          case 'ChooseS4File': return response({ filename: '冰湖.png', size: 512, selection_token: 'native-' + ++selections })
          case 'PublishPrivateFile':
          case 'CreateFileSource': {
            if ((input.target as { visitor_device_ref?: string }).visitor_device_ref === 'unverified') {
              return { ok: false, reason: 'REASON_FILE_BINDING_PROOF_INVALID' }
            }
            const card = { resource_ref: input.resource_ref, target: input.target, origin_mxid: account.mxid, origin_device_ref: 'this-device',
              filename: '冰湖.png', plaintext_size: 512, mime_type: 'image/png', published_at: 100,
              source_id: 'lake-' + directFiles.length }
            directFiles.push(card)
            return response(card)
          }
          case 'RevokeFileSource': return response(null)
          case 'ClosePrivateFile':
            directFiles.length = 0
            return response(null)
          case 'BeginAudioRecording': return response({ recording_id: 'mic' })
          case 'AppendAudioRecordingChunk':
          case 'CancelAudioRecording': return response(null)
          case 'FinishAudioRecordingAndSend': return response({ state: 'sent' })
          case 'ListAttachmentCards': return { ok: true, value: { next_cursor: null, items: [{
            event_id: '$photo', resource_ref: 'chat:photo', source_id: 'mountain', access: 'available', media_kind: 'image',
            filename: '山脊.png', mime_type: 'image/png', plaintext_size: 40000,
            thumbnail_base64: 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8_x8AAwMCAO-rRl8AAAAASUVORK5CYII',
          }, {
            event_id: '$sound', resource_ref: 'chat:sound', source_id: 'sound', access: 'available', media_kind: 'file',
            filename: '风声.wav', mime_type: 'audio/wave', plaintext_size: 80044,
          }] } }
          case 'OpenFilePreview': {
            const sound = input.source_id === 'sound'
            const token = sound ? 'wind' : 'ridge'
            return { ok: true, value: { session_generation: 41, token, url: 'mygo://localhost/__evernet_preview/' + token,
              mime_type: sound ? 'audio/wav' : 'image/png', expires_at: 2000000000 } }
          }
          case 'CloseFilePreview': return { ok: true, value: null }
          case 'GetS4TransferSnapshot': return { ok: true, value: { session_generation: 41, revision: 1,
            capsule: { active: s4 ? 1 : 0, failed: 0, paused: 0 },
            policy: { contribute: false, rate_limit_bytes_per_second: null, cache_quota_bytes: 100,
              allow_on_battery: false, allow_metered_network: false },
            tasks: s4 ? [{ task_id: 'peak', source: { resource_ref: 'chat:photo', source_id: 'mountain' },
              filename: '山脊.png', direction: 'download', status: 'active', bytes_transferred: 20000, total_bytes: 40000 }] : [],
          } }
          case 'SetS4TransferPolicy': return { ok: true, value: null }
          case 'ClearS4TransferCache':
            if (!s4) throw new Error('method BootstrapBridge.ClearS4TransferCache is not bound')
            return { ok: true, value: { cleared: 4, skipped: 1 } }
          case 'SetFileTaskAction': return { ok: true, value: null }
          case 'ListTimeline': return page(s3Timeline[roomId] ?? [])
          case 'ListChatOperations': return page([...operations.values()].filter((operation) => operation.room_id === roomId))
          case 'MarkReadPrivately': return response(unread)
          case 'ListRoomMembers': return page([{ mxid: account.mxid, membership: 'joined', join_event_id: '$own', can_remove: false }])
          case 'ListSpaceMembers': return response([{ mxid: account.mxid, role: 'owner', membership_id: 'own-space' },
            { mxid: peer, role: 'member', membership_id: 'peer-member' }])
          case 'ListSpaceRooms': return response([{ matrix_room_id: '!linked', name: '关联营地', creator_mxid: account.mxid,
            binding_id: 'binding', send_generation: generation, frozen: departure?.rooms[0].status === 'pending' }])
          case 'ListSpaceDepartures': return response(departure ? [departure] : [])
          case 'ConfirmSpaceDeparture': {
            if (!departure || input.departure_id !== departure.departure_id || input.binding_id !== 'binding') throw new Error('Stale departure')
            const receipt = { ...departure, rooms: [{ ...departure.rooms[0], status: 'confirmed' }] }
            departure = undefined
            generation = '2'
            s3Revision++
            return response(receipt)
          }
          case 'GetContactCard': return response(`evernet://contact?v=1&mxid=${encodeURIComponent(account.mxid)}&mk=${encodeURIComponent(fingerprint)}`)
          case 'InspectContactCard': return response({ mxid: peer, master_key_fingerprint: fingerprint })
          case 'VerifyContact':
            if ((input.contact as { mxid: string }).mxid === peer) needsVerification = false
            s3Revision++
            return response(null)
          case 'AcceptRoomInvite': {
            if (input.invite_event_id !== inviteEvent) throw new Error('Stale invitation')
            const { room_id, name, unread } = s3Rooms[0]
            s3Rooms[0] = { room_id, name, unread, kind: 'dm', peer_mxid: peer, membership: 'joined', join_event_id: joinEvent,
              trust: { state: 'pending_join_confirmation', invite_event_id: inviteEvent, join_event_id: joinEvent } }
            s3Revision++
            return response(s3Rooms[0])
          }
          case 'SendChatOperation': {
            const operation = { operation_id: String(input.operation_id), room_id: roomId, action: input.action as S3ChatAction }
            if (roomId === '!linked') {
              const events = window.messagingFixture.groupEvents
              const pending = { ...operation, state: 'sending' } as const
              operations.set(operation.operation_id, pending)
              events.push(`enqueue:${operation.operation_id}`)
              s3Revision++
              queueMicrotask(() => {
                if (departure || needsVerification || operations.get(operation.operation_id) !== pending) return
                if (rotated !== generation) {
                  rotated = generation
                  events.push(`rotate:${rotated}`)
                }
                events.push(`send:${operation.operation_id}`)
                complete(pending)
              })
              return response(pending)
            }
            if (window.messagingFixture.sendMode === 'unaccepted') {
              s3Timeline[roomId] = [
                { event_id: '$old', kind: 'undecryptable', timestamp_ms: 1, sender_mxid: peer },
                { event_id: '$missing', kind: 'undecryptable', timestamp_ms: 0, sender_mxid: peer },
              ]
              s3Revision++
              throw new Error('Lost reply before local acceptance')
            }
            if (window.messagingFixture.sendMode === 'drop') {
              operations.set(operation.operation_id, { ...operation, state: 'failed', reason: 'REASON_UNAVAILABLE' })
              s3Revision++
              throw new Error('Lost send receipt')
            }
            if (window.messagingFixture.sendMode === 'queue') {
              const pending = { ...operation, state: 'sending' } as const
              operations.set(operation.operation_id, pending)
              s3Revision++
              return response(pending)
            }
            return complete({ ...operation, state: 'sending' })
          }
          case 'RetryChatOperation': {
            const operation = operations.get(String(input.operation_id))!
            if (operation.operation_id !== 'host-reply') return complete(operation)
            const pending = { ...operation, state: 'reconciling', event_id: undefined } as const
            operations.set(operation.operation_id, pending)
            window.browserFixture.holdS2.push('ListChatOperations')
            return response(pending)
          }
          case 'CancelChatOperation': {
            const operation = { ...operations.get(String(input.operation_id))!, state: 'cancelled' } as S3Operation
            operations.set(operation.operation_id, operation)
            s3Revision++
            return response(operation)
          }
          case 'ClearRoomHistory':
            s3Timeline[roomId] = []
            s3Revision++
            return response({ room_id: roomId, boundary_event_id: '$old' })
          case 'RestoreRoomHistory':
            if (operations.has('host-reply')) window.browserFixture.holdS2.push('ListChatOperations')
            if (window.messagingFixture.sendMode === 'unaccepted') {
              s3Timeline[roomId] = [...originalTimeline, s3Timeline[roomId][1]]
              s3Revision++
              return response({ room_id: roomId, key_recovery: 'missing_recovery_key',
                ciphertext_status: 'present_undecryptable', next_cursor: null })
            }
            s3Timeline[roomId] = originalTimeline
            s3Revision++
            return response({ room_id: roomId, key_recovery: 'local_present', ciphertext_status: 'present_decrypted', next_cursor: null })
          case 'ListSpaceInvites': return response(s3Invites)
          case 'CreateS3SpaceInvite': {
            const options = input.options as { max_uses: number; ttl_seconds: number }
            const created = { invite_id: `invite-${s3Invites.length + 1}`, created_at: new Date().toISOString(),
              expires_at: new Date(Date.now() + options.ttl_seconds * 1000).toISOString(), max_uses: options.max_uses }
            s3Invites.push({ ...created, used_count: 0, status: 'active' })
            s3Revision++
            return response({ ...created, code: 'other-code' })
          }
          case 'RevokeSpaceInvite': {
            const invitation = s3Invites.find((entry) => entry.invite_id === input.invite_id)!
            invitation.status = 'revoked'
            s3Revision++
            return response(null)
          }
          default: return undefined
        }
      }
      window.browserFixture = {
        clearPendingSignOuts() { snapshot.pendingMatrixSignOuts = [] },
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
        grants,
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
      window.hostFixture = { confirmation: '', transfers: false, draining: false, keyring: 'ready' }
      Object.assign(window, {
        mygo: {
          on(name: string, listener: (value: unknown) => void) {
            const handler = (event: Event) => listener((event as CustomEvent).detail)
            window.addEventListener(name, handler)
            return () => window.removeEventListener(name, handler)
          },
          async call(method: string, ...args: string[]) {
            switch (method) {
              case 'BootstrapBridge.GetHostState':
                return { ...window.hostFixture, diagnosticGeneration: snapshot.sessionGeneration ?? 0, autoUpload: false, quitOnClose: false }
              case 'BootstrapBridge.RetryUnlock':
                window.hostFixture.keyring = 'ready'
                return { ...window.hostFixture }
              case 'BootstrapBridge.ResolveQuit':
                if (args[0] !== window.hostFixture.confirmation) return false
                window.hostFixture.confirmation = ''
                window.hostFixture.draining = Boolean(args[1])
                return true
              case 'BootstrapBridge.UploadDiagnosticBundle':
                return (args[0] as unknown as { session_generation: number }).session_generation === 41
                  ? { ok: true, value: 'diagnostic-41' } : { ok: false, reason: 'stale_session' }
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
              case 'BootstrapBridge.ResetLoginPassword':
                if (args[1] === 'rate-limited-code') throw new Error('REASON_RATE_LIMITED')
                expectReset(args)
                if (holdLoginReset) await new Promise<never>((_, reject) => {
                  window.browserFixture.rejectLoginReset = () => reject(new Error('REASON_RATE_LIMITED'))
                })
                return
              case 'BootstrapBridge.RecoverWithKey':
                throw new Error('Fixture recovery key rejected')
              case 'BootstrapBridge.DeleteDevice':
                if (args[0] !== 'OTHER') throw new Error('Wrong device selection')
                if (args[1] !== 'synthetic-browser-password') throw new Error('Fixture password rejected')
                window.browserFixture.deletedDevices.push(args[0])
                devices = devices.filter((device) => device.deviceId !== args[0])
                return devices.slice()
              default:
                if (s3 && typeof args[0] === 'object' && args[0] !== null && 'session_generation' in args[0]) {
                  const name = method.replace('BootstrapBridge.', '')
                  const input = args[0] as Record<string, unknown>
                  window.messagingFixture.calls.push({ method: name, input })
                  if (input.session_generation !== 41) throw new Error('Wrong messaging session')
                  const value = s3Call(name, input)
                  const held = holdBridgeCall(name)
                  if (held) await held
                  if (value) return value
                }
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
                      if (!s3 || !spaces.some(({ spaceId }) => spaceId === space.spaceId)) spaces.push(space)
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
      pendingMatrixSignOuts: options.pendingMatrixSignOuts,
      holdLoginReset: options.holdLoginReset,
      holdProbe: options.holdProbe, controlDeviceReads: options.controlDeviceReads, holdTokenSignUp: options.holdTokenSignUp,
      s2: options.s2, failRegistration: options.failRegistration, s3: options.s3, s4: options.s4,
    })
    if (options.data || options.bootstrapOnly) {
      await page.addInitScript((seed) => { window.desktopSeed = seed }, {
        data: options.data, bootstrapOnly: options.bootstrapOnly,
      })
      await page.route(`${origin}/app.js`, (route) => route.fulfill({
        contentType: 'text/javascript',
        body: seededApp,
      }))
    }
    await page.addInitScript(monitorPrimaryCopy)
    await page.goto(origin)
    if (!options.loggedOut && options.sessionState !== 'restoring') await page.getByRole('button', { name: '空间信息' }).waitFor()
    await exercise(page)
    expect(await page.evaluate(() => window.finishCopyAudit())).toEqual([])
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
    await page.getByRole('button', { name: '用恢复密钥恢复聊天记录' }).click()
    const dialog = page.getByRole('dialog', { name: '用恢复密钥恢复聊天记录' })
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

it('S4 attachment thumbnail, preview and transfer controls support keyboard navigation', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    expect(await page.locator('meta[http-equiv="Content-Security-Policy"]').getAttribute('content')).toBe(s4DesktopCSP)
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    const thumbnail = page.getByRole('img', { name: '图片缩略图' })
    expect(await thumbnail.getAttribute('src')).toMatch(/^blob:/)
    await expect.poll(() => thumbnail.evaluate((node) => (node as HTMLImageElement).naturalWidth)).toBe(1)
    const trigger = page.getByRole('button', { name: '查看原图' })
    await trigger.press('Enter')
    const dialog = page.getByRole('dialog', { name: '山脊.png' })
    await expectFocus(dialog.getByRole('button', { name: '关闭山脊.png' }))
    expect(await dialog.getByRole('img').getAttribute('src')).toBe('mygo://localhost/__evernet_preview/ridge')
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)
    const transfers = page.getByRole('button', { name: '传输任务' })
    await transfers.press('Enter')
    const panel = page.getByRole('dialog', { name: '传输任务' })
    await expectFocus(panel.getByRole('button', { name: '关闭传输任务' }))
    await panel.getByRole('button', { name: '暂停' }).press('Enter')
    const cancel = panel.getByRole('button', { name: '取消', exact: true })
    await cancel.press('Enter')
    await expectFocus(panel.getByRole('button', { name: '保留' }))
    await page.keyboard.press('Enter')
    await expectFocus(cancel)
    await cancel.press('Enter')
    await panel.getByRole('button', { name: '确认取消' }).press('Enter')
    await expectFocus(panel.getByRole('button', { name: '关闭传输任务' }))
    const calls = await page.evaluate(() => window.messagingFixture.calls)
    expect(calls).toContainEqual({ method: 'OpenFilePreview', input: { session_generation: 41, resource_ref: 'chat:photo', source_id: 'mountain' } })
    expect(calls).toContainEqual({ method: 'CloseFilePreview', input: { session_generation: 41, token: 'ridge' } })
    expect(calls.filter(({ method }) => method === 'SetFileTaskAction').map(({ input }) => input)).toEqual([
      { session_generation: 41, task_id: 'peak', action: 'pause' },
      { session_generation: 41, task_id: 'peak', action: 'cancel' },
    ])
    await page.keyboard.press('Escape')
    await expectFocus(transfers)
  }, { ...s3Browser, s4: true })
})

it('S4 file audio plays from memory and returns focus on host revocation', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    const wav = Buffer.alloc(80044, 128)
    Buffer.from('52494646a438010057415645666d74201000000001000100401f0000401f0000010008006461746180380100', 'hex').copy(wav)
    await page.route(origin + '/__evernet_preview/wind', (route) => route.fulfill({ contentType: 'audio/wav', body: wav }))
    await page.evaluate(() => {
      const request = window.fetch
      window.fetch = (url, init) => request(url === 'mygo://localhost/__evernet_preview/wind' ? '/__evernet_preview/wind' : url, init)
    })
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: '临时路线' }).press('Enter')
    const trigger = page.getByRole('button', { name: '播放音频' })
    await trigger.press('Enter')
    const dialog = page.getByRole('dialog', { name: '风声.wav' })
    await expectFocus(dialog.getByRole('button', { name: '关闭风声.wav' }))
    const audio = dialog.getByLabel('风声.wav', { exact: true })
    expect(await audio.getAttribute('src')).toMatch(/^blob:/)
    await expect.poll(() => audio.evaluate((node: HTMLAudioElement) => node.currentTime)).toBeGreaterThan(0)
    const stopped = await audio.evaluate((node: HTMLAudioElement) => {
      window.dispatchEvent(new CustomEvent('s4:preview-revoked', {
        detail: { session_generation: 41, token: 'wind', source_id: 'sound' },
      }))
      return node.paused && !node.hasAttribute('src')
    })
    expect(stopped).toBe(true)
    await expectClosed(dialog, trigger)
  }, { ...s3Browser, s4: true })
})


it('S4 records microphone PCM in order and releases the stream on cancel and send', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).click()
    await page.getByRole('button', { name: '临时路线' }).click()
    await page.evaluate(() => {
      const context = new AudioContext()
      const tone = context.createOscillator()
      tone.start()
      const tracks: MediaStreamTrack[] = []
      let denied = true
      Object.defineProperty(navigator, 'mediaDevices', { value: {
        async getUserMedia() {
          if (denied) {
            denied = false
            throw new DOMException('permission denied', 'NotAllowedError')
          }
          const output = context.createMediaStreamDestination()
          tone.connect(output)
          tracks.push(...output.stream.getTracks())
          return output.stream
        },
      } })
      const encode = window.btoa
      window.encodedFrames = 0
      window.btoa = value => {
        window.encodedFrames++
        return encode(value)
      }
      Object.assign(window, { tracks })
    })
    const voice = page.getByRole('button', { name: '语音', exact: true })
    await voice.click()
    await page.getByText('麦克风不可用，请检查设备和录音权限。').waitFor()
    await holdS2(page, 'AppendAudioRecordingChunk')
    for (const name of ['取消录音', '停止并发送']) {
      await voice.click()
      await page.getByText('0:01 / 1:00').waitFor()
      if (name === '取消录音') expect(await page.evaluate(() => window.encodedFrames)).toBe(1)
      await page.getByRole('button', { name }).click()
      await voice.waitFor()
      if (name === '取消录音') await page.evaluate(() => window.browserFixture.finishS2.AppendAudioRecordingChunk())
    }
    expect(await page.evaluate(() => window.tracks.map(t => t.readyState)))
      .toEqual(['ended', 'ended'])
    const calls = await page.evaluate(() => window.messagingFixture.calls.filter(c => c.method.includes('AudioRecording')))
    const cancel = calls.findIndex(c => c.method === 'CancelAudioRecording')
    expect(cancel).toBeGreaterThan(1)
    expect(calls.filter(c => c.method === 'FinishAudioRecordingAndSend')).toHaveLength(1)
    const chunks = calls.slice(cancel + 2, -1)
    let bytes = 0
    for (const [sequence, { input }] of chunks.entries()) {
      expect(input).toMatchObject({ recording_id: 'mic', sequence, session_generation: 41 })
      const data = Buffer.from(String(input.chunk_base64), 'base64')
      expect(data.length).toBeLessThanOrEqual(65536)
      bytes += data.length
    }
    expect(bytes).toBeGreaterThanOrEqual(32000)
    expect(calls.at(-1)?.input.duration_ms).toBe(Math.floor(bytes / 32))
  }, { ...s3Browser, s4: true })
}, 15000)

it('S4 private direct files support keyboard publishing, single-device sources and confirmation focus', async () => {
  await withDesktop({ width: 1030, height: 780 }, async (page) => {
    await page.getByRole('button', { name: '私聊', exact: true }).press('Enter')
    await page.getByRole('button', { name: /向导私聊/ }).press('Enter')
    const toggle = page.getByRole('button', { name: '联机与文件' })
    await toggle.press('Enter')
    const drawer = page.getByRole('dialog', { name: '联机与文件' })
    await expectFocus(drawer.getByRole('tab', { name: '联机服务' }))
    await page.keyboard.press('ArrowRight')
    await expectFocus(drawer.getByRole('tab', { name: '文件', selected: true }))
    await drawer.getByRole('button', { name: '选择文件' }).press('Enter')
    const publish = drawer.getByRole('button', { name: '发布固定版本' })
    await publish.press('Enter')
    const target = drawer.getByLabel('目标设备标识')
    await expectFocus(target)
    expect(await target.getAttribute('aria-invalid')).toBe('true')
    await target.fill('unverified')
    await publish.press('Enter')
    const choose = drawer.getByRole('button', { name: '选择文件' })
    await drawer.getByRole('alert').filter({ hasText: /身份核验失败.*请重新选择文件/ }).waitFor()
    await expectFocus(choose)
    await choose.press('Enter')
    await target.fill('device-a')
    await publish.press('Enter')
    const card = drawer.getByRole('article', { name: '冰湖.png' }).first()
    await card.getByText('目标设备 device-a').waitFor()
    expect(await card.getByLabel('目标设备标识').count()).toBe(0)
    await card.getByRole('button', { name: '撤销来源' }).press('Enter')
    await page.getByRole('button', { name: '确认撤销' }).press('Enter')
    await card.getByText(/已撤销.*不可恢复/).waitFor()
    expect(await card.getByLabel('目标设备标识').count()).toBe(0)
    await card.getByRole('button', { name: '添加定向来源' }).press('Enter')
    await drawer.getByText('目标设备 device-a').nth(1).waitFor()
    const calls = await page.evaluate(() => window.messagingFixture.calls
      .filter(({ method }) => ['PublishPrivateFile', 'CreateFileSource'].includes(method)).map(({ input }) => input))
    expect(calls[0].resource_ref).not.toBe(calls[1].resource_ref)
    expect(calls.slice(1)).toEqual([
      { session_generation: 41, resource_ref: expect.stringMatching(/^priv:/), selection_token: 'native-2',
        target: { kind: 'direct_file', visitor_device_ref: 'device-a' } },
      { session_generation: 41, resource_ref: calls[1].resource_ref, target: { kind: 'direct_file', visitor_device_ref: 'device-a' } },
    ])
    const close = card.getByRole('button', { name: '关闭版本' })
    await close.press('Enter')
    const dialog = page.getByRole('dialog', { name: '关闭版本' })
    await expectFocus(dialog.getByRole('button', { name: '取消' }))
    await page.keyboard.press('Escape')
    await expectClosed(dialog, close)
    await close.press('Enter')
    await dialog.getByRole('button', { name: '确认关闭' }).press('Enter')
    await drawer.getByText('暂无私有文件').waitFor()
    await page.keyboard.press('Escape')
    await expectClosed(drawer, toggle)
  }, s3Browser)
}, 20_000)

it('S4 private space approval in a docked drawer focuses invalid deadlines and removes editing after approval', async () => {
  await withDesktop({ width: 1280, height: 820 }, async (page) => {
    await page.getByRole('button', { name: '雪线空间' }).press('Enter')
    const toggle = page.getByRole('button', { name: '空间信息' })
    await toggle.press('Enter')
    const drawer = page.getByRole('complementary', { name: '空间信息' })
    await drawer.getByRole('tab', { name: '文件' }).press('Enter')
    const grant = drawer.getByRole('group', { name: '申请设备 device-a' })
    const deadline = grant.getByLabel('固定截止时间')
    const approve = grant.getByRole('button', { name: '批准申请' })
    await approve.press('Enter')
    await expectFocus(deadline)
    expect(await grant.getByRole('alert').textContent()).toBe('请选择将来的截止时间。')
    await deadline.fill('2088-01-01T12:00')
    await approve.press('Enter')
    await expectFocus(deadline)
    expect(await deadline.evaluate((field) => document.getElementById(field.getAttribute('aria-describedby')!)?.textContent))
      .toMatch(/身份核验失败/)
    await deadline.fill('2099-01-01T12:00')
    await approve.press('Enter')
    await grant.getByText('已批准').waitFor()
    expect(await deadline.count()).toBe(0)
    await expectFocus(grant)
    expect(await drawer.evaluate((node) => node.scrollWidth <= node.clientWidth)).toBe(true)
    await grant.getByRole('button', { name: '撤销授权' }).press('Escape')
    await expectClosed(drawer, toggle)
  }, s3Browser)
}, 15_000)

it.each([true, false])('S4 transfer settings preserve keyboard focus and drafts with cache support %s', async (s4) => {
  await withDesktop({ width: 780, height: 660 }, async (page) => {
    const opener = page.getByRole('button', { name: '设置', exact: true })
    await opener.press('Enter')
    const settings = page.getByRole('dialog', { name: '设置' })
    await settings.getByRole('tab', { name: '联机与传输' }).press('Enter')
    const manual = settings.getByRole('switch', { name: '手动标记当前网络为计费网络' })
    await manual.press('Space')
    const quota = settings.getByLabel('密文缓存配额（GiB）')
    const rate = settings.getByLabel('上下行限速（KiB/s）')
    await rate.pressSequentially('1e')
    await quota.fill('-2')
    await quota.press('Enter')
    await expectFocus(rate)
    expect(await rate.getAttribute('aria-invalid')).toBe('true')
    await quota.fill('3')
    await page.keyboard.press('Escape')
    // Escape hides the native dialog before its close event unmounts it.
    await expectClosed(page.locator('dialog.settings-dialog'), opener)
    await opener.press('Enter')
    await settings.getByRole('tab', { name: '联机与传输' }).press('Enter')
    expect(await quota.inputValue()).toBe('3')
    expect(await manual.getAttribute('aria-checked')).toBe('true')
    expect(await rate.inputValue()).toBe('1e')
    await rate.fill('')
    await quota.fill('-2')
    await rate.press('Enter')
    await expectFocus(quota)
    await quota.fill('3')
    const clear = settings.getByRole('button', { name: '清理密文缓存', exact: true })
    await clear.press('Enter')
    const dialog = page.getByRole('dialog', { name: '清理密文缓存' })
    await expectFocus(dialog.getByRole('button', { name: '取消' }))
    await page.keyboard.press('Escape')
    await expectClosed(dialog, clear)
    await clear.press('Enter')
    await dialog.getByRole('button', { name: '确认清理' }).press('Enter')
    await settings.getByText(s4 ? '已清理 4 项，跳过 1 项' : '当前版本不支持清理密文缓存。').waitFor()
    await expectFocus(clear)
    expect(await clear.getAttribute('aria-disabled')).toBe(String(!s4))
    expect(await quota.inputValue()).toBe('3')
    expect(await manual.getAttribute('aria-checked')).toBe('true')
    const submit = s4 ? quota : settings.getByRole('button', { name: '保存传输设置' })
    await submit.press('Enter')
    await settings.getByText('传输设置已保存').waitFor()
    await expectFocus(submit)
    const calls = await page.evaluate(() => window.messagingFixture.calls)
    expect(calls.filter(({ method }) => method === 'ClearS4TransferCache')).toEqual([
      { method: 'ClearS4TransferCache', input: { session_generation: 41 } },
    ])
    expect(calls).toContainEqual({ method: 'SetS4TransferPolicy', input: { session_generation: 41, policy: {
      manual_metered_network: true, cache_quota_bytes: 3221225472, rate_limit_bytes_per_second: null,
      allow_on_battery: false, allow_metered_network: false, contribute: false,
    } } })
    await page.keyboard.press('Escape')
    await expectClosed(settings, opener)
  }, { ...s3Browser, s4 })
})

it('320px 键盘找回登录密码，返回登录时清空凭据并恢复焦点', async () => {
  await withDesktop({ width: 320, height: 640 }, async (page) => {
    const trigger = page.getByRole('button', { name: '忘记登录密码' })
    await trigger.press('Enter')
    const dialog = page.getByRole('dialog', { name: '忘记登录密码' })
    const id = dialog.getByLabel('完整账号')
    await expectFocus(id)
    await id.fill('@test:recommended.example')
    await dialog.getByLabel('登录恢复口令').fill('fixture-code')
    await dialog.getByLabel('新登录密码').fill('fixture-password1')
    await dialog.getByRole('checkbox').press('Space')
    await dialog.getByRole('button', { name: '重设登录密码' }).press('Enter')
    await dialog.getByText('登录密码已重设，请用新密码登录。').waitFor()
    await expectFocus(dialog.getByRole('button', { name: '返回登录' }))
    await page.keyboard.press('Escape')
    await expectClosed(dialog, trigger)
    await trigger.press('Enter')
    await expectFocus(id)
    expect(await dialog.getByLabel('登录恢复口令').inputValue()).toBe('')
    expect(await dialog.getByLabel('新登录密码').inputValue()).toBe('')
    expect(await dialog.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true)
  }, { loggedOut: true })
})

it('键盘找回限流时保留密码框焦点，切换退出选项即清除表单错误', async () => {
  await withDesktop({ width: 320, height: 640 }, async (page) => {
    await page.getByRole('button', { name: '忘记登录密码' }).press('Enter')
    const dialog = page.getByRole('dialog', { name: '忘记登录密码' })
    const token = dialog.getByLabel('登录恢复口令')
    const password = dialog.getByLabel('新登录密码')
    await dialog.getByLabel('完整账号').fill('@test:recommended.example')
    await token.fill('rate-limited-code')
    await password.fill('fixture-password1')
    await password.press('Enter')
    const alert = dialog.getByRole('alert').filter({ hasText: '重设次数过多，请稍后再试。' })
    await alert.waitFor()
    await expectFocus(password)
    expect(await dialog.locator('input[aria-invalid="true"]').count()).toBe(0)
    expect(await token.getAttribute('aria-describedby')).toBeNull()
    expect(await token.inputValue()).toBe('')
    expect(await password.inputValue()).toBe('')
    const detail = dialog.getByText('REASON_RATE_LIMITED')
    expect(await detail.count()).toBe(1)
    expect(await detail.isVisible()).toBe(false)
    await dialog.getByRole('checkbox').press('Space')
    expect(await alert.count()).toBe(0)
    expect(await detail.count()).toBe(0)
  }, { loggedOut: true })
})

it('忙碌态守卫拒绝仅用 aria-disabled 和事件拦截锁定的文本框', async () => {
  await withDesktop({ width: 320, height: 640 }, async page => {
    await page.evaluate(() => {
      const input = document.createElement('input')
      input.setAttribute('aria-label', '测试文本框')
      input.setAttribute('aria-disabled', 'true')
      input.addEventListener('beforeinput', event => event.preventDefault())
      document.body.prepend(input)
      input.focus()
    })
    const field = page.getByLabel('测试文本框')
    await expect(expectBusyControl(page, field, { kind: 'text', value: '' })).rejects.toThrow(/readOnly/)
  }, { loggedOut: true })
})

it('勾选退出其他设备后按 Enter 提交，等待期间保留焦点并锁定选项，失败后可取消勾选清错', async () => {
  await withDesktop({ width: 320, height: 640 }, async (page) => {
    await page.getByRole('button', { name: '忘记登录密码' }).press('Enter')
    const dialog = page.getByRole('dialog', { name: '忘记登录密码' })
    await dialog.getByLabel('完整账号').fill('@test:recommended.example')
    await dialog.getByLabel('登录恢复口令').fill('fixture-code')
    await dialog.getByLabel('新登录密码').fill('fixture-password1')
    const choice = dialog.getByRole('checkbox', { name: /同时退出其他设备/ })
    await choice.press('Space')
    await page.keyboard.press('Enter')
    await expect.poll(() => page.evaluate(() => Boolean(window.browserFixture.rejectLoginReset))).toBe(true)
    await expectBusyControl(page, choice, { kind: 'checkbox', checked: true })
    await page.keyboard.press('Shift+Tab')
    await expectBusyControl(page, dialog.getByLabel('新登录密码'), { kind: 'text', value: '' })
    await page.keyboard.press('Shift+Tab')
    await expectBusyControl(page, dialog.getByLabel('登录恢复口令'), { kind: 'text', value: '' })
    await page.keyboard.press('Shift+Tab')
    await expectBusyControl(page, dialog.getByLabel('完整账号'), { kind: 'text', value: '@test:recommended.example' })
    await choice.focus()
    await page.evaluate(() => window.browserFixture.rejectLoginReset!())
    const alert = dialog.getByRole('alert').filter({ hasText: '重设次数过多，请稍后再试。' })
    await alert.waitFor()
    await expectFocus(choice)
    await page.keyboard.press('Space')
    expect(await choice.isChecked()).toBe(false)
    expect(await alert.count()).toBe(0)
    expect(await dialog.getByText('REASON_RATE_LIMITED').count()).toBe(0)
  }, { loggedOut: true, holdLoginReset: true })
})
