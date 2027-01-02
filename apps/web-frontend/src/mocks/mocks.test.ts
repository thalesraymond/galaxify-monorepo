import { describe, expect, it } from 'vitest'

import {
  DEFAULT_MOCK_RESPONSE_DELAY_MS,
  FIXED_DAILY_IDS,
  FIXED_MOCK_EPOCH_MS,
  FIXED_USER_ID,
  InMemoryMockStateStore,
  LocalStorageMockStateStore,
  ManualMockScheduler,
  MOCK_STATE_STORAGE_KEY,
  MOCK_STATE_VERSION,
  MockBackend,
  createDailyHistory,
  createEstablishedDailies,
  createMockTestServer,
  createPlayer,
  fixedUuid,
  mockScenarioNames,
  onUnhandledMockRequest,
  parseMockScenario,
} from './index'

const BASE = 'http://localhost:3000'
const PASSWORD = 'password123'

type MockServer = ReturnType<typeof createMockTestServer>

async function withMockServer<T>(
  options: Parameters<typeof createMockTestServer>[0],
  run: (env: MockServer) => Promise<T>,
): Promise<T> {
  const env = createMockTestServer(options)
  env.server.listen({ onUnhandledRequest: onUnhandledMockRequest })
  try {
    return await run(env)
  } finally {
    env.server.close()
  }
}

async function readJson(response: Response): Promise<unknown> {
  return (await response.json()) as unknown
}

function jsonRequest(body: unknown, accessToken?: string): RequestInit {
  return {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(accessToken === undefined ? {} : { Authorization: `Bearer ${accessToken}` }),
    },
    body: JSON.stringify(body),
  }
}

async function login(): Promise<{ access_token: string; refresh_token: string }> {
  const response = await fetch(
    `${BASE}/api/user/auth/login`,
    jsonRequest({ email: 'captain@galaxify.test', password: PASSWORD }),
  )
  return (await readJson(response)) as { access_token: string; refresh_token: string }
}

function auth(token: string): RequestInit {
  return { headers: { Authorization: `Bearer ${token}` } }
}

describe('named mock scenarios', () => {
  it('registers all fourteen named scenarios with established-player as the default', () => {
    expect(mockScenarioNames).toEqual([
      'anonymous',
      'provisioning',
      'established-player',
      'damaged-ship',
      'expedition-ready',
      'active-expedition',
      'resolved-expedition',
      'expired-session',
      'service-outage',
      'delayed-propagation',
      'funding_pending',
      'funding_approved',
      'funding_rejected',
      'funding_delayed',
    ])
    expect(parseMockScenario(undefined)).toBe('established-player')
    expect(parseMockScenario('')).toBe('established-player')
  })

  it('rejects an unknown scenario listing every valid name', () => {
    expect(() => parseMockScenario('nope')).toThrow('established-player')
    expect(() => parseMockScenario('nope')).toThrow('delayed-propagation')
  })
})

describe('manual scheduler', () => {
  it('runs scheduled tasks deterministically on advance and runAll', () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    const order: string[] = []
    scheduler.schedule(10, () => order.push('a'))
    scheduler.schedule(5, () => order.push('b'))

    expect(scheduler.now()).toBe(FIXED_MOCK_EPOCH_MS)
    scheduler.advance(4)
    expect(order).toEqual([])
    scheduler.advance(1)
    expect(order).toEqual(['b'])
    scheduler.runAll()
    expect(order).toEqual(['b', 'a'])
  })
})

describe('fixed factories', () => {
  it('produces byte-identical fixtures without randomness or wall-clock reads', () => {
    expect(createPlayer()).toEqual(createPlayer())
    expect(createEstablishedDailies()).toEqual(createEstablishedDailies())
    expect(createPlayer().id).toBe(FIXED_USER_ID)
    expect(createEstablishedDailies()[0]?.id).toBe(FIXED_DAILY_IDS.calibrate)
  })
})

describe('mock backend and strict MSW handlers', () => {
  it('serves the established-player journey over the generated contracts', async () => {
    await withMockServer({ scenario: 'established-player' }, async () => {
      const session = await login()
      expect(session.access_token).toMatch(/^[^.]+\.[^.]+\.[^.]+$/)

      const me = await fetch(`${BASE}/api/user/users/me`, auth(session.access_token))
      expect(me.status).toBe(200)
      expect(((await readJson(me)) as { id: string }).id).toBe(FIXED_USER_ID)

      const dailies = await fetch(`${BASE}/api/daily/dailies`, auth(session.access_token))
      expect(dailies.status).toBe(200)
      expect(await readJson(dailies)).toHaveLength(3)

      const filtered = await fetch(
        `${BASE}/api/daily/dailies?status=PENDING`,
        auth(session.access_token),
      )
      expect(await readJson(filtered)).toHaveLength(2)

      const ship = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      expect(((await readJson(ship)) as { hull_health: number }).hull_health).toBe(96)

      const quote = await fetch(
        `${BASE}/api/expedition/expeditions/quote?materials_invested=40`,
        auth(session.access_token),
      )
      const quoteBody = (await readJson(quote)) as { eligible: boolean; success_chance: number }
      expect(quoteBody.eligible).toBe(true)
      expect(quoteBody.success_chance).toBeLessThanOrEqual(1)

      const launch = await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 40 }, session.access_token),
      )
      expect(launch.status).toBe(201)
    })
  })

  it('gives resolved-expedition a distinct journey from established-player', async () => {
    await withMockServer({ scenario: 'resolved-expedition' }, async () => {
      const session = await login()

      const dailies = await fetch(`${BASE}/api/daily/dailies`, auth(session.access_token))
      expect(dailies.status).toBe(200)
      expect(await readJson(dailies)).toHaveLength(0)

      const expeditions = await fetch(
        `${BASE}/api/expedition/expeditions`,
        auth(session.access_token),
      )
      expect(expeditions.status).toBe(200)
      expect(await readJson(expeditions)).toHaveLength(2)
    })
  })

  it('continues Daily history with an opaque cursor and rejects forged tokens', async () => {
    await withMockServer({ scenario: 'established-player' }, async () => {
      const session = await login()

      const first = await fetch(
        `${BASE}/api/daily/dailies/history?limit=1`,
        auth(session.access_token),
      )
      const firstPage = (await readJson(first)) as {
        items: unknown[]
        next_cursor: string | null
      }
      expect(firstPage.items).toHaveLength(1)
      expect(firstPage.next_cursor).not.toBeNull()
      expect(firstPage.next_cursor).not.toMatch(/^\d+$/u)

      const second = await fetch(
        `${BASE}/api/daily/dailies/history?limit=1&cursor=${encodeURIComponent(firstPage.next_cursor ?? '')}`,
        auth(session.access_token),
      )
      const secondPage = (await readJson(second)) as { items: unknown[] }
      expect(secondPage.items).toHaveLength(1)

      const forged = await fetch(
        `${BASE}/api/daily/dailies/history?cursor=not-a-cursor`,
        auth(session.access_token),
      )
      expect(forged.status).toBe(422)
    })
  })

  it('computes Daily streaks on read, handles deletion and pagination, and rejects forged cursors', async () => {
    await withMockServer({ scenario: 'established-player' }, async () => {
      const session = await login()

      // Initial history has Jan 14 COMPLETED and Jan 13 MISSED for Calibrate sensors -> current 1, best 1.
      const initial = await fetch(`${BASE}/api/daily/dailies/streaks`, auth(session.access_token))
      expect(initial.status).toBe(200)
      const initialPage = (await readJson(initial)) as {
        items: {
          daily_id: string
          is_deleted: boolean
          current_streak: number
          best_streak: number
          frozen_by_pause: boolean
        }[]
        next_cursor: string | null
      }
      expect(initialPage.items).toHaveLength(1)
      expect(initialPage.items[0]).toMatchObject({
        daily_id: FIXED_DAILY_IDS.calibrate,
        is_deleted: false,
        current_streak: 1,
        best_streak: 1,
        frozen_by_pause: false,
      })

      // Completing Calibrate sensors increments current & best to 2 without changing rewards.
      const completeRes = await fetch(
        `${BASE}/api/daily/dailies/${FIXED_DAILY_IDS.calibrate}/complete`,
        { method: 'POST', ...auth(session.access_token) },
      )
      expect(completeRes.status).toBe(200)
      expect(
        ((await readJson(completeRes)) as { awarded_materials: number }).awarded_materials,
      ).toBe(10)

      const afterComplete = await fetch(
        `${BASE}/api/daily/dailies/streaks`,
        auth(session.access_token),
      )
      const afterPage = (await readJson(afterComplete)) as {
        items: { current_streak: number; best_streak: number }[]
      }
      expect(afterPage.items[0]).toMatchObject({ current_streak: 2, best_streak: 2 })

      // Deleting Calibrate sensors sets current_streak: 0, is_deleted: true, and preserves best_streak: 2.
      const delRes = await fetch(`${BASE}/api/daily/dailies/${FIXED_DAILY_IDS.calibrate}`, {
        method: 'DELETE',
        ...auth(session.access_token),
      })
      expect(delRes.status).toBe(204)

      const withDeleted = await fetch(
        `${BASE}/api/daily/dailies/streaks?include_deleted=true`,
        auth(session.access_token),
      )
      const withDeletedPage = (await readJson(withDeleted)) as {
        items: { is_deleted: boolean; current_streak: number; best_streak: number }[]
      }
      expect(withDeletedPage.items[0]).toMatchObject({
        is_deleted: true,
        current_streak: 0,
        best_streak: 2,
      })

      const activeOnly = await fetch(
        `${BASE}/api/daily/dailies/streaks?include_deleted=false`,
        auth(session.access_token),
      )
      const activeOnlyPage = (await readJson(activeOnly)) as { items: unknown[] }
      expect(activeOnlyPage.items).toHaveLength(0)

      // Empty cursor query param treats request as page 1 (matching Go handler).
      const emptyCursor = await fetch(
        `${BASE}/api/daily/dailies/streaks?cursor=`,
        auth(session.access_token),
      )
      expect(emptyCursor.status).toBe(200)

      // Rejects forged cursor and invalid include_deleted with 422.
      const forged = await fetch(
        `${BASE}/api/daily/dailies/streaks?cursor=not-a-cursor`,
        auth(session.access_token),
      )
      expect(forged.status).toBe(422)

      const badBool = await fetch(
        `${BASE}/api/daily/dailies/streaks?include_deleted=maybe`,
        auth(session.access_token),
      )
      expect(badBool.status).toBe(422)
    })
  })

  it('handles SKIPPED transparency, frozen_by_pause edge cases, and omits deleted best_streak=0 in mock streaks', () => {
    const store = new InMemoryMockStateStore()
    const backend = new MockBackend({ scenario: 'established-player', store, responseDelayMs: 0 })
    const session = backend.login({ email: 'captain@galaxify.test', password: PASSWORD })
    const state = store.load()
    if (state === undefined) throw new Error('Expected persisted mock state')

    const dayMs = 24 * 60 * 60 * 1000
    const deletedZeroId = fixedUuid(9, 77)
    const deletedBestId = fixedUuid(9, 78)

    state.dailyHistory = [
      // Active Calibrate: COMPLETED, SKIPPED, COMPLETED -> current=2, best=2, frozen=false
      createDailyHistory(fixedUuid(9, 1), {
        daily_id: FIXED_DAILY_IDS.calibrate,
        status: 'COMPLETED',
        dueOffsetMs: -3 * dayMs,
      }),
      createDailyHistory(fixedUuid(9, 2), {
        daily_id: FIXED_DAILY_IDS.calibrate,
        status: 'SKIPPED',
        completed_at: null,
        missed_at: null,
        dueOffsetMs: -2 * dayMs,
      }),
      createDailyHistory(fixedUuid(9, 3), {
        daily_id: FIXED_DAILY_IDS.calibrate,
        status: 'COMPLETED',
        dueOffsetMs: -1 * dayMs,
      }),
      // Active Hydrate: COMPLETED, SKIPPED -> current=1, best=1, frozen=true
      createDailyHistory(fixedUuid(9, 4), {
        daily_id: FIXED_DAILY_IDS.hydrate,
        title: 'Hydrate the coolant loop',
        status: 'COMPLETED',
        dueOffsetMs: -2 * dayMs,
      }),
      createDailyHistory(fixedUuid(9, 5), {
        daily_id: FIXED_DAILY_IDS.hydrate,
        title: 'Hydrate the coolant loop',
        status: 'SKIPPED',
        completed_at: null,
        missed_at: null,
        dueOffsetMs: -1 * dayMs,
      }),
      // Active Stretch: COMPLETED, MISSED, SKIPPED -> current=0, best=1, frozen=false
      createDailyHistory(fixedUuid(9, 6), {
        daily_id: FIXED_DAILY_IDS.stretch,
        title: 'Stretch the solar sails',
        status: 'COMPLETED',
        dueOffsetMs: -3 * dayMs,
      }),
      createDailyHistory(fixedUuid(9, 7), {
        daily_id: FIXED_DAILY_IDS.stretch,
        title: 'Stretch the solar sails',
        status: 'MISSED',
        completed_at: null,
        missed_at: new Date(FIXED_MOCK_EPOCH_MS - 2 * dayMs).toISOString(),
        dueOffsetMs: -2 * dayMs,
      }),
      createDailyHistory(fixedUuid(9, 8), {
        daily_id: FIXED_DAILY_IDS.stretch,
        title: 'Stretch the solar sails',
        status: 'SKIPPED',
        completed_at: null,
        missed_at: null,
        dueOffsetMs: -1 * dayMs,
      }),
      // Deleted with best_streak == 0 (SKIPPED-only) -> omitted
      createDailyHistory(fixedUuid(9, 9), {
        daily_id: deletedZeroId,
        title: 'Never completed',
        status: 'SKIPPED',
        completed_at: null,
        missed_at: null,
        dueOffsetMs: -1 * dayMs,
      }),
      // Deleted with best_streak == 1 -> kept with current=0, frozen=false
      createDailyHistory(fixedUuid(9, 10), {
        daily_id: deletedBestId,
        title: 'Archived habit',
        status: 'COMPLETED',
        dueOffsetMs: -2 * dayMs,
      }),
      createDailyHistory(fixedUuid(9, 11), {
        daily_id: deletedBestId,
        title: 'Archived habit',
        status: 'SKIPPED',
        completed_at: null,
        missed_at: null,
        dueOffsetMs: -1 * dayMs,
      }),
    ]
    state.revision += 1
    store.save(state)

    const body = backend.listDailyStreaks(session.access_token, { include_deleted: true })
    expect(body.items).toHaveLength(4)
    expect(body.items.map((item) => item.daily_id)).not.toContain(deletedZeroId)
    expect(body.items).toEqual([
      expect.objectContaining({
        daily_id: FIXED_DAILY_IDS.calibrate,
        is_deleted: false,
        current_streak: 2,
        best_streak: 2,
        frozen_by_pause: false,
      }),
      expect.objectContaining({
        daily_id: FIXED_DAILY_IDS.hydrate,
        is_deleted: false,
        current_streak: 1,
        best_streak: 1,
        frozen_by_pause: true,
      }),
      expect.objectContaining({
        daily_id: FIXED_DAILY_IDS.stretch,
        is_deleted: false,
        current_streak: 0,
        best_streak: 1,
        frozen_by_pause: false,
      }),
      expect.objectContaining({
        daily_id: deletedBestId,
        is_deleted: true,
        current_streak: 0,
        best_streak: 1,
        frozen_by_pause: false,
      }),
    ])
  })

  it('echoes a caller request ID and fails unhandled /api/** requests loudly', async () => {
    await withMockServer({ scenario: 'established-player' }, async () => {
      const health = await fetch(`${BASE}/api/user/health`, {
        headers: { 'X-Request-Id': 'request-42' },
      })
      expect(health.headers.get('X-Request-Id')).toBe('request-42')

      const unhandled = await fetch(`${BASE}/api/mystery/route`)
      expect(unhandled.status).toBe(501)
      expect(((await readJson(unhandled)) as { error: { code: string } }).error.code).toBe(
        'MOCK_UNHANDLED_REQUEST',
      )
    })
  })

  it('rotates single-use refresh tokens and invalidates a reused family', async () => {
    await withMockServer({ scenario: 'established-player' }, async () => {
      const first = await login()
      const rotated = await fetch(
        `${BASE}/api/user/auth/refresh`,
        jsonRequest({ refresh_token: first.refresh_token }),
      )
      expect(rotated.status).toBe(200)
      const second = (await readJson(rotated)) as { refresh_token: string }
      expect(second.refresh_token).not.toBe(first.refresh_token)

      const reuse = await fetch(
        `${BASE}/api/user/auth/refresh`,
        jsonRequest({ refresh_token: first.refresh_token }),
      )
      expect(reuse.status).toBe(401)
      expect(((await readJson(reuse)) as { error: { code: string } }).error.code).toBe(
        'AUTH_INVALID_TOKEN',
      )

      const afterInvalidation = await fetch(
        `${BASE}/api/user/auth/refresh`,
        jsonRequest({ refresh_token: second.refresh_token }),
      )
      expect(afterInvalidation.status).toBe(401)
    })
  })

  it('terminates an expired session without exposing protected content', async () => {
    await withMockServer({ scenario: 'expired-session' }, async () => {
      const me = await fetch(`${BASE}/api/user/users/me`, auth('stale-token'))
      expect(me.status).toBe(401)
      expect(((await readJson(me)) as { error: { code: string } }).error.code).toBe(
        'AUTH_INVALID_TOKEN',
      )

      const refresh = await fetch(
        `${BASE}/api/user/auth/refresh`,
        jsonRequest({ refresh_token: 'unknown-token' }),
      )
      expect(refresh.status).toBe(401)
    })
  })

  it('models provisioning as a retryable not-ready window', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'provisioning', scheduler }, async () => {
      const session = await login()
      const notReady = await fetch(`${BASE}/api/daily/dailies`, auth(session.access_token))
      expect(notReady.status).toBe(503)
      expect(((await readJson(notReady)) as { error: { code: string } }).error.code).toBe(
        'DAILY_PLAYER_NOT_READY',
      )

      const missingShip = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      expect(missingShip.status).toBe(404)

      scheduler.advance(5_000)
      const ready = await fetch(`${BASE}/api/daily/dailies`, auth(session.access_token))
      expect(ready.status).toBe(200)
    })
  })

  it('returns retryable outages per service', async () => {
    await withMockServer({ scenario: 'service-outage' }, async () => {
      const loginResponse = await fetch(
        `${BASE}/api/user/auth/login`,
        jsonRequest({ email: 'captain@galaxify.test', password: PASSWORD }),
      )
      expect(loginResponse.status).toBe(503)
      expect(((await readJson(loginResponse)) as { error: { code: string } }).error.code).toBe(
        'AUTH_SERVICE_UNAVAILABLE',
      )

      const daily = await fetch(`${BASE}/api/daily/dailies`)
      expect(daily.status).toBe(503)

      const ship = await fetch(`${BASE}/api/ship/ships/me`)
      expect(ship.status).toBe(500)
    })
  })

  it('models delayed and permanently-stale propagation through the fake clock', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'delayed-propagation', scheduler }, async () => {
      const session = await login()
      const before = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      const balance = ((await readJson(before)) as { materials_balance: number }).materials_balance

      const completed = await fetch(
        `${BASE}/api/daily/dailies/${FIXED_DAILY_IDS.calibrate}/complete`,
        { method: 'POST', ...auth(session.access_token) },
      )
      expect(completed.status).toBe(200)

      const duringWindow = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      expect(
        ((await readJson(duringWindow)) as { materials_balance: number }).materials_balance,
      ).toBe(balance)

      scheduler.advance(5 * 60 * 1000 + 1)
      const reconciled = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      expect(
        ((await readJson(reconciled)) as { materials_balance: number }).materials_balance,
      ).toBe(balance + 10)

      await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 40 }, session.access_token),
      )
      scheduler.advance(5 * 60 * 1000)
      const permanentlyStale = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      // The expedition deduction never lands: the consumer is permanently stale.
      expect(
        ((await readJson(permanentlyStale)) as { materials_balance: number }).materials_balance,
      ).toBe(balance + 10)
    })
  })

  it('resolves an in-flight Expedition deterministically once the clock passes resolve_at', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'active-expedition', scheduler }, async () => {
      const session = await login()

      const current = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      const inFlight = (await readJson(current)) as { id: string; status: string }
      expect(inFlight.status).toBe('IN_FLIGHT')

      // Cross the fixed resolve time (fixed epoch + 1h): the next read
      // materializes a deterministic SUCCESS result and clears "current". The
      // original access token has also passed its 15-minute mock lifetime, so
      // the session rotates first — exactly what the browser transport does.
      scheduler.advance(60 * 60 * 1000)
      const rotated = await fetch(
        `${BASE}/api/user/auth/refresh`,
        jsonRequest({ refresh_token: session.refresh_token }),
      )
      expect(rotated.status).toBe(200)
      const refreshed = (await readJson(rotated)) as { access_token: string }
      const bearer = auth(refreshed.access_token)

      const after = await fetch(`${BASE}/api/expedition/expeditions/current`, bearer)
      expect(after.status).toBe(404)

      const detail = await fetch(`${BASE}/api/expedition/expeditions/${inFlight.id}`, bearer)
      const resolved = (await readJson(detail)) as {
        status: string
        resolved_at: string
        result: { outcome: string; material_reward: { materials: number } }
      }
      expect(resolved.status).toBe('RESOLVED')
      expect(resolved.result.outcome).toBe('SUCCESS')
      // 40 invested * 2, matching the resolved fixture reward.
      expect(resolved.result.material_reward.materials).toBe(80)

      // The Ship reward lands only after the propagation window elapses.
      const before = await fetch(`${BASE}/api/ship/ships/me`, bearer)
      expect(((await readJson(before)) as { materials_balance: number }).materials_balance).toBe(
        250,
      )
      scheduler.advance(2_000 + 1)
      const afterShip = await fetch(`${BASE}/api/ship/ships/me`, bearer)
      expect(((await readJson(afterShip)) as { materials_balance: number }).materials_balance).toBe(
        330,
      )
    })
  })

  it('resolves a low-chance Expedition to a deterministic FAILURE with zero reward', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'established-player', scheduler }, async () => {
      const session = await login()

      // A small investment yields a success chance below 0.5, so resolution
      // must fail deterministically. With the backend formula
      // `normalizedInvestment * (hullHealth / 100)` where
      // `normalizedInvestment = materials / (materials + 10)`, an investment
      // of 10 with hull_health=96 gives success_chance = 0.48.
      const launch = await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 10 }, session.access_token),
      )
      expect(launch.status).toBe(201)
      const inFlight = (await readJson(launch)) as { id: string; success_chance: number }
      expect(inFlight.success_chance).toBeLessThan(0.5)

      scheduler.advance(7 * 24 * 60 * 60 * 1000)
      const rotated = await fetch(
        `${BASE}/api/user/auth/refresh`,
        jsonRequest({ refresh_token: session.refresh_token }),
      )
      const refreshed = (await readJson(rotated)) as { access_token: string }

      const detail = await fetch(
        `${BASE}/api/expedition/expeditions/${inFlight.id}`,
        auth(refreshed.access_token),
      )
      const resolved = (await readJson(detail)) as {
        status: string
        result: { outcome: string; material_reward: { materials: number } }
      }
      expect(resolved.status).toBe('FAILED')
      expect(resolved.result.outcome).toBe('FAILURE')
      // Failure pays zero reward, matching the real worker.
      expect(resolved.result.material_reward.materials).toBe(0)

      // The failure also clears "current": a fresh Expedition can be launched.
      const current = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(refreshed.access_token),
      )
      expect(current.status).toBe(404)
    })
  })

  it('serves consistency summaries and bounded history filters over the generated contracts', async () => {
    await withMockServer(
      { scenario: 'established-player', scheduler: new ManualMockScheduler(FIXED_MOCK_EPOCH_MS) },
      async () => {
        const session = await login()

        const consistencyRes = await fetch(
          `${BASE}/api/daily/dailies/consistency?window=7d&tz=America/New_York`,
          auth(session.access_token),
        )
        expect(consistencyRes.status).toBe(200)
        const summary = (await readJson(consistencyRes)) as {
          window: string
          time_zone: string
          completed_count: number
          missed_count: number
          skipped_count: number
          consistency_rate: number | null
          daily_series: unknown[]
          per_daily: { daily_id: string }[]
          per_daily_truncated: boolean
        }
        expect(summary.window).toBe('7d')
        expect(summary.time_zone).toBe('America/New_York')
        expect(summary.completed_count).toBe(1)
        expect(summary.missed_count).toBe(1)
        expect(summary.consistency_rate).toBe(0.5)
        expect(summary.daily_series).toHaveLength(7)
        expect(summary.per_daily).toHaveLength(1)
        expect(summary.per_daily_truncated).toBe(false)

        // Empty query parameter values default cleanly (matching Go handlers).
        const emptyConsistency = await fetch(
          `${BASE}/api/daily/dailies/consistency?window=&tz=`,
          auth(session.access_token),
        )
        expect(emptyConsistency.status).toBe(200)
        const defaultSummary = (await readJson(emptyConsistency)) as {
          window: string
          time_zone: string
        }
        expect(defaultSummary.window).toBe('30d')
        expect(defaultSummary.time_zone).toBe('UTC')

        const emptyHistoryFilters = await fetch(
          `${BASE}/api/daily/dailies/history?status=&from=&to=&daily_id=&cursor=`,
          auth(session.access_token),
        )
        expect(emptyHistoryFilters.status).toBe(200)

        const invalidWindow = await fetch(
          `${BASE}/api/daily/dailies/consistency?window=14d`,
          auth(session.access_token),
        )
        expect(invalidWindow.status).toBe(422)

        const invalidTz = await fetch(
          `${BASE}/api/daily/dailies/consistency?tz=Local`,
          auth(session.access_token),
        )
        expect(invalidTz.status).toBe(422)

        const filteredHistory = await fetch(
          `${BASE}/api/daily/dailies/history?status=MISSED&daily_id=${FIXED_DAILY_IDS.calibrate}`,
          auth(session.access_token),
        )
        expect(filteredHistory.status).toBe(200)
        const missedPage = (await readJson(filteredHistory)) as { items: { status: string }[] }
        expect(missedPage.items).toHaveLength(1)
        expect(missedPage.items[0]?.status).toBe('MISSED')

        const unownedHistory = await fetch(
          `${BASE}/api/daily/dailies/history?daily_id=99999999-0000-4000-8000-000000000001`,
          auth(session.access_token),
        )
        expect(unownedHistory.status).toBe(200)
        expect(await readJson(unownedHistory)).toEqual({ items: [], next_cursor: null })

        const invalidRange = await fetch(
          `${BASE}/api/daily/dailies/history?from=2026-01-15T00:00:00Z&to=2026-01-14T00:00:00Z`,
          auth(session.access_token),
        )
        expect(invalidRange.status).toBe(422)
      },
    )
  })

  it('resets deterministically and defaults to the fixed response delay', () => {
    const backend = new MockBackend({ scenario: 'established-player' })
    expect(backend.getScenario()).toBe('established-player')
    expect(DEFAULT_MOCK_RESPONSE_DELAY_MS).toBeGreaterThan(0)

    backend.reset('damaged-ship')
    expect(backend.getScenario()).toBe('damaged-ship')
  })

  it('isolates automated state in memory and namespaces its version', () => {
    const store = new InMemoryMockStateStore()
    expect(store.load()).toBeUndefined()
    expect(new MockBackend({ scenario: 'established-player', store })).toBeDefined()

    const persisted = store.load()
    expect(persisted?.scenario).toBe('established-player')
    expect(persisted?.namespace).toBe('galaxify.mock')
    expect(persisted?.version).toBe(MOCK_STATE_VERSION)
    expect(MOCK_STATE_STORAGE_KEY).toBe(`galaxify.mock.v${MOCK_STATE_VERSION}`)
  })

  it('persists namespaced state across store instances (reload) and resets it', () => {
    window.localStorage.clear()
    const store = new LocalStorageMockStateStore(window.localStorage)
    expect(new MockBackend({ scenario: 'damaged-ship', store })).toBeDefined()

    const reloaded = new LocalStorageMockStateStore(window.localStorage)
    expect(reloaded.load()?.scenario).toBe('damaged-ship')
    reloaded.clear()
    expect(reloaded.load()).toBeUndefined()
    store.dispose()
    reloaded.dispose()
  })

  it('serves funding_pending as an active FUNDING_PENDING expedition with null resolve_at', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'funding_pending', scheduler }, async () => {
      const session = await login()
      const current = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      expect(current.status).toBe(200)
      const body = (await readJson(current)) as { status: string; resolve_at: string | null }
      expect(body.status).toBe('FUNDING_PENDING')
      expect(body.resolve_at).toBeNull()

      // Stays FUNDING_PENDING across clock advancement and blocks duplicate launches.
      scheduler.advance(60_000)
      const stillPending = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      expect(((await readJson(stillPending)) as { status: string }).status).toBe('FUNDING_PENDING')

      const conflict = await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 40 }, session.access_token),
      )
      expect(conflict.status).toBe(409)
      expect(((await readJson(conflict)) as { error: { code: string } }).error.code).toBe(
        'EXPEDITION_ALREADY_ACTIVE',
      )
    })
  })

  it('transitions funding_approved from FUNDING_PENDING to IN_FLIGHT with Ship debit', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'funding_approved', scheduler }, async () => {
      const session = await login()
      const launch = await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 40 }, session.access_token),
      )
      expect(launch.status).toBe(201)
      const created = (await readJson(launch)) as {
        id: string
        status: string
        resolve_at: string | null
      }
      expect(created.status).toBe('FUNDING_PENDING')
      expect(created.resolve_at).toBeNull()

      // Ship is not debited while FUNDING_PENDING.
      const shipBefore = (await readJson(
        await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token)),
      )) as { materials_balance: number; updated_at: string }
      expect(shipBefore.materials_balance).toBe(250)

      scheduler.advance(2_000)
      const current = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      expect(current.status).toBe(200)
      const confirmed = (await readJson(current)) as {
        id: string
        status: string
        resolve_at: string | null
      }
      expect(confirmed.id).toBe(created.id)
      expect(confirmed.status).toBe('IN_FLIGHT')
      expect(confirmed.resolve_at).not.toBeNull()

      const shipAfter = (await readJson(
        await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token)),
      )) as { materials_balance: number; updated_at: string }
      expect(shipAfter.materials_balance).toBe(210)
      expect(Date.parse(shipAfter.updated_at)).toBeGreaterThan(Date.parse(shipBefore.updated_at))
    })
  })

  it('transitions funding_rejected to FUNDING_REJECTED, clears current, and leaves Ship unchanged', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'funding_rejected', scheduler }, async () => {
      const session = await login()
      const launch = await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 40 }, session.access_token),
      )
      expect(launch.status).toBe(201)
      const created = (await readJson(launch)) as { id: string; status: string }
      expect(created.status).toBe('FUNDING_PENDING')

      scheduler.advance(2_000)
      const current = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      expect(current.status).toBe(404)

      const detail = await fetch(
        `${BASE}/api/expedition/expeditions/${created.id}`,
        auth(session.access_token),
      )
      expect(detail.status).toBe(200)
      const rejected = (await readJson(detail)) as {
        status: string
        resolve_at: string | null
      }
      expect(rejected.status).toBe('FUNDING_REJECTED')
      expect(rejected.resolve_at).toBeNull()

      const shipAfter = await fetch(`${BASE}/api/ship/ships/me`, auth(session.access_token))
      expect(((await readJson(shipAfter)) as { materials_balance: number }).materials_balance).toBe(
        250,
      )
    })
  })

  it('holds funding_delayed in FUNDING_PENDING past the 30s budget before confirming', async () => {
    const scheduler = new ManualMockScheduler(FIXED_MOCK_EPOCH_MS)
    await withMockServer({ scenario: 'funding_delayed', scheduler }, async () => {
      const session = await login()
      const launch = await fetch(
        `${BASE}/api/expedition/expeditions/launch`,
        jsonRequest({ materials_invested: 40 }, session.access_token),
      )
      expect(launch.status).toBe(201)

      scheduler.advance(35_000)
      const stillPending = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      expect(((await readJson(stillPending)) as { status: string }).status).toBe('FUNDING_PENDING')

      scheduler.advance(5 * 60 * 1000)
      const confirmed = await fetch(
        `${BASE}/api/expedition/expeditions/current`,
        auth(session.access_token),
      )
      expect(((await readJson(confirmed)) as { status: string }).status).toBe('IN_FLIGHT')
    })
  })
})
