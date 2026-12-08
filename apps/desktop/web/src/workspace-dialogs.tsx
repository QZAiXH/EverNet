import { useId, useState } from 'react'
import type { FormEvent, KeyboardEvent } from 'react'
import { Button, Dialog, Field, submitOnEnter, Tabs } from './ui'

export interface Destination {
  key: string
  label: string
  context: string
  select(): void
}

export function QuickJump({ destinations, onClose }: { destinations: Destination[]; onClose(): void }) {
  const id = useId()
  const [query, setQuery] = useState('')
  const [index, setIndex] = useState(0)
  const needle = query.trim().toLocaleLowerCase()
  const results = destinations.filter(({ label, context }) => `${label} ${context}`.toLocaleLowerCase().includes(needle))
  const selected = results[Math.min(index, results.length - 1)]

  function select(result: Destination) {
    onClose()
    result.select()
  }

  function keyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (!results.length || (event.key !== 'ArrowDown' && event.key !== 'ArrowUp')) return
    if (event.nativeEvent.isComposing || event.keyCode === 229) return
    event.preventDefault()
    const direction = event.key === 'ArrowDown' ? 1 : -1
    const next = (index + direction + results.length) % results.length
    setIndex(next)
    document.getElementById(`${id}-${results[next].key}`)?.scrollIntoView({ block: 'nearest' })
  }

  return <Dialog title="快速跳转" className="quick-dialog" onClose={onClose}>
    <form className="quick-form" onKeyDown={submitOnEnter} onSubmit={(event) => {
      event.preventDefault()
      if (selected) select(selected)
    }}>
      <input data-initial-focus aria-label="搜索会话" role="combobox" aria-autocomplete="list"
        aria-controls={id} aria-expanded={results.length > 0} aria-activedescendant={selected ? `${id}-${selected.key}` : undefined}
        placeholder="搜索频道或私聊" value={query} onKeyDown={keyDown} onChange={(event) => {
          setQuery(event.target.value)
          setIndex(0)
        }} />
      <Button type="submit" disabled={!selected}>跳转</Button>
    </form>
    <div id={id} role="listbox" aria-label="会话搜索结果" hidden={!results.length}>
      {results.map((result) => <div role="option" aria-selected={result === selected} id={`${id}-${result.key}`} key={result.key}
        onMouseDown={(event) => event.preventDefault()} onClick={() => select(result)}>
        <span>{result.label}</span><small>{result.context}</small>
      </div>)}
    </div>
    {results.length === 0 && <p role="status" className="dialog-note">{needle ? '没有找到匹配的会话。' : '暂无可跳转的会话。'}</p>}
  </Dialog>
}

function SpaceForm({ mode, onClose }: { mode: 'create' | 'join'; onClose(): void }) {
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const creating = mode === 'create'
  const label = creating ? '空间名称' : '邀请码'

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const field = event.currentTarget.elements.namedItem('space') as HTMLInputElement
    if (!field.value.trim()) {
      setError(`请输入${label}`)
      requestAnimationFrame(() => field.focus())
      return
    }
    setNotice(creating ? '空间创建将在空间功能上线后开放。' : '邀请码将在空间功能上线后可用。')
  }

  return <form className="space-form" noValidate onSubmit={submit} onKeyDown={submitOnEnter}>
    <Field label={label} name="space" autoComplete="off" required maxLength={100} error={error}
      onChange={() => { setError(''); setNotice('') }} />
    <p className="dialog-note" role="status">{error || notice}</p>
    <div className="flex justify-end gap-2">
      <Button onClick={onClose}>取消</Button>
      <Button variant="primary" type="submit">{creating ? '创建空间' : '加入空间'}</Button>
    </div>
  </form>
}

export function SpaceDialog({ onClose }: { onClose(): void }) {
  return <Dialog title="创建或加入空间" onClose={onClose} className="space-dialog">
    <Tabs.Root defaultValue="create">
      <Tabs.List className="horizontal-tabs" aria-label="空间操作">
        <Tabs.Trigger value="create" data-initial-focus>创建</Tabs.Trigger>
        <Tabs.Trigger value="join">加入</Tabs.Trigger>
      </Tabs.List>
      <Tabs.Content value="create"><SpaceForm mode="create" onClose={onClose} /></Tabs.Content>
      <Tabs.Content value="join"><SpaceForm mode="join" onClose={onClose} /></Tabs.Content>
    </Tabs.Root>
  </Dialog>
}
