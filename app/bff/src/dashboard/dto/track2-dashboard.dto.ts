import { IsIn, IsOptional } from 'class-validator';

export type Track2ExecutionMode = 'paper' | 'live';

export type Track2RunStatus =
  | 'PREPARING'
  | 'PLANNED'
  | 'SELLING'
  | 'BUYING'
  | 'RECONCILING'
  | 'COMPLETED'
  | 'STALE_FAIL_CLOSED'
  | 'FAILED';

export type Track2BarrierStatus = 'COMPLETE' | 'STALE_FAIL_CLOSED' | 'ERROR';

export type Track2SymbolHealthStatus = 'HEALTHY' | 'FORCE_EXIT_TRADABLE' | 'NON_TRADABLE_STRANDED';

export type Track2WeightAction = 'BUY' | 'SELL' | 'HOLD' | 'EXIT' | 'BLOCKED' | 'STRANDED';

export type Track2EnvelopeStatus = 'OK' | 'EMPTY' | 'UNAVAILABLE';

export class Track2QueryDto {
  @IsOptional()
  @IsIn(['paper', 'live'])
  mode?: Track2ExecutionMode;
}

/**
 * Percentages (*Pct) are standardized on a 0..100 scale.
 * Weights (*Weight) and volatilities (*Vol) are standardized as fractions in 0..1.
 */
export class Track2WaterfallDto {
  windowDays!: number;
  sampleCount!: number;
  avgTrendPct!: number;
  avgCarryPct!: number;
  avgCashPct!: number;
  latestTrendPct!: number;
  latestCarryPct!: number;
  latestCashPct!: number;
}

export class Track2WeightRowDto {
  weightId!: string;
  symbol!: string;
  isCore!: boolean;
  isSelectedTop15!: boolean;
  avg30dQuoteVolUsd!: number | null;
  liquidityRank!: number | null;
  trendScore!: number;
  /** Fraction (e.g. 0.45 = 45% annualized vol), null when unavailable. */
  effectiveVol!: number | null;
  /** Fractions in 0..1. */
  rawTargetWeight!: number;
  bufferedTargetWeight!: number;
  riskAdjustedTargetWeight!: number;
  preTradeWeight!: number;
  postTradeWeight!: number;
  heldQty!: number;
  markPrice!: number | null;
  healthStatus!: Track2SymbolHealthStatus;
  delistingFlag!: boolean;
  action!: Track2WeightAction;
  statusReason!: string | null;
}

export class Track2DashboardDto {
  runId!: string;
  rebalanceDate!: string;
  executionMode!: Track2ExecutionMode;
  portfolioKey!: string;
  status!: Track2RunStatus;
  configHash!: string;
  /** Fraction in (0, 0.35], e.g. 0.20 for tv20 or 0.35 for tv35. */
  targetVol!: number;
  targetVolLabel!: string;
  /** Fractions (e.g. 0.18 = 18%), null when <20d / <60d history. */
  realizedVol20d!: number | null;
  realizedVol60d!: number | null;
  equityUsd!: number;
  freeCashUsd!: number;
  peakEquityUsd!: number;
  /** Percentage points (e.g. -10.1 represents -10.1% drawdown). */
  drawdownPct!: number;
  /** Post-trade observed portfolio fractions in 0..1. */
  trendGrossWeight!: number;
  carryWeight!: number;
  cashWeight!: number;
  ddHaltActive!: boolean;
  barrierStatus!: Track2BarrierStatus;
  barrierLagSeconds!: number;
  missingSymbols!: string[];
  strandedSymbols!: string[];
  eligibleCount!: number;
  selectedCount!: number;
  ordersSubmitted!: number;
  ordersFailed!: number;
  observedAt!: string;
  completedAt!: string | null;
  waterfall!: Track2WaterfallDto;
  top15Weights!: Track2WeightRowDto[];
  residualWeights!: Track2WeightRowDto[];
  weights!: Track2WeightRowDto[];
}

export class Track2DashboardEnvelopeDto {
  status!: Track2EnvelopeStatus;
  executionMode!: Track2ExecutionMode;
  data!: Track2DashboardDto | null;
  errorCode?: string | null;
  message?: string | null;
}

export type Track2EnvelopeDto = Track2DashboardEnvelopeDto;
