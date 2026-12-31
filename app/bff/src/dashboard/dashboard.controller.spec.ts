import { Test } from '@nestjs/testing';
import { ServiceUnavailableException } from '@nestjs/common';
import { GUARDS_METADATA } from '@nestjs/common/constants';
import { DashboardController } from './dashboard.controller';
import { DashboardService } from './dashboard.service';
import { JwtAuthGuard } from '../auth/guards/jwt-auth.guard';
import type { DashboardSnapshotDto } from './dto/dashboard.dto';
import type { Track2DashboardEnvelopeDto } from './dto/track2-dashboard.dto';

describe('DashboardController', () => {
  it('is protected by JwtAuthGuard and does not mark routes as public', () => {
    const guards = Reflect.getMetadata(GUARDS_METADATA, DashboardController) as unknown[];
    expect(guards).toEqual(expect.arrayContaining([JwtAuthGuard]));
    expect(Reflect.getMetadata('isPublic', DashboardController)).toBeUndefined();
    expect(
      Reflect.getMetadata('isPublic', DashboardController.prototype.getSnapshot),
    ).toBeUndefined();
    expect(
      Reflect.getMetadata('isPublic', DashboardController.prototype.getTrack2),
    ).toBeUndefined();
  });

  it('returns dashboard snapshot including track2 from DashboardService', async () => {
    const track2: Track2DashboardEnvelopeDto = {
      status: 'EMPTY',
      executionMode: 'paper',
      data: null,
      errorCode: null,
      message: null,
    };

    const snapshot: DashboardSnapshotDto = {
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
        lastChecked: new Date().toISOString(),
      },
      pipelineHealth: {
        symbols: [],
        lastDecision: null,
        averageLagMs: 0,
        status: 'HEALTHY',
      },
      equityCurve: [],
      balances: [],
      positions: [],
      recentOrders: [],
      kpis: {
        winRate: null,
        profitFactor: null,
        sharpeRatio: null,
        maxDrawdown: null,
        tradeCount: 0,
        tradingDays: 0,
        totalPnL: 0,
        dailyPnL: 0,
      },
      exposure: {
        totalNotional: 0,
        spotNotional: 0,
        futuresNotional: 0,
        unrealizedPnl: 0,
        realizedPnlToday: 0,
        totalEquity: 0,
        availableMargin: 0,
        marginUsagePercent: 0,
        positionCount: 0,
        spotPositionCount: 0,
        futuresPositionCount: 0,
      },
      engineStatus: {
        state: 'ACTIVE',
        autoTrading: false,
        lastDecisionAt: null,
        lastDecisionReason: null,
      },
      track2,
      updatedAt: new Date().toISOString(),
    };

    const dashboardService = {
      getSnapshot: jest.fn().mockResolvedValue(snapshot),
      getTrack2Summary: jest.fn().mockResolvedValue(track2),
    };

    const moduleRef = await Test.createTestingModule({
      controllers: [DashboardController],
      providers: [{ provide: DashboardService, useValue: dashboardService }],
    }).compile();

    const controller = moduleRef.get(DashboardController);

    await expect(controller.getSnapshot()).resolves.toEqual(snapshot);
    expect(dashboardService.getSnapshot).toHaveBeenCalledTimes(1);
    expect(dashboardService.getSnapshot).toHaveBeenCalledWith(undefined);

    await expect(controller.getSnapshot({ mode: 'live' })).resolves.toEqual(snapshot);
    expect(dashboardService.getSnapshot).toHaveBeenCalledWith('live');
  });

  it('returns Track 2 summary for GET /api/dashboard/track2 with optional mode', async () => {
    const envelope: Track2DashboardEnvelopeDto = {
      status: 'EMPTY',
      executionMode: 'live',
      data: null,
      errorCode: null,
      message: null,
    };
    const dashboardService = {
      getSnapshot: jest.fn(),
      getTrack2Summary: jest.fn().mockResolvedValue(envelope),
    };

    const moduleRef = await Test.createTestingModule({
      controllers: [DashboardController],
      providers: [{ provide: DashboardService, useValue: dashboardService }],
    }).compile();

    const controller = moduleRef.get(DashboardController);

    await expect(controller.getTrack2({ mode: 'live' })).resolves.toEqual(envelope);
    expect(dashboardService.getTrack2Summary).toHaveBeenCalledWith('live');
  });

  it('throws 503 ServiceUnavailableException on GET /api/dashboard/track2 when UNAVAILABLE', async () => {
    const unavailable: Track2DashboardEnvelopeDto = {
      status: 'UNAVAILABLE',
      executionMode: 'paper',
      data: null,
      errorCode: '08006',
      message: 'Database connection lost',
    };
    const dashboardService = {
      getSnapshot: jest.fn(),
      getTrack2Summary: jest.fn().mockResolvedValue(unavailable),
    };

    const moduleRef = await Test.createTestingModule({
      controllers: [DashboardController],
      providers: [{ provide: DashboardService, useValue: dashboardService }],
    }).compile();

    const controller = moduleRef.get(DashboardController);

    await expect(controller.getTrack2({})).rejects.toThrow(ServiceUnavailableException);
  });
});
