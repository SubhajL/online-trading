"""Behavioral unit tests for Track 2 wiring, live authorization fence, and scheduler (T14)."""

from __future__ import annotations

from contextlib import asynccontextmanager
from decimal import Decimal
from typing import Any

import pytest

from app.engine.track2.service import (
    LiveAuthorizationConfig,
    LiveAuthorizationError,
    verify_live_authorization,
)
from app.engine.track2.wiring import initialize_track2_services


class _StubDBAdapter:
    @asynccontextmanager
    async def get_write_connection(self) -> Any:
        yield object()

    @asynccontextmanager
    async def get_read_connection(self) -> Any:
        yield object()

    async def insert_candle(self, candle: Any) -> bool:
        _ = candle
        return True


class _StubRestClient:
    def __init__(self) -> None:
        self.started = False
        self.stopped = False

    async def start(self) -> None:
        self.started = True

    async def stop(self) -> None:
        self.stopped = True

    async def get_exchange_info(self, symbol: str | None = None) -> dict[str, Any]:
        _ = symbol
        return {"symbols": []}

    async def get_klines(self, *args: Any, **kwargs: Any) -> list[Any]:
        _ = args, kwargs
        return []


class _StubRouterClient:
    def __init__(
        self,
        *,
        api_key: str | None = "router-secret",
        ready_status: str = "ready",
        execution_env: str = "mainnet",
        ready_error: Exception | None = None,
    ) -> None:
        self.api_key = api_key
        self._ready_status = ready_status
        self._execution_env = execution_env
        self._ready_error = ready_error

    async def _make_request(self, method: str, endpoint: str, **kwargs: Any) -> dict[str, Any]:
        _ = method, kwargs
        if endpoint == "/readyz":
            if self._ready_error is not None:
                raise self._ready_error
            return {"status": self._ready_status, "service": "order-router"}
        if endpoint == "/healthz":
            return {"status": "healthy", "execution_env": self._execution_env}
        return {}

    async def health_check(self) -> dict[str, Any]:
        return {"status": "healthy", "execution_env": self._execution_env}


@pytest.mark.asyncio
async def test_t14_default_disabled_returns_empty_dict() -> None:
    services = await initialize_track2_services(
        environ={},
        db_adapter=_StubDBAdapter(),
        router_client=None,
    )
    assert services == {}

    services_off = await initialize_track2_services(
        environ={"TRACK2_ENABLED": "0"},
        db_adapter=_StubDBAdapter(),
        router_client=None,
    )
    assert services_off == {}


@pytest.mark.asyncio
async def test_t14_live_authorization_fence_rejects_every_missing_guard() -> None:
    ready_router = _StubRouterClient()

    # 1. Missing I_UNDERSTAND_LIVE_TRADING=1
    with pytest.raises(LiveAuthorizationError, match="I_UNDERSTAND_LIVE_TRADING"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=False,
                live_max_equity_usd=Decimal("1500"),
                expected_execution_env="mainnet",
            ),
            router_client=ready_router,
        )

    # 2. Missing or non-positive TRACK2_LIVE_MAX_EQUITY_USD
    with pytest.raises(LiveAuthorizationError, match="TRACK2_LIVE_MAX_EQUITY_USD"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=True,
                live_max_equity_usd=Decimal("0"),
                expected_execution_env="mainnet",
            ),
            router_client=ready_router,
        )

    # 3. Conflicting legacy Spot execution active
    with pytest.raises(LiveAuthorizationError, match="legacy"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=True,
                live_max_equity_usd=Decimal("1500"),
                expected_execution_env="mainnet",
                legacy_spot_execution_active=True,
            ),
            router_client=ready_router,
        )

    # 4. Unauthenticated router client
    with pytest.raises(LiveAuthorizationError, match="api_key|authenticated"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=True,
                live_max_equity_usd=Decimal("1500"),
                expected_execution_env="mainnet",
            ),
            router_client=_StubRouterClient(api_key=None),
        )

    # 5. Router /readyz not ready
    with pytest.raises(LiveAuthorizationError, match="readyz"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=True,
                live_max_equity_usd=Decimal("1500"),
                expected_execution_env="mainnet",
            ),
            router_client=_StubRouterClient(ready_status="reconciling"),
        )

    # 6. Router execution_env mismatch
    with pytest.raises(LiveAuthorizationError, match="execution_env"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=True,
                live_max_equity_usd=Decimal("1500"),
                expected_execution_env="mainnet",
            ),
            router_client=_StubRouterClient(execution_env="testnet"),
        )

    # 7. All guards satisfied -> succeeds and returns verified execution_env
    env = await verify_live_authorization(
        auth=LiveAuthorizationConfig(
            i_understand_live_trading=True,
            live_max_equity_usd=Decimal("1500"),
            expected_execution_env="mainnet",
        ),
        router_client=ready_router,
    )
    assert env == "mainnet"


@pytest.mark.asyncio
async def test_t14_wiring_paper_mode_and_idempotent_scheduler_lifecycle() -> None:
    rest = _StubRestClient()
    services = await initialize_track2_services(
        environ={
            "TRACK2_ENABLED": "1",
            "TRACK2_EXECUTION_MODE": "paper",
            "TRACK2_TARGET_VOL": "0.20",
        },
        db_adapter=_StubDBAdapter(),
        rest_client=rest,
    )
    assert "track2_service" in services
    assert "track2_scheduler" in services

    scheduler: Any = services["track2_scheduler"]
    # Idempotent start / stop / restart
    await scheduler.start()
    await scheduler.start()
    await scheduler.stop()
    await scheduler.stop()

    # Live wiring must fail fast when fence is missing
    with pytest.raises(LiveAuthorizationError):
        await initialize_track2_services(
            environ={
                "TRACK2_ENABLED": "1",
                "TRACK2_EXECUTION_MODE": "live",
            },
            db_adapter=_StubDBAdapter(),
            router_client=_StubRouterClient(),
            rest_client=_StubRestClient(),
        )


@pytest.mark.asyncio
async def test_t14_live_portfolio_enforces_canary_cap_and_ignores_unrelated_assets() -> None:
    from datetime import UTC, datetime

    from app.engine.adapters.router_client.http_client import (
        SpotPortfolioAsset,
        SpotPortfolioSnapshot,
    )
    from app.engine.track2.portfolio import PortfolioValuationError, load_live_portfolio_state

    class _FakePortfolioRouter:
        def __init__(self, snapshot: SpotPortfolioSnapshot) -> None:
            self._snapshot = snapshot

        async def get_spot_portfolio(self) -> SpotPortfolioSnapshot:
            return self._snapshot

    snap = SpotPortfolioSnapshot(
        execution_env="mainnet",
        observed_at=datetime(2026, 4, 15, 0, 0, 1, tzinfo=UTC),
        can_trade=True,
        balances=(
            SpotPortfolioAsset(
                asset="BTC",
                free=Decimal("0.01"),
                locked=Decimal("0"),
                total=Decimal("0.01"),
                usdt_mark=Decimal("60000"),
                usd_value=Decimal("600"),
            ),
            SpotPortfolioAsset(
                asset="UNRELATED",
                free=Decimal("100"),
                locked=Decimal("0"),
                total=Decimal("100"),
                usdt_mark=Decimal("50"),
                usd_value=Decimal("5000"),
            ),
            SpotPortfolioAsset(
                asset="USDT",
                free=Decimal("5000"),
                locked=Decimal("0"),
                total=Decimal("5000"),
                usdt_mark=Decimal("1"),
                usd_value=Decimal("5000"),
            ),
        ),
        unpriced_assets=(),
        total_equity_usd=Decimal("10600"),
        available_usdt=Decimal("5000"),
    )

    state = await load_live_portfolio_state(
        _FakePortfolioRouter(snap),
        portfolio_key="t2-canary",
        managed_symbols=["BTCUSDT", "ETHUSDT"],
        live_max_equity_usd=Decimal("1500"),
        expected_execution_env="mainnet",
    )
    # Unrelated balance MUST be excluded; available cash capped to 1500 - 600 = 900
    assert list(state.holdings.keys()) == ["BTCUSDT"]
    assert state.free_cash_usd == Decimal("900")
    assert state.equity_usd == Decimal("1500")

    # Fail closed on can_trade=False
    bad_snap = SpotPortfolioSnapshot(**{**snap.__dict__, "can_trade": False})
    with pytest.raises(PortfolioValuationError, match="can_trade"):
        await load_live_portfolio_state(
            _FakePortfolioRouter(bad_snap),
            portfolio_key="t2-canary",
            managed_symbols=["BTCUSDT"],
            live_max_equity_usd=Decimal("1500"),
        )


@pytest.mark.asyncio
async def test_t14_main_shutdown_stops_track2_scheduler_before_db_close() -> None:
    import app.engine.main as engine_main

    order: list[str] = []

    class _OrderedScheduler:
        async def stop(self) -> None:
            order.append("track2_scheduler.stop")

    class _OrderedDB:
        async def close(self) -> None:
            order.append("database.close")

    prev_services = dict(engine_main.services)
    engine_main.services.clear()
    engine_main.services["track2_scheduler"] = _OrderedScheduler()
    engine_main.services["database"] = _OrderedDB()
    try:
        await engine_main.shutdown_services()
    finally:
        engine_main.services.clear()
        engine_main.services.update(prev_services)

    assert order == ["track2_scheduler.stop", "database.close"]


@pytest.mark.asyncio
async def test_t14_live_canary_stateful_cash_prevents_loss_siphoning_and_profit_fake_dd_halt() -> (
    None
):
    from datetime import UTC, date, datetime

    from app.engine.adapters.router_client.http_client import (
        SpotPortfolioAsset,
        SpotPortfolioSnapshot,
    )
    from app.engine.track2.config import make_track2_sizing_config
    from app.engine.track2.executor import build_buy_deltas
    from app.engine.track2.portfolio import PortfolioValuationError, load_live_portfolio_state
    from app.engine.track2.risk import apply_production_risk_overlay
    from app.engine.track2.universe import SymbolHealthStatus

    class _FakePortfolioRouter:
        def __init__(self, snapshot: SpotPortfolioSnapshot) -> None:
            self._snapshot = snapshot

        async def get_spot_portfolio(self) -> SpotPortfolioSnapshot:
            return self._snapshot

    def _snap(
        btc_qty: Decimal, btc_px: Decimal, usdt_free: Decimal, btc_locked: Decimal = Decimal("0")
    ) -> SpotPortfolioSnapshot:
        balances = [
            SpotPortfolioAsset(
                asset="USDT",
                free=usdt_free,
                locked=Decimal("0"),
                total=usdt_free,
                usdt_mark=Decimal("1"),
                usd_value=usdt_free,
            ),
        ]
        if btc_qty > 0 or btc_locked > 0:
            total = btc_qty + btc_locked
            balances.append(
                SpotPortfolioAsset(
                    asset="BTC",
                    free=btc_qty,
                    locked=btc_locked,
                    total=total,
                    usdt_mark=btc_px,
                    usd_value=total * btc_px,
                ),
            )
        return SpotPortfolioSnapshot(
            execution_env="mainnet",
            observed_at=datetime(2026, 4, 15, 0, 0, 1, tzinfo=UTC),
            can_trade=True,
            balances=tuple(balances),
            unpriced_assets=(),
            total_equity_usd=sum((b.usd_value or Decimal("0") for b in balances), Decimal("0")),
            available_usdt=usdt_free,
        )

    cfg = make_track2_sizing_config(target_vol=0.20)

    # Scenario A: Loss on shared $5,000 wallet with $1,500 canary cap.
    # Day 1 bought $1,470 BTC leaving prior_sleeve_cash_usd=$30 (wallet still has $3,530 free USDT).
    # Day 2 BTC drops -50% to $735 -> MUST NOT siphon unallocated wallet USDT!
    loss_state = await load_live_portfolio_state(
        _FakePortfolioRouter(_snap(Decimal("0.0245"), Decimal("30000"), Decimal("3530"))),
        portfolio_key="t2-canary",
        managed_symbols=["BTCUSDT"],
        live_max_equity_usd=Decimal("1500"),
        expected_execution_env="mainnet",
        prior_sleeve_cash_usd=Decimal("30"),
    )
    assert loss_state.free_cash_usd == Decimal("30")
    assert loss_state.equity_usd == Decimal("765")
    loss_risk = apply_production_risk_overlay(
        current_weights=loss_state.weights,
        buffered_weights={"BTCUSDT": 0.99},
        is_core_map={"BTCUSDT": True},
        health_map={"BTCUSDT": SymbolHealthStatus.HEALTHY},
        equity_usd=loss_state.equity_usd,
        peak_equity_usd=Decimal("1500"),
        config=cfg,
        barrier_stale=False,
    )
    assert loss_risk.dd_halt_active is True

    # Scenario B: +30% rally ($1,470 -> $1,911; equity=$1,941, peak=$1,941), then full exit to USDT.
    # Realized profit MUST stay in equity_usd ($1,941) so NO fake DD halt triggers,
    # while new BUYs stay capped <= live_max_equity_usd ($1,500).
    profit_exit_state = await load_live_portfolio_state(
        _FakePortfolioRouter(_snap(Decimal("0"), Decimal("78000"), Decimal("5441"))),
        portfolio_key="t2-canary",
        managed_symbols=["BTCUSDT"],
        live_max_equity_usd=Decimal("1500"),
        expected_execution_env="mainnet",
        prior_sleeve_cash_usd=Decimal("30"),
        realized_cash_delta_usd=Decimal("1911"),
    )
    assert profit_exit_state.free_cash_usd == Decimal("1941")
    assert profit_exit_state.equity_usd == Decimal("1941")
    profit_risk = apply_production_risk_overlay(
        current_weights={},
        buffered_weights={"BTCUSDT": 0.35},
        is_core_map={"BTCUSDT": True},
        health_map={"BTCUSDT": SymbolHealthStatus.HEALTHY},
        equity_usd=profit_exit_state.equity_usd,
        peak_equity_usd=Decimal("1941"),
        config=cfg,
        barrier_stale=False,
    )
    assert profit_risk.dd_halt_active is False
    assert profit_risk.drawdown_pct == pytest.approx(0.0)

    buys = build_buy_deltas(
        rebalance_date=date(2026, 4, 20),
        current_holdings={},
        target_weights={"BTCUSDT": 1.0},
        mark_prices={"BTCUSDT": Decimal("75000")},
        equity_usd=profit_exit_state.equity_usd,
        available_usdt=profit_exit_state.free_cash_usd,
        cash_reserve_pct=Decimal("0.02"),
        max_invested_usd=Decimal("1500"),
    )
    assert sum((b.notional_usd for b in buys), Decimal("0")) <= Decimal("1500")

    # Locked balance on managed Spot symbol MUST fail closed
    with pytest.raises(PortfolioValuationError, match="locked"):
        await load_live_portfolio_state(
            _FakePortfolioRouter(
                _snap(
                    Decimal("0.01"), Decimal("60000"), Decimal("1000"), btc_locked=Decimal("0.005")
                ),
            ),
            portfolio_key="t2-canary",
            managed_symbols=["BTCUSDT"],
            live_max_equity_usd=Decimal("1500"),
        )


@pytest.mark.asyncio
async def test_t14_live_fence_strict_flag_authenticated_probe_and_starting_balance_validation() -> (
    None
):
    from app.engine.adapters.router_client.http_client import RouterHTTPError

    class _AuthFailRouter(_StubRouterClient):
        async def get_spot_portfolio(self) -> Any:
            raise RouterHTTPError(401, "unauthorized")

    # Bad ROUTER_API_KEY fails fast on authenticated /internal/spot-portfolio probe
    with pytest.raises(LiveAuthorizationError, match="spot-portfolio"):
        await verify_live_authorization(
            auth=LiveAuthorizationConfig(
                i_understand_live_trading=True,
                live_max_equity_usd=Decimal("1500"),
                expected_execution_env="mainnet",
            ),
            router_client=_AuthFailRouter(),
        )

    # Strict I_UNDERSTAND_LIVE_TRADING == "1" ("true" must be rejected)
    with pytest.raises(LiveAuthorizationError, match="I_UNDERSTAND_LIVE_TRADING"):
        await initialize_track2_services(
            environ={
                "TRACK2_ENABLED": "1",
                "TRACK2_EXECUTION_MODE": "live",
                "I_UNDERSTAND_LIVE_TRADING": "true",
                "TRACK2_LIVE_MAX_EQUITY_USD": "1500",
            },
            db_adapter=_StubDBAdapter(),
            router_client=_StubRouterClient(),
            rest_client=_StubRestClient(),
        )

    # Non-positive starting balance rejected at startup
    with pytest.raises(ValueError, match="TRACK2_PAPER_STARTING_BALANCE"):
        await initialize_track2_services(
            environ={
                "TRACK2_ENABLED": "1",
                "TRACK2_EXECUTION_MODE": "paper",
                "TRACK2_PAPER_STARTING_BALANCE": "0",
            },
            db_adapter=_StubDBAdapter(),
            rest_client=_StubRestClient(),
        )


@pytest.mark.asyncio
async def test_t14_post_plan_failed_run_is_terminal_and_scheduler_does_not_replan() -> None:
    import asyncio
    from datetime import UTC, date, datetime
    from uuid import uuid4

    from app.engine.track2.barrier_poller import Track2BarrierPoller, Track2Scheduler
    from app.engine.track2.config import make_track2_sizing_config
    from app.engine.track2.repository import RebalanceOrderRecord, RebalanceRunRecord
    from app.engine.track2.service import Track2Service

    run_id = uuid4()
    rebalance_day = date(2026, 4, 15)
    failed_run = RebalanceRunRecord(
        run_id=run_id,
        rebalance_date=rebalance_day,
        execution_mode="paper",
        portfolio_key="t2-term-fail",
        status="FAILED",
        config_hash="h",
        target_vol=Decimal("0.20"),
        equity_usd=Decimal("99500"),
        free_cash_usd=Decimal("50000"),
        peak_equity_usd=Decimal("100000"),
        drawdown_pct=Decimal("-0.005"),
        trend_gross_weight=Decimal("0.5"),
        carry_weight=Decimal("0"),
        cash_weight=Decimal("0.5"),
        dd_halt_active=False,
        barrier_status="COMPLETE",
        barrier_lag_seconds=Decimal("5"),
        observed_at=datetime(2026, 4, 15, 0, 0, 5, tzinfo=UTC),
        orders_submitted=2,
        orders_failed=1,
    )
    persisted_orders = [
        RebalanceOrderRecord(
            rebalance_order_id=uuid4(),
            run_id=run_id,
            phase="BUY",
            symbol="BTCUSDT",
            side="BUY",
            client_order_id="t2-20260415-abc123-BTCUSDT-B",
            decision_id=uuid4(),
            intended_qty=Decimal("0.5"),
            reference_price=Decimal("60000"),
            executed_qty=Decimal("0.5"),
            average_fill_price=Decimal("60000"),
            status="FILLED",
        ),
        RebalanceOrderRecord(
            rebalance_order_id=uuid4(),
            run_id=run_id,
            phase="BUY",
            symbol="ETHUSDT",
            side="BUY",
            client_order_id="t2-20260415-abc123-ETHUSDT-B",
            decision_id=uuid4(),
            intended_qty=Decimal("1"),
            reference_price=Decimal("3000"),
            status="FAILED",
            last_error="400 bad filter",
        ),
    ]

    class _FakeRepo:
        def __init__(self) -> None:
            self.save_planned_calls = 0

        @asynccontextmanager
        async def portfolio_execution_lock(self, **kwargs: Any) -> Any:
            _ = kwargs
            yield

        async def mark_stale_preparing_runs_failed(self, **kwargs: Any) -> int:
            _ = kwargs
            return 0

        async def list_recoverable_runs(self, **kwargs: Any) -> list[RebalanceRunRecord]:
            _ = kwargs
            return []

        async def claim_or_load_rebalance_run(
            self,
            **kwargs: Any,
        ) -> tuple[RebalanceRunRecord, bool]:
            _ = kwargs
            return failed_run, False

        async def list_run_orders(
            self,
            rid: Any,
            *,
            phase: str | None = None,
        ) -> list[RebalanceOrderRecord]:
            _ = rid, phase
            return list(persisted_orders)

        async def load_target_weights(self, rid: Any) -> list[Any]:
            _ = rid
            return []

        async def save_planned_run_and_decisions(self, *args: Any, **kwargs: Any) -> None:
            _ = args, kwargs
            self.save_planned_calls += 1

    repo = _FakeRepo()
    svc = Track2Service(
        config=make_track2_sizing_config(target_vol=0.20),
        execution_mode="paper",
        portfolio_key="t2-term-fail",
        repository=repo,  # type: ignore[arg-type]
        barrier_poller=Track2BarrierPoller(kline_fetcher=_StubRestClient()),
        rest_client=_StubRestClient(),
        executor=object(),
        clock=lambda: datetime(2026, 4, 15, 0, 1, 0, tzinfo=UTC),
    )

    # Direct re-invocation MUST short-circuit as terminal FAILED without re-planning
    rep = await svc.run_daily_rebalance(rebalance_day)
    assert rep.status == "FAILED"
    assert rep.orders_submitted == 2
    assert rep.orders_filled == 1
    assert repo.save_planned_calls == 0

    # Scheduler MUST treat returned FAILED as terminal (only 1 call, no 15s retry loop)
    call_count = 0

    class _CountingSvc:
        async def recover_pending_runs(self) -> None:
            return None

        async def run_daily_rebalance(self, d: date) -> Any:
            nonlocal call_count
            call_count += 1
            return await svc.run_daily_rebalance(d)

    sleep_calls = 0

    async def _fast_sleep(secs: float) -> None:
        nonlocal sleep_calls
        _ = secs
        sleep_calls += 1
        if sleep_calls >= 2:
            raise asyncio.CancelledError

    sched = Track2Scheduler(
        service=_CountingSvc(),
        clock=lambda: datetime(2026, 4, 15, 0, 1, 0, tzinfo=UTC),
        sleep_fn=_fast_sleep,
    )
    with pytest.raises(asyncio.CancelledError):
        await sched._run_loop()  # noqa: SLF001
    assert call_count == 1


@pytest.mark.asyncio
async def test_t14_live_day1_zero_initial_cash_resume_and_full_universe_force_exit() -> None:
    from datetime import UTC, date, datetime
    from uuid import uuid4

    from app.engine.adapters.router_client.http_client import (
        SpotPortfolioAsset,
        SpotPortfolioSnapshot,
    )
    from app.engine.track2.barrier_poller import Track2BarrierPoller
    from app.engine.track2.config import DEFAULT_TRACK2_UNIVERSE, make_track2_sizing_config
    from app.engine.track2.repository import (
        RebalanceOrderRecord,
        RebalanceRunRecord,
        TargetWeightRecord,
    )
    from app.engine.track2.service import LiveAuthorizationConfig, Track2Service

    # 1. Day-1 live crash recovery where initial free_cash_usd == 0 MUST preserve SELL proceeds
    run_id = uuid4()
    rebalance_day = date(2026, 4, 15)
    zero_cash_run = RebalanceRunRecord(
        run_id=run_id,
        rebalance_date=rebalance_day,
        execution_mode="live",
        portfolio_key="t2-live-d1",
        status="SELLING",
        config_hash="h",
        target_vol=Decimal("0.20"),
        equity_usd=Decimal("1900"),
        free_cash_usd=Decimal("0"),
        peak_equity_usd=Decimal("1900"),
        drawdown_pct=Decimal("0"),
        trend_gross_weight=Decimal("1"),
        carry_weight=Decimal("0"),
        cash_weight=Decimal("0"),
        dd_halt_active=False,
        barrier_status="COMPLETE",
        barrier_lag_seconds=Decimal("5"),
        observed_at=datetime(2026, 4, 15, 0, 0, 5, tzinfo=UTC),
    )
    filled_sell = RebalanceOrderRecord(
        rebalance_order_id=uuid4(),
        run_id=run_id,
        phase="SELL",
        symbol="BTCUSDT",
        side="SELL",
        client_order_id="t2-20260415-abc123-BTCUSDT-S",
        decision_id=uuid4(),
        intended_qty=Decimal("0.02"),
        reference_price=Decimal("95000"),
        executed_qty=Decimal("0.02"),
        average_fill_price=Decimal("95000"),  # $1,900 proceeds (> $1,500 cap!)
        fee_usd=Decimal("0"),
        status="FILLED",
    )

    class _ZeroCashResumeRepo:
        def __init__(self) -> None:
            self.final_updates: dict[str, Any] = {}

        async def load_target_weights(self, rid: Any) -> list[TargetWeightRecord]:
            _ = rid
            return [
                TargetWeightRecord(
                    rebalance_date=rebalance_day,
                    symbol="BTCUSDT",
                    is_core=True,
                    is_selected_top15=True,
                    avg_30d_quote_vol_usd=Decimal("50000000"),
                    liquidity_rank=1,
                    trend_score=Decimal("0"),
                    effective_vol=Decimal("0.4"),
                    raw_target_weight=Decimal("0"),
                    buffered_target_weight=Decimal("0"),
                    risk_adjusted_target_weight=Decimal("0"),
                    pre_trade_weight=Decimal("1"),
                    post_trade_weight=Decimal("0"),
                    held_qty=Decimal("0.02"),
                    mark_price=Decimal("95000"),
                    health_status="HEALTHY",
                    delisting_flag=False,
                    action="EXIT",
                ),
            ]

        async def list_run_orders(
            self,
            rid: Any,
            *,
            phase: str | None = None,
        ) -> list[RebalanceOrderRecord]:
            _ = rid
            if phase == "BUY":
                return []
            return [filled_sell]

        async def update_target_weights_post_trade(self, *args: Any, **kwargs: Any) -> None:
            _ = args, kwargs

        async def get_peak_equity_usd(self, **kwargs: Any) -> Decimal | None:
            _ = kwargs
            return Decimal("1900")

        async def get_completed_equity_series(self, **kwargs: Any) -> list[Any]:
            _ = kwargs
            return []

        async def update_run_fields(self, rid: Any, updates: dict[str, Any]) -> None:
            _ = rid
            self.final_updates.update(updates)

    class _LiveCashRouter(_StubRouterClient):
        async def get_spot_portfolio(self) -> SpotPortfolioSnapshot:
            return SpotPortfolioSnapshot(
                execution_env="mainnet",
                observed_at=datetime(2026, 4, 15, 0, 0, 10, tzinfo=UTC),
                can_trade=True,
                balances=(
                    SpotPortfolioAsset(
                        asset="USDT",
                        free=Decimal("5000"),
                        locked=Decimal("0"),
                        total=Decimal("5000"),
                        usdt_mark=Decimal("1"),
                        usd_value=Decimal("5000"),
                    ),
                ),
                unpriced_assets=(),
                total_equity_usd=Decimal("5000"),
                available_usdt=Decimal("5000"),
            )

    repo_d1 = _ZeroCashResumeRepo()
    svc_d1 = Track2Service(
        config=make_track2_sizing_config(target_vol=0.20),
        execution_mode="live",
        portfolio_key="t2-live-d1",
        repository=repo_d1,  # type: ignore[arg-type]
        barrier_poller=Track2BarrierPoller(kline_fetcher=_StubRestClient()),
        rest_client=_StubRestClient(),
        executor=object(),
        router_client=_LiveCashRouter(),
        live_auth=LiveAuthorizationConfig(
            i_understand_live_trading=True,
            live_max_equity_usd=Decimal("1500"),
            expected_execution_env="mainnet",
        ),
        clock=lambda: datetime(2026, 4, 15, 0, 0, 15, tzinfo=UTC),
    )
    resumed = await svc_d1._resume_run(zero_cash_run, execution_prices=None)  # noqa: SLF001
    assert resumed.status == "COMPLETED"
    # $0 initial cash + $1,900 SELL proceeds = $1,900 (NOT truncated to $1,500!)
    assert resumed.free_cash_usd == Decimal("1900.00000000")
    assert resumed.equity_usd == Decimal("1900.00000000")

    # 2. Full-universe FORCE_EXIT_TRADABLE (healthy_symbols == []) uses clock window -> COMPLETE
    poller_clock = Track2BarrierPoller(
        kline_fetcher=_StubRestClient(),
        max_lag_seconds=900.0,
        clock=lambda: datetime(2026, 4, 15, 0, 0, 30, tzinfo=UTC),
    )
    clock_res = await poller_clock.wait_for_clock_window(rebalance_day)
    assert clock_res.status == "COMPLETE"
    assert len(DEFAULT_TRACK2_UNIVERSE) == 25
