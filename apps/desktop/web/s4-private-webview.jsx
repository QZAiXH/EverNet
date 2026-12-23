// Linux MyGo integration driver. Only the visitor uses the production UI.
import { createRoot } from 'react-dom/client'
import { desktopBridge as bridge } from './src/bridge'
import { useMessagingSession } from './src/s3-session'
import { PrivateFiles } from './src/s4-files'

let stage = 'session'
const report = status => { new Image().src = '/result/' + encodeURIComponent(status) }
const button = label => Array.from(document.querySelectorAll('button')).find(b => b.textContent === label)
async function waitFor(name, predicate) {
  stage = name
  const deadline = performance.now() + 10000
  while (!predicate()) {
    if (performance.now() > deadline) throw Error(stage)
    await new Promise(resolve => setTimeout(resolve, 20))
  }
}

function Visitor({ generation, deviceRef }) {
  const { session } = useMessagingSession(bridge, generation, true, () => true, () => true)
  return session && <PrivateFiles session={session} deviceRef={deviceRef} />
}

async function exercise() {
  const {sessionGeneration: session_generation} = await bridge.getSnapshot()
  const registration = await bridge.getS2Registration()
  if (registration.value?.deviceRef !== 'A') throw Error(stage)
  async function peer(service, method, input) {
    stage = service + '.' + method
    return window.mygo.call(stage, {session_generation, ...input})
  }
  async function callPublisher(method, input) {
    const reply = await peer('Publisher', method, input)
    if (!reply.ok) {
      stage += '-' + reply.reason
      throw Error(stage)
    }
    return reply.value
  }
  const {selection_token} = await callPublisher('ChooseS4File', {media_kind: 'file'})
  const resource_ref = 'priv:' + crypto.randomUUID()
  const target = {kind: 'direct_file', visitor_device_ref: 'A'}
  const publication = {resource_ref, target, selection_token}
  const card = await callPublisher('PublishPrivateFile', publication)
  if (card.resource_ref !== resource_ref || card.target.visitor_device_ref !== 'A') throw Error(stage)
  if ((await peer('Publisher', 'PublishPrivateFile', publication)).ok) throw Error(stage)
  const [published] = (await callPublisher('ListDirectFiles', {})).items
  if (published?.source_id !== card.source_id || published.origin_device_ref !== 'publisher') throw Error(stage)
  const source = {resource_ref, source_id: card.source_id}
  if ((await callPublisher('ListSpaceFiles', {space_id: 'space'})).items.length) throw Error(stage)

  const root = createRoot(document.body.appendChild(document.createElement('main')))
  root.render(<Visitor generation={session_generation} deviceRef={registration.value.deviceRef} />)
  await waitFor('verified-list', () => document.body.textContent.includes('发布者已核验') && button('申请访问'))
  button('申请访问').click()
  await waitFor('request', () => document.body.textContent.includes('待审批'))
  const [pending] = (await callPublisher('ListFileGrants', {resource_ref})).items
  if (pending.visitor_device_ref !== 'A' || pending.status !== 'pending') throw Error(stage)
  const grant_id = pending.grant_id
  const hard_exp = Math.floor(Date.now() / 1000) + 3600
  const approval = {grant_id, visitor_device_ref: 'A', hard_exp}
  if ((await peer('Publisher', 'ApproveFileGrant', {...approval, visitor_device_ref: 'B'})).ok) throw Error(stage)
  const approved = await callPublisher('ApproveFileGrant', approval)
  if (approved.hard_exp !== hard_exp || approved.status !== 'approved') throw Error(stage)
  if ((await peer('Publisher', 'ApproveFileGrant', {...approval, hard_exp: hard_exp + 60})).ok) throw Error(stage)
  const denied = await peer('Sibling', 'RequestFileGrant', source)
  if (denied.reason !== 'REASON_FORBIDDEN') throw Error(stage)
  for (const method of ['OpenFilePreview', 'SaveS4File']) {
    if ((await peer('Sibling', method, source)).ok) throw Error(stage)
  }
  button('刷新').click()
  await waitFor('approval', () => button('另存为') && button('预览'))
  const grants = await bridge.listFileGrants({session_generation, resource_ref})
  if (grants.value.items[0].hard_exp !== hard_exp) throw Error(stage)
  button('另存为').click()
  await waitFor('save', () => document.body.textContent.includes('已保存'))
  button('预览').click()
  const image = () => document.querySelector('.attachment-preview img')
  await waitFor('private-preview', () => image()?.naturalWidth === 12)
  const url = image().src
  if (!url.startsWith('mygo://localhost/__evernet_preview/')) throw Error(stage)
  await callPublisher('RevokeFileGrant', {grant_id})
  await waitFor('revocation', () => !image() && document.body.textContent.includes('访问已撤销，此来源不可恢复'))
  if (button('预览') || button('另存为') || (await fetch(url)).ok) throw Error(stage)
  if ((await bridge.openFilePreview({session_generation, ...source})).ok) throw Error(stage)
  root.unmount()

  await callPublisher('RevokeFileSource', source)
  if ((await peer('Publisher', 'CreateFileSource', {resource_ref, target: {...target, visitor_device_ref: 'B'}})).ok) throw Error(stage)
  const next = await callPublisher('CreateFileSource', {resource_ref, target})
  if (next.source_id === source.source_id || next.resource_ref !== resource_ref) throw Error(stage)
  // Keep the second source and its approval live until after logout.
  stage = 'second-source'
  const listing = await bridge.listDirectFiles({session_generation})
  if (listing.value.items[0].source_id !== next.source_id) throw Error(stage)
  const second = {session_generation, resource_ref, source_id: next.source_id}
  const request = await bridge.requestFileGrant(second)
  const grantsForOwner = await callPublisher('ListFileGrants', {resource_ref})
  const secondGrant = grantsForOwner.items.find(g => g.grant_id === request.value.grant_id)
  await callPublisher('ApproveFileGrant', {...approval, grant_id: secondGrant.grant_id})
  stage = 'logout-preview'
  const refreshed = await bridge.listFileGrants({session_generation, resource_ref})
  if (!refreshed.value.items.some(g => g.grant_id === secondGrant.grant_id && g.status === 'approved')) throw Error(stage)
  const preview = await bridge.openFilePreview(second)
  const liveURL = preview.value.url
  const response = await fetch(liveURL)
  if (!response.ok || (await response.arrayBuffer()).byteLength !== next.plaintext_size) throw Error(stage)
  stage = 'logout'
  const choice = await bridge.chooseS4File({session_generation, media_kind: 'file'})
  await bridge.signOut()
  if ((await fetch(liveURL)).status !== 404) throw Error(stage)
  const stale = await bridge.publishPrivateFile({session_generation, ...publication, selection_token: choice.value.selection_token})
  if (stale.reason !== 'stale_session' || stale.value) throw Error(stage)
  await callPublisher('ClosePrivateFile', {resource_ref})
}
exercise().then(() => report('ok'), () => report(stage))
