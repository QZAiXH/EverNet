import { App } from './app'
import { act, cleanup, render, fireEvent, screen } from '@testing-library/react'
import { afterEach, beforeEach, expect, vi } from 'vitest'
import type { Account, BootstrapBridge, DeviceInfo, S2Bridge, S2Result, Snapshot, WorkspaceData } from '@evernet/shared-ts'
import type { S3Bridge, S3Operation, S3Result, S3Room, S3RoomMember, S3SpaceDeparture, S3TimelineItem } from '@evernet/shared-ts'
import type { S4Bridge, S4AttachmentCard, S4TransferSnapshot } from '@evernet/shared-ts'

export const recommended = 'https://matrix.example'
export const account: Account = {
  homeserverUrl: recommended, mxid: '@xiaoming:matrix.example', deviceId: 'DEVICE', displayName: '小明', verificationState: 'verified',
  isFirstDevice: false, crossSigningReady: true, recoveryState: 'disabled', backupState: 'disabled', needsRecoveryPrompt: false,
}
export const ready: Snapshot = {
  checking: false, localCore: 'healthy', service: 'healthy', configuration: 'valid',
  account: null, sessionState: 'ready', activeVerification: null, homeserver: {
    defaultUrl: recommended, effectiveUrl: recommended, customUrl: '',
    displayName: '', accountRecoveryGuidance: '', registrationMode: 'open',
  },
}
export const s3Unread = { unread_count: 0, last_read_event_id: null }
export const s3Group = { room_id: '!temporary', name: '临时山友', kind: 'temporary_group',
  membership: 'joined', join_event_id: '$firstJoin', unread: s3Unread,
  permissions: { can_invite: true }, send: { state: 'ready', send_generation: 'first' } } as const satisfies S3Room

export function s3Fixture() {
  const host = {
    room: s3Group as S3Room,
    timeline: [] as S3TimelineItem[],
    operations: [] as S3Operation[],
    members: [] as S3RoomMember[],
    departures: [] as S3SpaceDeparture[],
    revision: 1,
  }
  const result = <Value,>(value: Value): S3Result<Value> => ({ ok: true, value, revision: host.revision, session_generation: 42 })
  const page = <Item,>(items: Item[]) => result({ items: items.slice(), next_cursor: null })
  const bridge = {
    ...mockS2Bridge(),
    getSnapshot: vi.fn(async () => ({ ...ready, account, sessionGeneration: 42 })),
    listRooms: vi.fn<S3Bridge['listRooms']>(async () => page([host.room])),
    listRoomMembers: vi.fn<S3Bridge['listRoomMembers']>(async () => page(host.members)),
    listTimeline: vi.fn<S3Bridge['listTimeline']>(async () => page(host.timeline)),
    listChatOperations: vi.fn<S3Bridge['listChatOperations']>(async () => page(host.operations)),
    listSpaceDepartures: vi.fn<S3Bridge['listSpaceDepartures']>(async () => result(host.departures.slice())),
    listSpaceMembers: vi.fn<S3Bridge['listSpaceMembers']>(async () => result([])),
    listSpaceRooms: vi.fn<S3Bridge['listSpaceRooms']>(async () => result([])),
    listSpaceInvites: vi.fn<S3Bridge['listSpaceInvites']>(async () => result([])),
    createS3SpaceInvite: vi.fn<S3Bridge['createS3SpaceInvite']>(),
    getContactCard: vi.fn<S3Bridge['getContactCard']>(),
    inspectContactCard: vi.fn<S3Bridge['inspectContactCard']>(),
    verifyContact: vi.fn<S3Bridge['verifyContact']>(),
    startDirectChat: vi.fn<S3Bridge['startDirectChat']>(),
    leaveSpace: vi.fn<S3Bridge['leaveSpace']>(),
    removeSpaceMember: vi.fn<S3Bridge['removeSpaceMember']>(),
    confirmSpaceDeparture: vi.fn<S3Bridge['confirmSpaceDeparture']>(),
    acceptRoomInvite: vi.fn<S3Bridge['acceptRoomInvite']>(),
    declineRoomInvite: vi.fn<S3Bridge['declineRoomInvite']>(),
    revokeRoomInvite: vi.fn<S3Bridge['revokeRoomInvite']>(),
    markReadPrivately: vi.fn<S3Bridge['markReadPrivately']>(async () => result(s3Unread)),
    sendChatOperation: vi.fn<S3Bridge['sendChatOperation']>(),
    retryChatOperation: vi.fn<S3Bridge['retryChatOperation']>(),
    cancelChatOperation: vi.fn<S3Bridge['cancelChatOperation']>(),
    clearRoomHistory: vi.fn<S3Bridge['clearRoomHistory']>(),
    restoreRoomHistory: vi.fn<S3Bridge['restoreRoomHistory']>(),
    leaveRoom: vi.fn<S3Bridge['leaveRoom']>(async () => result(null)),
    removeRoomMember: vi.fn<S3Bridge['removeRoomMember']>(async () => result(null)),
  }
  return { host, bridge, result }
}

export async function openS3Room() {
  fireEvent.click(await screen.findByRole('button', { name: '私聊' }))
  fireEvent.click(await screen.findByRole('button', { name: s3Group.name }))
}

export function s3SpaceFixture() {
  const fixture = s3Fixture()
  const { host, bridge, result } = fixture
  const room = { ...s3Group, kind: 'space_room', space_id: 'space-a', binding_id: 'binding-a' } as const
  const own = { mxid: account.mxid, role: 'owner', membership_id: 'own-space' } as const
  const peer = { mxid: '@peer:matrix.example', role: 'member', membership_id: 'peer-space' } as const
  const binding = { matrix_room_id: room.room_id, name: room.name, creator_mxid: own.mxid,
    binding_id: room.binding_id, send_generation: room.send.send_generation, frozen: false }
  host.room = room
  bridge.listSpaces.mockResolvedValue(ok([{ spaceId: room.space_id, name: '山脊空间' }]))
  bridge.listSpaceMembers.mockImplementation(async () => result([own, peer]))
  bridge.listSpaceRooms.mockImplementation(async () => result([binding]))
  return { ...fixture, room, own, peer, binding }
}

export async function openS3Space() {
  fireEvent.click(await screen.findByRole('button', { name: '山脊空间' }))
  fireEvent.click(await screen.findByRole('button', { name: s3Group.name }))
}

export function observeS3Polling() {
  const intervals = vi.spyOn(window, 'setInterval')
  return async (milliseconds: 1000 | 2000 | 3000) => act(async () => {
    const callbacks = intervals.mock.calls.filter(([, delay]) => delay === milliseconds)
    expect(callbacks.length).toBeGreaterThan(0)
    for (const [callback] of callbacks) if (typeof callback === 'function') callback()
  })
}

export function pendingS3<Value>() {
  let finish!: (value: Value) => void
  const promise = new Promise<Value>((resolve) => { finish = resolve })
  return { promise, finish }
}

export const currentMessage = { event_id: '$current', kind: 'message', text: '当前可读正文', sender_mxid: account.mxid,
  timestamp_ms: 2, edited: false } as const

export const verifiedDirect = { room_id: s3Group.room_id, name: s3Group.name, kind: 'dm', peer_mxid: '@peer:matrix.example',
  membership: 'joined', join_event_id: '$self', unread: s3Unread,
  trust: { state: 'verified', invite_event_id: '$invite', join_event_id: '$peer' } } as const satisfies S3Room

export function mockBridge(initial: Partial<Snapshot> = {}) {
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
    resetLoginPassword: vi.fn<BootstrapBridge['resetLoginPassword']>(),
    retryDeviceSignOut: vi.fn<BootstrapBridge['retryDeviceSignOut']>(),
    deleteDevice: vi.fn(),
  } satisfies BootstrapBridge
}

export function click(name: string) {
  fireEvent.click(screen.getByRole('button', { name }))
}

export function ok<Value>(value: Value): S2Result<Value> {
  return { ok: true, value }
}

export function mockS2Bridge() {
  const unimplemented = async () => ({ ok: false, reason: 'REASON_UNAVAILABLE' }) as const
  return {
    ...mockBridge({ account }),
    getS2Registration: vi.fn<S2Bridge['getS2Registration']>().mockResolvedValue(ok({ state: 'registered', deviceRef: 'this-device' })),
    registerS2Device: vi.fn<S2Bridge['registerS2Device']>(unimplemented),
    getSystemMesh: vi.fn<S2Bridge['getSystemMesh']>().mockResolvedValue(ok({ state: 'off', dns: false, addresses: {} })),
    setSystemMesh: vi.fn<S2Bridge['setSystemMesh']>(unimplemented),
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
export function setWidth(value: number) {
  width = value
}

export let resize: () => void
export let writeText: ReturnType<typeof vi.fn>
const overrides: [object, PropertyKey][] = [
  [HTMLElement.prototype, 'scrollIntoView'],
  [HTMLElement.prototype, 'showPopover'],
  [HTMLDialogElement.prototype, 'showModal'],
  [HTMLDialogElement.prototype, 'close'],
  [navigator, 'clipboard'],
  [document, 'execCommand'],
]
const originalDescriptors = overrides.map(([target, key]) => Object.getOwnPropertyDescriptor(target, key))
const returnFocus = new WeakMap<HTMLDialogElement, Element | null>()

// JSDOM has no modal top layer or default Escape behavior. Chromium exercises those separately.
export function escapeDialog(dialog: HTMLDialogElement) {
  if (dialog.dispatchEvent(new Event('cancel', { cancelable: true }))) dialog.close()
}

beforeEach(() => {
  localStorage.clear()
  width = 1280
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 0, width, 800))
  vi.stubGlobal('ResizeObserver', class {
    constructor(callback: () => void) { resize = callback }
    observe() {}
    unobserve() {}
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

export const picture = { event_id: '$photo', resource_ref: 'chat:photo', source_id: 'source', access: 'available',
  media_kind: 'image', filename: '山脊.png', mime_type: 'image/png', plaintext_size: 4096 } as const satisfies S4AttachmentCard

export function attachmentFixture(room: S3Room = s3Group) {
  const { bridge, host } = s3SpaceFixture()
  host.room = room
  host.timeline = [picture.event_id, '$file', '$audio'].map((event_id) => ({
    event_id, sender_mxid: account.mxid, timestamp_ms: 10, kind: 'message', text: '[附件]', edited: false,
  } as S3TimelineItem))
  const cards: S4AttachmentCard[] = [picture,
    { ...picture, event_id: '$file', resource_ref: 'chat:file', source_id: 'file', media_kind: 'file', filename: '路线.gpx', mime_type: 'application/gpx+xml' },
    { ...picture, event_id: '$audio', resource_ref: 'chat:audio', source_id: 'audio', media_kind: 'audio', filename: '风声.mp3', mime_type: 'audio/mpeg', duration_ms: 63000 }]
  return Object.assign(bridge, {
    listAttachmentCards: vi.fn<S4Bridge['listAttachmentCards']>(async ({ cursor }) => ({ ok: true,
      value: { items: cursor ? cards.slice(1) : cards.slice(0, 1), next_cursor: cursor ? null : 'more' } })),
    openFilePreview: vi.fn<S4Bridge['openFilePreview']>(),
    closeFilePreview: vi.fn<S4Bridge['closeFilePreview']>().mockResolvedValue({ ok: true, value: null }),
  })
}

export function transferFixture() {
  const task = { task_id: 'download', source: { source_id: picture.source_id, resource_ref: picture.resource_ref },
    direction: 'download', status: 'active', filename: '雪峰.png', bytes_transferred: 31, total_bytes: 100 } as const
  const snapshot: S4TransferSnapshot = { session_generation: 42, revision: 7, capsule: { active: 1, paused: 0, failed: 0 },
    tasks: [task], policy: { contribute: false, rate_limit_bytes_per_second: null, cache_quota_bytes: 100,
      allow_on_battery: false, allow_metered_network: false } }
  return { task, snapshot }
}

export const sample: WorkspaceData = {
  spaces: [{ id: 'space', name: '山友', channels: [{ id: 'lobby', name: '大厅',
    messages: [{ id: 'm', author: '阿川', text: '今晚走山路', time: '20:20' }],
    files: [{ id: 'f', name: '路线.gpx', size: '4 KB' }] }, { id: 'files', name: '分享' }],
    members: [{ id: 'a', name: '阿川', online: true }, { id: 'b', name: '阿青', online: false }] }],
  directMessages: [{ id: 'c', name: '好友', unread: true }],
}

export const offlineSnapshot = { ...ready, account, sessionGeneration: 42, service: 'error' } as const
export const unavailable = { ok: false, session_generation: 42, revision: 1, reason: 'REASON_UNAVAILABLE' } as const
export const queuedMessage = { room_id: s3Group.room_id, operation_id: 'before-page', state: 'failed',
  action: { kind: 'text', text: '待重试' }, reason: 'REASON_UNAVAILABLE' } as const

export const encryptedTarget = { event_id: currentMessage.event_id, sender_mxid: account.mxid, timestamp_ms: 2,
  kind: 'undecryptable' } as const

export const targetActions = [
  ['编辑', { kind: 'edit', target_event_id: currentMessage.event_id, text: '原编辑' }],
  ['回复', { kind: 'reply', target_event_id: currentMessage.event_id, text: '原回复' }],
  ['撤回', { kind: 'redact', target_event_id: currentMessage.event_id }],
] as const

export async function loseTargetOperation(label: '编辑' | '回复' | '撤回') {
  const fixture = s3Fixture()
  const { host, bridge, result } = fixture
  const poll = observeS3Polling()
  host.timeline = [currentMessage]
  bridge.sendChatOperation.mockRejectedValueOnce(new Error('lost IPC reply'))
  bridge.restoreRoomHistory.mockImplementation(async ({ room_id }) => {
    host.revision++
    host.timeline = [currentMessage]
    return result({ room_id, key_recovery: 'restored_from_backup', ciphertext_status: 'present_decrypted', next_cursor: null })
  })
  render(<App bridge={bridge} />)
  await openS3Room()
  await screen.findByText(currentMessage.text)
  click(label)
  if (label === '撤回') await act(async () => click('确认撤回'))
  else {
    fireEvent.change(screen.getByRole('textbox', { name: '消息' }), { target: { value: '未确认操作正文' } })
    await act(async () => click('发送消息'))
  }
  const original = bridge.sendChatOperation.mock.calls[0][0]
  expect(screen.getByRole('button', { name: '重试发送' })).toBeTruthy()
  host.revision++
  host.timeline = [encryptedTarget]
  await poll(2000)
  expect(screen.getByText('消息暂无法解密')).toBeTruthy()
  expect(screen.queryByRole('list', { name: '发送队列' })).toBeNull()
  expect(screen.queryByDisplayValue(/未确认操作正文|当前可读正文/)).toBeNull()
  expect(screen.queryByText(/未确认操作正文|当前可读正文/)).toBeNull()
  return { ...fixture, poll, original }
}
