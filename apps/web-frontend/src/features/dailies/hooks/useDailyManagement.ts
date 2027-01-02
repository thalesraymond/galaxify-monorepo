import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useMemo, useState } from 'react'

import type { Daily } from '@/api/generated/daily/types.gen'
import { useApiTransport } from '@/shared/api/TransportContext'

import {
  dailiesQueryKey,
  dailyConsistencyRootKey,
  dailyHistoryRootKey,
  dailyQueryKey,
  dailyStreaksRootKey,
  deleteDaily,
  difficultiesQueryKey,
  listDailies,
  listDifficulties,
  type DailyListFilters,
} from '../api/dailyApi'
import { difficultyRewardsMap } from '../lib/difficulties'
import { requestFailureMessage } from '../lib/message'
import { useDailyCompletion } from './useDailyCompletion'

function byLocalDueTime(left: Daily, right: Daily): number {
  return left.due_local_time.localeCompare(right.due_local_time)
}

export function useDailyManagement(
  filters: DailyListFilters,
  options: { readonly refetchOnMount?: true | 'always' } = {},
) {
  const transport = useApiTransport()
  const queryClient = useQueryClient()
  const listKey = dailiesQueryKey(filters)
  const listQuery = useQuery({
    queryKey: listKey,
    queryFn: ({ signal }) => listDailies(transport, filters, signal),
    retry: false,
    ...options,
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
  const completion = useDailyCompletion(transport, filters, difficultyMap)
  const { pending, completed } = useMemo(() => {
    const dailies = listQuery.data ?? []
    return {
      pending: dailies.filter((daily) => daily.status === 'PENDING').sort(byLocalDueTime),
      completed: dailies.filter((daily) => daily.status === 'COMPLETED').sort(byLocalDueTime),
    }
  }, [listQuery.data])

  const [deleteTarget, setDeleteTarget] = useState<Daily>()
  const [deleteError, setDeleteError] = useState<string>()
  const clearDeletion = (): void => {
    setDeleteTarget(undefined)
    setDeleteError(undefined)
  }
  const deleteMutation = useMutation({
    mutationFn: (id: string) => deleteDaily(transport, id),
    onSuccess: (_result, id) => {
      clearDeletion()
      queryClient.setQueryData<Daily[]>(listKey, (current) =>
        current?.filter((daily) => daily.id !== id),
      )
      queryClient.removeQueries({ queryKey: dailyQueryKey(id) })
      void queryClient.invalidateQueries({ queryKey: listKey })
      void queryClient.invalidateQueries({ queryKey: dailyHistoryRootKey })
      void queryClient.invalidateQueries({ queryKey: dailyConsistencyRootKey })
      void queryClient.invalidateQueries({ queryKey: dailyStreaksRootKey })
    },
    onError: (error) => {
      setDeleteError(requestFailureMessage(error, 'The Daily could not be deleted.'))
    },
  })

  const rowProps = (daily: Daily) => ({
    daily,
    completing: completion.completingDailyId === daily.id,
    difficultyMeta: difficultyMap.get(daily.difficulty),
    failure: completion.failures.get(daily.id),
    onComplete: () => {
      completion.complete(daily.id, daily.difficulty)
    },
    onDelete: () => {
      setDeleteTarget(daily)
      setDeleteError(undefined)
    },
    onRetryReconciliation: () => {
      completion.retryReconciliation(daily.id)
    },
    reconciliation: completion.reconciliations.get(daily.id),
  })

  return {
    list: {
      data: listQuery.data,
      error: listQuery.error,
      isPending: listQuery.isPending,
      isFetching: listQuery.isFetching,
      isRefetchError: listQuery.isRefetchError,
      pending,
      completed,
      retry: () => {
        void listQuery.refetch()
      },
    },
    rowProps,
    deletion:
      deleteTarget === undefined
        ? undefined
        : {
            title: deleteTarget.title,
            error: deleteError,
            cancel: clearDeletion,
            confirm: () => {
              deleteMutation.mutate(deleteTarget.id)
            },
          },
  }
}
