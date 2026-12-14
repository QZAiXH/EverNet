import { useRef, useState } from 'react'
import type { S3DepartureResult, S3Room, S3RoomMember, S3SpaceDeparture, S3SpaceMember, S3SpaceRoom } from '@evernet/shared-ts'
import { useConfirmation, useMessagingAction } from './s3-controls'
import { bindingKey, hasMembershipEvent, membershipKey, MessagingError, readRoomMembers, readRooms, roomScope, useAccessList, useMessagingQuery } from './s3-session'
import type { MessagingSession, PendingDeparture } from './s3-session'
import { Button, Field, submitOnEnter } from './ui'

type RecordDeparture = (result: S3DepartureResult, mxid: string, revision: number) => void

export function useSpaceDepartures(session: MessagingSession | undefined) {
  const index = useAccessList(session, 'departures', session?.departures, session?.exits.observe)
  const record: RecordDeparture = (result, mxid, revision) => session?.exits.record(result, mxid, revision)
  return { index, record, ...session?.exits.current() ?? { pending: [], items: [] } }
}

async function departSpace(session: MessagingSession, ownMxid: string, request: PendingDeparture, record: RecordDeparture, retry = false) {
  const { space_id, membership_id, mxid } = request
  const self = mxid === ownMxid
  try {
    if (!self || !retry) {
      await session.members.read(space_id)
      const members = session.members.get(space_id)
      if (!members) throw new MessagingError('REASON_FORBIDDEN')
      const target = members.find((member) => member.mxid === mxid)
      if (!self && !members.some((member) => member.mxid === ownMxid && member.role === 'owner')) {
        throw new MessagingError('REASON_FORBIDDEN')
      }
      if (target ? target.membership_id !== membership_id || target.role !== 'member' : !retry) {
        throw new MessagingError('REASON_NOT_FOUND')
      }
    }
    await session.read((input) => self ?
      session.bridge.leaveSpace({ ...input, space_id, membership_id }) :
      session.bridge.removeSpaceMember({ ...input, space_id, mxid, membership_id }), {
        acceptLate: (response) => response.ok,
        onValue(result, revision) {
          const received = result.state === 'revoked' ? result.departure : { ...result, mxid }
          if (membershipKey(request) !== membershipKey(received)) throw new MessagingError('REASON_INVALID_REQUEST')
          record(result, mxid, revision)
        },
      })
  } finally { session.refresh() }
}

export function MembersPanel({ session, room, mxid, spaceId, spaceMembers, binding, owner, spaceConnected, roomConnected, frozen, onDeparture }: {
  session: MessagingSession; room?: S3Room; mxid: string; spaceId?: string; spaceMembers?: readonly S3SpaceMember[]
  binding?: S3SpaceRoom; owner: boolean; spaceConnected: boolean; roomConnected: boolean; frozen: boolean; onDeparture: RecordDeparture
}) {
  const { bridge } = session
  const roomId = room?.room_id
  const joined = room?.membership === 'joined' && room.kind !== 'dm' && hasMembershipEvent(room)
  const members = useMessagingQuery(session, joined ? roomScope(room) : undefined,
    (current) => readRoomMembers(current, roomId!))
  const [invitee, setInvitee] = useState('')
  const heading = useRef<HTMLHeadingElement>(null)
  const action = useMessagingAction()
  const confirmation = useConfirmation(() => heading.current)
  const attached = room?.kind === 'space_room'
  const canManage = Boolean(roomConnected && !frozen && (!attached || owner))
  const canInvite = canManage && joined && room.permissions.can_invite
  const ownMembership = spaceMembers?.find((entry) => entry.mxid === mxid)
  const joinable = spaceMembers?.filter((entry) => entry.membership_id?.trim() && entry.mxid !== mxid &&
    !members.value?.items.some((member) => member.mxid === entry.mxid))
  const selectedMember = attached ? joinable?.find((member) => member.membership_id === invitee) : undefined
  const selected = attached ? selectedMember?.mxid : invitee.trim()

  function checkedRoom(selected: S3Room, items: readonly S3Room[]) {
    const latest = items.find((entry) => entry.room_id === selected.room_id)
    if (!latest || roomScope(latest) !== roomScope(selected) || latest.kind === 'dm' || latest.send.state === 'frozen') {
      throw new MessagingError('REASON_NOT_FOUND', '群成员资格已变更，请重新选择。')
    }
    return latest
  }

  async function assertRoom(selected: S3Room) {
    return checkedRoom(selected, (await readRooms(session, selected)).items)
  }

  function roomMemberAction(selected: S3Room, member: S3RoomMember, control: HTMLElement) {
    const removing = member.membership === 'joined'
    const label = removing ? '移出群聊' : '撤销群邀请'
    confirmation.set({ title: label, label: removing ? '确认移出群聊' : '确认撤销群邀请', control,
      description: removing ? `确定将 ${member.mxid} 移出群聊？` : `确定撤销发给 ${member.mxid} 的群邀请？`,
      async submit() {
        try {
          await assertRoom(selected)
          await readRoomMembers(session, selected.room_id)
          session.checkMembershipAction(selected, mxid, 'owner')
          const current = session.roomMembers.get(selected.room_id)?.find((item) => item.mxid === member.mxid)
          if (removing) {
            if (current?.membership !== 'joined' || !current.can_remove || current.join_event_id !== member.join_event_id) {
              throw new MessagingError('REASON_NOT_FOUND', '所选入群记录已变更，请重新选择成员。')
            }
            await session.call((input) => bridge.removeRoomMember({
              ...input, room_id: selected.room_id, mxid: member.mxid, join_event_id: member.join_event_id,
            }))
          } else {
            if (current?.membership !== 'invited' || !current.can_revoke_invite || current.invite_event_id !== member.invite_event_id) {
              throw new MessagingError('REASON_NOT_FOUND', '所选邀请已变更，请重新选择成员。')
            }
            await session.call((input) => bridge.revokeRoomInvite({
              ...input, room_id: selected.room_id, mxid: member.mxid, invite_event_id: member.invite_event_id,
            }))
          }
        } finally { session.refresh() }
      },
    })
  }

  function spaceMemberAction(id: string, member: S3SpaceMember, control: HTMLElement) {
    const leaving = member.mxid === mxid
    confirmation.set({
      title: leaving ? '退出空间' : '移出空间', label: leaving ? '确认退出空间' : '确认移出空间', control,
      description: leaving ? '退出后会撤销你的空间授权，并逐个退出关联群。' :
        `移出 ${member.mxid} 会撤销其空间授权，并逐个移出关联群。`,
      async submit() {
        await departSpace(session, mxid, { state: 'pending_commit', space_id: id, membership_id: member.membership_id,
          mxid: member.mxid }, onDeparture)
      },
    })
  }

  function unbind(selected: S3Room, entry: S3SpaceRoom, id: string, control: HTMLElement) {
    confirmation.set({ title: '解绑关联群', label: '确认解绑', control, description: `确定解绑「${selected.name || selected.room_id}」？`,
      async submit() {
        try {
          await assertRoom(selected)
          await session.bindings.read(id)
          await session.members.read(id)
          await readRoomMembers(session, selected.room_id)
          session.checkMembershipAction(selected, mxid, 'owner')
          const joined = session.roomMembers.get(selected.room_id)
          if (selected.binding_id !== entry.binding_id ||
            joined?.length !== 1 || joined[0].mxid !== mxid || joined[0].membership !== 'joined') {
            throw new MessagingError('REASON_FORBIDDEN')
          }
          await session.call((input) => bridge.unbindSpaceRoom({
            ...input, space_id: id, matrix_room_id: entry.matrix_room_id, binding_id: entry.binding_id,
          }))
        } finally { session.refresh() }
      },
    })
  }

  return <div className="s3-member-panel">
    {spaceId && <section aria-label="空间成员">
      <h3 tabIndex={-1} ref={!roomId ? heading : undefined}>空间成员</h3>
      {spaceMembers?.length ? <ul className="s3-list">{spaceMembers.map((member) => <li key={`${member.mxid}/${member.membership_id}`}>
        <span>{member.mxid} · {member.role === 'owner' ? '所有者' : '成员'}</span>
        {spaceConnected && owner && member.role === 'member' && member.membership_id?.trim() &&
          <Button onClick={(event) => spaceMemberAction(spaceId, member, event.currentTarget)}>移出空间</Button>}
      </li>)}</ul> : <p>{spaceMembers ? '暂无空间成员' : '正在读取空间成员…'}</p>}
      {spaceConnected && ownMembership?.role === 'member' &&
        <Button onClick={(event) => spaceMemberAction(spaceId, ownMembership, event.currentTarget)}>退出空间</Button>}
    </section>}
    {joined && <section aria-label="群成员">
      <h3 tabIndex={-1} ref={heading}>群成员</h3>
      {members.error && <p role="alert">{members.error} <Button onClick={members.refresh}>重试读取成员</Button></p>}
      {members.value?.items.length ? <ul className="s3-list">{members.value.items.map((member) => <li key={member.mxid}>
        <span>{member.mxid} · {member.membership === 'joined' ? '已入群' : '待接受邀请'}</span>
        {canManage && member.mxid !== mxid && hasMembershipEvent(member) &&
          (member.membership === 'joined' ? member.can_remove : member.can_revoke_invite) &&
          <Button onClick={(event) => roomMemberAction(room, member, event.currentTarget)}>
            {member.membership === 'joined' ? '移出群聊' : '撤销群邀请'}
          </Button>}
      </li>)}</ul> : members.value && <p>暂无群成员</p>}
      {canInvite && <form className="s3-form" aria-label="邀请群成员" onKeyDown={submitOnEnter} onSubmit={(event) => {
        event.preventDefault()
        if (!selected || selected === mxid) return
        void action.run(async () => {
          try {
            const space = ownMembership && selectedMember ? { owner: ownMembership, recipient: selectedMember } : undefined
            if (attached && !space) throw new MessagingError('REASON_FORBIDDEN')
            const invite = { inviter: mxid, invitee: selected, space }
            await readRooms(session, room, invite, (items) => {
              const current = checkedRoom(room, items)
              session.checkMembershipAction(room, mxid, 'owner', invite)
              const currentMembers = session.roomMembers.get(room.room_id)
              const self = currentMembers?.find((member) => member.mxid === mxid)
              if (!current.permissions.can_invite || self?.membership !== 'joined' || self.join_event_id !== room.join_event_id ||
                (attached && session.spaceAccess(room, mxid).membershipId !== ownMembership?.membership_id)) {
                throw new MessagingError('REASON_FORBIDDEN')
              }
              if (currentMembers?.some((member) => member.mxid === selected) ||
                (attached && !session.members.get(room.space_id)?.some((member) =>
                  member.mxid === selected && member.membership_id === selectedMember?.membership_id))) {
                throw new MessagingError('REASON_NOT_FOUND', '所选成员已变更，请重新选择。')
              }
              return session.call((input) => bridge.inviteToRoom({ ...input, room_id: room.room_id, mxid: selected }))
            })
          } finally { session.refresh() }
        }, () => setInvitee(''))
      }}>
        {attached ? <label>邀请账号 <select value={selectedMember?.membership_id ?? ''} onChange={(event) => setInvitee(event.target.value)}>
          <option value="">选择空间成员</option>
          {joinable?.map(({ mxid, membership_id }) => <option key={membership_id} value={membership_id}>{mxid}</option>)}
        </select></label> : <Field label="邀请账号" value={invitee} maxLength={255} autoComplete="off"
          onChange={(event) => setInvitee(event.target.value)} />}
        <Button type="submit" aria-disabled={action.busy} disabled={!selected}>邀请入群</Button>
        {action.error && <p role="alert" className="field-error">{action.error}</p>}
      </form>}
      {spaceId && attached && binding && !binding.frozen && owner && canManage && members.value?.items.length === 1 &&
        members.value.items[0].mxid === mxid && members.value.items[0].membership === 'joined' &&
        <Button onClick={(event) => unbind(room, binding, spaceId, event.currentTarget)}>解绑关联群</Button>}
    </section>}
    {confirmation.dialog}
  </div>
}

export function SpaceDepartures({ session, mxid, items, pending, connected, labels, error, refresh, onDeparture }: {
  session: MessagingSession; mxid: string; items: readonly S3SpaceDeparture[]; pending: readonly PendingDeparture[]; connected: boolean
  onDeparture: RecordDeparture
  labels: Map<string, string>; error?: string; refresh(): void
}) {
  const action = useMessagingAction()
  const outstanding = items.filter((departure) => departure.rooms.some((room) => room.status === 'pending'))
  if (!pending.length && !outstanding.length && !error) return null
  return <section className="s3-departures" aria-label="空间退群待办">
    {pending.map((entry) => <div key={JSON.stringify([entry.space_id, entry.membership_id])} className="s3-actions">
      <p role="status">退出待确认</p><span>{entry.mxid}</span>
      <Button disabled={!connected} aria-disabled={action.busy}
        onClick={() => void action.run(() => departSpace(session, mxid, entry, onDeparture, true))}>重新确认退出</Button>
    </div>)}
    {error && <p role="alert">暂时无法读取退群待办。 <Button onClick={refresh}>重试读取</Button></p>}
    {outstanding.length > 0 && <details>
      <summary>空间授权已撤，退群待处理</summary>
      <ul className="s3-list">{outstanding.map((departure) => <li key={departure.departure_id}>
        <p>{departure.mxid}</p>
        <ul className="s3-list">{departure.rooms.map((room) => <li key={`${room.matrix_room_id}/${room.binding_id}`}>
          <span>{labels.get(room.matrix_room_id) || room.matrix_room_id} · {room.status === 'pending' ? '退群待处理' : '退群已确认'}</span>
          {room.status === 'pending' && <Button disabled={!connected} aria-disabled={action.busy} onClick={() => {
            void action.run(async () => {
              try {
                const { value: receipt, revision } = await session.read((input) => session.bridge.confirmSpaceDeparture({
                  ...input, space_id: departure.space_id, departure_id: departure.departure_id,
                  matrix_room_id: room.matrix_room_id, membership_id: departure.membership_id, binding_id: room.binding_id,
                }), { acceptLate: (response) => response.ok })
                if (membershipKey(receipt) !== membershipKey(departure) || receipt.departure_id !== departure.departure_id ||
                  !receipt.rooms.some((item) => bindingKey(item) === bindingKey(room) && item.status === 'confirmed')) {
                  throw new MessagingError('REASON_INVALID_REQUEST')
                }
                onDeparture({ state: 'revoked', departure: receipt }, departure.mxid, revision)
              } finally { session.refresh() }
            })
          }}>重试退群</Button>}
        </li>)}</ul>
      </li>)}</ul>
    </details>}
    {action.error && <p role="alert" className="field-error">{action.error}</p>}
  </section>
}
