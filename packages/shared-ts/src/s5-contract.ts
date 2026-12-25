import type { ServiceAccess } from '../../../protocol/gen/ts/evernet/v1/s2_control_plane'
import { diagnosticMaxBytes, type ResetLoginPasswordRequest, type UploadDiagnosticBundleResponse } from '../../../protocol/gen/ts/evernet/v1/s5'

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

// Match the managed server's password policy without trimming the submitted password.
export function strongLoginPassword(password: string): boolean {
  const trimmed = password.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '')
  if (password.length > 72 || /[\p{Cc}\p{Cs}]/u.test(password)) return false
  const bytes = encodeURIComponent(password).replace(/%[0-9A-F]{2}/g, '_').length
  return bytes <= 72 && [...trimmed].length >= 12 && /\p{L}/u.test(password) && /[^\p{L}\p{White_Space}]/u.test(password)
}

export function validLoginReset(value: Partial<Record<keyof ResetLoginPasswordRequest, unknown>>): value is ResetLoginPasswordRequest {
  const { mxid, recoveryToken, newPassword, signOutOtherDevices } = value
  return typeof mxid === 'string' && /^@[^:\s]+:\S+$/.test(mxid)
    && typeof recoveryToken === 'string' && recoveryToken.trim().length > 0
    && typeof newPassword === 'string' && newPassword.trim().length > 0
    && (signOutOtherDevices === undefined || typeof signOutOtherDevices === 'boolean')
}

export function validDiagnosticHeaders(media: string, length: number): boolean {
  return media === 'application/zip' && Number.isInteger(length) && length > 0 && length <= diagnosticMaxBytes
}

function validTimestamp(value: string): boolean {
  const match = /^(\d{4}-\d{2}-\d{2})T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d{1,9})?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$/.exec(value)
  if (!match) return false

  // JavaScript rolls dates like April 31 into May. Check the local calendar
  // date before applying the offset, then enforce the protobuf UTC year range.
  const date = new Date(match[1])
  if (!Number.isFinite(date.getTime()) || date.toISOString().slice(0, 10) !== match[1]) return false
  const utcYear = new Date(value).getUTCFullYear()
  return utcYear >= 1 && utcYear <= 9999
}

export function validDiagnosticReceipt(value: UploadDiagnosticBundleResponse): boolean {
  const { reportId, retentionDays, expiresAt } = value
  return typeof reportId === 'string' && /^[A-Za-z0-9_-]{1,32}$/.test(reportId)
    && typeof retentionDays === 'number' && Number.isInteger(retentionDays) && retentionDays > 0 && retentionDays <= 0xffffffff
    && typeof expiresAt === 'string' && validTimestamp(expiresAt)
}
