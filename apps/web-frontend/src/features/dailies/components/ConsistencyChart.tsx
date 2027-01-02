import { useId } from 'react'

import type { ConsistencySummary } from '@/api/generated/daily/types.gen'

import { formatOccurrenceDate } from '../lib/dailyTime'
import styles from './ConsistencyChart.module.css'

const VIEW_WIDTH = 640
const VIEW_HEIGHT = 148
const PAD_TOP = 14
const PAD_BOTTOM = 26
const PAD_LEFT = 8
const PAD_RIGHT = 8
const PLOT_HEIGHT = VIEW_HEIGHT - PAD_TOP - PAD_BOTTOM
const PLOT_WIDTH = VIEW_WIDTH - PAD_LEFT - PAD_RIGHT

export function ConsistencyChart({ summary }: { readonly summary: ConsistencySummary }) {
  const hatchId = useId()
  const series = summary.daily_series
  const days = series.length
  const maxTotal = Math.max(
    1,
    ...series.map((point) => point.completed_count + point.missed_count + point.skipped_count),
  )

  const step = days > 0 ? PLOT_WIDTH / days : PLOT_WIDTH
  const barWidth = Math.max(6, Math.min(28, step * 0.68))

  const rateText =
    summary.consistency_rate === null
      ? 'not yet calculated'
      : `${Math.round(summary.consistency_rate * 100)}%`
  const ariaLabel = `Daily outcomes over the last ${days} days in ${summary.time_zone}: ${rateText} consistency, ${summary.completed_count} completed, ${summary.missed_count} missed, ${summary.skipped_count} skipped in Safe Orbit.`

  const firstDate = series[0]?.date
  const midDate = series[Math.floor(days / 2)]?.date
  const lastDate = series[days - 1]?.date

  return (
    <div className={styles.wrapper}>
      <svg
        aria-label={ariaLabel}
        className={styles.svg}
        role="img"
        viewBox={`0 0 ${VIEW_WIDTH} ${VIEW_HEIGHT}`}
      >
        <defs>
          <pattern
            height="6"
            id={hatchId}
            patternTransform="rotate(45)"
            patternUnits="userSpaceOnUse"
            width="6"
          >
            <rect fill="var(--color-danger)" height="6" width="6" />
            <line stroke="var(--color-surface)" strokeWidth="2" x1="0" x2="0" y1="0" y2="6" />
          </pattern>
        </defs>

        {/* Baseline axis */}
        <line
          className={styles.axisLine}
          x1={PAD_LEFT}
          x2={VIEW_WIDTH - PAD_RIGHT}
          y1={PAD_TOP + PLOT_HEIGHT}
          y2={PAD_TOP + PLOT_HEIGHT}
        />

        {series.map((point, index) => {
          const x = PAD_LEFT + index * step + (step - barWidth) / 2
          const completedHeight = (point.completed_count / maxTotal) * PLOT_HEIGHT
          const missedHeight = (point.missed_count / maxTotal) * PLOT_HEIGHT
          const skippedHeight = (point.skipped_count / maxTotal) * PLOT_HEIGHT

          const baseline = PAD_TOP + PLOT_HEIGHT
          const completedY = baseline - completedHeight
          const missedY = completedY - missedHeight
          const skippedY = missedY - skippedHeight
          const hasAny =
            point.completed_count > 0 || point.missed_count > 0 || point.skipped_count > 0

          return (
            <g key={point.date}>
              {!hasAny ? (
                <rect
                  className={styles.emptyTick}
                  height={2}
                  rx={1}
                  width={barWidth}
                  x={x}
                  y={baseline - 2}
                />
              ) : null}
              {completedHeight > 0 ? (
                <rect
                  className={styles.completedBar}
                  height={completedHeight}
                  rx={2}
                  width={barWidth}
                  x={x}
                  y={completedY}
                />
              ) : null}
              {missedHeight > 0 ? (
                <rect
                  className={styles.missedBar}
                  fill={`url(#${hatchId})`}
                  height={missedHeight}
                  rx={2}
                  width={barWidth}
                  x={x}
                  y={missedY}
                />
              ) : null}
              {skippedHeight > 0 ? (
                <rect
                  className={styles.skippedBar}
                  height={Math.max(4, skippedHeight)}
                  rx={2}
                  width={barWidth}
                  x={x}
                  y={Math.min(skippedY, missedY - 4)}
                />
              ) : null}
            </g>
          )
        })}

        {firstDate !== undefined ? (
          <text className={styles.axisLabel} textAnchor="start" x={PAD_LEFT} y={VIEW_HEIGHT - 6}>
            {shortDateLabel(firstDate)}
          </text>
        ) : null}
        {midDate !== undefined && days > 2 ? (
          <text
            className={styles.axisLabel}
            textAnchor="middle"
            x={VIEW_WIDTH / 2}
            y={VIEW_HEIGHT - 6}
          >
            {shortDateLabel(midDate)}
          </text>
        ) : null}
        {lastDate !== undefined && days > 1 ? (
          <text
            className={styles.axisLabel}
            textAnchor="end"
            x={VIEW_WIDTH - PAD_RIGHT}
            y={VIEW_HEIGHT - 6}
          >
            {shortDateLabel(lastDate)}
          </text>
        ) : null}
      </svg>

      <ul aria-label="Chart legend" className={styles.legend}>
        <li className={styles.legendItem}>
          <span aria-hidden="true" className={`${styles.swatch} ${styles.swatchCompleted}`} />
          <span>Completed</span>
        </li>
        <li className={styles.legendItem}>
          <span aria-hidden="true" className={`${styles.swatch} ${styles.swatchMissed}`} />
          <span>Missed</span>
        </li>
        <li className={styles.legendItem}>
          <span aria-hidden="true" className={`${styles.swatch} ${styles.swatchSkipped}`} />
          <span>Skipped (Safe Orbit)</span>
        </li>
      </ul>
    </div>
  )
}

function shortDateLabel(date: string): string {
  const formatted = formatOccurrenceDate(date)
  return formatted.replace(/,\s*\d{4}$/, '')
}
