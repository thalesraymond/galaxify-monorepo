import { useEffect } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'

import { isApiHttpError, type ApiTransport } from '@/api/transport'
import { shipQueryKey } from '@/features/ship'
import { useApiTransport } from '@/shared/api/TransportContext'
import {
  downstreamReconciliation,
  onClearDownstreamObservations,
  registerDownstreamObservation,
  useDownstreamExpectations,
  useDownstreamObservation,
  useDownstreamSession,
  type DownstreamExpectation,
  type DownstreamObservationView,
  type SessionGuard,
} from '@/shared/reconciliation'

import {
  currentExpeditionQueryKey,
  expeditionDetailQueryKeyFor,
  expeditionHistoryQueryKey,
  expeditionQuoteQueryKey,
  getCurrentExpedition,
  getExpeditionById,
  type CurrentExpedition,
  type Expedition,
} from '../api/expeditionApi'
import { registerLaunchDeduction } from './launchDeductionObservation'

export const EXPEDITION_FUNDING_SCOPE = 'expedition:funding'

/**
 * Bounded active-time polling marks for `FUNDING_PENDING`: 2s interval across a
 * 30s active budget. Initial registration defers mark 0 (since the caller just
 * received a fresh `FUNDING_PENDING` snapshot), while Player-initiated
 * `Check status` retries start immediately at mark 0.
 */
export const FUNDING_POLL_MARKS_MS: readonly number[] = [
  0, 2_000, 4_000, 6_000, 8_000, 10_000, 12_000, 14_000, 16_000, 18_000, 20_000, 22_000, 24_000,
  26_000, 28_000, 30_000,
]

export type FundingOutcome =
  | { readonly kind: 'approved'; readonly expedition: Expedition }
  | { readonly kind: 'rejected'; readonly expedition: Expedition }
  | { readonly kind: 'resolved'; readonly expedition: Expedition }
  | { readonly kind: 'missing' }

type FundingMeta = {
  readonly expeditionId: string
  readonly preLaunchShipBalance: number | undefined
  readonly outcome: FundingOutcome | undefined
}

export type FundingExpectation = DownstreamExpectation<FundingMeta>

type FundingReadFacts =
  | { readonly kind: 'pending'; readonly current: Extract<CurrentExpedition, { kind: 'current' }> }
  | { readonly kind: 'not_ready' }
  | {
      readonly kind: 'approved'
      readonly current: Extract<CurrentExpedition, { kind: 'current' }>
      readonly expedition: Expedition
    }
  | { readonly kind: 'rejected'; readonly expedition: Expedition }
  | {
      readonly kind: 'resolved'
      readonly current: CurrentExpedition
      readonly expedition: Expedition
    }
  | {
      readonly kind: 'superseded'
      readonly current: Extract<CurrentExpedition, { kind: 'current' }>
    }
  | { readonly kind: 'missing' }

export function expeditionFundingKey(expeditionId: string): string {
  return `expedition:${expeditionId}:funding`
}

export function getExpeditionFundingExpectations(): ReadonlyMap<string, FundingExpectation> {
  return downstreamReconciliation.getExpectations<FundingMeta>(EXPEDITION_FUNDING_SCOPE)
}

export function useExpeditionFundingExpectations(): ReadonlyMap<string, FundingExpectation> {
  return useDownstreamExpectations<FundingMeta>(EXPEDITION_FUNDING_SCOPE)
}

/** Returns the most recently observed terminal `FUNDING_REJECTED` expedition in this session. */
export function findRejectedFundingExpedition(
  expectations: ReadonlyMap<string, FundingExpectation>,
): Expedition | undefined {
  let latest: Expedition | undefined
  for (const entry of expectations.values()) {
    if (entry.outcome?.kind === 'rejected') {
      latest = entry.outcome.expedition
    }
  }
  return latest
}

/** Dismisses one rejected funding notice from the session store. */
export function dismissRejectedFunding(expeditionId: string): void {
  downstreamReconciliation.retire(expeditionFundingKey(expeditionId))
}

/** Clears every rejected funding notice before starting a new launch attempt. */
export function clearRejectedFundingNotices(): void {
  for (const entry of getExpeditionFundingExpectations().values()) {
    if (entry.outcome?.kind === 'rejected') {
      downstreamReconciliation.retire(entry.key)
    }
  }
}

async function readFundingStatus(
  expeditionId: string,
  transport: ApiTransport,
  signal: AbortSignal,
): Promise<FundingReadFacts> {
  const current = await getCurrentExpedition(transport, signal)
  if (current.kind === 'not_ready') {
    return { kind: 'not_ready' }
  }
  if (current.kind === 'current') {
    if (current.expedition.id !== expeditionId) {
      return { kind: 'superseded', current }
    }
    if (current.expedition.status === 'FUNDING_PENDING') {
      return { kind: 'pending', current }
    }
    if (current.expedition.status === 'FUNDING_REJECTED') {
      return { kind: 'rejected', expedition: current.expedition }
    }
    if (current.expedition.status === 'IN_FLIGHT') {
      return { kind: 'approved', current, expedition: current.expedition }
    }
    return { kind: 'resolved', current, expedition: current.expedition }
  }

  // `GET /expeditions/current` returned 404 (`none`): inspect the tracked
  // Expedition by ID to distinguish `FUNDING_REJECTED` from flight resolution.
  try {
    const detail = await getExpeditionById(transport, expeditionId, signal)
    if (detail.status === 'FUNDING_REJECTED') {
      return { kind: 'rejected', expedition: detail }
    }
    if (detail.status === 'IN_FLIGHT') {
      return {
        kind: 'approved',
        current: { kind: 'current', expedition: detail },
        expedition: detail,
      }
    }
    if (detail.status === 'FUNDING_PENDING') {
      return { kind: 'pending', current: { kind: 'current', expedition: detail } }
    }
    return { kind: 'resolved', current: { kind: 'none' }, expedition: detail }
  } catch (error: unknown) {
    if (isApiHttpError(error, 'EXPEDITION_NOT_FOUND')) {
      return { kind: 'missing' }
    }
    throw error
  }
}

function applyApprovedSideEffects(
  expedition: Expedition,
  preLaunchShipBalance: number | undefined,
  queryClient: QueryClient,
  transport: ApiTransport,
): void {
  queryClient.setQueryData(expeditionDetailQueryKeyFor(expedition.id), expedition)
  void queryClient.invalidateQueries({ queryKey: expeditionHistoryQueryKey })
  if (preLaunchShipBalance !== undefined) {
    registerLaunchDeduction(expedition, preLaunchShipBalance, queryClient, transport)
  }
  void queryClient.invalidateQueries({ queryKey: shipQueryKey })
}

function applyRejectedSideEffects(expedition: Expedition, queryClient: QueryClient): void {
  queryClient.setQueryData(expeditionDetailQueryKeyFor(expedition.id), expedition)
  void queryClient.invalidateQueries({ queryKey: expeditionHistoryQueryKey })
  void queryClient.invalidateQueries({ queryKey: expeditionQuoteQueryKey })
  // Refresh authoritative Ship balance to confirm no materials were deducted;
  // never register a launch deduction expectation for a rejected launch.
  void queryClient.invalidateQueries({ queryKey: shipQueryKey })
}

/**
 * Registers a session-owned bounded observation for an Expedition in
 * `FUNDING_PENDING`. Uses `once-per-session` so duplicate mounts preserve the
 * pre-launch Ship balance baseline and remaining 30s active budget.
 */
export function registerExpeditionFunding(
  expedition: Expedition,
  preLaunchShipBalance: number | undefined,
  queryClient: QueryClient,
  transport: ApiTransport,
): void {
  if (expedition.status !== 'FUNDING_PENDING') {
    return
  }
  registerDownstreamObservation<FundingReadFacts, FundingMeta>({
    key: expeditionFundingKey(expedition.id),
    id: expedition.id,
    scope: EXPEDITION_FUNDING_SCOPE,
    onConflict: 'once-per-session',
    marksMs: FUNDING_POLL_MARKS_MS,
    deferInitialRead: true,
    meta: {
      expeditionId: expedition.id,
      preLaunchShipBalance,
      outcome: undefined,
    },
    read: (signal) => readFundingStatus(expedition.id, transport, signal),
    publish: (facts, meta) => {
      switch (facts.kind) {
        case 'pending':
          queryClient.setQueryData(currentExpeditionQueryKey, facts.current)
          queryClient.setQueryData(
            expeditionDetailQueryKeyFor(meta.expeditionId),
            facts.current.expedition,
          )
          return undefined
        case 'not_ready':
          return undefined
        case 'approved':
          queryClient.setQueryData(currentExpeditionQueryKey, facts.current)
          applyApprovedSideEffects(
            facts.expedition,
            meta.preLaunchShipBalance,
            queryClient,
            transport,
          )
          return { ...meta, outcome: { kind: 'approved', expedition: facts.expedition } }
        case 'rejected':
          queryClient.setQueryData(currentExpeditionQueryKey, { kind: 'none' })
          applyRejectedSideEffects(facts.expedition, queryClient)
          return { ...meta, outcome: { kind: 'rejected', expedition: facts.expedition } }
        case 'resolved':
          queryClient.setQueryData(currentExpeditionQueryKey, facts.current)
          queryClient.setQueryData(expeditionDetailQueryKeyFor(meta.expeditionId), facts.expedition)
          void queryClient.invalidateQueries({ queryKey: expeditionHistoryQueryKey })
          void queryClient.invalidateQueries({ queryKey: shipQueryKey })
          return { ...meta, outcome: { kind: 'resolved', expedition: facts.expedition } }
        case 'superseded':
          queryClient.setQueryData(currentExpeditionQueryKey, facts.current)
          return { ...meta, outcome: { kind: 'missing' } }
        case 'missing':
          queryClient.setQueryData(currentExpeditionQueryKey, { kind: 'none' })
          return { ...meta, outcome: { kind: 'missing' } }
      }
    },
    isSatisfied: (facts) => facts.kind !== 'pending' && facts.kind !== 'not_ready',
  })
}

const externalResolutionInFlight = new Set<string>()
onClearDownstreamObservations(() => {
  externalResolutionInFlight.clear()
})

function settleFundingMeta(
  expeditionId: string,
  preLaunchShipBalance: number | undefined,
  outcome: FundingOutcome,
): void {
  const key = expeditionFundingKey(expeditionId)
  const nextMeta: FundingMeta = {
    expeditionId,
    preLaunchShipBalance,
    outcome,
  }
  downstreamReconciliation.complete(key, nextMeta)
}

/**
 * Reconciles an external `FUNDING_PENDING -> IN_FLIGHT` transition observed
 * outside the funding poll (e.g. a manual or focus-triggered query refetch).
 */
export function completeExternalFundingApproval(
  expedition: Expedition,
  queryClient: QueryClient,
  transport: ApiTransport,
): void {
  const existing = getExpeditionFundingExpectations().get(expedition.id)
  if (existing?.outcome !== undefined) {
    return
  }
  const preLaunchShipBalance = existing?.preLaunchShipBalance
  settleFundingMeta(expedition.id, preLaunchShipBalance, { kind: 'approved', expedition })
  applyApprovedSideEffects(expedition, preLaunchShipBalance, queryClient, transport)
}

/**
 * Resolves an external `FUNDING_PENDING -> none` transition observed outside
 * the funding poll by inspecting `GET /expeditions/{id}` once, recording the
 * settled outcome in the shared funding session store so both Overview and
 * Dashboard surfaces react consistently.
 */
export async function resolveExternalFundingDisappearance(
  expeditionId: string,
  queryClient: QueryClient,
  transport: ApiTransport,
  session: SessionGuard,
): Promise<Expedition | undefined> {
  const existing = getExpeditionFundingExpectations().get(expeditionId)
  if (existing?.outcome !== undefined) {
    return existing.outcome.kind === 'rejected' || existing.outcome.kind === 'resolved'
      ? existing.outcome.expedition
      : undefined
  }
  if (externalResolutionInFlight.has(expeditionId)) {
    return undefined
  }
  externalResolutionInFlight.add(expeditionId)
  try {
    const detail = await getExpeditionById(transport, expeditionId)
    if (!session.isCurrent()) {
      return undefined
    }
    const preLaunchShipBalance = existing?.preLaunchShipBalance
    if (detail.status === 'FUNDING_REJECTED') {
      applyRejectedSideEffects(detail, queryClient)
      settleFundingMeta(expeditionId, preLaunchShipBalance, {
        kind: 'rejected',
        expedition: detail,
      })
      return detail
    }
    if (detail.status === 'IN_FLIGHT') {
      queryClient.setQueryData(currentExpeditionQueryKey, { kind: 'current', expedition: detail })
      completeExternalFundingApproval(detail, queryClient, transport)
      return detail
    }
    if (detail.status === 'RESOLVED' || detail.status === 'FAILED') {
      queryClient.setQueryData(expeditionDetailQueryKeyFor(expeditionId), detail)
      void queryClient.invalidateQueries({ queryKey: expeditionHistoryQueryKey })
      void queryClient.invalidateQueries({ queryKey: shipQueryKey })
      settleFundingMeta(expeditionId, preLaunchShipBalance, {
        kind: 'resolved',
        expedition: detail,
      })
      return detail
    }
    return undefined
  } catch {
    return undefined
  } finally {
    externalResolutionInFlight.delete(expeditionId)
  }
}

/**
 * Registers and visibly observes a `FUNDING_PENDING` Expedition on the shared
 * 2s/30s active-time schedule.
 */
export function useExpeditionFundingObservation(
  expedition: Expedition | undefined,
  active = true,
): DownstreamObservationView {
  const transport = useApiTransport()
  const queryClient = useQueryClient()
  const session = useDownstreamSession()
  const isPending = active && expedition?.status === 'FUNDING_PENDING'
  const expeditionId = expedition?.id ?? ''

  useEffect(() => {
    if (active && expedition?.status === 'FUNDING_PENDING' && session.isCurrent()) {
      registerExpeditionFunding(expedition, undefined, queryClient, transport)
    }
  }, [active, expedition, queryClient, transport, session])

  return useDownstreamObservation(expeditionFundingKey(expeditionId), isPending)
}
