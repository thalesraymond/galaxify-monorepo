import {
  zDailyCompleteResponse,
  zDailyConsistencyResponse,
  zDailyCreateResponse,
  zDailyDeleteResponse,
  zDailyDifficultiesResponse,
  zDailyGetResponse,
  zDailyHistoryResponse,
  zDailyListResponse,
  zDailyStreaksResponse,
  zDailyUpdateResponse,
} from '@/api/generated/daily/zod.gen'
import type {
  ConsistencySummary,
  ConsistencyWindow,
  Daily,
  DailyCompletion,
  DailyDifficulty,
  DailyHistoryPage,
  DailyHistoryStatus,
  DailyStatus,
  DailyStreaksPage,
  Difficulty,
} from '@/api/generated/daily/types.gen'
import type { ApiQuery, ApiTransport } from '@/api/transport'

/** Mutable local query accumulator; the transport accepts the readonly shape. */
type MutableApiQuery = Record<string, string | number | boolean | undefined>

/**
 * Query filters for the current-Dailies list. `from`/`to` are explicit
 * RFC3339 instants (local-midnight range of the selected calendar date); a
 * `status` filter narrows to the pending or completed cycle.
 */
export type DailyListFilters = {
  readonly status?: DailyStatus
  readonly from?: string
  readonly to?: string
}

/** Creation body; the backend assigns the current cycle's deadline. */
export type CreateDailyInput = {
  readonly title: string
  readonly description?: string
  readonly difficulty: Difficulty
}

/** Partial update body; the backend retains any omitted field. */
export type UpdateDailyInput = {
  readonly title?: string
  readonly description?: string
  readonly difficulty?: Difficulty
  readonly time_zone?: string
  readonly due_local_date?: string
  readonly due_local_time?: string
}

/** Cursor-pagination and bounded filters for Daily History. */
export type DailyHistoryFilters = {
  readonly cursor?: string
  readonly limit?: number
  readonly status?: DailyHistoryStatus
  readonly from?: string
  readonly to?: string
  readonly daily_id?: string
}

/** Query parameters for the rolling consistency summary endpoint. */
export type DailyConsistencyParams = {
  readonly window?: ConsistencyWindow
  readonly tz?: string
}

/** Query filters for per-Daily streaks computed on read. */
export type DailyStreaksFilters = {
  readonly include_deleted?: boolean
  readonly cursor?: string
  readonly limit?: number
}

export const dailiesQueryKey = (filters: ApiQuery = {}) => ['dailies', filters] as const

export const dailyQueryKey = (id: string) => ['dailies', 'daily', id] as const

export const dailyHistoryRootKey = ['dailies', 'history'] as const

export const dailyConsistencyRootKey = ['dailies', 'consistency'] as const

/** History pages accumulate under one key per active filter set; a cursor-bearing string key is used by manual pagers. */
export const dailyHistoryQueryKey = (
  filterOrCursor?: string | Omit<DailyHistoryFilters, 'cursor' | 'limit'>,
) => {
  if (filterOrCursor === undefined) {
    return dailyHistoryRootKey
  }
  if (typeof filterOrCursor === 'string') {
    return ['dailies', 'history', filterOrCursor] as const
  }
  const hasFilters =
    filterOrCursor.status !== undefined ||
    filterOrCursor.from !== undefined ||
    filterOrCursor.to !== undefined ||
    filterOrCursor.daily_id !== undefined
  return hasFilters ? (['dailies', 'history', filterOrCursor] as const) : dailyHistoryRootKey
}

export const dailyConsistencyQueryKey = (params: DailyConsistencyParams = {}) =>
  ['dailies', 'consistency', params] as const

export const dailyStreaksRootKey = ['dailies', 'streaks'] as const

export const dailyStreaksQueryKey = (filters: DailyStreaksFilters = {}) =>
  [...dailyStreaksRootKey, filters] as const

export const difficultiesQueryKey = ['dailies', 'difficulties'] as const

export function listDailies(
  transport: ApiTransport,
  filters: DailyListFilters = {},
  signal?: AbortSignal,
): Promise<Daily[]> {
  const query: MutableApiQuery = {}
  if (filters.status !== undefined) {
    query.status = filters.status
  }
  if (filters.from !== undefined) {
    query.from = filters.from
  }
  if (filters.to !== undefined) {
    query.to = filters.to
  }
  return transport.request({
    service: 'daily',
    path: '/dailies',
    query,
    response: zDailyListResponse,
    signal,
  })
}

export function getDaily(
  transport: ApiTransport,
  id: string,
  signal?: AbortSignal,
): Promise<Daily> {
  return transport.request({
    service: 'daily',
    path: `/dailies/${id}`,
    response: zDailyGetResponse,
    signal,
  })
}

export function createDaily(transport: ApiTransport, body: CreateDailyInput): Promise<Daily> {
  return transport.request({
    service: 'daily',
    path: '/dailies',
    method: 'POST',
    body: { ...body, time_zone: browserTimeZone() },
    response: zDailyCreateResponse,
  })
}

export function browserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  } catch {
    return 'UTC'
  }
}

export function updateDaily(
  transport: ApiTransport,
  id: string,
  body: UpdateDailyInput,
): Promise<Daily> {
  return transport.request({
    service: 'daily',
    path: `/dailies/${id}`,
    method: 'PATCH',
    body,
    response: zDailyUpdateResponse,
  })
}

export function deleteDaily(transport: ApiTransport, id: string): Promise<void> {
  return transport.request({
    service: 'daily',
    path: `/dailies/${id}`,
    method: 'DELETE',
    response: zDailyDeleteResponse,
  })
}

/** Completes a Daily and returns the typed awarded-material effect (§7.1). */
export function completeDaily(
  transport: ApiTransport,
  id: string,
  signal?: AbortSignal,
): Promise<DailyCompletion> {
  return transport.request({
    service: 'daily',
    path: `/dailies/${id}/complete`,
    method: 'POST',
    response: zDailyCompleteResponse,
    signal,
  })
}

export function listDailyHistory(
  transport: ApiTransport,
  filters: DailyHistoryFilters = {},
  signal?: AbortSignal,
): Promise<DailyHistoryPage> {
  const query: MutableApiQuery = {}
  if (filters.cursor !== undefined) {
    query.cursor = filters.cursor
  }
  if (filters.limit !== undefined) {
    query.limit = filters.limit
  }
  if (filters.status !== undefined) {
    query.status = filters.status
  }
  if (filters.from !== undefined) {
    query.from = filters.from
  }
  if (filters.to !== undefined) {
    query.to = filters.to
  }
  if (filters.daily_id !== undefined) {
    query.daily_id = filters.daily_id
  }
  return transport.request({
    service: 'daily',
    path: '/dailies/history',
    query,
    response: zDailyHistoryResponse,
    signal,
  })
}

export function getDailyConsistency(
  transport: ApiTransport,
  params: DailyConsistencyParams = {},
  signal?: AbortSignal,
): Promise<ConsistencySummary> {
  const query: MutableApiQuery = {}
  if (params.window !== undefined) {
    query.window = params.window
  }
  query.tz = params.tz ?? browserTimeZone()
  return transport.request({
    service: 'daily',
    path: '/dailies/consistency',
    query,
    response: zDailyConsistencyResponse,
    signal,
  })
}

export function listDifficulties(
  transport: ApiTransport,
  signal?: AbortSignal,
): Promise<DailyDifficulty[]> {
  return transport.request({
    service: 'daily',
    path: '/dailies/difficulties',
    response: zDailyDifficultiesResponse,
    signal,
  })
}

export function listDailyStreaks(
  transport: ApiTransport,
  filters: DailyStreaksFilters = {},
  signal?: AbortSignal,
): Promise<DailyStreaksPage> {
  const query: MutableApiQuery = {}
  if (filters.include_deleted !== undefined) {
    query.include_deleted = filters.include_deleted
  }
  if (filters.cursor !== undefined) {
    query.cursor = filters.cursor
  }
  if (filters.limit !== undefined) {
    query.limit = filters.limit
  }
  return transport.request({
    service: 'daily',
    path: '/dailies/streaks',
    query,
    response: zDailyStreaksResponse,
    signal,
  })
}
