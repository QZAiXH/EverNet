// @vitest-environment node
import { expect, it } from 'vitest'
import { s4DesktopCSP } from '@evernet/shared-ts'
import { origin, s3Browser, withDesktop, expectFocus, expectClosed, holdS2 } from './desktop-browser.test-helpers'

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
