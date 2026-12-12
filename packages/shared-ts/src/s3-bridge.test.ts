import { expectTypeOf, it } from 'vitest'
import type {
  S2Reason,
  S3Bridge,
  S3MatrixEventId,
  S3MessagingRevision,
  S3Operation,
  S3Room,
  S3RecoveryResult,
  S3RoomInvite,
  S3RoomSendState,
  S3SpaceDeparture,
  S3SpaceInvite,
} from './index'

it('群邀请、实际入群及空间邀请分别使用各自的事件和标识', () => {
  type InvitedRoom = Extract<S3Room, { membership: 'invited' }>
  type AcceptedRoom = Extract<Awaited<ReturnType<S3Bridge['acceptRoomInvite']>>, { ok: true }>['value']
  expectTypeOf<S3RoomInvite['invite_event_id']>().toEqualTypeOf<S3MatrixEventId>()
  expectTypeOf<S3RoomInvite>().not.toHaveProperty('invite_id')
  expectTypeOf<S3RoomInvite>().not.toHaveProperty('join_event_id')
  expectTypeOf<S3SpaceInvite>().toHaveProperty('invite_id')
  expectTypeOf<S3SpaceInvite>().not.toHaveProperty('invite_event_id')
  expectTypeOf<InvitedRoom['invite_event_id']>().toEqualTypeOf<S3MatrixEventId>()
  expectTypeOf<InvitedRoom>().not.toHaveProperty('join_event_id')
  expectTypeOf<AcceptedRoom>().toEqualTypeOf<Extract<S3Room, { membership: 'joined' }>>()
  expectTypeOf<AcceptedRoom['join_event_id']>().toEqualTypeOf<S3MatrixEventId>()
})

it('接受、拒绝和撤回均要求用户选中的原 Matrix 邀请事件', () => {
  type Accept = Parameters<S3Bridge['acceptRoomInvite']>[0]
  type Decline = Parameters<S3Bridge['declineRoomInvite']>[0]
  type Revoke = Parameters<S3Bridge['revokeRoomInvite']>[0]
  type RoomInput = { session_generation: number; room_id: string }
  const selection = { session_generation: 1, room_id: '!room:matrix.test', invite_event_id: '$matrix-invite' } as const
  expectTypeOf(selection).toExtend<Accept>()
  expectTypeOf(selection).toExtend<Decline>()
  expectTypeOf({ ...selection, mxid: '@member:matrix.test' }).toExtend<Revoke>()
  expectTypeOf<RoomInput>().not.toExtend<Accept>()
  expectTypeOf<RoomInput>().not.toExtend<Decline>()
  expectTypeOf<RoomInput & { mxid: string }>().not.toExtend<Revoke>()
  expectTypeOf<RoomInput & Pick<S3SpaceInvite, 'invite_id'>>().not.toExtend<Accept>()
  expectTypeOf<RoomInput & { join_event_id: S3MatrixEventId }>().not.toExtend<Decline>()
})

it('临时群和关联群按房间查询成员，并返回当前用户的管理权限', () => {
  type ListMembers = S3Bridge['listRoomMembers']
  type Members = Extract<Awaited<ReturnType<ListMembers>>, { ok: true }>['value']
  expectTypeOf<Parameters<ListMembers>[0]>().toMatchTypeOf<{ room_id: string; session_generation: number }>()
  expectTypeOf<Parameters<ListMembers>[0]>().not.toHaveProperty('space_id')
  expectTypeOf<Members['next_cursor']>().toEqualTypeOf<string | null>()
  expectTypeOf<Members['items'][number]>().toEqualTypeOf<
    | { mxid: string; membership: 'joined'; join_event_id: `$${string}`; can_remove: boolean }
    | { mxid: string; membership: 'invited'; invite_event_id: `$${string}`; can_revoke_invite: boolean }
  >()
  type Permissions = { can_invite: boolean }
  expectTypeOf<Extract<S3Room, { kind: 'temporary_group' }>['permissions']>().toEqualTypeOf<Permissions>()
  expectTypeOf<Extract<S3Room, { kind: 'space_room' }>['permissions']>().toEqualTypeOf<Permissions>()
})

it('退群和移除成员分别要求本人和选中成员的原 JOIN 事件', () => {
  type Leave = Parameters<S3Bridge['leaveRoom']>[0]
  type Remove = Parameters<S3Bridge['removeRoomMember']>[0]
  type RoomInput = { session_generation: number; room_id: string }
  type MemberInput = RoomInput & { mxid: string }
  type Invite = Pick<S3RoomInvite, 'invite_event_id'>
  expectTypeOf<Leave['join_event_id']>().toEqualTypeOf<S3MatrixEventId>()
  expectTypeOf<Remove['join_event_id']>().toEqualTypeOf<S3MatrixEventId>()
  expectTypeOf<RoomInput & { join_event_id: S3MatrixEventId }>().toExtend<Leave>()
  expectTypeOf<MemberInput & { join_event_id: S3MatrixEventId }>().toExtend<Remove>()
  expectTypeOf<Leave>().not.toExtend<Remove>()
  expectTypeOf<RoomInput>().not.toExtend<Leave>()
  expectTypeOf<MemberInput>().not.toExtend<Remove>()
  expectTypeOf<RoomInput & Invite>().not.toExtend<Leave>()
  expectTypeOf<MemberInput & Invite>().not.toExtend<Remove>()
})

it('群邀请不提供历史分享、入群背景或补发入口', () => {
  type Invite = Parameters<S3Bridge['inviteToRoom']>[0]
  type Group = Extract<S3Room, { kind: 'temporary_group' | 'space_room' }>
  expectTypeOf<keyof Invite>().toEqualTypeOf<'session_generation' | 'room_id' | 'mxid'>()
  expectTypeOf<keyof S3RoomInvite>().toEqualTypeOf<'room_id' | 'inviter_mxid' | 'invitee_mxid' | 'invite_event_id'>()
  expectTypeOf<Group>().not.toHaveProperty('history')
  expectTypeOf<Group['permissions']>().not.toHaveProperty('can_set_history')
  expectTypeOf<S3Bridge>().not.toHaveProperty('setRoomHistory')
  expectTypeOf<S3Bridge>().not.toHaveProperty('getJoinBackground')
  expectTypeOf<S3Bridge>().not.toHaveProperty('listJoinBackground')
})

it('发送重试、逐人核验、冻结和恢复使用各自的代次与状态', () => {
  expectTypeOf<S3MessagingRevision>().toEqualTypeOf<{ session_generation: number; revision: number }>()
  expectTypeOf<S3Operation['operation_id']>().toEqualTypeOf<string>()
  expectTypeOf<Extract<S3Operation, { state: 'sent' }>>().toHaveProperty('event_id')
  expectTypeOf<Extract<S3RoomSendState, { state: 'syncing_members' | 'rotating_keys' }>>().toHaveProperty('send_generation')
  expectTypeOf<Extract<S3RoomSendState, { state: 'pending_verification' }>>().toHaveProperty('pending_members')
  expectTypeOf<Extract<S3RoomSendState, { state: 'frozen' }>>().toHaveProperty('departure_ids')
  expectTypeOf<S3SpaceDeparture['rooms'][number]['status']>().toEqualTypeOf<'pending' | 'confirmed'>()
  expectTypeOf<keyof Parameters<S3Bridge['confirmSpaceDeparture']>[0]>().toEqualTypeOf<
    'session_generation' | 'space_id' | 'departure_id' | 'matrix_room_id' | 'membership_id' | 'binding_id'
  >()
  expectTypeOf<S3RecoveryResult['key_recovery']>().toEqualTypeOf<
    'local_present' | 'restored_from_backup' | 'missing_recovery_key' | 'backup_unavailable'
  >()
  expectTypeOf<S3RecoveryResult['ciphertext_status']>().toEqualTypeOf<
    'present_decrypted' | 'present_undecryptable' | 'absent_or_redacted'
  >()
  expectTypeOf<'REASON_SPACE_MEMBERSHIP_REVOKED'>().not.toExtend<S2Reason>()
})
