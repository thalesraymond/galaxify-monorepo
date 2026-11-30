import { useMemo, type ReactNode } from 'react'
import { Link } from 'react-router'

import type { Daily } from '@/api/generated/daily/types.gen'
import { isApiHttpError } from '@/api/transport'
import {
  Button,
  ConfirmationDialog,
  EmptyState,
  Skeleton,
  StatusBadge,
  UnavailableState,
} from '@/shared/ui'

import type { DailyListFilters } from '../api/dailyApi'
import { DailyRow } from './DailyRow'
import { useDailyManagement } from '../hooks/useDailyManagement'
import { localDayRange, todayDateInput, formatOccurrenceDate } from '../lib/dailyTime'
import styles from './DashboardDailiesPanel.module.css'

/**
 * Dashboard-owned Today's Dailies panel (§5.2). Pending Dailies dominate,
 * ordered by local due time; completed Dailies collapse behind a disclosure.
 * Shares Current Dailies management with `/dailies`.
 *
 * Empty day remains first and offers Create Daily. Provisioning and failures
 * replace only this panel.
 */
export function DashboardDailiesPanel() {
  const today = todayDateInput()
  const range = useMemo(() => localDayRange(today), [today])
  const filters = useMemo<DailyListFilters>(() => ({ from: range.from, to: range.to }), [range])

  const { list, rowProps, deletion } = useDailyManagement(filters)

  const renderRow = (daily: Daily): ReactNode => (
    <li key={daily.id} className={styles.rowItem}>
      <DailyRow {...rowProps(daily)} isCurrent={false} />
    </li>
  )

  let body: ReactNode
  if (list.isPending) {
    body = (
      <div className={styles.loading} aria-busy="true">
        <Skeleton lines={3} />
      </div>
    )
  } else if (isApiHttpError(list.error, 'DAILY_PLAYER_NOT_READY')) {
    body = (
      <div className={styles.stateBlock}>
        <StatusBadge status="preparing" />
        <h3>Preparing your Dailies</h3>
        <p>Your Daily roster is still being prepared. This usually takes a few moments.</p>
        <Button variant="secondary" onClick={list.retry}>
          Retry
        </Button>
      </div>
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
            <Button aria-label="Retry Dailies refresh" variant="secondary" onClick={list.retry}>
              Retry
            </Button>
          </div>
        ) : null}
        {list.data.length === 0 ? (
          <EmptyState
            embedded
            title="No Dailies for today"
            action={
              <Link className={styles.createLink} to="/dailies/new">
                Create Daily
              </Link>
            }
          >
            There are no Dailies for {formatOccurrenceDate(today)}. Create one to start a recurring
            responsibility.
          </EmptyState>
        ) : (
          <div className={styles.list} aria-busy={list.isFetching || undefined}>
            {pending.length > 0 ? (
              <section aria-labelledby="dashboard-pending-heading" className={styles.section}>
                <h3 id="dashboard-pending-heading" className={styles.sectionHeading}>
                  Pending
                </h3>
                <ul className={styles.rows}>{pending.map(renderRow)}</ul>
              </section>
            ) : null}
            {completed.length > 0 ? (
              <details className={styles.completedSection}>
                <summary>
                  <svg
                    className={styles.disclosureIndicator}
                    aria-hidden="true"
                    viewBox="0 0 16 16"
                  >
                    <path d="m6 3 5 5-5 5" />
                  </svg>
                  <h3>Completed ({completed.length})</h3>
                </summary>
                <ul className={styles.rows}>{completed.map(renderRow)}</ul>
              </details>
            ) : null}
          </div>
        )}
      </>
    )
  }

  const doneCount =
    list.data !== undefined && list.data.length > 0
      ? `${list.completed.length}/${list.data.length} done`
      : undefined

  return (
    <section aria-labelledby="dashboard-dailies-heading" className={styles.panel}>
      <div className={styles.panelHeader}>
        <h2 id="dashboard-dailies-heading">Today's Dailies</h2>
        {doneCount !== undefined ? <span className={styles.count}>{doneCount}</span> : null}
      </div>
      {body}

      <Link className={styles.manageLink} to="/dailies">
        Manage Dailies
      </Link>

      {deletion !== undefined ? (
        <ConfirmationDialog
          confirmLabel="Delete Daily"
          onCancel={deletion.cancel}
          onConfirm={deletion.confirm}
          title={`Delete "${deletion.title}"?`}
        >
          <p>
            "{deletion.title}" recurrence is removed for future days. Past outcomes stay in Daily
            history.
          </p>
          {deletion.error !== undefined ? (
            <p className={styles.deleteError} role="alert">
              {deletion.error}
            </p>
          ) : null}
        </ConfirmationDialog>
      ) : null}
    </section>
  )
}
