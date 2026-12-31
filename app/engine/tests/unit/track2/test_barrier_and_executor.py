"""Behavioral unit tests for Track 2 barrier poller (T12) and two-phase executor (T13)."""

from __future__ import annotations

import asyncio
from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
from typing import Any
from uuid import UUID, uuid4

import pytest

from app.engine.adapters.router_client.http_client import (
    PlaceSpotOrderRequest,
    RouterHTTPError,
    RouterProtocolError,
    RouterTransportError,
    SingleOrderPlacementResult,
)
from app.engine.models import Candle, TimeFrame
from app.engine.track2.barrier_poller import Track2BarrierPoller
from app.engine.track2.config import DEFAULT_TRACK2_UNIVERSE, make_track2_sizing_config
from app.engine.track2.executor import (
    Track2LiveSpotExecutor,
    Track2PaperSpotExecutor,
    build_buy_deltas,
    build_sell_deltas,
    track2_client_order_id,
    track2_decision_id,
)
from app.engine.track2.repository import RebalanceOrderRecord


def _make_daily_candle(
    symbol: str,
    open_date: date,
    *,
    close_price: Decimal = Decimal("100"),
    open_price: Decimal = Decimal("99"),
    forming: bool = False,
) -> Candle:
    open_time = datetime(open_date.year, open_date.month, open_date.day, tzinfo=UTC)
    close_time = open_time + timedelta(days=1)
    if forming:
        close_time = open_time + timedelta(days=1, seconds=1)
    return Candle(
        venue="SPOT",
        symbol=symbol,
        timeframe=TimeFrame.D1,
        open_time=open_time,
        close_time=close_time,
        open_price=open_price,
        high_price=max(open_price, close_price) + Decimal("2"),
        low_price=min(open_price, close_price) - Decimal("2"),
        close_price=close_price,
        volume=Decimal("1000"),
        quote_volume=Decimal("50000000"),
        trades=500,
        taker_buy_base_volume=Decimal("500"),
        taker_buy_quote_volume=Decimal("25000000"),
    )


class _FakeKlineFetcher:
    def __init__(
        self,
        candles_by_symbol: dict[str, list[Candle]],
        *,
        reveal_after_calls: int = 0,
    ) -> None:
        self._candles_by_symbol = candles_by_symbol
        self._reveal_after_calls = reveal_after_calls
        self.calls: list[tuple[str, datetime | None, datetime | None]] = []
        self._call_count = 0

    async def get_klines(
        self,
        symbol: str,
        timeframe: TimeFrame,
        start_time: datetime | None = None,
        end_time: datetime | None = None,
        limit: int = 1000,
    ) -> list[Candle]:
        _ = timeframe
        self._call_count += 1
        self.calls.append((symbol, start_time, end_time))
        series = list(self._candles_by_symbol.get(symbol, []))
        if self._reveal_after_calls > 0 and self._call_count <= self._reveal_after_calls:
            # Omit the latest bar on early polls to simulate exchange propagation delay
            series = series[:-1]
        if start_time is not None:
            series = [c for c in series if c.open_time >= start_time]
        if end_time is not None:
            series = [c for c in series if c.open_time <= end_time]
        return series[:limit]


@pytest.mark.asyncio
async def test_t12_barrier_poller_25_symbol_pool_excludes_forming_and_enforces_900s_lag() -> None:
    rebalance_date = date(2026, 4, 15)
    origin = rebalance_date - timedelta(days=205)
    active_pool = list(DEFAULT_TRACK2_UNIVERSE)  # 25 active symbols

    candles_by_symbol: dict[str, list[Candle]] = {}
    for sym in active_pool:
        bars = [
            _make_daily_candle(sym, origin + timedelta(days=i), close_price=Decimal(100 + i))
            for i in range(205)  # ends at rebalance_date - 1 (D-1)
        ]
        # Append a forming day-D candle that MUST be excluded from closed history
        bars.append(
            _make_daily_candle(
                sym,
                rebalance_date,
                open_price=Decimal("310"),
                close_price=Decimal("315"),
                forming=True,
            ),
        )
        candles_by_symbol[sym] = bars

    # Exact lag == 900.0s -> COMPLETE
    barrier_utc = datetime(2026, 4, 15, 0, 0, 0, tzinfo=UTC)
    clock_at_900 = barrier_utc + timedelta(seconds=900.0)
    fetcher = _FakeKlineFetcher(candles_by_symbol)
    poller = Track2BarrierPoller(
        kline_fetcher=fetcher,
        warmup_days=200,
        max_lag_seconds=900.0,
        poll_interval_seconds=1.0,
        history_origin_date=origin,
        clock=lambda: clock_at_900,
    )

    result = await poller.wait_for_barrier(rebalance_date, active_pool)
    assert result.status == "COMPLETE"
    assert result.lag_seconds == pytest.approx(900.0)
    assert result.missing_symbols == ()
    assert len(result.candles_by_symbol) == 25
    for sym in active_pool:
        bars = result.candles_by_symbol[sym]
        assert len(bars) == 205
        assert bars[-1].open_time == barrier_utc - timedelta(days=1)
        assert all(c.close_time <= barrier_utc for c in bars)
        # Day-D open price MUST be extracted from the day-D candle (310), distinct from D-1 close (304)
        assert result.day_open_prices[sym] == Decimal("310")

    # Lag == 900.1s -> STALE_FAIL_CLOSED
    clock_at_900_1 = barrier_utc + timedelta(seconds=900.1)
    stale_poller = Track2BarrierPoller(
        kline_fetcher=fetcher,
        warmup_days=200,
        max_lag_seconds=900.0,
        poll_interval_seconds=1.0,
        history_origin_date=origin,
        clock=lambda: clock_at_900_1,
    )
    stale_res = await stale_poller.wait_for_barrier(rebalance_date, active_pool)
    assert stale_res.status == "STALE_FAIL_CLOSED"
    assert stale_res.lag_seconds == pytest.approx(900.1)


@pytest.mark.asyncio
async def test_t12_barrier_poller_fails_on_short_history_and_handles_cancellation() -> None:
    rebalance_date = date(2026, 4, 15)
    barrier_utc = datetime(2026, 4, 15, 0, 0, 0, tzinfo=UTC)
    origin = rebalance_date - timedelta(days=199)
    # Only 199 closed bars (< 200 required) -> advances clock past 900s -> STALE_FAIL_CLOSED
    short_bars = {
        "BTCUSDT": [_make_daily_candle("BTCUSDT", origin + timedelta(days=i)) for i in range(199)],
    }
    now_box = [barrier_utc + timedelta(seconds=10)]

    async def _advance_clock(secs: float) -> None:
        now_box[0] = now_box[0] + timedelta(seconds=secs + 500)

    poller = Track2BarrierPoller(
        kline_fetcher=_FakeKlineFetcher(short_bars),
        warmup_days=200,
        max_lag_seconds=900.0,
        poll_interval_seconds=10.0,
        history_origin_date=origin,
        clock=lambda: now_box[0],
        sleep_fn=_advance_clock,
    )
    res = await poller.wait_for_barrier(rebalance_date, ["BTCUSDT"])
    assert res.status == "STALE_FAIL_CLOSED"
    assert res.missing_symbols == ("BTCUSDT",)

    # Cancellation during sleep must propagate CancelledError cleanly
    async def _blocking_sleep(secs: float) -> None:
        _ = secs
        await asyncio.sleep(60)

    cancel_poller = Track2BarrierPoller(
        kline_fetcher=_FakeKlineFetcher(short_bars),
        warmup_days=200,
        max_lag_seconds=900.0,
        poll_interval_seconds=10.0,
        history_origin_date=origin,
        clock=lambda: barrier_utc + timedelta(seconds=1),
        sleep_fn=_blocking_sleep,
    )
    task = asyncio.create_task(cancel_poller.wait_for_barrier(rebalance_date, ["BTCUSDT"]))
    await asyncio.sleep(0.02)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task


def test_t13_two_phase_deltas_lexicographic_sell_then_buy_with_reserve() -> None:
    rebalance_date = date(2026, 4, 15)
    equity = Decimal("100000")
    prices = {
        "BTCUSDT": Decimal("60000"),
        "ETHUSDT": Decimal("3000"),
        "SOLUSDT": Decimal("150"),
    }
    holdings = {
        "ETHUSDT": Decimal("5"),  # $15,000 (0.15) -> target 0.00 -> SELL 5.0
        "BTCUSDT": Decimal("0.5"),  # $30,000 (0.30) -> target 0.20 -> SELL 0.16666666
    }
    targets = {
        "BTCUSDT": 0.20,
        "ETHUSDT": 0.00,
        "SOLUSDT": 0.12,  # wants $12,000 (80 SOL)
    }

    sells = build_sell_deltas(
        rebalance_date=rebalance_date,
        current_holdings=holdings,
        target_weights=targets,
        mark_prices=prices,
        equity_usd=equity,
    )
    # Must be strictly lexicographic: BTCUSDT before ETHUSDT
    assert [d.symbol for d in sells] == ["BTCUSDT", "ETHUSDT"]
    assert all(d.side == "SELL" and d.phase == "SELL" for d in sells)
    assert sells[0].quantity == Decimal("0.16666666")
    assert sells[1].quantity == Decimal("5")
    assert sells[0].client_order_id == track2_client_order_id(rebalance_date, "BTCUSDT", "SELL")
    assert len(sells[0].client_order_id) <= 36
    assert sells[0].decision_id == track2_decision_id(rebalance_date, "BTCUSDT", "SELL")

    # Phase 2 BUY strictly inside available_usdt minus 2% cash reserve ($2,000).
    # Simulate constrained cash ($10,000 available -> max spendable $8,000 < $12,000 desired).
    post_sell_holdings = {
        "BTCUSDT": Decimal("0.33333334"),  # ~$20,000
    }
    buys = build_buy_deltas(
        rebalance_date=rebalance_date,
        current_holdings=post_sell_holdings,
        target_weights=targets,
        mark_prices=prices,
        equity_usd=equity,
        available_usdt=Decimal("10000"),
        cash_reserve_pct=Decimal("0.02"),
        max_gross_leverage=Decimal("1.0"),
    )
    assert [d.symbol for d in buys] == ["SOLUSDT"]
    assert buys[0].side == "BUY" and buys[0].phase == "BUY"
    assert buys[0].notional_usd <= Decimal("8000")
    assert buys[0].quantity == Decimal("53.33333333")


@pytest.mark.asyncio
async def test_t13_paper_executor_fills_at_day_open_plus_10bps_fee_and_slippage() -> None:
    cfg = make_track2_sizing_config(target_vol=0.20)
    recorded_calls: list[dict[str, Any]] = []

    class _FakeRepo:
        async def record_paper_execution_tx(self, **kwargs: Any) -> dict[str, Any]:
            recorded_calls.append(kwargs)
            return {
                "executed_qty": kwargs["quantity"],
                "average_fill_price": kwargs["fill_price"],
                "fee_usd": kwargs["fee_usd"],
                "idempotent_replay": False,
            }

    executor = Track2PaperSpotExecutor(
        repository=_FakeRepo(),
        config=cfg,
        paper_session_id=uuid4(),
        portfolio_key="track2-paper-unit",
    )
    order = RebalanceOrderRecord(
        rebalance_order_id=uuid4(),
        run_id=uuid4(),
        phase="BUY",
        symbol="BTCUSDT",
        side="BUY",
        client_order_id="t2-20260415-BTCUSDT-B",
        decision_id=uuid4(),
        intended_qty=Decimal("0.5"),
        reference_price=Decimal("60000"),
    )
    day_open = Decimal("61000")
    fill_time = datetime(2026, 4, 15, 0, 0, 5, tzinfo=UTC)

    outcome = await executor.execute_order(
        order,
        rebalance_date=date(2026, 4, 15),
        execution_price=day_open,
        fill_time=fill_time,
    )

    assert outcome.status == "FILLED"
    # BTCUSDT slippage = 1.5 bps -> BUY fill = 61000 * (1 + 0.00015) = 61009.15
    expected_fill = Decimal("61009.15000000")
    expected_fee = (Decimal("0.5") * expected_fill * Decimal("0.0010")).quantize(
        Decimal("0.00000001"),
    )
    assert outcome.average_fill_price == expected_fill
    assert outcome.fee_usd == expected_fee
    assert len(recorded_calls) == 1
    assert recorded_calls[0]["fill_price"] == expected_fill


@pytest.mark.asyncio
async def test_t13_live_executor_maps_router_status_codes_without_regenerating_cid() -> None:
    updated_orders: list[tuple[UUID, str]] = []

    class _FakeRepo:
        async def update_rebalance_order(
            self,
            rebalance_order_id: UUID,
            *,
            status: str,
            executed_qty: Decimal | None = None,
            average_fill_price: Decimal | None = None,
            fee_usd: Decimal | None = None,
            last_error: str | None = None,
        ) -> None:
            _ = executed_qty, average_fill_price, fee_usd, last_error
            updated_orders.append((rebalance_order_id, status))

    class _FakeRouter:
        def __init__(self, outcome: Any) -> None:
            self._outcome = outcome
            self.requests: list[PlaceSpotOrderRequest] = []

        async def place_order(
            self,
            decision: PlaceSpotOrderRequest,
        ) -> SingleOrderPlacementResult:
            self.requests.append(decision)
            if isinstance(self._outcome, Exception):
                raise self._outcome
            return self._outcome

    def _order() -> RebalanceOrderRecord:
        return RebalanceOrderRecord(
            rebalance_order_id=uuid4(),
            run_id=uuid4(),
            phase="SELL",
            symbol="BTCUSDT",
            side="SELL",
            client_order_id="t2-20260415-BTCUSDT-S",
            decision_id=uuid4(),
            intended_qty=Decimal("0.1"),
            reference_price=Decimal("60000"),
        )

    # 1. 503 EXECUTION_AMBIGUOUS -> AMBIGUOUS (halts Phase 2)
    router_503 = _FakeRouter(RouterHTTPError(503, '{"code":"EXECUTION_AMBIGUOUS"}'))
    exec_503 = Track2LiveSpotExecutor(router_client=router_503, repository=_FakeRepo())
    o1 = _order()
    res_503 = await exec_503.execute_order(o1, rebalance_date=date(2026, 4, 15))
    assert res_503.status == "AMBIGUOUS"
    assert router_503.requests[0].client_order_id == o1.client_order_id
    assert router_503.requests[0].metadata is not None
    assert router_503.requests[0].metadata["decision_id"] == str(o1.decision_id)

    # 2. Transport / Protocol errors -> AMBIGUOUS
    for exc in (RouterTransportError("timeout"), RouterProtocolError("bad json")):
        router_err = _FakeRouter(exc)
        exec_err = Track2LiveSpotExecutor(router_client=router_err, repository=_FakeRepo())
        res_err = await exec_err.execute_order(_order(), rebalance_date=date(2026, 4, 15))
        assert res_err.status == "AMBIGUOUS"

    # 3. 423 EXECUTION_HALTED -> HALTED
    router_423 = _FakeRouter(RouterHTTPError(423, '{"code":"EXECUTION_HALTED"}'))
    exec_423 = Track2LiveSpotExecutor(router_client=router_423, repository=_FakeRepo())
    res_423 = await exec_423.execute_order(_order(), rebalance_date=date(2026, 4, 15))
    assert res_423.status == "HALTED"

    # 4. 409 IDEMPOTENCY_CONFLICT -> FAILED
    router_409 = _FakeRouter(RouterHTTPError(409, '{"code":"IDEMPOTENCY_CONFLICT"}'))
    exec_409 = Track2LiveSpotExecutor(router_client=router_409, repository=_FakeRepo())
    res_409 = await exec_409.execute_order(_order(), rebalance_date=date(2026, 4, 15))
    assert res_409.status == "FAILED"

    # 5. FILLED -> FILLED
    o5 = _order()
    router_ok = _FakeRouter(
        SingleOrderPlacementResult(
            order_id=99911,
            client_order_id=o5.client_order_id,
            symbol="BTCUSDT",
            side="SELL",
            order_type="MARKET",
            status="FILLED",
            quantity=Decimal("0.1"),
            executed_qty=Decimal("0.1"),
            average_fill_price=Decimal("60010"),
            transact_time=datetime(2026, 4, 15, 0, 0, 5, tzinfo=UTC),
            idempotent_replay=False,
        ),
    )
    exec_ok = Track2LiveSpotExecutor(router_client=router_ok, repository=_FakeRepo())
    res_ok = await exec_ok.execute_order(o5, rebalance_date=date(2026, 4, 15))
    assert res_ok.status == "FILLED"
    assert res_ok.executed_qty == Decimal("0.1")
    assert res_ok.average_fill_price == Decimal("60010")


@pytest.mark.asyncio
async def test_t13_unresolved_phase1_sell_halts_phase2_buying() -> None:
    from app.engine.track2.recovery import execute_two_phase_orders
    from app.engine.track2.repository import RebalanceRunRecord

    run_id = uuid4()
    sell_order = RebalanceOrderRecord(
        rebalance_order_id=uuid4(),
        run_id=run_id,
        phase="SELL",
        symbol="BTCUSDT",
        side="SELL",
        client_order_id="t2-20260415-BTCUSDT-S",
        decision_id=uuid4(),
        intended_qty=Decimal("0.2"),
        reference_price=Decimal("60000"),
        status="PLANNED",
    )
    run = RebalanceRunRecord(
        run_id=run_id,
        rebalance_date=date(2026, 4, 15),
        execution_mode="live",
        portfolio_key="t2-live",
        status="PLANNED",
        config_hash="abc",
        target_vol=Decimal("0.20"),
        equity_usd=Decimal("10000"),
        free_cash_usd=Decimal("1000"),
        peak_equity_usd=Decimal("10000"),
        drawdown_pct=Decimal("0"),
        trend_gross_weight=Decimal("0.9"),
        carry_weight=Decimal("0"),
        cash_weight=Decimal("0.1"),
        dd_halt_active=False,
        barrier_status="COMPLETE",
        barrier_lag_seconds=Decimal("5"),
        observed_at=datetime(2026, 4, 15, 0, 0, 5, tzinfo=UTC),
    )

    class _InMemRepo:
        def __init__(self) -> None:
            self.orders = [sell_order]
            self.run_updates: list[dict[str, Any]] = []
            self.phase2_saved = False

        async def list_run_orders(
            self,
            rid: UUID,
            *,
            phase: str | None = None,
        ) -> list[RebalanceOrderRecord]:
            _ = rid
            return [o for o in self.orders if phase is None or o.phase == phase]

        async def update_run_fields(self, rid: UUID, updates: dict[str, Any]) -> None:
            _ = rid
            self.run_updates.append(dict(updates))

        async def update_rebalance_order(
            self,
            oid: UUID,
            *,
            status: str,
            executed_qty: Decimal | None = None,
            average_fill_price: Decimal | None = None,
            fee_usd: Decimal | None = None,
            last_error: str | None = None,
        ) -> None:
            _ = executed_qty, average_fill_price, fee_usd, last_error
            self.orders = [
                RebalanceOrderRecord(**{**o.__dict__, "status": status})
                if o.rebalance_order_id == oid
                else o
                for o in self.orders
            ]

        async def save_phase_orders_and_decisions(self, *args: Any, **kwargs: Any) -> None:
            _ = args, kwargs
            self.phase2_saved = True

    class _AmbiguousRouter:
        async def place_order(self, decision: PlaceSpotOrderRequest) -> SingleOrderPlacementResult:
            _ = decision
            raise RouterHTTPError(503, '{"code":"EXECUTION_AMBIGUOUS"}')

    repo = _InMemRepo()
    executor = Track2LiveSpotExecutor(router_client=_AmbiguousRouter(), repository=repo)
    portfolio_called = False

    async def _should_not_load_portfolio() -> Any:
        nonlocal portfolio_called
        portfolio_called = True
        raise AssertionError(
            "Phase 2 portfolio refresh must not execute when Phase 1 SELL is unresolved"
        )

    summary = await execute_two_phase_orders(
        run=run,
        repository=repo,  # type: ignore[arg-type]
        executor=executor,
        portfolio_loader=_should_not_load_portfolio,
        config=make_track2_sizing_config(target_vol=0.20),
    )

    assert summary["status"] == "RECONCILING"
    assert summary["orders_ambiguous"] == 1
    assert repo.phase2_saved is False
    assert portfolio_called is False
    assert repo.run_updates[-1]["status"] == "RECONCILING"


@pytest.mark.asyncio
async def test_t12_barrier_poller_waits_until_midnight_and_retries_transient_error() -> None:
    rebalance_date = date(2026, 4, 15)
    barrier_utc = datetime(2026, 4, 15, 0, 0, 0, tzinfo=UTC)
    origin = rebalance_date - timedelta(days=205)
    bars = [
        _make_daily_candle("BTCUSDT", origin + timedelta(days=i), close_price=Decimal(100 + i))
        for i in range(205)
    ]
    bars.append(
        _make_daily_candle(
            "BTCUSDT",
            rebalance_date,
            open_price=Decimal("312"),
            close_price=Decimal("315"),
            forming=True,
        ),
    )

    class _FlakyFetcher:
        def __init__(self) -> None:
            self.calls = 0

        async def get_klines(
            self,
            symbol: str,
            timeframe: TimeFrame,
            start_time: datetime | None = None,
            end_time: datetime | None = None,
            limit: int = 1000,
        ) -> list[Candle]:
            _ = symbol, timeframe
            self.calls += 1
            if self.calls == 1:
                raise TimeoutError("transient binance timeout")
            out = list(bars)
            if start_time is not None:
                out = [c for c in out if c.open_time >= start_time]
            if end_time is not None:
                out = [c for c in out if c.open_time <= end_time]
            return out[:limit]

    # Start 5 seconds BEFORE midnight; poller must wait until 00:00 UTC before first fetch
    now_box = [barrier_utc - timedelta(seconds=5)]
    fetcher = _FlakyFetcher()

    async def _step_clock(secs: float) -> None:
        now_box[0] = now_box[0] + timedelta(seconds=secs)

    poller = Track2BarrierPoller(
        kline_fetcher=fetcher,
        warmup_days=200,
        max_lag_seconds=900.0,
        poll_interval_seconds=10.0,
        history_origin_date=origin,
        clock=lambda: now_box[0],
        sleep_fn=_step_clock,
    )
    res = await poller.wait_for_barrier(rebalance_date, ["BTCUSDT"])
    assert res.status == "COMPLETE"
    assert res.lag_seconds >= 0.0
    assert fetcher.calls == 2
    assert res.day_open_prices["BTCUSDT"] == Decimal("312")


def test_t13_scoped_ids_zero_cash_reserve_buffer_and_fresh_post_sell_marks() -> None:
    d = date(2026, 4, 15)
    c1 = track2_client_order_id(d, "BTCUSDT", "BUY", execution_mode="paper", portfolio_key="tv20")
    c2 = track2_client_order_id(d, "BTCUSDT", "BUY", execution_mode="paper", portfolio_key="tv35")
    c3 = track2_client_order_id(d, "BTCUSDT", "BUY", execution_mode="live", portfolio_key="tv20")
    assert len({c1, c2, c3}) == 3
    assert all(len(c) <= 36 for c in (c1, c2, c3))

    d1 = track2_decision_id(d, "BTCUSDT", "BUY", execution_mode="paper", portfolio_key="tv20")
    d2 = track2_decision_id(d, "BTCUSDT", "BUY", execution_mode="paper", portfolio_key="tv35")
    d3 = track2_decision_id(d, "BTCUSDT", "BUY", execution_mode="live", portfolio_key="tv20")
    assert len({d1, d2, d3}) == 3

    # Zero cash_reserve_pct with 20 bps fee+slippage buffer keeps total cost <= available_usdt
    buys = build_buy_deltas(
        rebalance_date=d,
        current_holdings={},
        target_weights={"BTCUSDT": 0.5, "ETHUSDT": 0.5},
        mark_prices={"BTCUSDT": Decimal("60000"), "ETHUSDT": Decimal("3000")},
        equity_usd=Decimal("10000"),
        available_usdt=Decimal("10000"),
        cash_reserve_pct=Decimal("0"),
        fee_slippage_buffer_rate=Decimal("0.0020"),
    )
    cfg = make_track2_sizing_config(target_vol=0.20)
    worst_cost = Decimal("0")
    for b in buys:
        slip = Decimal(str(cfg.spot_slippage_bps_for(b.symbol))) / Decimal("10000")
        fill_px = b.reference_price * (Decimal("1") + slip)
        worst_cost += b.quantity * fill_px * Decimal("1.0010")
    assert worst_cost <= Decimal("10000")


@pytest.mark.asyncio
async def test_t13_live_5xx_ambiguous_423_breaks_loop_409_terminal_failed_and_fresh_marks() -> None:
    from app.engine.track2.portfolio import PortfolioState
    from app.engine.track2.recovery import execute_two_phase_orders
    from app.engine.track2.repository import RebalanceRunRecord, TargetWeightRecord

    # 1. HTTP 500/502/504 -> AMBIGUOUS
    for status_code in (500, 502, 504):

        class _ErrRepo:
            async def update_rebalance_order(self, *args: Any, **kwargs: Any) -> None:
                _ = args, kwargs

        class _ErrRouter:
            def __init__(self, sc: int) -> None:
                self._sc = sc

            async def place_order(
                self, decision: PlaceSpotOrderRequest
            ) -> SingleOrderPlacementResult:
                _ = decision
                raise RouterHTTPError(self._sc, "upstream gateway error")

        ex = Track2LiveSpotExecutor(router_client=_ErrRouter(status_code), repository=_ErrRepo())
        ord_rec = RebalanceOrderRecord(
            rebalance_order_id=uuid4(),
            run_id=uuid4(),
            phase="BUY",
            symbol="BTCUSDT",
            side="BUY",
            client_order_id="t2-20260415-BTCUSDT-B",
            decision_id=uuid4(),
            intended_qty=Decimal("0.1"),
            reference_price=Decimal("60000"),
        )
        out = await ex.execute_order(ord_rec, rebalance_date=date(2026, 4, 15))
        assert out.status == "AMBIGUOUS"

    # 2. HTTP 423 breaks loop immediately (does not submit 2nd order) and keeps 1st PLANNED
    run_id = uuid4()
    o1 = RebalanceOrderRecord(
        rebalance_order_id=uuid4(),
        run_id=run_id,
        phase="SELL",
        symbol="BTCUSDT",
        side="SELL",
        client_order_id="t2-20260415-BTCUSDT-S",
        decision_id=uuid4(),
        intended_qty=Decimal("0.1"),
        reference_price=Decimal("60000"),
        status="PLANNED",
    )
    o2 = RebalanceOrderRecord(
        rebalance_order_id=uuid4(),
        run_id=run_id,
        phase="SELL",
        symbol="ETHUSDT",
        side="SELL",
        client_order_id="t2-20260415-ETHUSDT-S",
        decision_id=uuid4(),
        intended_qty=Decimal("1"),
        reference_price=Decimal("3000"),
        status="PLANNED",
    )
    base_run = RebalanceRunRecord(
        run_id=run_id,
        rebalance_date=date(2026, 4, 15),
        execution_mode="live",
        portfolio_key="t2-live",
        status="PLANNED",
        config_hash="abc",
        target_vol=Decimal("0.20"),
        equity_usd=Decimal("10000"),
        free_cash_usd=Decimal("1000"),
        peak_equity_usd=Decimal("10000"),
        drawdown_pct=Decimal("0"),
        trend_gross_weight=Decimal("0.9"),
        carry_weight=Decimal("0"),
        cash_weight=Decimal("0.1"),
        dd_halt_active=False,
        barrier_status="COMPLETE",
        barrier_lag_seconds=Decimal("5"),
        observed_at=datetime(2026, 4, 15, 0, 0, 5, tzinfo=UTC),
    )

    class _MemRepo:
        def __init__(self, orders: list[RebalanceOrderRecord]) -> None:
            self.orders = list(orders)
            self.last_status = "PLANNED"
            self.saved_phase_orders: list[RebalanceOrderRecord] = []

        async def list_run_orders(
            self,
            rid: UUID,
            *,
            phase: str | None = None,
        ) -> list[RebalanceOrderRecord]:
            _ = rid
            return [o for o in self.orders if phase is None or o.phase == phase]

        async def update_run_fields(self, rid: UUID, updates: dict[str, Any]) -> None:
            _ = rid
            if "status" in updates:
                self.last_status = str(updates["status"])

        async def update_rebalance_order(
            self,
            oid: UUID,
            *,
            status: str,
            executed_qty: Decimal | None = None,
            average_fill_price: Decimal | None = None,
            fee_usd: Decimal | None = None,
            last_error: str | None = None,
        ) -> None:
            _ = executed_qty, average_fill_price, fee_usd, last_error
            self.orders = [
                RebalanceOrderRecord(**{**o.__dict__, "status": status})
                if o.rebalance_order_id == oid
                else o
                for o in self.orders
            ]

        async def load_target_weights(self, rid: UUID) -> list[TargetWeightRecord]:
            _ = rid
            return [
                TargetWeightRecord(
                    rebalance_date=date(2026, 4, 15),
                    symbol="SOLUSDT",
                    is_core=False,
                    is_selected_top15=True,
                    avg_30d_quote_vol_usd=Decimal("50000000"),
                    liquidity_rank=1,
                    trend_score=Decimal("1"),
                    effective_vol=Decimal("0.5"),
                    raw_target_weight=Decimal("0.12"),
                    buffered_target_weight=Decimal("0.12"),
                    risk_adjusted_target_weight=Decimal("0.12"),
                    pre_trade_weight=Decimal("0"),
                    post_trade_weight=Decimal("0"),
                    held_qty=Decimal("0"),
                    mark_price=Decimal("100"),
                    health_status="HEALTHY",
                    delisting_flag=False,
                    action="BUY",
                ),
            ]

        async def save_phase_orders_and_decisions(
            self,
            rid: UUID,
            *,
            orders: list[RebalanceOrderRecord],
            decisions: list[Any],
            new_run_status: str | None = None,
        ) -> None:
            _ = rid, decisions, new_run_status
            self.saved_phase_orders.extend(orders)
            self.orders.extend(orders)

    calls_423: list[str] = []

    class _HaltedRouter:
        async def place_order(self, decision: PlaceSpotOrderRequest) -> SingleOrderPlacementResult:
            calls_423.append(decision.symbol)
            raise RouterHTTPError(423, '{"code":"EXECUTION_HALTED"}')

    repo_423 = _MemRepo([o1, o2])
    res_423 = await execute_two_phase_orders(
        run=base_run,
        repository=repo_423,  # type: ignore[arg-type]
        executor=Track2LiveSpotExecutor(router_client=_HaltedRouter(), repository=repo_423),
        portfolio_loader=lambda **_: None,  # type: ignore[arg-type, return-value]
        config=make_track2_sizing_config(target_vol=0.20),
    )
    assert calls_423 == ["BTCUSDT"]  # Broke immediately on 423 without calling ETHUSDT
    assert res_423["status"] == "RECONCILING"
    assert repo_423.orders[0].status == "PLANNED"

    # 3. HTTP 409 transitions run to terminal FAILED (not stuck RECONCILING) and won't re-POST
    calls_409: list[str] = []

    class _ConflictRouter:
        async def place_order(self, decision: PlaceSpotOrderRequest) -> SingleOrderPlacementResult:
            calls_409.append(decision.symbol)
            raise RouterHTTPError(409, '{"code":"IDEMPOTENCY_CONFLICT"}')

    repo_409 = _MemRepo([o1])
    res_409 = await execute_two_phase_orders(
        run=base_run,
        repository=repo_409,  # type: ignore[arg-type]
        executor=Track2LiveSpotExecutor(router_client=_ConflictRouter(), repository=repo_409),
        portfolio_loader=lambda **_: None,  # type: ignore[arg-type, return-value]
        config=make_track2_sizing_config(target_vol=0.20),
    )
    assert res_409["status"] == "FAILED"
    assert repo_409.last_status == "FAILED"
    # Second pass must NOT re-submit the definitively FAILED order
    res_409_retry = await execute_two_phase_orders(
        run=base_run,
        repository=repo_409,  # type: ignore[arg-type]
        executor=Track2LiveSpotExecutor(router_client=_ConflictRouter(), repository=repo_409),
        portfolio_loader=lambda **_: None,  # type: ignore[arg-type, return-value]
        config=make_track2_sizing_config(target_vol=0.20),
    )
    assert calls_409 == ["BTCUSDT"]
    assert res_409_retry["status"] == "FAILED"

    # 4. Phase 2 BUY preserves fresh post-SELL refreshed.marks instead of stale execution_prices
    repo_marks = _MemRepo([])

    async def _fresh_loader(**kwargs: Any) -> PortfolioState:
        _ = kwargs
        return PortfolioState(
            execution_mode="live",
            portfolio_key="t2-live",
            paper_session_id=None,
            equity_usd=Decimal("10000"),
            free_cash_usd=Decimal("10000"),
            holdings={},
            marks={"SOLUSDT": Decimal("200")},  # Fresh post-SELL mark = $200 (vs stale $100)
            weights={},
            unpriced_assets=(),
            observed_at=datetime(2026, 4, 15, 0, 0, 10, tzinfo=UTC),
        )

    await execute_two_phase_orders(
        run=base_run,
        repository=repo_marks,  # type: ignore[arg-type]
        executor=Track2LiveSpotExecutor(router_client=_HaltedRouter(), repository=repo_marks),
        portfolio_loader=_fresh_loader,
        config=make_track2_sizing_config(target_vol=0.20),
        execution_prices={"SOLUSDT": Decimal("100")},  # Stale pre-SELL mark
    )
    assert len(repo_marks.saved_phase_orders) == 1
    assert repo_marks.saved_phase_orders[0].reference_price == Decimal("200")
