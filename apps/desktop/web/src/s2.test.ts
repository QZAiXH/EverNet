import { describe, expect, it } from 'vitest'
import type { S2Grant, S2Service } from '@evernet/shared-ts'
import { approvalDeadline, grantState, mergeServices } from './s2'

describe('S2 联机状态', () => {
  it('审批提交整秒精度的绝对时间，拒绝过去及无效的时间', () => {
    const deadline = '2098-03-07T21:30'
    const time = new Date(deadline).getTime()
    expect(approvalDeadline(deadline, time - 1)).toBe(new Date(deadline).toISOString())
    expect(approvalDeadline(`${deadline}:00.500`, time - 1)).toBe(new Date(deadline).toISOString())
    expect(approvalDeadline(deadline, time)).toBeUndefined()
    expect(approvalDeadline('invalid', time)).toBeUndefined()
  })

  it('授权在固定截止时失效，撤销后仍显示撤销状态', () => {
    const grant: S2Grant = { grantId: 'grant', sourceId: 'source', resourceRef: 'service', visitorDeviceRef: 'visitor',
      state: 'approved', hardExp: '2098-03-07T21:30:00Z' }
    const deadline = Date.parse(grant.hardExp)
    expect(grantState(grant, deadline - 1)).toBe('approved')
    expect(grantState(grant, deadline)).toBe('expired')
    expect(grantState({ ...grant, state: 'revoked' }, deadline)).toBe('revoked')
  })

  it('合并同一服务的独立来源，并保留尚未共享的本机服务', () => {
    const service = { resourceRef: 'service', name: '联机', providerDeviceRef: 'provider' }
    const direct = { kind: 'direct_share', sourceId: 'direct', resourceRef: service.resourceRef, visitorDeviceRef: 'visitor' } as const
    const space = { kind: 'space_service', sourceId: 'space', resourceRef: service.resourceRef, spaceId: 'space-id' } as const
    const own: S2Service = { resourceRef: 'own', name: '本机', providerDeviceRef: 'visitor', sources: [] }
    const merged = mergeServices([own, { ...service, sources: [direct] }], [{ ...service, sources: [direct, space] }])
    expect(merged).toEqual([own, { ...service, sources: [direct, space] }])
  })
})
