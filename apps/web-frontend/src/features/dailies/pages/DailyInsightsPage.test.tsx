process.env.TZ = 'UTC'
import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

import { SESSION_REFRESH_STORAGE_KEY } from '@/features/auth'
import { createMockTestServer, onUnhandledMockRequest } from '@/mocks'
import {
  createDailyStreak,
  FIXED_DAILY_IDS,
  FIXED_MOCK_EPOCH_MS,
  fixedUuid,
} from '@/mocks/fixtures'
import { renderAppAt } from '@/test/renderApp'

const server = createMockTestServer({ scenario: 'established-player' })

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

async function renderInsights(): Promise<void> {
  renderAppAt('/dailies/insights')
  expect(
    await screen.findByRole('heading', { level: 1, name: 'Daily insights' }),
  ).toBeInTheDocument()
}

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
    expect(await screen.findByRole('heading', { name: 'Preparing your streaks' })).toBeVisible()
    expect(screen.getByText('Preparing…')).toBeVisible()

    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()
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
    expect(await screen.findByRole('heading', { name: 'Streaks are unavailable' })).toBeVisible()

    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()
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
    expect(await screen.findByRole('heading', { name: 'First streak item' })).toBeVisible()

    await user.click(screen.getByRole('button', { name: 'Load more' }))
    expect(await screen.findByText('Could not load more streaks.')).toBeVisible()
    expect(screen.getByRole('heading', { name: 'First streak item' })).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Retry loading more streaks' }))
    expect(await screen.findByRole('heading', { name: 'Second streak item' })).toBeVisible()
    expect(screen.queryByText('Could not load more streaks.')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument()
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
    expect(await screen.findByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()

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

    expect(
      await screen.findByText('Showing the last confirmed streaks — refresh failed.'),
    ).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()
    expect(screen.queryByText('Could not load more streaks.')).not.toBeInTheDocument()

    failInsightsRefetch = false
    await user.click(screen.getByRole('button', { name: 'Retry streaks refresh' }))
    expect(
      await screen.findByRole('heading', { name: 'Calibrate sensors refreshed' }),
    ).toBeVisible()
    expect(
      screen.queryByText('Showing the last confirmed streaks — refresh failed.'),
    ).not.toBeInTheDocument()
  })
})
