"""Crash recovery and two-phase execution for Track 2 daily rebalance runs."""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Mapping
from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
import logging
from typing import Any
from uuid import uuid4

from app.engine.track2.config import Track2SizingConfig
from app.engine.track2.executor import (
    build_buy_deltas,
    build_trading_decision_for_delta,
)
from app.engine.track2.portfolio import PortfolioState
from app.engine.track2.repository import (
    RebalanceOrderRecord,
    RebalanceRunRecord,
    Track2Repository,
)
from app.engine.track2.vol import compute_realized_portfolio_vol

logger = logging.getLogger(__name__)

# Terminal per-order states that must never be re-submitted on restart/recovery.
_RESOLVED_ORDER_STATUSES = frozenset({"FILLED", "PARTIALLY_FILLED", "SKIPPED", "FAILED"})
# 20 bps cost buffer covering 10 bps VIP-0 taker fee + up to 5 bps Spot slippage + rounding.
_DEFAULT_BUY_FEE_SLIPPAGE_BUFFER = Decimal("0.0020")


def _extract_consecutive_equity_tail(
    prior_series: list[tuple[date, Decimal]],
    *,
    current_date: date,
    current_equity: Decimal,
) -> list[Decimal]:
    combined = [*prior_series, (current_date, current_equity)]
    by_date = dict(combined)
    tail: list[Decimal] = [current_equity]
    cursor = current_date - timedelta(days=1)
    while cursor in by_date:
        tail.append(by_date[cursor])
        cursor -= timedelta(days=1)
    tail.reverse()
    return tail


def _clamp_unit_decimal(value: Decimal) -> Decimal:
    if value < Decimal("0"):
        return Decimal("0")
    if value > Decimal("1"):
        return Decimal("1")
    return value.quantize(Decimal("0.000001"))


def _compute_realized_cash_delta(orders: list[RebalanceOrderRecord]) -> Decimal:
    """Compute net USD cash delta from filled/partially filled orders in the current run."""
    delta = Decimal("0")
    for order in orders:
        if order.status not in {"FILLED", "PARTIALLY_FILLED"}:
            continue
        if order.executed_qty <= Decimal("0"):
            continue
        px = (
            order.average_fill_price
            if (order.average_fill_price is not None and order.average_fill_price > Decimal("0"))
            else order.reference_price
        )
        notional = order.executed_qty * px
        if order.side == "SELL":
            delta += notional - order.fee_usd
        elif order.side == "BUY":
            delta -= notional + order.fee_usd
    return delta


async def _call_portfolio_loader(
    portfolio_loader: Callable[..., Awaitable[PortfolioState]],
    realized_cash_delta: Decimal,
) -> PortfolioState:
    try:
        return await portfolio_loader(realized_cash_delta=realized_cash_delta)
    except TypeError:
        return await portfolio_loader()


async def _persist_terminal_failed_run(
    *,
    run: RebalanceRunRecord,
    repository: Track2Repository,
    portfolio_loader: Callable[..., Awaitable[PortfolioState]],
    orders_after: list[RebalanceOrderRecord],
    failed_count: int,
) -> dict[str, Any]:
    """Persist terminal FAILED status while preserving realized post-fill sleeve cash & holdings."""
    equity = run.equity_usd
    free_cash = run.free_cash_usd
    trend_gross = run.trend_gross_weight
    carry_weight = run.carry_weight
    cash_weight = run.cash_weight

    filled_orders = [o for o in orders_after if o.status in {"FILLED", "PARTIALLY_FILLED"}]
    if filled_orders:
        realized_delta = _compute_realized_cash_delta(filled_orders)
        try:
            post_state = await _call_portfolio_loader(portfolio_loader, realized_delta)
        except Exception:  # noqa: BLE001
            logger.warning(
                "Could not refresh post-trade portfolio on FAILED run %s; preserving realized delta",
                run.run_id,
                exc_info=True,
            )
            free_cash = max(Decimal("0"), (run.free_cash_usd + realized_delta)).quantize(
                Decimal("0.00000001"),
            )
        else:
            equity = post_state.equity_usd.quantize(Decimal("0.00000001"))
            free_cash = post_state.free_cash_usd.quantize(Decimal("0.00000001"))
            invested_usd = Decimal("0")
            post_weight_updates: dict[str, tuple[Decimal, Decimal, Decimal | None]] = {}
            target_rows = await repository.load_target_weights(run.run_id)
            all_symbols = sorted(
                {tw.symbol for tw in target_rows} | set(post_state.holdings.keys())
            )
            for sym in all_symbols:
                qty = post_state.holdings.get(sym, Decimal("0"))
                mark = post_state.marks.get(sym)
                if qty > Decimal("0") and mark is not None and mark > Decimal("0"):
                    val = qty * mark
                    invested_usd += val
                    w = _clamp_unit_decimal(val / equity) if equity > Decimal("0") else Decimal("0")
                else:
                    w = Decimal("0")
                post_weight_updates[sym] = (w, qty, mark)
            if hasattr(repository, "update_target_weights_post_trade"):
                await repository.update_target_weights_post_trade(run.run_id, post_weight_updates)
            trend_gross = (
                _clamp_unit_decimal(invested_usd / equity)
                if equity > Decimal("0")
                else Decimal("0")
            )
            carry_weight = Decimal("0")
            cash_weight = (
                _clamp_unit_decimal(free_cash / equity) if equity > Decimal("0") else Decimal("1")
            )

    await repository.update_run_fields(
        run.run_id,
        {
            "status": "FAILED",
            "equity_usd": equity,
            "free_cash_usd": free_cash,
            "trend_gross_weight": trend_gross,
            "carry_weight": carry_weight,
            "cash_weight": cash_weight,
            "orders_submitted": len(orders_after),
            "orders_failed": failed_count,
        },
    )
    return {
        "status": "FAILED",
        "equity_usd": equity,
        "free_cash_usd": free_cash,
        "trend_gross_weight": trend_gross,
        "carry_weight": carry_weight,
        "cash_weight": cash_weight,
        "orders_submitted": len(orders_after),
        "orders_filled": len(filled_orders),
        "orders_ambiguous": 0,
        "orders_failed": failed_count,
    }


async def finalize_completed_run(
    *,
    run: RebalanceRunRecord,
    repository: Track2Repository,
    portfolio_loader: Callable[..., Awaitable[PortfolioState]],
    now_utc: datetime,
) -> dict[str, Any]:
    """Refresh post-trade portfolio, compute observed weights & realized vols, mark COMPLETED."""
    all_orders = await repository.list_run_orders(run.run_id)
    realized_delta = _compute_realized_cash_delta(all_orders)
    post_state = await _call_portfolio_loader(portfolio_loader, realized_delta)
    equity = post_state.equity_usd.quantize(Decimal("0.00000001"))
    free_cash = post_state.free_cash_usd.quantize(Decimal("0.00000001"))

    invested_usd = Decimal("0")
    post_weight_updates: dict[str, tuple[Decimal, Decimal, Decimal | None]] = {}

    target_rows = await repository.load_target_weights(run.run_id)
    all_symbols = sorted({tw.symbol for tw in target_rows} | set(post_state.holdings.keys()))
    for sym in all_symbols:
        qty = post_state.holdings.get(sym, Decimal("0"))
        mark = post_state.marks.get(sym)
        if qty > Decimal("0") and mark is not None and mark > Decimal("0"):
            val = qty * mark
            invested_usd += val
            w = _clamp_unit_decimal(val / equity) if equity > Decimal("0") else Decimal("0")
        else:
            w = Decimal("0")
        post_weight_updates[sym] = (w, qty, mark)

    await repository.update_target_weights_post_trade(run.run_id, post_weight_updates)

    trend_gross = (
        _clamp_unit_decimal(invested_usd / equity) if equity > Decimal("0") else Decimal("0")
    )
    carry_weight = Decimal("0")
    cash_weight = _clamp_unit_decimal(free_cash / equity) if equity > Decimal("0") else Decimal("1")

    prior_peak = await repository.get_peak_equity_usd(
        execution_mode=run.execution_mode,
        portfolio_key=run.portfolio_key,
        before_date=run.rebalance_date,
    )
    peak_equity = max(prior_peak or Decimal("0"), equity)
    drawdown_pct = (
        ((equity - peak_equity) / peak_equity).quantize(Decimal("0.000001"))
        if peak_equity > Decimal("0")
        else Decimal("0")
    )

    prior_series = await repository.get_completed_equity_series(
        execution_mode=run.execution_mode,
        portfolio_key=run.portfolio_key,
        limit=70,
        before_date=run.rebalance_date,
    )
    consec_equities = _extract_consecutive_equity_tail(
        prior_series,
        current_date=run.rebalance_date,
        current_equity=equity,
    )
    rv20 = compute_realized_portfolio_vol(consec_equities, 20)
    rv60 = compute_realized_portfolio_vol(consec_equities, 60)

    submitted_count = len(all_orders)
    filled_count = sum(1 for o in all_orders if o.status in {"FILLED", "PARTIALLY_FILLED"})
    failed_count = sum(1 for o in all_orders if o.status == "FAILED")

    await repository.update_run_fields(
        run.run_id,
        {
            "status": "COMPLETED",
            "equity_usd": equity,
            "free_cash_usd": free_cash,
            "peak_equity_usd": peak_equity,
            "drawdown_pct": drawdown_pct,
            "trend_gross_weight": trend_gross,
            "carry_weight": carry_weight,
            "cash_weight": cash_weight,
            "realized_vol_20d": rv20.quantize(Decimal("0.000001")) if rv20 is not None else None,
            "realized_vol_60d": rv60.quantize(Decimal("0.000001")) if rv60 is not None else None,
            "orders_submitted": submitted_count,
            "orders_failed": failed_count,
            "completed_at": now_utc,
        },
    )

    return {
        "status": "COMPLETED",
        "equity_usd": equity,
        "free_cash_usd": free_cash,
        "trend_gross_weight": trend_gross,
        "carry_weight": carry_weight,
        "cash_weight": cash_weight,
        "orders_submitted": submitted_count,
        "orders_filled": filled_count,
        "orders_ambiguous": 0,
        "orders_failed": failed_count,
    }


async def execute_two_phase_orders(  # noqa: C901, PLR0912, PLR0913, PLR0915
    *,
    run: RebalanceRunRecord,
    repository: Track2Repository,
    executor: Any,
    portfolio_loader: Callable[..., Awaitable[PortfolioState]],
    config: Track2SizingConfig,
    execution_prices: Mapping[str, Decimal] | None = None,
    now_utc: datetime | None = None,
) -> dict[str, Any]:
    """Execute or resume Phase 1 (SELLING) then Phase 2 (BUYING) strictly from durable orders.

    Never regenerates `client_order_id` or `intended_qty` for already-persisted orders.
    Any unresolved Phase 1 SELL (`AMBIGUOUS`/`HALTED`/`PLANNED`/`SUBMITTED`) halts Phase 2
    and leaves the run in `RECONCILING`; definite `FAILED` Phase 1 SELLs transition the run
    to terminal `FAILED` (also halting Phase 2).
    """
    ts = now_utc or datetime.now(UTC)

    # Phase 1: SELLING (strictly lexicographic via repository ORDER BY symbol ASC)
    sell_orders = await repository.list_run_orders(run.run_id, phase="SELL")
    pending_sells = [o for o in sell_orders if o.status not in _RESOLVED_ORDER_STATUSES]
    if pending_sells:
        await repository.update_run_fields(run.run_id, {"status": "SELLING"})

    sell_ambiguous = 0
    sell_halted = False
    for order in pending_sells:
        exec_price = (execution_prices or {}).get(order.symbol, order.reference_price)
        outcome = await executor.execute_order(
            order,
            rebalance_date=run.rebalance_date,
            execution_price=exec_price,
            fill_time=ts,
        )
        if outcome.status == "HALTED":
            sell_halted = True
            sell_ambiguous += 1
            break
        if outcome.status == "AMBIGUOUS":
            sell_ambiguous += 1

    # Re-check persisted Phase 1 SELL orders: ANY unresolved or failed SELL blocks Phase 2!
    sell_orders_after = await repository.list_run_orders(run.run_id, phase="SELL")
    sell_pending_or_ambiguous = [
        o for o in sell_orders_after if o.status in {"PLANNED", "SUBMITTED", "AMBIGUOUS"}
    ]
    sell_failed = [o for o in sell_orders_after if o.status == "FAILED"]

    if sell_halted or sell_ambiguous > 0 or sell_pending_or_ambiguous:
        await repository.update_run_fields(
            run.run_id,
            {
                "status": "RECONCILING",
                "orders_submitted": len(sell_orders_after),
                "orders_failed": len(sell_failed),
            },
        )
        return {
            "status": "RECONCILING",
            "equity_usd": run.equity_usd,
            "free_cash_usd": run.free_cash_usd,
            "trend_gross_weight": run.trend_gross_weight,
            "carry_weight": run.carry_weight,
            "cash_weight": run.cash_weight,
            "orders_submitted": len(sell_orders_after),
            "orders_filled": sum(
                1 for o in sell_orders_after if o.status in {"FILLED", "PARTIALLY_FILLED"}
            ),
            "orders_ambiguous": max(sell_ambiguous, len(sell_pending_or_ambiguous)),
            "orders_failed": len(sell_failed),
        }

    if sell_failed:
        return await _persist_terminal_failed_run(
            run=run,
            repository=repository,
            portfolio_loader=portfolio_loader,
            orders_after=sell_orders_after,
            failed_count=len(sell_failed),
        )

    # Phase 2: BUYING — resume existing persisted BUY orders if crash occurred mid-BUYING;
    # otherwise refresh free USDT cash & fresh marks after Phase 1 SELLs and persist BUYs first.
    buy_orders = await repository.list_run_orders(run.run_id, phase="BUY")
    if not buy_orders:
        sell_cash_delta = _compute_realized_cash_delta(sell_orders_after)
        refreshed = await _call_portfolio_loader(portfolio_loader, sell_cash_delta)
        target_rows = await repository.load_target_weights(run.run_id)
        target_weight_map = {tw.symbol: float(tw.risk_adjusted_target_weight) for tw in target_rows}
        # Preserve fresh post-SELL `refreshed.marks`; only backfill missing symbols.
        mark_map = dict(refreshed.marks)
        for tw in target_rows:
            if tw.symbol not in mark_map and tw.mark_price is not None and tw.mark_price > 0:
                mark_map[tw.symbol] = tw.mark_price
        if execution_prices:
            for sym, price in execution_prices.items():
                if sym not in mark_map and price > Decimal("0"):
                    mark_map[sym] = price

        buy_deltas = build_buy_deltas(
            rebalance_date=run.rebalance_date,
            current_holdings=refreshed.holdings,
            target_weights=target_weight_map,
            mark_prices=mark_map,
            equity_usd=refreshed.equity_usd,
            available_usdt=refreshed.free_cash_usd,
            cash_reserve_pct=Decimal(str(config.cash_reserve_pct)),
            max_gross_leverage=Decimal(str(config.max_gross_leverage)),
            fee_slippage_buffer_rate=_DEFAULT_BUY_FEE_SLIPPAGE_BUFFER,
            max_invested_usd=refreshed.live_max_equity_usd,
            execution_mode=run.execution_mode,
            portfolio_key=run.portfolio_key,
        )
        if buy_deltas:
            buy_records = [
                RebalanceOrderRecord(
                    rebalance_order_id=uuid4(),
                    run_id=run.run_id,
                    phase="BUY",
                    symbol=d.symbol,
                    side="BUY",
                    client_order_id=d.client_order_id,
                    decision_id=d.decision_id,
                    intended_qty=d.quantity,
                    reference_price=d.reference_price,
                    status="PLANNED",
                )
                for d in buy_deltas
            ]
            buy_decisions = [
                build_trading_decision_for_delta(
                    d,
                    timestamp=ts,
                    target_vol=config.target_vol,
                )
                for d in buy_deltas
            ]
            await repository.save_phase_orders_and_decisions(
                run.run_id,
                orders=buy_records,
                decisions=buy_decisions,
                new_run_status="BUYING",
            )
            buy_orders = await repository.list_run_orders(run.run_id, phase="BUY")

    pending_buys = [o for o in buy_orders if o.status not in _RESOLVED_ORDER_STATUSES]
    if pending_buys:
        await repository.update_run_fields(run.run_id, {"status": "BUYING"})

    buy_ambiguous = 0
    buy_halted = False
    for order in pending_buys:
        exec_price = (execution_prices or {}).get(order.symbol, order.reference_price)
        outcome = await executor.execute_order(
            order,
            rebalance_date=run.rebalance_date,
            execution_price=exec_price,
            fill_time=ts,
        )
        if outcome.status == "HALTED":
            buy_halted = True
            buy_ambiguous += 1
            break
        if outcome.status == "AMBIGUOUS":
            buy_ambiguous += 1

    all_orders_after = await repository.list_run_orders(run.run_id)
    buy_pending_or_ambiguous = [
        o
        for o in all_orders_after
        if o.phase == "BUY" and o.status in {"PLANNED", "SUBMITTED", "AMBIGUOUS"}
    ]
    all_failed = [o for o in all_orders_after if o.status == "FAILED"]

    if buy_halted or buy_ambiguous > 0 or buy_pending_or_ambiguous:
        await repository.update_run_fields(
            run.run_id,
            {
                "status": "RECONCILING",
                "orders_submitted": len(all_orders_after),
                "orders_failed": len(all_failed),
            },
        )
        return {
            "status": "RECONCILING",
            "equity_usd": run.equity_usd,
            "free_cash_usd": run.free_cash_usd,
            "trend_gross_weight": run.trend_gross_weight,
            "carry_weight": run.carry_weight,
            "cash_weight": run.cash_weight,
            "orders_submitted": len(all_orders_after),
            "orders_filled": sum(
                1 for o in all_orders_after if o.status in {"FILLED", "PARTIALLY_FILLED"}
            ),
            "orders_ambiguous": max(buy_ambiguous, len(buy_pending_or_ambiguous)),
            "orders_failed": len(all_failed),
        }

    if all_failed:
        return await _persist_terminal_failed_run(
            run=run,
            repository=repository,
            portfolio_loader=portfolio_loader,
            orders_after=all_orders_after,
            failed_count=len(all_failed),
        )

    return await finalize_completed_run(
        run=run,
        repository=repository,
        portfolio_loader=portfolio_loader,
        now_utc=ts,
    )


async def recover_incomplete_run(
    *,
    run: RebalanceRunRecord,
    repository: Track2Repository,
    executor: Any,
    portfolio_loader: Callable[..., Awaitable[PortfolioState]],
    config: Track2SizingConfig,
    execution_prices: Mapping[str, Decimal] | None = None,
    now_utc: datetime | None = None,
) -> dict[str, Any]:
    """Resume a `PLANNED`/`SELLING`/`BUYING`/`RECONCILING` run cleanly without duplicating orders."""
    if run.status == "COMPLETED":
        all_orders = await repository.list_run_orders(run.run_id)
        return {
            "status": "COMPLETED",
            "equity_usd": run.equity_usd,
            "free_cash_usd": run.free_cash_usd,
            "trend_gross_weight": run.trend_gross_weight,
            "carry_weight": run.carry_weight,
            "cash_weight": run.cash_weight,
            "orders_submitted": len(all_orders),
            "orders_filled": sum(
                1 for o in all_orders if o.status in {"FILLED", "PARTIALLY_FILLED"}
            ),
            "orders_ambiguous": 0,
            "orders_failed": run.orders_failed,
        }
    if run.status == "PREPARING":
        raise ValueError("Cannot recover PREPARING run directly; caller must plan run first")

    return await execute_two_phase_orders(
        run=run,
        repository=repository,
        executor=executor,
        portfolio_loader=portfolio_loader,
        config=config,
        execution_prices=execution_prices,
        now_utc=now_utc,
    )
