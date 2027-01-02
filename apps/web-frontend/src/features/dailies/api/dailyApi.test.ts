import { ApiTransport } from '@/api/transport'
import {
  createDaily as fixtureDaily,
  createDailyHistory,
  createDailyStreak,
  FIXED_DAILY_IDS,
  FIXED_DIFFICULTY_METADATA,
  fixedUuid,
} from '@/mocks/fixtures'
import { describe, expect, it } from 'vitest'

import type { CreateDailyInput, DailyListFilters } from './dailyApi'
import {
  completeDaily,
  createDaily,
  dailyConsistencyQueryKey,
  dailyHistoryQueryKey,
  dailyQueryKey,
  dailyStreaksQueryKey,
  dailyStreaksRootKey,
  dailiesQueryKey,
  difficultiesQueryKey,
  deleteDaily,
  getDaily,
  getDailyConsistency,
  listDailyHistory,
  listDailyStreaks,
  listDailies,
  listDifficulties,
  updateDaily,
} from './dailyApi'

describe('dailies API adapter', () => {
  it('owns filters, query key, and the Daily list operation', async () => {
    let url = ''
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse([daily]))
      },
    })
    const filters: DailyListFilters = {
      status: 'PENDING',
      from: '2026-01-15T00:00:00Z',
      to: '2026-01-16T00:00:00Z',
    }

    await expect(listDailies(transport, filters)).resolves.toEqual([daily])
    expect(dailiesQueryKey(filters)).toEqual(['dailies', filters])
    expect(url).toBe(
      '/api/daily/dailies?status=PENDING&from=2026-01-15T00%3A00%3A00Z&to=2026-01-16T00%3A00%3A00Z',
    )
  })

  it('omits undefined list filters from the query string', async () => {
    let url = ''
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse([daily]))
      },
    })

    await listDailies(transport, {})
    expect(url).toBe('/api/daily/dailies')
  })

  it('fetches one Daily by id', async () => {
    let url = ''
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse(daily))
      },
    })

    await expect(getDaily(transport, daily.id)).resolves.toEqual(daily)
    expect(url).toBe(`/api/daily/dailies/${daily.id}`)
    expect(dailyQueryKey(daily.id)).toEqual(['dailies', 'daily', daily.id])
  })

  it('creates a Daily without sending a deadline', async () => {
    let url = ''
    let method = ''
    let body: unknown
    const transport = new ApiTransport({
      fetch: (input, init) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        method = init?.method ?? 'GET'
        body = init?.body === undefined ? undefined : JSON.parse(init.body as string)
        return Promise.resolve(jsonResponse(daily))
      },
    })
    const input: CreateDailyInput = {
      title: 'Calibrate sensors',
      difficulty: 'EASY',
    }

    await expect(createDaily(transport, input)).resolves.toEqual(daily)
    expect(method).toBe('POST')
    expect(url).toBe('/api/daily/dailies')
    expect(body).toEqual({ ...input, time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone })
  })

  it('updates a Daily with a PATCH body', async () => {
    let url = ''
    let method = ''
    let body: unknown
    const transport = new ApiTransport({
      fetch: (input, init) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        method = init?.method ?? 'GET'
        body = init?.body === undefined ? undefined : JSON.parse(init.body as string)
        return Promise.resolve(jsonResponse(daily))
      },
    })
    const patch = { title: 'Recalibrate sensors' }

    await expect(updateDaily(transport, daily.id, patch)).resolves.toEqual(daily)
    expect(method).toBe('PATCH')
    expect(url).toBe(`/api/daily/dailies/${daily.id}`)
    expect(body).toEqual(patch)
  })

  it('deletes a Daily with a 204 no-content expectation', async () => {
    let url = ''
    let method = ''
    const transport = new ApiTransport({
      fetch: (input, init) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        method = init?.method ?? 'GET'
        return Promise.resolve(new Response(null, { status: 204 }))
      },
    })

    await expect(deleteDaily(transport, daily.id)).resolves.toBeUndefined()
    expect(method).toBe('DELETE')
    expect(url).toBe(`/api/daily/dailies/${daily.id}`)
  })

  it('completes a Daily and parses the typed awarded-material effect', async () => {
    let url = ''
    let method = ''
    const completion = { ...daily, awarded_materials: 25 }
    const transport = new ApiTransport({
      fetch: (input, init) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        method = init?.method ?? 'GET'
        return Promise.resolve(jsonResponse(completion))
      },
    })

    await expect(completeDaily(transport, daily.id)).resolves.toEqual(completion)
    expect(method).toBe('POST')
    expect(url).toBe(`/api/daily/dailies/${daily.id}/complete`)
  })

  it('pages Daily History with an opaque cursor and limit', async () => {
    let url = ''
    const page = { items: [historyItem], next_cursor: null }
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse(page))
      },
    })

    await expect(listDailyHistory(transport, { cursor: 'abc', limit: 10 })).resolves.toEqual(page)
    expect(url).toBe('/api/daily/dailies/history?cursor=abc&limit=10')
    expect(dailyHistoryQueryKey()).toEqual(['dailies', 'history'])
    expect(dailyHistoryQueryKey('abc')).toEqual(['dailies', 'history', 'abc'])
  })

  it('omits an undefined history cursor', async () => {
    let url = ''
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse({ items: [], next_cursor: null }))
      },
    })

    await listDailyHistory(transport, { limit: 10 })
    expect(url).toBe('/api/daily/dailies/history?limit=10')
  })

  it('forwards status, from, to, and daily_id filters on Daily History', async () => {
    let url = ''
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse({ items: [], next_cursor: null }))
      },
    })
    const filters = {
      status: 'SKIPPED' as const,
      from: '2026-01-01T00:00:00Z',
      to: '2026-01-15T00:00:00Z',
      daily_id: FIXED_DAILY_IDS.calibrate,
    }

    await listDailyHistory(transport, { ...filters, limit: 20 })
    expect(url).toBe(
      `/api/daily/dailies/history?limit=20&status=SKIPPED&from=2026-01-01T00%3A00%3A00Z&to=2026-01-15T00%3A00%3A00Z&daily_id=${FIXED_DAILY_IDS.calibrate}`,
    )
    expect(dailyHistoryQueryKey(filters)).toEqual(['dailies', 'history', filters])
    expect(dailyHistoryQueryKey({})).toEqual(['dailies', 'history'])
  })

  it('fetches rolling consistency summaries with window and timezone', async () => {
    let url = ''
    const summary = {
      window: '7d' as const,
      time_zone: 'America/New_York',
      completed_count: 4,
      missed_count: 1,
      skipped_count: 1,
      consistency_rate: 0.8,
      daily_series: [{ date: '2026-01-15', completed_count: 4, missed_count: 1, skipped_count: 1 }],
      per_daily: [
        {
          daily_id: FIXED_DAILY_IDS.calibrate,
          title: 'Calibrate sensors',
          is_deleted: false,
          completed_count: 4,
          missed_count: 1,
          skipped_count: 1,
          consistency_rate: 0.8,
        },
      ],
      per_daily_truncated: false,
    }
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse(summary))
      },
    })

    await expect(
      getDailyConsistency(transport, { window: '7d', tz: 'America/New_York' }),
    ).resolves.toEqual(summary)
    expect(url).toBe('/api/daily/dailies/consistency?window=7d&tz=America%2FNew_York')
    expect(dailyConsistencyQueryKey({ window: '7d', tz: 'America/New_York' })).toEqual([
      'dailies',
      'consistency',
      { window: '7d', tz: 'America/New_York' },
    ])
  })

  it('lists difficulty metadata', async () => {
    let url = ''
    const difficulties = FIXED_DIFFICULTY_METADATA
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse(difficulties))
      },
    })

    await expect(listDifficulties(transport)).resolves.toEqual(difficulties)
    expect(url).toBe('/api/daily/dailies/difficulties')
    expect(difficultiesQueryKey).toEqual(['dailies', 'difficulties'])
  })

  it('lists per-Daily streaks with include_deleted, cursor, and limit filters', async () => {
    let url = ''
    const page = { items: [streakItem], next_cursor: 'streak-next' }
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse(page))
      },
    })

    await expect(
      listDailyStreaks(transport, { include_deleted: false, cursor: 'tok', limit: 25 }),
    ).resolves.toEqual(page)
    expect(url).toBe('/api/daily/dailies/streaks?include_deleted=false&cursor=tok&limit=25')
    expect(dailyStreaksRootKey).toEqual(['dailies', 'streaks'])
    expect(dailyStreaksQueryKey({ include_deleted: false })).toEqual([
      'dailies',
      'streaks',
      { include_deleted: false },
    ])
  })

  it('omits undefined streak filters from the query string', async () => {
    let url = ''
    const transport = new ApiTransport({
      fetch: (input) => {
        url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(jsonResponse({ items: [], next_cursor: null }))
      },
    })

    await listDailyStreaks(transport)
    expect(url).toBe('/api/daily/dailies/streaks')
  })
})

const daily = fixtureDaily(FIXED_DAILY_IDS.calibrate)

const historyItem = createDailyHistory(fixedUuid(3, 1))

const streakItem = createDailyStreak(FIXED_DAILY_IDS.calibrate)

function jsonResponse(body: unknown): Response {
  return new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } })
}
