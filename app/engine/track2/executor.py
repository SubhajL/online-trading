"""Two-phase SELL-then-BUY order delta builder and Paper/Live Spot executors."""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass
from datetime import UTC, date, datetime
from decimal import ROUND_DOWN, Decimal
import hashlib
import logging
import re
from typing import Any, Literal
from uuid import UUID, uuid5

from app.engine.adapters.router_client.http_client import (
    PlaceSpotOrderRequest,
    RouterCircuitOpenError,
    RouterHTTPError,
    RouterProtocolError,
    RouterTransportError,
)
from app.engine.models import OrderType, TradingDecision
from app.engine.track2.config import Track2SizingConfig
from app.engine.track2.repository import RebalanceOrderRecord

logger = logging.getLogger(__name__)

TRACK2_DECISION_NAMESPACE = UUID("a3f7d8b4-9c42-4f6a-8e15-1b2c3d4e5f60")
_CLIENT_ORDER_ID_RE = re.compile(r"^[a-zA-Z0-9-_]{1,36}$")
_QTY_QUANT = Decimal("0.00000001")
_VIP0_TAKER_FEE_RATE = Decimal("0.0010")  # 10 bps Binance VIP-0 Spot taker fee


@dataclass(frozen=True)
class Track2OrderDelta:
    """Single deterministic Spot rebalance order delta."""

    rebalance_date: date
    symbol: str
    side: Literal["BUY", "SELL"]
    phase: Literal["SELL", "BUY"]
    quantity: Decimal
    reference_price: Decimal
    notional_usd: Decimal
    client_order_id: str
    decision_id: UUID
    reason: str = ""


@dataclass(frozen=True)
class OrderExecutionOutcome:
    """Normalized execution result from Paper or Live Spot executor."""

    client_order_id: str
    symbol: str
    side: str
    status: Literal["FILLED", "PARTIALLY_FILLED", "AMBIGUOUS", "FAILED", "HALTED"]
    executed_qty: Decimal
    average_fill_price: Decimal | None
    fee_usd: Decimal
    error: str | None = None
    idempotent_replay: bool = False


def _scope_tag(execution_mode: str | None, portfolio_key: str | None) -> str | None:
    if execution_mode is None and portfolio_key is None:
        return None
    mode = (execution_mode or "").strip().lower()
    key = (portfolio_key or "").strip()
    return hashlib.sha256(f"{mode}:{key}".encode()).hexdigest()[:6]


def track2_client_order_id(
    rebalance_date: date,
    symbol: str,
    side: Literal["BUY", "SELL"],
    *,
    execution_mode: str | None = None,
    portfolio_key: str | None = None,
) -> str:
    """Deterministic <=36-char client_order_id for Track 2 daily Spot rebalances.

    When `execution_mode` or `portfolio_key` is supplied, embeds a 6-char deterministic
    scope tag (`t2-YYYYMMDD-<tag6>-<SYMBOL>-<B|S>`) so multiple portfolios and paper/live
    runs never collide on `paper_orders.client_order_id` or `router_single_order_reservations`.
    """
    norm_sym = symbol.strip().upper()
    norm_side = side.strip().upper()
    if norm_side not in {"BUY", "SELL"}:
        raise ValueError(f"Invalid side: {side!r}")
    tag = _scope_tag(execution_mode, portfolio_key)
    if tag is not None:
        cid = f"t2-{rebalance_date:%Y%m%d}-{tag}-{norm_sym}-{norm_side[0]}"
    else:
        cid = f"t2-{rebalance_date:%Y%m%d}-{norm_sym}-{norm_side[0]}"
    if not _CLIENT_ORDER_ID_RE.match(cid):
        raise ValueError(f"Generated client_order_id {cid!r} violates Binance length/charset rules")
    return cid


def track2_decision_id(
    rebalance_date: date,
    symbol: str,
    side: Literal["BUY", "SELL"],
    *,
    execution_mode: str | None = None,
    portfolio_key: str | None = None,
) -> UUID:
    """Deterministic UUIDv5 decision_id linking Track 2 orders to `trading_decisions`."""
    norm_sym = symbol.strip().upper()
    norm_side = side.strip().upper()
    if norm_side not in {"BUY", "SELL"}:
        raise ValueError(f"Invalid side: {side!r}")
    if execution_mode is not None or portfolio_key is not None:
        mode = (execution_mode or "").strip().lower()
        key = (portfolio_key or "").strip()
        seed = f"{mode}:{key}:{rebalance_date.isoformat()}:{norm_sym}:{norm_side}"
    else:
        seed = f"{rebalance_date.isoformat()}:{norm_sym}:{norm_side}"
    return uuid5(TRACK2_DECISION_NAMESPACE, seed)


def build_trading_decision_for_delta(
    delta: Track2OrderDelta,
    *,
    timestamp: datetime,
    target_vol: float,
) -> TradingDecision:
    """Construct canonical `TradingDecision` audit row persisted before submission."""
    return TradingDecision(
        decision_id=delta.decision_id,
        venue="SPOT",
        symbol=delta.symbol,
        timestamp=timestamp,
        action=delta.side,
        entry_price=delta.reference_price,
        quantity=delta.quantity,
        order_type=OrderType.MARKET,
        confidence=Decimal("1.000"),
        reasoning=(
            f"track2_sleeve_a:{delta.phase.lower()}:tv={target_vol:.2f}:"
            f"date={delta.rebalance_date.isoformat()}:{delta.reason or 'rebalance'}"
        ),
    )


def _quantize_qty_down(qty: Decimal) -> Decimal:
    return qty.quantize(_QTY_QUANT, rounding=ROUND_DOWN)


def build_sell_deltas(  # noqa: PLR0913
    *,
    rebalance_date: date,
    current_holdings: Mapping[str, Decimal],
    target_weights: Mapping[str, float],
    mark_prices: Mapping[str, Decimal],
    equity_usd: Decimal,
    min_notional_usd: Decimal = Decimal("10"),
    reasons: Mapping[str, str] | None = None,
    execution_mode: str | None = None,
    portfolio_key: str | None = None,
) -> list[Track2OrderDelta]:
    """Build Phase 1 SELL deltas in strict lexicographic symbol order."""
    if equity_usd < Decimal("0"):
        raise ValueError(f"equity_usd must be >= 0, got {equity_usd!r}")

    deltas: list[Track2OrderDelta] = []
    for sym in sorted(current_holdings.keys()):
        held_qty = current_holdings[sym]
        if held_qty <= Decimal("0"):
            continue
        price = mark_prices.get(sym)
        if price is None or not price.is_finite() or price <= Decimal("0"):
            continue
        target_w = Decimal(str(max(0.0, float(target_weights.get(sym, 0.0)))))

        if target_w <= Decimal("0"):
            sell_qty = _quantize_qty_down(held_qty)
            reason = (reasons or {}).get(sym, "full_exit")
        else:
            target_qty = (target_w * equity_usd) / price
            if held_qty <= target_qty:
                continue
            sell_qty = _quantize_qty_down(held_qty - target_qty)
            reason = (reasons or {}).get(sym, "trim")

        if sell_qty <= Decimal("0"):
            continue
        notional = (sell_qty * price).quantize(_QTY_QUANT, rounding=ROUND_DOWN)
        if notional < min_notional_usd:
            continue

        deltas.append(
            Track2OrderDelta(
                rebalance_date=rebalance_date,
                symbol=sym,
                side="SELL",
                phase="SELL",
                quantity=sell_qty,
                reference_price=price,
                notional_usd=notional,
                client_order_id=track2_client_order_id(
                    rebalance_date,
                    sym,
                    "SELL",
                    execution_mode=execution_mode,
                    portfolio_key=portfolio_key,
                ),
                decision_id=track2_decision_id(
                    rebalance_date,
                    sym,
                    "SELL",
                    execution_mode=execution_mode,
                    portfolio_key=portfolio_key,
                ),
                reason=reason,
            ),
        )
    return deltas


def build_buy_deltas(  # noqa: PLR0913
    *,
    rebalance_date: date,
    current_holdings: Mapping[str, Decimal],
    target_weights: Mapping[str, float],
    mark_prices: Mapping[str, Decimal],
    equity_usd: Decimal,
    available_usdt: Decimal,
    cash_reserve_pct: Decimal = Decimal("0.02"),
    max_gross_leverage: Decimal = Decimal("1.0"),
    min_notional_usd: Decimal = Decimal("10"),
    fee_slippage_buffer_rate: Decimal = Decimal("0"),
    max_invested_usd: Decimal | None = None,
    reasons: Mapping[str, str] | None = None,
    execution_mode: str | None = None,
    portfolio_key: str | None = None,
) -> list[Track2OrderDelta]:
    """Build Phase 2 BUY deltas in strict lexicographic order inside realized cash & gross cap."""
    if equity_usd <= Decimal("0") or available_usdt <= Decimal("0"):
        return []
    if fee_slippage_buffer_rate < Decimal("0"):
        raise ValueError(
            f"fee_slippage_buffer_rate must be >= 0, got {fee_slippage_buffer_rate!r}",
        )

    reserve_usd = equity_usd * cash_reserve_pct
    spendable_cash = max(Decimal("0"), available_usdt - reserve_usd)
    cost_factor = Decimal("1") + fee_slippage_buffer_rate
    # Net spendable notional before fee + slippage so total execution cost <= spendable_cash
    notional_cash_budget = spendable_cash / cost_factor

    current_invested = Decimal("0")
    for sym, qty in current_holdings.items():
        if qty > Decimal("0") and sym in mark_prices and mark_prices[sym] > Decimal("0"):
            current_invested += qty * mark_prices[sym]

    gross_ceiling = equity_usd * max_gross_leverage
    if max_invested_usd is not None:
        gross_ceiling = min(gross_ceiling, max_invested_usd)
    gross_room = max(Decimal("0"), gross_ceiling - current_invested)
    total_budget = min(notional_cash_budget, gross_room)
    if total_budget < min_notional_usd:
        return []

    desired_notional: list[tuple[str, Decimal, Decimal]] = []
    for sym in sorted(target_weights.keys()):
        target_w = Decimal(str(max(0.0, float(target_weights[sym]))))
        if target_w <= Decimal("0"):
            continue
        price = mark_prices.get(sym)
        if price is None or not price.is_finite() or price <= Decimal("0"):
            continue
        held_qty = current_holdings.get(sym, Decimal("0"))
        current_val = max(Decimal("0"), held_qty) * price
        target_val = target_w * min(equity_usd, gross_ceiling)
        delta_val = target_val - current_val
        if delta_val >= min_notional_usd:
            desired_notional.append((sym, delta_val, price))

    if not desired_notional:
        return []

    sum_desired = sum((d[1] for d in desired_notional), Decimal("0"))
    scale = (
        min(Decimal("1"), total_budget / sum_desired)
        if sum_desired > Decimal("0")
        else Decimal("0")
    )

    deltas: list[Track2OrderDelta] = []
    remaining_budget = total_budget
    for sym, raw_notional, price in desired_notional:
        alloc_notional = min(raw_notional * scale, remaining_budget)
        buy_qty = _quantize_qty_down(alloc_notional / price)
        if buy_qty <= Decimal("0"):
            continue
        actual_notional = (buy_qty * price).quantize(_QTY_QUANT, rounding=ROUND_DOWN)
        if actual_notional < min_notional_usd or actual_notional > remaining_budget:
            continue
        remaining_budget -= actual_notional
        deltas.append(
            Track2OrderDelta(
                rebalance_date=rebalance_date,
                symbol=sym,
                side="BUY",
                phase="BUY",
                quantity=buy_qty,
                reference_price=price,
                notional_usd=actual_notional,
                client_order_id=track2_client_order_id(
                    rebalance_date,
                    sym,
                    "BUY",
                    execution_mode=execution_mode,
                    portfolio_key=portfolio_key,
                ),
                decision_id=track2_decision_id(
                    rebalance_date,
                    sym,
                    "BUY",
                    execution_mode=execution_mode,
                    portfolio_key=portfolio_key,
                ),
                reason=(reasons or {}).get(sym, "allocate"),
            ),
        )
    return deltas


class Track2PaperSpotExecutor:
    """Paper Spot executor filling at day-D open + 10 bps VIP-0 fee + per-symbol slippage."""

    def __init__(  # noqa: PLR0913
        self,
        *,
        repository: Any,
        config: Track2SizingConfig,
        portfolio_key: str,
        paper_session_id: UUID | None = None,
        starting_balance_usd: Decimal = Decimal("100000"),
        history_origin_date: date | None = None,
        taker_fee_rate: Decimal = _VIP0_TAKER_FEE_RATE,
    ) -> None:
        self._repository = repository
        self._config = config
        self._paper_session_id = paper_session_id
        self._portfolio_key = portfolio_key
        self._starting_balance_usd = starting_balance_usd
        self._history_origin_date = history_origin_date
        self._taker_fee_rate = taker_fee_rate

    async def _ensure_paper_session_id(self, rebalance_date: date) -> UUID:
        if self._paper_session_id is not None:
            return self._paper_session_id
        origin = self._history_origin_date or rebalance_date
        session = await self._repository.get_or_create_paper_session(
            portfolio_key=self._portfolio_key,
            starting_balance_usd=self._starting_balance_usd,
            history_origin_date=origin,
        )
        self._paper_session_id = session.paper_session_id
        return self._paper_session_id

    async def execute_order(
        self,
        order: RebalanceOrderRecord,
        *,
        rebalance_date: date,
        execution_price: Decimal | None = None,
        fill_time: datetime | None = None,
    ) -> OrderExecutionOutcome:
        base_price = execution_price if execution_price is not None else order.reference_price
        if not base_price.is_finite() or base_price <= Decimal("0"):
            return OrderExecutionOutcome(
                client_order_id=order.client_order_id,
                symbol=order.symbol,
                side=order.side,
                status="FAILED",
                executed_qty=Decimal("0"),
                average_fill_price=None,
                fee_usd=Decimal("0"),
                error=f"Invalid paper execution_price: {base_price!r}",
            )

        slip_bps = Decimal(str(self._config.spot_slippage_bps_for(order.symbol)))
        slip_frac = slip_bps / Decimal("10000")
        if order.side == "BUY":
            fill_price = (base_price * (Decimal("1") + slip_frac)).quantize(_QTY_QUANT)
        else:
            fill_price = (base_price * (Decimal("1") - slip_frac)).quantize(_QTY_QUANT)

        notional = order.intended_qty * fill_price
        fee_usd = (notional * self._taker_fee_rate).quantize(_QTY_QUANT)
        slippage_usd = (order.intended_qty * abs(fill_price - base_price)).quantize(_QTY_QUANT)
        ts = fill_time or datetime.now(UTC)
        candle_open = datetime(
            rebalance_date.year,
            rebalance_date.month,
            rebalance_date.day,
            tzinfo=UTC,
        )

        try:
            paper_session_id = await self._ensure_paper_session_id(rebalance_date)
            committed = await self._repository.record_paper_execution_tx(
                paper_session_id=paper_session_id,
                portfolio_key=self._portfolio_key,
                rebalance_order_id=order.rebalance_order_id,
                client_order_id=order.client_order_id,
                symbol=order.symbol,
                side=order.side,
                quantity=order.intended_qty,
                fill_price=fill_price,
                fee_usd=fee_usd,
                slippage_usd=slippage_usd,
                fill_time=ts,
                candle_open_time=candle_open,
            )
            return OrderExecutionOutcome(
                client_order_id=order.client_order_id,
                symbol=order.symbol,
                side=order.side,
                status="FILLED",
                executed_qty=committed["executed_qty"],
                average_fill_price=committed["average_fill_price"],
                fee_usd=committed["fee_usd"],
                idempotent_replay=bool(committed.get("idempotent_replay", False)),
            )
        except Exception as exc:  # noqa: BLE001
            logger.exception("Paper execution failed for %s", order.client_order_id)
            if hasattr(self._repository, "update_rebalance_order"):
                await self._repository.update_rebalance_order(
                    order.rebalance_order_id,
                    status="FAILED",
                    last_error=str(exc),
                )
            return OrderExecutionOutcome(
                client_order_id=order.client_order_id,
                symbol=order.symbol,
                side=order.side,
                status="FAILED",
                executed_qty=Decimal("0"),
                average_fill_price=None,
                fee_usd=Decimal("0"),
                error=str(exc),
            )


class Track2LiveSpotExecutor:
    """Live Spot executor routing via landed S2 `RouterHTTPClient.place_order`."""

    def __init__(
        self,
        *,
        router_client: Any,
        repository: Any,
        correlation_store: Any | None = None,
    ) -> None:
        self._router = router_client
        self._repository = repository
        self._correlation_store = correlation_store

    async def execute_order(
        self,
        order: RebalanceOrderRecord,
        *,
        rebalance_date: date,
        execution_price: Decimal | None = None,
        fill_time: datetime | None = None,
    ) -> OrderExecutionOutcome:
        _ = execution_price, fill_time
        metadata = {
            "decision_id": str(order.decision_id),
            "venue": "SPOT",
            "strategy": "track2_sleeve_a",
            "rebalance_date": rebalance_date.isoformat(),
            "phase": order.phase,
        }

        if self._correlation_store is not None and hasattr(self._correlation_store, "register"):
            await self._correlation_store.register(
                client_order_id=order.client_order_id,
                metadata=metadata,
            )

        req = PlaceSpotOrderRequest(
            client_order_id=order.client_order_id,
            symbol=order.symbol,
            side=order.side,
            quantity=order.intended_qty,
            reference_price=order.reference_price,
            order_type="MARKET",
            is_futures=False,
            metadata=metadata,
        )

        try:
            result = await self._router.place_order(req)
        except RouterHTTPError as exc:
            if exc.status >= 500:
                await self._repository.update_rebalance_order(
                    order.rebalance_order_id,
                    status="AMBIGUOUS",
                    last_error=str(exc),
                )
                return OrderExecutionOutcome(
                    client_order_id=order.client_order_id,
                    symbol=order.symbol,
                    side=order.side,
                    status="AMBIGUOUS",
                    executed_qty=Decimal("0"),
                    average_fill_price=None,
                    fee_usd=Decimal("0"),
                    error=str(exc),
                )
            if exc.status == 423:
                # Router halted BEFORE exchange submission: leave order PLANNED so it can
                # resume cleanly once un-halted without tripping permanent failure.
                await self._repository.update_rebalance_order(
                    order.rebalance_order_id,
                    status="PLANNED",
                    last_error=str(exc),
                )
                return OrderExecutionOutcome(
                    client_order_id=order.client_order_id,
                    symbol=order.symbol,
                    side=order.side,
                    status="HALTED",
                    executed_qty=Decimal("0"),
                    average_fill_price=None,
                    fee_usd=Decimal("0"),
                    error=str(exc),
                )
            # 409 IDEMPOTENCY_CONFLICT or 400 validation failure -> fail-closed
            await self._repository.update_rebalance_order(
                order.rebalance_order_id,
                status="FAILED",
                last_error=str(exc),
            )
            return OrderExecutionOutcome(
                client_order_id=order.client_order_id,
                symbol=order.symbol,
                side=order.side,
                status="FAILED",
                executed_qty=Decimal("0"),
                average_fill_price=None,
                fee_usd=Decimal("0"),
                error=str(exc),
            )
        except (RouterTransportError, RouterProtocolError, RouterCircuitOpenError) as exc:
            await self._repository.update_rebalance_order(
                order.rebalance_order_id,
                status="AMBIGUOUS",
                last_error=str(exc),
            )
            return OrderExecutionOutcome(
                client_order_id=order.client_order_id,
                symbol=order.symbol,
                side=order.side,
                status="AMBIGUOUS",
                executed_qty=Decimal("0"),
                average_fill_price=None,
                fee_usd=Decimal("0"),
                error=str(exc),
            )

        mapped_status: Literal["FILLED", "PARTIALLY_FILLED", "FAILED"]
        if result.status == "FILLED":
            mapped_status = "FILLED"
        elif result.executed_qty > Decimal("0"):
            mapped_status = "PARTIALLY_FILLED"
        else:
            mapped_status = "FAILED"

        await self._repository.update_rebalance_order(
            order.rebalance_order_id,
            status=mapped_status,
            executed_qty=result.executed_qty,
            average_fill_price=(
                result.average_fill_price if result.executed_qty > Decimal("0") else None
            ),
            last_error=(
                None if mapped_status != "FAILED" else f"router terminal status={result.status}"
            ),
        )
        return OrderExecutionOutcome(
            client_order_id=result.client_order_id,
            symbol=result.symbol,
            side=result.side,
            status=mapped_status,
            executed_qty=result.executed_qty,
            average_fill_price=(
                result.average_fill_price if result.executed_qty > Decimal("0") else None
            ),
            fee_usd=Decimal("0"),
            idempotent_replay=result.idempotent_replay,
        )
