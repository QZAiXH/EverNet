import { CircleDashed, Diamond, TriangleAlert, SquareX, X } from 'lucide-react'
import { Switch as SwitchPrimitive, Tabs as TabsPrimitive } from 'radix-ui'
import { useId, useLayoutEffect, useRef } from 'react'
import type { ComponentProps, KeyboardEvent, PointerEvent, ReactNode } from 'react'
import { connectionCopy } from '@evernet/shared-ts'
import type { ConnectionState } from '@evernet/shared-ts'

// These styled primitives follow the shadcn Radix registry slots.
export function Button({ className, variant = 'secondary', type = 'button', ...props }:
  ComponentProps<'button'> & { variant?: 'primary' | 'secondary' | 'ghost' | 'link' | 'danger' | 'icon' }) {
  return <button data-slot="button" data-variant={variant} className={className} type={type} {...props} />
}

export function Switch({ label, description, checked, onChange, 'aria-disabled': ariaDisabled }: {
  label: string; description?: string; checked: boolean; 'aria-disabled'?: boolean; onChange(checked: boolean): void
}) {
  const id = useId()
  return <div className="switch-row">
    <div><label htmlFor={id}>{label}</label>{description && <p id={`${id}-hint`}>{description}</p>}</div>
    <SwitchPrimitive.Root data-slot="switch" id={id} checked={checked} aria-disabled={ariaDisabled}
      onClick={ariaDisabled ? (event) => event.preventDefault() : undefined} onCheckedChange={onChange}
      aria-describedby={description ? `${id}-hint` : undefined}>
      <SwitchPrimitive.Thumb data-slot="switch-thumb" />
    </SwitchPrimitive.Root>
  </div>
}

export const Tabs = {
  Root: TabsPrimitive.Root,
  List: TabsPrimitive.List,
  Trigger: TabsPrimitive.Trigger,
  Content: TabsPrimitive.Content,
}

export function MountainMark() {
  return <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor"
    strokeWidth="1.75" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M4 18L10.5 7.5L14.5 13.5L17 10L20 18H4Z" />
    <path d="M2.5 21H21.5" opacity=".55" />
  </svg>
}

export function Field({ label, error, announceError, 'aria-describedby': description, ...props }: ComponentProps<'input'> & {
  label: string; error?: string; announceError?: boolean
}) {
  const id = useId()
  const errorId = `${id}-error`
  return <div data-slot="field" data-invalid={Boolean(error)}>
    <label htmlFor={id}>{label}</label>
    <input {...props} id={id} aria-invalid={Boolean(error)}
      aria-describedby={error ? [description, errorId].filter(Boolean).join(' ') : description} />
    {(error || announceError) && <span id={errorId} role={announceError ? 'alert' : undefined}
      className={error ? 'field-error' : 'sr-only'}>{error}</span>}
  </div>
}

export function submitOnEnter(event: KeyboardEvent<HTMLFormElement>) {
  if (!(event.target instanceof HTMLInputElement || event.target instanceof HTMLTextAreaElement) ||
      (event.target instanceof HTMLInputElement && event.target.type === 'file') ||
      event.key !== 'Enter' || (event.target instanceof HTMLTextAreaElement && event.shiftKey)) return
  event.preventDefault()
  if (event.nativeEvent.isComposing || event.keyCode === 229) return
  event.currentTarget.requestSubmit()
}

const statusIcons = { online: Diamond, connecting: CircleDashed, offline: TriangleAlert, 'core-error': SquareX }

export const configurationErrorCopy = {
  label: '服务配置异常',
  local: '服务配置异常，请联系维护人员。',
  server: '服务配置异常，请稍后重试',
}

export function Status({ state, label = connectionCopy[state].label }: { state: ConnectionState; label?: string }) {
  const Icon = statusIcons[state]
  return <span className="connection-status" data-state={state}><Icon size={13} aria-hidden />{label}</span>
}

export function Dialog({ title, onClose, className, children, persistent }: {
  persistent?: boolean
  title: string; onClose(): void; className?: string; children: ReactNode
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const backdropPointer = useRef<number | null>(null)
  const titleId = useId()
  const hasLightDismiss = 'closedBy' in HTMLDialogElement.prototype

  function onBackdrop(event: PointerEvent<HTMLDialogElement>) {
    if (event.target !== event.currentTarget) return false
    const bounds = event.currentTarget.getBoundingClientRect()
    return event.clientX < bounds.left || event.clientX >= bounds.right ||
      event.clientY < bounds.top || event.clientY >= bounds.bottom
  }

  useLayoutEffect(() => {
    const element = dialog.current!
    element.showModal()
    element.querySelector<HTMLElement>('[data-initial-focus]')?.focus({ preventScroll: true })
    return () => { if (element.open) element.close() }
  }, [])
  return <dialog ref={dialog} className={className} aria-labelledby={titleId}
    closedby={persistent ? 'none' : hasLightDismiss ? 'any' : undefined}
    onCancel={persistent ? event => event.preventDefault() : undefined}
    onClose={(event) => { if (event.target === event.currentTarget) onClose() }}
    onPointerDown={persistent || hasLightDismiss ? undefined : (event) => {
      if (event.isPrimary) backdropPointer.current = event.button === 0 && onBackdrop(event) ? event.pointerId : null
    }}
    onPointerUp={persistent || hasLightDismiss ? undefined : (event) => {
      if (backdropPointer.current !== event.pointerId) return
      backdropPointer.current = null
      if (onBackdrop(event)) event.currentTarget.close()
    }}
    onPointerCancel={hasLightDismiss ? undefined : (event) => {
      if (backdropPointer.current === event.pointerId) backdropPointer.current = null
    }}>
    <div className="dialog-inner">
      <header className="dialog-heading">
        <h2 id={titleId}>{title}</h2>
        {!persistent && <Button variant="icon" aria-label={`关闭${title}`} onClick={() => dialog.current?.close()}><X aria-hidden /></Button>}
      </header>
      {children}
    </div>
  </dialog>
}
