import { LoaderCircle } from 'lucide-react'
import { useState } from 'react'
import type { S4Bridge, S4TransferPolicy } from '@evernet/shared-ts'
import { useConfirmation, useMessagingAction } from './s3-controls'
import { Button, Field, Switch, submitOnEnter } from './ui'
import type { Transfers } from './workspace-popovers'

export type DesktopPolicy = S4TransferPolicy & { manual_metered_network?: boolean }

const KiB = 1024
const GiB = 1024 ** 3

// Keep incomplete decimals as text so the browser cannot turn them into an empty (unlimited) rate.
function parseBytes(value: string, unit: number) {
  if (!/^(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$/.test(value)) return NaN
  return Number(value) * unit
}

function restoreSettingsFocus(button: HTMLButtonElement | null) {
  if (!button) return
  return () => {
    if (button === document.activeElement) {
      button.closest('dialog')?.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]')?.focus()
    }
  }
}

export function TransferSettings({ transfers }: { transfers: Transfers }) {
  const { latest, error, refresh, session, cache } = transfers
  const confirmation = useConfirmation(() => null)
  const bridge: Partial<S4Bridge> = session.bridge
  return <>
    {error && <p role="alert" className="field-error">传输设置读取失败 <Button ref={restoreSettingsFocus} onClick={refresh}>重新读取</Button></p>}
    {!bridge.setS4TransferPolicy ? <p className="settings-note">当前版本不支持传输设置。</p> :
      latest ? <PolicyEditor policy={latest.policy} transfers={transfers} /> :
        !error && <p role="status">正在读取传输设置…</p>}
    {cache.available ? <div className="settings-row">
      <Button aria-disabled={cache.busy || cache.unsupported} onClick={(event) => {
        if (cache.busy || cache.unsupported) return
        confirmation.set({
          control: event.currentTarget, title: '清理密文缓存', label: '确认清理',
          description: '仅清理闲置密文，保留本机发送或发布的文件、正在使用的缓存和未完成的下载。',
          async submit() { cache.clear() },
        })
      }}>清理密文缓存</Button>
      <span role="status">{cache.unsupported ? '当前版本不支持清理密文缓存。' : cache.busy ? '正在清理…' : cache.notice}</span>
      {cache.error && <span role="alert" className="field-error">清理失败，请重试。</span>}
    </div> : <p className="settings-note">当前版本不支持清理密文缓存。</p>}
    {confirmation.dialog}
  </>
}

function policyDraft(policy: DesktopPolicy) {
  return {
    contribute: policy.contribute,
    rate: policy.rate_limit_bytes_per_second === null ? '' : String(policy.rate_limit_bytes_per_second / KiB),
    quota: String(policy.cache_quota_bytes / GiB),
    battery: !policy.allow_on_battery,
    metered: !policy.allow_metered_network,
    manual: policy.manual_metered_network ?? false,
  }
}

// The verified workspace outlives Settings and remounts for each account, device or generation.
export function useTransferEditor() {
  const [pending, setPending] = useState<ReturnType<typeof policyDraft>>()
  const action = useMessagingAction()
  return { pending, setPending, action }
}

function PolicyEditor({ policy, transfers }: { policy: DesktopPolicy; transfers: Transfers }) {
  const { session, refresh, editor } = transfers
  const { pending, setPending, action } = editor
  const [notice, setNotice] = useState('')
  const [baselineDraft, setBaselineDraft] = useState(() => pending ?? policyDraft(policy))
  const draft = pending ?? baselineDraft
  function update(change: Partial<typeof draft>) {
    setPending({ ...draft, ...change })
    setNotice('')
    action.setError('')
  }
  const rate = draft.rate === '' ? null : parseBytes(draft.rate, KiB)
  const quota = parseBytes(draft.quota, GiB)
  const invalidRate = rate !== null && (!Number.isSafeInteger(rate) || rate <= 0)
  const invalidQuota = !Number.isSafeInteger(quota)
  async function save() {
    setNotice('')
    const policy: DesktopPolicy = {
      contribute: draft.contribute, rate_limit_bytes_per_second: rate, cache_quota_bytes: quota,
      allow_on_battery: !draft.battery, allow_metered_network: !draft.metered, manual_metered_network: draft.manual,
    }
    const result = await (session.bridge as S4Bridge).setS4TransferPolicy({ session_generation: session.generation, policy })
    if (!session.acceptTransferResult(result)) return
    if (!result.ok) throw new Error()
    setBaselineDraft(draft)
    setPending(undefined)
    setNotice('传输设置已保存')
    refresh()
  }
  return <form noValidate onKeyDown={submitOnEnter} onSubmit={(event) => {
    event.preventDefault()
    const invalid = event.currentTarget.querySelector<HTMLInputElement>('input[aria-invalid="true"]')
    if (invalid) invalid.focus()
    else void action.run(save)
  }}>
    <Switch label="自愿贡献做种" description="协助分发已校验的密文块。关闭后，自己发送或发布的文件仍会做种。"
      checked={draft.contribute} aria-disabled={action.busy} onChange={(contribute) => update({ contribute })} />
    <div className="transfer-limits" aria-live="polite">
      <Field label="上下行限速（KiB/s）" type="text" inputMode="decimal" name="transferRateKiB" autoComplete="off"
        placeholder="例如 256，留空不限速…" readOnly={action.busy}
        value={draft.rate} onChange={(event) => update({ rate: event.target.value })}
        error={invalidRate ? '请输入正整数个字节对应的速率，或留空。' : undefined} />
      <Field label="密文缓存配额（GiB）" type="text" inputMode="decimal" required name="cacheQuotaGiB" autoComplete="off"
        placeholder="例如 2…" readOnly={action.busy}
        value={draft.quota} onChange={(event) => update({ quota: event.target.value })}
        error={invalidQuota ? '请输入可换算为整数字节的非负配额。' : undefined} />
    </div>
    <Switch label="使用电池时暂停贡献" checked={draft.battery} aria-disabled={action.busy}
      onChange={(battery) => update({ battery })} />
    <Switch label="计费网络下暂停贡献和后台大文件下载" checked={draft.metered} aria-disabled={action.busy}
      onChange={(metered) => update({ metered })} />
    <Switch label="手动标记当前网络为计费网络" checked={draft.manual} aria-disabled={action.busy}
      onChange={(manual) => update({ manual })} />
    <div className="settings-row">
      <Button type="submit" variant="primary" aria-disabled={action.busy} aria-busy={action.busy}>
        {action.busy && <LoaderCircle aria-hidden size={16} className="motion-safe:animate-spin" />}
        保存传输设置
      </Button>
      <span role="status">{action.busy ? '正在保存…' : notice}</span>
    </div>
    {action.error && <p role="alert" className="field-error">保存失败，请重试。</p>}
  </form>
}
