// Linux MyGo integration driver. Only the visitor uses the production UI.
import { createRoot } from 'react-dom/client'
import { desktopBridge as bridge } from './src/bridge'
import { useMessagingSession } from './src/s3-session'
import { TransferSettings } from './src/s4-transfer-settings'
import { useTransfers } from './src/workspace-popovers'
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

function useVisitorSession(generation) {
  return useMessagingSession(bridge, generation, true, () => true, () => true).session
}

function checkedValue(reply) {
  if (!reply.ok) {
    stage += '-' + reply.reason
    throw Error(stage)
  }
  return reply.value
}

function Visitor({ generation, deviceRef }) {
  const session = useVisitorSession(generation)
  return session && <PrivateFiles session={session} deviceRef={deviceRef} />
}

function Settings({ generation }) {
  const session = useVisitorSession(generation)
  const transfers = useTransfers(session)
  return transfers && <>
    <TransferSettings transfers={transfers} />
    <output id="task-count">{transfers.latest?.tasks.length}</output>
  </>
}

async function exerciseTransfers(root, session_generation, callPublisher) {
  stage = 'publisher-cache'
  const kept = await callPublisher('ClearS4TransferCache', {})
  if (kept.cleared !== 0 || kept.skipped !== 1) throw Error(stage)
  stage = 'verify-task'
  const before = await bridge.getS4TransferSnapshot({session_generation})
  const [task] = checkedValue(before).tasks
  if (task?.status !== 'completed') throw Error(stage)
  checkedValue(await bridge.setFileTaskAction({
    session_generation, task_id: task.task_id, action: 'verify',
  }))

  root.render(<Settings generation={session_generation} />)
  const count = () => document.getElementById('task-count')?.textContent
  await waitFor('transfer-settings', () => count() === '1' && button('保存传输设置'))
  const setInput = (name, value) => {
    const input = document.querySelector('input[name="' + name + '"]')
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, value)
    input.dispatchEvent(new Event('input', { bubbles: true }))
  }
  setInput('transferRateKiB', '256')
  setInput('cacheQuotaGiB', '1')
  for (const label of ['自愿贡献做种', '使用电池时暂停贡献', '计费网络下暂停贡献和后台大文件下载', '手动标记当前网络为计费网络']) {
    const control = Array.from(document.querySelectorAll('label')).find(node => node.textContent === label)
    const toggle = document.getElementById(control.htmlFor)
    const previous = toggle.getAttribute('aria-checked')
    toggle.click()
    await waitFor(label, () => toggle.getAttribute('aria-checked') !== previous)
  }
  button('保存传输设置').click()
  await waitFor('policy-save', () => document.body.textContent.includes('传输设置已保存'))
  function checkPolicy({policy}) {
    if (!policy.contribute || !policy.allow_on_battery || !policy.allow_metered_network ||
        !policy.manual_metered_network || policy.rate_limit_bytes_per_second !== 262144 ||
        policy.cache_quota_bytes !== 1073741824) throw Error(stage)
  }
  stage = 'policy-snapshot'
  checkPolicy(checkedValue(await bridge.getS4TransferSnapshot({session_generation})))
  button('清理密文缓存').click()
  await waitFor('clear-confirmation', () => button('确认清理'))
  button('确认清理').click()
  await waitFor('clear-result', () => document.body.textContent.includes('已清理 1 项，跳过 0 项') && count() === '0')
  root.render(null)
  await waitFor('settings-unmount', () => !button('保存传输设置'))
  stage = 'transfer-restart'
  const next = await window.mygo.call('SessionFixture.Restart')
  if (!next || next === session_generation) throw Error(stage)
  const stale = await bridge.clearS4TransferCache({session_generation})
  if (stale.ok || stale.reason !== 'stale_session' || stale.value) throw Error(stage)
  const restored = checkedValue(await bridge.getS4TransferSnapshot({session_generation: next}))
  checkPolicy(restored)
  const empty = checkedValue(await bridge.clearS4TransferCache({session_generation: next}))
  if (restored.tasks.length || empty.cleared !== 0 || empty.skipped !== 0) throw Error(stage)
  return next
}

async function exercise() {
  const {sessionGeneration: initial} = await bridge.getSnapshot()
  let session_generation = initial
  const registration = await bridge.getS2Registration()
  if (registration.value?.deviceRef !== 'A') throw Error(stage)
  async function peer(service, method, input) {
    stage = service + '.' + method
    return window.mygo.call(stage, {session_generation: initial, ...input})
  }
  async function callPublisher(method, input) {
    return checkedValue(await peer('Publisher', method, input))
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
  session_generation = await exerciseTransfers(root, session_generation, callPublisher)
  root.render(<Visitor generation={session_generation} deviceRef={registration.value.deviceRef} />)
  await waitFor('restored-list', () => button('预览'))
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
  if (stale.ok || stale.reason !== 'stale_session' || stale.value) throw Error(stage)
  await callPublisher('ClosePrivateFile', {resource_ref})
}
exercise().then(() => report('ok'), () => report(stage))
