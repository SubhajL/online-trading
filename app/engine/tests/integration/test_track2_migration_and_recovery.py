"""Real-TimescaleDB integration tests for migration 044, crash recovery, and correlation (T15)."""

from __future__ import annotations

import asyncio
from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
import os
from pathlib import Path
from typing import Any
from urllib.parse import urlparse
from uuid import UUID, uuid4

import asyncpg
import pytest

from app.engine.adapters.db.connection_pool import ConnectionPool, DBConfig
from app.engine.adapters.db.migrations import MigrationRunner
from app.engine.adapters.db.timescale_adapter import TimescaleDBAdapter
from app.engine.bus import create_event_bus
from app.engine.contracts.contract_publisher import ContractPublisher
from app.engine.models import Candle, OrderUpdate, OrderUpdateEvent, TimeFrame
from app.engine.track2.barrier_poller import Track2BarrierPoller
from app.engine.track2.config import DEFAULT_TRACK2_UNIVERSE, make_track2_sizing_config
from app.engine.track2.executor import (
    Track2PaperSpotExecutor,
    track2_client_order_id,
    track2_decision_id,
)
from app.engine.track2.repository import Track2Repository
from app.engine.track2.service import Track2Service

REPO_ROOT = Path(__file__).resolve().parents[4]
MIGRATIONS_DIR = REPO_ROOT / "db" / "migrations"


def _require_test_database_url() -> str:
    dsn = os.environ.get("TEST_DATABASE_URL", "").strip()
    if not dsn:
        pytest.fail("TEST_DATABASE_URL is required for non-skipped Track 2 integration tests")
    return dsn


def _parse_db_config(dsn: str) -> DBConfig:
    parsed = urlparse(dsn)
    assert parsed.hostname and parsed.port and parsed.username and parsed.path
    return DBConfig(
        host=parsed.hostname,
        port=parsed.port,
        database=parsed.path.lstrip("/"),
        username=parsed.username,
        password=parsed.password or "",
    )


def _trading_user_dsn(admin_dsn: str) -> str:
    parsed = urlparse(admin_dsn)
    return (
        f"postgresql://trading_user:trading_password@{parsed.hostname}:{parsed.port}{parsed.path}"
    )


class _SyntheticMarketFeed:
    """Provides deterministic 210-day uptrend OHLCV bars + exchangeInfo for 25 symbols."""

    def __init__(self, rebalance_date: date, origin: date) -> None:
        self._rebalance_date = rebalance_date
        self._origin = origin
        self._symbols = list(DEFAULT_TRACK2_UNIVERSE)

    async def get_exchange_info(self, symbol: str | None = None) -> dict[str, Any]:
        _ = symbol
        return {
            "symbols": [
                {
                    "symbol": sym,
                    "status": "TRADING",
                    "isSpotTradingAllowed": True,
                }
                for sym in self._symbols
            ],
        }

    async def get_klines(
        self,
        symbol: str,
        timeframe: TimeFrame,
        start_time: datetime | None = None,
        end_time: datetime | None = None,
        limit: int = 1000,
    ) -> list[Candle]:
        _ = timeframe
        idx = self._symbols.index(symbol)
        base = Decimal("100") + Decimal(idx * 25)
        days = (self._rebalance_date - self._origin).days
        out: list[Candle] = []
        for d in range(days):
            bar_date = self._origin + timedelta(days=d)
            open_time = datetime(bar_date.year, bar_date.month, bar_date.day, tzinfo=UTC)
            close_time = open_time + timedelta(days=1)
            # Clear steady uptrend with small oscillation so NW t-stat > 0 and vol > 0
            wiggle = Decimal("0.5") if d % 2 == 0 else Decimal("-0.2")
            close_p = (base * (Decimal("1") + Decimal(d) * Decimal("0.004")) + wiggle).quantize(
                Decimal("0.00000001"),
            )
            open_p = (close_p - Decimal("0.3")).quantize(Decimal("0.00000001"))
            candle = Candle(
                venue="SPOT",
                symbol=symbol,
                timeframe=TimeFrame.D1,
                open_time=open_time,
                close_time=close_time,
                open_price=open_p,
                high_price=close_p + Decimal("2.0"),
                low_price=open_p - Decimal("2.0"),
                close_price=close_p,
                volume=Decimal("100000"),
                quote_volume=Decimal(str(80_000_000 - idx * 1_500_000)),
                trades=5000,
                taker_buy_base_volume=Decimal("55000"),
                taker_buy_quote_volume=Decimal("40000000"),
            )
            if start_time is not None and candle.open_time < start_time:
                continue
            if end_time is not None and candle.open_time > end_time:
                continue
            out.append(candle)
        return out[:limit]


class _CrashInjectingPaperExecutor(Track2PaperSpotExecutor):
    """Raises once after executing `crash_after_orders` orders to simulate process crash."""

    def __init__(self, *args: Any, crash_after_orders: int, **kwargs: Any) -> None:
        super().__init__(*args, **kwargs)
        self._crash_after_orders = crash_after_orders
        self._executed_count = 0

    async def execute_order(self, *args: Any, **kwargs: Any) -> Any:
        res = await super().execute_order(*args, **kwargs)
        self._executed_count += 1
        if self._executed_count == self._crash_after_orders:
            raise RuntimeError("Injected mid-run crash")
        return res


@pytest.mark.integration
@pytest.mark.asyncio
async def test_t15_migration_044_idempotency_positions_fixes_and_trading_user_grants() -> None:
    admin_dsn = _require_test_database_url()
    cfg = _parse_db_config(admin_dsn)

    # 1. Upgrade 000..043 -> 044 via MigrationRunner
    pool = ConnectionPool(cfg)
    await pool.initialize()
    try:
        runner = MigrationRunner(pool, MIGRATIONS_DIR)
        _, v43 = await runner.migrate_to_version(target_version=43)
        assert v43 >= 43
        _, v44 = await runner.migrate_to_version(target_version=44)
        assert v44 == 44

        # 2. Execute raw 044 SQL directly a SECOND time to prove true DDL idempotency
        sql_044 = (MIGRATIONS_DIR / "044_track2_portfolio.sql").read_text()
        async with pool.acquire() as conn:
            await conn.execute(sql_044)
            await conn.execute(sql_044)
    finally:
        await pool.close()

    # 3. Verify as trading_user: all 5 tables accessible, fractional PnL fill succeeds,
    #    AND closing a Spot position to size = 0 persists cleanly while size < 0 is rejected.
    tu_conn = await asyncpg.connect(_trading_user_dsn(admin_dsn))
    try:
        for table in (
            "router_single_order_reservations",
            "track2_paper_sessions",
            "track2_rebalance_runs",
            "track2_target_weights",
            "track2_rebalance_orders",
            "paper_orders",
            "paper_positions",
            "paper_fills",
        ):
            cnt = await tu_conn.fetchval(f"SELECT COUNT(*) FROM {table}")
            assert cnt >= 0

        pos_id = uuid4()
        now = datetime.now(UTC)
        # Fractional fill rounding: (65000.01 - 65000.00) * 0.00010001 = 0.0000010001 -> ROUND(..., 8) = 0.00000100
        await tu_conn.execute(
            """
            INSERT INTO positions (
                position_id, venue, symbol, side, size, entry_price, current_price,
                unrealized_pnl, realized_pnl, margin_used, leverage, opened_at, updated_at, is_active
            ) VALUES (
                $1, 'SPOT', 'T2TESTUSDT', 'BUY', 0.00010001, 65000.00000000, 65000.01000000,
                0.00000100, 0, 6.50065000, 1.00, $2, $2, TRUE
            )
            """,
            pos_id,
            now,
        )

        # Full Spot exit closing position to size = 0 MUST succeed (chk_positions_size_positive dropped)
        await tu_conn.execute(
            """
            UPDATE positions
               SET size = 0,
                   unrealized_pnl = 0,
                   is_active = FALSE,
                   closed_at = $2,
                   updated_at = $2
             WHERE position_id = $1
            """,
            pos_id,
            now,
        )

        # Negative size MUST still be rejected by positions_size_check (size >= 0)
        with pytest.raises(asyncpg.CheckViolationError):
            await tu_conn.execute(
                """
                UPDATE positions
                   SET size = -0.01,
                       unrealized_pnl = ROUND((current_price - entry_price) * -0.01, 8)
                 WHERE position_id = $1
                """,
                pos_id,
            )

        await tu_conn.execute("DELETE FROM positions WHERE position_id = $1", pos_id)
    finally:
        await tu_conn.close()


@pytest.mark.integration
@pytest.mark.asyncio
async def test_t15_paper_isolation_crash_recovery_and_contract_publisher_correlation() -> None:
    admin_dsn = _require_test_database_url()
    cfg = _parse_db_config(admin_dsn)

    # Ensure 044 is applied
    pool = ConnectionPool(cfg)
    await pool.initialize()
    try:
        runner = MigrationRunner(pool, MIGRATIONS_DIR)
        await runner.migrate_to_version(target_version=44)
    finally:
        await pool.close()

    adapter = TimescaleDBAdapter(
        host=cfg.host,
        port=cfg.port,
        database=cfg.database,
        username=cfg.username,
        password=cfg.password,
    )
    await adapter.initialize()
    try:
        portfolio_key = f"t2-it-{uuid4().hex[:8]}"
        legacy_symbol = "LEGACYBTC"
        legacy_session_id = uuid4()

        # Clean up any leftover synthetic rows from prior integration runs on the same DB
        async with adapter.get_write_connection() as conn:
            await conn.execute(
                "DELETE FROM paper_fills WHERE order_id IN ("
                "SELECT id FROM paper_orders WHERE client_order_id LIKE 't2-2026041%'"
                ")",
            )
            await conn.execute(
                "DELETE FROM paper_orders WHERE client_order_id LIKE 't2-2026041%'",
            )
            await conn.execute(
                "DELETE FROM paper_positions WHERE paper_session_id IN ("
                "SELECT paper_session_id FROM track2_paper_sessions WHERE portfolio_key LIKE 't2-it-%'"
                ")",
            )
            await conn.execute(
                "DELETE FROM track2_rebalance_runs WHERE portfolio_key LIKE 't2-it-%'",
            )
            await conn.execute(
                "DELETE FROM track2_paper_sessions WHERE portfolio_key LIKE 't2-it-%'",
            )
            await conn.execute(
                "DELETE FROM orders WHERE client_order_id LIKE 't2-2026041%'",
            )
            await conn.execute(
                "DELETE FROM trading_decisions WHERE reasoning LIKE 'track2_sleeve_a:%'",
            )

        # Seed a legacy paper_positions row that Track 2 MUST NEVER touch
        async with adapter.get_write_connection() as conn:
            await conn.execute(
                """
                INSERT INTO paper_positions (
                    symbol, side, quantity, entry_price, mark_price, paper_session_id, opened_at
                ) VALUES ($1, 'LONG', 2.50000000, 50000.00000000, 51000.00000000, $2, NOW())
                """,
                legacy_symbol,
                legacy_session_id,
            )

        config = make_track2_sizing_config(target_vol=0.20)
        rebalance_d1 = date(2026, 4, 15)
        origin = rebalance_d1 - timedelta(days=205)
        feed_d1 = _SyntheticMarketFeed(rebalance_d1, origin)

        repo = Track2Repository(adapter)
        session = await repo.get_or_create_paper_session(
            portfolio_key=portfolio_key,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
        )

        # Day 1: Crash after 1st BUY order -> competing fresh engine resumes and completes with 0 duplicates
        barrier_d1_utc = datetime(2026, 4, 15, 0, 0, 30, tzinfo=UTC)
        poller_d1 = Track2BarrierPoller(
            kline_fetcher=feed_d1,
            repository=repo,
            warmup_days=200,
            max_lag_seconds=900.0,
            history_origin_date=origin,
            clock=lambda: barrier_d1_utc,
        )
        crashing_buy_exec = _CrashInjectingPaperExecutor(
            repository=repo,
            config=config,
            paper_session_id=session.paper_session_id,
            portfolio_key=portfolio_key,
            crash_after_orders=1,
        )
        svc_crash_buy = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=poller_d1,
            rest_client=feed_d1,
            executor=crashing_buy_exec,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            clock=lambda: barrier_d1_utc,
        )
        with pytest.raises(RuntimeError, match="Injected mid-run crash"):
            await svc_crash_buy.run_daily_rebalance(rebalance_d1)

        # Competing engine instance resumes Day 1 cleanly
        clean_exec = Track2PaperSpotExecutor(
            repository=repo,
            config=config,
            paper_session_id=session.paper_session_id,
            portfolio_key=portfolio_key,
        )
        svc_resume = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=poller_d1,
            rest_client=feed_d1,
            executor=clean_exec,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            clock=lambda: barrier_d1_utc,
        )
        rep_d1 = await svc_resume.run_daily_rebalance(rebalance_d1)
        assert rep_d1.status == "COMPLETED"
        assert rep_d1.orders_filled > 1

        # Re-running Day 1 again is a strict idempotent no-op
        rep_d1_again = await svc_resume.run_daily_rebalance(rebalance_d1)
        assert rep_d1_again.status == "COMPLETED"

        # Verify 0 duplicate paper_orders for Day 1
        async with adapter.get_read_connection() as conn:
            d1_orders = await conn.fetch(
                "SELECT client_order_id FROM paper_orders WHERE paper_session_id = $1",
                session.paper_session_id,
            )
            cids = [r["client_order_id"] for r in d1_orders]
            assert len(cids) == len(set(cids))

        # Day 2: Force-exit two held symbols so SELL phase has >= 2 orders; crash after 1st SELL -> resume
        held_after_d1 = await repo.load_paper_positions(session.paper_session_id)
        held_syms = sorted(held_after_d1.keys())
        assert len(held_syms) >= 2
        forced_exits = frozenset(held_syms[:2])

        rebalance_d2 = date(2026, 4, 16)
        barrier_d2_utc = datetime(2026, 4, 16, 0, 0, 30, tzinfo=UTC)
        feed_d2 = _SyntheticMarketFeed(rebalance_d2, origin)
        poller_d2 = Track2BarrierPoller(
            kline_fetcher=feed_d2,
            repository=repo,
            warmup_days=200,
            max_lag_seconds=900.0,
            history_origin_date=origin,
            clock=lambda: barrier_d2_utc,
        )
        crashing_sell_exec = _CrashInjectingPaperExecutor(
            repository=repo,
            config=config,
            paper_session_id=session.paper_session_id,
            portfolio_key=portfolio_key,
            crash_after_orders=1,
        )
        svc_crash_sell = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=poller_d2,
            rest_client=feed_d2,
            executor=crashing_sell_exec,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            force_exit_symbols=forced_exits,
            clock=lambda: barrier_d2_utc,
        )
        with pytest.raises(RuntimeError, match="Injected mid-run crash"):
            await svc_crash_sell.run_daily_rebalance(rebalance_d2)

        svc_resume_d2 = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=poller_d2,
            rest_client=feed_d2,
            executor=clean_exec,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            force_exit_symbols=forced_exits,
            clock=lambda: barrier_d2_utc,
        )
        rep_d2 = await svc_resume_d2.run_daily_rebalance(rebalance_d2)
        assert rep_d2.status == "COMPLETED"
        held_after_d2 = await repo.load_paper_positions(session.paper_session_id)
        for sym in forced_exits:
            assert held_after_d2.get(sym, Decimal("0")) == Decimal("0")

        # Verify legacy paper_positions row was completely untouched
        async with adapter.get_read_connection() as conn:
            legacy_qty = await conn.fetchval(
                "SELECT quantity FROM paper_positions WHERE symbol = $1 AND paper_session_id = $2",
                legacy_symbol,
                legacy_session_id,
            )
            assert legacy_qty == Decimal("2.50000000")

        # 4. Verify trading_decisions + orders.decision_id DB hydration -> ContractPublisher emits order_update.v1
        sample_sym = held_syms[0]
        sample_cid = track2_client_order_id(
            rebalance_d1,
            sample_sym,
            "BUY",
            execution_mode="paper",
            portfolio_key=portfolio_key,
        )
        sample_did: UUID = track2_decision_id(
            rebalance_d1,
            sample_sym,
            "BUY",
            execution_mode="paper",
            portfolio_key=portfolio_key,
        )
        async with adapter.get_write_connection() as conn:
            dec_exists = await conn.fetchval(
                "SELECT EXISTS(SELECT 1 FROM trading_decisions WHERE decision_id = $1)",
                sample_did,
            )
            assert dec_exists is True
            # Simulate Router persisting orders row with decision_id (as S2 OrderRepo does)
            await conn.execute(
                """
                INSERT INTO orders (
                    client_order_id, venue, symbol, side, type, quantity, time_in_force,
                    status, filled_quantity, average_fill_price, created_at, decision_id,
                    reduce_only, close_position
                ) VALUES (
                    $1, 'SPOT', $2, 'BUY', 'MARKET', 0.1, 'GTC',
                    'FILLED', 0.1, 150.0, NOW(), $3, FALSE, FALSE
                )
                ON CONFLICT (venue, client_order_id) DO UPDATE SET decision_id = EXCLUDED.decision_id
                """,
                sample_cid,
                sample_sym,
                sample_did,
            )

        # Hydrate from DB (as main.py /internal/order_update does when correlation cache is cleared)
        hydrated = await adapter.get_order_by_client_order_id(
            client_order_id=sample_cid,
            venue="SPOT",
        )
        assert hydrated is not None
        assert str(hydrated["decision_id"]) == str(sample_did)

        published: list[tuple[str, dict[str, Any]]] = []

        class _FakeRedis:
            async def publish(self, channel: str, message: Any) -> int:
                published.append((channel, message))
                return 1

        bus = create_event_bus()
        await bus.start()
        publisher = ContractPublisher(bus=bus, redis=_FakeRedis(), smc_enabled=False)
        await publisher.start()
        try:
            event = OrderUpdateEvent(
                timestamp=datetime.now(UTC),
                symbol=sample_sym,
                metadata={"decision_id": str(hydrated["decision_id"]), "venue": "SPOT"},
                update=OrderUpdate(
                    event_type="ORDER_UPDATE",
                    symbol=sample_sym,
                    order_id=777123,
                    client_order_id=sample_cid,
                    status="FILLED",
                    side="BUY",
                    order_type="MARKET",
                    quantity=Decimal("0.1"),
                    executed_qty=Decimal("0.1"),
                    average_fill_price=Decimal("150.0"),
                    venue="SPOT",
                ),
            )
            await bus.publish(event)
            # Allow event bus dispatch to deliver to ContractPublisher subscriber
            for _ in range(20):
                if published:
                    break
                await asyncio.sleep(0.02)
            assert len(published) == 1
            channel, payload = published[0]
            assert channel == "engine:order_update.v1"
            assert payload["decision_id"] == str(sample_did)
            assert payload["client_order_id"] == sample_cid
            assert payload["status"] == "filled"
        finally:
            await publisher.stop()
            await bus.stop()

        # 5. Parallel paper portfolio on the SAME rebalance_date succeeds with 0 collisions (HIGH-3/M1)
        portfolio_key_2 = f"t2-it-b-{uuid4().hex[:8]}"
        session_2 = await repo.get_or_create_paper_session(
            portfolio_key=portfolio_key_2,
            starting_balance_usd=Decimal("50000"),
            history_origin_date=origin,
        )
        exec_2 = Track2PaperSpotExecutor(
            repository=repo,
            config=config,
            paper_session_id=session_2.paper_session_id,
            portfolio_key=portfolio_key_2,
        )
        svc_2 = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key_2,
            repository=repo,
            barrier_poller=poller_d1,
            rest_client=feed_d1,
            executor=exec_2,
            starting_balance_usd=Decimal("50000"),
            history_origin_date=origin,
            clock=lambda: barrier_d1_utc,
        )
        rep_p2 = await svc_2.run_daily_rebalance(rebalance_d1)
        assert rep_p2.status == "COMPLETED"
        assert rep_p2.orders_filled > 0

        # 6. Day 3: Held symbol becomes NON_TRADABLE_STRANDED (absent from klines/exchangeInfo)
        #    AND another held symbol becomes FORCE_EXIT_TRADABLE with short (<200d) history ->
        #    rebalance MUST complete, preserving stranded holding and force-exiting the tradable one!
        held_d2_syms = sorted(k for k, v in held_after_d2.items() if v > Decimal("0"))
        assert len(held_d2_syms) >= 2
        stranded_sym = held_d2_syms[0]
        short_exit_sym = held_d2_syms[1]
        rebalance_d3 = date(2026, 4, 17)
        barrier_d3_utc = datetime(2026, 4, 17, 0, 0, 30, tzinfo=UTC)
        base_feed_d3 = _SyntheticMarketFeed(rebalance_d3, origin)

        class _StrandedAndShortExitFeed:
            async def get_exchange_info(self, symbol: str | None = None) -> dict[str, Any]:
                info = await base_feed_d3.get_exchange_info(symbol)
                for entry in info["symbols"]:
                    if entry["symbol"] == stranded_sym:
                        entry["status"] = "BREAK"
                    elif entry["symbol"] == short_exit_sym:
                        entry["tags"] = ["Monitoring"]
                return info

            async def get_klines(
                self,
                symbol: str,
                timeframe: TimeFrame,
                start_time: datetime | None = None,
                end_time: datetime | None = None,
                limit: int = 1000,
            ) -> list[Candle]:
                if symbol == stranded_sym:
                    return []
                bars = await base_feed_d3.get_klines(
                    symbol,
                    timeframe,
                    start_time=start_time,
                    end_time=end_time,
                    limit=limit,
                )
                if symbol == short_exit_sym:
                    # Only 30 bars (< 200d) — must NOT block urgent forced exit!
                    return bars[-30:]
                return bars

        feed_d3 = _StrandedAndShortExitFeed()
        poller_d3 = Track2BarrierPoller(
            kline_fetcher=feed_d3,
            repository=repo,
            warmup_days=200,
            max_lag_seconds=900.0,
            history_origin_date=origin,
            clock=lambda: barrier_d3_utc,
        )
        svc_d3 = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=poller_d3,
            rest_client=feed_d3,
            executor=clean_exec,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            clock=lambda: barrier_d3_utc,
        )
        rep_d3 = await svc_d3.run_daily_rebalance(rebalance_d3)
        assert rep_d3.status == "COMPLETED"
        assert stranded_sym in rep_d3.stranded_symbols
        assert short_exit_sym in rep_d3.forced_exit_symbols
        held_after_d3 = await repo.load_paper_positions(session.paper_session_id)
        assert held_after_d3.get(stranded_sym, Decimal("0")) > Decimal("0")
        assert held_after_d3.get(short_exit_sym, Decimal("0")) == Decimal("0")

        # 7. Prior-day RECONCILING run blocks next-day rebalance even when next-day PREPARING exists (C1)
        rebalance_d4 = date(2026, 4, 18)
        rebalance_d5 = date(2026, 4, 19)
        async with adapter.get_write_connection() as conn:
            d4_run_id = uuid4()
            d4_did = track2_decision_id(
                rebalance_d4,
                "BTCUSDT",
                "SELL",
                execution_mode="paper",
                portfolio_key=portfolio_key,
            )
            await conn.execute(
                """
                INSERT INTO trading_decisions (
                    decision_id, timestamp, symbol, action, entry_price, quantity,
                    order_type, confidence, reasoning, venue
                ) VALUES ($1, NOW(), 'BTCUSDT', 'SELL', 60000, 0.1, 'MARKET', 1.0, 'track2_sleeve_a:test', 'SPOT')
                ON CONFLICT (decision_id) DO NOTHING
                """,
                d4_did,
            )
            await conn.execute(
                """
                INSERT INTO track2_rebalance_runs (
                    run_id, rebalance_date, execution_mode, portfolio_key, status,
                    config_hash, target_vol, equity_usd, free_cash_usd, peak_equity_usd,
                    drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
                    dd_halt_active, barrier_status, barrier_lag_seconds, observed_at
                ) VALUES (
                    $1, $2, 'paper', $3, 'RECONCILING',
                    'h', 0.20, 100000, 10000, 100000,
                    0, 0.9, 0, 0.1,
                    FALSE, 'COMPLETE', 1, NOW()
                )
                """,
                d4_run_id,
                rebalance_d4,
                portfolio_key,
            )
            await conn.execute(
                """
                INSERT INTO track2_rebalance_orders (
                    rebalance_order_id, run_id, phase, symbol, side, client_order_id,
                    decision_id, intended_qty, reference_price, status
                ) VALUES ($1, $2, 'SELL', 'BTCUSDT', 'SELL', $3, $4, 0.1, 60000, 'AMBIGUOUS')
                """,
                uuid4(),
                d4_run_id,
                track2_client_order_id(
                    rebalance_d4,
                    "BTCUSDT",
                    "SELL",
                    execution_mode="paper",
                    portfolio_key=portfolio_key,
                ),
                d4_did,
            )
            # Also seed an orphaned Day-5 PREPARING row to confirm it does NOT hide Day-4 RECONCILING
            await conn.execute(
                """
                INSERT INTO track2_rebalance_runs (
                    run_id, rebalance_date, execution_mode, portfolio_key, status,
                    config_hash, target_vol, equity_usd, free_cash_usd, peak_equity_usd,
                    drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
                    dd_halt_active, barrier_status, barrier_lag_seconds, observed_at
                ) VALUES (
                    $1, $2, 'paper', $3, 'PREPARING',
                    'h', 0.20, 0, 0, 0,
                    0, 0, 0, 1,
                    FALSE, 'COMPLETE', 0, NOW()
                )
                """,
                uuid4(),
                rebalance_d5,
                portfolio_key,
            )

        class _StillAmbiguousExec:
            async def execute_order(self, order: Any, **kwargs: Any) -> Any:
                _ = kwargs
                from app.engine.track2.executor import OrderExecutionOutcome

                return OrderExecutionOutcome(
                    client_order_id=order.client_order_id,
                    symbol=order.symbol,
                    side=order.side,
                    status="AMBIGUOUS",
                    executed_qty=Decimal("0"),
                    average_fill_price=None,
                    fee_usd=Decimal("0"),
                    error="still reconciling",
                )

        svc_blocked = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=poller_d3,
            rest_client=feed_d3,
            executor=_StillAmbiguousExec(),
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            clock=lambda: datetime(2026, 4, 19, 0, 0, 30, tzinfo=UTC),
        )
        # recover_pending_runs() must find Day 4 even with Day 5 PREPARING present
        rec_rep = await svc_blocked.recover_pending_runs()
        assert rec_rep is not None
        assert rec_rep.rebalance_date == rebalance_d4
        assert rec_rep.status == "RECONCILING"

        # run_daily_rebalance(Day 5) must fail closed because Day 4 remains RECONCILING
        with pytest.raises(RuntimeError, match="Prior incomplete run"):
            await svc_blocked.run_daily_rebalance(rebalance_d5)

        # Clean up Day 4/5 synthetic rows and verify STALE_FAIL_CLOSED carries forward equity (L1)
        async with adapter.get_write_connection() as conn:
            await conn.execute(
                "DELETE FROM track2_rebalance_runs WHERE portfolio_key = $1 AND rebalance_date >= $2",
                portfolio_key,
                rebalance_d4,
            )
        stale_poller = Track2BarrierPoller(
            kline_fetcher=feed_d3,
            repository=repo,
            warmup_days=200,
            max_lag_seconds=900.0,
            history_origin_date=origin,
            clock=lambda: datetime(2026, 4, 18, 0, 20, 0, tzinfo=UTC),  # lag=1200s > 900s
        )
        svc_stale = Track2Service(
            config=config,
            execution_mode="paper",
            portfolio_key=portfolio_key,
            repository=repo,
            barrier_poller=stale_poller,
            rest_client=feed_d3,
            executor=clean_exec,
            starting_balance_usd=Decimal("100000"),
            history_origin_date=origin,
            clock=lambda: datetime(2026, 4, 18, 0, 20, 0, tzinfo=UTC),
        )
        stale_rep = await svc_stale.run_daily_rebalance(rebalance_d4)
        assert stale_rep.status == "STALE_FAIL_CLOSED"
        assert stale_rep.equity_usd == rep_d3.equity_usd
        assert stale_rep.equity_usd > Decimal("0")
    finally:
        await adapter.close()
