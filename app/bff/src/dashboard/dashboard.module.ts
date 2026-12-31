import { Module } from '@nestjs/common';
import { ConfigModule } from '@nestjs/config';
import { TypeOrmModule } from '@nestjs/typeorm';
import { DashboardController } from './dashboard.controller';
import { DashboardService } from './dashboard.service';
import { BalancesModule } from '../balances/balances.module';
import { TradingModule } from '../trading/trading.module';
import { EngineClientModule } from '../engine-client/engine-client.module';
import { EquitySampleEntity } from './entities/equity-sample.entity';
import { EquitySampleRepository } from './repositories/equity-sample.repository';
import { Track2RebalanceRunEntity } from './entities/track2-rebalance-run.entity';
import { Track2TargetWeightEntity } from './entities/track2-target-weight.entity';
import { Track2PortfolioRepository } from './repositories/track2-portfolio.repository';

@Module({
  imports: [
    ConfigModule,
    BalancesModule,
    TradingModule,
    EngineClientModule,
    TypeOrmModule.forFeature([
      EquitySampleEntity,
      Track2RebalanceRunEntity,
      Track2TargetWeightEntity,
    ]),
  ],
  controllers: [DashboardController],
  providers: [DashboardService, EquitySampleRepository, Track2PortfolioRepository],
  exports: [DashboardService],
})
export class DashboardModule {}
