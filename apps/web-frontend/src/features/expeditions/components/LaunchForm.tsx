import { useEffect, useState } from 'react'

import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router'

import { isApiHttpError, isApiTransportError } from '@/api/transport'
import { shipQueryKey, useShipBalanceGate, type ShipState } from '@/features/ship'
import { useApiTransport } from '@/shared/api/TransportContext'
import { captureDownstreamSession } from '@/shared/reconciliation'
import {
  Button,
  ContentSurface,
  Field,
  FormError,
  LiveRegion,
  Skeleton,
  StatusBadge,
} from '@/shared/ui'

import {
  expeditionDetailQueryKeyFor,
  expeditionHistoryQueryKey,
  expeditionQuoteQueryKeyFor,
  getExpeditionQuote,
  launchExpedition,
  type ExpeditionQuote,
} from '../api/expeditionApi'
import { currentExpeditionQueryKey, type CurrentExpedition } from '../api/useCurrentExpedition'
import {
  clearRejectedFundingNotices,
  registerExpeditionFunding,
} from '../lib/expeditionFundingObservation'
import { registerLaunchDeduction } from '../lib/launchDeductionObservation'
import { formatAbsoluteTime, formatPercentChance, formatResolveWindow } from './format'
import styles from './launchForm.module.css'

const QUOTE_DEBOUNCE_MS = 250
const NO_QUOTE_QUERY_KEY = ['expeditions', 'quote', 'disabled'] as const

const BLOCKER_MESSAGES: Readonly<Record<string, string>> = {
  EXPEDITION_ALREADY_ACTIVE: 'An Expedition is already active.',
  EXPEDITION_COOLDOWN: 'Expeditions are on cooldown right now.',
  EXPEDITION_INSUFFICIENT_MATERIALS: 'You do not have enough materials to invest that amount.',
}

type LaunchError =
  | { readonly kind: 'conflict'; readonly message: string }
  | { readonly kind: 'preparing' }
  | { readonly kind: 'unavailable'; readonly message: string }

type QuoteQueryState = {
  readonly isPending: boolean
  readonly isError: boolean
  readonly isFetching: boolean
  readonly isPlaceholderData: boolean
  readonly error: unknown
  readonly data: ExpeditionQuote | undefined
  readonly refetch: () => Promise<unknown>
}

function parseInvestment(value: string): number | undefined {
  const trimmed = value.trim()
  if (trimmed === '') {
    return undefined
  }
  const parsed = Number(trimmed)
  if (!Number.isInteger(parsed) || parsed < 1) {
    return undefined
  }
  return parsed
}

/**
 * The launch form shown while no Expedition is current: exact balance, numeric
 * investment with Min/25%/50%/Max shortcuts, a live quote, and one explicit
 * Launch action that always revalidates authoritative state first and never
 * auto-replays on conflict (§5.6).
 */
export function LaunchForm({ balance }: { balance: number | undefined }) {
  const transport = useApiTransport()
  const queryClient = useQueryClient()
  const balanceGate = useShipBalanceGate()
  const [inputValue, setInputValue] = useState('')
  const [debouncedValue, setDebouncedValue] = useState('')
  const [launchError, setLaunchError] = useState<LaunchError | undefined>(undefined)
  const [announcement, setAnnouncement] = useState<string | undefined>(undefined)
  const [submitting, setSubmitting] = useState(false)

  useEffect(() => {
    const handle = window.setTimeout(() => {
      setDebouncedValue(inputValue)
    }, QUOTE_DEBOUNCE_MS)
    return () => {
      window.clearTimeout(handle)
    }
  }, [inputValue])

  const investment = parseInvestment(debouncedValue)
  const quoteEnabled = investment !== undefined
  const quoteQuery = useQuery({
    queryKey: quoteEnabled ? expeditionQuoteQueryKeyFor(investment) : NO_QUOTE_QUERY_KEY,
    queryFn: ({ signal }) => getExpeditionQuote(transport, investment ?? 0, signal),
    enabled: quoteEnabled,
    placeholderData: keepPreviousData,
  })

  const launchMutation = useMutation({
    mutationFn: (materials: number) => launchExpedition(transport, materials),
    onMutate: () => {
      const state = queryClient.getQueryState<ShipState>(shipQueryKey)
      return {
        session: captureDownstreamSession(),
        baseline:
          state?.status === 'success' && state.data?.kind === 'ready'
            ? state.data.ship.materials_balance
            : undefined,
      }
    },
    onSuccess: (expedition, _materials, context) => {
      if (!context.session.isCurrent()) return
      if (expedition.status === 'FUNDING_PENDING') {
        clearRejectedFundingNotices()
        registerExpeditionFunding(expedition, context.baseline, queryClient, transport)
        queryClient.setQueryData(currentExpeditionQueryKey, { kind: 'current', expedition })
        queryClient.setQueryData(expeditionDetailQueryKeyFor(expedition.id), expedition)
        void queryClient.invalidateQueries({ queryKey: expeditionHistoryQueryKey })
        return
      }
      registerLaunchDeduction(expedition, context.baseline, queryClient, transport)
      queryClient.setQueryData(currentExpeditionQueryKey, { kind: 'current', expedition })
      void queryClient.invalidateQueries({ queryKey: currentExpeditionQueryKey })
      void queryClient.invalidateQueries({ queryKey: shipQueryKey })
    },
  })

  const shortcuts =
    balance === undefined
      ? []
      : [
          { label: 'Min', value: 1 },
          { label: '25%', value: Math.max(1, Math.round(balance * 0.25)) },
          { label: '50%', value: Math.max(1, Math.round(balance * 0.5)) },
          { label: 'Max', value: balance },
        ]

  const rawInvestment = parseInvestment(inputValue)
  const inputSettled = rawInvestment === investment
  const fieldError =
    rawInvestment === undefined && inputValue.trim() !== ''
      ? 'Enter a whole number of materials, at least 1.'
      : rawInvestment !== undefined &&
          balance !== undefined &&
          balance >= 1 &&
          rawInvestment > balance
        ? `Enter ${balance} materials or fewer — that is your confirmed balance.`
        : undefined

  const quote = quoteQuery.data
  const quoteReady =
    quote !== undefined &&
    investment !== undefined &&
    quote.materials_invested === investment &&
    !quoteQuery.isPlaceholderData &&
    !quoteQuery.isFetching &&
    !quoteQuery.isError &&
    quote.eligible &&
    (quote.blocker === null || quote.blocker === undefined)
  const launchReady =
    investment !== undefined &&
    quoteReady &&
    balanceGate.state === 'open' &&
    inputSettled &&
    balance !== undefined &&
    investment <= balance
  const launching = submitting || launchMutation.isPending
  const launchAvailable = launchReady && !launching

  async function submitLaunch(): Promise<void> {
    if (!launchAvailable) {
      return
    }
    setSubmitting(true)
    setLaunchError(undefined)
    try {
      // Always revalidate the authoritative Expedition and quote facts before
      // launching; a stale guess must never be trusted (§3.4, §5.6).
      await Promise.all([
        queryClient.refetchQueries({ queryKey: currentExpeditionQueryKey }, { throwOnError: true }),
        ...(quoteEnabled
          ? [
              queryClient.refetchQueries(
                { queryKey: expeditionQuoteQueryKeyFor(investment) },
                { throwOnError: true },
              ),
            ]
          : []),
      ])
      const freshCurrent = queryClient.getQueryData<CurrentExpedition>(currentExpeditionQueryKey)
      if (freshCurrent !== undefined && freshCurrent.kind !== 'none') {
        setLaunchError({
          kind: 'conflict',
          message:
            freshCurrent.kind === 'current' && freshCurrent.expedition.status === 'FUNDING_PENDING'
              ? 'An Expedition is already awaiting funding confirmation. Review the updated facts below.'
              : 'An Expedition is already in flight. Review the updated facts below and launch again.',
        })
        return
      }
      // Read the POST-revalidation quote from the cache, never the pre-click
      // render's closure.
      const freshQuote = queryClient.getQueryData<ExpeditionQuote>(
        expeditionQuoteQueryKeyFor(investment),
      )
      if (
        freshQuote === undefined ||
        freshQuote.materials_invested !== investment ||
        freshQuote.blocker != null ||
        !freshQuote.eligible
      ) {
        setLaunchError({
          kind: 'conflict',
          message: 'Your quote is out of date. Review the updated quote and launch again.',
        })
        return
      }
      const expedition = await launchMutation.mutateAsync(investment)
      // Confirm the Expedition, then reconcile the Ship deduction (§3.4).
      setAnnouncement(
        expedition.resolve_at !== null
          ? `Expedition launched. It resolves at ${formatAbsoluteTime(expedition.resolve_at)}.`
          : 'Expedition launch requested. Awaiting funding confirmation.',
      )
    } catch (error: unknown) {
      if (isApiHttpError(error, 'EXPEDITION_ALREADY_ACTIVE')) {
        void queryClient.invalidateQueries({ queryKey: currentExpeditionQueryKey })
        setLaunchError({
          kind: 'conflict',
          message:
            'Another Expedition started before yours. Review the updated facts and launch again.',
        })
      } else if (isApiHttpError(error, 'EXPEDITION_INSUFFICIENT_MATERIALS')) {
        // Stale private cache rejection: refresh the authoritative facts and
        // require an explicit player-initiated retry — never auto-replay.
        void queryClient.invalidateQueries({ queryKey: shipQueryKey })
        if (quoteEnabled) {
          void queryClient.invalidateQueries({
            queryKey: expeditionQuoteQueryKeyFor(investment),
          })
        }
        setLaunchError({
          kind: 'conflict',
          message:
            'You do not have enough materials to invest that amount. Review your updated balance and launch again.',
        })
      } else if (isApiHttpError(error, 'EXPEDITION_SHIP_STATE_NOT_READY')) {
        setLaunchError({ kind: 'preparing' })
      } else if (isApiTransportError(error) && error.kind === 'network') {
        setLaunchError({
          kind: 'unavailable',
          message: 'We could not reach the Expedition service. Try again.',
        })
      } else {
        setLaunchError({ kind: 'unavailable', message: 'Something went wrong. Try again.' })
      }
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <ContentSurface aria-labelledby="launch-expedition-heading">
      <h2 id="launch-expedition-heading">Launch an Expedition</h2>
      <p className={styles.balanceLine}>
        You have {balance === undefined ? '—' : balance} materials
        {balance === undefined ? (
          <span className={styles.loadingHint}> Loading your balance…</span>
        ) : null}
      </p>
      {balanceGate.state !== 'open' ? (
        <div id="launch-balance-gate">
          <StatusBadge status={balanceGate.state === 'stale' ? 'delayed' : 'updating'} />
          <p>{balanceGate.reason}</p>
          {balanceGate.state === 'stale' ? (
            <Button variant="secondary" onClick={balanceGate.retry}>
              Retry
            </Button>
          ) : null}
          <LiveRegion message={balanceGate.reason} />
        </div>
      ) : null}
      <div className={styles.form}>
        <Field
          error={fieldError}
          hint="Whole materials, at least 1."
          label="Materials to invest"
          min={1}
          onChange={(event) => {
            setInputValue(event.target.value)
            setLaunchError(undefined)
          }}
          step={1}
          type="number"
          value={inputValue}
        />
        {balance === 0 ? (
          <p className={styles.balanceGuidance}>
            No materials. Complete Dailies to earn materials.{' '}
            <Link to="/dailies" className={styles.link}>
              Open Dailies
            </Link>
          </p>
        ) : null}
        {shortcuts.length > 0 && balance !== 0 ? (
          <div className={styles.shortcuts} role="group" aria-label="Investment shortcuts">
            {shortcuts.map((shortcut) => (
              <Button
                aria-pressed={inputValue === String(shortcut.value)}
                key={shortcut.label}
                onClick={() => {
                  setInputValue(String(shortcut.value))
                  setLaunchError(undefined)
                }}
                variant="secondary"
              >
                {shortcut.label}
              </Button>
            ))}
          </div>
        ) : null}

        <QuoteDetails
          investment={investment}
          ready={launchAvailable}
          visible={quoteEnabled}
          quoteQuery={{
            isPending: quoteQuery.isPending,
            isError: quoteQuery.isError,
            isFetching: quoteQuery.isFetching,
            isPlaceholderData: quoteQuery.isPlaceholderData,
            error: quoteQuery.error,
            data: quoteQuery.data,
            refetch: () => quoteQuery.refetch(),
          }}
        />
        {!inputSettled ? <p className={styles.refreshing}>Confirming investment…</p> : null}

        <div className={styles.actions}>
          <Button
            disabled={!launchAvailable}
            aria-describedby={balanceGate.state !== 'open' ? 'launch-balance-gate' : undefined}
            loading={launching}
            onClick={() => {
              void submitLaunch()
            }}
          >
            Launch Expedition
          </Button>
        </div>

        {launchError?.kind === 'conflict' ? (
          <div className={styles.errorBlock}>
            <FormError>{launchError.message}</FormError>
            <Button
              variant="secondary"
              loading={launching}
              disabled={!launchAvailable}
              aria-describedby={balanceGate.state !== 'open' ? 'launch-balance-gate' : undefined}
              onClick={() => {
                void submitLaunch()
              }}
            >
              Try launching again
            </Button>
          </div>
        ) : null}
        {launchError?.kind === 'preparing' ? (
          <div className={styles.errorBlock}>
            <StatusBadge status="preparing" />
            <p>Your Ship state is still being provisioned. This usually takes a few seconds.</p>
            <Button
              variant="secondary"
              loading={launching}
              disabled={!launchAvailable}
              aria-describedby={balanceGate.state !== 'open' ? 'launch-balance-gate' : undefined}
              onClick={() => {
                void submitLaunch()
              }}
            >
              Retry
            </Button>
          </div>
        ) : null}
        {launchError?.kind === 'unavailable' ? (
          <div className={styles.errorBlock}>
            <FormError>{launchError.message}</FormError>
            <Button
              variant="secondary"
              loading={launching}
              disabled={!launchAvailable}
              aria-describedby={balanceGate.state !== 'open' ? 'launch-balance-gate' : undefined}
              onClick={() => {
                void submitLaunch()
              }}
            >
              Retry
            </Button>
          </div>
        ) : null}
      </div>
      {announcement !== undefined ? <LiveRegion message={announcement} /> : null}
    </ContentSurface>
  )
}

function QuoteDetails({
  investment,
  ready,
  visible,
  quoteQuery,
}: {
  investment: number | undefined
  ready: boolean
  visible: boolean
  quoteQuery: QuoteQueryState
}) {
  if (!visible || investment === undefined) {
    return null
  }
  if (quoteQuery.isPending) {
    return (
      <div className={styles.quote}>
        <Skeleton lines={2} />
      </div>
    )
  }
  if (quoteQuery.isError) {
    const retry = (
      <Button
        variant="secondary"
        onClick={() => {
          void quoteQuery.refetch()
        }}
      >
        Retry
      </Button>
    )
    if (isApiHttpError(quoteQuery.error, 'EXPEDITION_SHIP_STATE_NOT_READY')) {
      return (
        <div className={styles.quote}>
          <StatusBadge status="preparing" />
          <p>Your Ship state is still being provisioned. This usually takes a few seconds.</p>
          {retry}
        </div>
      )
    }
    return (
      <div className={styles.quote}>
        <FormError>We could not load a quote. Try again.</FormError>
        {retry}
      </div>
    )
  }
  const quote = quoteQuery.data
  if (quote === undefined) {
    return null
  }
  const authoritative = !quoteQuery.isPlaceholderData && quote.materials_invested === investment
  const blockerMessage =
    quote.blocker === null || quote.blocker === undefined
      ? undefined
      : (BLOCKER_MESSAGES[quote.blocker] ?? 'This investment is not available right now.')
  const unavailableMessage =
    blockerMessage ?? (quote.eligible ? undefined : 'This investment is not available right now.')
  const windowText = formatResolveWindow(quote.estimated_resolve_window_seconds)
  return (
    <div className={styles.quote}>
      <dl className={styles.quoteFacts}>
        <div>
          <dt>Projected balance</dt>
          <dd>{quote.projected_balance} materials</dd>
        </div>
        <div>
          <dt>Success chance</dt>
          <dd>{formatPercentChance(quote.success_chance)}</dd>
        </div>
        <div>
          <dt>Resolves</dt>
          <dd>
            {`Around ${formatAbsoluteTime(quote.estimated_resolve_at)}${
              windowText !== '' ? `, within ${windowText}` : ''
            }`}
          </dd>
        </div>
      </dl>
      {authoritative && quote.cooldown_until !== null && quote.cooldown_until !== undefined ? (
        <p className={styles.cooldown}>
          Expeditions are on cooldown until {formatAbsoluteTime(quote.cooldown_until)}.
        </p>
      ) : null}
      {authoritative && unavailableMessage !== undefined ? (
        <p className={styles.blocker}>{unavailableMessage}</p>
      ) : null}
      {authoritative && unavailableMessage !== undefined ? (
        <Button
          disabled={quoteQuery.isFetching}
          variant="secondary"
          onClick={() => {
            void quoteQuery.refetch()
          }}
        >
          Refresh quote
        </Button>
      ) : null}
      {authoritative && unavailableMessage === undefined && ready ? (
        <p className={styles.eligible}>Ready to launch.</p>
      ) : null}
      {quoteQuery.isFetching || !authoritative ? (
        <span className={styles.refreshing}>Refreshing quote…</span>
      ) : null}
    </div>
  )
}
