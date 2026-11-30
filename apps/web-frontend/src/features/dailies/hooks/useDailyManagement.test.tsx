import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { describe, expect, it, vi } from 'vitest'

import { ApiTransport } from '@/api/transport'
import { createDaily, FIXED_DAILY_IDS, fixedUuid } from '@/mocks/fixtures'
import { TransportProvider } from '@/shared/api/TransportContext'

import { dailiesQueryKey, dailyQueryKey } from '../api/dailyApi'
import { useDailyManagement } from './useDailyManagement'

const filters = { from: '2026-01-15T00:00:00Z', to: '2026-01-16T00:00:00Z' }
const early = createDaily(FIXED_DAILY_IDS.calibrate, { due_local_time: '08:00' })
const late = createDaily(FIXED_DAILY_IDS.hydrate, { due_local_time: '21:00' })
const completedEarly = createDaily(FIXED_DAILY_IDS.stretch, {
  due_local_time: '09:00',
  status: 'COMPLETED',
})
const completedLate = createDaily(fixedUuid(1, 4), {
  due_local_time: '20:00',
  status: 'COMPLETED',
})
const difficultyMetadata = [{ difficulty: 'EASY', reward_materials: 11, damage_amount: 6 }]

function requestUrl(input: Parameters<typeof globalThis.fetch>[0]): URL {
  const path = typeof input === 'string' || input instanceof URL ? input : input.url
  return new URL(path, window.location.origin)
}

function renderManagement(fetch: typeof globalThis.fetch) {
  const queryClient = new QueryClient()
  const transport = new ApiTransport({ fetch })
  const { result } = renderHook(() => useDailyManagement(filters), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <TransportProvider transport={transport}>
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      </TransportProvider>
    ),
  })
  return { result, queryClient }
}

describe('Current Dailies management', () => {
  it('reads a selected date, groups by status and local due time, and binds difficulty metadata', async () => {
    const fetch = vi.fn<typeof globalThis.fetch>().mockImplementation((input) => {
      const url = requestUrl(input)
      if (url.pathname.endsWith('/difficulties')) {
        return Promise.resolve(Response.json(difficultyMetadata))
      }
      expect(url.searchParams.get('from')).toBe(filters.from)
      expect(url.searchParams.get('to')).toBe(filters.to)
      return Promise.resolve(Response.json([completedLate, late, completedEarly, early]))
    })
    const { result } = renderManagement(fetch)

    await waitFor(() => {
      expect(result.current.list.pending).toEqual([early, late])
      expect(result.current.list.completed).toEqual([completedEarly, completedLate])
      expect(result.current.rowProps(early).difficultyMeta).toEqual({ reward: 11, damage: 6 })
    })
  })

  it('keeps cache entries until deletion succeeds, then refreshes the current list', async () => {
    let finishDelete: (response: Response) => void = () => {
      throw new Error('DELETE has not started')
    }
    let deleted = false
    let listReads = 0
    const fetch = vi.fn<typeof globalThis.fetch>().mockImplementation((input, init) => {
      const url = requestUrl(input)
      if (init?.method === 'DELETE') {
        return new Promise<Response>((resolve) => {
          finishDelete = resolve
        })
      }
      if (url.pathname.endsWith('/difficulties')) {
        return Promise.resolve(Response.json(difficultyMetadata))
      }
      listReads += 1
      return Promise.resolve(Response.json(deleted ? [late] : [early, late]))
    })
    const { result, queryClient } = renderManagement(fetch)
    const matchingListKey = dailiesQueryKey({ ...filters, status: 'PENDING' })
    const otherListKey = dailiesQueryKey({
      from: filters.to,
      to: '2026-01-17T00:00:00Z',
    })

    await waitFor(() => {
      expect(result.current.list.pending).toEqual([early, late])
    })
    queryClient.setQueryData(dailyQueryKey(early.id), early)
    queryClient.setQueryData(matchingListKey, [early, late])
    queryClient.setQueryData(otherListKey, [early, late])

    act(() => {
      result.current.rowProps(early).onDelete()
    })
    expect(result.current.deletion?.title).toBe(early.title)
    act(() => {
      result.current.deletion?.confirm()
    })
    await waitFor(() => {
      expect(fetch).toHaveBeenCalledWith(
        expect.stringContaining(`/api/daily/dailies/${early.id}`),
        expect.objectContaining({
          method: 'DELETE',
        }),
      )
    })

    expect(result.current.list.pending).toEqual([early, late])
    expect(queryClient.getQueryData(dailyQueryKey(early.id))).toEqual(early)

    deleted = true
    finishDelete(new Response(null, { status: 204 }))
    await waitFor(() => {
      expect(result.current.deletion).toBeUndefined()
      expect(result.current.list.pending).toEqual([late])
      expect(queryClient.getQueryData(dailyQueryKey(early.id))).toBeUndefined()
      expect(queryClient.getQueryData(matchingListKey)).toEqual([early, late])
      expect(queryClient.getQueryState(matchingListKey)?.isInvalidated).toBe(true)
      expect(queryClient.getQueryData(otherListKey)).toEqual([early, late])
      expect(queryClient.getQueryState(otherListKey)?.isInvalidated).toBe(false)
      expect(listReads).toBe(2)
    })
  })
})
