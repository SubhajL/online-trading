import { Test, TestingModule } from '@nestjs/testing';
import { INestApplication, ValidationPipe } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { TypeOrmModule } from '@nestjs/typeorm';
import { DataSource } from 'typeorm';
import request from 'supertest';
import { DashboardController } from '../../src/dashboard/dashboard.controller';
import { DashboardService } from '../../src/dashboard/dashboard.service';
import { Track2RebalanceRunEntity } from '../../src/dashboard/entities/track2-rebalance-run.entity';
import { Track2TargetWeightEntity } from '../../src/dashboard/entities/track2-target-weight.entity';
import { Track2PortfolioRepository } from '../../src/dashboard/repositories/track2-portfolio.repository';
import { EquitySampleRepository } from '../../src/dashboard/repositories/equity-sample.repository';
import { BalancesService } from '../../src/balances/balances.service';
import { TradingService } from '../../src/trading/trading.service';
import { EngineClientService } from '../../src/engine-client/engine-client.service';
import { JwtAuthGuard } from '../../src/auth/guards/jwt-auth.guard';

interface TestPgConfig {
  host: string;
  port: number;
  username: string;
  password: string;
  database: string;
}

function resolveTestPgConfig(): TestPgConfig {
  const urlString = process.env.TEST_DATABASE_URL || process.env.DATABASE_URL;
  if (urlString) {
    const parsed = new URL(urlString);
    return {
      host: parsed.hostname || '127.0.0.1',
      port: parsed.port ? Number(parsed.port) : 5432,
      username: decodeURIComponent(parsed.username || 'trading_user'),
      password: decodeURIComponent(parsed.password || ''),
      database: parsed.pathname.replace(/^\//, '') || 'track2_s4_test',
    };
  }

  return {
    host: process.env.TRACK2_TEST_POSTGRES_HOST || '127.0.0.1',
    port: Number(process.env.TRACK2_TEST_POSTGRES_PORT || 15434),
    username: process.env.TRACK2_TEST_POSTGRES_USER || 'trading_user',
    password: process.env.TRACK2_TEST_POSTGRES_PASSWORD || 'track2_s4_test_pass',
    database: process.env.TRACK2_TEST_POSTGRES_DB || 'track2_s4_test',
  };
}

/**
 * Locked DREP §7 DDL fixture for track2_rebalance_runs and track2_target_weights,
 * created strictly inside an isolated ephemeral test schema so public tables are never touched.
 */
function buildTrack2SchemaDdl(schema: string): string {
  return `
CREATE TABLE IF NOT EXISTS "${schema}"."track2_rebalance_runs" (
  run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  rebalance_date DATE NOT NULL,
  execution_mode TEXT NOT NULL CHECK (execution_mode IN ('paper', 'live')),
  portfolio_key TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('PREPARING','PLANNED','SELLING','BUYING','RECONCILING','COMPLETED','STALE_FAIL_CLOSED','FAILED')),
  config_hash TEXT NOT NULL,
  target_vol NUMERIC(8,6) NOT NULL CHECK (target_vol > 0 AND target_vol <= 0.35),
  realized_vol_20d NUMERIC(10,6) NULL,
  realized_vol_60d NUMERIC(10,6) NULL,
  equity_usd NUMERIC(24,8) NOT NULL CHECK (equity_usd >= 0),
  free_cash_usd NUMERIC(24,8) NOT NULL CHECK (free_cash_usd >= 0),
  peak_equity_usd NUMERIC(24,8) NOT NULL CHECK (peak_equity_usd >= 0),
  drawdown_pct NUMERIC(10,6) NOT NULL,
  trend_gross_weight NUMERIC(10,6) NOT NULL CHECK (trend_gross_weight >= 0 AND trend_gross_weight <= 1.0),
  carry_weight NUMERIC(10,6) NOT NULL DEFAULT 0 CHECK (carry_weight >= 0 AND carry_weight <= 1.0),
  cash_weight NUMERIC(10,6) NOT NULL CHECK (cash_weight >= 0 AND cash_weight <= 1.0),
  dd_halt_active BOOLEAN NOT NULL DEFAULT FALSE,
  barrier_status TEXT NOT NULL CHECK (barrier_status IN ('COMPLETE', 'STALE_FAIL_CLOSED', 'ERROR')),
  barrier_lag_seconds NUMERIC(12,3) NOT NULL DEFAULT 0,
  missing_symbols JSONB NOT NULL DEFAULT '[]'::jsonb,
  stranded_symbols JSONB NOT NULL DEFAULT '[]'::jsonb,
  eligible_count INTEGER NOT NULL DEFAULT 0,
  selected_count INTEGER NOT NULL DEFAULT 0,
  orders_submitted INTEGER NOT NULL DEFAULT 0,
  orders_failed INTEGER NOT NULL DEFAULT 0,
  observed_at TIMESTAMPTZ NOT NULL,
  completed_at TIMESTAMPTZ NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
  CONSTRAINT uq_track2_rebalance_run UNIQUE (rebalance_date, execution_mode, portfolio_key)
);

CREATE TABLE IF NOT EXISTS "${schema}"."track2_target_weights" (
  weight_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  run_id UUID NOT NULL REFERENCES "${schema}"."track2_rebalance_runs"(run_id) ON DELETE CASCADE,
  rebalance_date DATE NOT NULL,
  symbol TEXT NOT NULL,
  is_core BOOLEAN NOT NULL DEFAULT FALSE,
  is_selected_top15 BOOLEAN NOT NULL DEFAULT FALSE,
  avg_30d_quote_vol_usd NUMERIC(24,2) NULL,
  liquidity_rank INTEGER NULL,
  trend_score NUMERIC(10,6) NOT NULL DEFAULT 0,
  effective_vol NUMERIC(10,6) NULL,
  raw_target_weight NUMERIC(10,6) NOT NULL DEFAULT 0,
  buffered_target_weight NUMERIC(10,6) NOT NULL DEFAULT 0,
  risk_adjusted_target_weight NUMERIC(10,6) NOT NULL DEFAULT 0,
  pre_trade_weight NUMERIC(10,6) NOT NULL DEFAULT 0,
  post_trade_weight NUMERIC(10,6) NOT NULL DEFAULT 0,
  held_qty NUMERIC(24,8) NOT NULL DEFAULT 0,
  mark_price NUMERIC(24,8) NULL,
  health_status TEXT NOT NULL CHECK (health_status IN ('HEALTHY','FORCE_EXIT_TRADABLE','NON_TRADABLE_STRANDED')),
  delisting_flag BOOLEAN NOT NULL DEFAULT FALSE,
  action TEXT NOT NULL CHECK (action IN ('BUY','SELL','HOLD','EXIT','BLOCKED','STRANDED')),
  status_reason TEXT NULL,
  CONSTRAINT uq_track2_target_weight UNIQUE (run_id, symbol)
);
`;
}

describe('Track 2 Dashboard BFF Integration (Real Postgres)', () => {
  let app: INestApplication;
  let dataSource: DataSource;
  let allowAuth = true;
  let configuredMode = 'paper';

  const pgConfig = resolveTestPgConfig();
  const isolatedSchema = `bff_track2_s4_${process.pid}_${Date.now()}`;

  beforeAll(async () => {
    const adminDataSource = new DataSource({
      type: 'postgres',
      host: pgConfig.host,
      port: pgConfig.port,
      username: pgConfig.username,
      password: pgConfig.password,
      database: pgConfig.database,
    });
    await adminDataSource.initialize();
    try {
      await adminDataSource.query('CREATE EXTENSION IF NOT EXISTS pgcrypto;');
      await adminDataSource.query(`CREATE SCHEMA IF NOT EXISTS "${isolatedSchema}";`);
    } finally {
      await adminDataSource.destroy();
    }

    const mockBalances = [
      {
        asset: 'USDT',
        free: 5000,
        locked: 0,
        total: 5000,
        venue: 'SPOT',
        usdValue: 5000,
      },
    ];

    const moduleFixture: TestingModule = await Test.createTestingModule({
      imports: [
        TypeOrmModule.forRoot({
          type: 'postgres',
          host: pgConfig.host,
          port: pgConfig.port,
          username: pgConfig.username,
          password: pgConfig.password,
          database: pgConfig.database,
          schema: isolatedSchema,
          entities: [Track2RebalanceRunEntity, Track2TargetWeightEntity],
          synchronize: false,
        }),
        TypeOrmModule.forFeature([Track2RebalanceRunEntity, Track2TargetWeightEntity]),
      ],
      controllers: [DashboardController],
      providers: [
        DashboardService,
        Track2PortfolioRepository,
        {
          provide: ConfigService,
          useValue: {
            get: (key: string) => (key === 'TRACK2_DASHBOARD_MODE' ? configuredMode : undefined),
          },
        },
        {
          provide: BalancesService,
          useValue: {
            getBalances: jest.fn().mockResolvedValue(mockBalances),
          },
        },
        {
          provide: TradingService,
          useValue: {
            getPositions: jest.fn().mockResolvedValue([]),
            getActiveOrders: jest.fn().mockResolvedValue([]),
            isAutoTradingEnabled: jest.fn().mockReturnValue(false),
          },
        },
        {
          provide: EngineClientService,
          useValue: {
            checkHealth: jest.fn().mockResolvedValue({ status: 'up' }),
          },
        },
        {
          provide: EquitySampleRepository,
          useValue: {
            findLatest: jest.fn().mockResolvedValue({ timestamp: new Date() }),
            insertSample: jest.fn().mockResolvedValue(undefined),
            findSince: jest.fn().mockResolvedValue([]),
          },
        },
      ],
    })
      .overrideGuard(JwtAuthGuard)
      .useValue({
        canActivate: () => allowAuth,
      })
      .compile();

    app = moduleFixture.createNestApplication();
    app.useGlobalPipes(
      new ValidationPipe({
        whitelist: true,
        transform: true,
        forbidNonWhitelisted: true,
        transformOptions: { enableImplicitConversion: true },
      }),
    );
    app.setGlobalPrefix('api');
    await app.init();

    dataSource = moduleFixture.get(DataSource);
  });

  afterAll(async () => {
    if (dataSource?.isInitialized) {
      await dataSource.query(`DROP SCHEMA IF EXISTS "${isolatedSchema}" CASCADE;`);
    }
    if (app) {
      await app.close();
    }
  });

  beforeEach(async () => {
    allowAuth = true;
    configuredMode = 'paper';
    await dataSource.query(
      `DROP TABLE IF EXISTS "${isolatedSchema}"."track2_target_weights" CASCADE;`,
    );
    await dataSource.query(
      `DROP TABLE IF EXISTS "${isolatedSchema}"."track2_rebalance_runs" CASCADE;`,
    );
  });

  it('returns EMPTY when 044 tables do not exist yet in the active schema (42P01 compatibility)', async () => {
    const res = await request(app.getHttpServer()).get('/api/dashboard/track2').expect(200);

    expect(res.body).toEqual({
      status: 'EMPTY',
      executionMode: 'paper',
      data: null,
      errorCode: null,
      message: null,
    });
  });

  it('enforces JwtAuthGuard on GET /api/dashboard/track2', async () => {
    allowAuth = false;
    await request(app.getHttpServer()).get('/api/dashboard/track2').expect(403);
  });

  it('rejects invalid ?mode query parameters via ValidationPipe on both /track2 and /snapshot', async () => {
    await request(app.getHttpServer()).get('/api/dashboard/track2?mode=invalid').expect(400);
    await request(app.getHttpServer()).get('/api/dashboard/snapshot?mode=invalid').expect(400);
  });

  it('returns HTTP 503 on GET /api/dashboard/track2 and UNAVAILABLE inside /snapshot when config is invalid', async () => {
    configuredMode = 'invalid-env-mode';

    const track2Res = await request(app.getHttpServer()).get('/api/dashboard/track2').expect(503);
    expect(track2Res.body.status).toBe('UNAVAILABLE');
    expect(track2Res.body.errorCode).toBe('TRACK2_INVALID_MODE');
    expect(track2Res.body.message).not.toContain('invalid-env-mode');

    const snapshotRes = await request(app.getHttpServer())
      .get('/api/dashboard/snapshot')
      .expect(200);
    expect(snapshotRes.body.exposure.totalEquity).toBe(5000);
    expect(snapshotRes.body.track2.status).toBe('UNAVAILABLE');
    expect(snapshotRes.body.track2.errorCode).toBe('TRACK2_INVALID_MODE');
  });

  it('isolates paper vs live runs, preserves null realizedVol20d, separates Top-15 from true residuals, and averages 30d COMPLETED runs only', async () => {
    await dataSource.query(buildTrack2SchemaDdl(isolatedSchema));

    // 1) Old completed paper run outside 30-day window (excluded from waterfall average)
    await dataSource.query(`
      INSERT INTO "${isolatedSchema}"."track2_rebalance_runs" (
        run_id, rebalance_date, execution_mode, portfolio_key, status, config_hash,
        target_vol, realized_vol_20d, realized_vol_60d, equity_usd, free_cash_usd,
        peak_equity_usd, drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
        dd_halt_active, barrier_status, barrier_lag_seconds, observed_at, completed_at
      ) VALUES (
        '10000000-0000-4000-8000-000000000001', '2026-05-01', 'paper', 'track2-spot-paper-default',
        'COMPLETED', 'cfg-1', 0.200000, 0.150000, 0.160000, 90000, 9000, 90000, 0,
        0.900000, 0.000000, 0.100000, FALSE, 'COMPLETE', 5.000,
        '2026-05-01T00:00:05Z', '2026-05-01T00:01:00Z'
      );
    `);

    // 2) In-window FAILED paper run (excluded from 30d COMPLETED average)
    await dataSource.query(`
      INSERT INTO "${isolatedSchema}"."track2_rebalance_runs" (
        run_id, rebalance_date, execution_mode, portfolio_key, status, config_hash,
        target_vol, realized_vol_20d, realized_vol_60d, equity_usd, free_cash_usd,
        peak_equity_usd, drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
        dd_halt_active, barrier_status, barrier_lag_seconds, observed_at, completed_at
      ) VALUES (
        '10000000-0000-4000-8000-000000000002', '2026-06-20', 'paper', 'track2-spot-paper-default',
        'FAILED', 'cfg-1', 0.200000, NULL, NULL, 95000, 95000, 95000, 0,
        0.000000, 0.000000, 1.000000, FALSE, 'ERROR', 120.000,
        '2026-06-20T00:02:00Z', NULL
      );
    `);

    // 3) In-window COMPLETED paper run #1 (trend=0.50, cash=0.50)
    await dataSource.query(`
      INSERT INTO "${isolatedSchema}"."track2_rebalance_runs" (
        run_id, rebalance_date, execution_mode, portfolio_key, status, config_hash,
        target_vol, realized_vol_20d, realized_vol_60d, equity_usd, free_cash_usd,
        peak_equity_usd, drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
        dd_halt_active, barrier_status, barrier_lag_seconds, observed_at, completed_at
      ) VALUES (
        '10000000-0000-4000-8000-000000000003', '2026-06-25', 'paper', 'track2-spot-paper-default',
        'COMPLETED', 'cfg-1', 0.200000, NULL, NULL, 98000, 49000, 100000, -0.020000,
        0.500000, 0.000000, 0.500000, FALSE, 'COMPLETE', 8.000,
        '2026-06-25T00:00:08Z', '2026-06-25T00:01:00Z'
      );
    `);

    // 4) Latest COMPLETED paper run #2 (trend=0.70, cash=0.30, realized_vol_20d=NULL)
    await dataSource.query(`
      INSERT INTO "${isolatedSchema}"."track2_rebalance_runs" (
        run_id, rebalance_date, execution_mode, portfolio_key, status, config_hash,
        target_vol, realized_vol_20d, realized_vol_60d, equity_usd, free_cash_usd,
        peak_equity_usd, drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
        dd_halt_active, barrier_status, barrier_lag_seconds, eligible_count, selected_count,
        orders_submitted, orders_failed, observed_at, completed_at
      ) VALUES (
        '10000000-0000-4000-8000-000000000004', '2026-06-30', 'paper', 'track2-spot-paper-default',
        'COMPLETED', 'cfg-1', 0.200000, NULL, 0.195000, 100000, 30000, 105000, -0.047619,
        0.700000, 0.000000, 0.300000, FALSE, 'COMPLETE', 12.500, 25, 15, 3, 0,
        '2026-06-30T00:00:12.500Z', '2026-06-30T00:00:55Z'
      );
    `);

    // 5) Competing LIVE run on a later date (must NOT leak into paper mode)
    await dataSource.query(`
      INSERT INTO "${isolatedSchema}"."track2_rebalance_runs" (
        run_id, rebalance_date, execution_mode, portfolio_key, status, config_hash,
        target_vol, realized_vol_20d, realized_vol_60d, equity_usd, free_cash_usd,
        peak_equity_usd, drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
        dd_halt_active, barrier_status, barrier_lag_seconds, observed_at, completed_at
      ) VALUES (
        '10000000-0000-4000-8000-000000000099', '2026-07-01', 'live', 'track2-spot-live-default',
        'COMPLETED', 'cfg-live', 0.350000, 0.310000, 0.290000, 2000, 400, 2000, 0,
        0.800000, 0.000000, 0.200000, TRUE, 'COMPLETE', 9.000,
        '2026-07-01T00:00:09Z', '2026-07-01T00:00:40Z'
      );
    `);

    // Insert weights including Top-15, an unheld rank-16 universe symbol, and a delisting forced exit
    await dataSource.query(`
      INSERT INTO "${isolatedSchema}"."track2_target_weights" (
        run_id, rebalance_date, symbol, is_core, is_selected_top15, avg_30d_quote_vol_usd,
        liquidity_rank, trend_score, effective_vol, raw_target_weight, buffered_target_weight,
        risk_adjusted_target_weight, pre_trade_weight, post_trade_weight, held_qty, mark_price,
        health_status, delisting_flag, action, status_reason
      ) VALUES
        ('10000000-0000-4000-8000-000000000004', '2026-06-30', 'OLDUSDT', FALSE, FALSE, NULL,
         NULL, 0.0, NULL, 0.0, 0.0, 0.0, 0.02, 0.0, 0.0, 1.5,
         'FORCE_EXIT_TRADABLE', TRUE, 'EXIT', 'Monitoring tag delisting exit'),
        ('10000000-0000-4000-8000-000000000004', '2026-06-30', 'IDLE16USDT', FALSE, FALSE, 50000000.00,
         16, 0.10, 0.55, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 2.0,
         'HEALTHY', FALSE, 'HOLD', NULL),
        ('10000000-0000-4000-8000-000000000004', '2026-06-30', 'ETHUSDT', TRUE, TRUE, 1800000000.00,
         2, 0.65, 0.48, 0.25, 0.25, 0.25, 0.22, 0.25, 7.5, 3333.33,
         'HEALTHY', FALSE, 'BUY', NULL),
        ('10000000-0000-4000-8000-000000000004', '2026-06-30', 'BTCUSDT', TRUE, TRUE, 3200000000.00,
         1, 0.90, 0.40, 0.35, 0.35, 0.35, 0.35, 0.35, 0.5, 70000.00,
         'HEALTHY', FALSE, 'HOLD', NULL);
    `);

    const paperRes = await request(app.getHttpServer())
      .get('/api/dashboard/track2?mode=paper')
      .expect(200);

    expect(paperRes.body.status).toBe('OK');
    expect(paperRes.body.executionMode).toBe('paper');
    expect(paperRes.body.data.runId).toBe('10000000-0000-4000-8000-000000000004');
    expect(paperRes.body.data.targetVol).toBe(0.2);
    expect(paperRes.body.data.targetVolLabel).toBe('tv20');
    expect(paperRes.body.data.realizedVol20d).toBeNull();
    expect(paperRes.body.data.realizedVol60d).toBeCloseTo(0.195, 6);
    expect(paperRes.body.data.waterfall).toEqual({
      windowDays: 30,
      sampleCount: 2,
      avgTrendPct: 60,
      avgCarryPct: 0,
      avgCashPct: 40,
      latestTrendPct: 70,
      latestCarryPct: 0,
      latestCashPct: 30,
    });
    expect(paperRes.body.data.top15Weights.map((w: { symbol: string }) => w.symbol)).toEqual([
      'BTCUSDT',
      'ETHUSDT',
    ]);
    // IDLE16USDT is unheld & healthy so it must NOT clutter residualWeights (while remaining in weights)
    expect(paperRes.body.data.residualWeights.map((w: { symbol: string }) => w.symbol)).toEqual([
      'OLDUSDT',
    ]);
    expect(paperRes.body.data.weights.map((w: { symbol: string }) => w.symbol)).toEqual([
      'BTCUSDT',
      'ETHUSDT',
      'IDLE16USDT',
      'OLDUSDT',
    ]);
    expect(paperRes.body.data.residualWeights[0].delistingFlag).toBe(true);

    // Live mode returns live run cleanly without paper contamination
    const liveRes = await request(app.getHttpServer())
      .get('/api/dashboard/track2?mode=live')
      .expect(200);

    expect(liveRes.body.status).toBe('OK');
    expect(liveRes.body.executionMode).toBe('live');
    expect(liveRes.body.data.runId).toBe('10000000-0000-4000-8000-000000000099');
    expect(liveRes.body.data.targetVolLabel).toBe('tv35');
    expect(liveRes.body.data.ddHaltActive).toBe(true);

    // Snapshot endpoint embeds track2 envelope non-breakingly
    const snapshotRes = await request(app.getHttpServer())
      .get('/api/dashboard/snapshot')
      .expect(200);

    expect(snapshotRes.body.exposure.totalEquity).toBe(5000);
    expect(snapshotRes.body.track2.status).toBe('OK');
    expect(snapshotRes.body.track2.data.runId).toBe('10000000-0000-4000-8000-000000000004');
  });
});
