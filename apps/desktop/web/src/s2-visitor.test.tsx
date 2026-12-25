// @vitest-environment jsdom
import { act, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import type { S2Bridge } from '@evernet/shared-ts'
import { mockS2Bridge, ok } from './desktop-chat-shell.test-helpers'
import { useS2 } from './s2'

const approved = {
  state: 'approved', visitorDeviceRef: 'this-device', grantId: 'current',
  sourceId: 'game', resourceRef: 'service', hardExp: '2099-01-01T00:00:00Z',
} as const

function Workspace({ bridge, generation = 1, space, open = false }: {
  bridge: S2Bridge; generation?: number; space?: string; open?: boolean
}) {
  const { visitor } = useS2(bridge, space, open, async () => true, () => true, generation)
  return visitor.lostAccess ? <p>lost</p> : null
}

async function advance(ms = 3000) {
  await act(async () => { await vi.advanceTimersByTimeAsync(ms) })
}

afterEach(() => { vi.useRealTimers() })

it('remembers a visitor approval across a failed poll before any service listing', async () => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  bridge.listGrants.mockResolvedValueOnce(ok([approved])).mockRejectedValueOnce(new Error())
  render(<Workspace bridge={bridge} />)
  await advance(0)
  expect(bridge.listGrants).toHaveBeenCalledTimes(1)
  await advance()
  expect(screen.queryByText('lost')).toBeNull()
  await advance()
  expect(bridge.listServices).not.toHaveBeenCalled()
  expect(screen.getByText('lost')).toBeTruthy()
})

const revoked = { ...approved, state: 'revoked' } as const

it.each(['pending', 'approved'] as const)('clears a loss on a new %s grant for the same resource', async (state) => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  bridge.listGrants.mockResolvedValueOnce(ok([approved])).mockResolvedValue(ok([revoked]))
  render(<Workspace bridge={bridge} />)
  await advance(0)
  await advance()
  const replacement = { ...approved, grantId: 'new', state }
  const other = { ...replacement, grantId: 'unrelated', resourceRef: 'other' }
  bridge.listGrants.mockResolvedValue(ok([revoked, other]))
  await advance()
  expect(screen.getByText('lost')).toBeTruthy()
  bridge.listGrants.mockResolvedValue(ok([revoked, other, replacement]))
  await advance()
  expect(screen.queryByText('lost')).toBeNull()
})

it('binds a visible source to its space and detects disappearance only on a successful listing', async () => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  bridge.listSpaces.mockResolvedValue(ok(['a', 'b'].map(spaceId => ({ spaceId, name: spaceId }))))
  bridge.listGrants.mockResolvedValue(ok([approved]))
  bridge.listServices.mockImplementation(async space => ok(space === 'a' ? [{
    providerDeviceRef: 'provider', resourceRef: 'service', name: 'game',
    sources: [{ kind: 'space_service', sourceId: 'game', resourceRef: 'service', spaceId: 'a' }],
  }] : []))
  const view = render(<Workspace bridge={bridge} open space="a" />)
  await advance(0)
  view.rerender(<Workspace bridge={bridge} open space="b" />)
  await advance(0)
  expect(screen.queryByText('lost')).toBeNull()
  bridge.listServices.mockRejectedValue(new Error())
  view.rerender(<Workspace bridge={bridge} open space="a" />)
  await advance(0)
  expect(screen.queryByText('lost')).toBeNull()
  bridge.listServices.mockResolvedValue(ok([]))
  await advance()
  expect(screen.getByText('lost')).toBeTruthy()
  view.rerender(<Workspace bridge={bridge} open space="b" />)
  await advance(0)
  expect(screen.queryByText('lost')).toBeNull()
  view.rerender(<Workspace bridge={bridge} open space="a" />)
  await advance(0)
  expect(screen.getByText('lost')).toBeTruthy()
  bridge.listGrants.mockResolvedValue(ok([{ ...approved, grantId: 'new' }]))
  await advance()
  await advance()
  expect(screen.queryByText('lost')).toBeNull()
})

it('ignores historical revocations, other devices and natural expiry before first listing', async () => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  const history = { ...revoked, sourceId: 'history' }
  const expiring = { ...approved, hardExp: new Date(Date.now() + 2000).toISOString() }
  bridge.listGrants.mockResolvedValueOnce(ok([history, expiring, { ...approved, visitorDeviceRef: 'other', sourceId: 'other' }]))
    .mockResolvedValue(ok([history, { ...expiring, state: 'expired' }]))
  const view = render(<Workspace bridge={bridge} />)
  await advance(0)
  expect(screen.queryByText('lost')).toBeNull()
  await advance()
  view.rerender(<Workspace bridge={bridge} open />)
  await advance(0)
  expect(screen.queryByText('lost')).toBeNull()
})

it('clears the notice at the last lost grant deadline between polls', async () => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  const first = { ...approved, hardExp: new Date(Date.now() + 4000).toISOString() }
  const second = { ...approved, grantId: 'second', sourceId: 'second', hardExp: new Date(Date.now() + 5000).toISOString() }
  bridge.listGrants.mockResolvedValueOnce(ok([first, second])).mockResolvedValue(ok([{ ...first, state: 'revoked' }]))
  render(<Workspace bridge={bridge} />)
  await advance(0)
  await advance()
  expect(screen.getByText('lost')).toBeTruthy()
  await advance(1999)
  expect(screen.getByText('lost')).toBeTruthy()
  await advance(1)
  expect(screen.queryByText('lost')).toBeNull()
})

it.each(['generation', 'bridge', 'registration'])('isolates visitor loss across a %s change', async (change) => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  bridge.listGrants.mockResolvedValueOnce(ok([approved])).mockResolvedValue(ok([revoked]))
  const view = render(<Workspace bridge={bridge} />)
  await advance(0)
  await advance()
  expect(screen.getByText('lost')).toBeTruthy()
  if (change === 'registration') {
    bridge.getS2Registration.mockResolvedValueOnce(ok({ state: 'unregistered' }))
    await advance()
  } else if (change === 'generation') {
    view.rerender(<Workspace bridge={bridge} generation={2} />)
  } else {
    view.rerender(<Workspace bridge={mockS2Bridge()} />)
  }
  expect(screen.queryByText('lost')).toBeNull()
  await advance()
  expect(screen.queryByText('lost')).toBeNull()
})

it('does not carry an approval into a new generation when the space changes with it', async () => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  bridge.listSpaces.mockResolvedValue(ok([{ spaceId: 'a', name: 'a' }]))
  bridge.listGrants.mockResolvedValue(ok([approved]))
  const view = render(<Workspace bridge={bridge} space="a" />)
  await advance(0)
  bridge.listGrants.mockResolvedValue(ok([]))
  view.rerender(<Workspace bridge={bridge} generation={2} open />)
  await advance(0)
  expect(screen.queryByText('lost')).toBeNull()
})

it('keeps the missing approval deadline when an older revoked grant remains in the list', async () => {
  vi.useFakeTimers()
  const bridge = mockS2Bridge()
  const history = { ...revoked, grantId: 'old' }
  const active = { ...approved, hardExp: new Date(Date.now() + 4500).toISOString() }
  bridge.listGrants.mockResolvedValueOnce(ok([history, active])).mockResolvedValue(ok([history]))
  render(<Workspace bridge={bridge} />)
  await advance(0)
  await advance()
  expect(screen.getByText('lost')).toBeTruthy()
  await advance(1500)
  expect(screen.queryByText('lost')).toBeNull()
})
