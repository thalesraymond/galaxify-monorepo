import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { ApiTransport } from '@/api/transport'
import {
  createActiveExpedition,
  createResolvedExpedition,
  FIXED_EXPEDITION_IDS,
} from '@/mocks/fixtures'
import { TransportProvider } from '@/shared/api/TransportContext'
import { clearDownstreamObservations } from '@/shared/reconciliation'

import { getExpeditionRewards } from '../lib/expeditionRewardObservation'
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
})
