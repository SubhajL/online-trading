"""Transactional asyncpg repository for Track 2 migration 044 tables."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from dataclasses import dataclass
from datetime import UTC, date, datetime
from decimal import Decimal
import json
import logging
from typing import Any, Protocol
from uuid import UUID, uuid4

from app.engine.models import Candle, TimeFrame, TradingDecision

logger = logging.getLogger(__name__)


class Track2DBAdapter(Protocol):
    """Minimal DB adapter surface required by Track 2 (satisfied by TimescaleDBAdapter)."""

    def get_write_connection(self) -> AbstractAsyncContextManager[Any]: ...
    def get_read_connection(self) -> AbstractAsyncContextManager[Any]: ...
    async def insert_candle(self, candle: Candle) -> bool: ...


@dataclass(frozen=True)
class PaperSessionRecord:
    paper_session_id: UUID
    portfolio_key: str
    starting_balance_usd: Decimal
    cash_usd: Decimal
    history_origin_date: date


@dataclass(frozen=True)
class RebalanceRunRecord:
    run_id: UUID
    rebalance_date: date
    execution_mode: str
    portfolio_key: str
    status: str
    config_hash: str
    target_vol: Decimal
    equity_usd: Decimal
    free_cash_usd: Decimal
    peak_equity_usd: Decimal
    drawdown_pct: Decimal
    trend_gross_weight: Decimal
    carry_weight: Decimal
    cash_weight: Decimal
    dd_halt_active: bool
    barrier_status: str
    barrier_lag_seconds: Decimal
    observed_at: datetime
    realized_vol_20d: Decimal | None = None
    realized_vol_60d: Decimal | None = None
    missing_symbols: tuple[str, ...] = ()
    stranded_symbols: tuple[str, ...] = ()
    eligible_count: int = 0
    selected_count: int = 0
    orders_submitted: int = 0
    orders_failed: int = 0
    completed_at: datetime | None = None


@dataclass(frozen=True)
class TargetWeightRecord:
    rebalance_date: date
    symbol: str
    is_core: bool
    is_selected_top15: bool
    avg_30d_quote_vol_usd: Decimal | None
    liquidity_rank: int | None
    trend_score: Decimal
    effective_vol: Decimal | None
    raw_target_weight: Decimal
    buffered_target_weight: Decimal
    risk_adjusted_target_weight: Decimal
    pre_trade_weight: Decimal
    post_trade_weight: Decimal
    held_qty: Decimal
    mark_price: Decimal | None
    health_status: str
    delisting_flag: bool
    action: str
    status_reason: str | None = None


@dataclass(frozen=True)
class RebalanceOrderRecord:
    rebalance_order_id: UUID
    run_id: UUID
    phase: str
    symbol: str
    side: str
    client_order_id: str
    decision_id: UUID
    intended_qty: Decimal
    reference_price: Decimal
    executed_qty: Decimal = Decimal("0")
    average_fill_price: Decimal | None = None
    fee_usd: Decimal = Decimal("0")
    status: str = "PLANNED"
    last_error: str | None = None


def _to_naive_utc(dt: datetime) -> datetime:
    if dt.tzinfo is None:
        return dt
    return dt.astimezone(UTC).replace(tzinfo=None)


def _to_aware_utc(dt: datetime) -> datetime:
    if dt.tzinfo is None:
        return dt.replace(tzinfo=UTC)
    return dt.astimezone(UTC)


def _parse_json_str_tuple(raw: Any) -> tuple[str, ...]:
    if raw is None:
        return ()
    if isinstance(raw, str):
        parsed = json.loads(raw)
        if isinstance(parsed, list):
            return tuple(str(x) for x in parsed)
        return ()
    if isinstance(raw, list):
        return tuple(str(x) for x in raw)
    return ()


def _row_to_run(row: Mapping[str, Any]) -> RebalanceRunRecord:
    return RebalanceRunRecord(
        run_id=row["run_id"],
        rebalance_date=row["rebalance_date"],
        execution_mode=row["execution_mode"],
        portfolio_key=row["portfolio_key"],
        status=row["status"],
        config_hash=row["config_hash"],
        target_vol=Decimal(str(row["target_vol"])),
        realized_vol_20d=(
            Decimal(str(row["realized_vol_20d"])) if row["realized_vol_20d"] is not None else None
        ),
        realized_vol_60d=(
            Decimal(str(row["realized_vol_60d"])) if row["realized_vol_60d"] is not None else None
        ),
        equity_usd=Decimal(str(row["equity_usd"])),
        free_cash_usd=Decimal(str(row["free_cash_usd"])),
        peak_equity_usd=Decimal(str(row["peak_equity_usd"])),
        drawdown_pct=Decimal(str(row["drawdown_pct"])),
        trend_gross_weight=Decimal(str(row["trend_gross_weight"])),
        carry_weight=Decimal(str(row["carry_weight"])),
        cash_weight=Decimal(str(row["cash_weight"])),
        dd_halt_active=bool(row["dd_halt_active"]),
        barrier_status=row["barrier_status"],
        barrier_lag_seconds=Decimal(str(row["barrier_lag_seconds"])),
        missing_symbols=_parse_json_str_tuple(row["missing_symbols"]),
        stranded_symbols=_parse_json_str_tuple(row["stranded_symbols"]),
        eligible_count=int(row["eligible_count"]),
        selected_count=int(row["selected_count"]),
        orders_submitted=int(row["orders_submitted"]),
        orders_failed=int(row["orders_failed"]),
        observed_at=_to_aware_utc(row["observed_at"]),
        completed_at=_to_aware_utc(row["completed_at"]) if row["completed_at"] else None,
    )


def _row_to_order(row: Mapping[str, Any]) -> RebalanceOrderRecord:
    return RebalanceOrderRecord(
        rebalance_order_id=row["rebalance_order_id"],
        run_id=row["run_id"],
        phase=row["phase"],
        symbol=row["symbol"],
        side=row["side"],
        client_order_id=row["client_order_id"],
        decision_id=row["decision_id"],
        intended_qty=Decimal(str(row["intended_qty"])),
        reference_price=Decimal(str(row["reference_price"])),
        executed_qty=Decimal(str(row["executed_qty"])),
        average_fill_price=(
            Decimal(str(row["average_fill_price"]))
            if row["average_fill_price"] is not None
            else None
        ),
        fee_usd=Decimal(str(row["fee_usd"])),
        status=row["status"],
        last_error=row["last_error"],
    )


_RUN_SELECT_COLS = """
    run_id, rebalance_date, execution_mode, portfolio_key, status, config_hash,
    target_vol, realized_vol_20d, realized_vol_60d, equity_usd, free_cash_usd,
    peak_equity_usd, drawdown_pct, trend_gross_weight, carry_weight, cash_weight,
    dd_halt_active, barrier_status, barrier_lag_seconds, missing_symbols,
    stranded_symbols, eligible_count, selected_count, orders_submitted,
    orders_failed, observed_at, completed_at
"""


class Track2Repository:
    """Asyncpg repository managing Track 2 sessions, runs, weights, orders, and paper fills."""

    def __init__(self, db_adapter: Track2DBAdapter) -> None:
        self._db = db_adapter

    async def get_or_create_paper_session(
        self,
        *,
        portfolio_key: str,
        starting_balance_usd: Decimal,
        history_origin_date: date,
    ) -> PaperSessionRecord:
        session_id = uuid4()
        async with self._db.get_write_connection() as conn:
            await conn.execute(
                """
                INSERT INTO track2_paper_sessions (
                    paper_session_id, portfolio_key, starting_balance_usd,
                    cash_usd, history_origin_date
                ) VALUES ($1, $2, $3, $3, $4)
                ON CONFLICT (portfolio_key) DO NOTHING
                """,
                session_id,
                portfolio_key,
                starting_balance_usd,
                history_origin_date,
            )
            row = await conn.fetchrow(
                """
                SELECT paper_session_id, portfolio_key, starting_balance_usd,
                       cash_usd, history_origin_date
                  FROM track2_paper_sessions
                 WHERE portfolio_key = $1
                """,
                portfolio_key,
            )
        if row is None:
            raise RuntimeError(f"Failed to load paper session for {portfolio_key!r}")
        return PaperSessionRecord(
            paper_session_id=row["paper_session_id"],
            portfolio_key=row["portfolio_key"],
            starting_balance_usd=Decimal(str(row["starting_balance_usd"])),
            cash_usd=Decimal(str(row["cash_usd"])),
            history_origin_date=row["history_origin_date"],
        )

    async def load_paper_positions(self, paper_session_id: UUID) -> dict[str, Decimal]:
        async with self._db.get_read_connection() as conn:
            rows = await conn.fetch(
                """
                SELECT symbol, quantity
                  FROM paper_positions
                 WHERE paper_session_id = $1
                   AND quantity > 0
                 ORDER BY symbol ASC
                """,
                paper_session_id,
            )
        return {str(r["symbol"]).upper(): Decimal(str(r["quantity"])) for r in rows}

    async def load_daily_candles(
        self,
        symbols: Sequence[str],
        *,
        start_time_utc: datetime,
        end_close_time_utc: datetime,
    ) -> dict[str, list[Candle]]:
        norm_symbols = [s.strip().upper() for s in symbols if s.strip()]
        if not norm_symbols:
            return {}
        async with self._db.get_read_connection() as conn:
            rows = await conn.fetch(
                """
                SELECT venue, symbol, timeframe, open_time, close_time,
                       open_price, high_price, low_price, close_price,
                       volume, quote_volume, trades,
                       taker_buy_base_volume, taker_buy_quote_volume
                  FROM candles
                 WHERE venue = 'SPOT'
                   AND timeframe = '1d'
                   AND symbol = ANY($1::text[])
                   AND open_time >= $2
                   AND close_time <= $3
                 ORDER BY symbol ASC, open_time ASC
                """,
                norm_symbols,
                _to_naive_utc(start_time_utc),
                _to_naive_utc(end_close_time_utc),
            )
        grouped: dict[str, list[Candle]] = {s: [] for s in norm_symbols}
        for r in rows:
            sym = str(r["symbol"]).upper()
            grouped.setdefault(sym, []).append(
                Candle(
                    venue=r["venue"],
                    symbol=sym,
                    timeframe=TimeFrame.D1,
                    open_time=_to_aware_utc(r["open_time"]),
                    close_time=_to_aware_utc(r["close_time"]),
                    open_price=Decimal(str(r["open_price"])),
                    high_price=Decimal(str(r["high_price"])),
                    low_price=Decimal(str(r["low_price"])),
                    close_price=Decimal(str(r["close_price"])),
                    volume=Decimal(str(r["volume"])),
                    quote_volume=Decimal(str(r["quote_volume"])),
                    trades=int(r["trades"]),
                    taker_buy_base_volume=Decimal(str(r["taker_buy_base_volume"])),
                    taker_buy_quote_volume=Decimal(str(r["taker_buy_quote_volume"])),
                ),
            )
        return grouped

    async def upsert_daily_candles(self, candles: Sequence[Candle]) -> int:
        if not candles:
            return 0
        count = 0
        async with self._db.get_write_connection() as conn:
            records = [
                (
                    c.venue,
                    c.symbol.strip().upper(),
                    c.timeframe.value,
                    _to_naive_utc(c.open_time),
                    _to_naive_utc(c.close_time),
                    c.open_price,
                    c.high_price,
                    c.low_price,
                    c.close_price,
                    c.volume,
                    c.quote_volume,
                    c.trades,
                    c.taker_buy_base_volume,
                    c.taker_buy_quote_volume,
                )
                for c in candles
            ]
            await conn.executemany(
                """
                INSERT INTO candles (
                    venue, symbol, timeframe, open_time, close_time,
                    open_price, high_price, low_price, close_price,
                    volume, quote_volume, trades,
                    taker_buy_base_volume, taker_buy_quote_volume
                ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
                ON CONFLICT (venue, symbol, timeframe, open_time) DO NOTHING
                """,
                records,
            )
            count = len(records)
        return count

    async def claim_or_load_rebalance_run(
        self,
        *,
        rebalance_date: date,
        execution_mode: str,
        portfolio_key: str,
        config_hash: str,
        target_vol: Decimal,
        observed_at: datetime,
    ) -> tuple[RebalanceRunRecord, bool]:
        run_id = uuid4()
        async with self._db.get_write_connection() as conn:
            inserted = await conn.fetchrow(
                f"""
                INSERT INTO track2_rebalance_runs (
                    run_id, rebalance_date, execution_mode, portfolio_key,
                    status, config_hash, target_vol, equity_usd, free_cash_usd,
                    peak_equity_usd, drawdown_pct, trend_gross_weight,
                    carry_weight, cash_weight, dd_halt_active,
                    barrier_status, barrier_lag_seconds, observed_at
                ) VALUES (
                    $1, $2, $3, $4,
                    'PREPARING', $5, $6, 0, 0,
                    0, 0, 0,
                    0, 1, FALSE,
                    'COMPLETE', 0, $7
                )
                ON CONFLICT (rebalance_date, execution_mode, portfolio_key) DO NOTHING
                RETURNING {_RUN_SELECT_COLS}
                """,
                run_id,
                rebalance_date,
                execution_mode,
                portfolio_key,
                config_hash,
                target_vol,
                _to_aware_utc(observed_at),
            )
            if inserted is not None:
                return _row_to_run(inserted), True

            existing = await conn.fetchrow(
                f"""
                SELECT {_RUN_SELECT_COLS}
                  FROM track2_rebalance_runs
                 WHERE rebalance_date = $1
                   AND execution_mode = $2
                   AND portfolio_key = $3
                """,
                rebalance_date,
                execution_mode,
                portfolio_key,
            )
        if existing is None:
            raise RuntimeError("Rebalance run conflict without visible row")
        return _row_to_run(existing), False

    async def find_latest_incomplete_run(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        before_date: date | None = None,
    ) -> RebalanceRunRecord | None:
        """Return the latest active incomplete run (`PLANNED`/`SELLING`/`BUYING`/`RECONCILING`)."""
        async with self._db.get_read_connection() as conn:
            if before_date is not None:
                row = await conn.fetchrow(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status IN ('PLANNED', 'SELLING', 'BUYING', 'RECONCILING')
                       AND rebalance_date < $3
                     ORDER BY rebalance_date DESC, created_at DESC
                     LIMIT 1
                    """,
                    execution_mode,
                    portfolio_key,
                    before_date,
                )
            else:
                row = await conn.fetchrow(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status IN ('PLANNED', 'SELLING', 'BUYING', 'RECONCILING')
                     ORDER BY rebalance_date DESC, created_at DESC
                     LIMIT 1
                    """,
                    execution_mode,
                    portfolio_key,
                )
        return _row_to_run(row) if row is not None else None

    async def list_recoverable_runs(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        before_date: date | None = None,
    ) -> list[RebalanceRunRecord]:
        """List all incomplete runs with committed plans/orders in oldest-first order."""
        async with self._db.get_read_connection() as conn:
            if before_date is not None:
                rows = await conn.fetch(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status IN ('PLANNED', 'SELLING', 'BUYING', 'RECONCILING')
                       AND rebalance_date < $3
                     ORDER BY rebalance_date ASC, created_at ASC
                    """,
                    execution_mode,
                    portfolio_key,
                    before_date,
                )
            else:
                rows = await conn.fetch(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status IN ('PLANNED', 'SELLING', 'BUYING', 'RECONCILING')
                     ORDER BY rebalance_date ASC, created_at ASC
                    """,
                    execution_mode,
                    portfolio_key,
                )
        return [_row_to_run(r) for r in rows]

    async def mark_stale_preparing_runs_failed(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        before_date: date,
    ) -> int:
        """Clean up orphaned prior-date PREPARING rows that crashed before planning."""
        async with self._db.get_write_connection() as conn:
            result = await conn.execute(
                """
                UPDATE track2_rebalance_runs
                   SET status = 'FAILED',
                       updated_at = CURRENT_TIMESTAMP
                 WHERE execution_mode = $1
                   AND portfolio_key = $2
                   AND status = 'PREPARING'
                   AND rebalance_date < $3
                """,
                execution_mode,
                portfolio_key,
                before_date,
            )
        parts = str(result).split()
        return int(parts[-1]) if parts and parts[-1].isdigit() else 0

    async def get_latest_completed_run(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        before_date: date | None = None,
    ) -> RebalanceRunRecord | None:
        async with self._db.get_read_connection() as conn:
            if before_date is not None:
                row = await conn.fetchrow(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status = 'COMPLETED'
                       AND rebalance_date < $3
                     ORDER BY rebalance_date DESC, created_at DESC
                     LIMIT 1
                    """,
                    execution_mode,
                    portfolio_key,
                    before_date,
                )
            else:
                row = await conn.fetchrow(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status = 'COMPLETED'
                     ORDER BY rebalance_date DESC, created_at DESC
                     LIMIT 1
                    """,
                    execution_mode,
                    portfolio_key,
                )
        return _row_to_run(row) if row is not None else None

    async def load_last_known_marks(
        self,
        symbols: Sequence[str],
        *,
        paper_session_id: UUID | None = None,
    ) -> dict[str, Decimal]:
        """Load best persisted fallback mark prices for stranded holdings."""
        norm = [s.strip().upper() for s in symbols if s.strip()]
        if not norm:
            return {}
        marks: dict[str, Decimal] = {}
        async with self._db.get_read_connection() as conn:
            if paper_session_id is not None:
                rows = await conn.fetch(
                    """
                    SELECT symbol, COALESCE(mark_price, entry_price) AS px
                      FROM paper_positions
                     WHERE paper_session_id = $1
                       AND symbol = ANY($2::text[])
                       AND COALESCE(mark_price, entry_price) > 0
                    """,
                    paper_session_id,
                    norm,
                )
                for r in rows:
                    marks[str(r["symbol"]).upper()] = Decimal(str(r["px"]))

            missing = [s for s in norm if s not in marks]
            if missing:
                rows = await conn.fetch(
                    """
                    SELECT DISTINCT ON (symbol) symbol, mark_price
                      FROM track2_target_weights
                     WHERE symbol = ANY($1::text[])
                       AND mark_price IS NOT NULL
                       AND mark_price > 0
                     ORDER BY symbol, rebalance_date DESC
                    """,
                    missing,
                )
                for r in rows:
                    marks[str(r["symbol"]).upper()] = Decimal(str(r["mark_price"]))

            missing = [s for s in norm if s not in marks]
            if missing:
                rows = await conn.fetch(
                    """
                    SELECT DISTINCT ON (symbol) symbol, close_price
                      FROM candles
                     WHERE venue = 'SPOT'
                       AND timeframe = '1d'
                       AND symbol = ANY($1::text[])
                       AND close_price > 0
                     ORDER BY symbol, open_time DESC
                    """,
                    missing,
                )
                for r in rows:
                    marks[str(r["symbol"]).upper()] = Decimal(str(r["close_price"]))
        return marks

    async def get_latest_executed_run(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        before_date: date | None = None,
    ) -> RebalanceRunRecord | None:
        """Return latest run that executed orders (`COMPLETED` or `FAILED` with submitted orders)."""
        async with self._db.get_read_connection() as conn:
            if before_date is not None:
                row = await conn.fetchrow(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND (status = 'COMPLETED' OR (status = 'FAILED' AND orders_submitted > 0))
                       AND rebalance_date < $3
                     ORDER BY rebalance_date DESC, created_at DESC
                     LIMIT 1
                    """,
                    execution_mode,
                    portfolio_key,
                    before_date,
                )
            else:
                row = await conn.fetchrow(
                    f"""
                    SELECT {_RUN_SELECT_COLS}
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND (status = 'COMPLETED' OR (status = 'FAILED' AND orders_submitted > 0))
                     ORDER BY rebalance_date DESC, created_at DESC
                     LIMIT 1
                    """,
                    execution_mode,
                    portfolio_key,
                )
        return _row_to_run(row) if row is not None else None

    @asynccontextmanager
    async def portfolio_execution_lock(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
    ) -> Any:
        """Acquire a non-blocking Postgres session advisory lock per (execution_mode, portfolio_key)."""
        lock_key = f"track2:{execution_mode}:{portfolio_key}"
        async with self._db.get_write_connection() as conn:
            if not hasattr(conn, "fetchval"):
                yield
                return
            acquired = await conn.fetchval(
                "SELECT pg_try_advisory_lock(hashtextextended($1, 0))",
                lock_key,
            )
            if not acquired:
                raise RuntimeError(
                    f"Track 2 rebalance lock already held for {execution_mode}:{portfolio_key}",
                )
            try:
                yield
            finally:
                try:
                    await conn.fetchval(
                        "SELECT pg_advisory_unlock(hashtextextended($1, 0))",
                        lock_key,
                    )
                except Exception:  # noqa: BLE001
                    logger.warning(
                        "Failed to unlock Track 2 advisory lock %s (session cleanup will release)",
                        lock_key,
                        exc_info=True,
                    )

    async def get_peak_equity_usd(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        before_date: date | None = None,
    ) -> Decimal | None:
        async with self._db.get_read_connection() as conn:
            if before_date is not None:
                val = await conn.fetchval(
                    """
                    SELECT MAX(peak_equity_usd)
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status = 'COMPLETED'
                       AND rebalance_date < $3
                    """,
                    execution_mode,
                    portfolio_key,
                    before_date,
                )
            else:
                val = await conn.fetchval(
                    """
                    SELECT MAX(peak_equity_usd)
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status = 'COMPLETED'
                    """,
                    execution_mode,
                    portfolio_key,
                )
        return Decimal(str(val)) if val is not None else None

    async def get_completed_equity_series(
        self,
        *,
        execution_mode: str,
        portfolio_key: str,
        limit: int = 70,
        before_date: date | None = None,
    ) -> list[tuple[date, Decimal]]:
        async with self._db.get_read_connection() as conn:
            if before_date is not None:
                rows = await conn.fetch(
                    """
                    SELECT rebalance_date, equity_usd
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status = 'COMPLETED'
                       AND rebalance_date < $3
                     ORDER BY rebalance_date DESC
                     LIMIT $4
                    """,
                    execution_mode,
                    portfolio_key,
                    before_date,
                    limit,
                )
            else:
                rows = await conn.fetch(
                    """
                    SELECT rebalance_date, equity_usd
                      FROM track2_rebalance_runs
                     WHERE execution_mode = $1
                       AND portfolio_key = $2
                       AND status = 'COMPLETED'
                     ORDER BY rebalance_date DESC
                     LIMIT $3
                    """,
                    execution_mode,
                    portfolio_key,
                    limit,
                )
        series = [(r["rebalance_date"], Decimal(str(r["equity_usd"]))) for r in rows]
        series.reverse()
        return series

    async def load_target_weights(self, run_id: UUID) -> list[TargetWeightRecord]:
        async with self._db.get_read_connection() as conn:
            rows = await conn.fetch(
                """
                SELECT rebalance_date, symbol, is_core, is_selected_top15,
                       avg_30d_quote_vol_usd, liquidity_rank, trend_score, effective_vol,
                       raw_target_weight, buffered_target_weight, risk_adjusted_target_weight,
                       pre_trade_weight, post_trade_weight, held_qty, mark_price,
                       health_status, delisting_flag, action, status_reason
                  FROM track2_target_weights
                 WHERE run_id = $1
                 ORDER BY is_selected_top15 DESC, liquidity_rank ASC NULLS LAST, symbol ASC
                """,
                run_id,
            )
        return [
            TargetWeightRecord(
                rebalance_date=r["rebalance_date"],
                symbol=r["symbol"],
                is_core=bool(r["is_core"]),
                is_selected_top15=bool(r["is_selected_top15"]),
                avg_30d_quote_vol_usd=(
                    Decimal(str(r["avg_30d_quote_vol_usd"]))
                    if r["avg_30d_quote_vol_usd"] is not None
                    else None
                ),
                liquidity_rank=int(r["liquidity_rank"])
                if r["liquidity_rank"] is not None
                else None,
                trend_score=Decimal(str(r["trend_score"])),
                effective_vol=(
                    Decimal(str(r["effective_vol"])) if r["effective_vol"] is not None else None
                ),
                raw_target_weight=Decimal(str(r["raw_target_weight"])),
                buffered_target_weight=Decimal(str(r["buffered_target_weight"])),
                risk_adjusted_target_weight=Decimal(str(r["risk_adjusted_target_weight"])),
                pre_trade_weight=Decimal(str(r["pre_trade_weight"])),
                post_trade_weight=Decimal(str(r["post_trade_weight"])),
                held_qty=Decimal(str(r["held_qty"])),
                mark_price=Decimal(str(r["mark_price"])) if r["mark_price"] is not None else None,
                health_status=r["health_status"],
                delisting_flag=bool(r["delisting_flag"]),
                action=r["action"],
                status_reason=r["status_reason"],
            )
            for r in rows
        ]

    async def save_planned_run_and_decisions(
        self,
        run_id: UUID,
        *,
        target_weights: Sequence[TargetWeightRecord],
        sell_orders: Sequence[RebalanceOrderRecord],
        decisions: Sequence[TradingDecision],
        run_updates: Mapping[str, Any],
    ) -> None:
        async with self._db.get_write_connection() as conn, conn.transaction():
            for tw in target_weights:
                await conn.execute(
                    """
                    INSERT INTO track2_target_weights (
                        run_id, rebalance_date, symbol, is_core, is_selected_top15,
                        avg_30d_quote_vol_usd, liquidity_rank, trend_score, effective_vol,
                        raw_target_weight, buffered_target_weight, risk_adjusted_target_weight,
                        pre_trade_weight, post_trade_weight, held_qty, mark_price,
                        health_status, delisting_flag, action, status_reason
                    ) VALUES (
                        $1, $2, $3, $4, $5,
                        $6, $7, $8, $9,
                        $10, $11, $12,
                        $13, $14, $15, $16,
                        $17, $18, $19, $20
                    )
                    ON CONFLICT (run_id, symbol) DO UPDATE SET
                        is_core = EXCLUDED.is_core,
                        is_selected_top15 = EXCLUDED.is_selected_top15,
                        avg_30d_quote_vol_usd = EXCLUDED.avg_30d_quote_vol_usd,
                        liquidity_rank = EXCLUDED.liquidity_rank,
                        trend_score = EXCLUDED.trend_score,
                        effective_vol = EXCLUDED.effective_vol,
                        raw_target_weight = EXCLUDED.raw_target_weight,
                        buffered_target_weight = EXCLUDED.buffered_target_weight,
                        risk_adjusted_target_weight = EXCLUDED.risk_adjusted_target_weight,
                        pre_trade_weight = EXCLUDED.pre_trade_weight,
                        post_trade_weight = EXCLUDED.post_trade_weight,
                        held_qty = EXCLUDED.held_qty,
                        mark_price = EXCLUDED.mark_price,
                        health_status = EXCLUDED.health_status,
                        delisting_flag = EXCLUDED.delisting_flag,
                        action = EXCLUDED.action,
                        status_reason = EXCLUDED.status_reason
                    """,
                    run_id,
                    tw.rebalance_date,
                    tw.symbol,
                    tw.is_core,
                    tw.is_selected_top15,
                    tw.avg_30d_quote_vol_usd,
                    tw.liquidity_rank,
                    tw.trend_score,
                    tw.effective_vol,
                    tw.raw_target_weight,
                    tw.buffered_target_weight,
                    tw.risk_adjusted_target_weight,
                    tw.pre_trade_weight,
                    tw.post_trade_weight,
                    tw.held_qty,
                    tw.mark_price,
                    tw.health_status,
                    tw.delisting_flag,
                    tw.action,
                    tw.status_reason,
                )

            await self._insert_decisions_tx(conn, decisions)
            await self._insert_orders_tx(conn, sell_orders)
            await self._update_run_tx(conn, run_id, run_updates)

    async def save_phase_orders_and_decisions(
        self,
        run_id: UUID,
        *,
        orders: Sequence[RebalanceOrderRecord],
        decisions: Sequence[TradingDecision],
        new_run_status: str | None = None,
    ) -> None:
        async with self._db.get_write_connection() as conn, conn.transaction():
            await self._insert_decisions_tx(conn, decisions)
            await self._insert_orders_tx(conn, orders)
            if new_run_status is not None:
                await conn.execute(
                    """
                    UPDATE track2_rebalance_runs
                       SET status = $2,
                           updated_at = CURRENT_TIMESTAMP
                     WHERE run_id = $1
                    """,
                    run_id,
                    new_run_status,
                )

    async def list_run_orders(
        self,
        run_id: UUID,
        *,
        phase: str | None = None,
    ) -> list[RebalanceOrderRecord]:
        async with self._db.get_read_connection() as conn:
            if phase is not None:
                rows = await conn.fetch(
                    """
                    SELECT rebalance_order_id, run_id, phase, symbol, side,
                           client_order_id, decision_id, intended_qty, reference_price,
                           executed_qty, average_fill_price, fee_usd, status, last_error
                      FROM track2_rebalance_orders
                     WHERE run_id = $1 AND phase = $2
                     ORDER BY symbol ASC, client_order_id ASC
                    """,
                    run_id,
                    phase,
                )
            else:
                rows = await conn.fetch(
                    """
                    SELECT rebalance_order_id, run_id, phase, symbol, side,
                           client_order_id, decision_id, intended_qty, reference_price,
                           executed_qty, average_fill_price, fee_usd, status, last_error
                      FROM track2_rebalance_orders
                     WHERE run_id = $1
                     ORDER BY CASE WHEN phase = 'SELL' THEN 0 ELSE 1 END,
                              symbol ASC, client_order_id ASC
                    """,
                    run_id,
                )
        return [_row_to_order(r) for r in rows]

    async def update_run_fields(self, run_id: UUID, updates: Mapping[str, Any]) -> None:
        async with self._db.get_write_connection() as conn:
            await self._update_run_tx(conn, run_id, updates)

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
        async with self._db.get_write_connection() as conn:
            await conn.execute(
                """
                UPDATE track2_rebalance_orders
                   SET status = $2,
                       executed_qty = COALESCE($3, executed_qty),
                       average_fill_price = COALESCE($4, average_fill_price),
                       fee_usd = COALESCE($5, fee_usd),
                       last_error = $6,
                       updated_at = CURRENT_TIMESTAMP
                 WHERE rebalance_order_id = $1
                """,
                rebalance_order_id,
                status,
                executed_qty,
                average_fill_price,
                fee_usd,
                last_error,
            )

    async def update_target_weights_post_trade(
        self,
        run_id: UUID,
        updates: Mapping[str, tuple[Decimal, Decimal, Decimal | None]],
    ) -> None:
        if not updates:
            return
        async with self._db.get_write_connection() as conn, conn.transaction():
            for symbol, (post_weight, held_qty, mark_price) in updates.items():
                await conn.execute(
                    """
                    UPDATE track2_target_weights
                       SET post_trade_weight = $3,
                           held_qty = $4,
                           mark_price = COALESCE($5, mark_price)
                     WHERE run_id = $1 AND symbol = $2
                    """,
                    run_id,
                    symbol,
                    post_weight,
                    held_qty,
                    mark_price,
                )

    async def record_paper_execution_tx(  # noqa: PLR0913
        self,
        *,
        paper_session_id: UUID,
        portfolio_key: str,
        rebalance_order_id: UUID,
        client_order_id: str,
        symbol: str,
        side: str,
        quantity: Decimal,
        fill_price: Decimal,
        fee_usd: Decimal,
        slippage_usd: Decimal,
        fill_time: datetime,
        candle_open_time: datetime | None = None,
    ) -> dict[str, Any]:
        """Atomically persist paper_orders + paper_positions + paper_fills + cash_usd + order audit.

        Idempotent on `paper_orders.client_order_id`: if a prior crash already committed the fill,
        replays the committed fill details without double-applying cash or position quantity.
        """
        norm_symbol = symbol.strip().upper()
        norm_side = side.strip().upper()
        if norm_side not in {"BUY", "SELL"}:
            raise ValueError(f"Invalid Spot side: {side!r}")
        if quantity <= Decimal("0") or fill_price <= Decimal("0"):
            raise ValueError("quantity and fill_price must be positive")
        fill_ts = _to_aware_utc(fill_time)
        candle_ts = _to_aware_utc(candle_open_time) if candle_open_time else None

        async with self._db.get_write_connection() as conn, conn.transaction():
            # Lock the paper session row first to serialize cash & position mutations.
            session_row = await conn.fetchrow(
                """
                SELECT paper_session_id, cash_usd
                  FROM track2_paper_sessions
                 WHERE paper_session_id = $1 AND portfolio_key = $2
                 FOR UPDATE
                """,
                paper_session_id,
                portfolio_key,
            )
            if session_row is None:
                raise RuntimeError(f"Paper session {paper_session_id} not found")

            # Idempotency check on paper_orders(client_order_id)
            inserted_order = await conn.fetchrow(
                """
                INSERT INTO paper_orders (
                    client_order_id, symbol, side, type, quantity, price,
                    status, filled_quantity, remaining_quantity,
                    order_time, fill_time, last_fill_time,
                    reduce_only, time_in_force, paper_session_id
                ) VALUES (
                    $1, $2, $3, 'MARKET', $4, $5,
                    'FILLED', $4, 0,
                    $6, $6, $6,
                    FALSE, 'GTC', $7
                )
                ON CONFLICT (client_order_id) DO NOTHING
                RETURNING id
                """,
                client_order_id,
                norm_symbol,
                norm_side,
                quantity,
                fill_price,
                fill_ts,
                paper_session_id,
            )

            if inserted_order is None:
                # Verify the existing paper_orders row belongs to THIS paper_session_id
                # before treating it as an idempotent crash replay (never swallow cross-session collisions).
                existing_order = await conn.fetchrow(
                    """
                    SELECT id, paper_session_id
                      FROM paper_orders
                     WHERE client_order_id = $1
                    """,
                    client_order_id,
                )
                if existing_order is None or existing_order["paper_session_id"] != paper_session_id:
                    raise RuntimeError(
                        f"paper_orders client_order_id collision for {client_order_id!r} "
                        f"(expected session {paper_session_id}, found "
                        f"{existing_order['paper_session_id'] if existing_order else None})",
                    )
                # Already committed in this session prior to crash -> reconcile order audit and replay
                existing_fill = await conn.fetchrow(
                    """
                    SELECT f.quantity, f.price, f.fee
                      FROM paper_fills f
                      JOIN paper_orders o ON o.id = f.order_id
                     WHERE o.client_order_id = $1
                       AND o.paper_session_id = $2
                     LIMIT 1
                    """,
                    client_order_id,
                    paper_session_id,
                )
                exec_qty = Decimal(str(existing_fill["quantity"])) if existing_fill else quantity
                exec_price = Decimal(str(existing_fill["price"])) if existing_fill else fill_price
                exec_fee = Decimal(str(existing_fill["fee"])) if existing_fill else fee_usd
                await conn.execute(
                    """
                    UPDATE track2_rebalance_orders
                       SET status = 'FILLED',
                           executed_qty = $2,
                           average_fill_price = $3,
                           fee_usd = $4,
                           last_error = NULL,
                           updated_at = CURRENT_TIMESTAMP
                     WHERE rebalance_order_id = $1
                    """,
                    rebalance_order_id,
                    exec_qty,
                    exec_price,
                    exec_fee,
                )
                return {
                    "executed_qty": exec_qty,
                    "average_fill_price": exec_price,
                    "fee_usd": exec_fee,
                    "idempotent_replay": True,
                }

            order_uuid = inserted_order["id"]
            cash_usd = Decimal(str(session_row["cash_usd"]))
            notional = (quantity * fill_price).quantize(Decimal("0.00000001"))

            pos_row = await conn.fetchrow(
                """
                SELECT id, quantity, entry_price, realized_pnl, total_fees
                  FROM paper_positions
                 WHERE symbol = $1 AND paper_session_id = $2
                 FOR UPDATE
                """,
                norm_symbol,
                paper_session_id,
            )
            prev_qty = Decimal(str(pos_row["quantity"])) if pos_row else Decimal("0")
            prev_entry = (
                Decimal(str(pos_row["entry_price"]))
                if (pos_row and pos_row["entry_price"] is not None)
                else fill_price
            )
            prev_realized = Decimal(str(pos_row["realized_pnl"])) if pos_row else Decimal("0")
            prev_fees = Decimal(str(pos_row["total_fees"])) if pos_row else Decimal("0")

            if norm_side == "BUY":
                total_cost = notional + fee_usd
                if total_cost > cash_usd + Decimal("0.00000001"):
                    raise ValueError(
                        f"Insufficient paper cash for BUY {norm_symbol}: "
                        f"need {total_cost}, available {cash_usd}",
                    )
                new_cash = max(Decimal("0"), cash_usd - total_cost)
                new_qty = (prev_qty + quantity).quantize(Decimal("0.00000001"))
                new_entry = (
                    ((prev_qty * prev_entry) + (quantity * fill_price)) / new_qty
                ).quantize(Decimal("0.00000001"))
                new_realized = prev_realized
            else:
                if quantity > prev_qty + Decimal("0.00000001"):
                    raise ValueError(
                        f"Long-only Spot SELL exceeds held paper position for {norm_symbol}: "
                        f"sell {quantity} > held {prev_qty}",
                    )
                actual_sell = min(quantity, prev_qty)
                new_qty = max(
                    Decimal("0"), (prev_qty - actual_sell).quantize(Decimal("0.00000001"))
                )
                pnl_delta = ((fill_price - prev_entry) * actual_sell).quantize(
                    Decimal("0.00000001"),
                )
                new_realized = prev_realized + pnl_delta
                new_entry = prev_entry if new_qty > Decimal("0") else fill_price
                new_cash = max(Decimal("0"), cash_usd + notional - fee_usd)

            new_fees = prev_fees + fee_usd

            pos_id = await conn.fetchval(
                """
                INSERT INTO paper_positions (
                    symbol, side, quantity, entry_price, mark_price,
                    unrealized_pnl, realized_pnl, total_fees, total_funding,
                    paper_session_id, opened_at, updated_at
                ) VALUES (
                    $1, 'LONG', $2, $3, $4,
                    0, $5, $6, 0,
                    $7, $8, $8
                )
                ON CONFLICT (symbol, paper_session_id) DO UPDATE SET
                    side = 'LONG',
                    quantity = EXCLUDED.quantity,
                    entry_price = EXCLUDED.entry_price,
                    mark_price = EXCLUDED.mark_price,
                    unrealized_pnl = 0,
                    realized_pnl = EXCLUDED.realized_pnl,
                    total_fees = EXCLUDED.total_fees,
                    updated_at = EXCLUDED.updated_at
                RETURNING id
                """,
                norm_symbol,
                new_qty,
                new_entry,
                fill_price,
                new_realized,
                new_fees,
                paper_session_id,
                fill_ts,
            )

            await conn.execute(
                """
                INSERT INTO paper_fills (
                    order_id, position_id, symbol, side, quantity, price,
                    fee, fee_currency, slippage, fill_time, fill_reason, candle_open_time
                ) VALUES (
                    $1, $2, $3, $4, $5, $6,
                    $7, 'USDT', $8, $9, 'market', $10
                )
                """,
                order_uuid,
                pos_id,
                norm_symbol,
                norm_side,
                quantity,
                fill_price,
                fee_usd,
                slippage_usd,
                fill_ts,
                candle_ts,
            )

            await conn.execute(
                """
                UPDATE track2_paper_sessions
                   SET cash_usd = $2,
                       updated_at = CURRENT_TIMESTAMP
                 WHERE paper_session_id = $1
                """,
                paper_session_id,
                new_cash,
            )

            await conn.execute(
                """
                UPDATE track2_rebalance_orders
                   SET status = 'FILLED',
                       executed_qty = $2,
                       average_fill_price = $3,
                       fee_usd = $4,
                       last_error = NULL,
                       updated_at = CURRENT_TIMESTAMP
                 WHERE rebalance_order_id = $1
                """,
                rebalance_order_id,
                quantity,
                fill_price,
                fee_usd,
            )

        return {
            "executed_qty": quantity,
            "average_fill_price": fill_price,
            "fee_usd": fee_usd,
            "idempotent_replay": False,
        }

    async def lookup_router_single_order_reservation(
        self,
        client_order_id: str,
        *,
        venue: str = "SPOT",
    ) -> dict[str, Any] | None:
        async with self._db.get_read_connection() as conn:
            row = await conn.fetchrow(
                """
                SELECT reservation_id, venue, client_order_id, symbol, side,
                       rounded_quantity, reference_price, decision_id, state,
                       exchange_order_id, observed_at, response_payload, last_error
                  FROM router_single_order_reservations
                 WHERE venue = $1 AND client_order_id = $2
                """,
                venue,
                client_order_id,
            )
        return dict(row) if row is not None else None

    async def _insert_decisions_tx(
        self,
        conn: Any,
        decisions: Sequence[TradingDecision],
    ) -> None:
        for dec in decisions:
            await conn.execute(
                """
                INSERT INTO trading_decisions (
                    decision_id, timestamp, symbol, action, entry_price,
                    quantity, order_type, stop_loss, take_profit,
                    confidence, reasoning, venue
                ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
                ON CONFLICT (decision_id) DO NOTHING
                """,
                dec.decision_id,
                _to_aware_utc(dec.timestamp),
                dec.symbol,
                dec.action,
                dec.entry_price,
                dec.quantity,
                dec.order_type.value if dec.order_type else "MARKET",
                dec.stop_loss,
                dec.take_profit,
                dec.confidence,
                dec.reasoning,
                dec.venue,
            )

    async def _insert_orders_tx(
        self,
        conn: Any,
        orders: Sequence[RebalanceOrderRecord],
    ) -> None:
        for order in orders:
            await conn.execute(
                """
                INSERT INTO track2_rebalance_orders (
                    rebalance_order_id, run_id, phase, symbol, side,
                    client_order_id, decision_id, intended_qty, reference_price,
                    executed_qty, average_fill_price, fee_usd, status, last_error
                ) VALUES (
                    $1, $2, $3, $4, $5,
                    $6, $7, $8, $9,
                    $10, $11, $12, $13, $14
                )
                ON CONFLICT (run_id, client_order_id) DO NOTHING
                """,
                order.rebalance_order_id,
                order.run_id,
                order.phase,
                order.symbol,
                order.side,
                order.client_order_id,
                order.decision_id,
                order.intended_qty,
                order.reference_price,
                order.executed_qty,
                order.average_fill_price,
                order.fee_usd,
                order.status,
                order.last_error,
            )

    async def _update_run_tx(
        self,
        conn: Any,
        run_id: UUID,
        updates: Mapping[str, Any],
    ) -> None:
        allowed_cols = {
            "status",
            "realized_vol_20d",
            "realized_vol_60d",
            "equity_usd",
            "free_cash_usd",
            "peak_equity_usd",
            "drawdown_pct",
            "trend_gross_weight",
            "carry_weight",
            "cash_weight",
            "dd_halt_active",
            "barrier_status",
            "barrier_lag_seconds",
            "missing_symbols",
            "stranded_symbols",
            "eligible_count",
            "selected_count",
            "orders_submitted",
            "orders_failed",
            "observed_at",
            "completed_at",
        }
        set_clauses: list[str] = []
        values: list[Any] = [run_id]
        idx = 2
        for col, val in updates.items():
            if col not in allowed_cols:
                raise ValueError(f"Unsupported track2_rebalance_runs update column: {col!r}")
            if col in {"missing_symbols", "stranded_symbols"}:
                set_clauses.append(f"{col} = ${idx}::jsonb")
                values.append(json.dumps(list(val)))
            else:
                set_clauses.append(f"{col} = ${idx}")
                values.append(val)
            idx += 1
        if not set_clauses:
            return
        set_clauses.append("updated_at = CURRENT_TIMESTAMP")
        sql = f"UPDATE track2_rebalance_runs SET {', '.join(set_clauses)} WHERE run_id = $1"
        await conn.execute(sql, *values)
