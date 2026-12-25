import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import type { MeshStatus, S2Bridge, S2Grant, S2NetworkStatus, S2Reason, S2Registration, S2Result, S2Service, S2ServiceConnection, S2Source, S2Space, S2SpaceInvite } from '@evernet/shared-ts'
import { writeClipboard } from './connection-banner'

const reasonCopy: Partial<Record<S2Reason, string>> = {
  REASON_ACCOUNT_KEY_FROZEN: '账号主密钥已变更，联机业务已冻结。',
  REASON_DEVICE_AUTH_REQUIRED: '请先登记这台设备。',
  REASON_DEVICE_AUTH_INVALID: '设备登记已失效，请重新登记。',
  REASON_DEVICE_REVOKED: '这台设备的登记已撤销，请重新登记。',
  REASON_SPACE_INVITE_INVALID: '空间加入码无效。',
  REASON_SPACE_INVITE_EXPIRED: '空间加入码已过期。',
  REASON_SPACE_INVITE_EXHAUSTED: '空间加入码的使用次数已用完。',
  REASON_FORBIDDEN: '这台设备没有执行此操作的权限。',
  REASON_NOT_FOUND: '该项目已不存在，请刷新列表。',
  REASON_INVALID_REQUEST: '请检查输入后重试。',
  REASON_SERVICE_CLOSED: '服务已关闭。',
  REASON_SOURCE_REVOKED: '访问权限已失效，如需继续请重新申请',
  REASON_GRANT_PENDING: '申请正在等待服务开放者批准。',
  REASON_GRANT_REVOKED: '访问权限已失效，如需继续请重新申请',
  REASON_GRANT_EXPIRED: '此授权已到固定截止时间。',
  REASON_REGISTRATION_CHALLENGE_EXPIRED: '登记已超时，请重试。',
  REASON_REVOCATION_NOT_CAUGHT_UP: '正在同步授权状态，请稍后重试。',
  REASON_UNAVAILABLE: '联机服务暂不可用，请稍后重试。',
}

export function s2Error(reason?: S2Reason) {
  return (reason && reasonCopy[reason]) || '操作暂未完成，请稍后重试。'
}

export function approvalDeadline(value: string, now = Date.now()) {
  const milliseconds = Math.floor(Date.parse(value) / 1000) * 1000
  return milliseconds > now ? new Date(milliseconds).toISOString() : undefined
}

export function grantState(grant: S2Grant, now = Date.now()) {
  return grant.state === 'approved' && !(Date.parse(grant.hardExp) > now) ? 'expired' : grant.state
}

export function formatDeadline(value: string) {
  return new Date(value).toLocaleString('zh-CN', {
    year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', timeZoneName: 'short',
  })
}

export function atDeadline(deadline: number, expire: () => void) {
  let timer: ReturnType<typeof setTimeout>
  function schedule() {
    const remaining = deadline - Date.now()
    if (remaining > 0) timer = setTimeout(schedule, Math.min(remaining, 2_147_483_647))
    else expire()
  }
  schedule()
  return () => clearTimeout(timer)
}

export function mergeServices(...lists: S2Service[][]) {
  const services = new Map<string, S2Service>()
  for (const service of lists.flat()) {
    const sources = new Map([...(services.get(service.resourceRef)?.sources ?? []), ...service.sources]
      .map((source) => [source.sourceId, source]))
    services.set(service.resourceRef, { ...service, sources: [...sources.values()] })
  }
  return [...services.values()]
}

async function copyS2Text(text: Promise<string>, validate: () => void) {
  try { await writeClipboard(text, validate) }
  catch {
    await text
    validate()
    throw new Error('复制失败，请选中文字手动复制。')
  }
}

export function useS2Feedback() {
  const [feedback, setFeedback] = useState<{ error: boolean; text: string }>()
  async function act(operation: () => Promise<unknown>, success = '') {
    setFeedback(undefined)
    try {
      await operation()
      if (success) setFeedback({ error: false, text: success })
      return true
    } catch (error) {
      setFeedback({ error: true, text: error instanceof Error ? error.message : s2Error() })
      return false
    }
  }
  return { feedback, act }
}

type Registration = S2Registration | { state: 'frozen'; reason: 'REASON_ACCOUNT_KEY_FROZEN'; previousFingerprint?: undefined; currentFingerprint?: undefined }
type RegistrationEvidence = { deviceRef?: string; failure?: string }
type ServiceList = { spaceId?: string; items?: S2Service[]; error?: string; loading: boolean }

export function visibleSource(source: S2Source, deviceRef?: string, spaceId?: string) {
  return source.kind === 'space_service' ? source.spaceId === spaceId : source.visitorDeviceRef === deviceRef
}

type VisitorAccess = { source?: { spaceId?: string; visible: boolean }; grant?: S2Grant; lost: boolean }

function visitorKey(item: S2Grant | S2Source) {
  return JSON.stringify([item.sourceId, item.resourceRef])
}

function lossDeadline({ lost, grant }: VisitorAccess) {
  return lost && grant && 'hardExp' in grant && grant.hardExp ? Date.parse(grant.hardExp) : Infinity
}

function revokedAccess(grant: S2Grant) {
  return grant.state === 'revoked' && (!grant.hardExp || Date.parse(grant.hardExp) > Date.now())
}

export function activeVisitorGrant(grant: S2Grant) {
  return ['pending', 'approved'].includes(grantState(grant))
}

export function visitorGrants(grants: S2Grant[], previousId?: string) {
  const active = grants.filter(activeVisitorGrant)
  if (active.length) return active
  // Grants arrive in opaque ID order. Prefer the actual approval over unrelated history.
  const terminal = previousId
    ? grants.find((grant) => grant.grantId === previousId)
    : grants.find(revokedAccess) ?? grants.at(-1)
  return terminal ? [terminal] : []
}

function useVisitorAccess(bridge: S2Bridge | undefined, generation: number | undefined,
  deviceRef: string | undefined, spaceId: string | undefined,
  services: ServiceList | undefined, grants: S2Grant[] | undefined, registrationVersion: number) {
  const [access, setAccess] = useState(new Map<string, VisitorAccess>())
  const session = useRef({ bridge, generation })
  useLayoutEffect(() => {
    setAccess(new Map())
  }, [registrationVersion, deviceRef])

  useLayoutEffect(() => {
    // On a session change this render still holds the previous poll results.
    if (session.current.bridge !== bridge || session.current.generation !== generation) {
      session.current = { bridge, generation }
      setAccess(new Map())
      return
    }
    if (!deviceRef) return
    const grouped = new Map<string, S2Grant[]>()
    for (const grant of grants ?? []) {
      if (grant.visitorDeviceRef !== deviceRef) continue
      const key = visitorKey(grant)
      const items = grouped.get(key) ?? []
      items.push(grant)
      grouped.set(key, items)
    }
    const listed = services && !services.loading && !services.error ? services.items : undefined
    const visible = new Map<string, { spaceId?: string }>()
    if (listed) {
      for (const service of listed) {
        if (service.providerDeviceRef === deviceRef) continue
        for (const source of service.sources) {
          if (visibleSource(source, deviceRef, spaceId)) {
            visible.set(visitorKey(source), { spaceId: source.kind === 'space_service' ? source.spaceId : undefined })
          }
        }
      }
    }
    setAccess((previous) => {
      const next = new Map<string, VisitorAccess>()
      for (const key of new Set([...previous.keys(), ...visible.keys(), ...grouped.keys()])) {
        const prior = previous.get(key)
        const shown = visible.get(key)
        const known = prior?.source
        const disappeared = listed && known?.visible && (!known.spaceId || known.spaceId === spaceId) && !shown
        let source = known
        if (shown) source = { ...shown, visible: true }
        else if (disappeared) source = { ...known, visible: false }

        const [current] = visitorGrants(grouped.get(key) ?? [], prior?.grant?.grantId)
        const grant = current ?? prior?.grant
        let lost = false
        if (grant && prior?.grant?.grantId === grant.grantId) {
          const approved = grantState(prior.grant) === 'approved'
          if (grantState(grant) === 'approved') {
            lost = prior.lost || Boolean(disappeared || (grants && !current))
          } else if (revokedAccess(grant)) {
            lost = prior.lost || approved
          }
        }
        if (shown && current && revokedAccess(current)) lost = true
        next.set(key, { source, grant, lost })
      }
      return next
    })
  }, [bridge, generation, deviceRef, spaceId, services, grants])

  useEffect(() => {
    let deadline = Infinity
    for (const entry of access.values()) deadline = Math.min(deadline, lossDeadline(entry))
    if (!Number.isFinite(deadline)) return
    return atDeadline(deadline, () => setAccess((previous) => {
      const next = new Map(previous)
      for (const [key, entry] of previous) {
        if (lossDeadline(entry) <= Date.now()) {
          next.set(key, { ...entry, lost: false })
        }
      }
      return next
    }))
  }, [access])

  const lostAccess = [...access.values()].some(({ lost, source }) => lost && (!source?.spaceId || source.spaceId === spaceId))
  return { previousGrantId: (source: S2Source) => access.get(visitorKey(source))?.grant?.grantId, lostAccess }
}

type ReceiptCheck<Value> = 'device' | { registration(value: Value): S2Registration }

async function read<Value>(operation: () => Promise<S2Result<Value>>) {
  try { return await operation() } catch { return undefined }
}

function isDeviceRegistrationError(reason: S2Reason) {
  return reason === 'REASON_DEVICE_AUTH_REQUIRED' || reason === 'REASON_DEVICE_AUTH_INVALID' || reason === 'REASON_DEVICE_REVOKED'
}

function sameRegistration(expected: Registration | undefined, observed: Registration) {
  if (expected?.state === 'registered' && observed.state === 'registered') return expected.deviceRef === observed.deviceRef
  if (expected?.state === 'frozen' && observed.state === 'frozen') {
    return expected.previousFingerprint === observed.previousFingerprint && expected.currentFingerprint === observed.currentFingerprint
  }
  return expected?.state === observed.state
}

export function eligibleMeshAddress(status: MeshStatus, grant: S2Grant) {
  const entry = status.addresses[grant.grantId]
  if (status.state !== 'on' || grantState(grant) !== 'approved' || entry?.sourceId !== grant.sourceId ||
      !(Date.parse(entry.hardExp) > Date.now())) return
  return status.dns ? entry : { ...entry, hostname: undefined }
}

const meshOff: MeshStatus = { state: 'off', dns: false, addresses: {} }

function useMesh(host: S2Bridge | undefined, generation: number | undefined, device: string | undefined,
  online: boolean, revision: number) {
  const [status, setStatus] = useState(meshOff)
  const latest = useRef(status)
  useLayoutEffect(() => { latest.current = status }, [status])
  const [unavailable, setUnavailable] = useState(false)
  const [pending, setPending] = useState(false)
  const sequence = useRef(0)
  const scope = { session_generation: generation ?? 0 }
  const available = Boolean(host && generation && device)
  const disabled = !available || unavailable || pending || status.state === 'starting' || status.state === 'paused' ||
    (!online && status.state !== 'on')

  useLayoutEffect(() => {
    setStatus(meshOff)
    setUnavailable(false)
    setPending(false)
    return () => { sequence.current++ }
  }, [host, generation, device])

  useEffect(() => {
    if (!host || !available || pending || status.state === 'failed') return
    let disposed = false
    let loading = false
    async function poll() {
      if (loading) return
      loading = true
      const started = sequence.current
      const result = await host!.getSystemMesh(scope).catch(() => undefined)
      loading = false
      if (!disposed && started === sequence.current) {
        const stale = result?.ok === false && result.reason === 'stale_session'
        setUnavailable(!result?.ok && !stale)
        if (result?.ok) setStatus(result.value)
        else if (stale) setStatus(meshOff)
        else setStatus((last) => ({ ...last, addresses: {} }))
      }
    }
    void poll()
    const timer = setInterval(poll, status.state === 'starting' ? 400 : 3000)
    return () => { disposed = true; clearInterval(timer) }
  }, [host, available, generation, device, revision, pending, status.state])

  async function toggle(enabled: boolean) {
    if (!host || disabled) return
    const started = ++sequence.current
    setPending(true)
    if (enabled) setStatus({ ...meshOff, state: 'starting' })
    const result = await host.setSystemMesh({ ...scope, enabled }).catch(() => undefined)
    if (sequence.current !== started) return
    setPending(false)
    if (result?.ok) setStatus(result.value)
    else if (result?.reason === 'stale_session') setStatus(meshOff)
    else if (!enabled) setUnavailable(true)
    else setStatus({ ...meshOff, state: 'failed', detail: result?.reason ?? 'mesh_unavailable' })
  }

  useEffect(() => {
    const addresses = Object.entries(status.addresses)
    if (!addresses.length) return
    return atDeadline(Math.min(...addresses.map(([, entry]) => Date.parse(entry.hardExp))), () => {
      setStatus({ ...status, addresses: Object.fromEntries(addresses.filter(([, entry]) => Date.parse(entry.hardExp) > Date.now())) })
    })
  }, [status])

  return { status, disabled, toggle, sequence, unavailable, latest }
}

export function useS2(bridge: S2Bridge | undefined, selectedSpaceId: string | undefined, servicesOpen: boolean,
  verifySession: () => Promise<boolean>, isVerifiedSession: () => boolean, generation?: number, online = false) {
  const [registration, setRegistration] = useState<Registration>()
  const [registrationFailure, setRegistrationFailure] = useState<{ message: string; readFailed?: true }>()
  const [network, setNetwork] = useState<S2NetworkStatus>()
  const [networkError, setNetworkError] = useState('')
  const [spaces, setSpaces] = useState<S2Space[]>([])
  const spaceId = spaces.find((space) => space.spaceId === selectedSpaceId)?.spaceId
  const [spacesError, setSpacesError] = useState('')
  const [serviceList, setServiceList] = useState<ServiceList>()
  const [grants, setGrants] = useState<S2Grant[]>()
  const [grantsError, setGrantsError] = useState('')
  const [connections, setConnections] = useState<S2ServiceConnection[]>([])
  const [busy, setBusy] = useState(false)
  const [revision, setRevision] = useState(0)
  const [registrationRevision, setRegistrationRevision] = useState(0)
  const lifetime = useRef<object | undefined>(undefined)
  const current = useRef<Registration | undefined>(undefined)
  const currentGrants = useRef<S2Grant[] | undefined>(undefined)
  const active = useRef<'change' | 'register' | undefined>(undefined)
  const writeRevision = useRef(0)
  const relayRevision = useRef(0)
  const registrationVersion = useRef(0)
  const registrationEvidence = useRef<RegistrationEvidence>({})
  const registrationRead = useRef(0)
  const appliedRegistrationRead = useRef(0)
  const renderedRegistrationVersion = registrationVersion.current
  const renderedEvidence = registrationEvidence.current
  const renderedRelayRevision = relayRevision.current
  const registrationState = registration?.state
  const deviceRef = registration?.state === 'registered' ? registration.deviceRef : undefined

  useLayoutEffect(() => {
    lifetime.current = {}
    active.current = undefined
    setBusy(false)
    publishGrants(undefined)
    setServiceList(undefined)
    return () => { lifetime.current = undefined }
  }, [bridge, generation])

  const mesh = useMesh(bridge, generation, deviceRef, online, revision)

  function publishGrants(items: S2Grant[] | undefined) {
    currentGrants.current = items
    setGrants(items)
  }

  function publishRegistration(next: Registration, confirmed = false) {
    const previous = current.current
    if (previous?.state === 'frozen') {
      if (next.state === 'frozen' && next.previousFingerprint === undefined) return
      if (next.state !== 'frozen' && !(confirmed && next.state === 'registered')) return
    }
    if (!sameRegistration(previous, next)) {
      registrationVersion.current++
      setConnections([])
      setServiceList(undefined)
      publishGrants(undefined)
      setSpaces([])
      setSpacesError('')
      setGrantsError('')
    }
    current.current = next
    setRegistration(next)
    setRegistrationFailure(undefined)
  }

  function recordRegistration(next: Registration, reason?: S2Reason) {
    if (next.state === 'registered') {
      if (registrationEvidence.current.deviceRef !== next.deviceRef) registrationEvidence.current = { deviceRef: next.deviceRef }
    } else {
      registrationEvidence.current = { failure: s2Error(reason ?? (next.state === 'frozen' ? next.reason : 'REASON_DEVICE_AUTH_INVALID')) }
    }
  }

  function observe(next: Registration, reason?: S2Reason) {
    recordRegistration(next, reason)
    const currentState = current.current?.state
    if (reason && next.state === 'unregistered' && currentState !== 'registered') return
    if (active.current === 'register' && next.state === 'registered' && currentState !== 'registered') return
    publishRegistration(next)
  }

  function handleReason(reason: S2Reason, source: 'operation' | 'registration' = 'operation') {
    if (reason !== 'REASON_ACCOUNT_KEY_FROZEN' && !isDeviceRegistrationError(reason)) return
    if (source === 'operation') appliedRegistrationRead.current = ++registrationRead.current
    if (reason === 'REASON_ACCOUNT_KEY_FROZEN') {
      const wasFrozen = current.current?.state === 'frozen'
      observe({ state: 'frozen', reason })
      if (!wasFrozen) setRegistrationRevision((value) => value + 1)
    } else {
      observe({ state: 'unregistered' }, reason)
    }
  }

  function registrationReadFailed(result?: Extract<S2Result<S2Registration>, { ok: false }>) {
    if (result) handleReason(result.reason, 'registration')
    const message = result ? s2Error(result.reason) : '暂时无法检查设备登记状态。'
    registrationEvidence.current = { failure: message }
    setRegistrationFailure(result ? { message } : { message, readFailed: true })
    return message
  }

  async function readRegistration<Projection>(host: S2Bridge, isCurrent: () => boolean,
    apply: (result: S2Result<S2Registration> | undefined) => Projection) {
    const request = ++registrationRead.current
    const result = await read(() => host.getS2Registration())
    if (!isCurrent() || request < appliedRegistrationRead.current) return
    appliedRegistrationRead.current = request
    return apply(result)
  }

  useEffect(() => {
    if (!bridge) return
    const host = bridge
    let disposed = false
    let pendingVersion: number | undefined
    async function poll() {
      const version = registrationVersion.current
      if (pendingVersion === version) return
      pendingVersion = version
      try {
        await readRegistration(host, () => !disposed, (device) => {
          if (device?.ok) observe(device.value)
          else registrationReadFailed(device)
        })
      } finally {
        if (pendingVersion === version) pendingVersion = undefined
      }
    }
    void poll()
    const timer = setInterval(() => void poll(), 3000)
    return () => { disposed = true; clearInterval(timer) }
  }, [bridge, generation, registrationRevision])

  useEffect(() => {
    const host = bridge
    if (!host || !registrationState) return
    let disposed = false

    function reader<Result>(operation: () => Promise<Result>, apply: (result: Result) => void, whileBusy = false) {
      let pending = false
      return async () => {
        if (pending || (active.current && !whileBusy)) return
        const started = writeRevision.current
        const version = registrationVersion.current
        pending = true
        try {
          const result = await operation()
          if (!disposed && started === writeRevision.current && version === registrationVersion.current &&
              (whileBusy || !active.current)) apply(result)
        } finally { pending = false }
      }
    }

    function failure(result?: S2Result<unknown>) {
      if (result?.ok) return ''
      if (result) handleReason(result.reason)
      return s2Error(result?.reason)
    }

    const pollNetwork = reader(() => read(() => host.getNetworkStatus()), (result) => {
      if (result?.ok) setNetwork(result.value)
      setNetworkError(failure(result))
    })
    const pollSpaces = reader(() => read(() => host.listSpaces()), (result) => {
      if (result?.ok) setSpaces(result.value)
      setSpacesError(failure(result))
    }, true)
    const pollGrants = reader(() => read(() => host.listGrants()), (result) => {
      publishGrants(result?.ok ? result.value : undefined)
      setGrantsError(failure(result))
      if (result?.ok) {
        setConnections((items) => items.filter((entry) => isUsableConnection(entry, result.value, deviceRef)))
      }
    }, true)
    const serviceParts: { items?: S2Service[]; error: string }[] = []
    function serviceReader(part: number, load: () => Promise<S2Result<S2Service[]>>) {
      return reader(async () => {
        const session = lifetime.current
        const version = registrationVersion.current
        const result = await read(load)
        if (session && session === lifetime.current && version === registrationVersion.current && result && !result.ok) {
          handleReason(result.reason)
        }
        return result
      }, (result) => {
        serviceParts[part] = result?.ok ? { items: result.value, error: '' } : { error: s2Error(result?.reason) }
        const lists = serviceParts.flatMap(({ items }) => items ? [items] : [])
        const loading = !serviceParts[0] || Boolean(spaceId && !serviceParts[1])
        setServiceList({ spaceId, items: lists.length ? mergeServices(...lists) : undefined,
          error: serviceParts[0]?.error || serviceParts[1]?.error, loading })
      })
    }
    const pollOwnServices = serviceReader(0, () => host.listServices())
    const pollSpaceServices = spaceId ? serviceReader(1, () => host.listServices(spaceId)) : undefined
    function poll() {
      void pollNetwork()
      if (!deviceRef || current.current?.state !== 'registered' || current.current.deviceRef !== deviceRef) return
      void pollSpaces()
      void pollGrants()
      if (servicesOpen) {
        void pollOwnServices()
        void pollSpaceServices?.()
      }
    }
    poll()
    const timer = setInterval(poll, 3000)
    return () => { disposed = true; clearInterval(timer) }
  }, [bridge, generation, revision, servicesOpen, spaceId, deviceRef, registrationState])

  useEffect(() => {
    if (!connections.length) return
    const nextDeadline = Math.min(...connections.map((entry) => Date.parse(entry.hardExp)))
    return atDeadline(nextDeadline, () => setConnections((items) =>
      items.filter((entry) => Date.parse(entry.hardExp) > Date.now())))
  }, [connections])

  function assertRegistrationVersion(version: number) {
    if (version !== registrationVersion.current) {
      throw new Error(s2Error(current.current?.state === 'frozen' ? current.current.reason : 'REASON_DEVICE_AUTH_INVALID'))
    }
  }

  function assertRegistrationEvidence(evidence: object, fallback: string) {
    if (evidence !== registrationEvidence.current) throw new Error(registrationEvidence.current.failure ?? fallback)
  }

  function assertCurrentSession(session: object) {
    if (session !== lifetime.current || !isVerifiedSession()) {
      throw new Error('当前设备状态无法确认。')
    }
  }

  async function confirmSession(session: object) {
    assertCurrentSession(session)
    if (!await verifySession()) throw new Error('当前设备状态无法确认。')
  }

  async function withConfirmedRegistration<Value>(host: S2Bridge, session: object, version: number, expected: Registration,
    apply: () => Value, registering = false) {
    const isCurrent = () => session === lifetime.current && isVerifiedSession() && version === registrationVersion.current
    const check = () => readRegistration(host, isCurrent, (result) => {
      if (!result?.ok) throw new Error(registrationReadFailed(result))
      const matches = sameRegistration(expected, result.value)
      if (registering && result.value.state === 'registered') recordRegistration(result.value)
      else observe(result.value)
      if (!matches) {
        throw new Error(s2Error(result.value.state === 'frozen' ? result.value.reason : 'REASON_DEVICE_AUTH_INVALID'))
      }
      return { version: registrationVersion.current, evidence: registrationEvidence.current }
    })
    let observed = await check()
    if (observed === undefined && isCurrent()) observed = await check()
    assertCurrentSession(session)
    assertRegistrationVersion(observed?.version ?? version)
    if (observed === undefined) throw new Error('暂时无法检查设备登记状态。')
    await confirmSession(session)
    assertCurrentSession(session)
    if (expected.state === 'registered') {
      assertRegistrationEvidence(observed.evidence, s2Error('REASON_DEVICE_AUTH_INVALID'))
    }
    assertRegistrationVersion(observed.version)
    return apply()
  }

  async function change<Value>(operation: (host: S2Bridge) => Promise<S2Result<Value>>,
    apply?: (value: Value) => void, receiptCheck?: ReceiptCheck<Value>) {
    const session = lifetime.current
    if (!bridge || !session) throw new Error('桌面联机服务暂不可用。')
    assertCurrentSession(session)
    if (active.current) throw new Error('请等待当前操作完成。')
    const registering = typeof receiptCheck === 'object'
    const device = current.current
    if (!registering && device?.state !== 'registered') {
      throw new Error(s2Error(device?.state === 'frozen' ? device.reason : 'REASON_DEVICE_AUTH_REQUIRED'))
    }
    active.current = registering ? 'register' : 'change'
    const version = registrationVersion.current
    setBusy(true)
    try {
      const result = await read(() => operation(bridge))
      await confirmSession(session)
      assertCurrentSession(session)
      const expected = result?.ok && registering ? receiptCheck.registration(result.value) : receiptCheck === 'device' ? device : undefined
      const latest = current.current
      const fillsFrozenFingerprints = registering && expected?.state === 'frozen' &&
        latest?.state === 'frozen' && latest.previousFingerprint === undefined && registrationVersion.current === version + 1
      if (!fillsFrozenFingerprints) assertRegistrationVersion(version)
      if (!result?.ok) {
        if (result) handleReason(result.reason)
        throw new Error(s2Error(result?.reason))
      }
      const accept = () => {
        apply?.(result.value)
        return result.value
      }
      if (registering && expected?.state === 'frozen') {
        appliedRegistrationRead.current = ++registrationRead.current
        observe(expected)
      } else if (expected) {
        return await withConfirmedRegistration(bridge, session, version, expected, () => {
          if (registering && expected.state === 'registered') publishRegistration(expected, true)
          return accept()
        }, registering)
      }
      return accept()
    } finally {
      if (session === lifetime.current) {
        active.current = undefined
        writeRevision.current++
        setBusy(false)
        setRevision((value) => value + 1)
      }
    }
  }

  function rememberSpace(space: S2Space) {
    setSpaces((items) => [...items.filter((item) => item.spaceId !== space.spaceId), space])
  }

  function rememberGrant(grant: S2Grant) {
    const items = currentGrants.current
    if (!items || items.some((item) => item.grantId === grant.grantId && (item.state === 'revoked' || item.state === 'expired'))) return
    publishGrants([...items.filter((item) => item.grantId !== grant.grantId), grant])
  }

  function editServices(edit: (items: S2Service[]) => S2Service[]) {
    setServiceList((list) => list?.items ? { ...list, items: edit(list.items) } : list)
  }

  const serviceView = serviceList?.spaceId === spaceId ? serviceList : undefined
  const visitor = useVisitorAccess(bridge, generation, deviceRef, spaceId, serviceView, grants, renderedRegistrationVersion)
  const usableConnections = registrationFailure ? [] : connections.filter((entry) => isUsableConnection(entry, grants, deviceRef) &&
    (entry.path === 'direct' || (!networkError && network?.state === 'online')))

  function requireApprovedGrant(grantId: string) {
    const device = current.current
    if (device?.state !== 'registered') {
      throw new Error(s2Error(device?.state === 'frozen' ? device.reason : 'REASON_DEVICE_AUTH_REQUIRED'))
    }
    const grant = currentGrants.current?.find((item) => item.grantId === grantId && item.visitorDeviceRef === device.deviceRef)
    if (!grant) throw new Error(s2Error('REASON_FORBIDDEN'))
    const state = grantState(grant)
    if (grant.state === 'approved' && state === 'approved') return grant
    throw new Error(s2Error(state === 'expired' ? 'REASON_GRANT_EXPIRED'
      : state === 'revoked' ? 'REASON_GRANT_REVOKED' : 'REASON_GRANT_PENDING'))
  }

  function validateConnection(grantId: string, connection: S2ServiceConnection) {
    if (connection.path === 'relay' && renderedRelayRevision !== relayRevision.current) {
      throw new Error('中继状态已更新，请重新连接。')
    }
    const grant = requireApprovedGrant(grantId)
    if (connection.grantId !== grantId || connection.resourceRef !== grant.resourceRef) throw new Error(s2Error())
    const deadline = Math.min(Date.parse(connection.hardExp), Date.parse(grant.hardExp))
    if (!(deadline > Date.now())) throw new Error(s2Error('REASON_GRANT_EXPIRED'))
    return deadline
  }

  async function connect(grantId: string) {
    requireApprovedGrant(grantId)
    return change((host) => host.connectService(grantId), (value) => {
      const hardExp = new Date(validateConnection(grantId, value)).toISOString()
      setConnections((items) => [...items.filter((entry) => entry.grantId !== grantId), { ...value, hardExp }])
    }, 'device')
  }

  function forgetRelayConnections() {
    relayRevision.current++
    setConnections((items) => items.filter((entry) => entry.path !== 'relay'))
  }

  function setRelay(url: string | null) {
    return change(async (host) => {
      if (url === null) forgetRelayConnections()
      else relayRevision.current++
      const result = await read(() => host.setRelay(url))
      if (url !== null && (!result || (!result.ok && result.reason === 'REASON_UNAVAILABLE'))) {
        forgetRelayConnections()
      }
      if (!result) throw new Error(s2Error())
      return result
    }, (value) => {
      setNetwork(value)
      setNetworkError('')
    })
  }

  async function copy(check: () => string, evidence: object = renderedEvidence, confirm?: () => Promise<void>) {
    const host = bridge
    const session = lifetime.current
    const device = current.current
    const version = renderedRegistrationVersion
    assertRegistrationVersion(version)
    if (!host || !session || device?.state !== 'registered') throw new Error(s2Error('REASON_DEVICE_AUTH_REQUIRED'))
    const checkText = () => {
      assertCurrentSession(session)
      assertRegistrationEvidence(evidence, '登记状态已更新，请重试。')
      return check()
    }
    checkText()
    await copyS2Text((async () => {
      await confirmSession(session)
      await confirm?.()
      return withConfirmedRegistration(host, session, version, device, checkText)
    })(), checkText)
  }

  return {
    available: Boolean(bridge), registration,
    canQueueChat: () => current.current?.state !== 'frozen' && current.current?.state !== 'unregistered',
    registrationEvidence: renderedEvidence,
    registrationCheckError: registrationFailure?.message,
    registrationError: registrationFailure?.readFailed && !registration ? '' : registrationFailure?.message ?? '',
    network, networkError, spaces, spacesError, serviceView, visitor, grants, grantsError, busy, connections, usableConnections,
    refresh: () => {
      setRegistrationRevision((value) => value + 1)
      setRevision((value) => value + 1)
    },
    change, copy, mesh,
    copyMesh(grant: S2Grant, field: 'ip' | 'hostname', value: string, control: HTMLElement) {
      const started = mesh.sequence.current
      const changed = '连接地址已更新，请刷新后重试。'
      let confirmed: MeshStatus | undefined
      function validate(status: MeshStatus, currentGrant: S2Grant) {
        const address = eligibleMeshAddress(status, currentGrant)
        if (address && field === 'hostname' && !status.dns) {
          throw new Error('本地域名暂不可用，请复制虚拟 IP 或稍后重试。')
        }
        if (address?.[field] !== value) throw new Error(changed)
      }
      return copy(() => {
        // Only the visitor grant tracker owns revocation notices.
        const currentGrant = currentGrants.current?.find((item) => item.grantId === grant.grantId &&
          item.visitorDeviceRef === deviceRef && item.sourceId === grant.sourceId && item.resourceRef === grant.resourceRef)
        if (!currentGrant || !control.isConnected || started !== mesh.sequence.current) throw new Error(changed)
        validate(mesh.latest.current, currentGrant)
        if (confirmed) validate(confirmed, currentGrant)
        return value
      }, renderedEvidence, async () => {
        const reply = await bridge?.getSystemMesh({ session_generation: generation! }).catch(() => undefined)
        if (!reply?.ok) throw new Error('暂时无法读取系统组网状态，请稍后重试。')
        confirmed = reply.value
      })
    },
    rememberGrant, editServices,
    register: (onRegistered?: (evidence: object) => void) => change((host) => host.registerS2Device(), (value) => {
      if (value.state === 'registered') onRegistered?.(registrationEvidence.current)
    }, { registration: (value) => value }),
    createSpace: (name: string) => change((host) => host.createSpace(name), rememberSpace),
    joinSpace: (code: string) => change((host) => host.joinSpace(code), rememberSpace),
    createInvite: (spaceId: string, apply: (value: S2SpaceInvite) => void) =>
      change((host) => host.createSpaceInvite(spaceId), apply, 'device'),
    connect, validateConnection,
    disconnect: (grantId: string) => change((host) => host.disconnectService(grantId),
      () => setConnections((items) => items.filter((entry) => entry.grantId !== grantId))),
    setRelay,
  }
}

function isUsableConnection(entry: S2ServiceConnection, grants: S2Grant[] | undefined, deviceRef: string | undefined) {
  const now = Date.now()
  return Boolean(deviceRef && Date.parse(entry.hardExp) > now &&
    grants?.some((grant) => grant.grantId === entry.grantId && grant.resourceRef === entry.resourceRef &&
      grant.visitorDeviceRef === deviceRef && grantState(grant, now) === 'approved'))
}

export type S2Workspace = ReturnType<typeof useS2>
