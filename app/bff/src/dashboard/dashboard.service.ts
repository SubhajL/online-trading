import { Injectable, Logger } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { BalancesService } from '../balances/balances.service';
import { TradingService } from '../trading/trading.service';
import { EngineClientService } from '../engine-client/engine-client.service';
import { EquitySampleRepository } from './repositories/equity-sample.repository';
import {
  Track2PortfolioRepository,
  type Track2SnapshotBundle,
} from './repositories/track2-portfolio.repository';
import type { Track2TargetWeightEntity } from './entities/track2-target-weight.entity';
import {
  DashboardSnapshotDto,
  TradingKPIsDto,
  ExposureSummaryDto,
  GuardStatusResponseDto,
  EngineStatusDto,
  PipelineHealthResponseDto,
  EquityPointDto,
  PositionDto,
} from './dto/dashboard.dto';
import type {
  Track2DashboardDto,
  Track2DashboardEnvelopeDto,
  Track2ExecutionMode,
  Track2WaterfallDto,
  Track2WeightRowDto,
} from './dto/track2-dashboard.dto';

class Track2ParseError extends Error {
  readonly code = 'TRACK2_PARSE_ERROR';

  constructor(message: string) {
    super(message);
    this.name = 'Track2ParseError';
  }
}

class Track2ConfigError extends Error {
  readonly code = 'TRACK2_INVALID_MODE';

  constructor(message: string) {
    super(message);
    this.name = 'Track2ConfigError';
  }
}

function parseRequiredNumeric(raw: string | number | null | undefined, field: string): number {
  if (raw === null || raw === undefined) {
    throw new Track2ParseError(`Missing required Track 2 numeric field: ${field}`);
  }
  const normalized = typeof raw === 'string' ? raw.trim() : raw;
  if (normalized === '') {
    throw new Track2ParseError(`Missing required Track 2 numeric field: ${field}`);
  }
  const value = typeof normalized === 'number' ? normalized : Number(normalized);
  if (!Number.isFinite(value)) {
    throw new Track2ParseError(`Invalid Track 2 numeric field ${field}: ${String(raw)}`);
  }
  return value;
}

function parseNullableNumeric(
  raw: string | number | null | undefined,
  field: string,
): number | null {
  if (raw === null || raw === undefined) {
    return null;
  }
  const normalized = typeof raw === 'string' ? raw.trim() : raw;
  if (normalized === '') {
    throw new Track2ParseError(`Invalid empty Track 2 numeric field: ${field}`);
  }
  const value = typeof normalized === 'number' ? normalized : Number(normalized);
  if (!Number.isFinite(value)) {
    throw new Track2ParseError(`Invalid Track 2 numeric field ${field}: ${String(raw)}`);
  }
  return value;
}

function sanitizeTrack2PublicMessage(errorCode: string): string {
  switch (errorCode) {
    case 'TRACK2_PARSE_ERROR':
      return 'Track 2 telemetry data failed validation.';
    case 'TRACK2_INVALID_MODE':
      return 'Track 2 dashboard execution mode configuration is invalid.';
    default:
      return 'Track 2 telemetry store is currently unreachable.';
  }
}

function toPercentage(fraction: number): number {
  return Number((fraction * 100).toFixed(4));
}

function toIsoString(value: Date | string): string {
  if (value instanceof Date) {
    return value.toISOString();
  }
  return String(value);
}

function toIsoDate(value: Date | string): string {
  if (value instanceof Date) {
    return value.toISOString().slice(0, 10);
  }
  return String(value).slice(0, 10);
}

function getErrorCode(error: unknown): string | undefined {
  if (typeof error !== 'object' || error === null) {
    return undefined;
  }
  const record = error as {
    code?: unknown;
    driverError?: { code?: unknown };
    cause?: { code?: unknown };
  };
  if (typeof record.driverError?.code === 'string') {
    return record.driverError.code;
  }
  if (typeof record.code === 'string') {
    return record.code;
  }
  if (typeof record.cause?.code === 'string') {
    return record.cause.code;
  }
  return undefined;
}

function isPgUndefinedTableError(error: unknown): boolean {
  return getErrorCode(error) === '42P01';
}

@Injectable()
export class DashboardService {
  private readonly logger = new Logger(DashboardService.name);

  constructor(
    private readonly balancesService: BalancesService,
    private readonly tradingService: TradingService,
    private readonly engineClient: EngineClientService,
    private readonly equitySampleRepository: EquitySampleRepository,
    private readonly track2PortfolioRepository: Track2PortfolioRepository,
    private readonly configService: ConfigService,
  ) {}

  async getSnapshot(mode?: Track2ExecutionMode): Promise<DashboardSnapshotDto> {
    const [balances, positions, orders] = await Promise.all([
      this.balancesService.getBalances(),
      this.tradingService.getPositions(),
      this.tradingService.getActiveOrders(),
    ]);

    const mappedPositions: PositionDto[] = positions.map((p) => ({
      symbol: p.symbol,
      side: p.side as 'LONG' | 'SHORT',
      quantity: p.quantity,
      entryPrice: p.entryPrice,
      markPrice: p.currentPrice,
      pnl: p.pnl,
      pnlPercent: p.pnlPercent,
      venue: p.venue || 'SPOT',
    }));

    const exposure = this.calculateExposure(mappedPositions, balances);
    const [kpis, guardStatus, pipelineHealth, equityCurve, track2] = await Promise.all([
      this.buildKPIs(),
      this.buildGuardStatus(),
      this.buildPipelineHealth(),
      this.buildEquityCurve(exposure.totalEquity),
      this.getTrack2Summary(mode),
    ]);
    const engineStatus = this.buildEngineStatus();

    return {
      balances: balances.map((b) => ({
        asset: b.asset,
        free: b.free,
        locked: b.locked,
        total: b.total,
        venue: b.venue,
        usdValue: b.usdValue,
      })),
      positions: mappedPositions,
      recentOrders: orders.slice(0, 20).map((o) => ({
        orderId: o.orderId,
        symbol: o.symbol,
        side: o.side as 'BUY' | 'SELL',
        type: o.type,
        status: o.status,
        quantity: o.quantity,
        price: o.price ?? null,
        executedQuantity: o.executedQty ?? 0,
        createdAt: o.createdAt ?? new Date().toISOString(),
      })),
      kpis,
      exposure,
      guardStatus,
      engineStatus,
      pipelineHealth,
      equityCurve,
      track2,
      updatedAt: new Date().toISOString(),
    };
  }

  async getTrack2Summary(mode?: Track2ExecutionMode): Promise<Track2DashboardEnvelopeDto> {
    let resolvedMode: Track2ExecutionMode = 'paper';
    try {
      resolvedMode = this.resolveTrack2ExecutionMode(mode);
      const bundle = await this.track2PortfolioRepository.findLatestWithWeights(resolvedMode);

      if (!bundle) {
        return {
          status: 'EMPTY',
          executionMode: resolvedMode,
          data: null,
          errorCode: null,
          message: null,
        };
      }

      const data = this.mapTrack2Bundle(bundle);
      return {
        status: 'OK',
        executionMode: resolvedMode,
        data,
        errorCode: null,
        message: null,
      };
    } catch (error) {
      if (isPgUndefinedTableError(error)) {
        this.logger.warn(
          'Track 2 tables do not exist yet (PostgreSQL 42P01); returning EMPTY envelope',
        );
        return {
          status: 'EMPTY',
          executionMode: resolvedMode,
          data: null,
          errorCode: null,
          message: null,
        };
      }

      const errorCode = getErrorCode(error) ?? 'TRACK2_DB_ERROR';
      const internalMessage =
        error instanceof Error ? error.message : 'Unable to query Track 2 portfolio telemetry';
      this.logger.error(`Failed to load Track 2 telemetry (${errorCode}): ${internalMessage}`);

      return {
        status: 'UNAVAILABLE',
        executionMode: resolvedMode,
        data: null,
        errorCode,
        message: sanitizeTrack2PublicMessage(errorCode),
      };
    }
  }

  private resolveTrack2ExecutionMode(mode?: Track2ExecutionMode): Track2ExecutionMode {
    if (mode === 'paper' || mode === 'live') {
      return mode;
    }

    const configured = this.configService.get<string>('TRACK2_DASHBOARD_MODE');
    if (configured === undefined || configured === null || configured.trim() === '') {
      return 'paper';
    }

    const normalized = configured.trim().toLowerCase();
    if (normalized === 'paper' || normalized === 'live') {
      return normalized;
    }

    throw new Track2ConfigError(
      `Invalid TRACK2_DASHBOARD_MODE="${configured}"; expected "paper" or "live"`,
    );
  }

  private mapTrack2Bundle(bundle: Track2SnapshotBundle): Track2DashboardDto {
    const { run, weights, waterfall } = bundle;

    const targetVol = parseRequiredNumeric(run.targetVol, 'targetVol');
    const realizedVol20d = parseNullableNumeric(run.realizedVol20d, 'realizedVol20d');
    const realizedVol60d = parseNullableNumeric(run.realizedVol60d, 'realizedVol60d');
    const equityUsd = parseRequiredNumeric(run.equityUsd, 'equityUsd');
    const freeCashUsd = parseRequiredNumeric(run.freeCashUsd, 'freeCashUsd');
    const peakEquityUsd = parseRequiredNumeric(run.peakEquityUsd, 'peakEquityUsd');
    const drawdownFraction = parseRequiredNumeric(run.drawdownPct, 'drawdownPct');
    const trendGrossWeight = parseRequiredNumeric(run.trendGrossWeight, 'trendGrossWeight');
    const carryWeight = parseRequiredNumeric(run.carryWeight, 'carryWeight');
    const cashWeight = parseRequiredNumeric(run.cashWeight, 'cashWeight');
    const barrierLagSeconds = parseRequiredNumeric(run.barrierLagSeconds, 'barrierLagSeconds');

    const avgTrendFraction =
      waterfall.sampleCount > 0
        ? parseRequiredNumeric(waterfall.avgTrendGrossWeight, 'avgTrendGrossWeight')
        : 0;
    const avgCarryFraction =
      waterfall.sampleCount > 0
        ? parseRequiredNumeric(waterfall.avgCarryWeight, 'avgCarryWeight')
        : 0;
    const avgCashFraction =
      waterfall.sampleCount > 0
        ? parseRequiredNumeric(waterfall.avgCashWeight, 'avgCashWeight')
        : 0;

    const mappedWaterfall: Track2WaterfallDto = {
      windowDays: waterfall.windowDays,
      sampleCount: waterfall.sampleCount,
      avgTrendPct: toPercentage(avgTrendFraction),
      avgCarryPct: toPercentage(avgCarryFraction),
      avgCashPct: toPercentage(avgCashFraction),
      latestTrendPct: toPercentage(trendGrossWeight),
      latestCarryPct: toPercentage(carryWeight),
      latestCashPct: toPercentage(cashWeight),
    };

    const mappedWeights = weights.map((w) => this.mapTrack2Weight(w));
    const top15Weights = mappedWeights.filter((w) => w.isSelectedTop15);
    const residualWeights = mappedWeights.filter(
      (w) =>
        !w.isSelectedTop15 &&
        (w.preTradeWeight > 0 ||
          w.postTradeWeight > 0 ||
          w.heldQty > 0 ||
          w.riskAdjustedTargetWeight > 0 ||
          w.delistingFlag ||
          w.healthStatus !== 'HEALTHY' ||
          (w.action !== 'HOLD' && w.action !== 'BLOCKED')),
    );

    return {
      runId: run.runId,
      rebalanceDate: toIsoDate(run.rebalanceDate),
      executionMode: run.executionMode,
      portfolioKey: run.portfolioKey,
      status: run.status,
      configHash: run.configHash,
      targetVol,
      targetVolLabel: `tv${Math.round(targetVol * 100)}`,
      realizedVol20d,
      realizedVol60d,
      equityUsd,
      freeCashUsd,
      peakEquityUsd,
      drawdownPct: toPercentage(drawdownFraction),
      trendGrossWeight,
      carryWeight,
      cashWeight,
      ddHaltActive: Boolean(run.ddHaltActive),
      barrierStatus: run.barrierStatus,
      barrierLagSeconds,
      missingSymbols: Array.isArray(run.missingSymbols) ? run.missingSymbols : [],
      strandedSymbols: Array.isArray(run.strandedSymbols) ? run.strandedSymbols : [],
      eligibleCount: Number(run.eligibleCount ?? 0),
      selectedCount: Number(run.selectedCount ?? 0),
      ordersSubmitted: Number(run.ordersSubmitted ?? 0),
      ordersFailed: Number(run.ordersFailed ?? 0),
      observedAt: toIsoString(run.observedAt),
      completedAt: run.completedAt ? toIsoString(run.completedAt) : null,
      waterfall: mappedWaterfall,
      top15Weights,
      residualWeights,
      weights: mappedWeights,
    };
  }

  private mapTrack2Weight(weight: Track2TargetWeightEntity): Track2WeightRowDto {
    return {
      weightId: weight.weightId,
      symbol: weight.symbol,
      isCore: Boolean(weight.isCore),
      isSelectedTop15: Boolean(weight.isSelectedTop15),
      avg30dQuoteVolUsd: parseNullableNumeric(weight.avg30dQuoteVolUsd, 'avg30dQuoteVolUsd'),
      liquidityRank: weight.liquidityRank ?? null,
      trendScore: parseRequiredNumeric(weight.trendScore, 'trendScore'),
      effectiveVol: parseNullableNumeric(weight.effectiveVol, 'effectiveVol'),
      rawTargetWeight: parseRequiredNumeric(weight.rawTargetWeight, 'rawTargetWeight'),
      bufferedTargetWeight: parseRequiredNumeric(
        weight.bufferedTargetWeight,
        'bufferedTargetWeight',
      ),
      riskAdjustedTargetWeight: parseRequiredNumeric(
        weight.riskAdjustedTargetWeight,
        'riskAdjustedTargetWeight',
      ),
      preTradeWeight: parseRequiredNumeric(weight.preTradeWeight, 'preTradeWeight'),
      postTradeWeight: parseRequiredNumeric(weight.postTradeWeight, 'postTradeWeight'),
      heldQty: parseRequiredNumeric(weight.heldQty, 'heldQty'),
      markPrice: parseNullableNumeric(weight.markPrice, 'markPrice'),
      healthStatus: weight.healthStatus,
      delistingFlag: Boolean(weight.delistingFlag),
      action: weight.action,
      statusReason: weight.statusReason ?? null,
    };
  }

  private async buildGuardStatus(): Promise<GuardStatusResponseDto> {
    const engineHealth = await this.engineClient.checkHealth();

    return {
      engineState: engineHealth.status === 'up' ? 'ACTIVE' : 'STOPPED',
      guards: {
        drawdownGuard: { status: 'OK', blockedReason: null },
        maxPositionsGuard: { status: 'OK', blockedReason: null },
        newsGuard: { status: 'OK', blockedReason: null },
        volatilityGuard: { status: 'OK', blockedReason: null },
        correlationGuard: { status: 'OK', blockedReason: null },
      },
      overallStatus: 'OK',
      lastChecked: new Date().toISOString(),
    };
  }

  private buildEngineStatus(): EngineStatusDto {
    return {
      state: 'ACTIVE',
      autoTrading: this.tradingService.isAutoTradingEnabled(),
      lastDecisionAt: null,
      lastDecisionReason: null,
    };
  }

  private async buildKPIs(): Promise<TradingKPIsDto> {
    return {
      winRate: null,
      profitFactor: null,
      sharpeRatio: null,
      maxDrawdown: null,
      tradeCount: 0,
      tradingDays: 0,
      totalPnL: 0,
      dailyPnL: 0,
    };
  }

  private async buildPipelineHealth(): Promise<PipelineHealthResponseDto> {
    return {
      symbols: [],
      lastDecision: null,
      averageLagMs: 0,
      status: 'HEALTHY',
    };
  }

  private async buildEquityCurve(totalEquity: number): Promise<EquityPointDto[]> {
    const now = new Date();
    const sampleIntervalMs = 60_000;
    const retentionDays = 30;
    const limit = 2_000;

    const latest = await this.equitySampleRepository.findLatest();
    const shouldInsert = !latest || now.getTime() - latest.timestamp.getTime() >= sampleIntervalMs;

    if (shouldInsert) {
      try {
        await this.equitySampleRepository.insertSample(now, totalEquity);
      } catch (error) {
        this.logger.warn(
          `Failed to insert equity sample: ${error instanceof Error ? error.message : String(error)}`,
        );
      }
    }

    const since = new Date(now.getTime() - retentionDays * 24 * 60 * 60 * 1000);
    const samples = await this.equitySampleRepository.findSince(since, limit);

    return samples.map((s) => ({
      timestamp: s.timestamp.toISOString(),
      equity: Number(s.equity),
    }));
  }

  private calculateExposure(
    positions: PositionDto[],
    balances: { free: number; locked: number; total: number }[],
  ): ExposureSummaryDto {
    const spotPositions = positions.filter((p) => p.venue === 'SPOT');
    const futuresPositions = positions.filter((p) => p.venue === 'USD_M');

    const spotNotional = spotPositions.reduce((sum, p) => sum + p.quantity * p.markPrice, 0);
    const futuresNotional = futuresPositions.reduce(
      (sum, p) => sum + Math.abs(p.quantity) * p.markPrice,
      0,
    );

    const unrealizedPnl = positions.reduce((sum, p) => sum + p.pnl, 0);
    const totalEquity = balances.reduce((sum, b) => sum + b.total, 0);
    const availableMargin = balances.reduce((sum, b) => sum + b.free, 0);
    const usedMargin = balances.reduce((sum, b) => sum + b.locked, 0);

    return {
      totalNotional: spotNotional + futuresNotional,
      spotNotional,
      futuresNotional,
      unrealizedPnl,
      realizedPnlToday: 0,
      totalEquity,
      availableMargin,
      marginUsagePercent: totalEquity > 0 ? (usedMargin / totalEquity) * 100 : 0,
      positionCount: positions.length,
      spotPositionCount: spotPositions.length,
      futuresPositionCount: futuresPositions.length,
    };
  }
}
