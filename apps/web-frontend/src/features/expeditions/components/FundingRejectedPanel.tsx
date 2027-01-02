import { useId } from 'react'
import { Link } from 'react-router'

import { Button, ContentSurface, LiveRegion, StatusBadge } from '@/shared/ui'

import type { Expedition } from '../api/expeditionApi'
import { formatPercentChance } from './format'
import { ExpeditionTimeline } from './ResultPanel'
import styles from './expeditionPanels.module.css'

/**
 * Terminal funding-rejected panel (`FUNDING_REJECTED`, `resolve_at: null`).
 * Renders cleanly without a countdown or reward celebration and explains that
 * no materials were deducted and no cooldown applies so the Player can review
 * their balance and initiate a new launch explicitly.
 */
export function FundingRejectedPanel({
  expedition,
  variant = 'overview',
  onDismiss,
}: {
  expedition: Expedition
  variant?: 'overview' | 'detail'
  onDismiss?: () => void
}) {
  const headingId = useId()
  const isOverview = variant === 'overview'

  return (
    <ContentSurface aria-labelledby={headingId}>
      <div className={styles.resultHeader}>
        <StatusBadge status="error" label="Funding rejected" />
        <h2 id={headingId}>Expedition funding rejected</h2>
      </div>
      <p className={styles.fundingCopy}>
        {isOverview
          ? 'Your Ship did not have enough materials when funding was checked. No materials were deducted and no cooldown applies. Review your balance and launch again when ready.'
          : 'Your Ship did not have enough materials when funding was checked. No materials were deducted and no cooldown applies.'}
      </p>
      <dl className={styles.facts}>
        <div>
          <dt>Requested investment</dt>
          <dd>{expedition.materials_invested} materials</dd>
        </div>
        <div>
          <dt>Estimated success chance</dt>
          <dd>{formatPercentChance(expedition.success_chance)}</dd>
        </div>
      </dl>
      {variant === 'detail' ? (
        <>
          <ExpeditionTimeline expedition={expedition} />
          <nav className={styles.links} aria-label="Expedition links">
            <Link to="/expeditions">Plan a new Expedition</Link>
            <Link to="/expeditions/history">View history</Link>
          </nav>
        </>
      ) : (
        <div className={styles.links}>
          <Link to={`/expeditions/${expedition.id}`}>View Expedition detail</Link>
          {onDismiss !== undefined ? (
            <Button variant="quiet" onClick={onDismiss}>
              Dismiss
            </Button>
          ) : null}
        </div>
      )}
      {isOverview ? (
        <LiveRegion message="Expedition funding was rejected. No materials were deducted and no cooldown applies." />
      ) : null}
    </ContentSurface>
  )
}
