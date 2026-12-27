declare global {
  interface Window { finishCopyAudit(): string[] }
}

// Playwright serializes this function into each page before the app starts.
// Keep the vocabulary and DOM rules inside it so jsdom uses exactly the same audit.
export function monitorPrimaryCopy() {
  const issues = new Set<string>()
  const technical = /\b(?:TUN|Permit|PoP|AccountKeyPin|StatusNotifierWatcher|Revocation\s+Tombstone|systemd-resolved|fail-closed|cross-signing|RevokeDevice|UIAA|Matrix(?= 密码)|private-path|(?:reason|mesh)_[a-z0-9_]+|probing_keyring|awaiting_unlock|keyring_locked|stale_session|upload_failed|export_failed)\b/gi
  const codes = /\b[A-Z]{2,}(?:_[A-Z0-9]+)+\b/g

  function inspect(text: string | null) {
    if (!text) return
    for (const pattern of [technical, codes]) {
      for (const match of text.match(pattern) ?? []) issues.add(match)
    }
  }

  function summaryOnly(details: HTMLDetailsElement) {
    return !details.open || details.querySelector('summary')?.textContent === '查看详情'
  }

  function scan(node: Node) {
    if (node.nodeType === Node.TEXT_NODE) {
      inspect(node.nodeValue)
      return
    }
    if (node instanceof Element) {
      if (node.matches('script,style,template')) return
      inspect(node.getAttribute('aria-label'))
      inspect(node.getAttribute('placeholder'))
      inspect(node.getAttribute('title'))
      if (node instanceof HTMLDetailsElement && summaryOnly(node)) {
        const summary = node.querySelector('summary')
        if (summary) scan(summary)
        return
      }
    }
    node.childNodes.forEach(scan)
  }

  function changes(records: MutationRecord[]) {
    for (const record of records) {
      const parent = record.target instanceof Element ? record.target : record.target.parentElement
      if (parent?.closest('script,style,template')) continue
      const details = parent?.closest('details')
      if (details && !parent?.closest('summary') && summaryOnly(details)) {
        scan(details)
        continue
      }
      if (record.attributeName !== 'open') inspect(record.oldValue)
      if (record.type === 'childList') record.addedNodes.forEach(scan)
      else scan(record.target)
    }
  }

  const observer = new MutationObserver(changes)
  observer.observe(document, {
    subtree: true, childList: true, characterData: true, characterDataOldValue: true,
    attributeOldValue: true, attributeFilter: ['open', 'aria-label', 'placeholder', 'title'],
  })
  window.finishCopyAudit = () => {
    changes(observer.takeRecords())
    observer.disconnect()
    scan(document.body)
    return [...issues]
  }
}

export function primaryCopyIssues() {
  monitorPrimaryCopy()
  return window.finishCopyAudit()
}
