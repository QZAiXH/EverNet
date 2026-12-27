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
import { afterAll, beforeAll, expect } from 'vitest'
import type {
  Account, DeviceInfo, Readiness, S2Grant, S2NetworkStatus, S2Reason, S2Registration, S2Service, S2Space,
  S2SpaceInvite, Snapshot, VerificationState, WorkspaceData,
} from '@evernet/shared-ts'
import type { S3ChatAction, S3DirectTrust, S3Operation, S3Room, S3SpaceDeparture, S3SpaceInvite, S3TimelineItem } from '@evernet/shared-ts'
import { executableChromiumPaths, launchFirstChromium, launchTimeout } from './chromium-launch.mjs'
import { monitorPrimaryCopy } from './primary-copy.test-helpers'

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
export let origin: string

export const populatedWorkspace: WorkspaceData = {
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

export const s3Browser = { s2: 'registered', s3: true } as const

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

export async function withDesktop(viewport: ViewportSize, exercise: (page: Page) => Promise<void>, options: {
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

export async function expectFocus(control: Locator) {
  await expect.poll(() => control.evaluate((element) => {
    const focused = document.activeElement
    return element === focused ? 'expected control' : focused?.outerHTML.slice(0, 200)
  })).toBe('expected control')
}

export async function expectClosed(dialog: Locator, trigger: Locator) {
  await dialog.waitFor({ state: 'detached' })
  await expectFocus(trigger)
}

export async function clickBackdrop(page: Page, dialog: Locator) {
  const point = { x: 5, y: 5 }
  const bounds = await dialog.boundingBox()
  expect(bounds).not.toBeNull()
  expect(point.x < bounds!.x || point.y < bounds!.y).toBe(true)
  await page.mouse.click(point.x, point.y)
}

export async function watchFocusLoss(control: Locator) {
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

export async function holdS2(page: Page, ...methods: string[]) {
  await page.evaluate((names) => window.browserFixture.holdS2.push(...names), methods)
}

export async function expectHeldS2(page: Page, method: string) {
  await expect.poll(() => page.evaluate((name) => Boolean(window.browserFixture.finishS2[name]), method)).toBe(true)
}

export function inputBorderContrast(field: Locator, panelSelector: string) {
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
