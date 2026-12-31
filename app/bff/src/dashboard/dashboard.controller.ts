import {
  Controller,
  Get,
  Query,
  UseGuards,
  Logger,
  ServiceUnavailableException,
} from '@nestjs/common';
import { DashboardService } from './dashboard.service';
import { JwtAuthGuard } from '../auth/guards/jwt-auth.guard';
import { DashboardSnapshotDto } from './dto/dashboard.dto';
import { Track2DashboardEnvelopeDto, Track2QueryDto } from './dto/track2-dashboard.dto';

@UseGuards(JwtAuthGuard)
@Controller('dashboard')
export class DashboardController {
  private readonly logger = new Logger(DashboardController.name);

  constructor(private readonly dashboardService: DashboardService) {}

  @Get('snapshot')
  async getSnapshot(@Query() query?: Track2QueryDto): Promise<DashboardSnapshotDto> {
    this.logger.debug('Fetching dashboard snapshot');
    return this.dashboardService.getSnapshot(query?.mode);
  }

  @Get('track2')
  async getTrack2(@Query() query?: Track2QueryDto): Promise<Track2DashboardEnvelopeDto> {
    this.logger.debug(`Fetching Track 2 dashboard summary (mode=${query?.mode ?? 'default'})`);
    const envelope = await this.dashboardService.getTrack2Summary(query?.mode);
    if (envelope.status === 'UNAVAILABLE') {
      throw new ServiceUnavailableException(envelope);
    }
    return envelope;
  }
}
