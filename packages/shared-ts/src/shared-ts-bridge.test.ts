import { describe, expect, it } from 'vitest'
import { connectionCopy, connectionState, formatDiagnostics } from './index'
import type { ConnectionState, Diagnostics, Readiness } from './index'

const ready: Readiness = { checking: false, localCore: 'healthy', service: 'healthy', configuration: 'valid' }

const cases: [Partial<Readiness>, ConnectionState][] = [
  [{}, 'online'],
  [{ checking: true, localCore: 'unconfigured', service: 'unconfigured' }, 'connecting'],
  [{ service: 'degraded' }, 'offline'],
  [{ service: 'unconfigured' }, 'connecting'],
  [{ localCore: 'unconfigured' }, 'connecting'],
  [{ checking: true }, 'connecting'],
  [{ serverConfigInvalid: true }, 'offline'],
  [{ serverConfigInvalid: true, checking: true, helperUnreaped: true }, 'offline'],
  [{ serverConfigInvalid: false }, 'online'],
  [{ helperUnreaped: true, checking: true }, 'core-error'],
  [{ localCore: 'error', service: 'degraded' }, 'core-error'],
  [{ configuration: 'invalid', localCore: 'error' }, 'offline'],
]

describe('共享桥接状态', () => {
  it.each(cases)('从 %j 映射为 %s', (change, state) => {
    expect(connectionState({ ...ready, ...change })).toBe(state)
    expect(connectionCopy[state].label).toBeTruthy()
  })

  it('复制诊断仅保留白名单状态与规范版本号', () => {
    const unsafe = { ...ready, rustVersion: '0.1.0', protocolVersion: 'secret/path',
      componentVersions: { 'control-plane': '0.1.2', unknown: '1.2.3', gateway: '/private' }, latencyMillis: 14,
      diagnosticsText: '{"token":"private"}', account: { displayName: 'private' }, rawStderr: 'private', argv: ['/private'], token: 'private' }
    expect(JSON.parse(formatDiagnostics(unsafe))).toEqual({ ...ready, connectionState: 'online', rustVersion: '0.1.0', appVersion: '0.1.0-s0a', clientVersion: '0.1.0-s0a',
      componentVersions: { 'control-plane': '0.1.2' }, latencyMillis: 14 })
  })

  it('拒绝带凭据的状态值或多行版本号', () => {
    const unsafe = { ...ready, localCore: 'secret', configuration: 'secret', rustVersion: '0.1.0\n' } as unknown as Diagnostics
    expect(JSON.parse(formatDiagnostics(unsafe))).toEqual({ checking: false, localCore: 'unconfigured',
      service: 'healthy', configuration: 'invalid', connectionState: 'offline', appVersion: '0.1.0-s0a', clientVersion: '0.1.0-s0a' })
  })

  it.each([true, false, 'https://private.example/matrix'])('复制诊断只保留严格为 true 的服务配置异常标志（%j）', (flag) => {
    const unsafe = { ...ready, serverConfigInvalid: flag, defaultHomeserverUrl: 'https://private.example/matrix',
      serverDisplayName: 'private name', accountRecoveryGuidance: 'private guidance',
      diagnosticsText: 'private diagnostics' } as Diagnostics
    expect(JSON.parse(formatDiagnostics(unsafe))).toEqual({
      ...ready, connectionState: flag === true ? 'offline' : 'online',
      appVersion: '0.1.0-s0a', clientVersion: '0.1.0-s0a', ...(flag === true ? { serverConfigInvalid: true } : {}),
    })
  })
})
