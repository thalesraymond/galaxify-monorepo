import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { useMemo, type ReactNode } from 'react'
import { Link, useSearchParams } from 'react-router'

import type { DailyHistory, DailyHistoryStatus } from '@/api/generated/daily/types.gen'
import { isApiHttpError } from '@/api/transport'
import { useApiTransport } from '@/shared/api/TransportContext'
import {
  Button,
  ContentSurface,
  Disclosure,
  EmptyState,
  Field,
  LoadMore,
  LocalTabs,
  Skeleton,
  StatusBadge,
  UnavailableState,
} from '@/shared/ui'
import { PageHeader } from '@/shared/ui/PageHeader'

import {
  dailyHistoryQueryKey,
  difficultiesQueryKey,
  listDailyHistory,
  listDifficulties,
  type DailyHistoryFilters,
} from '../api/dailyApi'
import { difficultyRewardsMap, type DifficultyRewards } from '../lib/difficulties'
import {
  dueTimeContext,
  formatOccurrenceDate,
  formatTimeInZone,
  isValidDateInput,
  localDayRange,
} from '../lib/dailyTime'
import { dailyTabs } from '../navigation'
import styles from './DailyHistoryPage.module.css'

const PAGE_SIZE = 10

const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

const STATUS_OPTIONS: readonly {
  readonly value: DailyHistoryStatus | undefined
  readonly label: string
}[] = [
  { value: undefined, label: 'All' },
  { value: 'COMPLETED', label: 'Completed' },
  { value: 'MISSED', label: 'Missed' },
  { value: 'SKIPPED', label: 'Skipped' },
]

type Effect = { readonly text: string; readonly tone: 'reward' | 'damage' | 'neutral' }

function parseStatusParam(value: string | null): DailyHistoryStatus | undefined {
  return value === 'COMPLETED' || value === 'MISSED' || value === 'SKIPPED' ? value : undefined
}

function parseDateParam(value: string | null): string {
  return value !== null && isValidDateInput(value) ? value : ''
}

function parseDailyIdParam(value: string | null): string | undefined {
  return value !== null && UUID_PATTERN.test(value) ? value : undefined
}

export function DailyHistoryPage() {
  const transport = useApiTransport()
  const [searchParams, setSearchParams] = useSearchParams()

  const statusFilter = parseStatusParam(searchParams.get('status'))
  const fromDate = parseDateParam(searchParams.get('from'))
  const toDate = parseDateParam(searchParams.get('to'))
  const dailyIdFilter = parseDailyIdParam(searchParams.get('daily_id'))

  const rangeInvalid = fromDate !== '' && toDate !== '' && fromDate > toDate

  const activeFilters = useMemo<Omit<DailyHistoryFilters, 'cursor' | 'limit'>>(() => {
    const next: {
      status?: DailyHistoryStatus
      from?: string
      to?: string
      daily_id?: string
    } = {}
    if (statusFilter !== undefined) {
      next.status = statusFilter
    }
    if (!rangeInvalid) {
      if (fromDate !== '') {
        next.from = localDayRange(fromDate).from
      }
      if (toDate !== '') {
        next.to = localDayRange(toDate).to
      }
    }
    if (dailyIdFilter !== undefined) {
      next.daily_id = dailyIdFilter
    }
    return next
  }, [statusFilter, fromDate, toDate, rangeInvalid, dailyIdFilter])

  const hasActiveFilters =
    statusFilter !== undefined || fromDate !== '' || toDate !== '' || dailyIdFilter !== undefined

  const historyQuery = useInfiniteQuery({
    queryKey: dailyHistoryQueryKey(activeFilters),
    queryFn: ({ pageParam, signal }) =>
      listDailyHistory(
        transport,
        {
          ...activeFilters,
          limit: PAGE_SIZE,
          ...(pageParam === undefined ? {} : { cursor: pageParam }),
        },
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.next_cursor ?? undefined,
    enabled: !rangeInvalid,
    retry: false,
  })
  const difficultiesQuery = useQuery({
    queryKey: difficultiesQueryKey,
    queryFn: ({ signal }) => listDifficulties(transport, signal),
    retry: false,
  })
  const difficultyMap = useMemo(
    () => difficultyRewardsMap(difficultiesQuery.data),
    [difficultiesQuery.data],
  )

  const groups = useMemo(() => {
    const result: {
      readonly date: string
      readonly timeZone: string
      readonly items: DailyHistory[]
    }[] = []
    const byDate = new Map<string, DailyHistory[]>()
    for (const page of historyQuery.data?.pages ?? []) {
      for (const item of page.items) {
        const group = byDate.get(item.due_local_date)
        if (group === undefined) {
          byDate.set(item.due_local_date, [item])
        } else {
          group.push(item)
        }
      }
    }
    for (const [date, items] of byDate) {
      const first = items[0]
      result.push({ date, timeZone: first?.time_zone ?? 'UTC', items })
    }
    return result
  }, [historyQuery.data])

  const filteredDailyTitle = useMemo(() => {
    if (dailyIdFilter === undefined) {
      return undefined
    }
    for (const page of historyQuery.data?.pages ?? []) {
      const match = page.items.find((item) => item.daily_id === dailyIdFilter)
      if (match !== undefined) {
        return match.title
      }
    }
    return undefined
  }, [dailyIdFilter, historyQuery.data])

  const updateParams = (patch: {
    readonly status?: DailyHistoryStatus | undefined
    readonly from?: string
    readonly to?: string
    readonly daily_id?: string | undefined
  }): void => {
    const next = new URLSearchParams(searchParams)
    if ('status' in patch) {
      if (patch.status === undefined) {
        next.delete('status')
      } else {
        next.set('status', patch.status)
      }
    }
    if (patch.from !== undefined) {
      if (patch.from === '') {
        next.delete('from')
      } else {
        next.set('from', patch.from)
      }
    }
    if (patch.to !== undefined) {
      if (patch.to === '') {
        next.delete('to')
      } else {
        next.set('to', patch.to)
      }
    }
    if ('daily_id' in patch) {
      if (patch.daily_id === undefined) {
        next.delete('daily_id')
      } else {
        next.set('daily_id', patch.daily_id)
      }
    }
    setSearchParams(next)
  }

  const resetFilters = (): void => {
    setSearchParams(new URLSearchParams())
  }

  const pagesLoaded = (historyQuery.data?.pages.length ?? 0) > 0
  const refetchFailed = historyQuery.isRefetchError && pagesLoaded
  const continuationFailed = historyQuery.isFetchNextPageError && pagesLoaded

  const staleNotice = refetchFailed ? (
    <div className={styles.staleNote} role="alert">
      <StatusBadge status="error" />
      <span>Showing the last confirmed history — refresh failed.</span>
      <Button
        aria-label="Retry history refresh"
        variant="secondary"
        onClick={() => {
          void historyQuery.refetch()
        }}
      >
        Retry
      </Button>
    </div>
  ) : null

  let body: ReactNode
  if (rangeInvalid) {
    body = (
      <p className={styles.rangeError} role="alert">
        End date must be on or after start date.
      </p>
    )
  } else if (historyQuery.isPending) {
    body = (
      <ContentSurface aria-hidden="true">
        <Skeleton lines={5} />
      </ContentSurface>
    )
  } else if (!pagesLoaded && isApiHttpError(historyQuery.error, 'DAILY_PLAYER_NOT_READY')) {
    body = (
      <ContentSurface tone="raised">
        <div className={styles.preparing}>
          <StatusBadge status="preparing" />
          <h3>Preparing your Daily history</h3>
          <p>Your Daily history is still being prepared. This usually takes a few moments.</p>
          <Button
            variant="secondary"
            onClick={() => {
              void historyQuery.refetch()
            }}
          >
            Retry
          </Button>
        </div>
      </ContentSurface>
    )
  } else if (historyQuery.isError && !pagesLoaded) {
    body = (
      <UnavailableState
        title="Daily history is unavailable"
        onRetry={() => {
          void historyQuery.refetch()
        }}
      />
    )
  } else if (groups.length === 0) {
    body = (
      <div className={styles.history}>
        {staleNotice}
        {hasActiveFilters ? (
          <EmptyState
            embedded
            title="No matching Daily outcomes"
            action={
              <Button variant="secondary" onClick={resetFilters}>
                Clear filters
              </Button>
            }
          >
            No archived outcomes match your current filters.
          </EmptyState>
        ) : (
          <EmptyState
            embedded
            title="No Daily history yet"
            action={
              <Link className={styles.createLink} to="/dailies/new">
                Create Daily
              </Link>
            }
          >
            Completed and missed Dailies appear here after their due time passes.
          </EmptyState>
        )}
      </div>
    )
  } else {
    body = (
      <div className={styles.history}>
        {staleNotice}
        {groups.map((group) => (
          <section
            aria-labelledby={`history-group-${group.date}`}
            className={styles.group}
            key={group.date}
          >
            <h2 id={`history-group-${group.date}`} className={styles.groupHeading}>
              {formatOccurrenceDate(group.date)}
              <span className={styles.groupZone}>{group.timeZone}</span>
            </h2>
            <ul className={styles.rows}>
              {group.items.map((item) => (
                <li key={item.id}>
                  <HistoryRow item={item} difficultyMeta={difficultyMap.get(item.difficulty)} />
                </li>
              ))}
            </ul>
          </section>
        ))}
        <div className={styles.footer}>
          {continuationFailed ? (
            <p className={styles.footerError} role="alert">
              Could not load more outcomes.
            </p>
          ) : null}
          {historyQuery.hasNextPage && !continuationFailed ? (
            <LoadMore
              loading={historyQuery.isFetchingNextPage}
              onLoadMore={() => {
                void historyQuery.fetchNextPage().catch(() => undefined)
              }}
            />
          ) : null}
          {continuationFailed ? (
            <Button
              aria-label="Retry loading more history"
              variant="secondary"
              onClick={() => {
                void historyQuery.fetchNextPage().catch(() => undefined)
              }}
            >
              Retry
            </Button>
          ) : null}
        </div>
      </div>
    )
  }

  return (
    <div className={styles.page}>
      <PageHeader title="Daily history" description="Archived Daily outcomes, newest first." />
      <LocalTabs label="Dailies navigation" tabs={dailyTabs} />

      <div className={styles.filters}>
        <div aria-label="History outcome filter" className={styles.statusGroup} role="group">
          {STATUS_OPTIONS.map((option) => (
            <Button
              aria-pressed={statusFilter === option.value}
              className={statusFilter === option.value ? styles.filterActive : undefined}
              key={option.label}
              variant="quiet"
              onClick={() => {
                updateParams({ status: option.value })
              }}
            >
              {option.label}
            </Button>
          ))}
        </div>

        <div aria-label="History date range" className={styles.dateRange} role="group">
          <div className={styles.dateField}>
            <Field
              label="From date"
              type="date"
              value={fromDate}
              onChange={(event) => {
                updateParams({ from: event.target.value })
              }}
            />
          </div>
          <div className={styles.dateField}>
            <Field
              label="To date"
              type="date"
              value={toDate}
              onChange={(event) => {
                updateParams({ to: event.target.value })
              }}
            />
          </div>
          {hasActiveFilters ? (
            <Button variant="secondary" onClick={resetFilters}>
              Reset filters
            </Button>
          ) : null}
        </div>

        {dailyIdFilter !== undefined ? (
          <div className={styles.dailyFilterChip}>
            <span>
              Filtered by Daily:{' '}
              <strong>{filteredDailyTitle ?? `${dailyIdFilter.slice(0, 8)}…`}</strong>
            </span>
            <Button
              variant="quiet"
              onClick={() => {
                updateParams({ daily_id: undefined })
              }}
            >
              Clear Daily filter
            </Button>
          </div>
        ) : null}
      </div>

      <ContentSurface aria-labelledby="daily-history-heading" className={styles.listSurface}>
        <h2 className={styles.heading} id="daily-history-heading">
          Outcomes
        </h2>
        {body}
      </ContentSurface>
    </div>
  )
}

function HistoryRow({
  item,
  difficultyMeta,
}: {
  item: DailyHistory
  difficultyMeta: DifficultyRewards | undefined
}) {
  const effect = effectFor(item, difficultyMeta)
  const outcomeAt =
    item.completed_at !== null ? item.completed_at : item.missed_at !== null ? item.missed_at : ''
  const outcomeTime = outcomeAt === '' ? '' : formatTimeInZone(outcomeAt, item.time_zone)

  const badgeLabel =
    item.status === 'COMPLETED' ? 'Completed' : item.status === 'SKIPPED' ? 'Skipped' : 'Missed'
  const badgeStatus =
    item.status === 'COMPLETED' ? 'ready' : item.status === 'SKIPPED' ? 'preparing' : 'error'

  return (
    <article className={styles.row}>
      <div className={styles.rowHead}>
        <h3 className={styles.title}>{item.title}</h3>
        <StatusBadge label={badgeLabel} status={badgeStatus} />
      </div>
      <dl className={styles.facts}>
        <div>
          <dt>Difficulty</dt>
          <dd>{item.difficulty}</dd>
        </div>
        <div>
          <dt>Due</dt>
          <dd>{dueTimeContext(item.due_local_time, item.time_zone)}</dd>
        </div>
        {outcomeTime !== '' ? (
          <div>
            <dt>{item.status === 'COMPLETED' ? 'Completed at' : 'Missed at'}</dt>
            <dd>{outcomeTime}</dd>
          </div>
        ) : null}
      </dl>
      {effect !== undefined ? (
        <span className={`${styles.effect} ${styles[effect.tone]}`}>{effect.text}</span>
      ) : null}
      {item.description !== '' ? (
        <Disclosure summary="Show description">
          <p className={styles.description}>{item.description}</p>
        </Disclosure>
      ) : null}
    </article>
  )
}

function effectFor(
  item: DailyHistory,
  difficultyMeta: DifficultyRewards | undefined,
): Effect | undefined {
  if (item.status === 'COMPLETED') {
    const reward = difficultyMeta?.reward
    return reward === undefined ? undefined : { text: `+${reward} materials`, tone: 'reward' }
  }
  if (item.status === 'MISSED') {
    const damage = difficultyMeta?.damage
    return damage === undefined ? undefined : { text: `−${damage} hull`, tone: 'damage' }
  }
  return { text: 'Safe Orbit · No penalty', tone: 'neutral' }
}
