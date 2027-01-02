import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { ApiTransport } from '@/api/transport'
import { shipQueryKey } from '@/features/ship'
import {
  createActiveExpedition,
  createFundingPendingExpedition,
  createFundingRejectedExpedition,
  createResolvedExpedition,
  FIXED_EXPEDITION_IDS,
} from '@/mocks/fixtures'
import { TransportProvider } from '@/shared/api/TransportContext'
import {
  clearDownstreamObservations,
  downstreamObservationPhase,
  downstreamReconciliation,
} from '@/shared/reconciliation'

import {
  expeditionFundingKey,
  getExpeditionFundingExpectations,
} from '../lib/expeditionFundingObservation'
import { getExpeditionRewards } from '../lib/expeditionRewardObservation'
import { launchDeductionKey } from '../lib/launchDeductionObservation'
import {
  currentExpeditionQueryKey,
  useCurrentExpedition,
  type CurrentExpedition,
} from './useCurrentExpedition'

function renderCurrentExpedition(
  mode: Parameters<typeof useCurrentExpedition>[0],
  fetch: typeof globalThis.fetch,
  initial?: CurrentExpedition,
) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: 2, retryDelay: 0, staleTime: Infinity } },
  })
  if (initial !== undefined) {
    queryClient.setQueryData(currentExpeditionQueryKey, initial)
  }
  const transport = new ApiTransport({ fetch })
  return renderHook(() => useCurrentExpedition(mode), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <TransportProvider transport={transport}>
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      </TransportProvider>
    ),
  })
}

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

describe('Current Expedition reads', () => {
  afterEach(() => {
    clearDownstreamObservations()
    vi.useRealTimers()
  })

  it.each([
    [-500, 1_000],
    [20_000, 20_000],
    [90_000, 60_000],
  ])(
    'polls the live overview at %i ms remaining after %i ms, then stops on none',
    async (remaining, interval) => {
      vi.useFakeTimers()
      const expedition = createActiveExpedition({
        resolve_at: new Date(Date.now() + remaining).toISOString(),
      })
      const fetch = vi
        .fn<typeof globalThis.fetch>()
        .mockImplementation(() =>
          Promise.resolve(
            Response.json(
              { error: { code: 'EXPEDITION_NOT_FOUND', message: 'No Expedition' } },
              { status: 404 },
            ),
          ),
        )
      const { result } = renderCurrentExpedition('live-overview', fetch, {
        kind: 'current',
        expedition,
      })

      await advance(interval - 1)
      expect(fetch).not.toHaveBeenCalled()
      await advance(11)
      expect(fetch).toHaveBeenCalledTimes(1)
      expect(result.current.data).toEqual({ kind: 'none' })
      await advance(60_000)
      expect(fetch).toHaveBeenCalledTimes(1)
    },
  )

  it.each(['summary', 'identity-only'] as const)('does not poll the %s observer', async (mode) => {
    vi.useFakeTimers()
    const expedition = createActiveExpedition({ resolve_at: new Date().toISOString() })
    const fetch = vi.fn<typeof globalThis.fetch>()
    const { result } = renderCurrentExpedition(mode, fetch, { kind: 'current', expedition })

    await advance(60_000)
    expect(result.current.data).toEqual({ kind: 'current', expedition })
    expect(fetch).not.toHaveBeenCalled()
  })

  it.each([
    ['live-overview', 3],
    ['summary', 1],
    ['identity-only', 3],
  ] as const)('attempts a failed %s read %i times', async (mode, attempts) => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockImplementation(() =>
        Promise.resolve(
          Response.json(
            { error: { code: 'INTERNAL_ERROR', message: 'Unavailable' } },
            { status: 500 },
          ),
        ),
      )
    const { result } = renderCurrentExpedition(mode, fetch)

    await waitFor(() => {
      expect(result.current.isError).toBe(true)
    })
    expect(fetch).toHaveBeenCalledTimes(attempts)
  })

  it.each([
    ['live-overview', true],
    ['summary', true],
    ['identity-only', false],
  ] as const)('sets reward discovery for %s to %s', (mode, discoversReward) => {
    const expedition = createResolvedExpedition(FIXED_EXPEDITION_IDS.resolvedSuccess)
    const fetch = vi.fn<typeof globalThis.fetch>()
    renderCurrentExpedition(mode, fetch, { kind: 'current', expedition })

    expect(getExpeditionRewards().has(expedition.id)).toBe(discoversReward)
    expect(fetch).not.toHaveBeenCalled()
  })

  it('polls FUNDING_PENDING every 2s up to a 30s active budget, pauses when hidden, and transitions to IN_FLIGHT', async () => {
    vi.useFakeTimers()
    let visible = true
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => (visible ? 'visible' : 'hidden'),
    })
    try {
      const pending = createFundingPendingExpedition()
      const approved = createActiveExpedition({ id: pending.id })
      let approve = false
      const fetch = vi.fn<typeof globalThis.fetch>((input) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        if (url.endsWith('/expeditions/current')) {
          return Promise.resolve(Response.json(approve ? approved : pending))
        }
        return Promise.resolve(
          Response.json({ error: { code: 'NOT_FOUND', message: 'nope' } }, { status: 404 }),
        )
      })
      const { result } = renderCurrentExpedition('live-overview', fetch, {
        kind: 'current',
        expedition: pending,
      })

      // Deferred initial read: no immediate request before 2s.
      await advance(1_900)
      expect(fetch).not.toHaveBeenCalled()

      await advance(200)
      expect(fetch).toHaveBeenCalledTimes(1)
      expect(downstreamObservationPhase(expeditionFundingKey(pending.id))).toBe('updating')

      // Hidden tab pauses active time and sends no requests.
      visible = false
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(10_000)
      expect(fetch).toHaveBeenCalledTimes(1)

      // Resuming picks up and transitions cleanly to IN_FLIGHT.
      visible = true
      approve = true
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(2_100)
      expect(result.current.data).toEqual({ kind: 'current', expedition: approved })
      expect(downstreamObservationPhase(expeditionFundingKey(pending.id))).toBe('idle')
    } finally {
      Object.defineProperty(document, 'visibilityState', {
        configurable: true,
        get: () => 'visible',
      })
    }
  })

  it('expires FUNDING_PENDING into delayed after 30s active time and inspects detail on 404 rejection', async () => {
    vi.useFakeTimers()
    const pending = createFundingPendingExpedition()
    const rejected = createFundingRejectedExpedition(pending.id)
    let isRejected = false
    const fetch = vi.fn<typeof globalThis.fetch>((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
      if (url.endsWith('/expeditions/current')) {
        if (isRejected) {
          return Promise.resolve(
            Response.json(
              { error: { code: 'EXPEDITION_NOT_FOUND', message: 'No active Expedition.' } },
              { status: 404 },
            ),
          )
        }
        return Promise.resolve(Response.json(pending))
      }
      if (url.endsWith(`/expeditions/${pending.id}`)) {
        return Promise.resolve(Response.json(rejected))
      }
      return Promise.resolve(
        Response.json({ error: { code: 'NOT_FOUND', message: 'nope' } }, { status: 404 }),
      )
    })
    const { result } = renderCurrentExpedition('live-overview', fetch, {
      kind: 'current',
      expedition: pending,
    })

    // Exhaust the 30s active budget (15 polls at 2s..30s).
    await advance(30_500)
    expect(downstreamObservationPhase(expeditionFundingKey(pending.id))).toBe('delayed')
    const callsAtExpiry = fetch.mock.calls.length
    expect(callsAtExpiry).toBe(15)

    // No further polling while delayed.
    await advance(10_000)
    expect(fetch).toHaveBeenCalledTimes(callsAtExpiry)

    // Manual Check status (retry) runs immediately, sees 404 -> GET /expeditions/{id} -> FUNDING_REJECTED.
    isRejected = true
    await act(async () => {
      downstreamReconciliation.retry(expeditionFundingKey(pending.id))
      await vi.advanceTimersByTimeAsync(100)
    })
    expect(result.current.data).toEqual({ kind: 'none' })
    expect(getExpeditionFundingExpectations().get(pending.id)?.outcome).toEqual({
      kind: 'rejected',
      expedition: rejected,
    })
    // No premature launch deduction registered for a rejected expedition.
    expect(downstreamObservationPhase(launchDeductionKey(pending.id))).toBe('idle')
  })

  it('does not poll FUNDING_PENDING in identity-only mode', async () => {
    vi.useFakeTimers()
    const pending = createFundingPendingExpedition()
    const fetch = vi.fn<typeof globalThis.fetch>()
    renderCurrentExpedition('identity-only', fetch, { kind: 'current', expedition: pending })

    await advance(10_000)
    expect(fetch).not.toHaveBeenCalled()
  })

  it('classifies defensive FUNDING_REJECTED from /expeditions/current as rejected', async () => {
    vi.useFakeTimers()
    const pending = createFundingPendingExpedition()
    const rejected = createFundingRejectedExpedition(pending.id)
    const fetch = vi.fn<typeof globalThis.fetch>((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
      if (url.endsWith('/expeditions/current')) {
        return Promise.resolve(Response.json(rejected))
      }
      return Promise.resolve(
        Response.json({ error: { code: 'NOT_FOUND', message: 'nope' } }, { status: 404 }),
      )
    })
    const { result } = renderCurrentExpedition('live-overview', fetch, {
      kind: 'current',
      expedition: pending,
    })

    await advance(2_100)
    expect(result.current.data).toEqual({ kind: 'none' })
    expect(getExpeditionFundingExpectations().get(pending.id)?.outcome).toEqual({
      kind: 'rejected',
      expedition: rejected,
    })
  })

  it('resolves an external FUNDING_PENDING -> 404 refetch in summary mode and refreshes Ship', async () => {
    const pending = createFundingPendingExpedition()
    const rejected = createFundingRejectedExpedition(pending.id)
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: 0, staleTime: Infinity } },
    })
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries')
    queryClient.setQueryData(currentExpeditionQueryKey, { kind: 'current', expedition: pending })
    const fetch = vi.fn<typeof globalThis.fetch>((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
      if (url.endsWith('/expeditions/current')) {
        return Promise.resolve(
          Response.json(
            { error: { code: 'EXPEDITION_NOT_FOUND', message: 'No active Expedition.' } },
            { status: 404 },
          ),
        )
      }
      if (url.endsWith(`/expeditions/${pending.id}`)) {
        return Promise.resolve(Response.json(rejected))
      }
      return Promise.resolve(
        Response.json({ error: { code: 'NOT_FOUND', message: 'nope' } }, { status: 404 }),
      )
    })
    const transport = new ApiTransport({ fetch })
    const { result } = renderHook(() => useCurrentExpedition('summary'), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <TransportProvider transport={transport}>
          <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
        </TransportProvider>
      ),
    })

    // Trigger an external refetch (outside the 2s poll) that receives 404.
    await act(async () => {
      await result.current.refetch()
    })

    await waitFor(() => {
      expect(getExpeditionFundingExpectations().get(pending.id)?.outcome).toEqual({
        kind: 'rejected',
        expedition: rejected,
      })
    })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: shipQueryKey })
    expect(downstreamObservationPhase(launchDeductionKey(pending.id))).toBe('idle')
  })
})
