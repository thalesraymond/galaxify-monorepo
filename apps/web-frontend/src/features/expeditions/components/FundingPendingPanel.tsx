import { useId } from 'react'
import { Link } from 'react-router'

import { Button, ContentSurface, LiveRegion, StatusBadge } from '@/shared/ui'

import type { Expedition } from '../api/expeditionApi'
import { useExpeditionFundingObservation } from '../lib/expeditionFundingObservation'
import { formatAbsoluteTime, formatPercentChance } from './format'
import { ExpeditionTimeline } from './ResultPanel'
import styles from './expeditionPanels.module.css'

/**
 * Pending funding confirmation panel shown while an Expedition is in
 * `FUNDING_PENDING` (`resolve_at: null`). Distinct from `ExpeditionProgress`:
 * renders no countdown or flight resolve time, hides the launch form, polls on
 * a bounded visibility-aware 2s/30s active-time schedule, and falls back to
 * `Update delayed` + manual `Check status` without ever replaying launch.
 */
export function FundingPendingPanel({
  expedition,
  variant = 'overview',
}: {
  expedition: Expedition
  variant?: 'overview' | 'dashboard' | 'detail'
}) {
  const headingId = useId()
  const observation = useExpeditionFundingObservation(expedition, true)
  const delayed = observation.phase === 'delayed'

  return (
    <ContentSurface tone="raised" aria-labelledby={headingId}>
      <div className={styles.resultHeader}>
        {delayed ? (
          <StatusBadge status="delayed" />
        ) : (
          <StatusBadge status="updating" label="Funding pending…" />
        )}
        <h2 id={headingId}>Expedition funding pending</h2>
      </div>
      <p className={styles.fundingCopy}>
        {delayed
          ? 'Funding confirmation is taking longer than expected. Your launch request was received and has not been replayed.'
          : 'Confirming your Ship materials before departure. Flight timing begins once funding is confirmed.'}
      </p>
      {delayed ? (
        <div className={styles.fundingActions}>
          <Button variant="secondary" onClick={observation.retry}>
            Check status
          </Button>
        </div>
      ) : null}
      <dl className={styles.facts}>
        <div>
          <dt>Investment</dt>
          <dd>{expedition.materials_invested} materials</dd>
        </div>
        <div>
          <dt>Estimated success chance</dt>
          <dd>{formatPercentChance(expedition.success_chance)}</dd>
        </div>
        <div>
          <dt>Requested</dt>
          <dd>{formatAbsoluteTime(expedition.created_at)}</dd>
        </div>
        <div>
          <dt>Status</dt>
          <dd>Funding pending</dd>
        </div>
      </dl>
      {variant === 'detail' ? <ExpeditionTimeline expedition={expedition} /> : null}
      {variant === 'overview' ? (
        <nav className={styles.links} aria-label="Expedition links">
          <Link to={`/expeditions/${expedition.id}`}>View Expedition detail</Link>
          <Link to="/expeditions/history">View history</Link>
        </nav>
      ) : null}
      {variant === 'dashboard' ? (
        <nav className={styles.links} aria-label="Expedition links">
          <Link to="/expeditions">View Expedition</Link>
          <Link to={`/expeditions/${expedition.id}`}>View Expedition detail</Link>
        </nav>
      ) : null}
      {delayed ? (
        <LiveRegion message="Funding confirmation is delayed. Select Check status to refresh." />
      ) : null}
    </ContentSurface>
  )
}
