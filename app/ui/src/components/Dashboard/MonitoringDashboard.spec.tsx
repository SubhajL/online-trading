import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen } from '@testing-library/react'
import { MonitoringDashboard } from './MonitoringDashboard'

const mockIsUiRevampEnabled = vi.fn(() => false)

vi.mock('@/config/ui-flags', () => ({
  isUiRevampEnabled: () => mockIsUiRevampEnabled(),
}))

// Mock child components to isolate dashboard layout testing
vi.mock('./GuardStatusPanel', () => ({
  GuardStatusPanel: ({
    status: _status,
    loading,
    error,
  }: {
    status: unknown
    loading?: boolean
    error?: string
  }) => (
    <div data-testid="guard-status-panel" data-loading={loading} data-error={error}>
      GuardStatusPanel
    </div>
  ),
}))

vi.mock('./ExposurePanel', () => ({
  ExposurePanel: ({
    exposure: _exposure,
    loading,
    error,
  }: {
    exposure: unknown
    loading?: boolean
    error?: string
  }) => (
    <div data-testid="exposure-panel" data-loading={loading} data-error={error}>
      ExposurePanel
    </div>
  ),
}))

vi.mock('./TradingKPIs', () => ({
  TradingKPIs: ({
    kpis: _kpis,
    loading,
    error,
  }: {
    kpis: unknown
    loading?: boolean
    error?: string
  }) => (
    <div data-testid="trading-kpis" data-loading={loading} data-error={error}>
      TradingKPIs
    </div>
  ),
}))

vi.mock('./EquityCurve', () => ({
  EquityCurve: ({
    data: _data,
    loading,
    error,
  }: {
    data: unknown[]
    loading?: boolean
    error?: string
  }) => (
    <div data-testid="equity-curve" data-loading={loading} data-error={error}>
      EquityCurve
    </div>
  ),
}))

vi.mock('./PipelineHealth', () => ({
  PipelineHealth: ({
    data: _data,
    loading,
    error,
  }: {
    data: unknown
    loading?: boolean
    error?: string
  }) => (
    <div data-testid="pipeline-health" data-loading={loading} data-error={error}>
      PipelineHealth
    </div>
  ),
}))

vi.mock('./AutoTradingStatus', () => ({
  AutoTradingStatus: ({
    status: _status,
    loading,
    error,
  }: {
    status: unknown
    loading?: boolean
    error?: string
  }) => (
    <div data-testid="auto-trading-status" data-loading={loading} data-error={error}>
      AutoTradingStatus
    </div>
  ),
}))

vi.mock('./EmergencyControls', () => ({
  EmergencyControls: () => <div data-testid="emergency-controls">EmergencyControls</div>,
}))

vi.mock('./Track2AllocationPanel', () => ({
  Track2AllocationPanel: ({
    envelope,
    loading,
    error,
  }: {
    envelope: { status?: string } | null
    loading?: boolean
    error?: string
  }) => (
    <div
      data-testid="track2-allocation-panel"
      data-status={envelope?.status ?? ''}
      data-loading={loading}
      data-error={error}
    >
      Track2AllocationPanel
    </div>
  ),
}))

vi.mock('../trading/PositionsList', () => ({
  PositionsList: ({
    positions: _positions,
    loading,
  }: {
    positions: unknown[]
    loading?: boolean
  }) => (
    <div data-testid="positions-list" data-loading={loading}>
      PositionsList
    </div>
  ),
}))

vi.mock('../trading/AccountBalance', () => ({
  AccountBalance: ({
    balances: _balances,
    loading,
  }: {
    balances: unknown[]
    loading?: boolean
  }) => (
    <div data-testid="account-balance" data-loading={loading}>
      AccountBalance
    </div>
  ),
}))

const defaultProps = {
  guardStatus: null,
  exposure: null,
  kpis: null,
  equityCurve: [],
  pipelineHealth: null,
  engineStatus: null,
  track2: null,
  onEmergencyClose: vi.fn(),
  positions: [],
  balances: [],
}

describe('MonitoringDashboard', () => {
  beforeEach(() => {
    mockIsUiRevampEnabled.mockReturnValue(false)
  })

  describe.each([
    { label: 'standard layout (NEXT_PUBLIC_UI_REVAMP=false)', revamp: false },
    { label: 'revamp layout (NEXT_PUBLIC_UI_REVAMP=true)', revamp: true },
  ])('$label', ({ revamp }) => {
    beforeEach(() => {
      mockIsUiRevampEnabled.mockReturnValue(revamp)
    })

    it('renders Track2AllocationPanel alongside all existing operational panels', () => {
      render(<MonitoringDashboard {...defaultProps} />)

      expect(screen.getByTestId('monitoring-dashboard')).toBeInTheDocument()
      expect(screen.getByTestId('track2-allocation-panel')).toBeInTheDocument()
      expect(screen.getByTestId('guard-status-panel')).toBeInTheDocument()
      expect(screen.getByTestId('exposure-panel')).toBeInTheDocument()
      expect(screen.getByTestId('emergency-controls')).toBeInTheDocument()
      expect(screen.getByTestId('trading-kpis')).toBeInTheDocument()
      expect(screen.getByTestId('equity-curve')).toBeInTheDocument()
      expect(screen.getByTestId('auto-trading-status')).toBeInTheDocument()
      expect(screen.getByTestId('pipeline-health')).toBeInTheDocument()
      expect(screen.getByTestId('positions-list')).toBeInTheDocument()
      expect(screen.getByTestId('account-balance')).toBeInTheDocument()
      expect(screen.queryByTestId('order-form')).not.toBeInTheDocument()
    })

    it('labels legacy guard status and auto-trading switch scope clearly', () => {
      render(<MonitoringDashboard {...defaultProps} />)

      const guardScope = screen.getByTestId('legacy-guard-scope-note')
      expect(guardScope).toHaveTextContent(/legacy/i)
      expect(guardScope).toHaveTextContent(/Track 2 DD Halt/i)

      const autoTradingScope = screen.getByTestId('legacy-autotrading-scope-note')
      expect(autoTradingScope).toHaveTextContent(/legacy/i)
      expect(autoTradingScope).toHaveTextContent(/Router/i)
    })

    it('propagates track2 envelope, loading, and error states', () => {
      render(
        <MonitoringDashboard
          {...defaultProps}
          track2={{ status: 'EMPTY', executionMode: 'paper', data: null }}
          track2Loading
          track2Error="Track 2 failed"
        />,
      )

      const panel = screen.getByTestId('track2-allocation-panel')
      expect(panel).toHaveAttribute('data-status', 'EMPTY')
      expect(panel).toHaveAttribute('data-loading', 'true')
      expect(panel).toHaveAttribute('data-error', 'Track 2 failed')
    })
  })

  describe('accessibility (standard layout)', () => {
    it('has labeled landmarks for all dashboard sections', () => {
      render(<MonitoringDashboard {...defaultProps} />)

      expect(screen.getByLabelText(/track 2 daily trend allocation/i)).toBeInTheDocument()
      expect(screen.getByLabelText(/safety and guards/i)).toBeInTheDocument()
      expect(screen.getByLabelText(/performance metrics/i)).toBeInTheDocument()
      expect(screen.getByLabelText(/system status/i)).toBeInTheDocument()
      expect(screen.getByLabelText(/positions and balances/i)).toBeInTheDocument()
    })
  })

  describe('loading states propagation', () => {
    it('passes loading state to all child panels', () => {
      render(
        <MonitoringDashboard
          {...defaultProps}
          guardStatusLoading
          exposureLoading
          kpisLoading
          equityCurveLoading
          pipelineHealthLoading
          engineStatusLoading
          positionsLoading
          balancesLoading
          track2Loading
        />,
      )

      expect(screen.getByTestId('guard-status-panel')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('exposure-panel')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('trading-kpis')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('equity-curve')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('pipeline-health')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('auto-trading-status')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('positions-list')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('account-balance')).toHaveAttribute('data-loading', 'true')
      expect(screen.getByTestId('track2-allocation-panel')).toHaveAttribute('data-loading', 'true')
    })
  })

  describe('error states propagation', () => {
    it('passes error to all child panels', () => {
      render(
        <MonitoringDashboard
          {...defaultProps}
          guardStatusError="Error"
          exposureError="Error"
          kpisError="Error"
          equityCurveError="Error"
          pipelineHealthError="Error"
          engineStatusError="Error"
          track2Error="Error"
        />,
      )

      expect(screen.getByTestId('guard-status-panel')).toHaveAttribute('data-error', 'Error')
      expect(screen.getByTestId('exposure-panel')).toHaveAttribute('data-error', 'Error')
      expect(screen.getByTestId('trading-kpis')).toHaveAttribute('data-error', 'Error')
      expect(screen.getByTestId('equity-curve')).toHaveAttribute('data-error', 'Error')
      expect(screen.getByTestId('pipeline-health')).toHaveAttribute('data-error', 'Error')
      expect(screen.getByTestId('auto-trading-status')).toHaveAttribute('data-error', 'Error')
      expect(screen.getByTestId('track2-allocation-panel')).toHaveAttribute('data-error', 'Error')
    })
  })

  describe('className prop', () => {
    it('applies custom className', () => {
      render(<MonitoringDashboard {...defaultProps} className="custom-class" />)

      expect(screen.getByTestId('monitoring-dashboard')).toHaveClass('custom-class')
    })
  })
})
