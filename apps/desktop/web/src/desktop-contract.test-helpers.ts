import type { Locator, Page } from 'playwright-core'
import { expect } from 'vitest'
import { primaryCopyIssues } from './primary-copy.test-helpers'

export function plainCopy() {
  expect(primaryCopyIssues()).toEqual([])
}

export function expectFormError(alert: HTMLElement, expectedFocus: HTMLElement) {
  expect(alert.getAttribute('role')).toBe('alert')
  expect(alert.hasAttribute('tabindex'), 'form alert has tabindex').toBe(false)
  const form = alert.closest('form')
  expect(form).not.toBeNull()
  expect(form?.querySelector('[aria-invalid="true"]'), 'field has aria-invalid').toBeNull()
  expect(document.activeElement, 'unexpected focus after failure').toBe(expectedFocus)
}

// Inspect added subtrees even when they have already left the document.
export function watchForUnexpected(...roles: string[]) {
  const selectors = roles.map(role => '[role="' + role + '"]')
  if (roles.includes('dialog')) selectors.push('dialog[open]')
  const selector = selectors.join(', ')
  let seen = false
  function inspect(records: MutationRecord[]) {
    for (const record of records) {
      if (record.type === 'attributes' && record.target instanceof Element) {
        if (record.target.matches(selector)) seen = true
        // A synchronous close can precede delivery of the opening mutation.
        if (record.attributeName === 'open' && record.oldValue !== null &&
            record.target.matches('dialog') && roles.includes('dialog')) seen = true
        if (record.attributeName === 'role' && roles.includes(record.oldValue ?? '')) seen = true
      }
      for (const node of record.addedNodes) {
        if (node instanceof Element && (node.matches(selector) || node.querySelector(selector))) seen = true
      }
    }
  }
  const observer = new MutationObserver(inspect)
  observer.observe(document.body, { subtree: true, childList: true, attributeOldValue: true, attributeFilter: ['role', 'open'] })
  return () => {
    inspect(observer.takeRecords())
    observer.disconnect()
    expect(seen || !!document.querySelector(selector), 'unexpected ' + selector).toBe(false)
  }
}

type BusyControl =
  | { kind: 'text'; value: string }
  | { kind: 'checkbox'; checked: boolean }
  | { kind: 'switch'; checked: string | null }

export async function expectBusyControl(page: Page, control: Locator, expected: BusyControl) {
  const readState = () => control.evaluate(node => {
    const common = { focused: document.activeElement === node, disabled: node.matches(':disabled') }
    const ariaDisabled = node.getAttribute('aria-disabled')
    if (node.getAttribute('role') === 'switch') {
      return { ...common, kind: 'switch', checked: node.getAttribute('aria-checked'), ariaDisabled } as const
    }
    if (!(node instanceof HTMLInputElement)) throw new Error('Expected an input or switch')
    if (node.type === 'checkbox') {
      return { ...common, kind: 'checkbox', checked: node.checked, ariaDisabled } as const
    }
    return { ...common, kind: 'text', value: node.value, readOnly: node.readOnly } as const
  })
  async function check() {
    const state = await readState()
    expect(state).toMatchObject({ ...expected, focused: true, disabled: false })
    if (state.kind === 'text') {
      expect(state.readOnly, 'busy text input requires readOnly').toBe(true)
    } else {
      expect(state.ariaDisabled, 'busy toggle requires aria-disabled').toBe('true')
    }
  }
  await check()
  await page.keyboard.press('Space')
  await check()
  await control.click({ force: true })
  await check()
}
