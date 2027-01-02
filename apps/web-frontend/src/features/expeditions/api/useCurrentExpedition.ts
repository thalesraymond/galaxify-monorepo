import { useEffect } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'

import { zExpeditionCurrentResponse } from '@/api/generated/expedition/zod.gen'
import { isApiHttpError, type ApiHttpError, type ApiTransport } from '@/api/transport'
import { useApiTransport } from '@/shared/api/TransportContext'
import { useDownstreamSession } from '@/shared/reconciliation'

import { boundedResolvePollMs } from '../components/polling'
import { registerExpeditionReward } from '../lib/expeditionRewardObservation'

export const currentExpeditionQueryKey = ['expeditions', 'current'] as const

export type CurrentExpedition =
  | {
      readonly kind: 'current'
      readonly expedition: Awaited<ReturnType<typeof zExpeditionCurrentResponse.parse>>
    }
  | { readonly kind: 'none' }
  | { readonly kind: 'not_ready'; readonly error: ApiHttpError }

export async function getCurrentExpedition(
  transport: ApiTransport,
  signal?: AbortSignal,
): Promise<CurrentExpedition> {
  try {
    return {
      kind: 'current',
      expedition: await transport.request({
        service: 'expedition',
        path: '/expeditions/current',
        response: zExpeditionCurrentResponse,
        ...(signal === undefined ? {} : { signal }),
      }),
    }
  } catch (error: unknown) {
    if (isApiHttpError(error, 'EXPEDITION_NOT_FOUND')) {
      return { kind: 'none' }
    }
    if (isApiHttpError(error, 'EXPEDITION_SHIP_STATE_NOT_READY')) {
      return { kind: 'not_ready', error }
    }
    throw error
  }
}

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
  const discoverReward = mode !== 'identity-only'

  useEffect(() => {
    if (discoverReward && session.isCurrent() && query.data?.kind === 'current') {
      registerExpeditionReward(query.data.expedition, queryClient, transport)
    }
  }, [discoverReward, query.data, queryClient, transport, session])

  return query
}
