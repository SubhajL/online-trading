"""Strictly causal Sleeve A daily trend signals (Newey-West t-stats + SMA65)."""

from __future__ import annotations

import math

import numpy as np
import pandas as pd


def compute_causal_newey_west_tstat(
    close: pd.Series,
    window: int,
    *,
    max_lag: int | None = None,
) -> pd.Series:
    """Compute strictly causal rolling Newey-West t-statistic of daily log returns.

    At index `t`, uses only log returns `[t - window + 1 .. t]` (no lookahead).
    """
    log_ret = np.log(close / close.shift(1)).to_numpy(dtype=np.float64)
    n = len(log_ret)
    out: np.ndarray = np.full(n, np.nan, dtype=np.float64)
    if n < window + 1 or window < 4:
        return pd.Series(out, index=close.index, dtype=np.float64)

    q = max_lag if max_lag is not None else min(3, max(1, window // 10))
    sqrt_w = math.sqrt(float(window))

    for i in range(window, n):
        seg = log_ret[i - window + 1 : i + 1]
        if not np.all(np.isfinite(seg)):
            continue
        mu = float(np.mean(seg))
        centered = seg - mu
        gamma0 = float(np.mean(centered * centered))
        lrv = gamma0
        for lag in range(1, q + 1):
            weight = 1.0 - lag / float(q + 1)
            gamma_k = float(np.mean(centered[lag:] * centered[:-lag]))
            lrv += 2.0 * weight * gamma_k
        if lrv <= 1e-12:
            lrv = max(gamma0, 1e-12)
        out[i] = mu * sqrt_w / math.sqrt(lrv)

    return pd.Series(out, index=close.index, dtype=np.float64)


def compute_continuous_nw_trend_score(close: pd.Series) -> pd.Series:
    """Continuous long/cash 3-horizon ensemble in [0, 1].

    0.20*clip(t_NW14/2, 0, 1) + 0.30*clip(t_NW28/2, 0, 1)
    + 0.30*I(close > sma65) + 0.20*clip(t_NW120/2, 0, 1)
    """
    t14 = compute_causal_newey_west_tstat(close, 14).to_numpy(dtype=np.float64)
    t28 = compute_causal_newey_west_tstat(close, 28).to_numpy(dtype=np.float64)
    t120 = compute_causal_newey_west_tstat(close, 120).to_numpy(dtype=np.float64)
    sma65 = close.rolling(65, min_periods=65).mean().to_numpy(dtype=np.float64)
    c_arr = close.to_numpy(dtype=np.float64)

    s14 = np.where(np.isfinite(t14), np.clip(t14 / 2.0, 0.0, 1.0), 0.0)
    s28 = np.where(np.isfinite(t28), np.clip(t28 / 2.0, 0.0, 1.0), 0.0)
    s65 = np.where(np.isfinite(c_arr) & np.isfinite(sma65) & (c_arr > sma65), 1.0, 0.0)
    s120 = np.where(np.isfinite(t120), np.clip(t120 / 2.0, 0.0, 1.0), 0.0)

    # Require full 120d history before emitting non-zero score.
    valid = np.isfinite(c_arr) & np.isfinite(t120) & np.isfinite(sma65)
    score = np.where(valid, 0.20 * s14 + 0.30 * s28 + 0.30 * s65 + 0.20 * s120, 0.0)
    return pd.Series(score, index=close.index, dtype=np.float64)
