import { describe, it, expect } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import { Track2AllocationPanel } from './Track2AllocationPanel'
import type {
  Track2DashboardEnvelope,
  Track2DashboardSummary,
  Track2WeightRow,
} from '@/types/dashboard'

function makeWeightRow(overrides: Partial<Track2WeightRow> = {}): Track2WeightRow {
  return {
    weightId: 'w-btc',
    symbol: 'BTCUSDT',
    isCore: true,
    isSelectedTop15: true,
    avg30dQuoteVolUsd: 3_200_000_000,
    liquidityRank: 1,
    trendScore: 0.85,
    effectiveVol: 0.42,
    rawTargetWeight: 0.3,
    bufferedTargetWeight: 0.3,
    riskAdjustedTargetWeight: 0.3,
    preTradeWeight: 0.28,
    postTradeWeight: 0.3,
    heldQty: 0.45,
    markPrice: 66_000,
    healthStatus: 'HEALTHY',
    delistingFlag: false,
    action: 'BUY',
    statusReason: null,
    ...overrides,
  }
}

function makeSummary(overrides: Partial<Track2DashboardSummary> = {}): Track2DashboardSummary {
  const top15Weights = overrides.top15Weights ?? [
    makeWeightRow({
      weightId: 'w-btc',
      symbol: 'BTCUSDT',
      isCore: true,
      liquidityRank: 1,
      riskAdjustedTargetWeight: 0.3,
      postTradeWeight: 0.3,
    }),
    makeWeightRow({
      weightId: 'w-eth',
      symbol: 'ETHUSDT',
      isCore: true,
      liquidityRank: 2,
      trendScore: 0.62,
      riskAdjustedTargetWeight: 0.2,
      postTradeWeight: 0.2,
      action: 'HOLD',
    }),
    makeWeightRow({
      weightId: 'w-sol',
      symbol: 'SOLUSDT',
      isCore: false,
      liquidityRank: 3,
      trendScore: 0.74,
      riskAdjustedTargetWeight: 0.12,
      postTradeWeight: 0.12,
      action: 'BUY',
    }),
  ]

  const residualWeights = overrides.residualWeights ?? [
    makeWeightRow({
      weightId: 'w-delist',
      symbol: 'OLDUSDT',
      isCore: false,
      isSelectedTop15: false,
      liquidityRank: null,
      avg30dQuoteVolUsd: null,
      trendScore: 0,
      effectiveVol: null,
      rawTargetWeight: 0,
      bufferedTargetWeight: 0,
      riskAdjustedTargetWeight: 0,
      preTradeWeight: 0.04,
      postTradeWeight: 0,
      heldQty: 0,
      markPrice: 1.25,
      healthStatus: 'FORCE_EXIT_TRADABLE',
      delistingFlag: true,
      action: 'EXIT',
      statusReason: 'Binance Monitoring Tag forced exit',
    }),
  ]

  return {
    runId: '11111111-1111-4111-8111-111111111111',
    rebalanceDate: '2026-06-30',
    executionMode: 'paper',
    portfolioKey: 'track2-spot-paper-default',
    status: 'COMPLETED',
    configHash: 'cfg-1',
    targetVol: 0.2,
    targetVolLabel: 'tv20',
    realizedVol20d: null,
    realizedVol60d: null,
    equityUsd: 100_000,
    freeCashUsd: 38_000,
    peakEquityUsd: 104_000,
    drawdownPct: -3.8462,
    trendGrossWeight: 0.62,
    carryWeight: 0,
    cashWeight: 0.38,
    ddHaltActive: false,
    barrierStatus: 'COMPLETE',
    barrierLagSeconds: 12.4,
    missingSymbols: [],
    strandedSymbols: [],
    eligibleCount: 25,
    selectedCount: 15,
    ordersSubmitted: 3,
    ordersFailed: 0,
    observedAt: '2026-06-30T00:00:12.400Z',
    completedAt: '2026-06-30T00:00:55.000Z',
    waterfall: {
      windowDays: 30,
      sampleCount: 14,
      avgTrendPct: 62.5,
      avgCarryPct: 0,
      avgCashPct: 37.5,
      latestTrendPct: 62,
      latestCarryPct: 0,
      latestCashPct: 38,
    },
    top15Weights,
    residualWeights,
    weights: [...top15Weights, ...residualWeights],
    ...overrides,
  }
}

function makeOkEnvelope(overrides: Partial<Track2DashboardSummary> = {}): Track2DashboardEnvelope {
  return {
    status: 'OK',
    executionMode: overrides.executionMode ?? 'paper',
    data: makeSummary(overrides),
    errorCode: null,
    message: null,
  }
}

describe('Track2AllocationPanel', () => {
  it('renders Loading state skeleton before first payload arrives', () => {
    render(<Track2AllocationPanel envelope={null} loading />)

    expect(screen.getByTestId('track2-panel-loading')).toBeInTheDocument()
  })

  it('renders Empty state when envelope is EMPTY or null after loading', () => {
    render(
      <Track2AllocationPanel
        envelope={{
          status: 'EMPTY',
          executionMode: 'paper',
          data: null,
          errorCode: null,
          message: null,
        }}
        loading={false}
      />,
    )

    const emptyCard = screen.getByTestId('track2-panel-empty')
    expect(emptyCard).toBeInTheDocument()
    expect(emptyCard).toHaveTextContent(/no track 2 rebalance runs/i)
    expect(emptyCard).toHaveTextContent(/00:00 UTC/i)
  })

  it('renders 3-part accessible Error state when UNAVAILABLE with no cached data', () => {
    render(
      <Track2AllocationPanel
        envelope={{
          status: 'UNAVAILABLE',
          executionMode: 'paper',
          data: null,
          errorCode: '08006',
          message: 'Database connection refused',
        }}
        loading={false}
      />,
    )

    const alert = screen.getByRole('alert')
    expect(screen.getByTestId('track2-panel-error')).toBeInTheDocument()
    // 3-part error message: what, why, actionable next step
    expect(alert).toHaveTextContent(/unavailable/i)
    expect(alert).toHaveTextContent(/Database connection refused/i)
    expect(alert).toHaveTextContent(/verify|retry|refresh/i)
  })

  it('renders Full state with Top-15 table, Residual/Forced-Exit section, null-safe vol, tv20 badge, and waterfall bar', () => {
    render(<Track2AllocationPanel envelope={makeOkEnvelope()} loading={false} />)

    expect(screen.getByTestId('track2-allocation-panel')).toBeInTheDocument()
    expect(screen.getByTestId('track2-execution-mode-badge')).toHaveTextContent(/paper/i)
    expect(screen.getByTestId('track2-target-vol-badge')).toHaveTextContent(/tv20/i)

    // Null realized vol must NOT render 0.0%
    expect(screen.getByTestId('track2-realized-vol-20d')).toHaveTextContent(
      'Insufficient history (<20d)',
    )
    expect(screen.getByTestId('track2-realized-vol-60d')).toHaveTextContent(
      'Insufficient history (<60d)',
    )

    // Fresh 00:00 UTC barrier pill
    const barrierPill = screen.getByTestId('track2-barrier-freshness-pill')
    expect(barrierPill).toHaveTextContent(/00:00 UTC Barrier/i)
    expect(barrierPill).toHaveTextContent(/Fresh/i)

    // Capital waterfall bar & accessible label
    const waterfallBar = screen.getByTestId('track2-waterfall-bar')
    expect(waterfallBar).toHaveTextContent(/AvgTrend/i)
    expect(waterfallBar).toHaveTextContent('62.5%')
    expect(waterfallBar).toHaveTextContent(/Carry/i)
    expect(waterfallBar).toHaveTextContent('0.0%')
    expect(waterfallBar).toHaveTextContent(/Cash/i)
    expect(waterfallBar).toHaveTextContent('37.5%')

    // Top-15 table shows BTCUSDT, ETHUSDT, SOLUSDT
    const top15Table = screen.getByTestId('track2-top15-table')
    expect(within(top15Table).getByText('BTCUSDT')).toBeInTheDocument()
    expect(within(top15Table).getByText('ETHUSDT')).toBeInTheDocument()
    expect(within(top15Table).getByText('SOLUSDT')).toBeInTheDocument()
    expect(within(top15Table).queryByText('OLDUSDT')).not.toBeInTheDocument()

    // Separate Residual / Forced-Exit section shows zero-target delisting exit
    const residualSection = screen.getByTestId('track2-residual-section')
    expect(residualSection).toHaveTextContent(/Residual \/ Forced-Exit Holdings/i)
    expect(within(residualSection).getByText('OLDUSDT')).toBeInTheDocument()
    expect(residualSection).toHaveTextContent(/Binance Monitoring Tag forced exit/i)
  })

  it('renders numeric realized vol percentages and tv35 badge when history is sufficient', () => {
    render(
      <Track2AllocationPanel
        envelope={makeOkEnvelope({
          targetVol: 0.35,
          targetVolLabel: 'tv35',
          realizedVol20d: 0.284,
          realizedVol60d: 0.312,
        })}
      />,
    )

    expect(screen.getByTestId('track2-target-vol-badge')).toHaveTextContent(/tv35/i)
    expect(screen.getByTestId('track2-realized-vol-20d')).toHaveTextContent('28.4%')
    expect(screen.getByTestId('track2-realized-vol-60d')).toHaveTextContent('31.2%')
  })

  it('renders DD Halt alert banner and Stale 00:00 UTC barrier pill distinctly from network Offline banner', () => {
    render(
      <Track2AllocationPanel
        envelope={makeOkEnvelope({
          ddHaltActive: true,
          drawdownPct: -11.4,
          barrierStatus: 'STALE_FAIL_CLOSED',
          barrierLagSeconds: 945.2,
          status: 'STALE_FAIL_CLOSED',
        })}
        error="Failed to fetch snapshot"
      />,
    )

    // DD halt banner
    const ddBanner = screen.getByTestId('track2-dd-halt-banner')
    expect(ddBanner).toHaveAttribute('role', 'alert')
    expect(ddBanner).toHaveTextContent(/Drawdown Halt Active/i)
    expect(ddBanner).toHaveTextContent(/-11\.4%/)

    // Stale daily barrier pill (distinct from network offline)
    const barrierPill = screen.getByTestId('track2-barrier-freshness-pill')
    expect(barrierPill).toHaveTextContent(/Stale Fail-Closed/i)
    expect(barrierPill).toHaveTextContent(/945\.2s/)

    // Network offline banner still keeps cached data visible!
    const offlineBanner = screen.getByTestId('track2-network-offline-banner')
    expect(offlineBanner).toHaveTextContent(/Network Offline/i)
    expect(offlineBanner).toHaveTextContent(/Cached Telemetry/i)
    expect(screen.getByTestId('track2-top15-table')).toBeInTheDocument()
  })

  it('renders Partial state banner when run is in progress or has missing/stranded symbols', () => {
    render(
      <Track2AllocationPanel
        envelope={makeOkEnvelope({
          status: 'SELLING',
          missingSymbols: ['AVAXUSDT'],
          strandedSymbols: ['HALTUSDT'],
        })}
      />,
    )

    const partialBanner = screen.getByTestId('track2-partial-banner')
    expect(partialBanner).toHaveTextContent(/SELLING/i)
    expect(partialBanner).toHaveTextContent(/AVAXUSDT/)
    expect(screen.getByTestId('track2-stranded-alert')).toHaveTextContent(/HALTUSDT/)
  })

  it('renders Overflow state inside a keyboard-focusable scrollable region for large tables', () => {
    const manyRows: Track2WeightRow[] = Array.from({ length: 25 }, (_, i) =>
      makeWeightRow({
        weightId: `w-${i + 1}`,
        symbol: `SYM${i + 1}USDT`,
        isCore: i < 2,
        isSelectedTop15: true,
        liquidityRank: i + 1,
        statusReason: 'Long operational status note that should not break table column layout',
      }),
    )

    render(<Track2AllocationPanel envelope={makeOkEnvelope({ top15Weights: manyRows })} />)

    const scrollRegion = screen.getByTestId('track2-top15-scroll-region')
    expect(scrollRegion).toHaveAttribute('tabindex', '0')
    expect(scrollRegion).toHaveAttribute('role', 'region')
    expect(scrollRegion.className).toContain('[&>div]:overflow-visible')
    const thead = within(scrollRegion).getByTestId('track2-top15-table').querySelector('thead')
    expect(thead?.className).toContain('dark:bg-slate-900')
    expect(screen.getByText('SYM25USDT')).toBeInTheDocument()
  })

  it('renders an empty waterfall track without a 100% Cash bar when sampleCount is 0', () => {
    render(
      <Track2AllocationPanel
        envelope={makeOkEnvelope({
          status: 'STALE_FAIL_CLOSED',
          waterfall: {
            windowDays: 30,
            sampleCount: 0,
            avgTrendPct: 0,
            avgCarryPct: 0,
            avgCashPct: 0,
            latestTrendPct: 0,
            latestCarryPct: 0,
            latestCashPct: 100,
          },
        })}
      />,
    )

    const barRegion = screen.getByTestId('track2-waterfall-bar')
    const barImg = within(barRegion).getByRole('img')
    expect(barImg).toHaveAttribute(
      'aria-label',
      'Capital waterfall allocation: no completed runs in 30d window yet',
    )
    expect(barImg.children).toHaveLength(0)
    expect(screen.getByTestId('track2-waterfall-empty-window')).toHaveTextContent(
      /No completed runs in the 30d window yet/i,
    )
  })
})
