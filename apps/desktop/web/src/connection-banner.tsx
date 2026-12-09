import { Check, Copy } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { connectionCopy, formatDiagnostics } from '@evernet/shared-ts'
import type { RefObject } from 'react'
import type { BootstrapBridge, ConnectionState } from '@evernet/shared-ts'
import { Button, configurationErrorCopy, Status } from './ui'

async function writeClipboard(text: Promise<string>) {
  if (navigator.clipboard?.write && typeof ClipboardItem === 'function') {
    try {
      // WebKit needs clipboard activation before the asynchronous native reply.
      await navigator.clipboard.write([new ClipboardItem({ 'text/plain': text.then((value) => new Blob([value], { type: 'text/plain' })) })])
      return
    } catch { /* Older or restricted WebViews may only support copying a selection. */ }
  } else if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(await text)
    return
  }
  const field = document.createElement('textarea')
  field.className = 'clipboard-buffer'
  field.readOnly = true
  field.value = await text
  const focused = document.activeElement
  document.body.append(field)
  try {
    field.select()
    if (!document.execCommand('copy')) throw new Error('clipboard unavailable')
  } finally {
    field.remove()
    if (focused instanceof HTMLElement) focused.focus({ preventScroll: true })
  }
}

export function ConnectionBanner({ state, invalidConfig, serverConfigInvalid, retry, bridge, returnFocus }: {
  state: Exclude<ConnectionState, 'online'>; invalidConfig: boolean; serverConfigInvalid: boolean; retry(): void
  bridge: BootstrapBridge; returnFocus: RefObject<HTMLButtonElement | null>
}) {
  const root = useRef<HTMLDivElement>(null)
  useLayoutEffect(() => {
    const banner = root.current
    return () => {
      if (banner?.contains(document.activeElement)) returnFocus.current?.focus({ preventScroll: true })
    }
  }, [returnFocus])
  const [feedback, setFeedback] = useState('')
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const copies = useRef(0)
  useEffect(() => () => { clearTimeout(timer.current); copies.current++ }, [])

  async function copy() {
    const id = ++copies.current
    let message = '已复制'
    try { await writeClipboard(bridge.getSanitizedDiagnostics().then(formatDiagnostics)) }
    catch { message = '复制失败，请重试' }
    if (id !== copies.current) return
    clearTimeout(timer.current)
    setFeedback(id % 2 ? message : `${message}\u00A0`)
    timer.current = setTimeout(() => setFeedback(''), 2200)
  }

  const CopyIcon = feedback.startsWith('已复制') ? Check : Copy
  const description = invalidConfig ? configurationErrorCopy.local :
    serverConfigInvalid ? configurationErrorCopy.server : connectionCopy[state].description
  return <div ref={root} className="connection-banner" data-state={state}>
    <div className="banner-message" role="status">
      <Status state={state} label={invalidConfig || serverConfigInvalid ? configurationErrorCopy.label : undefined} />
      <span>{description}</span>
    </div>
    <div className="banner-actions">
      {!invalidConfig && <Button onClick={retry}>重试</Button>}
      <span className="copy-action">
        <Button onClick={() => void copy()}><CopyIcon size={13} aria-hidden />复制诊断</Button>
        <span className="copy-feedback" data-visible={Boolean(feedback)} role="status">{feedback}</span>
      </span>
    </div>
  </div>
}
