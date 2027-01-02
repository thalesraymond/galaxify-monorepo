import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

import { seedAuthenticated } from './session'

const wcagLevelAaTags = new Set(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'])

const viewports = [
  { width: 320, height: 700 },
  { width: 390, height: 844 },
  { width: 768, height: 1024 },
  { width: 1440, height: 900 },
] as const

async function expectNoWcagAaViolations(page: Page): Promise<void> {
  const results = await new AxeBuilder({ page }).analyze()
  const blockingViolations = results.violations.filter((violation) =>
    violation.tags.some((tag) => wcagLevelAaTags.has(tag)),
  )
  expect(blockingViolations, JSON.stringify(blockingViolations, null, 2)).toEqual([])
}

async function expectNoHorizontalScroll(page: Page): Promise<void> {
  const overflow = await page.evaluate(
    () =>
      (document.scrollingElement ?? document.documentElement).scrollWidth -
      document.documentElement.clientWidth,
  )
  expect(overflow).toBeLessThanOrEqual(0)
}

test('Daily insights renders accessible chart, semantic table, window toggle, and drilldown with zero WCAG AA violations', async ({
  page,
}) => {
  await page.clock.setFixedTime(new Date('2026-01-15T09:00:00Z'))
  await seedAuthenticated(page)
  await page.goto('/dailies/insights')
  await expect(page.getByRole('heading', { level: 1, name: 'Daily insights' })).toBeVisible()
  await expect(page.getByRole('heading', { name: '30-day consistency' })).toBeVisible()
  await expect(
    page.getByRole('img', { name: /Daily outcomes over the last 30 days/i }),
  ).toBeVisible()
  await expect(
    page.getByRole('table', { name: /Daily outcomes for the last 30 days/i }),
  ).toBeVisible()

  for (const viewport of viewports) {
    await page.setViewportSize(viewport)
    await expectNoHorizontalScroll(page)
    await expectNoWcagAaViolations(page)
  }

  // Toggle to 7d window and verify URL + exact 7-row semantic table.
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.getByRole('button', { name: '7 days' }).click()
  await expect(page).toHaveURL(/\/dailies\/insights\?window=7d$/)
  await expect(page.getByRole('heading', { name: '7-day consistency' })).toBeVisible()
  const table7d = page.getByRole('table', { name: /Daily outcomes for the last 7 days/i })
  await expect(table7d.getByRole('row')).toHaveCount(8)
  await expectNoWcagAaViolations(page)

  // Drill down from per-Daily breakdown to filtered /dailies/history.
  await page.getByRole('link', { name: 'View history for Calibrate sensors' }).click()
  await expect(page).toHaveURL(/\/dailies\/history\?daily_id=/)
  await expect(page.getByRole('heading', { level: 1, name: 'Daily history' })).toBeVisible()
  await expect(page.getByText(/Filtered by Daily:/i)).toBeVisible()
  await expectNoWcagAaViolations(page)

  // Filter history by status and reset filters.
  await page.getByRole('button', { name: 'Missed', exact: true }).click()
  await expect(page).toHaveURL(/status=MISSED/)
  await expect(page.getByRole('region', { name: /January 13, 2026/ })).toBeVisible()
  await expect(page.getByRole('region', { name: /January 14, 2026/ })).toBeHidden()

  await page.getByRole('button', { name: 'Reset filters' }).click()
  await expect(page).toHaveURL(/\/dailies\/history$/)
  await expect(page.getByRole('region', { name: /January 14, 2026/ })).toBeVisible()
  await expectNoHorizontalScroll(page)
  await expectNoWcagAaViolations(page)
})
