// Entry point for the Linux MyGo integration test.
import { createRoot } from 'react-dom/client'
import { AttachmentCard } from './src/s4-attachments'
import { desktopBridge as bridge, onPreviewRevoked } from './src/bridge'

let stage = 'session'
const report = status => { new Image().src = '/result/' + status }
const waitFor = async predicate => {
  const deadline = performance.now() + 2000
  while (!predicate()) {
    if (performance.now() > deadline) throw Error(stage)
    await new Promise(resolve => setTimeout(resolve, 10))
  }
}
async function exercise() {
  const {sessionGeneration: session_generation} = await bridge.getSnapshot()
  const room_id = '!room:test'
  async function action(name, input) {
    stage = name
    const reply = await bridge[name]({session_generation, ...input})
    if (!reply.ok) throw Error(name)
    return reply.value
  }
  for (const [operation_id, media_kind] of Object.entries({
    photo:'image', text:'file', voice:'audio', music:'file', large:'file'
  })) {
    const {selection_token} = await action('chooseS4File', {media_kind})
    await action('sendChatAttachment', {media_kind, room_id, selection_token, operation_id})
  }
  const {items} = await action('listAttachmentCards', {room_id})
  const [photo, file, voice, music, large] = items
  const source = ({resource_ref, source_id}) => ({resource_ref, source_id})
  const events = []
  onPreviewRevoked(event => events.push(event))
  async function revoked(card, token) {
    await waitFor(() => events.some(event => event.session_generation === session_generation &&
      event.source_id === card.source_id && event.token === token && Object.keys(event).length === 3))
  }
  const session = {generation:session_generation, bridge, revokedSources:new Set()}
  const root = createRoot(document.body.appendChild(document.createElement('main')))
  async function show(card) {
    root.render(<AttachmentCard key={card.source_id} card={card} session={session} roomId={room_id}/>)
    await waitFor(() => document.querySelector('strong')?.textContent === card.filename)
    return document.querySelectorAll('.attachment-card button')
  }
  async function audit(name) {
    stage = 'audit-' + name
    if (!(await fetch('/audit/' + name)).ok) throw Error(stage)
  }
  stage = 'thumbnail'
  const buttons = await show(photo)
  await waitFor(() => document.querySelector('img')?.naturalWidth > 0)
  buttons[0].click()
  stage = 'photo'
  const image = () => document.querySelector('.attachment-preview img')
  await waitFor(() => image()?.naturalWidth === 12)
  const url = image().src
  if (!url.startsWith('mygo://localhost/__evernet_preview/')) throw Error(stage)
  await audit('image')
  const pending = await action('openFilePreview',source(photo))
  await action('revokeChatAttachment',{...source(photo),room_id,event_id:photo.event_id})
  stage = 'photo-revocation'
  await revoked(photo, url.split('/').pop())
  await revoked(photo, pending.token)
  await waitFor(() => !image())
  if ((await fetch(pending.url)).ok) throw Error(stage)

  for (const card of [file, large]) {
    stage = 'save-only'
    if ((await show(card)).length !== 1 || (await bridge.openFilePreview({session_generation,...source(card)})).ok) throw Error(stage)
    if ((await action('saveS4File',source(card))).status !== 'saved') throw Error(stage)
  }

  const released = new Set()
  const release = URL.revokeObjectURL.bind(URL)
  URL.revokeObjectURL = url => { released.add(url); release(url) }
  const originalOpen = bridge.openFilePreview
  let preview
  bridge.openFilePreview = async input => {
    const reply = await originalOpen(input)
    preview = reply.value
    return reply
  }
  const extra = await action('openFilePreview',source(music))
  await action('closeFilePreview',{token:extra.token})
  stage = 'explicit-close'
  await revoked(music,extra.token)
  for (const card of [voice, music]) {
    stage = 'playing-' + card.media_kind
    const buttons = await show(card)
    buttons[0].click()
    await waitFor(() => document.querySelector('audio')?.currentTime > 0)
    const player = document.querySelector('audio')
    const blob = player.src
    if (!blob.startsWith('blob:')) throw Error(stage)
    await audit(card.media_kind)
    if (player.paused || player.ended) throw Error(stage)
    if (card === voice) {
      await action('revokeChatAttachment',{...source(card),room_id,event_id:card.event_id})
    } else {
      const {selection_token} = await action('chooseS4File',{media_kind:'image'})
      stage = 'logout'
      await bridge.signOut()
      const stale = await bridge.sendChatAttachment({session_generation,selection_token,room_id,media_kind:'image',operation_id:'late'})
      if (stale.reason !== 'stale_session') throw Error(stage)
    }
    stage = 'stop-' + card.media_kind
    await revoked(card,preview.token)
    await waitFor(() => player.paused && !player.hasAttribute('src') && released.has(blob) &&
      !document.querySelector('.attachment-preview'))
    if ((await fetch(preview.url)).ok) throw Error(stage)
  }
}
exercise().then(()=>report('ok'),()=>report(stage))
