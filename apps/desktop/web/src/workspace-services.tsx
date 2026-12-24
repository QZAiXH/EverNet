import { useLayoutEffect, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { validServiceAccess } from '@evernet/shared-ts'
import { MeshControl } from './workspace-popovers'
import type { S2Grant, S2Service, S2Source, S2Space } from '@evernet/shared-ts'
import { eligibleMeshAddress, approvalDeadline, formatDeadline, grantState, s2Error, useS2Feedback } from './s2'
import type { S2Workspace } from './s2'
import { Button, Field, submitOnEnter } from './ui'
import { S2Feedback } from './workspace-dialogs'

const grantLabels = { pending: '待批准', approved: '已批准', expired: '已过期', revoked: '已撤销' }

export function S2Services({ s2, space, openDetails }: {
  s2: S2Workspace; space?: S2Space; openDetails(control: HTMLElement): void
}) {
  const { registration, serviceView, grants, grantsError, busy } = s2
  const { feedback, act } = useS2Feedback()
  const [targetError, setTargetError] = useState('')
  const [lostSource, setLostSource] = useState('')
  const previous = useRef<{ scope: string; approved: Set<string> } | undefined>(undefined)
  const [portError, setPortError] = useState('')
  const panel = useRef<HTMLElement>(null)
  const lastFocus = useRef<HTMLElement>(null)
  const deviceRef = registration?.state === 'registered' ? registration.deviceRef : undefined
  const services = serviceView?.items?.filter((service) => service.providerDeviceRef === deviceRef ||
    service.sources.some((source) => visibleSource(source, deviceRef, space?.spaceId)))

  // A revoked share can disappear from both listings in the same poll.
  useLayoutEffect(() => {
    const scope = JSON.stringify([deviceRef, space?.spaceId])
    if (previous.current?.scope !== scope) {
      previous.current = undefined
      setLostSource('')
    }
    if (!services || !grants || serviceView?.loading || serviceView?.error) return
    const visible = new Set(services.flatMap((service) => service.sources.map((source) => source.sourceId)))
    const approved = new Set(grants.filter((grant) => grant.visitorDeviceRef === deviceRef &&
      grantState(grant) === 'approved' && visible.has(grant.sourceId)).map((grant) => grant.sourceId))
    for (const source of previous.current?.approved ?? []) {
      if (!approved.has(source) && !grants.some((g) => g.sourceId === source && grantState(g) === 'expired')) setLostSource(source)
    }
    if (approved.has(lostSource)) setLostSource('')
    previous.current = { scope, approved }
  }, [deviceRef, space?.spaceId, serviceView, grants, lostSource])

  useLayoutEffect(() => {
    if (lastFocus.current && !lastFocus.current.isConnected && document.activeElement === document.body) {
      panel.current?.focus({ preventScroll: true })
      lastFocus.current = null
    }
  })

  function publish(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const form = event.currentTarget
    const data = new FormData(form)
    const name = String(data.get('name') ?? '').trim()
    const localTarget = String(data.get('target') ?? '').trim()
    const protocol = String(data.get('protocol'))
    const targetPort = Number(localTarget.match(/:(\d+)$/)?.[1])
    const host = localTarget.slice(0, localTarget.lastIndexOf(':'))
    const loopback = /^127(?:\.(?:0|[1-9]\d{0,2})){3}$/.test(host) &&
      host.split('.').every((part) => Number(part) <= 255) && host !== '127.255.255.255'
    setPortError('')
    if ((!loopback && host !== '[::1]') || !(targetPort >= 1 && targetPort <= 65535)) {
      setTargetError('请检查输入后重试。请输入本机地址和端口，例如 127.0.0.1:25565。')
      form.querySelector<HTMLInputElement>('[name=target]')?.focus()
      return
    }
    setTargetError('')
    const raw = String(data.get('ports') ?? '').trim()
    const ports = raw ? raw.split(/[,，]/).map((port) => /^\d+$/.test(port.trim()) ? Number(port) : 0) : [targetPort]
    const access = { protocol, ports }
    if (!validServiceAccess(access) || !ports.includes(targetPort)) {
      setPortError('请检查输入后重试。请填写 1 至 16 个不重复的端口（1–65535），包含本地目标端口。')
      form.querySelector<HTMLInputElement>('[name=ports]')?.focus()
      return
    }
    void act(async () => {
      if (!name || !localTarget) throw new Error('请输入服务名称和本地目标。')
      await s2.change((host) => host.publishService({ name, localTarget, access }),
        (service) => s2.editServices((items) => [...items.filter((item) => item.resourceRef !== service.resourceRef), service]))
      form.reset()
    }, '服务已开放。')
  }

  return <section ref={panel} className="s2-services" aria-label="联机服务操作" tabIndex={-1}
    onFocusCapture={(event) => { lastFocus.current = event.target }}>
    {registration?.state === 'frozen' ? <>
      <p>{s2Error(registration.reason)}</p>
      <div><Button onClick={(event) => openDetails(event.currentTarget)}>查看冻结详情</Button></div>
    </> : s2.registrationCheckError ? <>
      <p role="alert" className="field-error">{s2.registrationCheckError}</p>
      <div><Button onClick={s2.refresh}>重试加载</Button></div>
    </> : !registration ? <p role="status">正在检查设备登记状态…</p>
      : registration.state !== 'registered' ? <>
      <p>请先在工作区登记这台设备。</p>
    </> : <>
      <MeshControl mesh={s2.mesh} />
      <form className="s2-form" aria-label="开放本机服务" aria-busy={busy} onSubmit={publish} onKeyDown={submitOnEnter}>
        <h3>开放本机服务</h3>
        <Field label="服务名称" name="name" required maxLength={100} autoComplete="off" />
        <Field label="本地目标" name="target" required placeholder="127.0.0.1:25565" autoComplete="off"
          error={targetError} announceError onChange={() => { setTargetError(''); setPortError('') }} />
        <label className="settings-row">协议<select name="protocol" defaultValue="TCP">
          <option>TCP</option><option>UDP</option><option>TCP+UDP</option>
        </select></label>
        <Field label="端口列表" name="ports" placeholder="25565,25566" autoComplete="off"
          error={portError} announceError onChange={() => setPortError('')} />
        <p className="dialog-note">用逗号分隔，留空只开放本地目标端口。</p>
        <div><Button variant="primary" type="submit" aria-disabled={busy}>开放服务</Button></div>
      </form>
      <div className="s2-service-heading">
        <h3>服务列表</h3>
        <Button aria-disabled={busy} onClick={() => { if (!busy) s2.refresh() }}>刷新</Button>
      </div>
      {lostSource && <p role="status">{s2Error('REASON_GRANT_REVOKED')}</p>}
      {serviceView?.error && <p role="alert" className="field-error">读取服务失败。{serviceView.error}</p>}
      {grantsError && <p role="alert" className="field-error">读取授权失败。{grantsError}</p>}
      {(!serviceView || serviceView.loading) && <p role="status">正在加载联机服务…</p>}
      {services?.length === 0 && serviceView && !serviceView.loading && !serviceView.error && <p>暂无联机服务</p>}
      <S2Feedback feedback={feedback} />
      {services && services.length > 0 && <ul className="s2-service-list">{services.map((service) =>
        <ServiceRow key={service.resourceRef} service={service} space={space} s2={s2} act={act} grants={grants}
          deviceRef={registration.deviceRef} />)}</ul>}
    </>}
  </section>
}

type Act = ReturnType<typeof useS2Feedback>['act']

function visibleSource(source: S2Source, deviceRef?: string, spaceId?: string) {
  return source.kind === 'space_service' ? source.spaceId === spaceId : source.visitorDeviceRef === deviceRef
}

function ServiceRow({ service, s2, space, grants, deviceRef, act }: {
  service: S2Service; s2: S2Workspace; space?: S2Space; grants?: S2Grant[]; deviceRef: string; act: Act
}) {
  const own = service.providerDeviceRef === deviceRef
  const sources = own ? service.sources : service.sources.filter((source) => visibleSource(source, deviceRef, space?.spaceId))
  const busy = s2.busy
  const canShare = own && space && !sources.some((source) => source.kind === 'space_service' && source.spaceId === space.spaceId)
  const editSources = (edit: (sources: S2Source[]) => S2Source[]) => s2.editServices((items) => items.map((item) =>
    item.resourceRef === service.resourceRef ? { ...item, sources: edit(item.sources) } : item))

  return <li className="s2-service">
    <h4>{service.name}</h4>
    {service.access && <p>{service.access.protocol} · {service.access.ports.join('、')}</p>}
    {own && <div className="s2-actions">
      {canShare && <Button aria-disabled={busy} onClick={() => {
        if (!busy) void act(() => s2.change((host) => host.createSource(service.resourceRef, { kind: 'space_service', spaceId: space.spaceId }),
          (value) => editSources((items) => [...items.filter((item) => item.sourceId !== value.sourceId), value])), '已共享到当前空间。')
      }}>共享到当前空间</Button>}
      <Button variant="danger" aria-disabled={busy} onClick={() => {
        if (!busy) void act(() => s2.change((host) => host.closeService(service.resourceRef),
          () => s2.editServices((items) => items.filter((item) => item.resourceRef !== service.resourceRef))), '已关闭服务。')
      }}>关闭服务</Button>
    </div>}
    {own && !sources.length && <p>{space ? '尚未共享' : '选择空间后即可共享此服务。'}</p>}
    {sources.map((source) => {
      const scopedGrants = grants?.filter((grant) => grant.resourceRef === service.resourceRef && grant.sourceId === source.sourceId &&
        (own || grant.visitorDeviceRef === deviceRef))
      const label = source.kind === 'space_service'
        ? `空间 · ${s2.spaces.find((entry) => entry.spaceId === source.spaceId)?.name ?? source.spaceId}`
        : own ? `设备 · ${source.visitorDeviceRef}` : '直接共享给这台设备'
      return <div key={source.sourceId} className="s2-source">
        <p>{label}</p>
        {own ? <>
          <div><Button variant="danger" aria-disabled={busy} onClick={() => {
            if (!busy) void act(() => s2.change((host) => host.revokeSource(source.sourceId),
              () => editSources((items) => items.filter((item) => item.sourceId !== source.sourceId))), '已撤销此共享来源。')
          }}>撤销共享</Button></div>
          {scopedGrants?.length === 0 && <p>暂无访问申请</p>}
          {scopedGrants?.map((grant) => <ProviderGrant key={grant.grantId} grant={grant} s2={s2} act={act} />)}
        </> : scopedGrants && <VisitorAccess source={source} grants={scopedGrants} s2={s2} act={act} />}
      </div>
    })}
  </li>
}

function GrantSummary({ grant }: { grant: S2Grant }) {
  return <p><span>{grantLabels[grantState(grant)]}</span>
    {'hardExp' in grant && grant.hardExp && <> · 截止 <time dateTime={grant.hardExp}>{formatDeadline(grant.hardExp)}</time></>}
  </p>
}

function ProviderGrant({ grant, s2, act }: { grant: S2Grant; s2: S2Workspace; act: Act }) {
  const [error, setError] = useState('')
  const state = grantState(grant)
  const busy = s2.busy

  function approve(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const field = event.currentTarget.elements.namedItem('deadline') as HTMLInputElement
    const hardExp = approvalDeadline(field.value)
    if (!hardExp) {
      setError('请选择将来的截止时间。')
      field.focus()
      return
    }
    void act(() => s2.change((host) => host.approveGrant(grant.grantId, hardExp), s2.rememberGrant), '已批准此设备的申请。')
  }

  return <div className="s2-grant">
    <strong>申请设备 {grant.visitorDeviceRef}</strong>
    <GrantSummary grant={grant} />
    {grant.access && <p>{grant.access.protocol} · {grant.access.ports.join('、')}</p>}
    {state === 'pending' && <form className="s2-form" aria-label={`审批设备 ${grant.visitorDeviceRef}`}
      noValidate onSubmit={approve} onKeyDown={submitOnEnter}>
      <Field label="固定截止时间" name="deadline" type="datetime-local" required error={error} announceError onChange={() => setError('')} />
      <p className="dialog-note">使用本地时间，批准后截止时间固定。</p>
      <div><Button variant="primary" type="submit" aria-disabled={busy}>批准申请</Button></div>
    </form>}
    {(state === 'pending' || state === 'approved') && <div><Button variant="danger" aria-disabled={busy} onClick={() => {
      if (!busy) void act(() => s2.change((host) => host.revokeGrant(grant.grantId),
        () => s2.rememberGrant({ ...grant, state: 'revoked' })), '已撤销此设备在该来源的授权。')
    }}>{state === 'pending' ? '撤销申请' : '撤销授权'}</Button></div>}
  </div>
}

function VisitorAccess({ source, grants, s2, act }: { source: S2Source; grants: S2Grant[]; s2: S2Workspace; act: Act }) {
  const active = grants.filter((grant) => ['pending', 'approved'].includes(grantState(grant)))
  const busy = s2.busy
  return <>
    {!active.length && <div><Button aria-disabled={busy} onClick={() => {
      if (!busy) void act(() => s2.change((host) => host.requestGrant(source.sourceId), s2.rememberGrant), '访问申请已提交。')
    }}>申请访问</Button></div>}
    {(active.length ? active : grants.slice(-1)).map((grant) => {
      const mapped = eligibleMeshAddress(s2.mesh.status, grant)
      const connected = s2.connections.some((entry) => entry.grantId === grant.grantId)
      const usable = s2.usableConnections.find((entry) => entry.grantId === grant.grantId && entry.resourceRef === grant.resourceRef)
      return <div className="s2-grant" key={grant.grantId}>
        <GrantSummary grant={grant} />
        {mapped && <>
          <p>{mapped.access.protocol} · {mapped.access.ports.join('、')}</p>
          {(['ip', 'hostname'] as const).map((field) => {
            const value = mapped[field]
            if (!value) return null
            return <div key={field} className="s2-address">
              <code>{value}</code>{' '}
              <Button onClick={(event) => {
                const control = event.currentTarget
                void act(() => s2.copyMesh(grant, field, value, control), '已复制连接地址。')
              }}>{field === 'ip' ? '复制虚拟 IP' : '复制域名'}</Button>
            </div>
          })}
        </>}
        {grantState(grant) === 'approved' && grant.access?.protocol !== 'UDP' && <div className="s2-actions">
          <Button aria-disabled={busy} onClick={() => {
            if (!busy) void act(() => connected ? s2.disconnect(grant.grantId) : s2.connect(grant.grantId),
              connected ? '已断开连接。' : '已建立本地连接。')
          }}>{connected ? '断开连接' : '连接服务'}</Button>
          {usable && <Button aria-disabled={busy} onClick={(event) => {
            const control = event.currentTarget
            if (!busy) void act(() => s2.copy(() => {
              if (!control.isConnected) throw new Error(s2Error('REASON_FORBIDDEN'))
              s2.validateConnection(grant.grantId, usable)
              return usable.localAddress
            }), '已复制连接地址。')
          }}>复制地址</Button>}
        </div>}
        {usable && <p className="s2-address"><code>{usable.localAddress}</code> <span className="s2-path">{usable.path === 'direct' ? '直连' : '中继'}</span></p>}
      </div>
    })}
  </>
}
