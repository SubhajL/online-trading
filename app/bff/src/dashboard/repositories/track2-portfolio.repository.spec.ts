import { Test } from '@nestjs/testing';
import { getRepositoryToken } from '@nestjs/typeorm';
import { Track2PortfolioRepository } from './track2-portfolio.repository';
import { Track2RebalanceRunEntity } from '../entities/track2-rebalance-run.entity';
import { Track2TargetWeightEntity } from '../entities/track2-target-weight.entity';

interface MockQueryBuilder {
  select: jest.Mock;
  addSelect: jest.Mock;
  where: jest.Mock;
  andWhere: jest.Mock;
  orderBy: jest.Mock;
  addOrderBy: jest.Mock;
  limit: jest.Mock;
  getOne: jest.Mock;
  getMany: jest.Mock;
  getRawOne: jest.Mock;
}

function createMockQueryBuilder(): MockQueryBuilder {
  const qb: MockQueryBuilder = {
    select: jest.fn(),
    addSelect: jest.fn(),
    where: jest.fn(),
    andWhere: jest.fn(),
    orderBy: jest.fn(),
    addOrderBy: jest.fn(),
    limit: jest.fn(),
    getOne: jest.fn(),
    getMany: jest.fn(),
    getRawOne: jest.fn(),
  };
  qb.select.mockReturnValue(qb);
  qb.addSelect.mockReturnValue(qb);
  qb.where.mockReturnValue(qb);
  qb.andWhere.mockReturnValue(qb);
  qb.orderBy.mockReturnValue(qb);
  qb.addOrderBy.mockReturnValue(qb);
  qb.limit.mockReturnValue(qb);
  return qb;
}

describe('Track2PortfolioRepository', () => {
  let repository: Track2PortfolioRepository;
  let runRepoMock: { createQueryBuilder: jest.Mock };
  let weightRepoMock: { createQueryBuilder: jest.Mock };

  beforeEach(async () => {
    runRepoMock = { createQueryBuilder: jest.fn() };
    weightRepoMock = { createQueryBuilder: jest.fn() };

    const moduleRef = await Test.createTestingModule({
      providers: [
        Track2PortfolioRepository,
        { provide: getRepositoryToken(Track2RebalanceRunEntity), useValue: runRepoMock },
        { provide: getRepositoryToken(Track2TargetWeightEntity), useValue: weightRepoMock },
      ],
    }).compile();

    repository = moduleRef.get(Track2PortfolioRepository);
  });

  it('returns null when no runs exist for the requested execution mode', async () => {
    const latestQb = createMockQueryBuilder();
    latestQb.getOne.mockResolvedValue(null);
    runRepoMock.createQueryBuilder.mockReturnValueOnce(latestQb);

    const result = await repository.findLatestWithWeights('paper');

    expect(result).toBeNull();
    expect(latestQb.where).toHaveBeenCalledWith('run.executionMode = :executionMode', {
      executionMode: 'paper',
    });
    expect(latestQb.orderBy).toHaveBeenCalledWith('run.rebalanceDate', 'DESC');
    expect(latestQb.addOrderBy).toHaveBeenCalledWith('run.createdAt', 'DESC');
    expect(latestQb.limit).toHaveBeenCalledWith(1);
    expect(weightRepoMock.createQueryBuilder).not.toHaveBeenCalled();
  });

  it('scopes run, child weights by run_id, and 30d completed-run waterfall to executionMode', async () => {
    const latestRun: Partial<Track2RebalanceRunEntity> = {
      runId: '11111111-1111-4111-8111-111111111111',
      rebalanceDate: '2026-06-30',
      executionMode: 'paper',
      portfolioKey: 'track2-spot-paper-default',
      status: 'COMPLETED',
      targetVol: '0.200000',
    };
    const weights: Partial<Track2TargetWeightEntity>[] = [
      {
        weightId: '22222222-2222-4222-8222-222222222221',
        runId: latestRun.runId,
        symbol: 'BTCUSDT',
        isSelectedTop15: true,
        liquidityRank: 1,
      },
      {
        weightId: '22222222-2222-4222-8222-222222222222',
        runId: latestRun.runId,
        symbol: 'OLDUSDT',
        isSelectedTop15: false,
        liquidityRank: null,
      },
    ];

    const latestQb = createMockQueryBuilder();
    latestQb.getOne.mockResolvedValue(latestRun);

    const waterfallQb = createMockQueryBuilder();
    waterfallQb.getRawOne.mockResolvedValue({
      sampleCount: '14',
      avgTrendGrossWeight: '0.625000',
      avgCarryWeight: '0.000000',
      avgCashWeight: '0.375000',
    });

    const weightQb = createMockQueryBuilder();
    weightQb.getMany.mockResolvedValue(weights);

    runRepoMock.createQueryBuilder.mockReturnValueOnce(latestQb).mockReturnValueOnce(waterfallQb);
    weightRepoMock.createQueryBuilder.mockReturnValueOnce(weightQb);

    const bundle = await repository.findLatestWithWeights('paper');

    expect(bundle).not.toBeNull();
    expect(bundle!.run.runId).toBe(latestRun.runId);
    expect(bundle!.weights).toEqual(weights);
    expect(bundle!.waterfall).toEqual({
      windowDays: 30,
      sampleCount: 14,
      avgTrendGrossWeight: '0.625000',
      avgCarryWeight: '0.000000',
      avgCashWeight: '0.375000',
    });

    // Verify child weights loaded strictly by run_id with Top-15 first then liquidity_rank ASC NULLS LAST
    expect(weightQb.where).toHaveBeenCalledWith('weight.runId = :runId', {
      runId: latestRun.runId,
    });
    expect(weightQb.orderBy).toHaveBeenCalledWith('weight.isSelectedTop15', 'DESC');
    expect(weightQb.addOrderBy).toHaveBeenCalledWith('weight.liquidityRank', 'ASC', 'NULLS LAST');
    expect(weightQb.addOrderBy).toHaveBeenCalledWith('weight.symbol', 'ASC');

    // Verify 30-calendar-day waterfall window anchored to 2026-06-30 over COMPLETED runs only
    expect(waterfallQb.where).toHaveBeenCalledWith('run.executionMode = :executionMode', {
      executionMode: 'paper',
    });
    expect(waterfallQb.andWhere).toHaveBeenCalledWith('run.portfolioKey = :portfolioKey', {
      portfolioKey: 'track2-spot-paper-default',
    });
    expect(waterfallQb.andWhere).toHaveBeenCalledWith('run.status = :status', {
      status: 'COMPLETED',
    });
    expect(waterfallQb.andWhere).toHaveBeenCalledWith('run.rebalanceDate >= :windowStart', {
      windowStart: '2026-06-01',
    });
    expect(waterfallQb.andWhere).toHaveBeenCalledWith('run.rebalanceDate <= :windowEnd', {
      windowEnd: '2026-06-30',
    });
  });

  it('handles zero completed runs in the 30-day window without returning NaN', async () => {
    const latestRun: Partial<Track2RebalanceRunEntity> = {
      runId: '11111111-1111-4111-8111-111111111112',
      rebalanceDate: '2026-03-01',
      executionMode: 'live',
      portfolioKey: 'track2-spot-live-default',
      status: 'STALE_FAIL_CLOSED',
    };

    const latestQb = createMockQueryBuilder();
    latestQb.getOne.mockResolvedValue(latestRun);

    const waterfallQb = createMockQueryBuilder();
    waterfallQb.getRawOne.mockResolvedValue({
      sampleCount: '0',
      avgTrendGrossWeight: null,
      avgCarryWeight: null,
      avgCashWeight: null,
    });

    const weightQb = createMockQueryBuilder();
    weightQb.getMany.mockResolvedValue([]);

    runRepoMock.createQueryBuilder.mockReturnValueOnce(latestQb).mockReturnValueOnce(waterfallQb);
    weightRepoMock.createQueryBuilder.mockReturnValueOnce(weightQb);

    const bundle = await repository.findLatestWithWeights('live');

    expect(bundle).not.toBeNull();
    expect(bundle!.waterfall).toEqual({
      windowDays: 30,
      sampleCount: 0,
      avgTrendGrossWeight: null,
      avgCarryWeight: null,
      avgCashWeight: null,
    });
    expect(waterfallQb.andWhere).toHaveBeenCalledWith('run.rebalanceDate >= :windowStart', {
      windowStart: '2026-01-31',
    });
  });
});
