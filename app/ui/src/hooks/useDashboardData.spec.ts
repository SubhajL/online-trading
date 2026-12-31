import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { useDashboardData } from './useDashboardData'
import type { Track2DashboardEnvelope } from '@/types/dashboard'

// Mock apiClient
const mockGet = vi.fn()
const mockPost = vi.fn()

vi.mock('@/services/api', () => ({
  apiClient: {
    get: (...args: unknown[]) => mockGet(...args),
    post: (...args: unknown[]) => mockPost(...args),
  },
}))

// Mock useEmergencySell
const mockClosePositions = vi.fn()

vi.mock('./useEmergencySell', () => ({
  useEmergencySell: () => ({
    closePositions: mockClosePositions,
  }),
}))

const mockTrack2Envelope: Track2DashboardEnvelope = {
  status: 'OK',
  executionMode: 'paper',
  errorCode: null,
  message: null,
  data: {
    runId: '11111111-1111-4111-8111-111111111111',
    rebalanceDate: '2026-06-30',
    executionMode: 'paper',
    portfolioKey: 'track2-spot-paper-default',
    status: 'COMPLETED',
    configHash: 'cfg-hash',
    targetVol: 0.2,
    targetVolLabel: 'tv20',
    realizedVol20d: null,
    realizedVol60d: 0.185,
    equityUsd: 100000,
    freeCashUsd: 35000,
    peakEquityUsd: 102000,
    drawdownPct: -1.96,
    trendGrossWeight: 0.65,
    carryWeight: 0,
    cashWeight: 0.35,
    ddHaltActive: false,
    barrierStatus: 'COMPLETE',
    barrierLagSeconds: 11.2,
    missingSymbols: [],
    strandedSymbols: [],
    eligibleCount: 25,
    selectedCount: 15,
    ordersSubmitted: 2,
    ordersFailed: 0,
    observedAt: '2026-06-30T00:00:11.200Z',
    completedAt: '2026-06-30T00:00:45.000Z',
    waterfall: {
      windowDays: 30,
      sampleCount: 14,
      avgTrendPct: 62.5,
      avgCarryPct: 0,
      avgCashPct: 37.5,
      latestTrendPct: 65,
      latestCarryPct: 0,
      latestCashPct: 35,
    },
    top15Weights: [],
    residualWeights: [],
    weights: [],
  },
}

const mockSnapshot = {
  guardStatus: {
    engineState: 'ACTIVE',
    guards: {
      drawdownGuard: { status: 'OK', blockedReason: null },
      maxPositionsGuard: { status: 'OK', blockedReason: null },
      newsGuard: { status: 'OK', blockedReason: null },
      volatilityGuard: { status: 'OK', blockedReason: null },
      correlationGuard: { status: 'OK', blockedReason: null },
    },
    overallStatus: 'OK',
    lastChecked: '2024-01-01T00:00:00Z',
  },
  exposure: {
    totalNotional: 15000,
    spotNotional: 5000,
    futuresNotional: 10000,
    unrealizedPnl: 250.75,
    realizedPnlToday: 150.25,
    totalEquity: 50000,
    availableMargin: 35000,
    marginUsagePercent: 30,
    positionCount: 3,
    spotPositionCount: 1,
    futuresPositionCount: 2,
  },
  kpis: {
    winRate: 0.65,
    profitFactor: 1.8,
    sharpeRatio: 1.2,
    maxDrawdown: 0.05,
    tradeCount: 100,
    tradingDays: 30,
    totalPnL: 5000,
    dailyPnL: 150,
  },
  equityCurve: [
    { timestamp: '2024-01-01T00:00:00Z', equity: 10000 },
    { timestamp: '2024-01-02T00:00:00Z', equity: 10100 },
  ],
  pipelineHealth: {
    symbols: [],
    lastDecision: null,
    averageLagMs: 0,
    status: 'HEALTHY',
  },
  engineStatus: {
    state: 'ACTIVE',
    autoTrading: false,
    lastDecisionAt: null,
    lastDecisionReason: null,
  },
  positions: [
    {
      symbol: 'BTCUSDT',
      venue: 'SPOT',
      side: 'LONG',
      quantity: 0.1,
      entryPrice: 50000,
      markPrice: 51000,
      pnl: 100,
      pnlPercent: 2,
    },
  ],
  balances: [
    { asset: 'USDT', free: 10000, locked: 1000, total: 11000, venue: 'SPOT', usdValue: 11000 },
  ],
  track2: mockTrack2Envelope,
  updatedAt: '2026-06-30T00:01:00Z',
}

describe('useDashboardData', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockGet.mockResolvedValue(mockSnapshot)
    mockPost.mockResolvedValue(undefined)
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  describe('initial state', () => {
    it('returns all required properties including track2', async () => {
      mockGet.mockReturnValueOnce(new Promise(() => {}))
      const { result } = renderHook(() => useDashboardData())

      expect(result.current).toHaveProperty('guardStatus')
      expect(result.current).toHaveProperty('guardStatusLoading')
      expect(result.current).toHaveProperty('exposure')
      expect(result.current).toHaveProperty('kpis')
      expect(result.current).toHaveProperty('equityCurve')
      expect(result.current).toHaveProperty('pipelineHealth')
      expect(result.current).toHaveProperty('engineStatus')
      expect(result.current).toHaveProperty('track2')
      expect(result.current).toHaveProperty('track2Loading')
      expect(result.current).toHaveProperty('track2Error')
      expect(result.current).toHaveProperty('onEmergencyClose')
      expect(result.current).toHaveProperty('positions')
      expect(result.current).toHaveProperty('balances')
      expect(result.current).toHaveProperty('refresh')
    })

    it('sets loading to true initially', () => {
      mockGet.mockReturnValueOnce(new Promise(() => {}))
      const { result } = renderHook(() => useDashboardData())

      expect(result.current.guardStatusLoading).toBe(true)
      expect(result.current.exposureLoading).toBe(true)
      expect(result.current.positionsLoading).toBe(true)
      expect(result.current.track2Loading).toBe(true)
    })

    it('fetches dashboard snapshot on mount with an AbortSignal', async () => {
      renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(mockGet).toHaveBeenCalledWith(
          '/dashboard/snapshot',
          expect.objectContaining({ signal: expect.any(AbortSignal) }),
        )
      })
    })

    it('returns guard status, equity curve, and track2 from API response', async () => {
      const { result } = renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(result.current.guardStatus).not.toBeNull()
      })

      expect(result.current.guardStatus?.engineState).toBe('ACTIVE')
      expect(result.current.equityCurve[0]!.equity).toBe(10000)
      expect(result.current.track2?.status).toBe('OK')
      expect(result.current.track2?.data?.runId).toBe(mockTrack2Envelope.data?.runId)
    })

    it('defaults missing track2 field from older BFFs gracefully to EMPTY envelope', async () => {
      const legacySnapshot = { ...mockSnapshot } as Record<string, unknown>
      delete legacySnapshot.track2
      mockGet.mockResolvedValueOnce(legacySnapshot)

      const { result } = renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(result.current.track2Loading).toBe(false)
      })

      expect(result.current.track2).toEqual({
        status: 'EMPTY',
        executionMode: 'paper',
        data: null,
        errorCode: null,
        message: null,
      })
    })
  })

  describe('flicker-free 5s background polling and out-of-order protection', () => {
    it('keeps last good snapshot visible without toggling loading=true on 5s background poll', async () => {
      vi.useFakeTimers()

      let resolveSecondPoll!: (value: typeof mockSnapshot) => void
      mockGet.mockResolvedValueOnce(mockSnapshot).mockImplementationOnce(
        () =>
          new Promise(resolve => {
            resolveSecondPoll = resolve
          }),
      )

      const { result } = renderHook(() => useDashboardData())

      // Flush initial mount fetch
      await act(async () => {
        await Promise.resolve()
        await Promise.resolve()
      })

      expect(result.current.track2Loading).toBe(false)
      expect(result.current.track2?.data?.equityUsd).toBe(100000)

      // Trigger 5s background poll while promise is still in-flight
      await act(async () => {
        vi.advanceTimersByTime(5000)
      })

      expect(mockGet).toHaveBeenCalledTimes(2)
      // Must NOT flicker back to loading skeleton!
      expect(result.current.track2Loading).toBe(false)
      expect(result.current.guardStatusLoading).toBe(false)
      expect(result.current.track2?.data?.equityUsd).toBe(100000)

      // Resolve updated background poll
      await act(async () => {
        resolveSecondPoll({
          ...mockSnapshot,
          track2: {
            ...mockTrack2Envelope,
            data: { ...mockTrack2Envelope.data!, equityUsd: 101500 },
          },
        })
        await Promise.resolve()
      })

      expect(result.current.track2?.data?.equityUsd).toBe(101500)
    })

    it('ignores stale out-of-order responses and aborts superseded requests', async () => {
      let resolveFirst!: (value: typeof mockSnapshot) => void
      let resolveSecond!: (value: typeof mockSnapshot) => void
      const signals: AbortSignal[] = []

      mockGet
        .mockImplementationOnce((_url: string, opts?: { signal?: AbortSignal }) => {
          if (opts?.signal) signals.push(opts.signal)
          return new Promise(resolve => {
            resolveFirst = resolve
          })
        })
        .mockImplementationOnce((_url: string, opts?: { signal?: AbortSignal }) => {
          if (opts?.signal) signals.push(opts.signal)
          return new Promise(resolve => {
            resolveSecond = resolve
          })
        })

      const { result } = renderHook(() => useDashboardData())

      // Kick off a newer manual refresh before initial request settles
      let refreshPromise!: Promise<void>
      act(() => {
        refreshPromise = result.current.refresh()
      })

      expect(signals[0]?.aborted).toBe(true)
      expect(signals[1]?.aborted).toBe(false)

      // Resolve newer request first
      await act(async () => {
        resolveSecond({
          ...mockSnapshot,
          track2: {
            ...mockTrack2Envelope,
            data: { ...mockTrack2Envelope.data!, equityUsd: 222222 },
          },
        })
        await refreshPromise
      })

      expect(result.current.track2?.data?.equityUsd).toBe(222222)

      // Late stale response resolves afterwards — must be ignored!
      await act(async () => {
        resolveFirst({
          ...mockSnapshot,
          track2: {
            ...mockTrack2Envelope,
            data: { ...mockTrack2Envelope.data!, equityUsd: 111111 },
          },
        })
        await Promise.resolve()
      })

      expect(result.current.track2?.data?.equityUsd).toBe(222222)
    })

    it('retains cached snapshot on background poll error and clears error on recovery', async () => {
      vi.useFakeTimers()

      mockGet
        .mockResolvedValueOnce(mockSnapshot)
        .mockRejectedValueOnce(new Error('Network offline'))
        .mockResolvedValueOnce(mockSnapshot)

      const { result } = renderHook(() => useDashboardData())

      await act(async () => {
        await Promise.resolve()
        await Promise.resolve()
      })

      expect(result.current.track2?.data?.equityUsd).toBe(100000)
      expect(result.current.track2Error).toBeUndefined()

      // Background poll fails
      await act(async () => {
        vi.advanceTimersByTime(5000)
        await Promise.resolve()
        await Promise.resolve()
      })

      expect(result.current.track2?.data?.equityUsd).toBe(100000)
      expect(result.current.track2Error).toBe('Network offline')
      expect(result.current.track2Loading).toBe(false)

      // Next poll recovers
      await act(async () => {
        vi.advanceTimersByTime(5000)
        await Promise.resolve()
        await Promise.resolve()
      })

      expect(result.current.track2Error).toBeUndefined()
    })

    it('does not abort slow (>5s) in-flight requests on background poll ticks', async () => {
      vi.useFakeTimers()

      let resolveSlow!: (value: typeof mockSnapshot) => void
      let capturedSignal: AbortSignal | undefined
      mockGet.mockImplementationOnce((_url: string, opts?: { signal?: AbortSignal }) => {
        capturedSignal = opts?.signal
        return new Promise(resolve => {
          resolveSlow = resolve
        })
      })

      const { result } = renderHook(() => useDashboardData())

      // Advance past the 5s poll tick while initial request is still in flight
      await act(async () => {
        vi.advanceTimersByTime(6000)
      })

      expect(mockGet).toHaveBeenCalledTimes(1)
      expect(capturedSignal?.aborted).toBe(false)

      // Slow request resolves at 6s cleanly
      await act(async () => {
        resolveSlow(mockSnapshot)
        await Promise.resolve()
        await Promise.resolve()
      })

      expect(result.current.track2Loading).toBe(false)
      expect(result.current.track2?.data?.equityUsd).toBe(100000)
    })

    it('surfaces timeout error when a hung request exceeds REQUEST_TIMEOUT', async () => {
      vi.useFakeTimers()

      mockGet.mockImplementationOnce((_url: string, opts?: { signal?: AbortSignal }) => {
        return new Promise((_resolve, reject) => {
          opts?.signal?.addEventListener('abort', () => {
            const abortErr = new Error('The operation was aborted')
            abortErr.name = 'AbortError'
            reject(abortErr)
          })
        })
      })

      const { result } = renderHook(() => useDashboardData())

      await act(async () => {
        vi.advanceTimersByTime(30000)
        await Promise.resolve()
        await Promise.resolve()
      })

      expect(result.current.track2Loading).toBe(false)
      expect(result.current.track2Error).toBe('Dashboard request timed out')
    })

    it('clears polling interval and aborts in-flight request on unmount', async () => {
      vi.useFakeTimers()
      let capturedSignal: AbortSignal | undefined
      mockGet.mockImplementationOnce((_url: string, opts?: { signal?: AbortSignal }) => {
        capturedSignal = opts?.signal
        return new Promise(() => {})
      })

      const { unmount } = renderHook(() => useDashboardData())
      expect(mockGet).toHaveBeenCalledTimes(1)

      unmount()

      expect(capturedSignal?.aborted).toBe(true)

      await act(async () => {
        vi.advanceTimersByTime(15000)
      })
      expect(mockGet).toHaveBeenCalledTimes(1)
    })
  })

  describe('error states', () => {
    it('sets error when initial API call fails', async () => {
      mockGet.mockRejectedValue(new Error('Network error'))

      const { result } = renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(result.current.guardStatusError).toBe('Network error')
        expect(result.current.track2Error).toBe('Network error')
      })
    })
  })

  describe('emergency close', () => {
    it('calls closePositions with scope and stopEngine', async () => {
      const { result } = renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(result.current.guardStatus).not.toBeNull()
      })

      await act(async () => {
        await result.current.onEmergencyClose('ALL', true, 'idem-1')
      })

      expect(mockClosePositions).toHaveBeenCalledWith({
        scope: 'ALL',
        stopEngine: true,
        idempotencyKey: 'idem-1',
      })
    })
  })

  describe('auto trading toggle', () => {
    it('calls API when auto trading is toggled', async () => {
      const { result } = renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(result.current.guardStatus).not.toBeNull()
      })

      await act(async () => {
        await result.current.onToggleAutoTrading(true)
      })

      expect(mockPost).toHaveBeenCalledWith('/trading/auto-trading', { enabled: true })
    })
  })

  describe('refresh function', () => {
    it('provides refresh function to manually refresh data', async () => {
      const { result } = renderHook(() => useDashboardData())

      await waitFor(() => {
        expect(result.current.guardStatus).not.toBeNull()
      })

      mockGet.mockClear()

      await act(async () => {
        await result.current.refresh()
      })

      expect(mockGet).toHaveBeenCalledWith(
        '/dashboard/snapshot',
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
    })
  })
})
