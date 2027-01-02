process.env.TZ = 'UTC'
import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

import { SESSION_REFRESH_STORAGE_KEY } from '@/features/auth'
import { createMockTestServer, onUnhandledMockRequest } from '@/mocks'
import { createDailyHistory, FIXED_MOCK_EPOCH_MS, fixedUuid } from '@/mocks/fixtures'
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

async function renderHistory(): Promise<void> {
  renderAppAt('/dailies/history')
  expect(
    await screen.findByRole('heading', { level: 1, name: 'Daily history' }),
  ).toBeInTheDocument()
}

describe('/dailies/history', () => {
  it('groups outcomes by occurrence date in descending order', async () => {
    await renderHistory()

    const january14 = await screen.findByRole('region', { name: /January 14, 2026/ })
    expect(screen.getByRole('region', { name: /January 13, 2026/ })).toBeInTheDocument()
    // Descending order: the newer occurrence appears first in the document.
    expect(
      january14.compareDocumentPosition(screen.getByRole('region', { name: /January 13, 2026/ })),
    ).toBe(document.DOCUMENT_POSITION_FOLLOWING)

    // The most recent group comes first; both badges and effects are shown.
    expect(within(january14).getByText('Calibrate sensors')).toBeInTheDocument()
    expect(within(january14).getByText('Completed')).toBeInTheDocument()
    expect(within(january14).getByText('+10 materials')).toBeInTheDocument()
    expect(within(january14).getByText('09:00 (UTC)')).toBeInTheDocument()
    expect(within(january14).getByText('09:30')).toBeInTheDocument()

    const january13 = screen.getByRole('region', { name: /January 13, 2026/ })
    expect(within(january13).getByText('Missed')).toBeInTheDocument()
    expect(within(january13).getByText('−5 hull')).toBeInTheDocument()
  })

  it('collapses long descriptions behind a labelled disclosure', async () => {
    const user = userEvent.setup()
    await renderHistory()

    const descriptions = await screen.findAllByText('Before the next jump')
    expect(descriptions).toHaveLength(2)
    for (const description of descriptions) {
      expect(description).not.toBeVisible()
    }

    const summary = (await screen.findAllByText('Show description'))[0]
    if (summary === undefined) {
      throw new Error('Expected a disclosure summary.')
    }
    await user.click(summary)

    const opened = screen.getAllByText('Before the next jump')[0]
    if (opened === undefined) {
      throw new Error('Expected an opened description.')
    }
    expect(opened).toBeVisible()
  })

  it('shows an empty state when there is no history yet', async () => {
    server.reset('expedition-ready')
    await seedAuthenticatedSession()
    await renderHistory()

    expect(await screen.findByRole('heading', { name: 'No Daily history yet' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Create Daily' })).toBeInTheDocument()
  })

  it('pages with an opaque cursor and Load more', async () => {
    const user = userEvent.setup()
    let calls = 0
    server.server.use(
      http.get('/api/daily/dailies/history', ({ request }) => {
        calls += 1
        const url = new URL(request.url)
        if (url.searchParams.get('cursor') === null) {
          return HttpResponse.json({
            items: [olderOutcome('First page outcome', 1)],
            next_cursor: 'opaque-cursor-1',
          })
        }
        return HttpResponse.json({
          items: [olderOutcome('Second page outcome', 2)],
          next_cursor: null,
        })
      }),
    )
    await renderHistory()

    expect(await screen.findByRole('heading', { name: 'First page outcome' })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Load more' }))

    expect(await screen.findByRole('heading', { name: 'Second page outcome' })).toBeInTheDocument()
    expect(calls).toBe(2)
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument()
  })

  it('keeps loaded groups visible and makes continuation Retry local', async () => {
    const user = userEvent.setup()
    let calls = 0
    server.server.use(
      http.get('/api/daily/dailies/history', ({ request }) => {
        calls += 1
        const url = new URL(request.url)
        if (url.searchParams.get('cursor') === null) {
          return HttpResponse.json({
            items: [olderOutcome('Stable page outcome', 3)],
            next_cursor: 'opaque-cursor-1',
          })
        }
        if (calls === 2) {
          return HttpResponse.json(
            { error: { code: 'INTERNAL_ERROR', message: 'History exploded.' } },
            { status: 500 },
          )
        }
        return HttpResponse.json({
          items: [olderOutcome('Recovered page outcome', 4)],
          next_cursor: null,
        })
      }),
    )
    await renderHistory()

    expect(await screen.findByRole('heading', { name: 'Stable page outcome' })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Load more' }))

    expect(await screen.findByText('Could not load more outcomes.')).toBeInTheDocument()
    // The loaded group stays visible, Load more is hidden during failure, and Retry is footer-local.
    expect(screen.getByRole('heading', { name: 'Stable page outcome' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Retry loading more history' }))
    expect(
      await screen.findByRole('heading', { name: 'Recovered page outcome' }),
    ).toBeInTheDocument()
    expect(screen.queryByText('Could not load more outcomes.')).not.toBeInTheDocument()
  })

  it('shows an unavailable state on initial failure and recovers', async () => {
    const user = userEvent.setup()
    server.server.use(
      http.get('/api/daily/dailies/history', () =>
        HttpResponse.json(
          { error: { code: 'INTERNAL_ERROR', message: 'History exploded.' } },
          { status: 500 },
        ),
      ),
    )
    await renderHistory()
    expect(
      await screen.findByRole('heading', { name: 'Daily history is unavailable' }),
    ).toBeInTheDocument()

    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(
      await screen.findByRole('heading', { level: 2, name: /January 14, 2026/ }),
    ).toBeInTheDocument()
    expect(screen.getByText('+10 materials')).toBeInTheDocument()
  })

  it('renders SKIPPED Safe Orbit outcomes without hull damage and supports status filters with pagination reset', async () => {
    const user = userEvent.setup()
    const requests: string[] = []
    server.server.use(
      http.get('/api/daily/dailies/history', ({ request }) => {
        const url = new URL(request.url)
        requests.push(url.search)
        const status = url.searchParams.get('status')
        const cursor = url.searchParams.get('cursor')
        if (status === 'SKIPPED') {
          return HttpResponse.json({
            items: [
              createDailyHistory(fixedUuid(9, 20), {
                title: 'Paused sensor check',
                status: 'SKIPPED',
                completed_at: null,
                missed_at: null,
              }),
            ],
            next_cursor: null,
          })
        }
        if (cursor === null) {
          return HttpResponse.json({
            items: [olderOutcome('Page one item', 21)],
            next_cursor: 'opaque-cursor-page-2',
          })
        }
        return HttpResponse.json({
          items: [olderOutcome('Page two item', 22)],
          next_cursor: null,
        })
      }),
    )

    await renderHistory()
    expect(await screen.findByRole('heading', { name: 'Page one item' })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Load more' }))
    expect(await screen.findByRole('heading', { name: 'Page two item' })).toBeInTheDocument()

    // Changing status resets pagination cursor (no cursor sent on the filtered request).
    await user.click(screen.getByRole('button', { name: 'Skipped' }))
    expect(await screen.findByRole('heading', { name: 'Paused sensor check' })).toBeInTheDocument()
    expect(screen.getByText('Safe Orbit · No penalty')).toBeInTheDocument()
    expect(requests.at(-1)).toContain('status=SKIPPED')
    expect(requests.at(-1)).not.toContain('cursor=')
  })

  it('validates local date range filters and supports clearing daily_id filter', async () => {
    const user = userEvent.setup()
    renderAppAt(`/dailies/history?daily_id=${fixedUuid(1, 1)}`)
    expect(
      await screen.findByRole('heading', { level: 1, name: 'Daily history' }),
    ).toBeInTheDocument()
    expect(await screen.findByText(/Filtered by Daily:/i)).toBeInTheDocument()

    const fromInput = screen.getByLabelText('From date')
    const toInput = screen.getByLabelText('To date')
    await user.type(fromInput, '2026-01-15')
    await user.type(toInput, '2026-01-10')
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'End date must be on or after start date.',
    )

    await user.click(screen.getByRole('button', { name: 'Reset filters' }))
    expect(screen.queryByText(/Filtered by Daily:/i)).not.toBeInTheDocument()
    expect(await screen.findByRole('region', { name: /January 14, 2026/ })).toBeInTheDocument()
  })

  it('renders Preparing state on 503 DAILY_PLAYER_NOT_READY', async () => {
    server.server.use(
      http.get('/api/daily/dailies/history', () =>
        HttpResponse.json(
          { error: { code: 'DAILY_PLAYER_NOT_READY', message: 'Still provisioning.' } },
          { status: 503 },
        ),
      ),
    )

    await renderHistory()
    expect(
      await screen.findByRole('heading', { name: 'Preparing your Daily history' }),
    ).toBeInTheDocument()
  })

  it('retains loaded history on refetch failure and recovers via refresh Retry', async () => {
    const user = userEvent.setup()
    await renderHistory()
    expect(await screen.findByRole('region', { name: /January 14, 2026/ })).toBeInTheDocument()

    // Navigate to Current Dailies and complete a Daily to invalidate history cache.
    const tabs = screen.getByRole('navigation', { name: 'Dailies navigation' })
    await user.click(within(tabs).getByRole('link', { name: 'Current' }))
    await user.click(await screen.findByRole('button', { name: 'Complete Calibrate sensors' }))

    // Fail the history refetch with 503 DAILY_PLAYER_NOT_READY; loaded pages must stay visible.
    server.server.use(
      http.get('/api/daily/dailies/history', () =>
        HttpResponse.json(
          { error: { code: 'DAILY_PLAYER_NOT_READY', message: 'Temporary pause.' } },
          { status: 503 },
        ),
      ),
    )

    await user.click(
      within(screen.getByRole('navigation', { name: 'Dailies navigation' })).getByRole('link', {
        name: 'History',
      }),
    )

    expect(await screen.findByText(/Showing the last confirmed history/i)).toBeInTheDocument()
    expect(screen.getByRole('region', { name: /January 14, 2026/ })).toBeInTheDocument()
    expect(screen.queryByText('Could not load more outcomes.')).not.toBeInTheDocument()

    // Recover via refresh Retry and confirm the stale notice clears.
    server.server.resetHandlers()
    await user.click(screen.getByRole('button', { name: 'Retry history refresh' }))
    expect(await screen.findByRole('region', { name: /January 15, 2026/ })).toBeInTheDocument()
    expect(screen.queryByText(/Showing the last confirmed history/i)).not.toBeInTheDocument()
  })
})

function olderOutcome(title: string, index: number) {
  // Reuse the shared DailyHistory fixture; only the identity/title differ per
  // page so the assertion keys stay unique.
  return createDailyHistory(fixedUuid(9, index), { title })
}
