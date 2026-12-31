'use client'

import { useId } from 'react'
import type {
  Track2BarrierStatus,
  Track2DashboardEnvelope,
  Track2WeightAction,
  Track2WeightRow,
} from '@/types/dashboard'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Table,
  TableBody,
  TableCaption,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { Badge } from '@/components/ui/badge'
import { Skeleton } from '@/components/ui/skeleton'
import { MaterialIcon } from '@/components/common/MaterialIcon'
import { cn } from '@/lib/utils'

export type Track2AllocationPanelProps = {
  envelope: Track2DashboardEnvelope | null
  loading?: boolean
  error?: string
  className?: string
}

function formatWeightPct(fraction: number): string {
  return `${(fraction * 100).toFixed(1)}%`
}

function formatVolPct(fraction: number | null, windowDays: 20 | 60): string {
  if (fraction === null) {
    return `Insufficient history (<${windowDays}d)`
  }
  return `${(fraction * 100).toFixed(1)}%`
}

function formatCurrency(usd: number): string {
  return new Intl.NumberFormat('en-US', {
    style: 'currency',
    currency: 'USD',
    maximumFractionDigits: 2,
  }).format(usd)
}

function formatScore(score: number): string {
  const prefix = score > 0 ? '+' : ''
  return `${prefix}${score.toFixed(2)}`
}

function getActionBadgeStyle(action: Track2WeightAction): string {
  switch (action) {
    case 'BUY':
      return 'bg-emerald-50 text-emerald-800 border-emerald-200 dark:bg-emerald-500/15 dark:text-emerald-300 dark:border-emerald-500/30'
    case 'SELL':
      return 'bg-amber-50 text-amber-900 border-amber-200 dark:bg-amber-500/15 dark:text-amber-300 dark:border-amber-500/30'
    case 'EXIT':
    case 'STRANDED':
    case 'BLOCKED':
      return 'bg-red-50 text-red-800 border-red-200 dark:bg-red-500/15 dark:text-red-300 dark:border-red-500/30'
    case 'HOLD':
    default:
      return 'bg-slate-100 text-slate-700 border-slate-200 dark:bg-slate-800 dark:text-slate-300 dark:border-slate-700'
  }
}

function getBarrierPillMeta(status: Track2BarrierStatus, lagSeconds: number) {
  const lagText = `${lagSeconds.toFixed(1)}s lag`
  switch (status) {
    case 'COMPLETE':
      return {
        icon: 'check_circle',
        label: `00:00 UTC Barrier: Fresh (${lagText})`,
        className:
          'bg-emerald-50 text-emerald-800 border-emerald-200 dark:bg-emerald-500/15 dark:text-emerald-300 dark:border-emerald-500/30',
      }
    case 'STALE_FAIL_CLOSED':
      return {
        icon: 'schedule',
        label: `00:00 UTC Barrier: Stale Fail-Closed (${lagText})`,
        className:
          'bg-amber-50 text-amber-900 border-amber-300 dark:bg-amber-500/15 dark:text-amber-200 dark:border-amber-500/40',
      }
    case 'ERROR':
    default:
      return {
        icon: 'error',
        label: `00:00 UTC Barrier: Error (${lagText})`,
        className:
          'bg-red-50 text-red-800 border-red-300 dark:bg-red-500/15 dark:text-red-200 dark:border-red-500/40',
      }
  }
}

function renderHealthLabel(row: Track2WeightRow) {
  if (row.healthStatus === 'FORCE_EXIT_TRADABLE' || row.delistingFlag) {
    return (
      <span className="inline-flex items-center gap-1 text-xs font-medium text-red-700 dark:text-red-300">
        <MaterialIcon name="warning" size="sm" />
        <span>Delisting / Force Exit</span>
      </span>
    )
  }
  if (row.healthStatus === 'NON_TRADABLE_STRANDED') {
    return (
      <span className="inline-flex items-center gap-1 text-xs font-medium text-amber-800 dark:text-amber-300">
        <MaterialIcon name="block" size="sm" />
        <span>Stranded</span>
      </span>
    )
  }
  return (
    <span className="inline-flex items-center gap-1 text-xs font-medium text-emerald-700 dark:text-emerald-300">
      <MaterialIcon name="check_circle" size="sm" />
      <span>Healthy</span>
    </span>
  )
}

export function Track2AllocationPanel({
  envelope,
  loading,
  error,
  className = '',
}: Track2AllocationPanelProps) {
  const top15CaptionId = useId()
  const residualCaptionId = useId()

  // 1. Loading state (initial fetch before any data is cached)
  if (loading && !envelope) {
    return (
      <Card
        className={cn(
          'rounded-2xl border border-border-subtle dark:border-border-dark-mode bg-surface-raised dark:bg-surface-dark shadow-soft',
          className,
        )}
        data-testid="track2-panel-loading"
      >
        <CardHeader className="pb-3">
          <CardTitle className="flex items-center gap-2 text-sm font-semibold text-text-primary">
            <MaterialIcon name="trending_up" size="sm" className="text-primary" />
            <span>Track 2 — Sleeve A Daily Trend</span>
          </CardTitle>
          <CardDescription>Loading 00:00 UTC allocation snapshot…</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <Skeleton className="h-16 w-full motion-reduce:animate-none" />
            <Skeleton className="h-16 w-full motion-reduce:animate-none" />
            <Skeleton className="h-16 w-full motion-reduce:animate-none" />
          </div>
          <Skeleton className="h-10 w-full motion-reduce:animate-none" />
          <Skeleton className="h-40 w-full motion-reduce:animate-none" />
        </CardContent>
      </Card>
    )
  }

  // 2. Error state (no cached Track 2 data available)
  const isEnvelopeUnavailable = envelope?.status === 'UNAVAILABLE'
  if ((!envelope?.data && error) || (isEnvelopeUnavailable && !envelope?.data)) {
    const whyReason =
      envelope?.message || error || 'The dashboard BFF could not read the Track 2 telemetry store.'
    const codeLabel = envelope?.errorCode ? ` (Code: ${envelope.errorCode})` : ''

    return (
      <Card
        className={cn(
          'rounded-2xl border border-red-200 dark:border-red-800/70 bg-surface-raised dark:bg-surface-dark shadow-soft',
          className,
        )}
        data-testid="track2-panel-error"
      >
        <CardHeader className="pb-3">
          <CardTitle className="flex items-center gap-2 text-sm font-semibold text-red-700 dark:text-red-300">
            <MaterialIcon name="error" size="sm" />
            <span>Track 2 — Sleeve A Daily Trend</span>
          </CardTitle>
        </CardHeader>
        <CardContent>
          <div
            role="alert"
            className="flex items-start gap-3 rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-900 dark:border-red-800/60 dark:bg-red-950/40 dark:text-red-100"
          >
            <MaterialIcon
              name="gpp_maybe"
              size="md"
              className="shrink-0 text-red-600 dark:text-red-400"
            />
            <div className="space-y-1">
              <p className="font-semibold">
                Track 2 portfolio telemetry is currently unavailable{codeLabel}.
              </p>
              <p className="text-xs text-red-800 dark:text-red-200">{whyReason}</p>
              <p className="text-xs text-red-800/90 dark:text-red-200/90">
                Verify database connectivity and BFF health, or wait for the next automatic 5-second
                refresh.
              </p>
            </div>
          </div>
        </CardContent>
      </Card>
    )
  }

  // 3. Empty state
  if (!envelope || envelope.status === 'EMPTY' || !envelope.data) {
    const modeLabel = (envelope?.executionMode ?? 'paper').toUpperCase()
    return (
      <Card
        className={cn(
          'rounded-2xl border border-border-subtle dark:border-border-dark-mode bg-surface-raised dark:bg-surface-dark shadow-soft',
          className,
        )}
        data-testid="track2-panel-empty"
      >
        <CardHeader className="flex flex-row items-center justify-between gap-2 pb-3">
          <div>
            <CardTitle className="flex items-center gap-2 text-sm font-semibold text-text-primary">
              <MaterialIcon name="trending_up" size="sm" className="text-primary" />
              <span>Track 2 — Sleeve A Daily Trend</span>
            </CardTitle>
            <CardDescription className="text-xs">
              15-symbol Spot daily trend allocation &amp; capital waterfall
            </CardDescription>
          </div>
          <Badge variant="outline" className="text-xs font-semibold">
            {modeLabel}
          </Badge>
        </CardHeader>
        <CardContent>
          <div className="flex items-start gap-3 rounded-xl border border-border-subtle dark:border-border-dark-mode bg-slate-50 dark:bg-slate-900/50 p-4 text-sm text-text-secondary">
            <MaterialIcon name="hourglass_empty" size="md" className="shrink-0 text-text-muted" />
            <div className="space-y-1">
              <p className="font-medium text-text-primary">
                No Track 2 rebalance runs recorded yet ({modeLabel} mode).
              </p>
              <p className="text-xs text-text-muted">
                Ranked Top-15 Sleeve A weights, realized volatility, and the 30-day capital
                waterfall populate automatically after the first 00:00 UTC barrier closes.
              </p>
            </div>
          </div>
        </CardContent>
      </Card>
    )
  }

  // 4-7. Full / Partial / Offline-cached / Overflow states
  const { data } = envelope
  const barrierMeta = getBarrierPillMeta(data.barrierStatus, data.barrierLagSeconds)
  const isPartialRun = data.status !== 'COMPLETED' || data.missingSymbols.length > 0
  const hasResiduals = data.residualWeights.length > 0 || data.strandedSymbols.length > 0

  const avgTrend = Math.max(0, Math.min(100, data.waterfall.avgTrendPct))
  const avgCarry = Math.max(0, Math.min(100, data.waterfall.avgCarryPct))
  const avgCash = Math.max(0, Math.min(100, data.waterfall.avgCashPct))
  const waterfallTotal = avgTrend + avgCarry + avgCash
  const hasCompletedWaterfall = data.waterfall.sampleCount > 0 && waterfallTotal > 0
  const normTrend = hasCompletedWaterfall ? (avgTrend / waterfallTotal) * 100 : 0
  const normCarry = hasCompletedWaterfall ? (avgCarry / waterfallTotal) * 100 : 0
  const normCash = hasCompletedWaterfall ? (avgCash / waterfallTotal) * 100 : 0

  return (
    <Card
      className={cn(
        'rounded-2xl border border-border-subtle dark:border-border-dark-mode bg-surface-raised dark:bg-surface-dark shadow-soft transition-colors duration-fast motion-reduce:transition-none',
        className,
      )}
      data-testid="track2-allocation-panel"
    >
      <CardHeader className="gap-3 pb-4">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="space-y-1">
            <CardTitle className="flex flex-wrap items-center gap-2 text-base font-bold text-text-primary">
              <MaterialIcon name="trending_up" size="md" className="text-primary" />
              <span>Track 2 — Sleeve A Daily Trend</span>
              <Badge
                variant="outline"
                className="text-xs font-semibold uppercase tracking-wide"
                data-testid="track2-execution-mode-badge"
              >
                {data.executionMode}
              </Badge>
              <Badge
                variant="secondary"
                className="text-xs font-semibold"
                data-testid="track2-target-vol-badge"
              >
                Target Vol: {data.targetVolLabel} ({(data.targetVol * 100).toFixed(0)}%)
              </Badge>
            </CardTitle>
            <CardDescription className="text-xs text-text-muted">
              Rebalance {data.rebalanceDate} &bull; Run {data.status} &bull; Equity{' '}
              <span className="font-mono font-medium text-text-primary tabular-nums">
                {formatCurrency(data.equityUsd)}
              </span>{' '}
              &bull; Free Cash{' '}
              <span className="font-mono font-medium text-text-primary tabular-nums">
                {formatCurrency(data.freeCashUsd)}
              </span>
            </CardDescription>
          </div>

          <Badge
            variant="outline"
            className={cn(
              'inline-flex items-center gap-1.5 px-2.5 py-1 text-xs',
              barrierMeta.className,
            )}
            data-testid="track2-barrier-freshness-pill"
          >
            <MaterialIcon name={barrierMeta.icon} size="sm" />
            <span>{barrierMeta.label}</span>
          </Badge>
        </div>

        {/* Network Offline banner (cached data retained — distinct from 00:00 UTC barrier pill) */}
        {error && (
          <div
            role="status"
            className="flex items-start gap-2.5 rounded-xl border border-amber-300 bg-amber-50 px-3.5 py-2.5 text-xs text-amber-950 dark:border-amber-600/60 dark:bg-amber-950/40 dark:text-amber-100"
            data-testid="track2-network-offline-banner"
          >
            <MaterialIcon
              name="wifi_off"
              size="sm"
              className="shrink-0 text-amber-700 dark:text-amber-300"
            />
            <div>
              <p className="font-semibold">Network Offline — Showing Cached Telemetry</p>
              <p className="text-xs text-amber-900/90 dark:text-amber-200/90">
                Latest refresh failed ({error}). Displayed allocations reflect the last received
                snapshot; retrying automatically every 5 seconds.
              </p>
            </div>
          </div>
        )}

        {/* Drawdown Halt Alert Banner */}
        {data.ddHaltActive && (
          <div
            role="alert"
            className="flex items-start gap-2.5 rounded-xl border border-red-300 bg-red-50 px-3.5 py-3 text-xs text-red-950 dark:border-red-700/70 dark:bg-red-950/50 dark:text-red-100"
            data-testid="track2-dd-halt-banner"
          >
            <MaterialIcon
              name="gpp_maybe"
              size="md"
              className="shrink-0 text-red-600 dark:text-red-400"
            />
            <div className="space-y-0.5">
              <p className="font-bold">
                Track 2 Drawdown Halt Active ({data.drawdownPct.toFixed(1)}% drawdown)
              </p>
              <p className="text-xs text-red-800 dark:text-red-200">
                New position increases are clamped until equity recovers; mandatory exits, cap
                trims, and forced delisting exits remain permitted.
              </p>
            </div>
          </div>
        )}

        {/* Partial Run / Missing Symbols Banner */}
        {isPartialRun && (
          <div
            role="status"
            className="flex items-start gap-2.5 rounded-xl border border-sky-300 bg-sky-50 px-3.5 py-2.5 text-xs text-sky-950 dark:border-sky-700/60 dark:bg-sky-950/40 dark:text-sky-100"
            data-testid="track2-partial-banner"
          >
            <MaterialIcon
              name="sync"
              size="sm"
              className="shrink-0 text-sky-700 dark:text-sky-300"
            />
            <div className="space-y-0.5">
              <p className="font-semibold">Partial Rebalance State ({data.status})</p>
              <p className="text-xs">
                {data.missingSymbols.length > 0
                  ? `Missing closed bars for: ${data.missingSymbols.join(', ')}. `
                  : ''}
                Orders submitted: {data.ordersSubmitted}, failed: {data.ordersFailed}.
              </p>
            </div>
          </div>
        )}
      </CardHeader>

      <CardContent className="space-y-6">
        {/* Volatility & Drawdown Telemetry Strip */}
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
          <div className="rounded-xl border border-border-subtle dark:border-border-dark-mode bg-slate-50/70 dark:bg-slate-900/40 p-3">
            <p className="text-xs font-medium text-text-muted">Realized Vol (20d)</p>
            <p
              className="mt-1 font-mono text-sm font-semibold text-text-primary tabular-nums"
              data-testid="track2-realized-vol-20d"
            >
              {formatVolPct(data.realizedVol20d, 20)}
            </p>
          </div>
          <div className="rounded-xl border border-border-subtle dark:border-border-dark-mode bg-slate-50/70 dark:bg-slate-900/40 p-3">
            <p className="text-xs font-medium text-text-muted">Realized Vol (60d)</p>
            <p
              className="mt-1 font-mono text-sm font-semibold text-text-primary tabular-nums"
              data-testid="track2-realized-vol-60d"
            >
              {formatVolPct(data.realizedVol60d, 60)}
            </p>
          </div>
          <div className="rounded-xl border border-border-subtle dark:border-border-dark-mode bg-slate-50/70 dark:bg-slate-900/40 p-3">
            <p className="text-xs font-medium text-text-muted">Portfolio Drawdown / Universe</p>
            <p className="mt-1 font-mono text-sm font-semibold text-text-primary tabular-nums">
              {data.drawdownPct.toFixed(2)}% &bull; {data.selectedCount}/{data.eligibleCount} active
            </p>
          </div>
        </div>

        {/* Capital Waterfall Allocation Bar */}
        <div className="space-y-2" data-testid="track2-waterfall-bar">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h4 className="text-xs font-semibold uppercase tracking-wider text-text-secondary">
              Capital Waterfall ({data.waterfall.windowDays}d Completed Avg &bull;{' '}
              {data.waterfall.sampleCount} runs)
            </h4>
            <span className="text-xs text-text-muted tabular-nums">
              Latest: Trend {data.waterfall.latestTrendPct.toFixed(1)}% / Carry{' '}
              {data.waterfall.latestCarryPct.toFixed(1)}% / Cash{' '}
              {data.waterfall.latestCashPct.toFixed(1)}%
            </span>
          </div>

          <div
            role="img"
            aria-label={
              hasCompletedWaterfall
                ? `Capital waterfall allocation: AvgTrend ${avgTrend.toFixed(1)}%, Carry ${avgCarry.toFixed(1)}%, Cash ${avgCash.toFixed(1)}%`
                : 'Capital waterfall allocation: no completed runs in 30d window yet'
            }
            className="flex h-4 w-full overflow-hidden rounded-full border border-border-subtle dark:border-border-dark-mode bg-slate-100 dark:bg-slate-800"
          >
            {normTrend > 0 && (
              <div
                style={{ width: `${normTrend}%` }}
                className="h-full bg-primary transition-[width] duration-normal motion-reduce:transition-none"
              />
            )}
            {normCarry > 0 && (
              <div
                style={{ width: `${normCarry}%` }}
                className="h-full bg-accent-500 transition-[width] duration-normal motion-reduce:transition-none"
              />
            )}
            {normCash > 0 && (
              <div
                style={{ width: `${normCash}%` }}
                className="h-full bg-slate-400 dark:bg-slate-500 transition-[width] duration-normal motion-reduce:transition-none"
              />
            )}
          </div>
          {!hasCompletedWaterfall && (
            <p className="text-xs text-text-muted" data-testid="track2-waterfall-empty-window">
              No completed runs in the {data.waterfall.windowDays}d window yet.
            </p>
          )}

          <div className="flex flex-wrap items-center gap-4 text-xs text-text-secondary tabular-nums">
            <span className="inline-flex items-center gap-1.5">
              <span className="inline-block h-2.5 w-2.5 rounded-sm bg-primary" aria-hidden="true" />
              <span>AvgTrend {avgTrend.toFixed(1)}%</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span
                className="inline-block h-2.5 w-2.5 rounded-sm bg-accent-500"
                aria-hidden="true"
              />
              <span>Carry {avgCarry.toFixed(1)}%</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span
                className="inline-block h-2.5 w-2.5 rounded-sm bg-slate-400 dark:bg-slate-500"
                aria-hidden="true"
              />
              <span>Cash {avgCash.toFixed(1)}%</span>
            </span>
          </div>
        </div>

        {/* Top-15 Ranked Sleeve A Weights Table */}
        <div className="space-y-2">
          <div className="flex items-center justify-between">
            <h4
              id={top15CaptionId}
              className="text-xs font-semibold uppercase tracking-wider text-text-secondary"
            >
              Top-15 Ranked Sleeve A Weights ({data.top15Weights.length})
            </h4>
          </div>

          <div
            tabIndex={0}
            role="region"
            aria-labelledby={top15CaptionId}
            className="max-h-[420px] overflow-auto [&>div]:overflow-visible rounded-xl border border-border-subtle dark:border-border-dark-mode focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
            data-testid="track2-top15-scroll-region"
          >
            <Table data-testid="track2-top15-table">
              <TableCaption className="sr-only">
                Top-15 ranked Sleeve A daily trend target and post-trade weights
              </TableCaption>
              <TableHeader className="sticky top-0 z-10 bg-slate-50 dark:bg-slate-900">
                <TableRow>
                  <TableHead scope="col" className="w-12 text-xs">
                    Rank
                  </TableHead>
                  <TableHead scope="col" className="text-xs">
                    Symbol
                  </TableHead>
                  <TableHead scope="col" className="text-right text-xs">
                    Trend
                  </TableHead>
                  <TableHead scope="col" className="text-right text-xs">
                    Eff. Vol
                  </TableHead>
                  <TableHead scope="col" className="text-right text-xs">
                    Target Wt
                  </TableHead>
                  <TableHead scope="col" className="text-right text-xs">
                    Post-Trade Wt
                  </TableHead>
                  <TableHead scope="col" className="text-xs">
                    Action
                  </TableHead>
                  <TableHead scope="col" className="text-xs">
                    Health
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {data.top15Weights.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={8} className="py-6 text-center text-xs text-text-muted">
                      No Top-15 allocations recorded for this rebalance run.
                    </TableCell>
                  </TableRow>
                ) : (
                  data.top15Weights.map(row => (
                    <TableRow key={row.weightId}>
                      <TableCell className="font-mono text-xs tabular-nums text-text-muted">
                        {row.liquidityRank ?? '—'}
                      </TableCell>
                      <TableHead scope="row" className="font-semibold text-text-primary">
                        <div className="flex items-center gap-1.5 whitespace-nowrap">
                          <span>{row.symbol}</span>
                          {row.isCore && (
                            <Badge variant="secondary" className="px-1.5 py-0 text-xs">
                              CORE
                            </Badge>
                          )}
                        </div>
                      </TableHead>
                      <TableCell className="text-right font-mono text-xs tabular-nums">
                        {formatScore(row.trendScore)}
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs tabular-nums">
                        {row.effectiveVol !== null ? formatWeightPct(row.effectiveVol) : '—'}
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs font-medium tabular-nums">
                        {formatWeightPct(row.riskAdjustedTargetWeight)}
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs font-semibold tabular-nums">
                        {formatWeightPct(row.postTradeWeight)}
                      </TableCell>
                      <TableCell>
                        <Badge
                          variant="outline"
                          className={cn('text-xs font-medium', getActionBadgeStyle(row.action))}
                        >
                          {row.action}
                        </Badge>
                      </TableCell>
                      <TableCell className="max-w-[200px] truncate">
                        {renderHealthLabel(row)}
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          </div>
        </div>

        {/* Separate Residual / Forced-Exit Holdings Section */}
        {hasResiduals && (
          <div className="space-y-2" data-testid="track2-residual-section">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h4
                id={residualCaptionId}
                className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-amber-800 dark:text-amber-300"
              >
                <MaterialIcon name="exit_to_app" size="sm" />
                <span>Residual / Forced-Exit Holdings ({data.residualWeights.length})</span>
              </h4>
              {data.strandedSymbols.length > 0 && (
                <Badge
                  variant="outline"
                  className="border-red-300 bg-red-50 text-xs font-semibold text-red-800 dark:border-red-600/60 dark:bg-red-950/50 dark:text-red-200"
                  data-testid="track2-stranded-alert"
                >
                  <MaterialIcon name="warning" size="sm" className="mr-1" />
                  Stranded: {data.strandedSymbols.join(', ')}
                </Badge>
              )}
            </div>

            {data.residualWeights.length > 0 && (
              <div
                tabIndex={0}
                role="region"
                aria-labelledby={residualCaptionId}
                className="max-h-[260px] overflow-auto [&>div]:overflow-visible rounded-xl border border-amber-200 dark:border-amber-700/50 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
              >
                <Table data-testid="track2-residual-table">
                  <TableCaption className="sr-only">
                    Residual holdings and forced-exit delisting symbols outside Top-15
                  </TableCaption>
                  <TableHeader className="sticky top-0 z-10 bg-slate-50 dark:bg-slate-900">
                    <TableRow>
                      <TableHead scope="col" className="text-xs">
                        Symbol
                      </TableHead>
                      <TableHead scope="col" className="text-right text-xs">
                        Pre-Trade Wt
                      </TableHead>
                      <TableHead scope="col" className="text-right text-xs">
                        Target Wt
                      </TableHead>
                      <TableHead scope="col" className="text-right text-xs">
                        Post-Trade Wt
                      </TableHead>
                      <TableHead scope="col" className="text-xs">
                        Action
                      </TableHead>
                      <TableHead scope="col" className="text-xs">
                        Health / Reason
                      </TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {data.residualWeights.map(row => (
                      <TableRow key={row.weightId}>
                        <TableHead scope="row" className="font-semibold text-text-primary">
                          <span className="whitespace-nowrap">{row.symbol}</span>
                        </TableHead>
                        <TableCell className="text-right font-mono text-xs tabular-nums">
                          {formatWeightPct(row.preTradeWeight)}
                        </TableCell>
                        <TableCell className="text-right font-mono text-xs tabular-nums">
                          {formatWeightPct(row.riskAdjustedTargetWeight)}
                        </TableCell>
                        <TableCell className="text-right font-mono text-xs font-semibold tabular-nums">
                          {formatWeightPct(row.postTradeWeight)}
                        </TableCell>
                        <TableCell>
                          <Badge
                            variant="outline"
                            className={cn('text-xs font-medium', getActionBadgeStyle(row.action))}
                          >
                            {row.action}
                          </Badge>
                        </TableCell>
                        <TableCell className="space-y-0.5">
                          <div>{renderHealthLabel(row)}</div>
                          {row.statusReason && (
                            <p className="text-xs text-text-muted">{row.statusReason}</p>
                          )}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </div>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  )
}
