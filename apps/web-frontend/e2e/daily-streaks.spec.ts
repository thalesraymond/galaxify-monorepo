import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

import { seedAuthenticated } from './session'

const viewports = [
  { width: 320, height: 700 },
  { width: 390, height: 844 },
  { width: 1440, height: 900 },
] as const

async function expectAccessibleReflow(page: Page): Promise<void> {
  expect(await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)).toBe(
    0,
  )
  const results = await new AxeBuilder({ page })
    .withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'])
    .analyze()
  expect(results.violations).toEqual([])
}

for (const viewport of viewports) {
  test(`displays streak badge on /dailies and navigates cleanly to /dailies/insights at ${viewport.width}x${viewport.height}`, async ({
    page,
  }) => {
    await page.setViewportSize(viewport)
    await page.clock.setFixedTime(new Date('2026-01-15T09:00:00Z'))
    await seedAuthenticated(page)

    await page.goto('/dailies')
    await expect(page.getByRole('heading', { level: 1, name: 'Dailies' })).toBeVisible()
    await expect(page.getByText('1d streak')).toBeVisible()
    await expect(page.getByText('1-day streak')).toBeAttached()
    await expectAccessibleReflow(page)

    await page
      .getByRole('navigation', { name: 'Dailies navigation' })
      .getByRole('link', { name: 'Insights' })
      .click()
    await expect(page).toHaveURL(/\/dailies\/insights$/)
    await expect(page.getByRole('heading', { level: 1, name: 'Daily insights' })).toBeVisible()
    const streaks = page.getByRole('region', { name: 'Streaks' })
    await expect(streaks.getByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()
    await expectAccessibleReflow(page)
  })
}

test('renders active, paused, and deleted streaks accessibly on /dailies/insights', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.clock.setFixedTime(new Date('2026-01-15T09:00:00Z'))
  await seedAuthenticated(page)

  await page.goto('/dailies')
  await expect(page.getByRole('heading', { level: 1, name: 'Dailies' })).toBeVisible()

  await page.evaluate(() => {
    const runtime = window.__galaxifyMock
    if (runtime === undefined) throw new Error('Mock runtime is unavailable')
    runtime.backend.listDailyStreaks = () => ({
      items: [
        {
          daily_id: '00000001-0000-4000-8000-000000000001',
          title: 'Calibrate sensors',
          is_deleted: false,
          current_streak: 5,
          best_streak: 8,
          frozen_by_pause: false,
          last_resolved_at: '2026-01-14T09:30:00.000Z',
        },
        {
          daily_id: '00000001-0000-4000-8000-000000000002',
          title: 'Hydrate the coolant loop',
          is_deleted: false,
          current_streak: 3,
          best_streak: 6,
          frozen_by_pause: true,
          last_resolved_at: '2026-01-14T11:00:00.000Z',
        },
        {
          daily_id: '00000009-0000-4000-8000-000000000099',
          title: 'Decommissioned radar',
          is_deleted: true,
          current_streak: 0,
          best_streak: 7,
          frozen_by_pause: false,
          last_resolved_at: '2026-01-10T10:00:00.000Z',
        },
      ],
      next_cursor: null,
    })
  })

  await page
    .getByRole('navigation', { name: 'Dailies navigation' })
    .getByRole('link', { name: 'Insights' })
    .click()
  await expect(page.getByRole('heading', { level: 1, name: 'Daily insights' })).toBeVisible()
  const streaks = page.getByRole('region', { name: 'Streaks' })
  await expect(streaks.getByText('Paused in Safe Orbit')).toBeVisible()
  await expect(streaks.getByRole('heading', { name: 'Decommissioned radar' })).toBeVisible()
  await expect(streaks.getByText('7 days')).toBeVisible()
  await expectAccessibleReflow(page)
})

test('omits streak badges on /dailies when streak fetch fails without blocking completion', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.clock.setFixedTime(new Date('2026-01-15T09:00:00Z'))
  await seedAuthenticated(page)

  await page.goto('/dailies/history')
  await expect(page.getByRole('heading', { level: 1, name: 'Daily history' })).toBeVisible()

  await page.evaluate(() => {
    const runtime = window.__galaxifyMock
    if (runtime === undefined) throw new Error('Mock runtime is unavailable')
    runtime.backend.listDailyStreaks = () => {
      throw new Error('Daily streaks unavailable')
    }
  })

  await page
    .getByRole('navigation', { name: 'Dailies navigation' })
    .getByRole('link', { name: 'Current', exact: true })
    .click()
  await expect(page).toHaveURL(/\/dailies$/)
  await expect(page.getByRole('heading', { level: 1, name: 'Dailies' })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Calibrate sensors' })).toBeVisible()
  await expect(page.getByText(/d streak/i)).toHaveCount(0)

  await page.getByRole('button', { name: 'Complete Calibrate sensors' }).click()
  const completedSummary = page.getByText('Completed (2)')
  await expect(completedSummary).toBeVisible()
  await completedSummary.click()
  await expect(page.getByText('Completed · +10 materials')).toBeVisible()
  await expectAccessibleReflow(page)
})
