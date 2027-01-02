import { useEffect } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'

import { useApiTransport } from '@/shared/api/TransportContext'
import { useDownstreamSession } from '@/shared/reconciliation'

import { boundedResolvePollMs } from '../components/polling'
import { useExpeditionFundingObservation } from '../lib/expeditionFundingObservation'
import { registerExpeditionReward } from '../lib/expeditionRewardObservation'
import {
  currentExpeditionQueryKey,
  getCurrentExpedition,
  type CurrentExpedition,
} from './expeditionApi'

export { currentExpeditionQueryKey, getCurrentExpedition, type CurrentExpedition }

type CurrentExpeditionMode = 'live-overview' | 'summary' | 'identity-only'

function currentPollInterval(data: CurrentExpedition | undefined): number | false {
  if (
    data?.kind !== 'current' ||
    data.expedition.status !== 'IN_FLIGHT' ||
    data.expedition.resolve_at === null
  ) {
    return false
  }
  return boundedResolvePollMs(data.expedition.resolve_at)
}

export function useCurrentExpedition(mode: CurrentExpeditionMode) {
  const transport = useApiTransport()
  const queryClient = useQueryClient()
  const session = useDownstreamSession()
  const query = useQuery({
    queryKey: currentExpeditionQueryKey,
    queryFn: ({ signal }) => getCurrentExpedition(transport, signal),
    ...(mode === 'summary' && { retry: false }),
    refetchInterval:
      mode === 'live-overview' ? (query) => currentPollInterval(query.state.data) : false,
  })
  const observeLifecycle = mode !== 'identity-only'

  useExpeditionFundingObservation(
    query.data?.kind === 'current' ? query.data.expedition : undefined,
    observeLifecycle,
  )

  useEffect(() => {
    if (observeLifecycle && session.isCurrent() && query.data?.kind === 'current') {
      registerExpeditionReward(query.data.expedition, queryClient, transport)
    }
  }, [observeLifecycle, query.data, queryClient, transport, session])

  return query
}
