process.env.TZ = 'UTC'
import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

import { SESSION_REFRESH_STORAGE_KEY } from '@/features/auth'
import { createMockTestServer, ManualMockScheduler, onUnhandledMockRequest } from '@/mocks'
import { FIXED_DAILY_IDS, FIXED_MOCK_EPOCH_MS, fixedUuid } from '@/mocks/fixtures'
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
    expect(screen.getByText('Retired morning check')).toBeInTheDocument()
    expect(screen.getByText('Deleted')).toBeInTheDocument()
    expect(screen.getByText('Calibrate sensors (renamed)')).toBeInTheDocument()
    expect(screen.getByText(/Showing the top 50 Dailies by activity/i)).toBeInTheDocument()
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
