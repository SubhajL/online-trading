'use client'

import { useMemo, useCallback, useState, useEffect, useRef } from 'react'
import { apiClient } from '@/services/api'
import { REQUEST_TIMEOUT } from '@/config/constants'
import { useEmergencySell } from './useEmergencySell'
import type { Position, Balance } from '@/types'
import type {
  GuardStatusResponse,
  ExposureSummary,
  TradingKPIs,
  EquityPoint,
  PipelineHealthResponse,
  EngineStatus,
  EmergencyCloseScope,
  DashboardSnapshot,
  EmergencyCloseResult,
  Track2DashboardEnvelope,
} from '@/types/dashboard'

const DEFAULT_EMPTY_TRACK2_ENVELOPE: Track2DashboardEnvelope = {
  status: 'EMPTY',
  executionMode: 'paper',
  data: null,
  errorCode: null,
  message: null,
}

type UseDashboardDataReturn = {
  // Safety data
  guardStatus: GuardStatusResponse | null
  guardStatusLoading: boolean
  guardStatusError: string | undefined

  // Exposure data
  exposure: ExposureSummary | null
  exposureLoading: boolean
  exposureError: string | undefined

  // KPIs
  kpis: TradingKPIs | null
  kpisLoading: boolean
  kpisError: string | undefined

  // Equity curve
  equityCurve: EquityPoint[]
  equityCurveLoading: boolean
  equityCurveError: string | undefined

  // Pipeline health
  pipelineHealth: PipelineHealthResponse | null
  pipelineHealthLoading: boolean
  pipelineHealthError: string | undefined

  // Engine status
  engineStatus: EngineStatus | null
  engineStatusLoading: boolean
  engineStatusError: string | undefined
  activeSignals: number
  onToggleAutoTrading: (enabled: boolean) => void

  // Track 2 daily trend allocation
  track2: Track2DashboardEnvelope | null
  track2Loading: boolean
  track2Error: string | undefined

  // Emergency controls
  onEmergencyClose: (
    scope: EmergencyCloseScope,
    stopEngine: boolean,
    idempotencyKey: string,
  ) => Promise<EmergencyCloseResult>

  // Positions
  positions: Position[]
  positionsLoading: boolean

  // Balances
  balances: Balance[]
  balancesLoading: boolean

  // Refresh
  refresh: () => Promise<void>
}

// Type for the BFF dashboard snapshot response
type DashboardSnapshotResponse = DashboardSnapshot & {
  guardStatus: GuardStatusResponse
  pipelineHealth: PipelineHealthResponse
  equityCurve: EquityPoint[]
}

function isAbortError(error: unknown): boolean {
  return (
    error instanceof Error &&
    (error.name === 'AbortError' || error.message.toLowerCase().includes('aborted'))
  )
}

export function useDashboardData(): UseDashboardDataReturn {
  const [snapshot, setSnapshot] = useState<DashboardSnapshotResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  const hasLoadedRef = useRef(false)
  const inFlightRef = useRef(false)
  const requestSeqRef = useRef(0)
  const abortControllerRef = useRef<AbortController | null>(null)
  const isMountedRef = useRef(true)

  const { closePositions } = useEmergencySell()

  const fetchSnapshot = useCallback(async (options: { force?: boolean } = {}) => {
    const { force = false } = options
    if (!force && inFlightRef.current) {
      return
    }

    const seq = ++requestSeqRef.current
    abortControllerRef.current?.abort()
    const controller = new AbortController()
    abortControllerRef.current = controller
    inFlightRef.current = true

    let timedOut = false
    const timeoutId = setTimeout(() => {
      timedOut = true
      controller.abort()
    }, REQUEST_TIMEOUT)

    if (!hasLoadedRef.current) {
      setLoading(true)
    }

    try {
      const data = await apiClient.get<DashboardSnapshotResponse>('/dashboard/snapshot', {
        signal: controller.signal,
      })
      if (!isMountedRef.current || seq !== requestSeqRef.current) {
        return
      }
      hasLoadedRef.current = true
      setSnapshot(data)
      setError(null)
    } catch (err) {
      if (!isMountedRef.current || seq !== requestSeqRef.current) {
        return
      }
      if (timedOut) {
        setError('Dashboard request timed out')
      } else if (isAbortError(err) && controller.signal.aborted) {
        return
      } else {
        const errorMessage = err instanceof Error ? err.message : 'Failed to fetch dashboard data'
        setError(errorMessage)
      }
    } finally {
      clearTimeout(timeoutId)
      if (isMountedRef.current && seq === requestSeqRef.current) {
        inFlightRef.current = false
        setLoading(false)
      }
    }
  }, [])

  // Initial fetch & unmount cleanup
  useEffect(() => {
    isMountedRef.current = true
    void fetchSnapshot({ force: true })

    return () => {
      isMountedRef.current = false
      inFlightRef.current = false
      abortControllerRef.current?.abort()
    }
  }, [fetchSnapshot])

  // Auto-refresh every 5 seconds (skips if prior poll is still in flight; keeps cached data visible)
  useEffect(() => {
    const interval = setInterval(() => {
      void fetchSnapshot({ force: false })
    }, 5000)
    return () => clearInterval(interval)
  }, [fetchSnapshot])

  // Map snapshot data to Position type
  const positions: Position[] = useMemo(() => {
    if (!snapshot?.positions) return []
    return snapshot.positions.map(p => ({
      symbol: p.symbol as Position['symbol'],
      side: p.side,
      quantity: p.quantity,
      entryPrice: p.entryPrice,
      markPrice: p.markPrice,
      pnl: p.pnl,
      pnlPercent: p.pnlPercent,
      venue: p.venue as Position['venue'],
    }))
  }, [snapshot?.positions])

  // Map snapshot data to Balance type
  const balances: Balance[] = useMemo(() => {
    if (!snapshot?.balances) return []
    return snapshot.balances.map(b => ({
      asset: b.asset,
      free: b.free,
      locked: b.locked,
      total: b.total,
      venue: b.venue,
      usdValue: b.usdValue ?? undefined,
    }))
  }, [snapshot?.balances])

  const track2: Track2DashboardEnvelope | null = useMemo(() => {
    if (!snapshot) return null
    return snapshot.track2 ?? DEFAULT_EMPTY_TRACK2_ENVELOPE
  }, [snapshot])

  const forceRefresh = useCallback(() => fetchSnapshot({ force: true }), [fetchSnapshot])

  // Handlers
  const onToggleAutoTrading = useCallback(
    async (enabled: boolean) => {
      try {
        await apiClient.post('/trading/auto-trading', { enabled })
        await forceRefresh()
      } catch (err) {
        console.error('Failed to toggle auto trading:', err)
      }
    },
    [forceRefresh],
  )

  const onEmergencyClose = useCallback(
    async (scope: EmergencyCloseScope, stopEngine: boolean, idempotencyKey: string) => {
      const response = await closePositions({ scope, stopEngine, idempotencyKey })
      await forceRefresh()
      return response
    },
    [closePositions, forceRefresh],
  )

  return {
    // Safety data
    guardStatus: snapshot?.guardStatus ?? null,
    guardStatusLoading: loading,
    guardStatusError: error ?? undefined,

    // Exposure data
    exposure: snapshot?.exposure ?? null,
    exposureLoading: loading,
    exposureError: error ?? undefined,

    // KPIs
    kpis: snapshot?.kpis ?? null,
    kpisLoading: loading,
    kpisError: error ?? undefined,

    // Equity curve
    equityCurve: snapshot?.equityCurve ?? [],
    equityCurveLoading: loading,
    equityCurveError: error ?? undefined,

    // Pipeline health
    pipelineHealth: snapshot?.pipelineHealth ?? null,
    pipelineHealthLoading: loading,
    pipelineHealthError: error ?? undefined,

    // Engine status
    engineStatus: snapshot?.engineStatus ?? null,
    engineStatusLoading: loading,
    engineStatusError: error ?? undefined,
    activeSignals: 0,
    onToggleAutoTrading,

    // Track 2 daily trend allocation
    track2,
    track2Loading: loading,
    track2Error: error ?? undefined,

    // Emergency controls
    onEmergencyClose,

    // Positions
    positions,
    positionsLoading: loading,

    // Balances
    balances,
    balancesLoading: loading,

    // Refresh
    refresh: forceRefresh,
  }
}
