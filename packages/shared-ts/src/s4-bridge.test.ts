import { describe, expect, expectTypeOf, it } from 'vitest'
import type { Reason } from '../../../protocol/gen/ts/evernet/v1/reason'
import type {
  CreateChatAttachmentSourceResponse, CreateFileSourceRequest, CreateFileSourceResponse,
  CreateSeederChallengeResponse, RenewSeederResponse, S4FileContent, S4FileEncryptionKeyBinding,
  S4FileGrant, S4FileGrantApproval, S4PrivateFileManifest, S4Seeder,
} from '../../../protocol/gen/ts/evernet/v1/s4_file'
import {
  s4AudioChunkMaxBytes, s4DefaultCacheQuotaBytes, s4DesktopCSP, s4PreviewBaseURL,
  type S2Reason, type S3Bridge, type S3Reason, type S4Bridge, type S4Reason, type S5Reason, type S5WatchRevocationsWebSocketResponse,
  type S4AttachmentCard, type S4PrivateFileTarget, type S4TransferSnapshot,
} from './index'

describe('S4 desktop contract', () => {
  it('keeps the S2 and S3 reason unions fixed', () => {
    type LegacyReason =
      | 'REASON_INVALID_REQUEST' | 'REASON_INTERNAL' | 'REASON_UNAVAILABLE'
      | 'REASON_DEVICE_AUTH_REQUIRED' | 'REASON_DEVICE_AUTH_INVALID' | 'REASON_DEVICE_REVOKED'
      | 'REASON_REGISTRATION_CHALLENGE_INVALID' | 'REASON_REGISTRATION_CHALLENGE_EXPIRED'
      | 'REASON_REGISTRATION_CHALLENGE_CONSUMED' | 'REASON_REGISTRATION_PROOF_INVALID'
      | 'REASON_ACCOUNT_KEY_FROZEN' | 'REASON_SPACE_INVITE_INVALID' | 'REASON_SPACE_INVITE_EXPIRED'
      | 'REASON_SPACE_INVITE_EXHAUSTED' | 'REASON_NOT_FOUND' | 'REASON_FORBIDDEN'
      | 'REASON_SERVICE_CLOSED' | 'REASON_SOURCE_REVOKED' | 'REASON_GRANT_PENDING'
      | 'REASON_GRANT_REVOKED' | 'REASON_GRANT_EXPIRED' | 'REASON_PERMIT_INVALID'
      | 'REASON_PERMIT_EXPIRED' | 'REASON_PERMIT_REVOKED'
      | 'REASON_REVOCATION_CURSOR_INVALID' | 'REASON_REVOCATION_NOT_CAUGHT_UP'
    expectTypeOf<S2Reason>().toEqualTypeOf<LegacyReason>()
    expectTypeOf<S3Reason>().toEqualTypeOf<LegacyReason | 'REASON_SPACE_MEMBERSHIP_REVOKED'>()
    expectTypeOf<S4Reason>().toEqualTypeOf<Exclude<`${Reason}`, S3Reason | S5Reason | 'REASON_UNSPECIFIED' | 'UNRECOGNIZED'>>()
  })

  it('exposes private file and local transfer operations', () => {
    expectTypeOf<S4Bridge>().toExtend<S3Bridge>()
    expectTypeOf<Exclude<keyof S4Bridge, keyof S3Bridge>>().toEqualTypeOf<
      | 'chooseS4File' | 'saveS4File' | 'sendChatAttachment' | 'listAttachmentCards'
      | 'openFilePreview' | 'closeFilePreview' | 'beginAudioRecording' | 'appendAudioRecordingChunk'
      | 'finishAudioRecordingAndSend' | 'cancelAudioRecording' | 'publishPrivateFile' | 'closePrivateFile'
      | 'listSpaceFiles' | 'listDirectFiles' | 'createFileSource' | 'revokeFileSource'
      | 'requestFileGrant' | 'listFileGrants' | 'approveFileGrant' | 'revokeFileGrant'
      | 'revokeChatAttachment' | 'startFileDownload' | 'setFileTaskAction'
      | 'getS4TransferSnapshot' | 'setS4TransferPolicy'
    >()
    expectTypeOf<S4PrivateFileTarget['kind']>().toEqualTypeOf<'space_file' | 'direct_file'>()
    expectTypeOf<S4TransferSnapshot['session_generation']>().toEqualTypeOf<number>()
    expectTypeOf<S4TransferSnapshot['revision']>().toEqualTypeOf<number>()
    expectTypeOf<Extract<keyof S4AttachmentCard, 'source_secret' | 'file_key' | 'key_envelope'>>().toBeNever()
    expectTypeOf<keyof S4TransferSnapshot['policy']>().toEqualTypeOf<
      'contribute' | 'rate_limit_bytes_per_second' | 'cache_quota_bytes' | 'allow_on_battery' | 'allow_metered_network'
    >()
  })

  it('types WebSocket frames as exactly one outcome', () => {
    expectTypeOf<{}>().not.toExtend<S5WatchRevocationsWebSocketResponse>()
    expectTypeOf<{ batch: {}; error: {} }>().not.toExtend<S5WatchRevocationsWebSocketResponse>()
  })

  it('preserves every 64-bit S4 ProtoJSON field as a decimal string', () => {
    type WireIntegers = [
      S4FileEncryptionKeyBinding['boundAt'], S4FileContent['ciphertextSize'],
      S4PrivateFileManifest['plaintextSize'], S4PrivateFileManifest['ciphertextSize'],
      S4PrivateFileManifest['publishedAt'], S4FileGrant['hardExp'], S4FileGrantApproval['hardExp'],
      CreateChatAttachmentSourceResponse['uploadTicketExp'], CreateSeederChallengeResponse['blockIndex'],
      CreateSeederChallengeResponse['exp'], S4Seeder['leaseExp'], RenewSeederResponse['leaseExp'],
    ]
    type DecimalStrings<Fields extends readonly unknown[]> = { [Index in keyof Fields]: string | undefined }
    expectTypeOf<WireIntegers>().toEqualTypeOf<DecimalStrings<WireIntegers>>()
    const exact = { ciphertextSize: '9007199254740993' } satisfies S4FileContent
    expect(JSON.stringify(exact)).toBe('{"ciphertextSize":"9007199254740993"}')
  })

  it('requires exactly one target when creating or returning a file source', () => {
    type Source = NonNullable<CreateFileSourceResponse['source']>
    type Space = { resourceRef: string; spaceId: string }
    type Device = { resourceRef: string; visitorDeviceRef: string }
    expectTypeOf<Space>().toExtend<CreateFileSourceRequest>()
    expectTypeOf<Device>().toExtend<CreateFileSourceRequest>()
    expectTypeOf<Space & { sourceId: string }>().toExtend<Source>()
    expectTypeOf<Device & { sourceId: string }>().toExtend<Source>()
    expectTypeOf<Space & Device>().not.toExtend<CreateFileSourceRequest>()
    expectTypeOf<{ resourceRef: string }>().not.toExtend<CreateFileSourceRequest>()
    expectTypeOf<Space & Device & { sourceId: string }>().not.toExtend<Source>()
    expectTypeOf<{ resourceRef: string; sourceId: string }>().not.toExtend<Source>()
  })

  it('freezes same-origin previews and the recording frame cap', () => {
    expect(s4AudioChunkMaxBytes).toBe(65536)
    expect(s4DefaultCacheQuotaBytes).toBe(2147483648)
    expect(s4PreviewBaseURL).toBe('mygo://localhost/__evernet_preview/')
    expect(s4DesktopCSP).toBe("default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' blob:; media-src 'self' blob:; base-uri 'none'; form-action 'none'")
  })
})
