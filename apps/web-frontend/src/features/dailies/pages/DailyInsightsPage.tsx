import { useInfiniteQuery } from '@tanstack/react-query'
import { useMemo, type ReactNode } from 'react'
import { Link } from 'react-router'

import type { DailyStreak } from '@/api/generated/daily/types.gen'
import { isApiHttpError } from '@/api/transport'
import { useApiTransport } from '@/shared/api/TransportContext'
import {
  Button,
  ContentSurface,
  EmptyState,
  LoadMore,
  LocalTabs,
  Skeleton,
  StatusBadge,
  UnavailableState,
} from '@/shared/ui'
import { PageHeader } from '@/shared/ui/PageHeader'

import { dailyStreaksQueryKey, listDailyStreaks } from '../api/dailyApi'
import { dailyTabs } from '../navigation'
import styles from './DailyInsightsPage.module.css'

const PAGE_SIZE = 20

const RESOLVED_DATE_FORMATTER = new Intl.DateTimeFormat('en-US', {
  year: 'numeric',
  month: 'short',
  day: 'numeric',
})

function formatStreakDays(count: number): string {
  return count === 1 ? '1 day' : `${count} days`
}

function formatResolvedDate(instant: string): string {
  const date = new Date(instant)
  if (Number.isNaN(date.getTime())) {
    return ''
  }
  return RESOLVED_DATE_FORMATTER.format(date)
}

/**
 * Informational per-Daily streaks page (`/dailies/insights`).
 * Displays active streaks (current, best, and Safe Orbit pause status) and
 * deleted Dailies' recorded best streaks without altering the material economy.
 */
export function DailyInsightsPage() {
  const transport = useApiTransport()

  const streaksQuery = useInfiniteQuery({
    queryKey: dailyStreaksQueryKey({ include_deleted: true, limit: PAGE_SIZE }),
    queryFn: ({ pageParam, signal }) =>
      listDailyStreaks(
        transport,
        {
          include_deleted: true,
          limit: PAGE_SIZE,
          ...(pageParam === undefined ? {} : { cursor: pageParam }),
        },
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.next_cursor ?? undefined,
    retry: false,
  })

  const { activeStreaks, deletedStreaks } = useMemo(() => {
    const active: DailyStreak[] = []
    const deleted: DailyStreak[] = []
    for (const page of streaksQuery.data?.pages ?? []) {
      for (const item of page.items) {
        if (item.is_deleted) {
          deleted.push(item)
        } else {
          active.push(item)
        }
      }
    }
    return { activeStreaks: active, deletedStreaks: deleted }
  }, [streaksQuery.data])

  const pagesLoaded = (streaksQuery.data?.pages.length ?? 0) > 0
  const refetchFailed = streaksQuery.isRefetchError && pagesLoaded
  const continuationFailed = streaksQuery.isFetchNextPageError && pagesLoaded
  const totalLoaded = activeStreaks.length + deletedStreaks.length

  let body: ReactNode
  if (streaksQuery.isPending) {
    body = (
      <div aria-hidden="true">
        <Skeleton lines={4} />
      </div>
    )
  } else if (isApiHttpError(streaksQuery.error, 'DAILY_PLAYER_NOT_READY') && !pagesLoaded) {
    body = (
      <ContentSurface tone="raised">
        <StatusBadge status="preparing" />
        <h3>Preparing your streaks</h3>
        <p>Your Daily roster is still being prepared. This usually takes a few moments.</p>
        <Button
          variant="secondary"
          onClick={() => {
            void streaksQuery.refetch()
          }}
        >
          Retry
        </Button>
      </ContentSurface>
    )
  } else if (streaksQuery.isError && !pagesLoaded) {
    body = (
      <UnavailableState
        title="Streaks are unavailable"
        description="We could not load your Daily streaks. Try again when you are ready."
        onRetry={() => {
          void streaksQuery.refetch()
        }}
      />
    )
  } else if (totalLoaded === 0) {
    body = (
      <EmptyState
        embedded
        title="No streaks yet"
        action={
          <Link className={styles.actionLink} to="/dailies">
            View Dailies
          </Link>
        }
      >
        Complete a Daily to start tracking streaks from your history.
      </EmptyState>
    )
  } else {
    body = (
      <div className={styles.sections}>
        {refetchFailed ? (
          <div className={styles.staleNote}>
            <StatusBadge status="error" />
            <span>Showing the last confirmed streaks — refresh failed.</span>
            <Button
              aria-label="Retry streaks refresh"
              variant="secondary"
              onClick={() => {
                void streaksQuery.refetch()
              }}
            >
              Retry
            </Button>
          </div>
        ) : null}
        {activeStreaks.length > 0 ? (
          <section aria-labelledby="active-streaks-heading" className={styles.group}>
            <h3 className={styles.groupHeading} id="active-streaks-heading">
              Active Dailies
            </h3>
            <ul className={styles.rows}>
              {activeStreaks.map((item) => (
                <li key={item.daily_id}>
                  <StreakRow item={item} />
                </li>
              ))}
            </ul>
          </section>
        ) : null}

        {deletedStreaks.length > 0 ? (
          <section aria-labelledby="deleted-streaks-heading" className={styles.group}>
            <h3 className={styles.groupHeading} id="deleted-streaks-heading">
              Deleted Dailies
            </h3>
            <p className={styles.groupNote}>
              Deleted Dailies no longer track a current streak. Their best streaks stay visible from
              history.
            </p>
            <ul className={styles.rows}>
              {deletedStreaks.map((item) => (
                <li key={item.daily_id}>
                  <StreakRow item={item} />
                </li>
              ))}
            </ul>
          </section>
        ) : null}

        <div className={styles.footer}>
          {continuationFailed ? (
            <>
              <p className={styles.footerError} role="alert">
                Could not load more streaks.
              </p>
              <Button
                aria-label="Retry loading more streaks"
                variant="secondary"
                onClick={() => {
                  void streaksQuery.fetchNextPage().catch(() => undefined)
                }}
              >
                Retry
              </Button>
            </>
          ) : streaksQuery.hasNextPage ? (
            <LoadMore
              loading={streaksQuery.isFetchingNextPage}
              onLoadMore={() => {
                void streaksQuery.fetchNextPage().catch(() => undefined)
              }}
            />
          ) : null}
        </div>
      </div>
    )
  }

  return (
    <div className={styles.page}>
      <PageHeader
        title="Daily insights"
        description="Informational streak progress from your Daily history. Streaks do not change materials or hull penalties."
      />
      <LocalTabs label="Dailies navigation" tabs={dailyTabs} />
      <ContentSurface aria-labelledby="daily-streaks-heading" className={styles.surface}>
        <h2 className={styles.heading} id="daily-streaks-heading">
          Streaks
        </h2>
        {body}
      </ContentSurface>
    </div>
  )
}

function StreakRow({ item }: { item: DailyStreak }) {
  const lastResolved =
    item.last_resolved_at === null ? '' : formatResolvedDate(item.last_resolved_at)

  return (
    <article className={styles.row}>
      <div className={styles.rowHead}>
        <h4 className={styles.title}>{item.title}</h4>
        {item.is_deleted ? (
          <span className={styles.deletedBadge}>Deleted</span>
        ) : item.frozen_by_pause ? (
          <StatusBadge label="Paused in Safe Orbit" status="ready" />
        ) : null}
      </div>
      <dl className={styles.facts}>
        {!item.is_deleted ? (
          <div>
            <dt>Current streak</dt>
            <dd className={item.current_streak > 0 ? styles.highlight : undefined}>
              {formatStreakDays(item.current_streak)}
            </dd>
          </div>
        ) : null}
        <div>
          <dt>Best streak</dt>
          <dd>{formatStreakDays(item.best_streak)}</dd>
        </div>
        {lastResolved !== '' ? (
          <div>
            <dt>Last resolved</dt>
            <dd>{lastResolved}</dd>
          </div>
        ) : null}
      </dl>
    </article>
  )
}
