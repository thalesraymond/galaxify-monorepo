import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { Link, useLocation, useNavigate, useSearchParams } from 'react-router'

import type { Daily, DailyStatus, DailyStreak } from '@/api/generated/daily/types.gen'
import { isApiHttpError } from '@/api/transport'
import { useApiTransport } from '@/shared/api/TransportContext'
import {
  Button,
  ConfirmationDialog,
  ContentSurface,
  EmptyState,
  Field,
  LiveRegion,
  LocalTabs,
  Skeleton,
  StatusBadge,
  UnavailableState,
} from '@/shared/ui'
import { PageHeader } from '@/shared/ui/PageHeader'

import { dailyStreaksQueryKey, listDailyStreaks, type DailyListFilters } from '../api/dailyApi'
import { DailyRow } from '../components/DailyRow'
import { useDailyManagement } from '../hooks/useDailyManagement'
import { confirmShipBalance } from '../lib/dailyAwardObservation'
import {
  addDays,
  formatOccurrenceDate,
  isValidDateInput,
  localDayRange,
  todayDateInput,
} from '../lib/dailyTime'
import { dailyTabs } from '../navigation'
import styles from './DailiesListPage.module.css'

type StatusFilter = Extract<DailyStatus, 'PENDING' | 'COMPLETED'> | undefined

const FILTER_OPTIONS: readonly { value: StatusFilter; label: string }[] = [
  { value: undefined, label: 'All' },
  { value: 'PENDING', label: 'Pending' },
  { value: 'COMPLETED', label: 'Completed' },
]

function parseDateParam(value: string | null): string | undefined {
  return value !== null && isValidDateInput(value) ? value : undefined
}

function parseStatusParam(value: string | null): StatusFilter {
  return value === 'PENDING' || value === 'COMPLETED' ? value : undefined
}

type DailyFocusState = {
  readonly dailyFocus?: {
    readonly dailyId: string
    readonly verb: 'created' | 'updated'
    readonly title: string
  }
}

export function DailiesListPage() {
  const transport = useApiTransport()
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const location = useLocation()
  const [searchParams, setSearchParams] = useSearchParams()
  const focusState = location.state as DailyFocusState | null
  const focusInfo = focusState?.dailyFocus

  const selectedDate = parseDateParam(searchParams.get('date')) ?? todayDateInput()
  const statusFilter = parseStatusParam(searchParams.get('status'))
  const range = useMemo(() => localDayRange(selectedDate), [selectedDate])
  const filters = useMemo<DailyListFilters>(
    () => ({
      from: range.from,
      to: range.to,
      ...(statusFilter === undefined ? {} : { status: statusFilter }),
    }),
    [range, statusFilter],
  )

  const { list, rowProps, deletion } = useDailyManagement(filters, {
    // A saved Daily may not be in a recently viewed date's still-fresh cache.
    refetchOnMount: focusInfo === undefined ? true : 'always',
  })

  // Active streaks are joined by daily_id onto DailyRow without coupling or
  // blocking Daily listing/completion; errors and 503 degrade by omitting badges.
  const activeStreaksFilters = useMemo(() => ({ include_deleted: false, limit: 100 }), [])
  const streaksQuery = useQuery({
    queryKey: dailyStreaksQueryKey(activeStreaksFilters),
    queryFn: ({ signal }) => listDailyStreaks(transport, activeStreaksFilters, signal),
    retry: false,
  })
  const streakByDailyId = useMemo(() => {
    const map = new Map<string, DailyStreak>()
    for (const streak of streaksQuery.data?.items ?? []) {
      map.set(streak.daily_id, streak)
    }
    return map
  }, [streaksQuery.data])

  // This page renders the Ship balance of every completed row, and a
  // completion captures its pre-command baseline from the confirmed Ship
  // cache. The balance is confirmed in the background; the Player's command
  // never waits for it.
  useEffect(() => {
    confirmShipBalance(queryClient, transport)
  }, [queryClient, transport])

  const [currentRowId, setCurrentRowId] = useState<string>()
  const [focusAnnouncement, setFocusAnnouncement] = useState<string>()
  const titleRefs = useRef(new Map<string, HTMLHeadingElement>())
  const consumedFocusRef = useRef<string | undefined>(undefined)

  // After a save, return to the Daily's local date, identify and focus the
  // changed row, and announce success once (spec §5.3).
  useEffect(() => {
    if (focusInfo === undefined || list.data === undefined || list.isFetching) {
      return
    }
    const key = `${focusInfo.verb}:${focusInfo.dailyId}`
    if (consumedFocusRef.current === key) {
      return
    }
    consumedFocusRef.current = key
    const title = titleRefs.current.get(focusInfo.dailyId)
    if (title !== undefined) {
      title.focus()
      setCurrentRowId(focusInfo.dailyId)
    }
    setFocusAnnouncement(
      `${focusInfo.verb === 'created' ? 'Created' : 'Updated'} Daily "${focusInfo.title}".`,
    )
    void navigate(`${location.pathname}${location.search}`, { replace: true, state: null })
  }, [focusInfo, list.data, list.isFetching, location.pathname, location.search, navigate])

  const updateParams = (patch: {
    readonly date?: string
    readonly status?: StatusFilter
  }): void => {
    const next = new URLSearchParams(searchParams)
    if ('date' in patch) {
      if (patch.date === todayDateInput()) {
        next.delete('date')
      } else {
        next.set('date', patch.date ?? '')
      }
    }
    if ('status' in patch) {
      if (patch.status === undefined) {
        next.delete('status')
      } else {
        next.set('status', patch.status)
      }
    }
    setSearchParams(next)
  }

  const previousDay = (): void => {
    updateParams({ date: addDays(selectedDate, -1) })
  }
  const nextDay = (): void => {
    updateParams({ date: addDays(selectedDate, 1) })
  }
  const goToToday = (): void => {
    updateParams({ date: todayDateInput() })
  }

  const captureTitleRef =
    (id: string) =>
    (element: HTMLHeadingElement | null): void => {
      if (element === null) {
        titleRefs.current.delete(id)
      } else {
        titleRefs.current.set(id, element)
      }
    }

  const renderRow = (daily: Daily): ReactNode => (
    <li key={daily.id} className={styles.rowItem}>
      <DailyRow
        {...rowProps(daily)}
        isCurrent={currentRowId === daily.id}
        streak={streakByDailyId.get(daily.id)}
        titleRef={captureTitleRef(daily.id)}
      />
    </li>
  )

  let body: ReactNode
  if (list.isPending) {
    body = (
      <ContentSurface aria-hidden="true">
        <Skeleton lines={4} />
      </ContentSurface>
    )
  } else if (isApiHttpError(list.error, 'DAILY_PLAYER_NOT_READY')) {
    body = (
      <ContentSurface tone="raised">
        <StatusBadge status="preparing" />
        <h2>Preparing your Dailies</h2>
        <p>Your Daily roster is still being prepared. This usually takes a few moments.</p>
        <Button variant="secondary" onClick={list.retry}>
          Retry
        </Button>
      </ContentSurface>
    )
  } else if (list.data === undefined) {
    body = (
      <UnavailableState
        title="Dailies are unavailable"
        description="We could not load your Dailies. Try again when you are ready."
        onRetry={list.retry}
      />
    )
  } else {
    const { pending, completed } = list
    body = (
      <>
        {list.isRefetchError ? (
          <div className={styles.staleNote}>
            <StatusBadge status="error" />
            <span>Showing the last confirmed Dailies — refresh failed.</span>
            <Button aria-label="Retry refresh" variant="secondary" onClick={list.retry}>
              Retry
            </Button>
          </div>
        ) : null}
        {list.data.length === 0 ? (
          <EmptyState embedded title="No Dailies">
            There are no Dailies for {formatOccurrenceDate(selectedDate)}. Create one to start a
            recurring responsibility.
          </EmptyState>
        ) : (
          <div className={styles.list} aria-busy={list.isFetching || undefined}>
            <h2 className={styles.dateHeading}>{formatOccurrenceDate(selectedDate)}</h2>
            {statusFilter !== 'COMPLETED' && pending.length > 0 ? (
              <section aria-labelledby="pending-dailies-heading" className={styles.section}>
                <h2 id="pending-dailies-heading">Pending</h2>
                <ul className={styles.rows}>{pending.map(renderRow)}</ul>
              </section>
            ) : null}
            {statusFilter !== 'PENDING' && completed.length > 0 ? (
              <details className={styles.completedSection} open={statusFilter === 'COMPLETED'}>
                <summary>
                  <svg
                    className={styles.disclosureIndicator}
                    aria-hidden="true"
                    viewBox="0 0 16 16"
                  >
                    <path d="m6 3 5 5-5 5" />
                  </svg>
                  <h2>Completed ({completed.length})</h2>
                </summary>
                <ul className={styles.rows}>{completed.map(renderRow)}</ul>
              </details>
            ) : null}
          </div>
        )}
      </>
    )
  }

  return (
    <div className={styles.page}>
      <div className={styles.navigation}>
        <div className={styles.pageHeader}>
          <PageHeader title="Dailies" />
          <Link className={styles.createLink} to="/dailies/new">
            Create Daily
          </Link>
        </div>
        <LocalTabs label="Dailies navigation" tabs={dailyTabs} />
      </div>

      <div className={styles.toolbar}>
        <div className={styles.dateControls} role="group" aria-label="Daily date">
          <div className={styles.dateSelection}>
            <div className={styles.dateInput}>
              <Field
                label="Date"
                type="date"
                value={selectedDate}
                onChange={(event) => {
                  updateParams({ date: event.target.value })
                }}
              />
            </div>
            <Button variant="quiet" onClick={goToToday}>
              Today
            </Button>
          </div>
          <div className={styles.dayControls}>
            <Button variant="secondary" onClick={previousDay}>
              Previous day
            </Button>
            <Button variant="secondary" onClick={nextDay}>
              Next day
            </Button>
          </div>
        </div>
        <div className={styles.filterControls} role="group" aria-label="Daily status filter">
          {FILTER_OPTIONS.map((option) => (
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
      </div>

      <ContentSurface aria-label="Current Dailies" className={styles.listSurface}>
        {body}
      </ContentSurface>

      {focusAnnouncement !== undefined ? <LiveRegion message={focusAnnouncement} /> : null}

      {deletion !== undefined ? (
        <ConfirmationDialog
          confirmLabel="Delete Daily"
          onCancel={deletion.cancel}
          onConfirm={deletion.confirm}
          // (kept as a statement body for the confirming action)
          title={`Delete "${deletion.title}"?`}
        >
          <p>
            “{deletion.title}” recurrence is removed for future days. Past outcomes stay in Daily
            history.
          </p>
          {deletion.error !== undefined ? (
            <p className={styles.deleteError} role="alert">
              {deletion.error}
            </p>
          ) : null}
        </ConfirmationDialog>
      ) : null}
    </div>
  )
}
