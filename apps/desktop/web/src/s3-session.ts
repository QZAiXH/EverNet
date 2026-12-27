import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { S3Bridge } from '@evernet/shared-ts'
import type { AccessList, MessagingSession, RoomIndex } from './s3-session-runtime'
import { bindSession, MessagingError, messagingError, readRooms, Superseded } from './s3-session-runtime'

export type { PendingDeparture, RoomInvite } from './s3-session-state'
export { actionIdentity, bindingKey, hasMembershipEvent, membershipKey, roomScope, sendBlock } from './s3-session-state'
export type { MessagingSession, PendingOperation, UnconfirmedOperation } from './s3-session-runtime'
export {
  isPrivateResource, MessagingError, messagingError, randomUUID, readMessagingPages, readRoomMembers, readRooms, s3PageSize,
} from './s3-session-runtime'

export function useMessagingSession(bridge: S3Bridge | undefined, generation: number | undefined, online: boolean,
  isVerifiedSession: () => boolean, canQueue: (online: boolean) => boolean) {
  const [invalidated, setInvalidated] = useState<number>()
  const [rooms, setRooms] = useState<RoomIndex>()
  const [, update] = useState(0)
  const stale = generation !== undefined && invalidated === generation
  const session = useMemo(() => bridge && generation !== undefined && !stale ?
    bindSession(bridge, generation, isVerifiedSession, canQueue, () => setInvalidated(generation), setRooms, () => update((version) => version + 1)) :
    undefined, [bridge, generation, stale])
  useLayoutEffect(() => {
    session?.enter()
    return () => session?.exit()
  }, [session])
  useLayoutEffect(() => { session?.setOnline(online) }, [session, online])
  const query = useMessagingQuery(session, 'rooms', (current) => readRooms(current, 'refresh'),
    { retainOnError: true, readOnceOffline: true })
  return { session, stale, roomIndex: { ...query, value: query.value && rooms } }
}

export function useAccessList<Item>(session: MessagingSession | undefined, key: string | undefined,
  list: AccessList<Item> | undefined, observe?: (items: readonly Item[], revision: number) => void) {
  const query = useMessagingQuery(session, key, async () => {
    await list!.read(key!, observe)
    return true
  }, { spaceList: true })
  return { ...query, value: query.value && key !== undefined ? list?.get(key) : undefined }
}

export function useMessagingQuery<Value>(session: MessagingSession | undefined, key: string | undefined,
  load: (session: MessagingSession, progress: () => void) => Promise<Value>,
  { interval = 2000, retainOnError = false, retainOnUnavailable = false, local = false, readOnceOffline = false,
    paused = false, pages = 1, refreshKey, spaceList = false, sanitize }: {
    interval?: number; retainOnError?: boolean; retainOnUnavailable?: boolean; local?: boolean; readOnceOffline?: boolean
    paused?: boolean; pages?: number; refreshKey?: string; spaceList?: boolean; sanitize?: (value: Value) => Value
  } = {}) {
  const [result, setResult] = useState<{
    session: MessagingSession; key: string; value?: Value; error?: string; unavailable?: boolean; rechecking?: boolean
  }>()
  const loadRef = useRef(load)
  const refreshRef = useRef<() => void>(undefined)
  useLayoutEffect(() => { loadRef.current = load }, [load])
  useLayoutEffect(() => { setResult(undefined) }, [session, key])
  useEffect(() => {
    if (!session || key === undefined || paused) return
    let active = true
    let order = 0
    let busy = false
    const refresh = async (force = false) => {
      if (!active || (busy && !force) || session.rooms.coalesceRefresh(key, spaceList, busy, force)) return
      busy = true
      const request = ++order
      try {
        const value = await loadRef.current(session, () => {
          if (!active || request !== order) throw new Superseded()
        })
        if (active && request === order) setResult({ session, key, value })
      } catch (error) {
        if (active && request === order && !(error instanceof Superseded)) {
          const unavailable = error instanceof MessagingError && error.reason === 'REASON_UNAVAILABLE'
          setResult((previous) => ({ session, key, error: messagingError(error), rechecking: previous?.rechecking,
            unavailable: unavailable && (!previous?.error || previous.unavailable),
            value: (retainOnError || (retainOnUnavailable && unavailable)) && previous?.session === session &&
              previous.key === key ? previous.value : undefined }))
        }
      } finally {
        if (request === order) busy = false
      }
    }
    const requestRefresh = () => { void refresh(true) }
    refreshRef.current = requestRefresh
    const unsubscribe = session.subscribe((reconnected) => {
      if (!local && !session.online) return
      if (reconnected && !local) setResult((previous) => previous && { ...previous, rechecking: true })
      requestRefresh()
    })
    const timer = interval ? setInterval(() => { if (local || session.online) void refresh() }, interval) : undefined
    if (local || session.online || readOnceOffline) void refresh()
    return () => {
      active = false
      refreshRef.current = undefined
      unsubscribe()
      clearInterval(timer)
    }
  }, [session, key, interval, retainOnError, retainOnUnavailable, local, readOnceOffline, paused, pages, refreshKey, spaceList])
  const refresh = useCallback(() => refreshRef.current?.(), [])
  const current = result?.session === session && result?.key === key ? result : undefined
  const value = current?.value !== undefined && sanitize ? sanitize(current.value) : current?.value
  useLayoutEffect(() => {
    if (current && value !== current.value) setResult((previous) => previous === current ? { ...current, value } : previous)
  }, [current, value])
  return { value, error: current?.error, unavailable: current?.unavailable, rechecking: current?.rechecking, refresh }
}
