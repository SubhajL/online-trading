import { Test } from '@nestjs/testing';
import { ConfigService } from '@nestjs/config';
import { DashboardService } from './dashboard.service';
import { BalancesService } from '../balances/balances.service';
import { TradingService } from '../trading/trading.service';
import { EngineClientService } from '../engine-client/engine-client.service';
import { EquitySampleRepository } from './repositories/equity-sample.repository';
import {
  Track2PortfolioRepository,
  type Track2SnapshotBundle,
} from './repositories/track2-portfolio.repository';
import type { Track2RebalanceRunEntity } from './entities/track2-rebalance-run.entity';
import type { Track2TargetWeightEntity } from './entities/track2-target-weight.entity';

function makeTrack2Bundle(overrides?: {
  run?: Partial<Track2RebalanceRunEntity>;
  weights?: Partial<Track2TargetWeightEntity>[];
  waterfall?: Partial<Track2SnapshotBundle['waterfall']>;
}): Track2SnapshotBundle {
  const run: Track2RebalanceRunEntity = {
    runId: '11111111-1111-4111-8111-111111111111',
    rebalanceDate: '2026-06-30',
    executionMode: 'paper',
    portfolioKey: 'track2-spot-paper-default',
    status: 'COMPLETED',
    configHash: 'sha256-test',
    targetVol: '0.200000',
    realizedVol20d: null,
    realizedVol60d: '0.184500',
    equityUsd: '100000.00000000',
    freeCashUsd: '37500.00000000',
    peakEquityUsd: '105000.00000000',
    drawdownPct: '-0.047619',
    trendGrossWeight: '0.625000',
    carryWeight: '0.000000',
    cashWeight: '0.375000',
    ddHaltActive: false,
    barrierStatus: 'COMPLETE',
    barrierLagSeconds: '14.250',
    missingSymbols: [],
    strandedSymbols: [],
    eligibleCount: 25,
    selectedCount: 15,
    ordersSubmitted: 4,
    ordersFailed: 0,
    observedAt: new Date('2026-06-30T00:00:14.250Z'),
    completedAt: new Date('2026-06-30T00:01:02.000Z'),
    createdAt: new Date('2026-06-30T00:00:05.000Z'),
    updatedAt: new Date('2026-06-30T00:01:02.000Z'),
    ...overrides?.run,
  };

  const defaultWeights: Track2TargetWeightEntity[] = [
    {
      weightId: '22222222-2222-4222-8222-222222222221',
      runId: run.runId,
      rebalanceDate: run.rebalanceDate,
      symbol: 'BTCUSDT',
      isCore: true,
      isSelectedTop15: true,
      avg30dQuoteVolUsd: '2500000000.00',
      liquidityRank: 1,
      trendScore: '0.845000',
      effectiveVol: '0.420000',
      rawTargetWeight: '0.280000',
      bufferedTargetWeight: '0.280000',
      riskAdjustedTargetWeight: '0.280000',
      preTradeWeight: '0.250000',
      postTradeWeight: '0.280000',
      heldQty: '0.45000000',
      markPrice: '62222.22000000',
      healthStatus: 'HEALTHY',
      delistingFlag: false,
      action: 'BUY',
      statusReason: null,
    },
    {
      weightId: '22222222-2222-4222-8222-222222222222',
      runId: run.runId,
      rebalanceDate: run.rebalanceDate,
      symbol: 'DELISTUSDT',
      isCore: false,
      isSelectedTop15: false,
      avg30dQuoteVolUsd: null,
      liquidityRank: null,
      trendScore: '0.000000',
      effectiveVol: null,
      rawTargetWeight: '0.000000',
      bufferedTargetWeight: '0.000000',
      riskAdjustedTargetWeight: '0.000000',
      preTradeWeight: '0.030000',
      postTradeWeight: '0.000000',
      heldQty: '0.00000000',
      markPrice: '1.25000000',
      healthStatus: 'FORCE_EXIT_TRADABLE',
      delistingFlag: true,
      action: 'EXIT',
      statusReason: 'Binance Monitoring Tag forced exit',
    },
  ];

  const weights = overrides?.weights
    ? (overrides.weights.map((w, idx) => ({
        ...defaultWeights[0],
        ...w,
        weightId: w.weightId ?? `22222222-2222-4222-8222-22222222220${idx}`,
      })) as Track2TargetWeightEntity[])
    : defaultWeights;

  return {
    run,
    weights,
    waterfall: {
      windowDays: 30,
      sampleCount: 14,
      avgTrendGrossWeight: '0.600000',
      avgCarryWeight: '0.000000',
      avgCashWeight: '0.400000',
      ...overrides?.waterfall,
    },
  };
}

describe('DashboardService', () => {
  const mockBalancesService = {
    getBalances: jest.fn(),
  };

  const mockTradingService = {
    getPositions: jest.fn(),
    getActiveOrders: jest.fn(),
    isAutoTradingEnabled: jest.fn(),
  };

  const mockEngineClient = {
    checkHealth: jest.fn(),
  };

  const mockEquitySampleRepository = {
    findLatest: jest.fn(),
    insertSample: jest.fn(),
    findSince: jest.fn(),
  };

  const mockTrack2PortfolioRepository = {
    findLatestWithWeights: jest.fn(),
  };

  const mockConfigService = {
    get: jest.fn(),
  };

  let service: DashboardService;

  beforeEach(async () => {
    jest.clearAllMocks();
    mockConfigService.get.mockReturnValue(undefined);
    mockTrack2PortfolioRepository.findLatestWithWeights.mockResolvedValue(null);

    const module = await Test.createTestingModule({
      providers: [
        DashboardService,
        { provide: BalancesService, useValue: mockBalancesService },
        { provide: TradingService, useValue: mockTradingService },
        { provide: EngineClientService, useValue: mockEngineClient },
        { provide: EquitySampleRepository, useValue: mockEquitySampleRepository },
        { provide: Track2PortfolioRepository, useValue: mockTrack2PortfolioRepository },
        { provide: ConfigService, useValue: mockConfigService },
      ],
    }).compile();

    service = module.get(DashboardService);
  });

  function setupBaseSnapshotMocks() {
    mockBalancesService.getBalances.mockResolvedValue([
      { asset: 'USDT', free: 10, locked: 0, total: 10, venue: 'SPOT', usdValue: 10 },
    ]);
    mockTradingService.getPositions.mockResolvedValue([]);
    mockTradingService.getActiveOrders.mockResolvedValue([]);
    mockTradingService.isAutoTradingEnabled.mockReturnValue(false);
    mockEngineClient.checkHealth.mockResolvedValue({ status: 'up' });
    mockEquitySampleRepository.findLatest.mockResolvedValue({
      timestamp: new Date(),
    });
    mockEquitySampleRepository.findSince.mockResolvedValue([]);
  }

  it('returns snapshot with equity curve and track2 envelope from repository', async () => {
    setupBaseSnapshotMocks();
    mockEquitySampleRepository.findLatest.mockResolvedValue({
      timestamp: new Date(Date.now() - 120_000),
    });
    mockEquitySampleRepository.insertSample.mockResolvedValue(undefined);
    mockEquitySampleRepository.findSince.mockResolvedValue([
      { timestamp: new Date('2025-01-01T00:00:00.000Z'), equity: '10' },
    ]);
    mockTrack2PortfolioRepository.findLatestWithWeights.mockResolvedValue(makeTrack2Bundle());

    const snapshot = await service.getSnapshot();

    expect(snapshot.exposure.totalEquity).toBe(10);
    expect(snapshot.equityCurve).toEqual([{ timestamp: '2025-01-01T00:00:00.000Z', equity: 10 }]);
    expect(snapshot.track2.status).toBe('OK');
    expect(snapshot.track2.executionMode).toBe('paper');
    expect(snapshot.track2.data?.realizedVol20d).toBeNull();
    expect(snapshot.track2.data?.realizedVol60d).toBeCloseTo(0.1845, 6);
    expect(snapshot.track2.data?.targetVol).toBe(0.2);
    expect(snapshot.track2.data?.targetVolLabel).toBe('tv20');
    expect(snapshot.track2.data?.drawdownPct).toBeCloseTo(-4.7619, 4);
    expect(snapshot.track2.data?.waterfall).toEqual({
      windowDays: 30,
      sampleCount: 14,
      avgTrendPct: 60,
      avgCarryPct: 0,
      avgCashPct: 40,
      latestTrendPct: 62.5,
      latestCarryPct: 0,
      latestCashPct: 37.5,
    });
    expect(snapshot.track2.data?.top15Weights).toHaveLength(1);
    expect(snapshot.track2.data?.residualWeights).toHaveLength(1);
    expect(snapshot.track2.data?.residualWeights[0].symbol).toBe('DELISTUSDT');
    expect(snapshot.track2.data?.residualWeights[0].effectiveVol).toBeNull();
    expect(snapshot.track2.data?.residualWeights[0].avg30dQuoteVolUsd).toBeNull();
  });

  it('inserts equity sample when latest is stale', async () => {
    setupBaseSnapshotMocks();
    mockEquitySampleRepository.findLatest.mockResolvedValue({
      timestamp: new Date(Date.now() - 120_000),
    });

    await service.getSnapshot();

    expect(mockEquitySampleRepository.insertSample).toHaveBeenCalledTimes(1);
    expect(mockEquitySampleRepository.insertSample).toHaveBeenCalledWith(expect.any(Date), 10);
  });

  it('does not insert equity sample when latest is recent', async () => {
    setupBaseSnapshotMocks();

    await service.getSnapshot();

    expect(mockEquitySampleRepository.insertSample).not.toHaveBeenCalled();
  });

  it('uses TRACK2_DASHBOARD_MODE env default when query mode is omitted and lets query mode override', async () => {
    mockConfigService.get.mockImplementation((key: string) =>
      key === 'TRACK2_DASHBOARD_MODE' ? 'live' : undefined,
    );
    mockTrack2PortfolioRepository.findLatestWithWeights.mockResolvedValue(null);

    const envDefault = await service.getTrack2Summary();
    expect(envDefault).toEqual({
      status: 'EMPTY',
      executionMode: 'live',
      data: null,
      errorCode: null,
      message: null,
    });
    expect(mockTrack2PortfolioRepository.findLatestWithWeights).toHaveBeenCalledWith('live');

    const overridden = await service.getTrack2Summary('paper');
    expect(overridden.executionMode).toBe('paper');
    expect(mockTrack2PortfolioRepository.findLatestWithWeights).toHaveBeenCalledWith('paper');
  });

  it('catches PostgreSQL 42P01 narrowly and returns EMPTY envelope', async () => {
    const pg42p01Error = Object.assign(
      new Error('relation "track2_rebalance_runs" does not exist'),
      {
        driverError: { code: '42P01' },
      },
    );
    mockTrack2PortfolioRepository.findLatestWithWeights.mockRejectedValue(pg42p01Error);

    const result = await service.getTrack2Summary('paper');

    expect(result).toEqual({
      status: 'EMPTY',
      executionMode: 'paper',
      data: null,
      errorCode: null,
      message: null,
    });
  });

  it('surfaces non-42P01 DB errors as UNAVAILABLE with sanitized message without breaking snapshot panels', async () => {
    setupBaseSnapshotMocks();
    const dbDownError = Object.assign(
      new Error('password authentication failed for user "trading_user" at 10.0.0.5:5432'),
      {
        driverError: { code: '08006' },
      },
    );
    mockTrack2PortfolioRepository.findLatestWithWeights.mockRejectedValue(dbDownError);

    const snapshot = await service.getSnapshot();

    expect(snapshot.exposure.totalEquity).toBe(10);
    expect(snapshot.track2.status).toBe('UNAVAILABLE');
    expect(snapshot.track2.data).toBeNull();
    expect(snapshot.track2.errorCode).toBe('08006');
    expect(snapshot.track2.message).toBe('Track 2 telemetry store is currently unreachable.');
    expect(snapshot.track2.message).not.toContain('trading_user');
    expect(snapshot.track2.message).not.toContain('10.0.0.5');
  });

  it('surfaces invalid TRACK2_DASHBOARD_MODE env config as UNAVAILABLE (TRACK2_INVALID_MODE)', async () => {
    mockConfigService.get.mockImplementation((key: string) =>
      key === 'TRACK2_DASHBOARD_MODE' ? 'staging' : undefined,
    );

    const result = await service.getTrack2Summary();

    expect(result).toEqual({
      status: 'UNAVAILABLE',
      executionMode: 'paper',
      data: null,
      errorCode: 'TRACK2_INVALID_MODE',
      message: 'Track 2 dashboard execution mode configuration is invalid.',
    });
    expect(mockTrack2PortfolioRepository.findLatestWithWeights).not.toHaveBeenCalled();
  });

  it('surfaces non-numeric or whitespace-only corrupted DB values as UNAVAILABLE instead of NaN or 0', async () => {
    mockTrack2PortfolioRepository.findLatestWithWeights.mockResolvedValueOnce(
      makeTrack2Bundle({
        run: { equityUsd: 'not-a-number' },
      }),
    );

    const invalidResult = await service.getTrack2Summary('paper');
    expect(invalidResult.status).toBe('UNAVAILABLE');
    expect(invalidResult.data).toBeNull();
    expect(invalidResult.errorCode).toBe('TRACK2_PARSE_ERROR');

    mockTrack2PortfolioRepository.findLatestWithWeights.mockResolvedValueOnce(
      makeTrack2Bundle({
        run: { equityUsd: '   ' },
      }),
    );

    const whitespaceResult = await service.getTrack2Summary('paper');
    expect(whitespaceResult.status).toBe('UNAVAILABLE');
    expect(whitespaceResult.data).toBeNull();
    expect(whitespaceResult.errorCode).toBe('TRACK2_PARSE_ERROR');
  });

  it('excludes unheld healthy non-Top-15 universe rows from residualWeights while retaining them in weights', async () => {
    const bundle = makeTrack2Bundle({
      weights: [
        {
          weightId: '22222222-2222-4222-8222-222222222221',
          symbol: 'BTCUSDT',
          isCore: true,
          isSelectedTop15: true,
          liquidityRank: 1,
          postTradeWeight: '0.280000',
          action: 'HOLD',
        },
        {
          weightId: '22222222-2222-4222-8222-222222222222',
          symbol: 'IDLE16USDT',
          isCore: false,
          isSelectedTop15: false,
          liquidityRank: 16,
          rawTargetWeight: '0.000000',
          bufferedTargetWeight: '0.000000',
          riskAdjustedTargetWeight: '0.000000',
          preTradeWeight: '0.000000',
          postTradeWeight: '0.000000',
          heldQty: '0.00000000',
          healthStatus: 'HEALTHY',
          delistingFlag: false,
          action: 'HOLD',
        },
        {
          weightId: '22222222-2222-4222-8222-222222222223',
          symbol: 'DELISTUSDT',
          isCore: false,
          isSelectedTop15: false,
          liquidityRank: null,
          rawTargetWeight: '0.000000',
          bufferedTargetWeight: '0.000000',
          riskAdjustedTargetWeight: '0.000000',
          preTradeWeight: '0.030000',
          postTradeWeight: '0.000000',
          heldQty: '0.00000000',
          healthStatus: 'FORCE_EXIT_TRADABLE',
          delistingFlag: true,
          action: 'EXIT',
        },
      ],
    });
    mockTrack2PortfolioRepository.findLatestWithWeights.mockResolvedValue(bundle);

    const result = await service.getTrack2Summary('paper');

    expect(result.status).toBe('OK');
    expect(result.data?.weights.map((w) => w.symbol)).toEqual([
      'BTCUSDT',
      'IDLE16USDT',
      'DELISTUSDT',
    ]);
    expect(result.data?.top15Weights.map((w) => w.symbol)).toEqual(['BTCUSDT']);
    expect(result.data?.residualWeights.map((w) => w.symbol)).toEqual(['DELISTUSDT']);
  });
});
