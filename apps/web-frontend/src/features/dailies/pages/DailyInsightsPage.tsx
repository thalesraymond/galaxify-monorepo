import { useQuery } from '@tanstack/react-query'
import { useMemo, type ReactNode } from 'react'
import { Link, useSearchParams } from 'react-router'

import type { ConsistencyWindow } from '@/api/generated/daily/types.gen'
import { isApiHttpError } from '@/api/transport'
import { useApiTransport } from '@/shared/api/TransportContext'
import {
  Button,
  ContentSurface,
  EmptyState,
  LocalTabs,
  Skeleton,
  StatusBadge,
  UnavailableState,
} from '@/shared/ui'
import { PageHeader } from '@/shared/ui/PageHeader'

import { browserTimeZone, dailyConsistencyQueryKey, getDailyConsistency } from '../api/dailyApi'
import { ConsistencyChart } from '../components/ConsistencyChart'
import { formatOccurrenceDate } from '../lib/dailyTime'
import { dailyTabs } from '../navigation'
import styles from './DailyInsightsPage.module.css'

const WINDOW_OPTIONS: readonly { readonly value: ConsistencyWindow; readonly label: string }[] = [
  { value: '7d', label: '7 days' },
  { value: '30d', label: '30 days' },
]

function parseWindowParam(value: string | null): ConsistencyWindow {
  return value === '7d' ? '7d' : '30d'
}

function formatRate(rate: number | null): string {
  if (rate === null) {
    return '—'
  }
  return `${Math.round(rate * 100)}%`
}

export function DailyInsightsPage() {
  const transport = useApiTransport()
  const [searchParams, setSearchParams] = useSearchParams()
  const windowValue = parseWindowParam(searchParams.get('window'))
  const timeZone = useMemo(() => browserTimeZone(), [])

  const consistencyQuery = useQuery({
    queryKey: dailyConsistencyQueryKey({ window: windowValue, tz: timeZone }),
    queryFn: ({ signal }) =>
      getDailyConsistency(transport, { window: windowValue, tz: timeZone }, signal),
    retry: false,
  })

  const selectWindow = (nextWindow: ConsistencyWindow): void => {
    const next = new URLSearchParams(searchParams)
    if (nextWindow === '30d') {
      next.delete('window')
    } else {
      next.set('window', nextWindow)
    }
    setSearchParams(next)
  }

  let body: ReactNode
  if (consistencyQuery.isPending) {
    body = (
      <div className={styles.sections} aria-hidden="true">
        <ContentSurface>
          <Skeleton lines={3} />
        </ContentSurface>
        <ContentSurface>
          <Skeleton lines={6} />
        </ContentSurface>
      </div>
    )
  } else if (
    consistencyQuery.data === undefined &&
    isApiHttpError(consistencyQuery.error, 'DAILY_PLAYER_NOT_READY')
  ) {
    body = (
      <ContentSurface tone="raised">
        <div className={styles.preparing}>
          <StatusBadge status="preparing" />
          <h2>Preparing your Daily insights</h2>
          <p>Your Daily history is still being prepared. This usually takes a few moments.</p>
          <Button
            variant="secondary"
            onClick={() => {
              void consistencyQuery.refetch()
            }}
          >
            Retry
          </Button>
        </div>
      </ContentSurface>
    )
  } else if (consistencyQuery.data === undefined) {
    body = (
      <UnavailableState
        title="Daily insights are unavailable"
        description="We could not load your consistency summary. Try again when you are ready."
        onRetry={() => {
          void consistencyQuery.refetch()
        }}
      />
    )
  } else {
    const summary = consistencyQuery.data
    const resolvedTotal = summary.completed_count + summary.missed_count
    const totalActivity = resolvedTotal + summary.skipped_count
    const windowDays = summary.window === '7d' ? 7 : 30

    const staleNotice = consistencyQuery.isRefetchError ? (
      <div className={styles.staleNote} role="alert">
        <StatusBadge status="error" />
        <span>Showing the last confirmed insights — refresh failed.</span>
        <Button
          aria-label="Retry insights refresh"
          variant="secondary"
          onClick={() => {
            void consistencyQuery.refetch()
          }}
        >
          Retry
        </Button>
      </div>
    ) : null

    if (totalActivity === 0) {
      body = (
        <div className={styles.sections}>
          {staleNotice}
          <EmptyState
            title="No consistency data yet"
            action={
              <Link className={styles.primaryLink} to="/dailies">
                Open Dailies
              </Link>
            }
          >
            No resolved Daily outcomes in the last {windowDays} days. Complete or resolve Dailies to
            build your rolling consistency summary.
          </EmptyState>
        </div>
      )
    } else {
      body = (
        <div className={styles.sections}>
          {staleNotice}
          <ContentSurface aria-labelledby="consistency-overview-heading">
            <div className={styles.sectionHead}>
              <h2 className={styles.sectionTitle} id="consistency-overview-heading">
                {windowDays}-day consistency
              </h2>
              <p className={styles.zoneNote}>Reporting zone: {summary.time_zone}</p>
            </div>
            {resolvedTotal === 0 ? (
              <p className={styles.pausedNotice}>
                All {summary.skipped_count} archived{' '}
                {summary.skipped_count === 1 ? 'outcome' : 'outcomes'} in this window were paused in
                Safe Orbit. Consistency will appear once completed or missed outcomes are recorded.
              </p>
            ) : null}
            <dl className={styles.metrics}>
              <div className={styles.metric}>
                <dt>Consistency rate</dt>
                <dd className={styles.metricValueData}>{formatRate(summary.consistency_rate)}</dd>
                <dd className={styles.metricHint}>
                  {resolvedTotal === 0
                    ? 'Not yet calculated'
                    : `${summary.completed_count} of ${resolvedTotal} resolved`}
                </dd>
              </div>
              <div className={styles.metric}>
                <dt>Completed</dt>
                <dd className={styles.metricValue}>{summary.completed_count}</dd>
              </div>
              <div className={styles.metric}>
                <dt>Missed</dt>
                <dd className={styles.metricValueDanger}>{summary.missed_count}</dd>
              </div>
              <div className={styles.metric}>
                <dt>Skipped (Safe Orbit)</dt>
                <dd className={styles.metricValue}>{summary.skipped_count}</dd>
                <dd className={styles.metricHint}>Excluded from rate</dd>
              </div>
            </dl>
          </ContentSurface>

          <ContentSurface aria-labelledby="daily-trend-heading">
            <div className={styles.sectionHead}>
              <h2 className={styles.sectionTitle} id="daily-trend-heading">
                Daily breakdown
              </h2>
              <p className={styles.zoneNote}>
                Exact {summary.daily_series.length} local calendar days
              </p>
            </div>
            <ConsistencyChart summary={summary} />
            {/* Scrollable table region must be keyboard-focusable (WCAG 2.1.1 / axe scrollable-region-focusable). */}
            <div
              aria-label={`Daily outcomes table for the last ${windowDays} days`}
              className={styles.tableWrap}
              role="region"
              // eslint-disable-next-line jsx-a11y/no-noninteractive-tabindex
              tabIndex={0}
            >
              <table className={styles.table}>
                <caption className={styles.tableCaption}>
                  Daily outcomes for the last {windowDays} days ({summary.time_zone})
                </caption>
                <thead>
                  <tr>
                    <th scope="col">Date</th>
                    <th scope="col">Completed</th>
                    <th scope="col">Missed</th>
                    <th scope="col">Skipped</th>
                    <th scope="col">Consistency</th>
                  </tr>
                </thead>
                <tbody>
                  {summary.daily_series.map((point) => {
                    const dayResolved = point.completed_count + point.missed_count
                    const dayRate = dayResolved > 0 ? point.completed_count / dayResolved : null
                    return (
                      <tr key={point.date}>
                        <th scope="row">{formatOccurrenceDate(point.date)}</th>
                        <td>{point.completed_count}</td>
                        <td>{point.missed_count}</td>
                        <td>{point.skipped_count}</td>
                        <td>{formatRate(dayRate)}</td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          </ContentSurface>

          <ContentSurface aria-labelledby="per-daily-heading">
            <div className={styles.sectionHead}>
              <h2 className={styles.sectionTitle} id="per-daily-heading">
                Per-Daily consistency
              </h2>
            </div>
            {summary.per_daily_truncated ? (
              <p className={styles.truncatedNote}>
                Showing the top 50 Dailies by activity in this window. Open Daily history to filter
                additional tasks.
              </p>
            ) : null}
            {summary.per_daily.length === 0 ? (
              <p className={styles.emptyListNote}>No per-Daily outcomes in this window.</p>
            ) : (
              <ul className={styles.perDailyList}>
                {summary.per_daily.map((item) => (
                  <li className={styles.perDailyRow} key={item.daily_id}>
                    <div className={styles.perDailyInfo}>
                      <div className={styles.perDailyTitleRow}>
                        <h3 className={styles.perDailyTitle}>{item.title}</h3>
                        {item.is_deleted ? (
                          <span className={styles.deletedBadge}>Deleted</span>
                        ) : null}
                      </div>
                      <p className={styles.perDailyCounts}>
                        {item.completed_count} completed · {item.missed_count} missed ·{' '}
                        {item.skipped_count} skipped
                      </p>
                    </div>
                    <div className={styles.perDailyActions}>
                      <span
                        className={
                          item.consistency_rate === null ? styles.rateNull : styles.rateValue
                        }
                      >
                        {formatRate(item.consistency_rate)}
                      </span>
                      <Link
                        aria-label={`View history for ${item.title}`}
                        className={styles.historyLink}
                        to={`/dailies/history?daily_id=${encodeURIComponent(item.daily_id)}`}
                      >
                        View history
                      </Link>
                    </div>
                  </li>
                ))}
              </ul>
            )}
          </ContentSurface>
        </div>
      )
    }
  }

  return (
    <div className={styles.page}>
      <div className={styles.navigation}>
        <PageHeader
          title="Daily insights"
          description="Rolling consistency across resolved Daily outcomes."
        />
        <LocalTabs label="Dailies navigation" tabs={dailyTabs} />
      </div>

      <div className={styles.toolbar}>
        <div aria-label="Consistency window" className={styles.windowGroup} role="group">
          {WINDOW_OPTIONS.map((option) => (
            <Button
              aria-pressed={windowValue === option.value}
              className={windowValue === option.value ? styles.windowActive : undefined}
              key={option.value}
              variant="quiet"
              onClick={() => {
                selectWindow(option.value)
              }}
            >
              {option.label}
            </Button>
          ))}
        </div>
      </div>

      {body}
    </div>
  )
}
