'use client'

import type { Position, Balance } from '@/types'
import type {
  GuardStatusResponse,
  ExposureSummary,
  TradingKPIs as TradingKPIsType,
  EquityPoint,
  PipelineHealthResponse,
  EngineStatus,
  EmergencyCloseScope,
  EmergencyCloseResult,
  Track2DashboardEnvelope,
} from '@/types/dashboard'
import { GuardStatusPanel } from './GuardStatusPanel'
import { ExposurePanel } from './ExposurePanel'
import { TradingKPIs } from './TradingKPIs'
import { EquityCurve } from './EquityCurve'
import { PipelineHealth } from './PipelineHealth'
import { AutoTradingStatus } from './AutoTradingStatus'
import { EmergencyControls } from './EmergencyControls'
import { Track2AllocationPanel } from './Track2AllocationPanel'
import { PositionsList } from '../trading/PositionsList'
import { AccountBalance } from '../trading/AccountBalance'
import { TwoToneCard } from '../common/TwoToneCard'
import { IntegrationPill } from '../common/IntegrationPill'
import { BusBar } from '../common/BusBar'
import { StatusPill } from '../common/StatusPill'
import { MaterialIcon } from '../common/MaterialIcon'
import { isUiRevampEnabled } from '@/config/ui-flags'

type MonitoringDashboardProps = {
  guardStatus: GuardStatusResponse | null
  guardStatusLoading?: boolean
  guardStatusError?: string
  exposure: ExposureSummary | null
  exposureLoading?: boolean
  exposureError?: string
  kpis: TradingKPIsType | null
  kpisLoading?: boolean
  kpisError?: string
  equityCurve: EquityPoint[]
  equityCurveLoading?: boolean
  equityCurveError?: string
  pipelineHealth: PipelineHealthResponse | null
  pipelineHealthLoading?: boolean
  pipelineHealthError?: string
  engineStatus: EngineStatus | null
  engineStatusLoading?: boolean
  engineStatusError?: string
  track2?: Track2DashboardEnvelope | null
  track2Loading?: boolean
  track2Error?: string
  activeSignals?: number
  onToggleAutoTrading?: (enabled: boolean) => void
  onEmergencyClose: (
    scope: EmergencyCloseScope,
    stopEngine: boolean,
    idempotencyKey: string,
  ) => Promise<EmergencyCloseResult>
  positions: Position[]
  positionsLoading?: boolean
  balances: Balance[]
  balancesLoading?: boolean
  className?: string
}

function SectionLabel({ children }: { children: React.ReactNode }) {
  return (
    <h3 className="text-xs font-semibold text-muted-foreground uppercase tracking-wider mb-4 pl-1">
      {children}
    </h3>
  )
}

function LegacyScopeNote({ testId, children }: { testId: string; children: React.ReactNode }) {
  return (
    <p
      className="flex items-start gap-1.5 rounded-lg border border-slate-200 bg-slate-50 px-2.5 py-1.5 text-xs text-slate-700 dark:border-slate-700 dark:bg-slate-800/70 dark:text-slate-300"
      data-testid={testId}
    >
      <MaterialIcon name="info" size="sm" className="shrink-0 text-slate-500 dark:text-slate-400" />
      <span>{children}</span>
    </p>
  )
}

export function MonitoringDashboard({
  guardStatus,
  guardStatusLoading,
  guardStatusError,
  exposure,
  exposureLoading,
  exposureError,
  kpis,
  kpisLoading,
  kpisError,
  equityCurve,
  equityCurveLoading,
  equityCurveError,
  pipelineHealth,
  pipelineHealthLoading,
  pipelineHealthError,
  engineStatus,
  engineStatusLoading,
  engineStatusError,
  track2 = null,
  track2Loading,
  track2Error,
  activeSignals,
  onToggleAutoTrading,
  onEmergencyClose,
  positions,
  positionsLoading,
  balances,
  balancesLoading,
  className = '',
}: MonitoringDashboardProps) {
  const revamp = isUiRevampEnabled()
  const busActiveCount = guardStatus
    ? Object.values(guardStatus.guards).filter(guard => guard.status === 'OK').length
    : 0

  if (revamp) {
    return (
      <div className={`flex flex-col gap-6 ${className}`} data-testid="monitoring-dashboard">
        <TwoToneCard
          title="Track 2 — Daily Trend Allocation"
          icon={<MaterialIcon name="trending_up" size="md" className="text-primary" />}
          footer={<IntegrationPill transport="REST" endpoint="/dashboard/snapshot" />}
        >
          <Track2AllocationPanel envelope={track2} loading={track2Loading} error={track2Error} />
        </TwoToneCard>

        <div className="grid grid-cols-1 gap-6 md:grid-cols-12">
          <div className="md:col-span-3">
            <TwoToneCard
              title="Safety & Guards (Legacy)"
              icon={<MaterialIcon name="shield" size="md" className="text-primary" />}
              footer={<IntegrationPill transport="REST" endpoint="/dashboard/snapshot" />}
            >
              <div className="space-y-4">
                <LegacyScopeNote testId="legacy-guard-scope-note">
                  Legacy Engine Guards — Separate from Track 2 DD Halt &amp; 00:00 UTC Barrier
                </LegacyScopeNote>
                <BusBar nodes={['API', 'RMS', 'EXEC', 'STL']} activeCount={busActiveCount} />
                <GuardStatusPanel
                  status={guardStatus}
                  loading={guardStatusLoading}
                  error={guardStatusError}
                />
              </div>
            </TwoToneCard>
          </div>
          <div className="md:col-span-6">
            <TwoToneCard
              title="Total Exposure"
              icon={<MaterialIcon name="show_chart" size="md" className="text-primary" />}
            >
              <ExposurePanel exposure={exposure} loading={exposureLoading} error={exposureError} />
            </TwoToneCard>
          </div>
          <div className="md:col-span-3">
            <TwoToneCard
              title="Emergency"
              variant="danger"
              icon={<MaterialIcon name="warning" size="md" className="text-red-300" />}
              footer={<IntegrationPill transport="REST" endpoint="/trading/emergency-close" />}
            >
              <EmergencyControls exposure={exposure} onEmergencyClose={onEmergencyClose} />
            </TwoToneCard>
          </div>
        </div>

        <div className="grid grid-cols-1 gap-6 lg:grid-cols-12">
          <div className="lg:col-span-8">
            <TwoToneCard
              title="Performance"
              icon={<MaterialIcon name="bar_chart" size="md" className="text-primary" />}
              footer={<IntegrationPill transport="REST" endpoint="/dashboard/snapshot" />}
              bodyClassName="space-y-4"
            >
              <TradingKPIs kpis={kpis} loading={kpisLoading} error={kpisError} />
              <EquityCurve
                data={equityCurve}
                loading={equityCurveLoading}
                error={equityCurveError}
              />
            </TwoToneCard>
          </div>
          <div className="lg:col-span-4">
            <TwoToneCard
              title="System Status"
              icon={<MaterialIcon name="dns" size="md" className="text-primary" />}
              actions={
                <StatusPill
                  state={connectionStateFromEngine(
                    engineStatus,
                    engineStatusLoading,
                    engineStatusError,
                  )}
                />
              }
              bodyClassName="space-y-4"
            >
              <LegacyScopeNote testId="legacy-autotrading-scope-note">
                Legacy Auto-Trading Switch — Does not control Track 2 scheduler or Go Router
                execution gate
              </LegacyScopeNote>
              <AutoTradingStatus
                status={engineStatus}
                loading={engineStatusLoading}
                error={engineStatusError}
                activeSignals={activeSignals}
                onToggle={onToggleAutoTrading}
              />
              <PipelineHealth
                data={pipelineHealth}
                loading={pipelineHealthLoading}
                error={pipelineHealthError}
              />
            </TwoToneCard>
          </div>
        </div>

        <div className="grid grid-cols-1 gap-6 lg:grid-cols-12">
          <div className="lg:col-span-8">
            <TwoToneCard
              title="Open Positions"
              icon={<MaterialIcon name="work" size="md" className="text-primary" />}
              footer={<IntegrationPill transport="WS" endpoint="/trading" />}
            >
              <PositionsList positions={positions} loading={positionsLoading} />
            </TwoToneCard>
          </div>
          <div className="lg:col-span-4">
            <TwoToneCard
              title="Balances"
              icon={
                <MaterialIcon name="account_balance_wallet" size="md" className="text-primary" />
              }
              footer={<IntegrationPill transport="REST" endpoint="/trading/positions" />}
            >
              <AccountBalance balances={balances} loading={balancesLoading} />
            </TwoToneCard>
          </div>
        </div>
      </div>
    )
  }

  return (
    <div className={`flex flex-col gap-6 ${className}`} data-testid="monitoring-dashboard">
      {/* Row 0 — Track 2 Sleeve A Daily Trend Allocation */}
      <section aria-label="Track 2 Daily Trend Allocation">
        <SectionLabel>Track 2 — Daily Trend Allocation</SectionLabel>
        <Track2AllocationPanel envelope={track2} loading={track2Loading} error={track2Error} />
      </section>

      {/* Row 1 — Safety & Guards (Spec §6.1: 3-6-3 columns) */}
      <section aria-label="Safety and Guards">
        <SectionLabel>Safety &amp; Guards</SectionLabel>
        <div className="grid grid-cols-1 md:grid-cols-12 gap-6">
          <div className="md:col-span-3 space-y-2">
            <LegacyScopeNote testId="legacy-guard-scope-note">
              Legacy Engine Guards — Separate from Track 2 DD Halt &amp; 00:00 UTC Barrier
            </LegacyScopeNote>
            <GuardStatusPanel
              status={guardStatus}
              loading={guardStatusLoading}
              error={guardStatusError}
            />
          </div>
          <div className="md:col-span-6">
            <ExposurePanel exposure={exposure} loading={exposureLoading} error={exposureError} />
          </div>
          <div className="md:col-span-3">
            <EmergencyControls exposure={exposure} onEmergencyClose={onEmergencyClose} />
          </div>
        </div>
      </section>

      {/* Row 2 — Performance + System (Spec §6.1: 8-4 columns) */}
      <div className="grid grid-cols-1 lg:grid-cols-12 gap-6">
        <section className="lg:col-span-8 flex flex-col gap-6" aria-label="Performance Metrics">
          <SectionLabel>Performance</SectionLabel>
          <TradingKPIs kpis={kpis} loading={kpisLoading} error={kpisError} />
          <EquityCurve data={equityCurve} loading={equityCurveLoading} error={equityCurveError} />
        </section>

        <aside className="lg:col-span-4 flex flex-col gap-6" aria-label="System Status">
          <SectionLabel>System Status</SectionLabel>
          <LegacyScopeNote testId="legacy-autotrading-scope-note">
            Legacy Auto-Trading Switch — Does not control Track 2 scheduler or Go Router execution
            gate
          </LegacyScopeNote>
          <AutoTradingStatus
            status={engineStatus}
            loading={engineStatusLoading}
            error={engineStatusError}
            activeSignals={activeSignals}
            onToggle={onToggleAutoTrading}
          />
          <PipelineHealth
            data={pipelineHealth}
            loading={pipelineHealthLoading}
            error={pipelineHealthError}
          />
        </aside>
      </div>

      {/* Row 3 — Positions & Balances (Spec §6.1: 8-4 columns) */}
      <section aria-label="Positions and Balances">
        <SectionLabel>Positions &amp; Balances</SectionLabel>
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-6">
          <div className="lg:col-span-8">
            <PositionsList positions={positions} loading={positionsLoading} />
          </div>
          <div className="lg:col-span-4">
            <AccountBalance balances={balances} loading={balancesLoading} />
          </div>
        </div>
      </section>
    </div>
  )
}

function connectionStateFromEngine(
  engineStatus: EngineStatus | null,
  loading?: boolean,
  error?: string,
): 'connected' | 'reconnecting' | 'offline' {
  if (loading) return 'reconnecting'
  if (error || !engineStatus) return 'offline'
  if (engineStatus.state === 'PAUSED' || engineStatus.state === 'STOPPED') return 'reconnecting'
  return 'connected'
}
