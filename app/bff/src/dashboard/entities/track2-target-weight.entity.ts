import { Entity, Column, PrimaryGeneratedColumn, Index } from 'typeorm';
import type { Track2SymbolHealthStatus, Track2WeightAction } from '../dto/track2-dashboard.dto';

@Entity('track2_target_weights')
@Index(['runId', 'symbol'], { unique: true })
export class Track2TargetWeightEntity {
  @PrimaryGeneratedColumn('uuid', { name: 'weight_id' })
  weightId!: string;

  @Column({ name: 'run_id', type: 'uuid' })
  runId!: string;

  @Column({ name: 'rebalance_date', type: 'date' })
  rebalanceDate!: string;

  @Column({ name: 'symbol', type: 'text' })
  symbol!: string;

  @Column({ name: 'is_core', type: 'boolean', default: false })
  isCore!: boolean;

  @Column({ name: 'is_selected_top15', type: 'boolean', default: false })
  isSelectedTop15!: boolean;

  @Column('numeric', { name: 'avg_30d_quote_vol_usd', precision: 24, scale: 2, nullable: true })
  avg30dQuoteVolUsd!: string | null;

  @Column({ name: 'liquidity_rank', type: 'integer', nullable: true })
  liquidityRank!: number | null;

  @Column('numeric', { name: 'trend_score', precision: 10, scale: 6, default: '0' })
  trendScore!: string;

  @Column('numeric', { name: 'effective_vol', precision: 10, scale: 6, nullable: true })
  effectiveVol!: string | null;

  @Column('numeric', { name: 'raw_target_weight', precision: 10, scale: 6, default: '0' })
  rawTargetWeight!: string;

  @Column('numeric', { name: 'buffered_target_weight', precision: 10, scale: 6, default: '0' })
  bufferedTargetWeight!: string;

  @Column('numeric', {
    name: 'risk_adjusted_target_weight',
    precision: 10,
    scale: 6,
    default: '0',
  })
  riskAdjustedTargetWeight!: string;

  @Column('numeric', { name: 'pre_trade_weight', precision: 10, scale: 6, default: '0' })
  preTradeWeight!: string;

  @Column('numeric', { name: 'post_trade_weight', precision: 10, scale: 6, default: '0' })
  postTradeWeight!: string;

  @Column('numeric', { name: 'held_qty', precision: 24, scale: 8, default: '0' })
  heldQty!: string;

  @Column('numeric', { name: 'mark_price', precision: 24, scale: 8, nullable: true })
  markPrice!: string | null;

  @Column({ name: 'health_status', type: 'text' })
  healthStatus!: Track2SymbolHealthStatus;

  @Column({ name: 'delisting_flag', type: 'boolean', default: false })
  delistingFlag!: boolean;

  @Column({ name: 'action', type: 'text' })
  action!: Track2WeightAction;

  @Column({ name: 'status_reason', type: 'text', nullable: true })
  statusReason!: string | null;
}
