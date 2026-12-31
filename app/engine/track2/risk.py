"""Post-buffer production risk overlay for Track 2 Sleeve A."""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass
from decimal import Decimal
import math

from app.engine.track2.config import Track2SizingConfig
from app.engine.track2.universe import SymbolHealthStatus


@dataclass(frozen=True)
class Track2RiskGuardResult:
    """Outputs of the post-buffer production risk overlay."""

    final_weights: dict[str, float]
    blocked: bool
    dd_halt_active: bool
    drawdown_pct: float
    forced_exit_symbols: tuple[str, ...]
    stranded_symbols: tuple[str, ...]
    clipped_symbols: tuple[str, ...]
    status_reasons: dict[str, str]


def _clean_non_negative_weight(value: float, symbol: str) -> float:
    w = float(value)
    if not math.isfinite(w):
        raise ValueError(f"Weight for {symbol} must be finite, got {value!r}")
    return max(0.0, w)


def apply_production_risk_overlay(
    *,
    current_weights: Mapping[str, float],
    buffered_weights: Mapping[str, float],
    is_core_map: Mapping[str, bool],
    health_map: Mapping[str, SymbolHealthStatus],
    equity_usd: Decimal,
    peak_equity_usd: Decimal,
    config: Track2SizingConfig,
    barrier_stale: bool,
) -> Track2RiskGuardResult:
    """Enforce production risk guardrails AFTER reference `apply_rebalance_buffer`.

    Order of enforcement:
    1. Compute drawdown against peak equity and determine `dd_halt_active`.
    2. If `barrier_stale`: fail closed (`blocked=True`, zero weight changes).
    3. Health rules:
       - `NON_TRADABLE_STRANDED`: preserve held weight (cannot trade), flag stranded if held.
       - `FORCE_EXIT_TRADABLE`: force weight to `0.0` (allowed even during DD halt).
       - `HEALTHY`: enforce hard single-name caps (`max_core_weight`/`max_alt_weight`), then
         if `dd_halt_active` clamp any increase `w <= current_weight` while permitting
         mandatory cap trims and exits.
    4. Enforce hard `config.max_gross_leverage` (`<= 1.0`) ceiling across tradable weights.
    """
    if not equity_usd.is_finite() or equity_usd < Decimal("0"):
        raise ValueError(f"equity_usd must be finite and >= 0, got {equity_usd!r}")
    if not peak_equity_usd.is_finite() or peak_equity_usd < Decimal("0"):
        raise ValueError(f"peak_equity_usd must be finite and >= 0, got {peak_equity_usd!r}")

    effective_peak = max(peak_equity_usd, equity_usd) if peak_equity_usd > 0 else equity_usd
    drawdown_pct = (
        float((equity_usd - effective_peak) / effective_peak)
        if effective_peak > Decimal("0")
        else 0.0
    )
    dd_halt_active = drawdown_pct <= -config.dd_halt_pct

    all_symbols = sorted(set(current_weights) | set(buffered_weights) | set(health_map))
    curr_clean = {
        sym: _clean_non_negative_weight(current_weights.get(sym, 0.0), sym) for sym in all_symbols
    }

    stranded_list: list[str] = []
    forced_exit_list: list[str] = []
    clipped_list: list[str] = []
    reasons: dict[str, str] = {}

    if barrier_stale:
        for sym in all_symbols:
            reasons[sym] = "STALE_BARRIER_FAIL_CLOSED"
            if (
                health_map.get(sym) == SymbolHealthStatus.NON_TRADABLE_STRANDED
                and curr_clean[sym] > 0.0
            ):
                stranded_list.append(sym)
        return Track2RiskGuardResult(
            final_weights=curr_clean,
            blocked=True,
            dd_halt_active=dd_halt_active,
            drawdown_pct=drawdown_pct,
            forced_exit_symbols=(),
            stranded_symbols=tuple(stranded_list),
            clipped_symbols=(),
            status_reasons=reasons,
        )

    core_set = set(config.core_symbols)
    final_weights: dict[str, float] = {}
    tradable_symbols: list[str] = []
    stranded_gross = 0.0

    for sym in all_symbols:
        curr = curr_clean[sym]
        health = health_map.get(sym, SymbolHealthStatus.NON_TRADABLE_STRANDED)

        if health == SymbolHealthStatus.NON_TRADABLE_STRANDED:
            final_weights[sym] = curr
            stranded_gross += curr
            if curr > 0.0:
                stranded_list.append(sym)
                reasons[sym] = "STRANDED_HOLDING"
            else:
                reasons[sym] = "NON_TRADABLE_EXCLUDED"
            continue

        if health == SymbolHealthStatus.FORCE_EXIT_TRADABLE:
            final_weights[sym] = 0.0
            forced_exit_list.append(sym)
            reasons[sym] = "FORCE_EXIT_TRADABLE"
            continue

        # HEALTHY symbol
        tradable_symbols.append(sym)
        w = _clean_non_negative_weight(buffered_weights.get(sym, 0.0), sym)
        is_core = is_core_map.get(sym, sym in core_set)
        cap = config.max_core_weight if is_core else config.max_alt_weight

        if w > cap:
            w = cap
            clipped_list.append(sym)
            reasons[sym] = "SINGLE_NAME_CAP"

        if dd_halt_active and w > curr:
            w = curr
            reasons[sym] = "DD_HALT_CLAMP_INCREASE"

        final_weights[sym] = w

    # Hard gross leverage ceiling (<= 1.0x Spot) across tradable symbols.
    tradable_gross = sum(final_weights[s] for s in tradable_symbols)
    total_gross = stranded_gross + tradable_gross
    if total_gross > config.max_gross_leverage and tradable_gross > 0.0:
        allowed_tradable = max(0.0, config.max_gross_leverage - stranded_gross)
        scale = allowed_tradable / tradable_gross
        for sym in tradable_symbols:
            if final_weights[sym] > 0.0:
                final_weights[sym] *= scale
                if sym not in reasons:
                    reasons[sym] = "GROSS_LEVERAGE_CAP"

    return Track2RiskGuardResult(
        final_weights=final_weights,
        blocked=False,
        dd_halt_active=dd_halt_active,
        drawdown_pct=drawdown_pct,
        forced_exit_symbols=tuple(forced_exit_list),
        stranded_symbols=tuple(stranded_list),
        clipped_symbols=tuple(clipped_list),
        status_reasons=reasons,
    )
