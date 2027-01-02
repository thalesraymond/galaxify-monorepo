process.env.TZ = 'UTC'
import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

import { SESSION_REFRESH_STORAGE_KEY } from '@/features/auth'
import { createMockTestServer, ManualMockScheduler, onUnhandledMockRequest } from '@/mocks'
import {
  createDailyStreak,
  FIXED_DAILY_IDS,
  FIXED_MOCK_EPOCH_MS,
  fixedUuid,
} from '@/mocks/fixtures'
import { renderAppAt } from '@/test/renderApp'

const server = createMockTestServer({
  scenario: 'established-player',
  scheduler: new ManualMockScheduler(FIXED_MOCK_EPOCH_MS),
})

beforeAll(() => {
  server.server.listen({ onUnhandledRequest: onUnhandledMockRequest })
})

afterEach(() => {
  server.server.resetHandlers()
  server.reset('established-player')
  vi.useRealTimers()
})

afterAll(() => {
  server.stop()
})

beforeEach(async () => {
  window.localStorage.clear()
  vi.setSystemTime(new Date(FIXED_MOCK_EPOCH_MS))
  await seedAuthenticatedSession()
})

async function seedAuthenticatedSession(): Promise<void> {
  const response = await fetch('/api/user/auth/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ email: 'captain@galaxify.test', password: 'password123' }),
  })
  const body = (await response.json()) as { refresh_token: string }
  window.localStorage.setItem(
    SESSION_REFRESH_STORAGE_KEY,
    JSON.stringify({ version: 1, refreshToken: body.refresh_token }),
  )
}

async function renderInsights(path = '/dailies/insights'): Promise<void> {
  renderAppAt(path)
  expect(
    await screen.findByRole('heading', { level: 1, name: 'Daily insights' }),
  ).toBeInTheDocument()
}

describe('/dailies/insights', () => {
  it('renders summary telemetry, accessible SVG chart, semantic table, and per-Daily drilldowns', async () => {
    await renderInsights()

    expect(await screen.findByRole('heading', { name: '30-day consistency' })).toBeInTheDocument()
    const overview = screen.getByRole('region', { name: '30-day consistency' })
    expect(within(overview).getByText('50%')).toBeInTheDocument()
    expect(within(overview).getByText('1 of 2 resolved')).toBeInTheDocument()

    // Accessible chart has role="img" and concise summary aria-label.
    const chart = screen.getByRole('img', {
      name: /Daily outcomes over the last 30 days.*50% consistency, 1 completed, 1 missed, 0 skipped/i,
    })
    expect(chart).toBeInTheDocument()

    // Semantic table equivalent with 30 contiguous local calendar date rows.
    const table = screen.getByRole('table', { name: /Daily outcomes for the last 30 days/i })
    expect(within(table).getByRole('columnheader', { name: 'Date' })).toBeInTheDocument()
    expect(within(table).getByRole('columnheader', { name: 'Completed' })).toBeInTheDocument()
    expect(within(table).getByRole('columnheader', { name: 'Missed' })).toBeInTheDocument()
    expect(within(table).getByRole('columnheader', { name: 'Skipped' })).toBeInTheDocument()
    expect(within(table).getByRole('columnheader', { name: 'Consistency' })).toBeInTheDocument()
    // 1 header row + 30 data rows
    expect(within(table).getAllByRole('row')).toHaveLength(31)

    // Per-Daily drilldown link points to filtered /dailies/history.
    const drilldown = screen.getByRole('link', { name: 'View history for Calibrate sensors' })
    expect(drilldown).toHaveAttribute(
      'href',
      `/dailies/history?daily_id=${FIXED_DAILY_IDS.calibrate}`,
    )
  })

  it('switches between 7d and 30d windows and preserves exact contiguous DST series', async () => {
    const user = userEvent.setup()
    const requestedWindows: string[] = []
    server.server.use(
      http.get('/api/daily/dailies/consistency', ({ request }) => {
        const url = new URL(request.url)
        const win = url.searchParams.get('window') ?? '30d'
        requestedWindows.push(win)
        if (win === '7d') {
          // Deterministic 7-day spring-forward fixture (2026-03-08 is a 23h day in America/New_York).
          return HttpResponse.json({
            window: '7d',
            time_zone: 'America/New_York',
            completed_count: 3,
            missed_count: 1,
            skipped_count: 2,
            consistency_rate: 0.75,
            daily_series: [
              { date: '2026-03-04', completed_count: 0, missed_count: 0, skipped_count: 0 },
              { date: '2026-03-05', completed_count: 0, missed_count: 0, skipped_count: 0 },
              { date: '2026-03-06', completed_count: 1, missed_count: 0, skipped_count: 0 },
              { date: '2026-03-07', completed_count: 0, missed_count: 1, skipped_count: 1 },
              { date: '2026-03-08', completed_count: 1, missed_count: 0, skipped_count: 0 },
              { date: '2026-03-09', completed_count: 0, missed_count: 0, skipped_count: 1 },
              { date: '2026-03-10', completed_count: 1, missed_count: 0, skipped_count: 0 },
            ],
            per_daily: [
              {
                daily_id: fixedUuid(9, 1),
                title: 'Retired morning check',
                is_deleted: true,
                completed_count: 1,
                missed_count: 1,
                skipped_count: 0,
                consistency_rate: 0.5,
              },
              {
                daily_id: FIXED_DAILY_IDS.calibrate,
                title: 'Calibrate sensors (renamed)',
                is_deleted: false,
                completed_count: 2,
                missed_count: 0,
                skipped_count: 2,
                consistency_rate: 1,
              },
            ],
            per_daily_truncated: true,
          })
        }
        return HttpResponse.json({
          window: '30d',
          time_zone: 'UTC',
          completed_count: 1,
          missed_count: 1,
          skipped_count: 0,
          consistency_rate: 0.5,
          daily_series: Array.from({ length: 30 }, (_, i) => ({
            date: `2026-01-${String((i % 28) + 1).padStart(2, '0')}`,
            completed_count: 0,
            missed_count: 0,
            skipped_count: 0,
          })),
          per_daily: [],
          per_daily_truncated: false,
        })
      }),
    )

    await renderInsights()
    await screen.findByRole('heading', { name: '30-day consistency' })

    const btn7d = screen.getByRole('button', { name: '7 days' })
    await user.click(btn7d)

    expect(await screen.findByRole('heading', { name: '7-day consistency' })).toBeInTheDocument()
    expect(btn7d).toHaveAttribute('aria-pressed', 'true')
    expect(requestedWindows).toEqual(['30d', '7d'])

    const table = screen.getByRole('table', {
      name: 'Daily outcomes for the last 7 days (America/New_York)',
    })
    expect(within(table).getAllByRole('row')).toHaveLength(8) // header + 7 contiguous days
    expect(within(table).getByRole('rowheader', { name: 'March 8, 2026' })).toBeInTheDocument()

    // Deleted Daily badge, edited active Daily title, and truncation notice.
    const perDaily = screen.getByRole('region', { name: 'Per-Daily consistency' })
    expect(within(perDaily).getByText('Retired morning check')).toBeInTheDocument()
    expect(within(perDaily).getByText('Deleted')).toBeInTheDocument()
    expect(within(perDaily).getByText('Calibrate sensors (renamed)')).toBeInTheDocument()
    expect(
      within(perDaily).getByText(/Showing the top 50 Dailies by activity/i),
    ).toBeInTheDocument()
  })

  it('shows supportive copy without a 0% badge when all outcomes were paused in Safe Orbit', async () => {
    server.server.use(
      http.get('/api/daily/dailies/consistency', () =>
        HttpResponse.json({
          window: '7d',
          time_zone: 'UTC',
          completed_count: 0,
          missed_count: 0,
          skipped_count: 3,
          consistency_rate: null,
          daily_series: [
            { date: '2026-01-09', completed_count: 0, missed_count: 0, skipped_count: 0 },
            { date: '2026-01-10', completed_count: 0, missed_count: 0, skipped_count: 1 },
            { date: '2026-01-11', completed_count: 0, missed_count: 0, skipped_count: 1 },
            { date: '2026-01-12', completed_count: 0, missed_count: 0, skipped_count: 1 },
            { date: '2026-01-13', completed_count: 0, missed_count: 0, skipped_count: 0 },
            { date: '2026-01-14', completed_count: 0, missed_count: 0, skipped_count: 0 },
            { date: '2026-01-15', completed_count: 0, missed_count: 0, skipped_count: 0 },
          ],
          per_daily: [
            {
              daily_id: FIXED_DAILY_IDS.calibrate,
              title: 'Calibrate sensors',
              is_deleted: false,
              completed_count: 0,
              missed_count: 0,
              skipped_count: 3,
              consistency_rate: null,
            },
          ],
          per_daily_truncated: false,
        }),
      ),
    )

    await renderInsights('/dailies/insights?window=7d')

    expect(
      await screen.findByText(/All 3 archived outcomes in this window were paused in Safe Orbit/i),
    ).toBeInTheDocument()
    expect(screen.getByText('Not yet calculated')).toBeInTheDocument()
    expect(screen.queryByText('0%')).not.toBeInTheDocument()
  })

  it('shows a supportive empty state with no 0% badge when there is no history', async () => {
    server.reset('expedition-ready')
    await seedAuthenticatedSession()
    await renderInsights()

    expect(
      await screen.findByRole('heading', { name: 'No consistency data yet' }),
    ).toBeInTheDocument()
    expect(screen.queryByText('0%')).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open Dailies' })).toHaveAttribute('href', '/dailies')
  })

  it('renders Preparing state on 503 DAILY_PLAYER_NOT_READY and recovers on Retry', async () => {
    const user = userEvent.setup()
    server.server.use(
      http.get('/api/daily/dailies/consistency', () =>
        HttpResponse.json(
          { error: { code: 'DAILY_PLAYER_NOT_READY', message: 'Still provisioning.' } },
          { status: 503 },
        ),
      ),
    )

    await renderInsights()
    expect(
      await screen.findByRole('heading', { name: 'Preparing your Daily insights' }),
    ).toBeInTheDocument()

    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('heading', { name: '30-day consistency' })).toBeInTheDocument()
  })

  it('renders UnavailableState on error and recovers on Retry', async () => {
    const user = userEvent.setup()
    server.server.use(
      http.get('/api/daily/dailies/consistency', () =>
        HttpResponse.json(
          { error: { code: 'INTERNAL_ERROR', message: 'Summary exploded.' } },
          { status: 500 },
        ),
      ),
    )

    await renderInsights()
    expect(
      await screen.findByRole('heading', { name: 'Daily insights are unavailable' }),
    ).toBeInTheDocument()

    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('heading', { name: '30-day consistency' })).toBeInTheDocument()
  })

  it('navigates to filtered /dailies/history when clicking View history on a Daily', async () => {
    const user = userEvent.setup()
    await renderInsights()

    const link = await screen.findByRole('link', { name: 'View history for Calibrate sensors' })
    await user.click(link)

    expect(
      await screen.findByRole('heading', { level: 1, name: 'Daily history' }),
    ).toBeInTheDocument()
    expect(await screen.findByText(/Filtered by Daily:/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Clear Daily filter' })).toBeInTheDocument()
  })

  it('retains confirmed insights on refetch failure after Daily completion and recovers on Retry', async () => {
    const user = userEvent.setup()
    await renderInsights()
    expect(await screen.findByRole('heading', { name: '30-day consistency' })).toBeInTheDocument()

    // Switch to Current Dailies and complete a pending Daily to invalidate consistency cache.
    const tabs = screen.getByRole('navigation', { name: 'Dailies navigation' })
    await user.click(within(tabs).getByRole('link', { name: 'Current' }))
    const completeButton = await screen.findByRole('button', { name: 'Complete Calibrate sensors' })
    await user.click(completeButton)

    // Fail the background consistency refetch with 503 DAILY_PLAYER_NOT_READY.
    server.server.use(
      http.get('/api/daily/dailies/consistency', () =>
        HttpResponse.json(
          { error: { code: 'DAILY_PLAYER_NOT_READY', message: 'Temporary pause.' } },
          { status: 503 },
        ),
      ),
    )

    await user.click(
      within(screen.getByRole('navigation', { name: 'Dailies navigation' })).getByRole('link', {
        name: 'Insights',
      }),
    )

    // Previously confirmed summary remains visible alongside stale notice + Retry.
    expect(await screen.findByText(/Showing the last confirmed insights/i)).toBeInTheDocument()
    expect(screen.getByRole('heading', { name: '30-day consistency' })).toBeInTheDocument()

    // Recover on Retry and confirm updated count reflects the newly completed Daily.
    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry insights refresh' }))
    expect(await screen.findByText('2 of 3 resolved')).toBeInTheDocument()
    expect(screen.queryByText(/Showing the last confirmed insights/i)).not.toBeInTheDocument()
  })
})

describe('/dailies/insights streaks', () => {
  it('displays active, paused, reset, skipped-only, and deleted Dailies accessibly without economic bonuses', async () => {
    server.server.use(
      http.get('/api/daily/dailies/streaks', () =>
        HttpResponse.json({
          items: [
            createDailyStreak(FIXED_DAILY_IDS.calibrate, {
              title: 'Calibrate sensors',
              current_streak: 5,
              best_streak: 8,
              frozen_by_pause: false,
            }),
            createDailyStreak(FIXED_DAILY_IDS.hydrate, {
              title: 'Hydrate coolant',
              current_streak: 3,
              best_streak: 6,
              frozen_by_pause: true,
            }),
            createDailyStreak(FIXED_DAILY_IDS.stretch, {
              title: 'Reset after miss',
              current_streak: 0,
              best_streak: 4,
              frozen_by_pause: false,
            }),
            createDailyStreak(fixedUuid(9, 10), {
              title: 'Skipped only daily',
              current_streak: 0,
              best_streak: 0,
              frozen_by_pause: false,
            }),
            createDailyStreak(fixedUuid(9, 11), {
              title: 'Decommissioned radar',
              is_deleted: true,
              current_streak: 0,
              best_streak: 7,
              frozen_by_pause: false,
            }),
          ],
          next_cursor: null,
        }),
      ),
    )

    await renderInsights()

    const activeSection = await screen.findByRole('region', { name: 'Active Dailies' })
    expect(within(activeSection).getByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()
    expect(within(activeSection).getByText('5 days')).toBeVisible()
    expect(within(activeSection).getByText('8 days')).toBeVisible()

    // Paused streak shows explicit accessible indicator.
    expect(within(activeSection).getByRole('heading', { name: 'Hydrate coolant' })).toBeVisible()
    expect(within(activeSection).getByText('Paused in Safe Orbit')).toBeVisible()
    // Only the paused daily with current_streak > 0 gets the paused badge.
    expect(within(activeSection).getAllByText('Paused in Safe Orbit')).toHaveLength(1)

    // Reset and skipped-only rows render cleanly without paused status.
    expect(within(activeSection).getByRole('heading', { name: 'Reset after miss' })).toBeVisible()
    expect(within(activeSection).getByText('4 days')).toBeVisible()
    expect(within(activeSection).getByRole('heading', { name: 'Skipped only daily' })).toBeVisible()

    // Deleted daily shows preserved best streak and no active streak.
    const deletedSection = screen.getByRole('region', { name: 'Deleted Dailies' })
    expect(
      within(deletedSection).getByRole('heading', { name: 'Decommissioned radar' }),
    ).toBeVisible()
    expect(within(deletedSection).getByText('Deleted')).toBeVisible()
    expect(within(deletedSection).getByText('7 days')).toBeVisible()
    expect(within(deletedSection).queryByText('Current streak')).not.toBeInTheDocument()

    // Informational only: no bonus or multiplier language anywhere.
    expect(screen.queryByText(/multiplier|bonus/i)).not.toBeInTheDocument()
  })

  it('shows an empty state when no streaks exist yet', async () => {
    server.reset('expedition-ready')
    await seedAuthenticatedSession()
    await renderInsights()

    expect(await screen.findByRole('heading', { name: 'No streaks yet' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'View Dailies' })).toHaveAttribute('href', '/dailies')
  })

  it('shows a preparing state on 503 DAILY_PLAYER_NOT_READY and recovers on Retry', async () => {
    const user = userEvent.setup()
    server.server.use(
      http.get('/api/daily/dailies/streaks', () =>
        HttpResponse.json(
          { error: { code: 'DAILY_PLAYER_NOT_READY', message: 'Still preparing.' } },
          { status: 503 },
        ),
      ),
    )

    await renderInsights()
    const streaksSection = screen.getByRole('region', { name: 'Streaks' })
    expect(
      await within(streaksSection).findByRole('heading', { name: 'Preparing your streaks' }),
    ).toBeVisible()
    expect(within(streaksSection).getByText('Preparing…')).toBeVisible()

    server.server.resetHandlers()
    await user.click(within(streaksSection).getByRole('button', { name: 'Retry' }))
    expect(
      await within(streaksSection).findByRole('heading', { name: 'Calibrate sensors' }),
    ).toBeVisible()
  })

  it('shows an unavailable state on initial error and recovers on Retry', async () => {
    const user = userEvent.setup()
    server.server.use(
      http.get('/api/daily/dailies/streaks', () =>
        HttpResponse.json(
          { error: { code: 'INTERNAL_ERROR', message: 'Streaks exploded.' } },
          { status: 500 },
        ),
      ),
    )

    await renderInsights()
    const streaksSection = screen.getByRole('region', { name: 'Streaks' })
    expect(
      await within(streaksSection).findByRole('heading', { name: 'Streaks are unavailable' }),
    ).toBeVisible()

    server.server.resetHandlers()
    await user.click(within(streaksSection).getByRole('button', { name: 'Retry' }))
    expect(
      await within(streaksSection).findByRole('heading', { name: 'Calibrate sensors' }),
    ).toBeVisible()
  })

  it('pages streaks with Load more and keeps loaded rows visible on continuation failure', async () => {
    const user = userEvent.setup()
    let calls = 0
    server.server.use(
      http.get('/api/daily/dailies/streaks', ({ request }) => {
        calls += 1
        const cursor = new URL(request.url).searchParams.get('cursor')
        if (cursor === null) {
          return HttpResponse.json({
            items: [
              createDailyStreak(fixedUuid(9, 1), {
                title: 'First streak item',
                current_streak: 4,
                best_streak: 4,
              }),
            ],
            next_cursor: 'opaque-streak-cursor-1',
          })
        }
        if (calls === 2) {
          return HttpResponse.json(
            { error: { code: 'INTERNAL_ERROR', message: 'Page 2 failed.' } },
            { status: 500 },
          )
        }
        return HttpResponse.json({
          items: [
            createDailyStreak(fixedUuid(9, 2), {
              title: 'Second streak item',
              is_deleted: true,
              current_streak: 0,
              best_streak: 3,
            }),
          ],
          next_cursor: null,
        })
      }),
    )

    await renderInsights()
    const streaksSection = screen.getByRole('region', { name: 'Streaks' })
    expect(
      await within(streaksSection).findByRole('heading', { name: 'First streak item' }),
    ).toBeVisible()

    await user.click(within(streaksSection).getByRole('button', { name: 'Load more' }))
    expect(await within(streaksSection).findByText('Could not load more streaks.')).toBeVisible()
    expect(within(streaksSection).getByRole('heading', { name: 'First streak item' })).toBeVisible()
    expect(
      within(streaksSection).queryByRole('button', { name: 'Load more' }),
    ).not.toBeInTheDocument()

    await user.click(
      within(streaksSection).getByRole('button', { name: 'Retry loading more streaks' }),
    )
    expect(
      await within(streaksSection).findByRole('heading', { name: 'Second streak item' }),
    ).toBeVisible()
    expect(
      within(streaksSection).queryByText('Could not load more streaks.'),
    ).not.toBeInTheDocument()
    expect(
      within(streaksSection).queryByRole('button', { name: 'Load more' }),
    ).not.toBeInTheDocument()
  })

  it('retains loaded streaks with stale notice on refetch failure and recovers via Retry', async () => {
    const user = userEvent.setup()
    let failInsightsRefetch = false
    let insightsCalls = 0
    server.server.use(
      http.get('/api/daily/dailies/streaks', ({ request }) => {
        const includeDeleted = new URL(request.url).searchParams.get('include_deleted')
        if (includeDeleted === 'false') {
          return HttpResponse.json({ items: [], next_cursor: null })
        }
        insightsCalls += 1
        if (failInsightsRefetch) {
          return HttpResponse.json(
            { error: { code: 'INTERNAL_ERROR', message: 'Refresh exploded.' } },
            { status: 500 },
          )
        }
        return HttpResponse.json({
          items: [
            createDailyStreak(FIXED_DAILY_IDS.calibrate, {
              title: insightsCalls === 1 ? 'Calibrate sensors' : 'Calibrate sensors refreshed',
              current_streak: insightsCalls === 1 ? 2 : 3,
              best_streak: 3,
            }),
          ],
          next_cursor: null,
        })
      }),
    )

    await renderInsights()
    const streaksSection = screen.getByRole('region', { name: 'Streaks' })
    expect(
      await within(streaksSection).findByRole('heading', { name: 'Calibrate sensors' }),
    ).toBeVisible()

    // Navigate to Current, complete a Daily (invalidating streaks), then return while refetch fails.
    await user.click(
      within(screen.getByRole('navigation', { name: 'Dailies navigation' })).getByRole('link', {
        name: 'Current',
      }),
    )
    expect(await screen.findByRole('heading', { level: 1, name: 'Dailies' })).toBeVisible()
    failInsightsRefetch = true
    await user.click(await screen.findByRole('button', { name: 'Complete Calibrate sensors' }))
    await user.click(
      within(screen.getByRole('navigation', { name: 'Dailies navigation' })).getByRole('link', {
        name: 'Insights',
      }),
    )

    const returnedStreaks = screen.getByRole('region', { name: 'Streaks' })
    expect(
      await within(returnedStreaks).findByText(
        'Showing the last confirmed streaks — refresh failed.',
      ),
    ).toBeVisible()
    expect(
      within(returnedStreaks).getByRole('heading', { name: 'Calibrate sensors' }),
    ).toBeVisible()
    expect(
      within(returnedStreaks).queryByText('Could not load more streaks.'),
    ).not.toBeInTheDocument()

    failInsightsRefetch = false
    await user.click(within(returnedStreaks).getByRole('button', { name: 'Retry streaks refresh' }))
    expect(
      await within(returnedStreaks).findByRole('heading', { name: 'Calibrate sensors refreshed' }),
    ).toBeVisible()
    expect(
      within(returnedStreaks).queryByText('Showing the last confirmed streaks — refresh failed.'),
    ).not.toBeInTheDocument()
  })
})
