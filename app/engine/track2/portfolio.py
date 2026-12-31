"""Authoritative Paper and Live portfolio state loaders for Track 2."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from datetime import UTC, date, datetime
from decimal import Decimal
from typing import Any, Literal
from uuid import UUID


class PortfolioValuationError(RuntimeError):
    """Raised fail-closed when authoritative portfolio valuation cannot be trusted."""


@dataclass(frozen=True)
class PortfolioState:
    """Authoritative Spot portfolio holdings, free cash, marks, and weights."""

    execution_mode: Literal["paper", "live"]
    portfolio_key: str
    paper_session_id: UUID | None
    equity_usd: Decimal
    free_cash_usd: Decimal
    holdings: dict[str, Decimal]
    marks: dict[str, Decimal]
    weights: dict[str, float]
    unpriced_assets: tuple[str, ...]
    observed_at: datetime
    live_max_equity_usd: Decimal | None = None


async def load_paper_portfolio_state(  # noqa: PLR0913
    repository: Any,
    *,
    portfolio_key: str,
    starting_balance_usd: Decimal,
    history_origin_date: date,
    mark_prices: Mapping[str, Decimal],
    stranded_symbols: frozenset[str] = frozenset(),
    fallback_marks: Mapping[str, Decimal] | None = None,
    now_utc: datetime | None = None,
) -> PortfolioState:
    """Load isolated Track 2 paper cash & holdings strictly scoped by `paper_session_id`.

    Held `HEALTHY`/`FORCE_EXIT_TRADABLE` symbols missing positive marks fail closed.
    Held `NON_TRADABLE_STRANDED` symbols use `fallback_marks` (or `0` valuation if delisted)
    so healthy symbols can still rebalance cleanly.
    """
    session = await repository.get_or_create_paper_session(
        portfolio_key=portfolio_key,
        starting_balance_usd=starting_balance_usd,
        history_origin_date=history_origin_date,
    )
    raw_positions: dict[str, Decimal] = await repository.load_paper_positions(
        session.paper_session_id,
    )

    holdings: dict[str, Decimal] = {}
    marks: dict[str, Decimal] = {
        sym.strip().upper(): price
        for sym, price in mark_prices.items()
        if price.is_finite() and price > Decimal("0")
    }
    fb_marks = {
        sym.strip().upper(): price
        for sym, price in (fallback_marks or {}).items()
        if price.is_finite() and price > Decimal("0")
    }
    stranded_norm = {s.strip().upper() for s in stranded_symbols}
    unpriced: list[str] = []
    unpriced_stranded: list[str] = []
    holdings_value = Decimal("0")

    for sym, qty in sorted(raw_positions.items()):
        norm = sym.strip().upper()
        if qty <= Decimal("0"):
            continue
        holdings[norm] = qty
        mark = marks.get(norm)
        if mark is None or not mark.is_finite() or mark <= Decimal("0"):
            if norm in stranded_norm:
                fb = fb_marks.get(norm)
                if fb is not None:
                    marks[norm] = fb
                    holdings_value += qty * fb
                else:
                    unpriced_stranded.append(norm)
            else:
                unpriced.append(norm)
        else:
            holdings_value += qty * mark

    if unpriced:
        raise PortfolioValuationError(
            f"Paper portfolio has held symbols without valid mark prices: {unpriced!r}",
        )

    free_cash = session.cash_usd
    equity_usd = free_cash + holdings_value
    weights: dict[str, float] = {}
    if equity_usd > Decimal("0"):
        for sym, qty in holdings.items():
            if sym in marks:
                weights[sym] = float((qty * marks[sym]) / equity_usd)

    return PortfolioState(
        execution_mode="paper",
        portfolio_key=portfolio_key,
        paper_session_id=session.paper_session_id,
        equity_usd=equity_usd,
        free_cash_usd=free_cash,
        holdings=holdings,
        marks=marks,
        weights=weights,
        unpriced_assets=tuple(sorted(unpriced_stranded)),
        observed_at=now_utc or datetime.now(UTC),
    )


async def load_live_portfolio_state(  # noqa: C901, PLR0912, PLR0913
    router_client: Any,
    *,
    portfolio_key: str,
    managed_symbols: Sequence[str],
    live_max_equity_usd: Decimal,
    expected_execution_env: str | None = None,
    prior_sleeve_cash_usd: Decimal | None = None,
    realized_cash_delta_usd: Decimal = Decimal("0"),
    stranded_symbols: frozenset[str] = frozenset(),
    fallback_marks: Mapping[str, Decimal] | None = None,
) -> PortfolioState:
    """Load fresh live Spot balances/marks via Router `GET /internal/spot-portfolio`.

    Stateful sleeve cash tracking prevents two critical shared-wallet failure modes:
    1. On losses: never siphons unallocated wallet USDT beyond `prior_sleeve_cash_usd`
       (preserving true drawdown & DD-halt detection).
    2. On profitable exits: preserves realized sleeve profits in NAV (`equity_usd`) so
       taking profit into USDT never triggers a fake drawdown halt, while `build_buy_deltas`
       still enforces `max_invested_usd = live_max_equity_usd`.
    Fails closed if any managed asset has `locked > 0` or any non-stranded managed asset is unpriced.
    """
    if not live_max_equity_usd.is_finite() or live_max_equity_usd <= Decimal("0"):
        raise PortfolioValuationError(
            f"live_max_equity_usd must be finite and > 0, got {live_max_equity_usd!r}",
        )

    snapshot = await router_client.get_spot_portfolio()
    if not snapshot.can_trade:
        raise PortfolioValuationError("Spot account reports can_trade=False; failing closed")
    if expected_execution_env and snapshot.execution_env != expected_execution_env:
        raise PortfolioValuationError(
            f"Router execution_env mismatch: expected {expected_execution_env!r}, "
            f"got {snapshot.execution_env!r}",
        )

    managed_set = {s.strip().upper() for s in managed_symbols if s.strip()}
    stranded_norm = {s.strip().upper() for s in stranded_symbols}
    managed_bases = {s[:-4] for s in managed_set if s.endswith("USDT")}
    stranded_bases = {s[:-4] for s in stranded_norm if s.endswith("USDT")}
    fb_marks = {
        sym.strip().upper(): price
        for sym, price in (fallback_marks or {}).items()
        if price.is_finite() and price > Decimal("0")
    }

    unpriced_non_stranded = tuple(
        sorted(
            a
            for a in snapshot.unpriced_assets
            if a.strip().upper() in managed_bases and a.strip().upper() not in stranded_bases
        ),
    )
    if unpriced_non_stranded:
        raise PortfolioValuationError(
            f"Spot portfolio contains unpriced managed assets: {unpriced_non_stranded!r}",
        )

    holdings: dict[str, Decimal] = {}
    marks: dict[str, Decimal] = {}
    managed_holdings_value = Decimal("0")

    for entry in snapshot.balances:
        asset = entry.asset.strip().upper()
        if asset == "USDT":
            continue
        symbol = f"{asset}USDT"
        if symbol not in managed_set:
            continue
        if entry.locked > Decimal("0"):
            raise PortfolioValuationError(
                f"Managed Spot symbol {symbol} has locked balance {entry.locked}; failing closed",
            )
        if entry.free <= Decimal("0"):
            continue
        if entry.usdt_mark is None or entry.usdt_mark <= Decimal("0"):
            if symbol in stranded_norm:
                holdings[symbol] = entry.free
                fb = fb_marks.get(symbol)
                if fb is not None:
                    marks[symbol] = fb
                    managed_holdings_value += entry.free * fb
                continue
            raise PortfolioValuationError(f"Missing positive USDT mark for held symbol {symbol}")
        holdings[symbol] = entry.free
        marks[symbol] = entry.usdt_mark
        managed_holdings_value += entry.free * entry.usdt_mark

    if prior_sleeve_cash_usd is None:
        # Initial sleeve bootstrap: cap initial cash allocation inside live_max_equity_usd.
        initial_cap = max(Decimal("0"), live_max_equity_usd - managed_holdings_value)
        allocated_free_cash = min(snapshot.available_usdt, initial_cap)
    else:
        # Subsequent runs / intra-run phase refreshes: track realized sleeve cash without
        # siphoning unallocated wallet USDT on losses or erasing profits on exits.
        expected_cash = max(Decimal("0"), prior_sleeve_cash_usd + realized_cash_delta_usd)
        allocated_free_cash = min(snapshot.available_usdt, expected_cash)

    equity_usd = managed_holdings_value + allocated_free_cash

    weights: dict[str, float] = {}
    if equity_usd > Decimal("0"):
        for sym, qty in holdings.items():
            if sym in marks:
                weights[sym] = float((qty * marks[sym]) / equity_usd)

    return PortfolioState(
        execution_mode="live",
        portfolio_key=portfolio_key,
        paper_session_id=None,
        equity_usd=equity_usd,
        free_cash_usd=allocated_free_cash,
        holdings=holdings,
        marks=marks,
        weights=weights,
        unpriced_assets=snapshot.unpriced_assets,
        observed_at=snapshot.observed_at,
        live_max_equity_usd=live_max_equity_usd,
    )
