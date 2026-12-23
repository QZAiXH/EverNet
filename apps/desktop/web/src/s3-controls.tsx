import { type ReactNode, useLayoutEffect, useRef, useState } from 'react'
import { messagingError } from './s3-session'
import { Button, Dialog } from './ui'

export function useMessagingAction() {
  const lock = useRef(false)
  const live = useRef<object>(undefined)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  useLayoutEffect(() => {
    live.current = {}
    return () => { live.current = undefined }
  }, [])
  async function run(operation: () => Promise<void>, onSuccess?: () => void) {
    const mount = live.current
    if (!mount || lock.current) return
    lock.current = true
    setBusy(true)
    setError('')
    try {
      await operation()
      if (live.current === mount) onSuccess?.()
    } catch (failure) {
      if (live.current === mount) setError(messagingError(failure))
    } finally {
      lock.current = false
      if (live.current === mount) setBusy(false)
    }
  }
  return { run, busy, error, setError }
}

type Confirmation = {
  title: string
  description: ReactNode
  label: string
  control: HTMLElement
  invalidated?(): boolean
  submit(): Promise<void>
}

function OperationConfirmation({ value, onClose }: { value: Confirmation; onClose(): void }) {
  const action = useMessagingAction()
  return <Dialog title={value.title} className="space-dialog" onClose={onClose}>
    <div className="space-form">
      <p>{value.description}</p>
      {action.error && <p role="alert" className="field-error">{action.error}</p>}
      <div className="s3-actions">
        <Button data-initial-focus onClick={onClose}>取消</Button>
        <Button variant="primary" aria-disabled={action.busy}
          onClick={() => void action.run(value.submit, onClose)}>{value.label}</Button>
      </div>
    </div>
  </Dialog>
}

export function useConfirmation(fallback: () => HTMLElement | null | undefined) {
  const [value, setValue] = useState<Confirmation & { sequence: number }>()
  const sequence = useRef(0)
  const opener = useRef<HTMLElement>(null)
  useLayoutEffect(() => {
    if (value?.invalidated?.()) close()
  })
  useLayoutEffect(() => {
    const control = opener.current
    opener.current = value?.control ?? null
    if (value || !control) return
    const target = control.isConnected && !control.matches(':disabled') ? control : fallback()
    target?.focus({ preventScroll: true })
  }, [value, fallback])

  function set(next: Confirmation) {
    setValue({ ...next, sequence: ++sequence.current })
  }

  function close() {
    setValue((current) => current === value ? undefined : current)
  }

  return {
    set, open: Boolean(value),
    dialog: value && <OperationConfirmation key={value.sequence} value={value} onClose={close} />,
  }
}
