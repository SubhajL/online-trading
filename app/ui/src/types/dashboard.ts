import type { Balance, Order, Position } from './index'

// Engine state types
export type EngineState = 'ACTIVE' | 'PAUSED' | 'STOPPED'

// Guard status types
export type GuardStatus = 'OK' | 'BLOCKED'

// Individual guard state used by GuardStatusPanel
export type GuardState = {
  status: GuardStatus
  blockedReason: string | null
}

// Guards object keyed by guard name
export type Guards = {
  drawdownGuard: GuardState
  maxPositionsGuard: GuardState
  newsGuard: GuardState
  volatilityGuard: GuardState
  correlationGuard: GuardState
}

// Response from /api/engine/guard-status
export type GuardStatusResponse = {
  engineState: EngineState
  guards: Guards
  overallStatus: GuardStatus
  lastChecked: string
}

export type EngineStatus = {
  state: EngineState
  autoTrading: boolean
  lastDecisionAt: string | null
  lastDecisionReason: string | null
}

// KPI types with null for insufficient data
export type TradingKPIs = {
  winRate: number | null
  profitFactor: number | null
  sharpeRatio: number | null
  maxDrawdown: number | null
  tradeCount: number
  tradingDays: number
  totalPnL: number
  dailyPnL: number
}

// Exposure summary - used by ExposurePanel
export type ExposureSummary = {
  totalNotional: number
  spotNotional: number
  futuresNotional: number
  unrealizedPnl: number
  realizedPnlToday: number
  totalEquity: number
  availableMargin: number
  marginUsagePercent: number
  positionCount: number
  spotPositionCount: number
  futuresPositionCount: number
}

// Equity curve point
export type EquityPoint = {
  timestamp: string
  equity: number
}

// Time range for equity curve
export type EquityTimeRange = '1D' | '1W' | '1M' | 'ALL'

// Track 2 Daily Trend telemetry types
export type Track2ExecutionMode = 'paper' | 'live'

export type Track2RunStatus =
  | 'PREPARING'
  | 'PLANNED'
  | 'SELLING'
  | 'BUYING'
  | 'RECONCILING'
  | 'COMPLETED'
  | 'STALE_FAIL_CLOSED'
  | 'FAILED'

export type Track2BarrierStatus = 'COMPLETE' | 'STALE_FAIL_CLOSED' | 'ERROR'

export type Track2SymbolHealthStatus = 'HEALTHY' | 'FORCE_EXIT_TRADABLE' | 'NON_TRADABLE_STRANDED'

export type Track2WeightAction = 'BUY' | 'SELL' | 'HOLD' | 'EXIT' | 'BLOCKED' | 'STRANDED'

export type Track2EnvelopeStatus = 'OK' | 'EMPTY' | 'UNAVAILABLE'

export type Track2WaterfallSummary = {
  windowDays: number
  sampleCount: number
  avgTrendPct: number
  avgCarryPct: number
  avgCashPct: number
  latestTrendPct: number
  latestCarryPct: number
  latestCashPct: number
}

export type Track2WeightRow = {
  weightId: string
  symbol: string
  isCore: boolean
  isSelectedTop15: boolean
  avg30dQuoteVolUsd: number | null
  liquidityRank: number | null
  trendScore: number
  effectiveVol: number | null
  rawTargetWeight: number
  bufferedTargetWeight: number
  riskAdjustedTargetWeight: number
  preTradeWeight: number
  postTradeWeight: number
  heldQty: number
  markPrice: number | null
  healthStatus: Track2SymbolHealthStatus
  delistingFlag: boolean
  action: Track2WeightAction
  statusReason: string | null
}

export type Track2DashboardSummary = {
  runId: string
  rebalanceDate: string
  executionMode: Track2ExecutionMode
  portfolioKey: string
  status: Track2RunStatus
  configHash: string
  targetVol: number
  targetVolLabel: string
  realizedVol20d: number | null
  realizedVol60d: number | null
  equityUsd: number
  freeCashUsd: number
  peakEquityUsd: number
  drawdownPct: number
  trendGrossWeight: number
  carryWeight: number
  cashWeight: number
  ddHaltActive: boolean
  barrierStatus: Track2BarrierStatus
  barrierLagSeconds: number
  missingSymbols: string[]
  strandedSymbols: string[]
  eligibleCount: number
  selectedCount: number
  ordersSubmitted: number
  ordersFailed: number
  observedAt: string
  completedAt: string | null
  waterfall: Track2WaterfallSummary
  top15Weights: Track2WeightRow[]
  residualWeights: Track2WeightRow[]
  weights: Track2WeightRow[]
}

export type Track2DashboardEnvelope = {
  status: Track2EnvelopeStatus
  executionMode: Track2ExecutionMode
  data: Track2DashboardSummary | null
  errorCode?: string | null
  message?: string | null
}

// Dashboard snapshot (unified response)
export type DashboardSnapshot = {
  guardStatus: GuardStatusResponse
  pipelineHealth: PipelineHealthResponse
  equityCurve: EquityPoint[]
  balances: Balance[]
  positions: Position[]
  recentOrders: Order[]
  kpis: TradingKPIs
  exposure: ExposureSummary
  engineStatus: EngineStatus
  track2?: Track2DashboardEnvelope
  updatedAt: string
}

// Pipeline health types
export type SymbolHealth = {
  symbol: string
  timeframe: string
  lastCandleTime: string
  lastProcessedTime: string
  lagMs: number
}

export type LastDecision = {
  timestamp: string
  symbol: string
  action: 'BUY' | 'SELL' | 'HOLD'
  reason: string
}

export type PipelineStatus = 'HEALTHY' | 'DEGRADED' | 'UNHEALTHY'

export type PipelineHealthResponse = {
  symbols: SymbolHealth[]
  lastDecision: LastDecision | null
  averageLagMs: number
  status: PipelineStatus
}

// Emergency close types - strict scope for type safety
export type EmergencyCloseScope = 'ALL' | 'SPOT' | 'FUTURES'

export type EmergencyCloseStepName = 'CANCEL_OPEN_ORDERS' | 'CLOSE_POSITIONS' | 'STOP_AUTO_TRADING'

export type EmergencyCloseStepStatus = 'SUCCESS' | 'FAILED' | 'SKIPPED'

export type EmergencyCloseStep = {
  name: EmergencyCloseStepName
  status: EmergencyCloseStepStatus
  startedAt: string
  finishedAt: string
  errors: string[]
  result: {
    canceledOrders?: number
    closedPositions?: number
    autoTradingDisabled?: boolean
  }
}

export type EmergencyCloseResponse = {
  success: boolean
  scope: EmergencyCloseScope
  stopEngine: boolean
  idempotencyKey: string
  canceledOrders: number
  closedPositions: number
  autoTradingDisabled: boolean
  steps: EmergencyCloseStep[]
  executionTimeMs: number
}

// Result type used by emergency-close UI
export type EmergencyCloseResult = EmergencyCloseResponse

// Emergency close state machine
export type EmergencyCloseState = 'IDLE' | 'CONFIRMING' | 'EXECUTING' | 'COMPLETED' | 'FAILED'

// Position summary for confirmation modal
export type PositionSummary = {
  spotPositions: number
  spotNotional: number
  spotPnL: number
  futuresPositions: number
  futuresNotional: number
  futuresPnL: number
  totalPositions: number
  totalNotional: number
  totalPnL: number
}
