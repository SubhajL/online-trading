import { Entity, Column, PrimaryGeneratedColumn, Index } from 'typeorm';
import type {
  Track2BarrierStatus,
  Track2ExecutionMode,
  Track2RunStatus,
} from '../dto/track2-dashboard.dto';

@Entity('track2_rebalance_runs')
@Index(['rebalanceDate', 'executionMode', 'portfolioKey'], { unique: true })
export class Track2RebalanceRunEntity {
  @PrimaryGeneratedColumn('uuid', { name: 'run_id' })
  runId!: string;

  @Column({ name: 'rebalance_date', type: 'date' })
  rebalanceDate!: string;

  @Column({ name: 'execution_mode', type: 'text' })
  executionMode!: Track2ExecutionMode;

  @Column({ name: 'portfolio_key', type: 'text' })
  portfolioKey!: string;

  @Column({ name: 'status', type: 'text' })
  status!: Track2RunStatus;

  @Column({ name: 'config_hash', type: 'text' })
  configHash!: string;

  @Column('numeric', { name: 'target_vol', precision: 8, scale: 6 })
  targetVol!: string;

  @Column('numeric', { name: 'realized_vol_20d', precision: 10, scale: 6, nullable: true })
  realizedVol20d!: string | null;

  @Column('numeric', { name: 'realized_vol_60d', precision: 10, scale: 6, nullable: true })
  realizedVol60d!: string | null;

  @Column('numeric', { name: 'equity_usd', precision: 24, scale: 8 })
  equityUsd!: string;

  @Column('numeric', { name: 'free_cash_usd', precision: 24, scale: 8 })
  freeCashUsd!: string;

  @Column('numeric', { name: 'peak_equity_usd', precision: 24, scale: 8 })
  peakEquityUsd!: string;

  @Column('numeric', { name: 'drawdown_pct', precision: 10, scale: 6 })
  drawdownPct!: string;

  @Column('numeric', { name: 'trend_gross_weight', precision: 10, scale: 6 })
  trendGrossWeight!: string;

  @Column('numeric', { name: 'carry_weight', precision: 10, scale: 6, default: '0' })
  carryWeight!: string;

  @Column('numeric', { name: 'cash_weight', precision: 10, scale: 6 })
  cashWeight!: string;

  @Column({ name: 'dd_halt_active', type: 'boolean', default: false })
  ddHaltActive!: boolean;

  @Column({ name: 'barrier_status', type: 'text' })
  barrierStatus!: Track2BarrierStatus;

  @Column('numeric', { name: 'barrier_lag_seconds', precision: 12, scale: 3, default: '0' })
  barrierLagSeconds!: string;

  @Column({ name: 'missing_symbols', type: 'jsonb', default: () => "'[]'::jsonb" })
  missingSymbols!: string[];

  @Column({ name: 'stranded_symbols', type: 'jsonb', default: () => "'[]'::jsonb" })
  strandedSymbols!: string[];

  @Column({ name: 'eligible_count', type: 'integer', default: 0 })
  eligibleCount!: number;

  @Column({ name: 'selected_count', type: 'integer', default: 0 })
  selectedCount!: number;

  @Column({ name: 'orders_submitted', type: 'integer', default: 0 })
  ordersSubmitted!: number;

  @Column({ name: 'orders_failed', type: 'integer', default: 0 })
  ordersFailed!: number;

  @Column({ name: 'observed_at', type: 'timestamptz' })
  observedAt!: Date;

  @Column({ name: 'completed_at', type: 'timestamptz', nullable: true })
  completedAt!: Date | null;

  @Column({ name: 'created_at', type: 'timestamptz' })
  createdAt!: Date;

  @Column({ name: 'updated_at', type: 'timestamptz' })
  updatedAt!: Date;
}
