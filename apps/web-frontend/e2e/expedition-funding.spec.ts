import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

import type { MockScenarioName } from '../src/mocks/scenarios'
import { seedAuthenticated, waitForMockRuntime } from './session'

type FundingWindow = Window & {
  __fundingLaunchCalls?: number
}

const wcagLevelAaTags = ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']

async function expectAccessibleReflow(page: Page): Promise<void> {
  expect(await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)).toBe(
    0,
  )
  const results = await new AxeBuilder({ page }).withTags(wcagLevelAaTags).analyze()
  expect(results.violations).toEqual([])
}

/**
 * Resets the running MSW MockBackend to a deterministic funding scenario and
 * signs in through the UI so client-side navigation keeps the active scenario
 * intact without reloading into the default `established-player` scenario.
 */
async function signInWithScenario(page: Page, scenario: MockScenarioName): Promise<void> {
  await page.goto('/login')
  await waitForMockRuntime(page)
  await page.evaluate((targetScenario) => {
    const runtime = window.__galaxifyMock
    if (runtime === undefined) {
      throw new Error('Mock runtime is unavailable')
    }
    runtime.backend.reset(targetScenario)
  }, scenario)
  await page.getByLabel('Email').fill('captain@galaxify.test')
  await page.getByLabel('Password', { exact: true }).fill('password123')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByRole('heading', { level: 1, name: 'Dashboard' })).toBeVisible()
}

async function openExpeditionsFromNav(page: Page): Promise<void> {
  await page
    .getByRole('navigation', { name: 'Primary' })
    .getByRole('link', { name: 'Expeditions', exact: true })
    .click()
  await expect(page.getByRole('heading', { level: 1, name: 'Expeditions' })).toBeVisible()
}

async function instrumentLaunchCounter(page: Page): Promise<void> {
  await page.evaluate(() => {
    const runtime = window.__galaxifyMock
    if (runtime === undefined) {
      throw new Error('Mock runtime is unavailable')
    }
    ;(window as FundingWindow).__fundingLaunchCalls = 0
    const launch = runtime.backend.launchExpedition.bind(runtime.backend)
    runtime.backend.launchExpedition = (token, body) => {
      ;(window as FundingWindow).__fundingLaunchCalls =
        ((window as FundingWindow).__fundingLaunchCalls ?? 0) + 1
      return launch(token, body)
    }
  })
}

test.describe('Expedition funding lifecycle', () => {
  test('funding_pending renders safely on Dashboard and Expeditions without LaunchForm or countdown', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await signInWithScenario(page, 'funding_pending')

    const dashboardPanel = page.getByRole('region', { name: 'Expedition funding pending' })
    await expect(dashboardPanel).toBeVisible()
    await expect(dashboardPanel.getByText('Funding pending…')).toBeVisible()
    await expect(
      dashboardPanel.getByRole('link', { name: 'View Expedition', exact: true }),
    ).toHaveAttribute('href', '/expeditions')
    await expect(dashboardPanel.getByText(/Time remaining:/)).toHaveCount(0)
    await expectAccessibleReflow(page)

    await dashboardPanel.getByRole('link', { name: 'View Expedition', exact: true }).click()
    await expect(page.getByRole('heading', { level: 1, name: 'Expeditions' })).toBeVisible()
    const overviewPanel = page.getByRole('region', { name: 'Expedition funding pending' })
    await expect(overviewPanel).toBeVisible()
    await expect(overviewPanel.getByText('Funding pending…')).toBeVisible()
    await expect(page.getByRole('heading', { name: 'Launch an Expedition' })).toHaveCount(0)
    await expect(page.getByRole('region', { name: 'Materials' }).getByText('250')).toBeVisible()
    await expect(page.getByText('Updating…')).toHaveCount(0)
    await expectAccessibleReflow(page)

    await page.setViewportSize({ width: 320, height: 700 })
    await expectAccessibleReflow(page)
  })

  test('funding_approved transitions FUNDING_PENDING to IN_FLIGHT and reconciles Ship debit without replaying launch', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await signInWithScenario(page, 'funding_approved')
    await instrumentLaunchCounter(page)
    await openExpeditionsFromNav(page)

    await expect(page.getByRole('heading', { name: 'Launch an Expedition' })).toBeVisible()
    await page.getByLabel('Materials to invest').fill('40')
    await expect(page.getByText('Ready to launch.')).toBeVisible()
    await page.getByRole('button', { name: 'Launch Expedition' }).click()

    await expect(page.getByRole('heading', { name: 'Expedition funding pending' })).toBeVisible()
    await expect(page.getByText('Funding pending…')).toBeVisible()
    await expect(page.getByRole('heading', { name: 'Launch an Expedition' })).toHaveCount(0)
    await expect(page.getByRole('region', { name: 'Materials' }).getByText('250')).toBeVisible()

    // Bounded 2s poll observes IN_FLIGHT and reconciles the debited Ship balance.
    await expect(page.getByRole('heading', { name: 'Expedition in flight' })).toBeVisible({
      timeout: 10_000,
    })
    await expect(page.getByText(/Time remaining:/)).toBeVisible()
    await expect(
      page.getByRole('region', { name: 'Materials' }).getByText('210', { exact: true }),
    ).toBeVisible({
      timeout: 6_000,
    })
    expect(await page.evaluate(() => (window as FundingWindow).__fundingLaunchCalls)).toBe(1)
  })

  test('funding_rejected shows terminal recovery path, preserves Ship balance, renders History/Detail, and resets on reload', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await signInWithScenario(page, 'funding_rejected')
    await instrumentLaunchCounter(page)
    await openExpeditionsFromNav(page)

    await page.getByLabel('Materials to invest').fill('40')
    await expect(page.getByText('Ready to launch.')).toBeVisible()
    await page.getByRole('button', { name: 'Launch Expedition' }).click()

    await expect(page.getByRole('heading', { name: 'Expedition funding pending' })).toBeVisible()

    const rejectionPanel = page.getByRole('region', { name: 'Expedition funding rejected' })
    await expect(rejectionPanel).toBeVisible({ timeout: 10_000 })
    await expect(rejectionPanel.locator('span', { hasText: 'Funding rejected' })).toBeVisible()
    await expect(rejectionPanel.getByText(/Your Ship did not have enough materials/)).toBeVisible()
    await expect(page.getByRole('heading', { name: 'Launch an Expedition' })).toBeVisible()
    await expect(
      page.getByRole('region', { name: 'Materials' }).getByText('250', { exact: true }),
    ).toBeVisible()
    expect(await page.evaluate(() => (window as FundingWindow).__fundingLaunchCalls)).toBe(1)
    await expectAccessibleReflow(page)

    // Detail page renders FUNDING_REJECTED cleanly without countdown or celebration.
    await rejectionPanel.getByRole('link', { name: 'View Expedition detail' }).click()
    const detailPanel = page.getByRole('region', { name: 'Expedition funding rejected' })
    await expect(detailPanel).toBeVisible()
    await expect(detailPanel.locator('span', { hasText: 'Funding rejected' })).toBeVisible()
    await expect(detailPanel.getByText(/Time remaining:/)).toHaveCount(0)
    await expect(detailPanel.getByText(/Confirming your result/)).toHaveCount(0)
    await expectAccessibleReflow(page)

    // History lists the rejected Expedition with Funding rejected badge.
    await page.getByRole('link', { name: 'History', exact: true }).click()
    await expect(page.getByRole('heading', { level: 1, name: 'Expedition history' })).toBeVisible()
    await expect(page.getByRole('link', { name: /Funding rejected/ })).toBeVisible()
    await expectAccessibleReflow(page)

    // Full reload with no live transition renders LaunchForm normally without the rejection banner.
    await page.evaluate(() => {
      window.localStorage.clear()
    })
    await seedAuthenticated(page)
    await page.goto('/expeditions')
    await expect(page.getByRole('heading', { name: 'Launch an Expedition' })).toBeVisible()
    await expect(page.getByRole('heading', { name: 'Expedition funding rejected' })).toHaveCount(0)
  })

  test('funding_delayed expires after 30s active budget into Update delayed with manual Check status', async ({
    page,
  }) => {
    test.setTimeout(60_000)
    await page.setViewportSize({ width: 1440, height: 900 })
    await signInWithScenario(page, 'funding_delayed')
    await instrumentLaunchCounter(page)
    await openExpeditionsFromNav(page)

    await page.getByLabel('Materials to invest').fill('40')
    await expect(page.getByText('Ready to launch.')).toBeVisible()
    await page.getByRole('button', { name: 'Launch Expedition' }).click()

    const pendingPanel = page.getByRole('region', { name: 'Expedition funding pending' })
    await expect(pendingPanel).toBeVisible()
    await expect(pendingPanel.getByText('Funding pending…')).toBeVisible()

    // Wait for the real 30s bounded active-time schedule to expire.
    await expect(pendingPanel.getByText('Update delayed')).toBeVisible({ timeout: 40_000 })
    const checkStatus = pendingPanel.getByRole('button', { name: 'Check status' })
    await expect(checkStatus).toBeVisible()
    expect(await page.evaluate(() => (window as FundingWindow).__fundingLaunchCalls)).toBe(1)
    await expectAccessibleReflow(page)

    // Manual Check status checks GET /expeditions/current without replaying launch.
    await checkStatus.click()
    await expect(pendingPanel.getByText('Funding pending…')).toBeVisible()
    expect(await page.evaluate(() => (window as FundingWindow).__fundingLaunchCalls)).toBe(1)
  })
})
