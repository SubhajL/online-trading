"""Pure Sleeve A PIT Top-15 covariance-aware allocator and rebalance buffer."""

from __future__ import annotations

from dataclasses import dataclass
import math

import numpy as np
import pandas as pd

from app.engine.track2.config import Track2SizingConfig, make_track2_sizing_config
from app.engine.track2.signals import compute_continuous_nw_trend_score
from app.engine.track2.vol import (
    compute_dual_speed_vol,
    compute_shrunk_correlation_matrix,
)


@dataclass(frozen=True)
class DailyTargetComputation:
    """Outputs of a causal Sleeve A daily target weight computation."""

    target_weights: pd.DataFrame
    trend_scores: pd.DataFrame
    effective_vols: pd.DataFrame
    avg_30d_quote_vol: pd.DataFrame
    liquidity_ranks_last: dict[str, int]
    selected_symbols_last: tuple[str, ...]


def _validate_aligned_ohlcv_frames(
    daily_close: pd.DataFrame,
    daily_high: pd.DataFrame,
    daily_low: pd.DataFrame,
    daily_quote_volume: pd.DataFrame,
    daily_open: pd.DataFrame | None,
) -> None:
    dates = daily_close.index
    symbols = list(daily_close.columns)
    if len(dates) > 0 and (not dates.is_monotonic_increasing or not dates.is_unique):
        raise ValueError("daily_close index must be strictly increasing and unique")

    required_set = set(symbols)
    frames: list[tuple[str, pd.DataFrame]] = [
        ("daily_high", daily_high),
        ("daily_low", daily_low),
        ("daily_quote_volume", daily_quote_volume),
    ]
    if daily_open is not None:
        frames.append(("daily_open", daily_open))

    for name, frame in frames:
        if not frame.index.equals(dates):
            raise ValueError(f"{name} index must exactly match daily_close index")
        missing_cols = sorted(required_set - set(frame.columns))
        if missing_cols:
            raise ValueError(f"{name} is missing columns present in daily_close: {missing_cols!r}")


def compute_daily_trend_targets(
    daily_close: pd.DataFrame,
    daily_high: pd.DataFrame,
    daily_low: pd.DataFrame,
    daily_quote_volume: pd.DataFrame,
    config: Track2SizingConfig | None = None,
    *,
    daily_open: pd.DataFrame | None = None,
) -> DailyTargetComputation:
    """Compute strictly causal end-of-day target weights for Sleeve A.

    Weights on row `d` depend ONLY on bars `<= d` and match the frozen research
    reference `trend_sleeve.py` bit-for-bit in float64.
    """
    _validate_aligned_ohlcv_frames(
        daily_close,
        daily_high,
        daily_low,
        daily_quote_volume,
        daily_open,
    )
    cfg = config or make_track2_sizing_config()
    symbols = list(daily_close.columns)
    dates = daily_close.index
    open_df = daily_open if daily_open is not None else daily_close.shift(1).fillna(daily_close)

    scores_df = pd.DataFrame(0.0, index=dates, columns=symbols, dtype=np.float64)
    vols_df = pd.DataFrame(np.nan, index=dates, columns=symbols, dtype=np.float64)
    avg_vol_usd_df = pd.DataFrame(np.nan, index=dates, columns=symbols, dtype=np.float64)
    hist_count_df = pd.DataFrame(0, index=dates, columns=symbols, dtype=np.int64)
    log_rets_df = pd.DataFrame(np.nan, index=dates, columns=symbols, dtype=np.float64)

    core_set = set(cfg.core_symbols)

    for sym in symbols:
        o = open_df[sym]
        h = daily_high[sym]
        lo = daily_low[sym]
        c = daily_close[sym]
        qv = daily_quote_volume[sym]

        scores_df[sym] = compute_continuous_nw_trend_score(c)

        v_floor = cfg.core_vol_floor if sym in core_set else cfg.alt_vol_floor
        vols_df[sym] = compute_dual_speed_vol(
            o,
            h,
            lo,
            c,
            yz_window=cfg.yz_window_days,
            ewma_span=cfg.ewma_vol_span_days,
            vol_floor=v_floor,
        )
        avg_vol_usd_df[sym] = qv.rolling(
            cfg.liquidity_window_days,
            min_periods=min(15, cfg.liquidity_window_days),
        ).mean()
        hist_count_df[sym] = c.notna().cumsum()
        log_rets_df[sym] = np.log(c / c.shift(1))

    scores_arr = scores_df.to_numpy(dtype=np.float64)
    vols_arr = vols_df.to_numpy(dtype=np.float64)
    qvol_arr = avg_vol_usd_df.to_numpy(dtype=np.float64)
    close_arr = daily_close.to_numpy(dtype=np.float64)
    hist_arr = hist_count_df.to_numpy(dtype=np.int64)
    rets_arr = log_rets_df.to_numpy(dtype=np.float64)
    is_core = np.array([sym in core_set for sym in symbols], dtype=bool)
    out_arr = np.zeros_like(scores_arr)

    liquidity_ranks_last: dict[str, int] = {}
    selected_symbols_last: tuple[str, ...] = ()
    last_idx = len(dates) - 1

    for i in range(len(dates)):
        # Step 1: Causal PIT liquidity eligibility on day i.
        eligible: list[tuple[float, str, int]] = []
        for j, sym in enumerate(symbols):
            if (
                np.isfinite(close_arr[i, j])
                and close_arr[i, j] > 0.0
                and hist_arr[i, j] >= cfg.min_history_days
                and np.isfinite(vols_arr[i, j])
                and np.isfinite(qvol_arr[i, j])
                and qvol_arr[i, j] >= cfg.min_daily_quote_vol_usd
            ):
                eligible.append((-qvol_arr[i, j], sym, j))

        if not eligible:
            continue

        eligible.sort()
        selected_entries = eligible[: cfg.top_n_liquid]
        selected = [j for _, _, j in selected_entries]

        if i == last_idx:
            liquidity_ranks_last = {sym: rank for rank, (_, sym, _) in enumerate(eligible, start=1)}
            selected_symbols_last = tuple(sym for _, sym, _ in selected_entries)

        # Step 2: Tiered Core-Satellite risk budget (40% BTC/ETH + 60% L1s).
        sel_core = [j for j in selected if is_core[j]]
        sel_alt = [j for j in selected if not is_core[j]]
        budget: np.ndarray = np.zeros(len(selected), dtype=np.float64)
        if sel_core and sel_alt:
            c_each = cfg.core_risk_share / float(len(sel_core))
            a_each = (1.0 - cfg.core_risk_share) / float(len(sel_alt))
            for idx_k, j in enumerate(selected):
                budget[idx_k] = c_each if is_core[j] else a_each
        else:
            budget[:] = 1.0 / float(len(selected))

        # Step 3: Covariance-aware vol scaling using strictly prior 150d shrunk correlation.
        sig_vec = np.array([vols_arr[i, j] for j in selected], dtype=np.float64)
        v_full = budget / sig_vec
        win_start = max(0, i - cfg.cov_window_days + 1)
        ret_win = rets_arr[win_start : i + 1, selected]
        corr_mat = compute_shrunk_correlation_matrix(ret_win, shrinkage=cfg.cov_shrinkage)
        # Annualized covariance of selected assets: diag(sig) @ corr @ diag(sig)
        cov_ann = np.outer(sig_vec, sig_vec) * corr_mat
        full_port_var = float(v_full @ cov_ann @ v_full)
        full_port_vol = math.sqrt(max(full_port_var, 1e-12))
        cov_scale = cfg.target_vol / full_port_vol

        # Step 4: Multiply full-invested covariance-scaled weights by directional scores [0, 1].
        row_w: np.ndarray = np.zeros(len(symbols), dtype=np.float64)
        for idx_k, j in enumerate(selected):
            s = scores_arr[i, j]
            if s > 0.0:
                raw = cov_scale * v_full[idx_k] * s
                cap = cfg.max_core_weight if is_core[j] else cfg.max_alt_weight
                row_w[j] = min(raw, cap)

        # Step 5: Portfolio gross leverage cap.
        gross = float(np.sum(row_w))
        if gross > cfg.max_gross_leverage and gross > 0.0:
            row_w *= cfg.max_gross_leverage / gross

        out_arr[i] = row_w

    target_weights = pd.DataFrame(out_arr, index=dates, columns=symbols, dtype=np.float64)
    return DailyTargetComputation(
        target_weights=target_weights,
        trend_scores=scores_df,
        effective_vols=vols_df,
        avg_30d_quote_vol=avg_vol_usd_df,
        liquidity_ranks_last=liquidity_ranks_last,
        selected_symbols_last=selected_symbols_last,
    )


def apply_rebalance_buffer(
    current_weights: np.ndarray,
    target_weights: np.ndarray,
    *,
    rebalance_buffer: float = 0.15,
    min_trade_weight: float = 0.01,
    max_gross_leverage: float = 1.0,
) -> np.ndarray:
    """Apply >15% relative weight-drift rebalance buffer while enforcing full exits."""
    curr = np.asarray(current_weights, dtype=np.float64)
    targ = np.asarray(target_weights, dtype=np.float64)
    if curr.ndim != 1 or targ.ndim != 1 or curr.shape != targ.shape:
        raise ValueError(
            f"current_weights and target_weights must be 1D arrays of equal length, "
            f"got {curr.shape} and {targ.shape}",
        )
    if not (np.all(np.isfinite(curr)) and np.all(np.isfinite(targ))):
        raise ValueError("current_weights and target_weights must contain only finite values")

    final = curr.copy()

    for j in range(len(curr)):
        c = curr[j]
        t = targ[j]
        if t <= 0.0:
            final[j] = 0.0
        elif c <= 0.0:
            final[j] = t if t >= min_trade_weight else 0.0
        else:
            rel_drift = abs(t - c) / max(t, c)
            if rel_drift > rebalance_buffer:
                final[j] = t

    gross = float(np.sum(final))
    if gross > max_gross_leverage and gross > 0.0:
        final *= max_gross_leverage / gross
    return final
