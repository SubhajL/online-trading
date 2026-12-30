"""Unit tests for Track 2 Sleeve A sizing dial & universe configuration."""

from __future__ import annotations

from dataclasses import FrozenInstanceError
from decimal import Decimal
import math

import pytest

from app.engine.track2.config import (
    DEFAULT_TRACK2_UNIVERSE,
    Track2SizingConfig,
    Track2SymbolSpec,
    load_track2_config_from_env,
    make_track2_sizing_config,
)
from app.engine.track2.vol import compute_realized_portfolio_vol


def test_default_universe_has_25_active_usdt_symbols_and_sol_is_satellite() -> None:
    cfg = make_track2_sizing_config()

    assert len(DEFAULT_TRACK2_UNIVERSE) == 25
    assert len(set(DEFAULT_TRACK2_UNIVERSE)) == 25
    assert all(sym.endswith("USDT") and sym == sym.upper() for sym in DEFAULT_TRACK2_UNIVERSE)
    assert cfg.core_symbols == ("BTCUSDT", "ETHUSDT")
    assert "SOLUSDT" in cfg.universe_symbols
    assert "SOLUSDT" not in cfg.core_symbols
    for delisted in ("MATICUSDT", "FTMUSDT", "EOSUSDT", "WAVESUSDT", "LUNAUSDT"):
        assert delisted not in DEFAULT_TRACK2_UNIVERSE


def test_sizing_dial_tv20_default_values() -> None:
    cfg = make_track2_sizing_config()

    assert cfg.target_vol == 0.20
    assert cfg.max_core_weight == 0.35
    assert cfg.max_alt_weight == 0.12
    assert cfg.max_gross_leverage == 1.0
    assert cfg.dd_halt_pct == 0.10
    assert cfg.cash_reserve_pct == 0.02
    assert cfg.min_history_days == 121
    assert cfg.warmup_days == 200


def test_sizing_dial_tv35_proportional_caps_and_dd_halt() -> None:
    cfg = make_track2_sizing_config(target_vol=0.35)

    assert cfg.target_vol == 0.35
    assert cfg.max_core_weight == 0.6125
    assert cfg.max_alt_weight == 0.21
    assert cfg.max_gross_leverage == 1.0
    assert cfg.dd_halt_pct == 0.15


def test_sizing_dial_intermediate_dd_linear_interpolation_and_tightening() -> None:
    cfg_mid = make_track2_sizing_config(target_vol=0.275)
    assert cfg_mid.dd_halt_pct == 0.125

    cfg_low = make_track2_sizing_config(target_vol=0.10)
    assert cfg_low.dd_halt_pct == 0.10
    assert cfg_low.max_core_weight == 0.175
    assert cfg_low.max_alt_weight == 0.06

    # Tightening DD halt below locked threshold is permitted.
    cfg_tight = make_track2_sizing_config(target_vol=0.20, dd_halt_pct=0.08)
    assert cfg_tight.dd_halt_pct == 0.08


@pytest.mark.parametrize(
    "bad_tv",
    [0.0, -0.05, 0.350001, 0.50, float("nan"), float("inf"), float("-inf"), True, False],
)
def test_sizing_dial_rejects_invalid_target_vol(bad_tv: object) -> None:
    with pytest.raises(ValueError, match="target_vol"):
        make_track2_sizing_config(target_vol=bad_tv)  # type: ignore[arg-type]


@pytest.mark.parametrize(
    ("target_vol", "bad_dd"),
    [
        (0.20, 0.101),
        (0.20, 0.25),
        (0.35, 0.151),
        (0.20, 0.0),
        (0.20, -0.05),
        (0.20, float("nan")),
        (0.20, float("inf")),
        (0.20, True),
    ],
)
def test_sizing_dial_rejects_weakened_or_invalid_dd_halt(
    target_vol: float,
    bad_dd: object,
) -> None:
    with pytest.raises(ValueError, match="dd_halt_pct"):
        make_track2_sizing_config(target_vol=target_vol, dd_halt_pct=bad_dd)  # type: ignore[arg-type]


@pytest.mark.parametrize("bad_reserve", [-0.01, 0.101, float("nan"), float("inf"), False, True])
def test_sizing_dial_rejects_invalid_cash_reserve(bad_reserve: object) -> None:
    with pytest.raises(ValueError, match="cash_reserve_pct"):
        make_track2_sizing_config(cash_reserve_pct=bad_reserve)  # type: ignore[arg-type]


def test_sizing_config_is_immutable_and_rejects_leverage_above_one() -> None:
    cfg = make_track2_sizing_config()
    with pytest.raises(FrozenInstanceError):
        cfg.max_gross_leverage = 2.0  # type: ignore[misc]

    with pytest.raises(ValueError, match="max_gross_leverage"):
        Track2SizingConfig(max_gross_leverage=1.01)

    with pytest.raises(ValueError, match="max_gross_leverage"):
        Track2SizingConfig(max_gross_leverage=0.0)


def test_universe_validation_enforces_25_to_30_unique_usdt_symbols() -> None:
    # Too few (24)
    with pytest.raises(ValueError, match="universe_symbols"):
        make_track2_sizing_config(universe_symbols=DEFAULT_TRACK2_UNIVERSE[:24])

    # Too many (31)
    extra = tuple(f"EXTRA{i}USDT" for i in range(6))
    with pytest.raises(ValueError, match="universe_symbols"):
        make_track2_sizing_config(universe_symbols=DEFAULT_TRACK2_UNIVERSE + extra)

    # Duplicates
    dup = (*DEFAULT_TRACK2_UNIVERSE[:24], "BTCUSDT")
    with pytest.raises(ValueError, match="unique|duplicate"):
        make_track2_sizing_config(universe_symbols=dup)

    # Non-USDT symbol
    bad_quote = (*DEFAULT_TRACK2_UNIVERSE[:24], "BNBBTC")
    with pytest.raises(ValueError, match="USDT"):
        make_track2_sizing_config(universe_symbols=bad_quote)

    # Trailing newline bypass rejected
    trailing_nl = (*DEFAULT_TRACK2_UNIVERSE[:24], "INJUSDT\n")
    with pytest.raises(ValueError, match="USDT"):
        Track2SizingConfig(universe_symbols=trailing_nl)

    # Non-string entry rejected cleanly with ValueError
    with pytest.raises(ValueError, match="universe_symbols"):
        make_track2_sizing_config(universe_symbols=(*DEFAULT_TRACK2_UNIVERSE[:24], None))  # type: ignore[arg-type]

    # Missing core symbol
    no_eth = tuple(s for s in DEFAULT_TRACK2_UNIVERSE if s != "ETHUSDT") + ("ALGOUSDT",)
    with pytest.raises(ValueError, match="core_symbols"):
        make_track2_sizing_config(universe_symbols=no_eth)

    # 30 valid unique USDT symbols accepted
    valid_30 = DEFAULT_TRACK2_UNIVERSE + tuple(f"ALT{i}USDT" for i in range(5))
    cfg_30 = make_track2_sizing_config(universe_symbols=valid_30)
    assert len(cfg_30.universe_symbols) == 30


def test_config_rejects_sol_in_core_symbols() -> None:
    with pytest.raises(ValueError, match="core_symbols"):
        Track2SizingConfig(core_symbols=("BTCUSDT", "ETHUSDT", "SOLUSDT"))


def test_sizing_config_rejects_bool_ints_invalid_strategy_params_and_freezes_sequences() -> None:
    # Mutable list passed directly is frozen into a hashable tuple
    cfg = Track2SizingConfig(universe_symbols=list(DEFAULT_TRACK2_UNIVERSE))  # type: ignore[arg-type]
    assert isinstance(cfg.universe_symbols, tuple)
    assert isinstance(hash(cfg), int)

    with pytest.raises(ValueError, match="top_n_liquid"):
        Track2SizingConfig(top_n_liquid=True)
    with pytest.raises(ValueError, match="min_history_days"):
        Track2SizingConfig(min_history_days=True)
    with pytest.raises(ValueError, match="warmup_days"):
        Track2SizingConfig(warmup_days=True)
    with pytest.raises(ValueError, match="yz_window_days"):
        Track2SizingConfig(yz_window_days=1)
    with pytest.raises(ValueError, match="core_risk_share"):
        Track2SizingConfig(core_risk_share=1.5)
    with pytest.raises(ValueError, match="core_vol_floor"):
        Track2SizingConfig(core_vol_floor=0.0)
    with pytest.raises(ValueError, match="alt_vol_floor"):
        Track2SizingConfig(alt_vol_floor=-0.1)
    with pytest.raises(ValueError, match="cov_shrinkage"):
        Track2SizingConfig(cov_shrinkage=1.1)
    with pytest.raises(ValueError, match="rebalance_buffer"):
        Track2SizingConfig(rebalance_buffer=1.0)
    with pytest.raises(ValueError, match="min_trade_weight"):
        Track2SizingConfig(min_trade_weight=-0.01)
    with pytest.raises(ValueError, match="spot_slippage_bps"):
        Track2SymbolSpec("BTCUSDT", -1.0)
    with pytest.raises(ValueError, match="symbol"):
        Track2SymbolSpec("BTCUSDT\n", 1.5)


def test_load_track2_config_from_env() -> None:
    cfg_default = load_track2_config_from_env({})
    assert cfg_default.target_vol == 0.20
    assert cfg_default.dd_halt_pct == 0.10

    custom_30 = ",".join(
        list(DEFAULT_TRACK2_UNIVERSE) + ["  seiusdt ", "tiausdt", "fetusdt", "rndrusdt", "stxusdt"],
    )
    cfg_custom = load_track2_config_from_env(
        {
            "TRACK2_TARGET_VOL": "0.35",
            "TRACK2_CASH_RESERVE_PCT": "0.03",
            "TRACK2_DD_HALT_PCT": "0.14",
            "TRACK2_UNIVERSE_SYMBOLS": custom_30,
        },
    )
    assert cfg_custom.target_vol == 0.35
    assert cfg_custom.max_core_weight == 0.6125
    assert cfg_custom.max_alt_weight == 0.21
    assert cfg_custom.cash_reserve_pct == 0.03
    assert cfg_custom.dd_halt_pct == 0.14
    assert len(cfg_custom.universe_symbols) == 30
    assert "SEIUSDT" in cfg_custom.universe_symbols


def test_spot_slippage_bps_lookup_matches_research_universe() -> None:
    cfg = make_track2_sizing_config()
    assert cfg.spot_slippage_bps_for("BTCUSDT") == 1.5
    assert cfg.spot_slippage_bps_for("ETHUSDT") == 2.0
    assert cfg.spot_slippage_bps_for("SOLUSDT") == 3.0
    assert cfg.spot_slippage_bps_for("INJUSDT") == 4.0


def test_compute_realized_portfolio_vol_bounds_and_exact_ddof1_math() -> None:
    # Fewer than window_days + 1 observations returns None (14-day soak -> None for 20d/60d)
    soak_14 = [Decimal("100000") + Decimal(i * 100) for i in range(14)]
    assert compute_realized_portfolio_vol(soak_14, 20) is None
    assert compute_realized_portfolio_vol(soak_14, 60) is None

    # Exactly window_days observations still insufficient (need window_days + 1 -> window_days returns)
    obs_20 = [Decimal("100000") + Decimal(i * 100) for i in range(20)]
    assert compute_realized_portfolio_vol(obs_20, 20) is None

    # Exactly 21 observations -> 20 log returns, ddof=1, * sqrt(365)
    series_21: list[Decimal] = [Decimal("100000")]
    for i in range(20):
        mult = Decimal("1.01") if i % 2 == 0 else Decimal("0.99")
        series_21.append(series_21[-1] * mult)

    res = compute_realized_portfolio_vol(series_21, 20)
    assert res is not None
    expected_rets = [math.log(float(series_21[i + 1]) / float(series_21[i])) for i in range(20)]
    mean_r = sum(expected_rets) / 20.0
    var_r = sum((r - mean_r) ** 2 for r in expected_rets) / 19.0
    expected_vol = math.sqrt(var_r) * math.sqrt(365.0)
    assert abs(float(res) - expected_vol) < 1e-12

    # Non-positive equity returns None cleanly
    bad_series = list(series_21)
    bad_series[-1] = Decimal("0")
    assert compute_realized_portfolio_vol(bad_series, 20) is None

    # Invalid window_days (< 2, bool, float) raises ValueError
    for bad_w in (1, 0, True, 20.5):
        with pytest.raises(ValueError, match="window_days"):
            compute_realized_portfolio_vol(series_21, bad_w)  # type: ignore[arg-type]


def test_compute_realized_portfolio_vol_trailing_slice_60d_and_zero_vol() -> None:
    # Trailing slice: prepending 14 flat days before the 21-day alternating series
    # must produce the exact same 20d realized vol as the 21-day series alone.
    series_21: list[Decimal] = [Decimal("100000")]
    for i in range(20):
        mult = Decimal("1.01") if i % 2 == 0 else Decimal("0.99")
        series_21.append(series_21[-1] * mult)

    res_21 = compute_realized_portfolio_vol(series_21, 20)
    series_35 = [Decimal("50000")] * 14 + series_21
    assert compute_realized_portfolio_vol(series_35, 20) == res_21

    # 60d window: 60 obs -> None; 61 obs -> exact ddof=1 * sqrt(365)
    series_61: list[Decimal] = [Decimal("100000")]
    for i in range(60):
        mult = Decimal("1.008") if i % 2 == 0 else Decimal("0.993")
        series_61.append(series_61[-1] * mult)

    assert compute_realized_portfolio_vol(series_61[:60], 60) is None
    res_60 = compute_realized_portfolio_vol(series_61, 60)
    assert res_60 is not None
    rets_60 = [math.log(float(series_61[i + 1]) / float(series_61[i])) for i in range(60)]
    mean_60 = sum(rets_60) / 60.0
    var_60 = sum((r - mean_60) ** 2 for r in rets_60) / 59.0
    assert abs(float(res_60) - math.sqrt(var_60) * math.sqrt(365.0)) < 1e-12

    # Constant positive equity (flat cash regime) -> Decimal("0.0")
    flat_21 = [Decimal("100000")] * 21
    assert compute_realized_portfolio_vol(flat_21, 20) == Decimal("0.0")
