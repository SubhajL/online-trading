"""Track 2 Sleeve A daily rebalance orchestration service and live authorization fence."""

from __future__ import annotations

from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
import hashlib
import json
import logging
import math
from typing import Any, Literal
from uuid import UUID, uuid4

import numpy as np
import pandas as pd

from app.engine.models import Candle
from app.engine.track2.allocator import apply_rebalance_buffer, compute_daily_trend_targets
from app.engine.track2.barrier_poller import Track2BarrierPoller
from app.engine.track2.config import Track2SizingConfig
from app.engine.track2.executor import (
    build_sell_deltas,
    build_trading_decision_for_delta,
)
from app.engine.track2.portfolio import (
    PortfolioState,
    load_live_portfolio_state,
    load_paper_portfolio_state,
)
from app.engine.track2.recovery import execute_two_phase_orders, recover_incomplete_run
from app.engine.track2.repository import (
    RebalanceOrderRecord,
    RebalanceRunRecord,
    TargetWeightRecord,
    Track2Repository,
)
from app.engine.track2.risk import apply_production_risk_overlay
from app.engine.track2.universe import (
    MonitoringTagFeed,
    SymbolHealthStatus,
    SymbolHealthUnavailableError,
    check_spot_symbol_health,
)

logger = logging.getLogger(__name__)


class LiveAuthorizationError(RuntimeError):
    """Raised fail-closed when live trading authorization preconditions are not satisfied."""


@dataclass(frozen=True)
class LiveAuthorizationConfig:
    """Explicit safety fence required before `TRACK2_EXECUTION_MODE=live` can run."""

    i_understand_live_trading: bool
    live_max_equity_usd: Decimal
    expected_execution_env: str = "mainnet"
    legacy_spot_execution_active: bool = False


@dataclass(frozen=True)
class Track2RebalanceReport:
    """Summary returned after a Track 2 daily rebalance or recovery pass."""

    run_id: UUID
    rebalance_date: date
    execution_mode: str
    status: str
    barrier_status: str
    dd_halt_active: bool
    orders_submitted: int
    orders_filled: int
    orders_ambiguous: int
    orders_failed: int
    equity_usd: Decimal
    free_cash_usd: Decimal
    trend_gross_weight: Decimal
    carry_weight: Decimal
    cash_weight: Decimal
    stranded_symbols: tuple[str, ...] = ()
    forced_exit_symbols: tuple[str, ...] = ()


async def verify_live_authorization(
    *,
    auth: LiveAuthorizationConfig,
    router_client: Any,
) -> str:
    """Verify every P0-10 live Spot execution precondition fail-closed.

    Verifies:
    1. `I_UNDERSTAND_LIVE_TRADING=1`
    2. `TRACK2_LIVE_MAX_EQUITY_USD > 0`
    3. Zero conflicting legacy Spot execution
    4. Authenticated router client (`api_key` non-empty)
    5. Router `/readyz` == `"ready"`
    6. Router `/healthz` `execution_env` matches `expected_execution_env`
    7. Authenticated `/internal/spot-portfolio` succeeds with `can_trade=True` and matching
       `execution_env` when `router_client.get_spot_portfolio` is available.
    """
    if not auth.i_understand_live_trading:
        raise LiveAuthorizationError(
            "Live Track 2 execution requires I_UNDERSTAND_LIVE_TRADING=1",
        )
    if not auth.live_max_equity_usd.is_finite() or auth.live_max_equity_usd <= Decimal("0"):
        raise LiveAuthorizationError(
            "Live Track 2 execution requires TRACK2_LIVE_MAX_EQUITY_USD > 0",
        )
    if auth.legacy_spot_execution_active:
        raise LiveAuthorizationError(
            "Refusing live Track 2 execution while legacy Spot execution is active",
        )
    if router_client is None:
        raise LiveAuthorizationError("Live Track 2 execution requires an initialized router_client")
    api_key = getattr(router_client, "api_key", None)
    if not isinstance(api_key, str) or not api_key.strip():
        raise LiveAuthorizationError(
            "Live Track 2 execution requires an authenticated router_client (api_key missing)",
        )

    try:
        ready_payload = await router_client._make_request("GET", "/readyz")  # noqa: SLF001
    except Exception as exc:  # noqa: BLE001
        raise LiveAuthorizationError(f"Router /readyz check failed: {exc}") from exc
    if not isinstance(ready_payload, dict) or ready_payload.get("status") != "ready":
        raise LiveAuthorizationError(
            f"Router /readyz is not ready: {ready_payload!r}",
        )

    try:
        health_payload = await router_client.health_check()
    except Exception as exc:  # noqa: BLE001
        raise LiveAuthorizationError(f"Router /healthz check failed: {exc}") from exc
    observed_env = (
        str(health_payload.get("execution_env", "")).strip().lower()
        if isinstance(health_payload, dict)
        else ""
    )
    expected_env = auth.expected_execution_env.strip().lower()
    if not observed_env or observed_env != expected_env:
        raise LiveAuthorizationError(
            f"Router execution_env mismatch: expected {expected_env!r}, got {observed_env!r}",
        )

    # Probe authenticated /internal/spot-portfolio when available to verify ROUTER_API_KEY
    # and can_trade at startup rather than waiting until 00:00 UTC.
    if hasattr(router_client, "get_spot_portfolio"):
        try:
            portfolio_snap = await router_client.get_spot_portfolio()
        except Exception as exc:  # noqa: BLE001
            raise LiveAuthorizationError(
                f"Authenticated router /internal/spot-portfolio probe failed: {exc}",
            ) from exc
        if not getattr(portfolio_snap, "can_trade", False):
            raise LiveAuthorizationError("Router Spot account reports can_trade=False")
        snap_env = str(getattr(portfolio_snap, "execution_env", "")).strip().lower()
        if snap_env and snap_env != expected_env:
            raise LiveAuthorizationError(
                f"Router spot portfolio execution_env mismatch: "
                f"expected {expected_env!r}, got {snap_env!r}",
            )

    return observed_env


def _config_hash(config: Track2SizingConfig) -> str:
    payload = {
        "target_vol": config.target_vol,
        "max_core_weight": config.max_core_weight,
        "max_alt_weight": config.max_alt_weight,
        "max_gross_leverage": config.max_gross_leverage,
        "dd_halt_pct": config.dd_halt_pct,
        "cash_reserve_pct": config.cash_reserve_pct,
        "universe_symbols": list(config.universe_symbols),
        "core_symbols": list(config.core_symbols),
        "top_n_liquid": config.top_n_liquid,
    }
    return hashlib.sha256(json.dumps(payload, sort_keys=True).encode()).hexdigest()[:32]


def _candles_to_ohlcv_frames(
    candles_by_symbol: dict[str, list[Candle]],
    symbols: list[str],
) -> tuple[pd.DataFrame, pd.DataFrame, pd.DataFrame, pd.DataFrame, pd.DataFrame]:
    all_dates = sorted(
        {
            (c.open_time.astimezone(UTC) if c.open_time.tzinfo else c.open_time.replace(tzinfo=UTC))
            for bars in candles_by_symbol.values()
            for c in bars
        },
    )
    idx = pd.DatetimeIndex(all_dates, tz=UTC)
    open_df = pd.DataFrame(np.nan, index=idx, columns=symbols, dtype=np.float64)
    high_df = pd.DataFrame(np.nan, index=idx, columns=symbols, dtype=np.float64)
    low_df = pd.DataFrame(np.nan, index=idx, columns=symbols, dtype=np.float64)
    close_df = pd.DataFrame(np.nan, index=idx, columns=symbols, dtype=np.float64)
    qvol_df = pd.DataFrame(np.nan, index=idx, columns=symbols, dtype=np.float64)

    for sym in symbols:
        for bar in candles_by_symbol.get(sym, []):
            ts = (
                bar.open_time.astimezone(UTC)
                if bar.open_time.tzinfo
                else bar.open_time.replace(tzinfo=UTC)
            )
            open_df.at[ts, sym] = float(bar.open_price)
            high_df.at[ts, sym] = float(bar.high_price)
            low_df.at[ts, sym] = float(bar.low_price)
            close_df.at[ts, sym] = float(bar.close_price)
            qvol_df.at[ts, sym] = float(bar.quote_volume)

    return open_df, high_df, low_df, close_df, qvol_df


def _to_dec(val: float | None, quant: str = "0.000001") -> Decimal | None:
    if val is None or not math.isfinite(val):
        return None
    return Decimal(str(val)).quantize(Decimal(quant))


def _classify_weight_action(
    *,
    health: SymbolHealthStatus,
    pre_w: float,
    final_w: float,
    blocked: bool,
) -> str:
    if blocked:
        return "BLOCKED"
    if health == SymbolHealthStatus.NON_TRADABLE_STRANDED:
        return "STRANDED"
    if health == SymbolHealthStatus.FORCE_EXIT_TRADABLE:
        return "EXIT" if pre_w > 0.0 else "HOLD"
    if pre_w > 0.0 and final_w <= 0.0:
        return "EXIT"
    if final_w > pre_w + 1e-6:
        return "BUY"
    if final_w < pre_w - 1e-6:
        return "SELL"
    return "HOLD"


class Track2Service:
    """Orchestrates the full Track 2 Sleeve A daily rebalance lifecycle."""

    def __init__(  # noqa: PLR0913
        self,
        *,
        config: Track2SizingConfig,
        execution_mode: Literal["paper", "live"],
        portfolio_key: str,
        repository: Track2Repository,
        barrier_poller: Track2BarrierPoller,
        rest_client: Any,
        executor: Any,
        router_client: Any | None = None,
        live_auth: LiveAuthorizationConfig | None = None,
        tag_feed: MonitoringTagFeed | None = None,
        force_exit_symbols: frozenset[str] = frozenset(),
        starting_balance_usd: Decimal = Decimal("100000"),
        history_origin_date: date | None = None,
        clock: Callable[[], datetime] | None = None,
    ) -> None:
        if execution_mode not in {"paper", "live"}:
            raise ValueError(f"execution_mode must be 'paper' or 'live', got {execution_mode!r}")
        self._config = config
        self._execution_mode = execution_mode
        self._portfolio_key = portfolio_key
        self._repository = repository
        self._barrier_poller = barrier_poller
        self._rest_client = rest_client
        self._executor = executor
        self._router_client = router_client
        self._live_auth = live_auth
        self._tag_feed = tag_feed
        self._force_exit_symbols = force_exit_symbols
        self._starting_balance_usd = starting_balance_usd
        self._history_origin_date = history_origin_date
        self._clock = clock or (lambda: datetime.now(UTC))

    async def _discover_held_symbols(self, rebalance_date: date) -> tuple[set[str], UUID | None]:
        """Discover currently held symbols (including residuals removed from universe_symbols)."""
        if self._execution_mode == "paper":
            origin = self._history_origin_date or (
                rebalance_date - timedelta(days=max(self._config.warmup_days, 200))
            )
            session = await self._repository.get_or_create_paper_session(
                portfolio_key=self._portfolio_key,
                starting_balance_usd=self._starting_balance_usd,
                history_origin_date=origin,
            )
            held = await self._repository.load_paper_positions(session.paper_session_id)
            return set(held.keys()), session.paper_session_id

        prior_executed = await self._repository.get_latest_executed_run(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            before_date=rebalance_date,
        )
        if prior_executed is None:
            return set(), None
        rows = await self._repository.load_target_weights(prior_executed.run_id)
        return {tw.symbol for tw in rows if tw.held_qty > Decimal("0")}, None

    async def _load_portfolio(  # noqa: PLR0913
        self,
        *,
        rebalance_date: date,
        mark_prices: dict[str, Decimal],
        stranded_symbols: frozenset[str] = frozenset(),
        fallback_marks: dict[str, Decimal] | None = None,
        managed_symbols: list[str] | None = None,
        prior_live_cash_usd: Decimal | None = None,
        realized_cash_delta: Decimal = Decimal("0"),
    ) -> PortfolioState:
        if self._execution_mode == "paper":
            origin = self._history_origin_date or (
                rebalance_date - timedelta(days=max(self._config.warmup_days, 200))
            )
            return await load_paper_portfolio_state(
                self._repository,
                portfolio_key=self._portfolio_key,
                starting_balance_usd=self._starting_balance_usd,
                history_origin_date=origin,
                mark_prices=mark_prices,
                stranded_symbols=stranded_symbols,
                fallback_marks=fallback_marks,
                now_utc=self._clock(),
            )

        if self._live_auth is None or self._router_client is None:
            raise LiveAuthorizationError("Live mode requires live_auth and router_client")
        return await load_live_portfolio_state(
            self._router_client,
            portfolio_key=self._portfolio_key,
            managed_symbols=managed_symbols or list(self._config.universe_symbols),
            live_max_equity_usd=self._live_auth.live_max_equity_usd,
            expected_execution_env=self._live_auth.expected_execution_env,
            prior_sleeve_cash_usd=prior_live_cash_usd,
            realized_cash_delta_usd=realized_cash_delta,
            stranded_symbols=stranded_symbols,
            fallback_marks=fallback_marks,
        )

    async def recover_pending_runs(self) -> Track2RebalanceReport | None:
        """Recover all incomplete committed runs in oldest-first order on startup."""
        async with self._repository.portfolio_execution_lock(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
        ):
            recoverable = await self._repository.list_recoverable_runs(
                execution_mode=self._execution_mode,
                portfolio_key=self._portfolio_key,
            )
            if not recoverable:
                return None
            last_report: Track2RebalanceReport | None = None
            for pending in recoverable:
                last_report = await self._resume_run(pending, execution_prices=None)
                if last_report.status != "COMPLETED":
                    break
            return last_report

    async def _resume_run(
        self,
        run: RebalanceRunRecord,
        *,
        execution_prices: dict[str, Decimal] | None,
    ) -> Track2RebalanceReport:
        if self._execution_mode == "live":
            if self._live_auth is None:
                raise LiveAuthorizationError("Live mode requires LiveAuthorizationConfig")
            await verify_live_authorization(
                auth=self._live_auth,
                router_client=self._router_client,
            )

        target_rows = await self._repository.load_target_weights(run.run_id)
        marks = {
            tw.symbol: tw.mark_price
            for tw in target_rows
            if tw.mark_price is not None and tw.mark_price > Decimal("0")
        }
        if execution_prices:
            marks.update(execution_prices)

        stranded = frozenset(
            tw.symbol
            for tw in target_rows
            if tw.health_status == SymbolHealthStatus.NON_TRADABLE_STRANDED.value
        ) | frozenset(run.stranded_symbols)
        managed_syms = sorted({*self._config.universe_symbols, *(tw.symbol for tw in target_rows)})

        # `_resume_run` runs strictly on already-planned runs where `run.free_cash_usd`
        # was persisted as the exact pre-trade live sleeve cash baseline (even when 0).
        prior_live_cash = run.free_cash_usd if self._execution_mode == "live" else None

        async def _portfolio_loader(
            realized_cash_delta: Decimal = Decimal("0"),
        ) -> PortfolioState:
            return await self._load_portfolio(
                rebalance_date=run.rebalance_date,
                mark_prices=marks,
                stranded_symbols=stranded,
                fallback_marks=marks,
                managed_symbols=managed_syms,
                prior_live_cash_usd=prior_live_cash,
                realized_cash_delta=realized_cash_delta,
            )

        summary = await recover_incomplete_run(
            run=run,
            repository=self._repository,
            executor=self._executor,
            portfolio_loader=_portfolio_loader,
            config=self._config,
            execution_prices=execution_prices or marks,
            now_utc=self._clock(),
        )
        return Track2RebalanceReport(
            run_id=run.run_id,
            rebalance_date=run.rebalance_date,
            execution_mode=run.execution_mode,
            status=summary["status"],
            barrier_status=run.barrier_status,
            dd_halt_active=run.dd_halt_active,
            orders_submitted=summary["orders_submitted"],
            orders_filled=summary["orders_filled"],
            orders_ambiguous=summary["orders_ambiguous"],
            orders_failed=summary["orders_failed"],
            equity_usd=summary["equity_usd"],
            free_cash_usd=summary["free_cash_usd"],
            trend_gross_weight=summary["trend_gross_weight"],
            carry_weight=summary["carry_weight"],
            cash_weight=summary["cash_weight"],
            stranded_symbols=run.stranded_symbols,
        )

    async def _carry_forward_snapshot_fields(
        self,
        rebalance_date: date,
    ) -> dict[str, Any]:
        prior = await self._repository.get_latest_completed_run(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            before_date=rebalance_date,
        )
        if prior is None:
            return {}
        return {
            "equity_usd": prior.equity_usd,
            "free_cash_usd": prior.free_cash_usd,
            "peak_equity_usd": prior.peak_equity_usd,
            "drawdown_pct": prior.drawdown_pct,
            "trend_gross_weight": prior.trend_gross_weight,
            "carry_weight": prior.carry_weight,
            "cash_weight": prior.cash_weight,
            "dd_halt_active": prior.dd_halt_active,
        }

    async def run_daily_rebalance(self, rebalance_date: date) -> Track2RebalanceReport:
        """Execute full durable daily Track 2 rebalance under per-portfolio advisory lock."""
        async with self._repository.portfolio_execution_lock(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
        ):
            return await self._run_daily_rebalance_locked(rebalance_date)

    async def _run_daily_rebalance_locked(  # noqa: C901, PLR0912, PLR0915
        self,
        rebalance_date: date,
    ) -> Track2RebalanceReport:
        now = self._clock()
        if self._execution_mode == "live":
            if self._live_auth is None:
                raise LiveAuthorizationError("Live mode requires LiveAuthorizationConfig")
            await verify_live_authorization(
                auth=self._live_auth,
                router_client=self._router_client,
            )

        # Clean up any orphaned prior-date PREPARING rows and recover ALL prior committed
        # incomplete runs BEFORE claiming/planning today's rebalance_date (fixes C1/HIGH-1).
        await self._repository.mark_stale_preparing_runs_failed(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            before_date=rebalance_date,
        )
        prior_recoverable = await self._repository.list_recoverable_runs(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            before_date=rebalance_date,
        )
        for prior_run in prior_recoverable:
            prior_rep = await self._resume_run(prior_run, execution_prices=None)
            if prior_rep.status != "COMPLETED":
                raise RuntimeError(
                    f"Prior incomplete run {prior_run.run_id} ({prior_run.rebalance_date}) "
                    f"remains {prior_rep.status}; refusing to start {rebalance_date}",
                )

        cfg_hash = _config_hash(self._config)
        run, _ = await self._repository.claim_or_load_rebalance_run(
            rebalance_date=rebalance_date,
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            config_hash=cfg_hash,
            target_vol=Decimal(str(self._config.target_vol)),
            observed_at=now,
        )

        # Idempotent short-circuit if today's run is already terminal (COMPLETED or STALE_FAIL_CLOSED)
        if run.status in {"COMPLETED", "STALE_FAIL_CLOSED"}:
            orders = await self._repository.list_run_orders(run.run_id)
            return Track2RebalanceReport(
                run_id=run.run_id,
                rebalance_date=rebalance_date,
                execution_mode=self._execution_mode,
                status=run.status,
                barrier_status=run.barrier_status,
                dd_halt_active=run.dd_halt_active,
                orders_submitted=len(orders),
                orders_filled=sum(1 for o in orders if o.status in {"FILLED", "PARTIALLY_FILLED"}),
                orders_ambiguous=0,
                orders_failed=run.orders_failed,
                equity_usd=run.equity_usd,
                free_cash_usd=run.free_cash_usd,
                trend_gross_weight=run.trend_gross_weight,
                carry_weight=run.carry_weight,
                cash_weight=run.cash_weight,
                stranded_symbols=run.stranded_symbols,
            )

        # Post-plan FAILED runs (with persisted orders or target weights) are terminal:
        # never re-plan or submit additional orders on a partially-executed failed run.
        if run.status == "FAILED":
            existing_orders = await self._repository.list_run_orders(run.run_id)
            existing_weights = await self._repository.load_target_weights(run.run_id)
            if existing_orders or existing_weights:
                return Track2RebalanceReport(
                    run_id=run.run_id,
                    rebalance_date=rebalance_date,
                    execution_mode=self._execution_mode,
                    status="FAILED",
                    barrier_status=run.barrier_status,
                    dd_halt_active=run.dd_halt_active,
                    orders_submitted=len(existing_orders),
                    orders_filled=sum(
                        1 for o in existing_orders if o.status in {"FILLED", "PARTIALLY_FILLED"}
                    ),
                    orders_ambiguous=0,
                    orders_failed=run.orders_failed,
                    equity_usd=run.equity_usd,
                    free_cash_usd=run.free_cash_usd,
                    trend_gross_weight=run.trend_gross_weight,
                    carry_weight=run.carry_weight,
                    cash_weight=run.cash_weight,
                    stranded_symbols=run.stranded_symbols,
                )

        # Resume today's mid-flight run without regenerating order IDs/quantities
        if run.status in {"PLANNED", "SELLING", "BUYING", "RECONCILING"}:
            return await self._resume_run(run, execution_prices=None)

        prior_executed = await self._repository.get_latest_executed_run(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            before_date=rebalance_date,
        )
        prior_live_cash = prior_executed.free_cash_usd if prior_executed is not None else None
        carry_fields = await self._carry_forward_snapshot_fields(rebalance_date)

        # Discover held symbols (including residuals removed from universe) before health check
        held_symbols, paper_session_id = await self._discover_held_symbols(rebalance_date)
        universe = list(self._config.universe_symbols)
        universe_set = set(universe)
        residual_held = sorted(held_symbols - universe_set)
        all_checked_symbols = [*universe, *residual_held]
        effective_force_exit = self._force_exit_symbols | frozenset(residual_held)

        # Pre-barrier 3-tier symbol health check (fail-closed on exchangeInfo/tag-feed outage)
        try:
            health_map = await check_spot_symbol_health(
                self._rest_client,
                all_checked_symbols,
                tag_feed=self._tag_feed,
                force_exit_symbols=effective_force_exit,
                now_utc=now,
            )
        except SymbolHealthUnavailableError:
            await self._repository.update_run_fields(
                run.run_id,
                {**carry_fields, "status": "FAILED", "barrier_status": "ERROR"},
            )
            raise

        healthy_symbols = [s for s in universe if health_map.get(s) == SymbolHealthStatus.HEALTHY]
        force_exit_tradable = [
            s
            for s in all_checked_symbols
            if health_map.get(s) == SymbolHealthStatus.FORCE_EXIT_TRADABLE
        ]
        stranded_all = tuple(
            s
            for s in all_checked_symbols
            if health_map.get(s) == SymbolHealthStatus.NON_TRADABLE_STRANDED
        )
        stranded_set = frozenset(stranded_all)

        # Run 200-bar consecutive barrier strictly over HEALTHY symbols so FORCE_EXIT_TRADABLE
        # tokens with short/gapped history never block urgent delisting exits. When all universe
        # symbols are FORCE_EXIT_TRADABLE (healthy_symbols == []), still enforce the 00:00 UTC
        # clock window so emergency full-universe liquidations proceed cleanly.
        try:
            if healthy_symbols:
                barrier = await self._barrier_poller.wait_for_barrier(
                    rebalance_date,
                    healthy_symbols,
                )
            elif force_exit_tradable:
                barrier = await self._barrier_poller.wait_for_clock_window(rebalance_date)
            else:
                barrier = await self._barrier_poller.wait_for_barrier(rebalance_date, [])
        except Exception:
            await self._repository.update_run_fields(
                run.run_id,
                {**carry_fields, "status": "FAILED", "barrier_status": "ERROR"},
            )
            raise

        if barrier.status != "COMPLETE":
            await self._repository.update_run_fields(
                run.run_id,
                {
                    **carry_fields,
                    "status": "STALE_FAIL_CLOSED",
                    "barrier_status": barrier.status,
                    "barrier_lag_seconds": Decimal(f"{barrier.lag_seconds:.3f}"),
                    "missing_symbols": list(barrier.missing_symbols),
                    "stranded_symbols": list(stranded_all),
                    "observed_at": barrier.observed_at,
                },
            )
            return Track2RebalanceReport(
                run_id=run.run_id,
                rebalance_date=rebalance_date,
                execution_mode=self._execution_mode,
                status="STALE_FAIL_CLOSED",
                barrier_status=barrier.status,
                dd_halt_active=bool(carry_fields.get("dd_halt_active", False)),
                orders_submitted=0,
                orders_filled=0,
                orders_ambiguous=0,
                orders_failed=0,
                equity_usd=carry_fields.get("equity_usd", run.equity_usd),
                free_cash_usd=carry_fields.get("free_cash_usd", run.free_cash_usd),
                trend_gross_weight=carry_fields.get("trend_gross_weight", Decimal("0")),
                carry_weight=carry_fields.get("carry_weight", Decimal("0")),
                cash_weight=carry_fields.get("cash_weight", Decimal("1")),
                stranded_symbols=stranded_all,
                forced_exit_symbols=tuple(force_exit_tradable),
            )

        # Day-D open prices for HEALTHY symbols + latest mark prices for FORCE_EXIT_TRADABLE
        mark_prices: dict[str, Decimal] = {}
        for sym, bars in barrier.candles_by_symbol.items():
            if sym in barrier.day_open_prices and barrier.day_open_prices[sym] > Decimal("0"):
                mark_prices[sym] = barrier.day_open_prices[sym]
            elif bars:
                mark_prices[sym] = bars[-1].close_price

        for sym in force_exit_tradable:
            px = await self._barrier_poller.fetch_latest_mark_price(
                sym,
                rebalance_date=rebalance_date,
            )
            if px is not None and px > Decimal("0"):
                mark_prices[sym] = px

        fallback_marks: dict[str, Decimal] = {}
        if stranded_all:
            fallback_marks = await self._repository.load_last_known_marks(
                stranded_all,
                paper_session_id=paper_session_id,
            )

        try:
            portfolio_state = await self._load_portfolio(
                rebalance_date=rebalance_date,
                mark_prices=mark_prices,
                stranded_symbols=stranded_set,
                fallback_marks=fallback_marks,
                managed_symbols=all_checked_symbols,
                prior_live_cash_usd=prior_live_cash,
                realized_cash_delta=Decimal("0"),
            )
        except Exception:
            await self._repository.update_run_fields(
                run.run_id,
                {**carry_fields, "status": "FAILED", "barrier_status": barrier.status},
            )
            raise

        # Merge authoritative marks from live portfolio if present
        combined_marks = {**fallback_marks, **mark_prices, **portfolio_state.marks}

        # Pure S1 Sleeve A target calculation over HEALTHY symbols
        calc_symbols = healthy_symbols
        if calc_symbols:
            open_df, high_df, low_df, close_df, qvol_df = _candles_to_ohlcv_frames(
                barrier.candles_by_symbol,
                calc_symbols,
            )
            computation = compute_daily_trend_targets(
                close_df,
                high_df,
                low_df,
                qvol_df,
                self._config,
                daily_open=open_df,
            )
            last_row_idx = computation.target_weights.index[-1]
            raw_targets_map = {
                sym: float(computation.target_weights.at[last_row_idx, sym]) for sym in calc_symbols
            }
            trend_scores_map = {
                sym: float(computation.trend_scores.at[last_row_idx, sym]) for sym in calc_symbols
            }
            eff_vols_map = {
                sym: float(computation.effective_vols.at[last_row_idx, sym]) for sym in calc_symbols
            }
            qvol_30d_map = {
                sym: float(computation.avg_30d_quote_vol.at[last_row_idx, sym])
                for sym in calc_symbols
            }
            liquidity_ranks = computation.liquidity_ranks_last
            selected_top15 = set(computation.selected_symbols_last)
        else:
            raw_targets_map = {}
            trend_scores_map = {}
            eff_vols_map = {}
            qvol_30d_map = {}
            liquidity_ranks = {}
            selected_top15 = set()

        # Apply pure S1 rebalance buffer across all known symbols
        all_syms = sorted(set(all_checked_symbols) | set(portfolio_state.holdings.keys()))
        curr_vec = np.array(
            [portfolio_state.weights.get(s, 0.0) for s in all_syms],
            dtype=np.float64,
        )
        raw_vec = np.array(
            [raw_targets_map.get(s, 0.0) for s in all_syms],
            dtype=np.float64,
        )
        buffered_vec = apply_rebalance_buffer(
            curr_vec,
            raw_vec,
            rebalance_buffer=self._config.rebalance_buffer,
            min_trade_weight=self._config.min_trade_weight,
            max_gross_leverage=self._config.max_gross_leverage,
        )
        buffered_map = {sym: float(buffered_vec[i]) for i, sym in enumerate(all_syms)}

        prior_peak = await self._repository.get_peak_equity_usd(
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
            before_date=rebalance_date,
        )
        peak_equity = max(prior_peak or Decimal("0"), portfolio_state.equity_usd)
        core_set = set(self._config.core_symbols)
        is_core_map = {sym: sym in core_set for sym in all_syms}

        # Post-buffer production risk overlay (caps, 1.0x gross, DD halt, delisting exits)
        risk_result = apply_production_risk_overlay(
            current_weights={s: portfolio_state.weights.get(s, 0.0) for s in all_syms},
            buffered_weights=buffered_map,
            is_core_map=is_core_map,
            health_map=health_map,
            equity_usd=portfolio_state.equity_usd,
            peak_equity_usd=peak_equity,
            config=self._config,
            barrier_stale=False,
        )

        # Build target_weights audit rows for ALL universe + held residual symbols
        target_weight_records: list[TargetWeightRecord] = []
        for sym in all_syms:
            health = health_map.get(sym, SymbolHealthStatus.NON_TRADABLE_STRANDED)
            pre_w = portfolio_state.weights.get(sym, 0.0)
            final_w = risk_result.final_weights.get(sym, 0.0)
            action = _classify_weight_action(
                health=health,
                pre_w=pre_w,
                final_w=final_w,
                blocked=risk_result.blocked,
            )
            target_weight_records.append(
                TargetWeightRecord(
                    rebalance_date=rebalance_date,
                    symbol=sym,
                    is_core=sym in core_set,
                    is_selected_top15=sym in selected_top15,
                    avg_30d_quote_vol_usd=_to_dec(qvol_30d_map.get(sym), "0.01"),
                    liquidity_rank=liquidity_ranks.get(sym),
                    trend_score=_to_dec(trend_scores_map.get(sym, 0.0)) or Decimal("0"),
                    effective_vol=_to_dec(eff_vols_map.get(sym)),
                    raw_target_weight=_to_dec(raw_targets_map.get(sym, 0.0)) or Decimal("0"),
                    buffered_target_weight=_to_dec(buffered_map.get(sym, 0.0)) or Decimal("0"),
                    risk_adjusted_target_weight=_to_dec(final_w) or Decimal("0"),
                    pre_trade_weight=_to_dec(pre_w) or Decimal("0"),
                    post_trade_weight=_to_dec(pre_w) or Decimal("0"),
                    held_qty=portfolio_state.holdings.get(sym, Decimal("0")),
                    mark_price=combined_marks.get(sym),
                    health_status=health.value,
                    delisting_flag=(health == SymbolHealthStatus.FORCE_EXIT_TRADABLE),
                    action=action,
                    status_reason=risk_result.status_reasons.get(sym),
                ),
            )

        # Build Phase 1 SELL deltas (lexicographic) + deterministic UUIDv5 decisions
        sell_deltas = build_sell_deltas(
            rebalance_date=rebalance_date,
            current_holdings=portfolio_state.holdings,
            target_weights=risk_result.final_weights,
            mark_prices=combined_marks,
            equity_usd=portfolio_state.equity_usd,
            reasons=risk_result.status_reasons,
            execution_mode=self._execution_mode,
            portfolio_key=self._portfolio_key,
        )
        sell_records = [
            RebalanceOrderRecord(
                rebalance_order_id=uuid4(),
                run_id=run.run_id,
                phase="SELL",
                symbol=d.symbol,
                side="SELL",
                client_order_id=d.client_order_id,
                decision_id=d.decision_id,
                intended_qty=d.quantity,
                reference_price=d.reference_price,
                status="PLANNED",
            )
            for d in sell_deltas
        ]
        sell_decisions = [
            build_trading_decision_for_delta(
                d,
                timestamp=now,
                target_vol=self._config.target_vol,
            )
            for d in sell_deltas
        ]

        # Persist immutable PLANNED run + target weights + Phase 1 decisions & orders atomically
        await self._repository.save_planned_run_and_decisions(
            run.run_id,
            target_weights=target_weight_records,
            sell_orders=sell_records,
            decisions=sell_decisions,
            run_updates={
                "status": "PLANNED",
                "equity_usd": portfolio_state.equity_usd,
                "free_cash_usd": portfolio_state.free_cash_usd,
                "peak_equity_usd": peak_equity,
                "drawdown_pct": Decimal(f"{risk_result.drawdown_pct:.6f}"),
                "dd_halt_active": risk_result.dd_halt_active,
                "barrier_status": barrier.status,
                "barrier_lag_seconds": Decimal(f"{barrier.lag_seconds:.3f}"),
                "missing_symbols": list(barrier.missing_symbols),
                "stranded_symbols": list(risk_result.stranded_symbols),
                "eligible_count": len(liquidity_ranks),
                "selected_count": len(selected_top15),
                "observed_at": barrier.observed_at,
            },
        )

        # Base live cash before today's Phase 1/2 fills so intra-run refreshes reflect exact proceeds
        baseline_live_cash = (
            portfolio_state.free_cash_usd if self._execution_mode == "live" else None
        )

        async def _portfolio_loader(
            realized_cash_delta: Decimal = Decimal("0"),
        ) -> PortfolioState:
            return await self._load_portfolio(
                rebalance_date=rebalance_date,
                mark_prices=combined_marks,
                stranded_symbols=stranded_set,
                fallback_marks=fallback_marks,
                managed_symbols=all_checked_symbols,
                prior_live_cash_usd=baseline_live_cash,
                realized_cash_delta=realized_cash_delta,
            )

        planned_run = RebalanceRunRecord(
            **{
                **run.__dict__,
                "status": "PLANNED",
                "equity_usd": portfolio_state.equity_usd,
                "free_cash_usd": portfolio_state.free_cash_usd,
                "peak_equity_usd": peak_equity,
                "drawdown_pct": Decimal(f"{risk_result.drawdown_pct:.6f}"),
                "dd_halt_active": risk_result.dd_halt_active,
                "barrier_status": barrier.status,
                "barrier_lag_seconds": Decimal(f"{barrier.lag_seconds:.3f}"),
                "stranded_symbols": risk_result.stranded_symbols,
            },
        )

        summary = await execute_two_phase_orders(
            run=planned_run,
            repository=self._repository,
            executor=self._executor,
            portfolio_loader=_portfolio_loader,
            config=self._config,
            execution_prices=combined_marks,
            now_utc=self._clock(),
        )

        return Track2RebalanceReport(
            run_id=run.run_id,
            rebalance_date=rebalance_date,
            execution_mode=self._execution_mode,
            status=summary["status"],
            barrier_status=barrier.status,
            dd_halt_active=risk_result.dd_halt_active,
            orders_submitted=summary["orders_submitted"],
            orders_filled=summary["orders_filled"],
            orders_ambiguous=summary["orders_ambiguous"],
            orders_failed=summary["orders_failed"],
            equity_usd=summary["equity_usd"],
            free_cash_usd=summary["free_cash_usd"],
            trend_gross_weight=summary["trend_gross_weight"],
            carry_weight=summary["carry_weight"],
            cash_weight=summary["cash_weight"],
            stranded_symbols=risk_result.stranded_symbols,
            forced_exit_symbols=risk_result.forced_exit_symbols,
        )
