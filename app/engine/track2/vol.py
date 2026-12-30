"""Strictly causal Sleeve A volatility, shrunk correlation, and realized portfolio vol."""

from __future__ import annotations

from collections.abc import Sequence
from decimal import Decimal
import math

import numpy as np
import pandas as pd


def _validate_aligned_ohlc_series(
    open_: pd.Series,
    high: pd.Series,
    low: pd.Series,
    close: pd.Series,
) -> None:
    if not open_.index.equals(close.index):
        raise ValueError("open_ index must exactly match close index")
    if not high.index.equals(close.index):
        raise ValueError("high index must exactly match close index")
    if not low.index.equals(close.index):
        raise ValueError("low index must exactly match close index")


def compute_causal_yang_zhang_vol(
    open_: pd.Series,
    high: pd.Series,
    low: pd.Series,
    close: pd.Series,
    *,
    window: int = 10,
    periods_per_year: float = 365.0,
) -> pd.Series:
    """Strictly causal annualized Yang-Zhang OHLC range volatility estimator."""
    _validate_aligned_ohlc_series(open_, high, low, close)
    prev_close = close.shift(1)
    log_o = np.log(open_ / prev_close)
    log_c = np.log(close / open_)
    log_u = np.log(high / open_)
    log_d = np.log(low / open_)
    rs = log_u * (log_u - log_c) + log_d * (log_d - log_c)

    var_o = log_o.rolling(window, min_periods=window).var(ddof=1)
    var_c = log_c.rolling(window, min_periods=window).var(ddof=1)
    mean_rs = rs.rolling(window, min_periods=window).mean()

    k = 0.34 / (1.34 + (window + 1.0) / max(window - 1.0, 1.0))
    yz_var = (var_o + k * var_c + (1.0 - k) * mean_rs).clip(lower=0.0)
    return np.sqrt(yz_var * periods_per_year)


def compute_causal_ewma_vol(
    close: pd.Series,
    *,
    span: int = 60,
    vol_floor: float = 0.30,
    periods_per_year: float = 365.0,
) -> pd.Series:
    """Compute strictly causal annualized EWMA volatility of daily log returns."""
    log_ret = np.log(close / close.shift(1))
    ewm_std = log_ret.ewm(span=span, min_periods=max(10, span // 3), adjust=False).std()
    ann_vol = ewm_std * math.sqrt(periods_per_year)
    return ann_vol.clip(lower=vol_floor)


def compute_dual_speed_vol(
    open_: pd.Series,
    high: pd.Series,
    low: pd.Series,
    close: pd.Series,
    *,
    yz_window: int = 10,
    ewma_span: int = 60,
    vol_floor: float = 0.30,
) -> pd.Series:
    """Dual-speed protective volatility: max(YZ_10d, EWMA_60d, vol_floor)."""
    _validate_aligned_ohlc_series(open_, high, low, close)
    yz = compute_causal_yang_zhang_vol(open_, high, low, close, window=yz_window)
    ew = compute_causal_ewma_vol(close, span=ewma_span, vol_floor=vol_floor)
    combined = np.fmax(yz.to_numpy(dtype=np.float64), ew.to_numpy(dtype=np.float64))
    combined = np.where(np.isfinite(combined), np.maximum(combined, vol_floor), np.nan)
    return pd.Series(combined, index=close.index, dtype=np.float64)


def compute_shrunk_correlation_matrix(
    ret_window: np.ndarray,
    *,
    shrinkage: float = 0.25,
    fallback_corr: float = 0.65,
) -> np.ndarray:
    """Compute PSD constant-correlation-shrunk correlation matrix from causal return window."""
    k = ret_window.shape[1]
    if k == 1:
        return np.ones((1, 1), dtype=np.float64)

    corr = np.eye(k, dtype=np.float64)
    off_vals: list[float] = []
    for a in range(k):
        xa = ret_window[:, a]
        for b in range(a + 1, k):
            xb = ret_window[:, b]
            mask = np.isfinite(xa) & np.isfinite(xb)
            if int(np.sum(mask)) >= 20:
                sa = float(np.std(xa[mask], ddof=1))
                sb = float(np.std(xb[mask], ddof=1))
                if sa > 1e-12 and sb > 1e-12:
                    c = float(np.corrcoef(xa[mask], xb[mask])[0, 1])
                    c = float(np.clip(c, -0.5, 0.98))
                    corr[a, b] = c
                    corr[b, a] = c
                    off_vals.append(c)
                    continue
            corr[a, b] = fallback_corr
            corr[b, a] = fallback_corr

    avg_r = float(np.mean(off_vals)) if off_vals else fallback_corr
    avg_r = float(np.clip(avg_r, 0.0, 0.95))
    prior = np.full((k, k), avg_r, dtype=np.float64)
    np.fill_diagonal(prior, 1.0)
    shrunk = (1.0 - shrinkage) * corr + shrinkage * prior
    np.fill_diagonal(shrunk, 1.0)
    return shrunk


def compute_realized_portfolio_vol(
    daily_equity: Sequence[Decimal],
    window_days: int,
) -> Decimal | None:
    """Compute annualized realized portfolio volatility over consecutive daily equity marks.

    Uses the trailing `window_days + 1` strictly positive daily observations to form
    `window_days` consecutive daily log returns, computing `std(ddof=1) * sqrt(365)`.
    Returns `None` when fewer than `window_days + 1` valid consecutive observations exist.
    """
    if isinstance(window_days, bool) or not isinstance(window_days, int) or window_days < 2:
        raise ValueError(f"window_days must be an integer >= 2, got {window_days!r}")
    if len(daily_equity) < window_days + 1:
        return None

    tail = daily_equity[-(window_days + 1) :]
    values: list[float] = []
    for equity in tail:
        if not isinstance(equity, Decimal) or not equity.is_finite() or equity <= Decimal("0"):
            return None
        val = float(equity)
        if not math.isfinite(val) or val <= 0.0:
            return None
        values.append(val)

    eq_arr = np.asarray(values, dtype=np.float64)
    log_rets = np.diff(np.log(eq_arr))
    ann_vol = float(np.std(log_rets, ddof=1) * math.sqrt(365.0))
    if not math.isfinite(ann_vol):
        return None
    return Decimal(str(ann_vol))
