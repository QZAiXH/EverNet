// Entry point for the Linux MyGo integration test.
import { createRoot } from 'react-dom/client'
import { AttachmentCard, AttachmentComposer } from './src/s4-attachments'
import { desktopBridge as bridge, onPreviewRevoked } from './src/bridge'

let stage = 'session'
const report = status => { new Image().src = '/result/' + status }
const waitFor = async (predicate, timeout = 2000) => {
  const deadline = performance.now() + timeout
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
  stage = 'synthetic-stream'
  const session = {generation:session_generation, bridge, revokedSources:new Set(), refresh() {}}
  const composer = document.body.appendChild(document.createElement('aside'))
  const control = text => Array.from(composer.querySelectorAll('button')).find(b => b.textContent === text)
  const context = new AudioContext()
  const tone = context.createConstantSource()
  tone.offset.value = 0.375
  tone.start()
  await context.resume()
  let track
  Object.defineProperty(navigator, 'mediaDevices', {value: {
    async getUserMedia() {
      const output = context.createMediaStreamDestination()
      tone.connect(output)
      track = output.stream.getAudioTracks()[0]
      return output.stream
    }
  }})
  let number = 0
  createRoot(composer).render(<AttachmentComposer session={session} roomId={room_id}
    operationId={() => 'voice' + ++number} canSend={() => true} />)
  async function record() {
    stage = 'recording'
    await waitFor(() => control('语音'))
    control('语音').click()
    await waitFor(() => composer.textContent.includes('0:01 / 1:00'), 5000)
    await audit('recording')
  }
  async function stopped(name) {
    stage = name
    await waitFor(() => track.readyState === 'ended' && control('语音'), 63000)
    if (composer.querySelector('[role=alert]')) throw Error(stage)
    await audit(name)
  }
  await record()
  control('取消录音').click()
  await stopped('cancel')
  await record()
  control('停止并发送').click()
  await stopped('manual')
  await record()
  await stopped('automatic')
  for (const [operation_id, media_kind] of Object.entries({
    photo:'image', text:'file', music:'file', large:'file'
  })) {
    const {selection_token} = await action('chooseS4File', {media_kind})
    await action('sendChatAttachment', {media_kind, room_id, selection_token, operation_id})
  }
  const {items} = await action('listAttachmentCards', {room_id})
  stage = 'recording-cards'
  const [manual, voice, photo, file, music, large] = items
  if (items.length !== 6 || manual.duration_ms < 1000 || manual.duration_ms > 5000 ||
      voice.media_kind !== 'audio' || voice.duration_ms < 57000 || voice.duration_ms > 60000) throw Error(stage)
  const source = ({resource_ref, source_id}) => ({resource_ref, source_id})
  const events = []
  onPreviewRevoked(event => events.push(event))
  async function revoked(card, token) {
    await waitFor(() => events.some(event => event.session_generation === session_generation &&
      event.source_id === card.source_id && event.token === token && Object.keys(event).length === 3))
  }
  const clip = await action('openFilePreview',source(manual))
  stage = 'verify-wave'
  const wave = new DataView(await (await fetch(clip.url)).arrayBuffer())
  if (wave.getUint16(22,true) !== 1 || wave.getUint32(24,true) !== 16000 ||
      wave.getUint16(34,true) !== 16 || wave.getUint32(40,true) !== wave.byteLength - 44 ||
      !new Int16Array(wave.buffer,44).includes(12288)) throw Error(stage)
  await action('closeFilePreview',{token:clip.token})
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
      await record()
      stage = 'logout'
      await bridge.signOut()
      await waitFor(() => track.readyState === 'ended')
      await audit('logout')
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
