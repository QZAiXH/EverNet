import type { ServiceAccess } from '../../../protocol/gen/ts/evernet/v1/s2_control_plane'
import type { ResetLoginPasswordRequest, UploadDiagnosticBundleResponse } from '../../../protocol/gen/ts/evernet/v1/s5'

export type * from '../../../protocol/gen/ts/evernet/v1/s5'
export type {
  ServiceAccess, Service, PublishServiceRequest, PublishServiceResponse,
  Source, SourceScope, Grant, GrantApproval, RequestGrantRequest, ApproveGrantRequest,
  IssuePermitRequest, IssuePermitResponse, ServiceListing, DiscoverServiceResponse,
} from '../../../protocol/gen/ts/evernet/v1/s2_control_plane'

export function validServiceAccess(access: { protocol?: string; ports?: number[] }, alias?: string): access is ServiceAccess {
  const { protocol, ports } = access
  return (alias === undefined || /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(alias))
    && (protocol === 'TCP' || protocol === 'UDP' || protocol === 'TCP+UDP')
    && Array.isArray(ports) && ports.length >= 1 && ports.length <= 16
    && new Set(ports).size === ports.length
    && ports.every(port => Number.isInteger(port) && port >= 1 && port <= 65535)
}

export function validLoginReset(value: Partial<Record<keyof ResetLoginPasswordRequest, unknown>>): value is ResetLoginPasswordRequest {
  const { mxid, recoveryToken, newPassword, signOutOtherDevices } = value
  return typeof mxid === 'string' && /^@[^:\s]+:\S+$/.test(mxid)
    && typeof recoveryToken === 'string' && recoveryToken.trim().length > 0
    && typeof newPassword === 'string' && newPassword.trim().length > 0
    && (signOutOtherDevices === undefined || typeof signOutOtherDevices === 'boolean')
}

export function validDiagnosticHeaders(media: string, length: number): boolean {
  return media === 'application/zip' && Number.isInteger(length) && length > 0 && length <= 5 * 1024 * 1024
}

export function validDiagnosticReceipt(value: UploadDiagnosticBundleResponse): boolean {
  const { reportId, retentionDays, expiresAt } = value
  return typeof reportId === 'string' && /^[A-Za-z0-9_-]{1,32}$/.test(reportId)
    && typeof retentionDays === 'number' && Number.isInteger(retentionDays) && retentionDays > 0
    && typeof expiresAt === 'string' && Number.isFinite(Date.parse(expiresAt))
}
