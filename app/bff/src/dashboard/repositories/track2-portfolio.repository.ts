import { Injectable } from '@nestjs/common';
import { InjectRepository } from '@nestjs/typeorm';
import { Repository } from 'typeorm';
import { Track2RebalanceRunEntity } from '../entities/track2-rebalance-run.entity';
import { Track2TargetWeightEntity } from '../entities/track2-target-weight.entity';
import type { Track2ExecutionMode } from '../dto/track2-dashboard.dto';

const WATERFALL_WINDOW_DAYS = 30;

export interface Track2WaterfallAggregate {
  windowDays: number;
  sampleCount: number;
  avgTrendGrossWeight: string | null;
  avgCarryWeight: string | null;
  avgCashWeight: string | null;
}

export interface Track2SnapshotBundle {
  run: Track2RebalanceRunEntity;
  weights: Track2TargetWeightEntity[];
  waterfall: Track2WaterfallAggregate;
}

interface Track2WaterfallRawRow {
  sampleCount?: string | number | null;
  avgTrendGrossWeight?: string | null;
  avgCarryWeight?: string | null;
  avgCashWeight?: string | null;
}

function normalizeIsoDate(value: string | Date): string {
  if (value instanceof Date) {
    return value.toISOString().slice(0, 10);
  }
  const trimmed = String(value).trim();
  const match = /^(\d{4}-\d{2}-\d{2})/.exec(trimmed);
  if (!match) {
    throw new Error(`Invalid rebalance_date value: ${trimmed}`);
  }
  return match[1];
}

function subtractCalendarDays(isoDate: string, days: number): string {
  const [yearStr, monthStr, dayStr] = isoDate.split('-');
  const utc = Date.UTC(Number(yearStr), Number(monthStr) - 1, Number(dayStr) - days);
  return new Date(utc).toISOString().slice(0, 10);
}

@Injectable()
export class Track2PortfolioRepository {
  constructor(
    @InjectRepository(Track2RebalanceRunEntity)
    private readonly runRepository: Repository<Track2RebalanceRunEntity>,
    @InjectRepository(Track2TargetWeightEntity)
    private readonly weightRepository: Repository<Track2TargetWeightEntity>,
  ) {}

  async findLatestWithWeights(
    executionMode: Track2ExecutionMode,
  ): Promise<Track2SnapshotBundle | null> {
    const latestRun = await this.runRepository
      .createQueryBuilder('run')
      .where('run.executionMode = :executionMode', { executionMode })
      .orderBy('run.rebalanceDate', 'DESC')
      .addOrderBy('run.createdAt', 'DESC')
      .limit(1)
      .getOne();

    if (!latestRun) {
      return null;
    }

    const anchorDate = normalizeIsoDate(latestRun.rebalanceDate);
    const windowStart = subtractCalendarDays(anchorDate, WATERFALL_WINDOW_DAYS - 1);

    const [weights, rawWaterfall] = await Promise.all([
      this.weightRepository
        .createQueryBuilder('weight')
        .where('weight.runId = :runId', { runId: latestRun.runId })
        .orderBy('weight.isSelectedTop15', 'DESC')
        .addOrderBy('weight.liquidityRank', 'ASC', 'NULLS LAST')
        .addOrderBy('weight.symbol', 'ASC')
        .getMany(),
      this.runRepository
        .createQueryBuilder('run')
        .select('COUNT(*)', 'sampleCount')
        .addSelect('AVG(run.trendGrossWeight)', 'avgTrendGrossWeight')
        .addSelect('AVG(run.carryWeight)', 'avgCarryWeight')
        .addSelect('AVG(run.cashWeight)', 'avgCashWeight')
        .where('run.executionMode = :executionMode', { executionMode })
        .andWhere('run.portfolioKey = :portfolioKey', { portfolioKey: latestRun.portfolioKey })
        .andWhere('run.status = :status', { status: 'COMPLETED' })
        .andWhere('run.rebalanceDate >= :windowStart', { windowStart })
        .andWhere('run.rebalanceDate <= :windowEnd', { windowEnd: anchorDate })
        .getRawOne<Track2WaterfallRawRow>(),
    ]);

    const parsedSampleCount = rawWaterfall?.sampleCount ? Number(rawWaterfall.sampleCount) : 0;

    return {
      run: latestRun,
      weights,
      waterfall: {
        windowDays: WATERFALL_WINDOW_DAYS,
        sampleCount: Number.isFinite(parsedSampleCount) ? parsedSampleCount : 0,
        avgTrendGrossWeight: rawWaterfall?.avgTrendGrossWeight ?? null,
        avgCarryWeight: rawWaterfall?.avgCarryWeight ?? null,
        avgCashWeight: rawWaterfall?.avgCashWeight ?? null,
      },
    };
  }
}
