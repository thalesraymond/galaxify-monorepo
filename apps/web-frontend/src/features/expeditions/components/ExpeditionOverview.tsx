import { useEffect, useRef, useState } from 'react'

import { useQuery } from '@tanstack/react-query'

import { getShip, shipQueryKey } from '@/features/ship'
import { useApiTransport } from '@/shared/api/TransportContext'
import { Skeleton, UnavailableState } from '@/shared/ui'

import type { Expedition } from '../api/expeditionApi'
import { useCurrentExpedition, type CurrentExpedition } from '../api/useCurrentExpedition'
import {
  dismissRejectedFunding,
  findRejectedFundingExpedition,
  useExpeditionFundingExpectations,
} from '../lib/expeditionFundingObservation'
import { PendingExpeditionRewards } from './ExpeditionRewardSync'
import { ExpeditionProgress } from './ExpeditionProgress'
import { FundingPendingPanel } from './FundingPendingPanel'
import { FundingRejectedPanel } from './FundingRejectedPanel'
import { LaunchForm } from './LaunchForm'
import { PreparingPanel, ResultPanel } from './ResultPanel'
import { StaleNotice } from './StaleNotice'
import styles from './overview.module.css'

/**
 * `/expeditions` — mutually exclusive launch, funding-pending, and in-flight
 * states driven by the authoritative current Expedition, with bounded Ship
 * reconciliation on launch confirmation and at resolution (§5.6, §3.4) and
 * stale-refresh labeling (§3.2).
 */
export function ExpeditionOverview() {
  const transport = useApiTransport()
  const currentQuery = useCurrentExpedition('live-overview')
  const fundingExpectations = useExpeditionFundingExpectations()
  const shipQuery = useQuery({
    queryKey: shipQueryKey,
    queryFn: ({ signal }) => getShip(transport, signal),
  })
  const balance =
    shipQuery.data?.kind === 'ready' ? shipQuery.data.ship.materials_balance : undefined

  // A transition from an in-flight current Expedition to typed `none` while
  // mounted means the Expedition resolved in this page session: keep the
  // last-known in-flight record so the result is shown (and celebrated) once.
  const [resolved, setResolved] = useState<Expedition | undefined>(undefined)
  const prevCurrentRef = useRef<CurrentExpedition | undefined>(undefined)

  useEffect(() => {
    const data = currentQuery.data
    const prev = prevCurrentRef.current
    prevCurrentRef.current = data
    if (
      prev?.kind === 'current' &&
      prev.expedition.status === 'IN_FLIGHT' &&
      data?.kind === 'none'
    ) {
      setResolved(prev.expedition)
    } else if (data?.kind === 'current') {
      setResolved(undefined)
    }
  }, [currentQuery.data])

  const currentStale = currentQuery.isRefetchError

  if (currentQuery.isPending) {
    return <Skeleton lines={4} />
  }
  if (currentQuery.isError && currentQuery.data === undefined) {
    return (
      <UnavailableState
        title="Expeditions are unavailable"
        description="We could not check your Expedition. Try again."
        onRetry={() => {
          void currentQuery.refetch()
        }}
      />
    )
  }

  const current = currentQuery.data
  if (current.kind === 'not_ready') {
    return (
      <PreparingPanel
        onRetry={() => {
          void currentQuery.refetch()
        }}
      />
    )
  }
  if (current.kind === 'current') {
    if (current.expedition.status === 'FUNDING_PENDING') {
      return (
        <div className={styles.overview}>
          {currentStale ? (
            <StaleNotice
              onRetry={() => {
                void currentQuery.refetch()
              }}
            />
          ) : null}
          <FundingPendingPanel expedition={current.expedition} variant="overview" />
          <PendingExpeditionRewards />
        </div>
      )
    }
    if (current.expedition.status === 'IN_FLIGHT') {
      return (
        <div className={styles.overview}>
          {currentStale ? (
            <StaleNotice
              onRetry={() => {
                void currentQuery.refetch()
              }}
            />
          ) : null}
          <ExpeditionProgress expedition={current.expedition} showLinks />
          <PendingExpeditionRewards />
        </div>
      )
    }
    if (current.expedition.status === 'FUNDING_REJECTED') {
      return (
        <div className={styles.overview}>
          <FundingRejectedPanel expedition={current.expedition} variant="overview" />
          <PendingExpeditionRewards />
          <LaunchForm balance={balance} />
        </div>
      )
    }
    // Defensive: an authoritative current Expedition that is already resolved
    // shows its result without replaying a celebration.
    return (
      <>
        <ResultPanel
          expeditionId={current.expedition.id}
          celebrate={false}
          showRewardSync={false}
        />
        <PendingExpeditionRewards />
      </>
    )
  }

  const rejected = findRejectedFundingExpedition(fundingExpectations)

  // No Expedition is current.
  return (
    <div className={styles.overview}>
      {currentStale ? (
        <StaleNotice
          onRetry={() => {
            void currentQuery.refetch()
          }}
        />
      ) : null}
      {rejected !== undefined ? (
        <FundingRejectedPanel
          expedition={rejected}
          variant="overview"
          onDismiss={() => {
            dismissRejectedFunding(rejected.id)
          }}
        />
      ) : null}
      {resolved !== undefined ? <ResultPanel expeditionId={resolved.id} celebrate /> : null}
      <PendingExpeditionRewards excludeId={resolved?.id} />
      <LaunchForm balance={balance} />
    </div>
  )
}
