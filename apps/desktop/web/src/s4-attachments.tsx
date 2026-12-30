import { VoiceRecorder, type ComposerProps } from './s4-voice'
import { useConfirmation, useMessagingAction } from './s3-controls'
import { useLayoutEffect, useRef, useState } from 'react'
import { s4PreviewBaseURL } from '@evernet/shared-ts'
import { onPreviewRevoked } from './bridge'
import { Button, Dialog } from './ui'
import type { S3MatrixEventId, S3TimelineItem, S4AttachmentCard, S4Bridge, S4MediaKind, S4Result, S4SourceRef } from '@evernet/shared-ts'
import { isPrivateResource, s3PageSize, useMessagingQuery, type MessagingSession } from './s3-session'

export function useAttachments(session: MessagingSession, room_id: string, version: number,
  items: readonly S3TimelineItem[], disabled: boolean) {
  const bridge: Partial<S4Bridge> = session.bridge
  const ids = items.filter((item) => item.kind === 'message' && item.text === '[附件]').map((item) => item.event_id)
  const visible = new Set(ids)
  const key = bridge.listAttachmentCards && ids.length && !disabled ? JSON.stringify([room_id, version]) : undefined
  const query = useMessagingQuery(session, key, async (current, progress) => {
    const cards = new Map<S3MatrixEventId, S4AttachmentCard>()
    const seen = new Set<string>()
    let cursor: string | null = null
    do {
      const result = await bridge.listAttachmentCards!({ ...s3PageSize, room_id, session_generation: current.generation,
        ...(cursor ? { cursor } : {}) })
      progress()
      if (!result.ok) throw new Error()
      for (const card of result.value.items) {
        if (card.access === 'revoked') current.revokeSource(card.source_id)
        if (visible.has(card.event_id)) cards.set(card.event_id, card)
      }
      cursor = result.value.next_cursor
      if (!cursor || cards.size === visible.size) break
      if (seen.has(cursor)) throw new Error()
      seen.add(cursor)
    } while (true)
    return { cards, resolved: visible }
  }, { refreshKey: JSON.stringify(ids) })
  return { ...query, session, roomId: room_id, bridge: bridge.listAttachmentCards ? bridge : undefined,
    unresolved: (eventId: S3MatrixEventId) => Boolean(bridge.listAttachmentCards && visible.has(eventId) && !query.value?.resolved.has(eventId)),
    cards: new Map(query.value && [...query.value.cards].filter(([id]) => visible.has(id))) }
}

export function closeSource(session: MessagingSession, source: S4SourceRef) {
  if (isPrivateResource(source.resource_ref)) session.closeFileVersion(source.resource_ref)
  else session.revokeSource(source.source_id)
}

export function sourceResult<T>(session: MessagingSession, source: S4SourceRef, result: S4Result<T>): T {
  if (result.ok) return result.value
  if (result.reason === 'REASON_FILE_CLOSED') closeSource(session, source)
  throw new Error()
}

const labels = { image: '图片', audio: '语音', file: '文件' }

export const previewLimit = 30 << 20
export const audioTypes = new Set(['audio/wav', 'audio/wave', 'audio/mpeg'])

type CardProps = { card: S4AttachmentCard; session: MessagingSession }

export function AttachmentCard({ card, session, roomId, own, blocked }: CardProps & {
  roomId: string; own: boolean; blocked: boolean
}) {
  const bridge = session.bridge as S4Bridge
  const source = { session_generation: session.generation, resource_ref: card.resource_ref, source_id: card.source_id }
  const save = useMessagingAction()
  const [saved, setSaved] = useState(false)
  const status = useRef<HTMLParagraphElement>(null)
  const confirmation = useConfirmation(() => status.current)
  async function saveAs() {
    setSaved(false)
    const result = sourceResult(session, card, await bridge.saveS4File(source))
    setSaved(result.status === 'saved')
  }
  function revoke(control: HTMLElement) {
    confirmation.set({ control, title: '撤回附件', description: `确定撤回「${card.filename}」？`, label: '确认撤回',
      invalidated: () => session.revokedSources.has(card.source_id),
      async submit() {
        const result = await bridge.revokeChatAttachment({ ...source, room_id: roomId, event_id: card.event_id })
        if (!result.ok && result.reason !== 'REASON_FILE_CLOSED') throw new Error()
        session.revokeSource(card.source_id)
        session.refresh()
      },
    })
  }
  const [open, setOpen] = useState(false)
  if (card.access === 'revoked' || session.revokedSources.has(card.source_id)) return <p ref={status} role="status" tabIndex={-1}>附件已撤回</p>
  const image = card.media_kind === 'image'
  const previewable = image || audioTypes.has(card.mime_type)
  const oversized = card.plaintext_size > previewLimit
  const seconds = Math.floor((card.duration_ms ?? 0) / 1000)
  return <section className="attachment-card" aria-label={labels[card.media_kind]}>
    {card.thumbnail_base64 && <Thumbnail data={card.thumbnail_base64} />}
    <strong>{card.filename}</strong>
    <span>{labels[card.media_kind]} · {card.plaintext_size.toLocaleString()} B
      {card.media_kind === 'audio' && ` · ${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`}</span>
    <div className="s3-actions">
      {previewable && !oversized && <Button onClick={() => setOpen(true)}>
        {image ? '查看原图' : '播放音频'}
      </Button>}
      <Button disabled={save.busy} onClick={() => void save.run(saveAs)}>另存为</Button>
      {own && <Button variant="ghost" disabled={blocked} onClick={(event) => revoke(event.currentTarget)}>撤回附件</Button>}
    </div>
    {previewable && oversized && <p>超过 30 MiB，请另存为{image ? '查看' : '播放'}</p>}
    {saved && <p role="status">已保存</p>}
    {save.error && <p role="alert" className="field-error">另存失败，请重试。</p>}
    {confirmation.dialog}
    {open && previewable && !oversized && <Preview card={card} session={session} close={() => setOpen(false)} />}
  </section>
}

function Thumbnail({ data }: { data: string }) {
  const [url, setURL] = useState<string>()
  useLayoutEffect(() => {
    setURL(undefined)
    if (data.length > 32768 || !/^[A-Za-z0-9+/_-]+={0,2}$/.test(data)) return
    try {
      const bytes = atob(data.replaceAll('-', '+').replaceAll('_', '/'))
      const blob = new Blob([Uint8Array.from(bytes, (char) => char.charCodeAt(0))])
      const src = URL.createObjectURL(blob)
      setURL(src)
      return () => URL.revokeObjectURL(src)
    } catch {
      // A malformed or unavailable thumbnail still has usable file metadata.
    }
  }, [data])
  return url ? <img src={url} alt="图片缩略图" onError={() => setURL(undefined)} /> : null
}

async function fetchAudio(url: string, signal: AbortSignal) {
  const response = await fetch(url, { signal, redirect: 'error', cache: 'no-store' })
  const type = response.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase()
  if (!response.ok || !response.body || !type || !audioTypes.has(type) ||
    Number(response.headers.get('Content-Length')) > previewLimit) throw new Error()

  const reader = response.body.getReader()
  const chunks: BlobPart[] = []
  let size = 0
  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    size += value.byteLength
    if (size > previewLimit) throw new Error()
    chunks.push(value)
  }
  if (!size) throw new Error()
  return new Blob(chunks, { type })
}

export function Preview({ card, session, close, onError }: {
  card: Pick<S4AttachmentCard, 'filename' | 'source_id' | 'media_kind'> & { resource_ref: S4SourceRef['resource_ref'] }
  session: MessagingSession; close(): void; onError?(result: Extract<S4Result<never>, { ok: false }>): string
}) {
  const [url, setURL] = useState<string>()
  const [failed, setFailed] = useState('')
  const audio = useRef<HTMLAudioElement>(null)
  const { resource_ref, source_id, media_kind } = card
  useLayoutEffect(() => {
    const bridge = session.bridge as S4Bridge
    const controller = new AbortController()
    const { signal } = controller
    let blobURL: string | undefined
    let token: string | undefined
    async function release(value: string) {
      try {
        const result = await bridge.closeFilePreview({ session_generation: session.generation, token: value })
        sourceResult(session, card, result)
      } catch {
        // Native errors may contain the preview URL.
        console.warn('附件预览关闭未确认。')
      }
    }
    function stop() {
      if (signal.aborted) return
      controller.abort()
      const player = audio.current
      if (player) {
        player.pause()
        player.removeAttribute('src')
        player.load()
      }
      if (blobURL) URL.revokeObjectURL(blobURL)
      if (token) void release(token)
    }
    async function open() {
      const result = await bridge.openFilePreview({ session_generation: session.generation, resource_ref, source_id })
      if (!result.ok && onError && !signal.aborted) {
        setFailed(onError(result))
        return
      }
      const preview = sourceResult(session, card, result)
      if (signal.aborted) {
        void release(preview.token)
        return
      }
      token = preview.token
      if (preview.session_generation !== session.generation || !/^[A-Za-z0-9_-]+$/.test(token) ||
        preview.url !== s4PreviewBaseURL + token) throw new Error()
      // WebView2 122 includes //localhost in the custom scheme's pathname.
      const resourceURL = location.origin === 'http://mygo.localhost'
        ? preview.url.replace('mygo://localhost', location.origin)
        : preview.url
      if (media_kind === 'image') {
        if (!preview.mime_type.startsWith('image/')) throw new Error()
        setURL(resourceURL)
        return
      }
      if (!audioTypes.has(preview.mime_type)) throw new Error()
      const blob = await fetchAudio(resourceURL, signal)
      if (signal.aborted) return
      blobURL = URL.createObjectURL(blob)
      setURL(blobURL)
    }
    const unsubscribe = onPreviewRevoked((event) => {
      if (event.session_generation === session.generation && (event.token || event.source_id) &&
        event.token !== token && event.source_id !== source_id) return
      stop()
      close()
    })
    void open().catch(() => {
      if (signal.aborted) return
      stop()
      setFailed('预览失败，请重试。')
    })
    return () => {
      unsubscribe?.()
      stop()
    }
  }, [session, source_id, resource_ref, media_kind])
  return <Dialog title={card.filename} className="attachment-preview" onClose={close}>
    {failed ? <p className="field-error" role="alert">{failed}</p> :
      !url ? <p role="status">正在打开附件…</p> :
      media_kind === 'image' ? <img src={url} alt={card.filename} /> :
        <audio ref={audio} src={url} controls autoPlay aria-label={card.filename} />}
  </Dialog>
}

export function AttachmentComposer(props: ComposerProps) {
  const { session, roomId, operationId, canSend, disabled } = props
  const action = useMessagingAction()
  const enabled = useRef(false)
  useLayoutEffect(() => {
    enabled.current = !disabled
    return () => { enabled.current = false }
  }, [disabled])

  async function send(media_kind: S4MediaKind) {
    if (!enabled.current || !canSend()) return
    const bridge = session.bridge as S4Bridge
    const input = { session_generation: session.generation, media_kind }
    const selection = await bridge.chooseS4File(input)
    if (!selection.ok) throw new Error()
    if (!selection.value || !enabled.current || !canSend()) return
    const result = await bridge.sendChatAttachment({ ...input, room_id: roomId, operation_id: operationId(),
      selection_token: selection.value.selection_token })
    session.refresh()
    if (!result.ok || result.value.state === 'failed') throw new Error()
  }

  return <div className="s3-actions attachment-actions">
    {(['image', 'file'] as const).map((kind) =>
      <Button key={kind} variant="ghost" disabled={disabled || action.busy}
        onClick={() => void action.run(() => send(kind))}>发送{labels[kind]}</Button>)}
    <VoiceRecorder {...props} />
    {action.error && <p role="alert" className="field-error">附件发送失败，请重试。</p>}
  </div>
}
