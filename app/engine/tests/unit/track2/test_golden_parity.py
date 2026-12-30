"""Golden bit-for-bit parity tests against read-only research/colab/src/trend_sleeve.py."""

from __future__ import annotations

import hashlib
import importlib.util
import os
from pathlib import Path
import sys
from types import ModuleType

import numpy as np
import pandas as pd
import pytest

from app.engine.track2.allocator import (
    apply_rebalance_buffer,
    compute_daily_trend_targets,
)
from app.engine.track2.config import (
    DEFAULT_TRACK2_UNIVERSE,
    make_track2_sizing_config,
)
from app.engine.track2.signals import (
    compute_causal_newey_west_tstat,
    compute_continuous_nw_trend_score,
)
from app.engine.track2.vol import (
    compute_causal_ewma_vol,
    compute_causal_yang_zhang_vol,
    compute_dual_speed_vol,
    compute_shrunk_correlation_matrix,
)

EXPECTED_TREND_SLEEVE_SHA256 = "0f074f4c1e8167fe2af203e835d05e844483531fc8b5a15a134ca0f524ee7a16"
DEFAULT_RESEARCH_REF_ROOT = "/Users/subhajlimanond/dev/online trader"


def _load_verified_reference_module(ref_root: Path | None = None) -> ModuleType:
    """Load read-only reference trend_sleeve.py after verifying its exact SHA-256."""
    if ref_root is None:
        env_root = os.getenv("TRACK2_RESEARCH_REF_ROOT", "").strip()
        root = Path(env_root) if env_root else Path(DEFAULT_RESEARCH_REF_ROOT)
    else:
        root = ref_root

    ref_path = root / "research" / "colab" / "src" / "trend_sleeve.py"
    if not ref_path.is_file():
        raise FileNotFoundError(
            f"Read-only reference missing at {ref_path}. "
            "Set TRACK2_RESEARCH_REF_ROOT to the checkout containing research/colab/src/trend_sleeve.py.",
        )

    actual_sha = hashlib.sha256(ref_path.read_bytes()).hexdigest()
    if actual_sha != EXPECTED_TREND_SLEEVE_SHA256:
        raise AssertionError(
            f"Reference trend_sleeve.py SHA-256 mismatch: expected {EXPECTED_TREND_SLEEVE_SHA256}, "
            f"got {actual_sha} at {ref_path}",
        )

    prev_dont_write = sys.dont_write_bytecode
    sys.dont_write_bytecode = True
    try:
        spec = importlib.util.spec_from_file_location("_track2_ref_trend_sleeve", ref_path)
        if spec is None or spec.loader is None:
            raise ImportError(f"Could not create module spec for {ref_path}")
        module = importlib.util.module_from_spec(spec)
        sys.modules["_track2_ref_trend_sleeve"] = module
        spec.loader.exec_module(module)
        return module
    finally:
        sys.dont_write_bytecode = prev_dont_write


@pytest.fixture(scope="module")
def ref_trend_sleeve() -> ModuleType:
    return _load_verified_reference_module()


def _assert_frame_bit_equal(actual: pd.DataFrame, expected: pd.DataFrame) -> None:
    assert actual.index.equals(expected.index)
    assert list(actual.columns) == list(expected.columns)
    assert list(actual.dtypes) == list(expected.dtypes)
    assert np.array_equal(
        actual.to_numpy(dtype=np.float64),
        expected.to_numpy(dtype=np.float64),
        equal_nan=True,
    )


def _assert_series_bit_equal(actual: pd.Series, expected: pd.Series) -> None:
    assert actual.index.equals(expected.index)
    assert actual.dtype == expected.dtype
    assert np.array_equal(
        actual.to_numpy(dtype=np.float64),
        expected.to_numpy(dtype=np.float64),
        equal_nan=True,
    )


def _make_multi_regime_panel(
    n_days: int = 260,
    seed: int = 20260401,
) -> tuple[pd.DataFrame, pd.DataFrame, pd.DataFrame, pd.DataFrame, pd.DataFrame]:
    """Build a 260d x 26-symbol panel exercising all edge-case branches non-degenerately.

    Liquidity layout on final day (25 active + ILLIQUSDT):
      - Ranks 1..13 (strictly > 160e6): BTCUSDT, ETHUSDT, SOLUSDT, BNBUSDT, XRPUSDT,
        ADAUSDT, DOGEUSDT, LINKUSDT, AVAXUSDT, DOTUSDT, ATOMUSDT (zero-std),
        NEARUSDT (interior YZ NaN gap -> np.fmax), INJUSDT (late-listed >=121d at day 245)
      - Ranks 14..17 (tied at 160e6, placed in reverse column order SUI/OP/ARB/APT):
        APTUSDT (rank 14) & ARBUSDT (rank 15) MUST win Top-15 tie-break while
        OPUSDT (rank 16) & SUIUSDT (rank 17) MUST be excluded!
      - Ranks 18..25: 120e6 down to 50e6
      - ILLIQUSDT: 5e6 (< $10M floor)
    """
    rng = np.random.default_rng(seed)
    dates = pd.date_range("2023-01-01", periods=n_days, freq="1D", tz="UTC")

    tied_syms = ("SUIUSDT", "OPUSDT", "ARBUSDT", "APTUSDT")
    base_non_tied = [s for s in DEFAULT_TRACK2_UNIVERSE if s not in tied_syms]
    # Put tied symbols in non-alphabetical column order to prove tie-break is alphabetical, not column-order.
    symbols = [*base_non_tied, *tied_syms, "ILLIQUSDT"]

    top13_qvols: dict[str, float] = {
        "BTCUSDT": 300e6,
        "ETHUSDT": 290e6,
        "SOLUSDT": 280e6,
        "BNBUSDT": 270e6,
        "XRPUSDT": 265e6,
        "ADAUSDT": 260e6,
        "DOGEUSDT": 255e6,
        "LINKUSDT": 250e6,
        "AVAXUSDT": 245e6,
        "DOTUSDT": 240e6,
        "ATOMUSDT": 235e6,
        "NEARUSDT": 230e6,
        "INJUSDT": 225e6,
    }

    open_d: dict[str, np.ndarray] = {}
    close_d: dict[str, np.ndarray] = {}
    high_d: dict[str, np.ndarray] = {}
    low_d: dict[str, np.ndarray] = {}
    qvol_d: dict[str, np.ndarray] = {}

    for idx, sym in enumerate(symbols):
        if sym == "ATOMUSDT":
            # Constant price series inside Top-15 -> exercises NW 1e-12 floor & zero-std corr fallback.
            px = np.full(n_days, 10.0, dtype=np.float64)
            op = px.copy()
            hi = px.copy()
            lo = px.copy()
            qv = np.full(n_days, top13_qvols[sym], dtype=np.float64)
        else:
            # Multi-regime: rally -> crash -> recovery -> strong bull
            regime_drift = np.concatenate(
                [
                    np.full(80, 0.004 + (idx % 5) * 0.0005),
                    np.full(30, -0.012),
                    np.full(50, 0.002),
                    np.full(n_days - 160, 0.009 + (idx % 4) * 0.0006),
                ],
            )
            rets = rng.normal(regime_drift, 0.022 + (idx % 3) * 0.006, size=n_days)
            px = (50.0 + idx * 10.0) * np.exp(np.cumsum(rets))
            op = np.concatenate([[50.0 + idx * 10.0], px[:-1]])
            spread_hi = rng.uniform(1.004, 1.03, size=n_days)
            spread_lo = rng.uniform(0.97, 0.996, size=n_days)
            hi = np.maximum(op, px) * spread_hi
            lo = np.minimum(op, px) * spread_lo

            if sym == "ILLIQUSDT":
                qv = np.full(n_days, 5e6, dtype=np.float64)
            elif sym in top13_qvols:
                qv = np.full(n_days, top13_qvols[sym], dtype=np.float64)
            elif sym in tied_syms:
                qv = np.full(n_days, 160e6, dtype=np.float64)
            else:
                qv = np.full(n_days, max(40.0, 140.0 - idx * 4.0) * 1e6, dtype=np.float64)

            if sym == "INJUSDT":
                # Late listing: first 125 bars NaN -> 135 valid bars (>= 121 starting at index 245)
                op[:125] = np.nan
                px[:125] = np.nan
                hi[:125] = np.nan
                lo[:125] = np.nan
                qv[:125] = np.nan

            if sym == "NEARUSDT":
                # Interior OHLC gap inside Top-15 -> YZ becomes NaN while EWMA stays finite (np.fmax)
                hi[190:196] = np.nan
                lo[190:196] = np.nan

        open_d[sym] = op
        close_d[sym] = px
        high_d[sym] = hi
        low_d[sym] = lo
        qvol_d[sym] = qv

    return (
        pd.DataFrame(open_d, index=dates, dtype=np.float64),
        pd.DataFrame(close_d, index=dates, dtype=np.float64),
        pd.DataFrame(high_d, index=dates, dtype=np.float64),
        pd.DataFrame(low_d, index=dates, dtype=np.float64),
        pd.DataFrame(qvol_d, index=dates, dtype=np.float64),
    )


def _make_low_vol_cap_trigger_panel(
    n_days: int = 200,
    seed: int = 99,
) -> tuple[pd.DataFrame, pd.DataFrame, pd.DataFrame, pd.DataFrame, pd.DataFrame]:
    """Low-vol orthogonal bull panel designed to hit single-name caps & gross > 1.0 scaling."""
    rng = np.random.default_rng(seed)
    dates = pd.date_range("2024-01-01", periods=n_days, freq="1D", tz="UTC")
    symbols = list(DEFAULT_TRACK2_UNIVERSE)

    open_d: dict[str, np.ndarray] = {}
    close_d: dict[str, np.ndarray] = {}
    high_d: dict[str, np.ndarray] = {}
    low_d: dict[str, np.ndarray] = {}
    qvol_d: dict[str, np.ndarray] = {}

    for idx, sym in enumerate(symbols):
        # Independent low-volatility steady uptrends -> effective vol hits floor (0.30/0.45),
        # cross-asset correlation near 0 -> low full_port_vol -> high cov_scale -> hits caps & gross > 1.0
        rets = rng.normal(0.008, 0.005, size=n_days)
        px = 100.0 * np.exp(np.cumsum(rets))
        op = np.concatenate([[100.0], px[:-1]])
        hi = np.maximum(op, px) * 1.002
        lo = np.minimum(op, px) * 0.998
        qv = np.full(n_days, (300.0 - idx * 5.0) * 1e6, dtype=np.float64)

        open_d[sym] = op
        close_d[sym] = px
        high_d[sym] = hi
        low_d[sym] = lo
        qvol_d[sym] = qv

    return (
        pd.DataFrame(open_d, index=dates, dtype=np.float64),
        pd.DataFrame(close_d, index=dates, dtype=np.float64),
        pd.DataFrame(high_d, index=dates, dtype=np.float64),
        pd.DataFrame(low_d, index=dates, dtype=np.float64),
        pd.DataFrame(qvol_d, index=dates, dtype=np.float64),
    )


def test_reference_loader_fails_explicitly_when_missing_or_tampered(tmp_path: Path) -> None:
    with pytest.raises(FileNotFoundError, match="Read-only reference missing"):
        _load_verified_reference_module(ref_root=tmp_path)

    tampered = tmp_path / "research" / "colab" / "src" / "trend_sleeve.py"
    tampered.parent.mkdir(parents=True, exist_ok=True)
    tampered.write_text("# tampered\n", encoding="utf-8")

    with pytest.raises(AssertionError, match="SHA-256 mismatch"):
        _load_verified_reference_module(ref_root=tmp_path)


def test_golden_parity_signal_and_vol_primitives(ref_trend_sleeve: ModuleType) -> None:
    open_, close, high, low, _ = _make_multi_regime_panel()

    for sym in ("BTCUSDT", "ATOMUSDT", "NEARUSDT", "INJUSDT"):
        for w in (14, 28, 120):
            actual_t = compute_causal_newey_west_tstat(close[sym], w)
            expected_t = ref_trend_sleeve.compute_causal_newey_west_tstat(close[sym], w)
            _assert_series_bit_equal(actual_t, expected_t)

        actual_score = compute_continuous_nw_trend_score(close[sym])
        expected_score = ref_trend_sleeve.compute_continuous_nw_trend_score(close[sym])
        _assert_series_bit_equal(actual_score, expected_score)

        actual_yz = compute_causal_yang_zhang_vol(open_[sym], high[sym], low[sym], close[sym])
        expected_yz = ref_trend_sleeve.compute_causal_yang_zhang_vol(
            open_[sym],
            high[sym],
            low[sym],
            close[sym],
        )
        _assert_series_bit_equal(actual_yz, expected_yz)

        actual_ew = compute_causal_ewma_vol(close[sym], span=60, vol_floor=0.30)
        expected_ew = ref_trend_sleeve.compute_causal_ewma_vol(close[sym], span=60, vol_floor=0.30)
        _assert_series_bit_equal(actual_ew, expected_ew)

        v_floor = 0.30 if sym == "BTCUSDT" else 0.45
        actual_dual = compute_dual_speed_vol(
            open_[sym],
            high[sym],
            low[sym],
            close[sym],
            vol_floor=v_floor,
        )
        expected_dual = ref_trend_sleeve.compute_dual_speed_vol(
            open_[sym],
            high[sym],
            low[sym],
            close[sym],
            vol_floor=v_floor,
        )
        _assert_series_bit_equal(actual_dual, expected_dual)

    # Non-degenerate NW 1e-12 floor witnesses:
    # (a) Constant positive return (mu > 0, gamma0 == 0, lrv <= 1e-12 -> floor 1e-12, non-zero tstat)
    dates_nw = pd.date_range("2024-01-01", periods=30, freq="1D", tz="UTC")
    const_pos = pd.Series(10.0 * np.exp(0.005 * np.arange(30)), index=dates_nw, dtype=np.float64)
    t_const_pos = compute_causal_newey_west_tstat(const_pos, 14)
    ref_t_const_pos = ref_trend_sleeve.compute_causal_newey_west_tstat(const_pos, 14)
    _assert_series_bit_equal(t_const_pos, ref_t_const_pos)
    assert float(np.nanmax(np.abs(t_const_pos.to_numpy()))) > 100.0

    # (b) Small alternating returns around positive drift over window=4:
    # gamma0 = 2.25e-12 > 1e-12 while lrv = 5.625e-13 <= 1e-12 -> triggers max(gamma0, 1e-12) == gamma0.
    alt_rets = np.array(
        [1e-5 + (1.5e-6 if i % 2 == 0 else -1.5e-6) for i in range(12)],
        dtype=np.float64,
    )
    alt_px = pd.Series(100.0 * np.exp(np.cumsum(alt_rets)), index=dates_nw[:12], dtype=np.float64)
    t_alt = compute_causal_newey_west_tstat(alt_px, 4, max_lag=1)
    ref_t_alt = ref_trend_sleeve.compute_causal_newey_west_tstat(alt_px, 4, max_lag=1)
    _assert_series_bit_equal(t_alt, ref_t_alt)
    # Distinguishes gamma0 fallback (~13.33) from 1e-12 floor (20.0) and unfloored lrv (~26.67).
    assert np.allclose(t_alt.iloc[4:].to_numpy(), 1e-5 / np.sqrt((1.5e-6) ** 2 / 4.0), rtol=1e-6)


def test_golden_parity_shrunk_correlation_edge_cases(ref_trend_sleeve: ModuleType) -> None:
    rng = np.random.default_rng(7)
    # 1-asset branch
    ret_1 = rng.normal(0.0, 0.02, size=(150, 1))
    assert np.array_equal(
        compute_shrunk_correlation_matrix(ret_1),
        ref_trend_sleeve._shrunk_correlation_matrix(ret_1),
        equal_nan=True,
    )

    # Multi-asset with: >=20 overlap, <20 overlap (fallback), constant zero-std (fallback)
    ret_mix = rng.normal(0.0, 0.02, size=(150, 4))
    ret_mix[:135, 2] = np.nan  # Only 15 finite values -> < 20 overlap with every other column
    ret_mix[:, 3] = 0.0  # Constant -> sa <= 1e-12 fallback
    assert np.array_equal(
        compute_shrunk_correlation_matrix(ret_mix),
        ref_trend_sleeve._shrunk_correlation_matrix(ret_mix),
        equal_nan=True,
    )


@pytest.mark.parametrize(
    ("target_vol", "expected_core_cap", "expected_alt_cap"),
    [
        (0.20, 0.35, 0.12),
        (0.35, 0.6125, 0.21),
    ],
)
def test_golden_parity_tv20_and_tv35_full_panel_and_daily_open_none(
    ref_trend_sleeve: ModuleType,
    target_vol: float,
    expected_core_cap: float,
    expected_alt_cap: float,
) -> None:
    open_, close, high, low, qvol = _make_multi_regime_panel()

    cfg = make_track2_sizing_config(target_vol=target_vol)
    assert cfg.max_core_weight == expected_core_cap
    assert cfg.max_alt_weight == expected_alt_cap

    ref_cfg = ref_trend_sleeve.TrendConfig(
        target_vol=target_vol,
        max_core_weight=expected_core_cap,
        max_alt_weight=expected_alt_cap,
    )

    # With explicit daily_open
    actual = compute_daily_trend_targets(close, high, low, qvol, cfg, daily_open=open_)
    ref_w, ref_s = ref_trend_sleeve.compute_daily_trend_targets(
        close,
        high,
        low,
        qvol,
        config=ref_cfg,
        daily_open=open_,
    )
    _assert_frame_bit_equal(actual.target_weights, ref_w)
    _assert_frame_bit_equal(actual.trend_scores, ref_s)

    # Non-degeneracy witnesses:
    # 1) Illiquid excluded, Top-15 populated, alphabetical tie-break on ranks 14..17 actually fires
    assert float(actual.target_weights.to_numpy().max()) > 0.0
    assert float(actual.target_weights["ILLIQUSDT"].max()) == 0.0
    assert len(actual.selected_symbols_last) == 15
    assert actual.liquidity_ranks_last[actual.selected_symbols_last[0]] == 1
    assert "APTUSDT" in actual.selected_symbols_last
    assert "ARBUSDT" in actual.selected_symbols_last
    assert "OPUSDT" not in actual.selected_symbols_last
    assert "SUIUSDT" not in actual.selected_symbols_last
    assert float(actual.target_weights.iloc[-1]["APTUSDT"]) > 0.0
    assert float(actual.target_weights.iloc[-1]["OPUSDT"]) == 0.0

    # 2) INJUSDT transitions from ineligible (<121 bars at index 244) to selected (>=121 bars)
    assert float(actual.target_weights.iloc[244]["INJUSDT"]) == 0.0
    assert float(actual.target_weights.iloc[-1]["INJUSDT"]) > 0.0

    # 3) NEARUSDT (np.fmax gap) & ATOMUSDT (zero-std) were inside Top-15 on the panel
    assert "NEARUSDT" in actual.selected_symbols_last
    assert "ATOMUSDT" in actual.selected_symbols_last

    # With daily_open=None fallback
    actual_no_open = compute_daily_trend_targets(close, high, low, qvol, cfg, daily_open=None)
    ref_w_no_open, ref_s_no_open = ref_trend_sleeve.compute_daily_trend_targets(
        close,
        high,
        low,
        qvol,
        config=ref_cfg,
        daily_open=None,
    )
    _assert_frame_bit_equal(actual_no_open.target_weights, ref_w_no_open)
    _assert_frame_bit_equal(actual_no_open.trend_scores, ref_s_no_open)


def test_golden_parity_triggers_single_name_caps_and_gross_leverage_cap(
    ref_trend_sleeve: ModuleType,
) -> None:
    open_, close, high, low, qvol = _make_low_vol_cap_trigger_panel()

    # 1) Full 15-asset low-vol bull at tv35 MUST trigger gross > 1.0 rescaling (row sum == 1.0)
    cfg_tv35 = make_track2_sizing_config(target_vol=0.35)
    ref_tv35 = ref_trend_sleeve.TrendConfig(
        target_vol=0.35,
        max_core_weight=0.6125,
        max_alt_weight=0.21,
    )
    res_gross = compute_daily_trend_targets(close, high, low, qvol, cfg_tv35, daily_open=open_)
    ref_w_gross, ref_s_gross = ref_trend_sleeve.compute_daily_trend_targets(
        close,
        high,
        low,
        qvol,
        config=ref_tv35,
        daily_open=open_,
    )
    _assert_frame_bit_equal(res_gross.target_weights, ref_w_gross)
    _assert_frame_bit_equal(res_gross.trend_scores, ref_s_gross)
    row_sums = res_gross.target_weights.sum(axis=1).to_numpy()
    assert np.any(np.isclose(row_sums, 1.0, atol=1e-12)), (
        "Expected gross leverage cap == 1.0 to fire"
    )

    # 2) Single-core eligible triggers exact max_core_weight cap for BOTH tv20 (0.35) and tv35 (0.6125)
    qvol_btc_only = qvol.copy()
    for col in qvol_btc_only.columns:
        if col != "BTCUSDT":
            qvol_btc_only[col] = 1e6

    for tv, core_cap, alt_cap in ((0.20, 0.35, 0.12), (0.35, 0.6125, 0.21)):
        cfg = make_track2_sizing_config(target_vol=tv)
        ref_cfg = ref_trend_sleeve.TrendConfig(
            target_vol=tv,
            max_core_weight=core_cap,
            max_alt_weight=alt_cap,
        )
        res_c = compute_daily_trend_targets(close, high, low, qvol_btc_only, cfg, daily_open=open_)
        ref_wc, ref_sc = ref_trend_sleeve.compute_daily_trend_targets(
            close,
            high,
            low,
            qvol_btc_only,
            config=ref_cfg,
            daily_open=open_,
        )
        _assert_frame_bit_equal(res_c.target_weights, ref_wc)
        _assert_frame_bit_equal(res_c.trend_scores, ref_sc)
        assert np.any(np.isclose(res_c.target_weights["BTCUSDT"].to_numpy(), core_cap, atol=1e-12))

    # 3) Single-alt eligible (SOLUSDT only) triggers exact max_alt_weight cap for tv20 (0.12) & tv35 (0.21)
    qvol_sol_only = qvol.copy()
    for col in qvol_sol_only.columns:
        if col != "SOLUSDT":
            qvol_sol_only[col] = 1e6

    for tv, core_cap, alt_cap in ((0.20, 0.35, 0.12), (0.35, 0.6125, 0.21)):
        cfg = make_track2_sizing_config(target_vol=tv)
        ref_cfg = ref_trend_sleeve.TrendConfig(
            target_vol=tv,
            max_core_weight=core_cap,
            max_alt_weight=alt_cap,
        )
        res_a = compute_daily_trend_targets(close, high, low, qvol_sol_only, cfg, daily_open=open_)
        ref_wa, ref_sa = ref_trend_sleeve.compute_daily_trend_targets(
            close,
            high,
            low,
            qvol_sol_only,
            config=ref_cfg,
            daily_open=open_,
        )
        _assert_frame_bit_equal(res_a.target_weights, ref_wa)
        _assert_frame_bit_equal(res_a.trend_scores, ref_sa)
        assert np.any(np.isclose(res_a.target_weights["SOLUSDT"].to_numpy(), alt_cap, atol=1e-12))


def test_golden_parity_single_asset_core_only_and_alt_only_budgets(
    ref_trend_sleeve: ModuleType,
) -> None:
    open_, close, high, low, qvol = _make_multi_regime_panel()
    cfg = make_track2_sizing_config(target_vol=0.20)
    ref_cfg = ref_trend_sleeve.TrendConfig(target_vol=0.20)

    # 1) Single-asset eligible (BTCUSDT only)
    qvol_one = qvol.copy()
    for col in qvol_one.columns:
        if col != "BTCUSDT":
            qvol_one[col] = 1e6
    res_one = compute_daily_trend_targets(close, high, low, qvol_one, cfg, daily_open=open_)
    ref_w_one, ref_s_one = ref_trend_sleeve.compute_daily_trend_targets(
        close,
        high,
        low,
        qvol_one,
        config=ref_cfg,
        daily_open=open_,
    )
    _assert_frame_bit_equal(res_one.target_weights, ref_w_one)
    _assert_frame_bit_equal(res_one.trend_scores, ref_s_one)
    assert res_one.selected_symbols_last == ("BTCUSDT",)

    # 2) Core-only eligible (BTCUSDT + ETHUSDT)
    qvol_core = qvol.copy()
    for col in qvol_core.columns:
        if col not in {"BTCUSDT", "ETHUSDT"}:
            qvol_core[col] = 1e6
    res_core = compute_daily_trend_targets(close, high, low, qvol_core, cfg, daily_open=open_)
    ref_w_core, ref_s_core = ref_trend_sleeve.compute_daily_trend_targets(
        close,
        high,
        low,
        qvol_core,
        config=ref_cfg,
        daily_open=open_,
    )
    _assert_frame_bit_equal(res_core.target_weights, ref_w_core)
    _assert_frame_bit_equal(res_core.trend_scores, ref_s_core)
    assert set(res_core.selected_symbols_last) == {"BTCUSDT", "ETHUSDT"}

    # 3) Alt-only eligible (exclude BTCUSDT and ETHUSDT)
    qvol_alt = qvol.copy()
    qvol_alt["BTCUSDT"] = 1e6
    qvol_alt["ETHUSDT"] = 1e6
    res_alt = compute_daily_trend_targets(close, high, low, qvol_alt, cfg, daily_open=open_)
    ref_w_alt, ref_s_alt = ref_trend_sleeve.compute_daily_trend_targets(
        close,
        high,
        low,
        qvol_alt,
        config=ref_cfg,
        daily_open=open_,
    )
    _assert_frame_bit_equal(res_alt.target_weights, ref_w_alt)
    _assert_frame_bit_equal(res_alt.trend_scores, ref_s_alt)
    assert "BTCUSDT" not in res_alt.selected_symbols_last
    assert "ETHUSDT" not in res_alt.selected_symbols_last


def test_golden_parity_rebalance_buffer_all_branches(ref_trend_sleeve: ModuleType) -> None:
    # Covers: forced 0.0 exit, new entry < min_trade_weight, new entry >= min_trade_weight,
    # exact rel_drift == 0.15 boundary (0.17 vs 0.20 -> suppressed), rel_drift > 0.15 (0.169 vs 0.20 -> updated),
    # and post-buffer gross > 1.0 scaling.
    cases = [
        (
            np.array([0.17, 0.169, 0.00, 0.00, 0.15, 0.30], dtype=np.float64),
            np.array([0.20, 0.200, 0.005, 0.05, 0.00, 0.40], dtype=np.float64),
        ),
        (
            np.array([0.34, 0.34, 0.12, 0.12, 0.10], dtype=np.float64),
            np.array([0.35, 0.35, 0.12, 0.12, 0.25], dtype=np.float64),
        ),
    ]
    for curr, targ in cases:
        actual = apply_rebalance_buffer(
            curr,
            targ,
            rebalance_buffer=0.15,
            min_trade_weight=0.01,
            max_gross_leverage=1.0,
        )
        expected = ref_trend_sleeve.apply_rebalance_buffer(
            curr,
            targ,
            rebalance_buffer=0.15,
            min_trade_weight=0.01,
            max_gross_leverage=1.0,
        )
        assert np.array_equal(actual, expected, equal_nan=True)

    # Explicit boundary assertions on exact 0.15 vs > 0.15
    first_out = apply_rebalance_buffer(cases[0][0], cases[0][1])
    assert first_out[0] == 0.17  # rel_drift == 0.15 -> suppressed
    assert first_out[1] == 0.20  # rel_drift > 0.15 -> updated
    assert first_out[2] == 0.00  # below min_trade_weight
    assert first_out[3] == 0.05  # >= min_trade_weight
    assert first_out[4] == 0.00  # forced exit


def test_strict_prefix_invariance_zero_lookahead() -> None:
    open_, close, high, low, qvol = _make_multi_regime_panel()
    cfg = make_track2_sizing_config(target_vol=0.20)

    full = compute_daily_trend_targets(close, high, low, qvol, cfg, daily_open=open_)

    cutoff = 190
    open_mut = open_.copy()
    close_mut = close.copy()
    high_mut = high.copy()
    low_mut = low.copy()
    qvol_mut = qvol.copy()

    open_mut.iloc[cutoff + 1 :] *= 0.05
    close_mut.iloc[cutoff + 1 :] *= 0.05
    high_mut.iloc[cutoff + 1 :] *= 0.05
    low_mut.iloc[cutoff + 1 :] *= 0.05
    qvol_mut.iloc[cutoff + 1 :] = 1e12

    mut = compute_daily_trend_targets(
        close_mut,
        high_mut,
        low_mut,
        qvol_mut,
        cfg,
        daily_open=open_mut,
    )

    _assert_frame_bit_equal(
        full.target_weights.iloc[: cutoff + 1],
        mut.target_weights.iloc[: cutoff + 1],
    )
    _assert_frame_bit_equal(
        full.trend_scores.iloc[: cutoff + 1],
        mut.trend_scores.iloc[: cutoff + 1],
    )
    assert float(full.target_weights.iloc[: cutoff + 1].to_numpy().max()) > 0.0


def test_compute_daily_trend_targets_rejects_misaligned_or_unsorted_frames() -> None:
    open_, close, high, low, qvol = _make_low_vol_cap_trigger_panel(n_days=30)
    cfg = make_track2_sizing_config()

    # Descending / non-monotonic index
    with pytest.raises(ValueError, match="strictly increasing"):
        compute_daily_trend_targets(
            close.iloc[::-1],
            high.iloc[::-1],
            low.iloc[::-1],
            qvol.iloc[::-1],
            cfg,
            daily_open=open_.iloc[::-1],
        )

    # Misaligned daily_quote_volume row order (would silently cause lookahead if unchecked)
    with pytest.raises(ValueError, match="daily_quote_volume index"):
        compute_daily_trend_targets(close, high, low, qvol.iloc[::-1], cfg, daily_open=open_)

    # Misaligned daily_open row order
    with pytest.raises(ValueError, match="daily_open index"):
        compute_daily_trend_targets(close, high, low, qvol, cfg, daily_open=open_.iloc[::-1])

    # Missing column in daily_high
    with pytest.raises(ValueError, match="daily_high is missing columns"):
        compute_daily_trend_targets(
            close,
            high.drop(columns=["BTCUSDT"]),
            low,
            qvol,
            cfg,
            daily_open=open_,
        )

    # Direct vol helper rejects misaligned OHLC series
    with pytest.raises(ValueError, match="open_ index"):
        compute_dual_speed_vol(
            open_["BTCUSDT"].iloc[::-1],
            high["BTCUSDT"],
            low["BTCUSDT"],
            close["BTCUSDT"],
        )


def test_apply_rebalance_buffer_rejects_shape_mismatch_and_non_finite() -> None:
    with pytest.raises(ValueError, match="1D arrays of equal length"):
        apply_rebalance_buffer(np.array([0.1, 0.2]), np.array([0.1, 0.2, 0.3]))

    with pytest.raises(ValueError, match="1D arrays of equal length"):
        apply_rebalance_buffer(np.array([[0.1, 0.2]]), np.array([[0.1, 0.2]]))

    with pytest.raises(ValueError, match="finite"):
        apply_rebalance_buffer(np.array([0.1, np.nan]), np.array([0.1, 0.2]))

    with pytest.raises(ValueError, match="finite"):
        apply_rebalance_buffer(np.array([0.1, 0.2]), np.array([0.1, np.inf]))
