-- 044_track2_portfolio.sql: Track 2 Spot portfolio tables, Router single-order reservations,
-- and positions constraint fixes (scale-safe PnL rounding + Spot zero-size exit support).

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- 1. Additive positions constraint fixes:
-- (a) P0-11: Round expected unrealized_pnl to NUMERIC(18,8) scale so fractional Spot fills
--     (e.g. 0.00010001 * 0.01) do not fail chk_pnl_calculation.
ALTER TABLE positions DROP CONSTRAINT IF EXISTS chk_pnl_calculation;
ALTER TABLE positions ADD CONSTRAINT chk_pnl_calculation CHECK (
    unrealized_pnl = ROUND(
        (current_price - entry_price) * size * CASE WHEN side = 'BUY' THEN 1 ELSE -1 END,
        8
    )
);

-- (b) Drop chk_positions_size_positive (from 008_add_foreign_keys.sql) which 011_fills.sql
--     missed when relaxing positions_size_check to CHECK (size >= 0), allowing full Spot
--     exits closing a position to size = 0 while keeping positions_size_check (size >= 0).
ALTER TABLE positions DROP CONSTRAINT IF EXISTS chk_positions_size_positive;

-- 2. Go Router single-order durable reservation table (matching SingleOrderRepo).
CREATE TABLE IF NOT EXISTS router_single_order_reservations (
    reservation_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    venue TEXT NOT NULL CHECK (venue IN ('SPOT')),
    client_order_id TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    request_payload JSONB NOT NULL,
    symbol TEXT NOT NULL,
    side TEXT NOT NULL CHECK (side IN ('BUY', 'SELL')),
    order_type TEXT NOT NULL CHECK (order_type IN ('MARKET')),
    rounded_quantity NUMERIC(18,8) NOT NULL CHECK (rounded_quantity > 0),
    reference_price NUMERIC(18,8) NOT NULL CHECK (reference_price > 0),
    decision_id UUID NULL,
    state TEXT NOT NULL CHECK (
        state IN ('PREPARED', 'SUBMITTING', 'AMBIGUOUS', 'ACKNOWLEDGED', 'COMPLETED', 'REJECTED')
    ),
    exchange_order_id BIGINT NULL,
    observed_at TIMESTAMPTZ NULL,
    response_payload JSONB NULL,
    last_error TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_router_single_order_res UNIQUE (venue, client_order_id)
);

CREATE INDEX IF NOT EXISTS idx_router_single_order_res_state_created
    ON router_single_order_reservations (state, created_at ASC);

CREATE INDEX IF NOT EXISTS idx_router_single_order_res_decision_id
    ON router_single_order_reservations (decision_id)
    WHERE decision_id IS NOT NULL;

-- 3. Track 2 isolated paper session state (separate from legacy trend_live paper equity).
CREATE TABLE IF NOT EXISTS track2_paper_sessions (
    paper_session_id UUID PRIMARY KEY,
    portfolio_key TEXT NOT NULL UNIQUE,
    starting_balance_usd NUMERIC(24,8) NOT NULL CHECK (starting_balance_usd > 0),
    cash_usd NUMERIC(24,8) NOT NULL CHECK (cash_usd >= 0),
    history_origin_date DATE NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 4. Track 2 daily rebalance run lifecycle and portfolio telemetry.
CREATE TABLE IF NOT EXISTS track2_rebalance_runs (
    run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    rebalance_date DATE NOT NULL,
    execution_mode TEXT NOT NULL CHECK (execution_mode IN ('paper', 'live')),
    portfolio_key TEXT NOT NULL,
    status TEXT NOT NULL CHECK (
        status IN (
            'PREPARING',
            'PLANNED',
            'SELLING',
            'BUYING',
            'RECONCILING',
            'COMPLETED',
            'STALE_FAIL_CLOSED',
            'FAILED'
        )
    ),
    config_hash TEXT NOT NULL,
    target_vol NUMERIC(8,6) NOT NULL CHECK (target_vol > 0 AND target_vol <= 0.35),
    realized_vol_20d NUMERIC(10,6) NULL,
    realized_vol_60d NUMERIC(10,6) NULL,
    equity_usd NUMERIC(24,8) NOT NULL CHECK (equity_usd >= 0),
    free_cash_usd NUMERIC(24,8) NOT NULL CHECK (free_cash_usd >= 0),
    peak_equity_usd NUMERIC(24,8) NOT NULL CHECK (peak_equity_usd >= 0),
    drawdown_pct NUMERIC(10,6) NOT NULL,
    trend_gross_weight NUMERIC(10,6) NOT NULL CHECK (
        trend_gross_weight >= 0 AND trend_gross_weight <= 1.0
    ),
    carry_weight NUMERIC(10,6) NOT NULL DEFAULT 0 CHECK (
        carry_weight >= 0 AND carry_weight <= 1.0
    ),
    cash_weight NUMERIC(10,6) NOT NULL CHECK (
        cash_weight >= 0 AND cash_weight <= 1.0
    ),
    dd_halt_active BOOLEAN NOT NULL DEFAULT FALSE,
    barrier_status TEXT NOT NULL CHECK (
        barrier_status IN ('COMPLETE', 'STALE_FAIL_CLOSED', 'ERROR')
    ),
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

CREATE INDEX IF NOT EXISTS idx_track2_rebalance_runs_mode_date
    ON track2_rebalance_runs (execution_mode, rebalance_date DESC, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_track2_rebalance_runs_mode_status_date
    ON track2_rebalance_runs (execution_mode, status, rebalance_date DESC);

-- 5. Track 2 per-symbol daily target weights, health, and post-trade holdings.
CREATE TABLE IF NOT EXISTS track2_target_weights (
    weight_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id UUID NOT NULL REFERENCES track2_rebalance_runs(run_id) ON DELETE CASCADE,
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
    health_status TEXT NOT NULL CHECK (
        health_status IN ('HEALTHY', 'FORCE_EXIT_TRADABLE', 'NON_TRADABLE_STRANDED')
    ),
    delisting_flag BOOLEAN NOT NULL DEFAULT FALSE,
    action TEXT NOT NULL CHECK (
        action IN ('BUY', 'SELL', 'HOLD', 'EXIT', 'BLOCKED', 'STRANDED')
    ),
    status_reason TEXT NULL,
    CONSTRAINT uq_track2_target_weight UNIQUE (run_id, symbol)
);

CREATE INDEX IF NOT EXISTS idx_track2_target_weights_run_rank
    ON track2_target_weights (run_id, is_selected_top15 DESC, liquidity_rank ASC NULLS LAST, symbol ASC);

CREATE INDEX IF NOT EXISTS idx_track2_target_weights_symbol_date
    ON track2_target_weights (symbol, rebalance_date DESC);

-- 6. Track 2 durable two-phase rebalance order intents & execution audit.
CREATE TABLE IF NOT EXISTS track2_rebalance_orders (
    rebalance_order_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id UUID NOT NULL REFERENCES track2_rebalance_runs(run_id) ON DELETE CASCADE,
    phase TEXT NOT NULL CHECK (phase IN ('SELL', 'BUY')),
    symbol TEXT NOT NULL,
    side TEXT NOT NULL CHECK (side IN ('BUY', 'SELL')),
    client_order_id TEXT NOT NULL,
    decision_id UUID NOT NULL REFERENCES trading_decisions(decision_id),
    intended_qty NUMERIC(24,8) NOT NULL CHECK (intended_qty > 0),
    reference_price NUMERIC(24,8) NOT NULL CHECK (reference_price > 0),
    executed_qty NUMERIC(24,8) NOT NULL DEFAULT 0,
    average_fill_price NUMERIC(24,8) NULL,
    fee_usd NUMERIC(24,8) NOT NULL DEFAULT 0,
    status TEXT NOT NULL CHECK (
        status IN (
            'PLANNED',
            'SUBMITTED',
            'FILLED',
            'PARTIALLY_FILLED',
            'AMBIGUOUS',
            'FAILED',
            'SKIPPED'
        )
    ),
    last_error TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_track2_rebalance_order_cid UNIQUE (run_id, client_order_id)
);

CREATE INDEX IF NOT EXISTS idx_track2_rebalance_orders_run_phase
    ON track2_rebalance_orders (run_id, phase, symbol);

CREATE INDEX IF NOT EXISTS idx_track2_rebalance_orders_status
    ON track2_rebalance_orders (status, updated_at ASC);

-- 7. Grants for runtime role trading_user.
GRANT SELECT, INSERT, UPDATE, DELETE ON router_single_order_reservations TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON track2_paper_sessions TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON track2_rebalance_runs TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON track2_target_weights TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON track2_rebalance_orders TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON paper_orders TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON paper_positions TO trading_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON paper_fills TO trading_user;
