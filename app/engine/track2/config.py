"""Validated sizing dial and curated Spot universe configuration for Track 2 Sleeve A."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
import math
import os
import re

_SYMBOL_RE = re.compile(r"\A[A-Z0-9]+USDT\Z")
_CORE_SYMBOLS: tuple[str, ...] = ("BTCUSDT", "ETHUSDT")
_BASE_TARGET_VOL = 0.20
_MAX_TARGET_VOL = 0.35
_BASE_CORE_CAP = 0.35
_BASE_ALT_CAP = 0.12
_MIN_DD_HALT = 0.10
_MAX_DD_HALT = 0.15
_MIN_UNIVERSE_SIZE = 25
_MAX_UNIVERSE_SIZE = 30
_DEFAULT_SLIPPAGE_BPS = 3.5


def _is_finite_number(value: object) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def _is_strict_int(value: object) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


@dataclass(frozen=True)
class Track2SymbolSpec:
    """Metadata and conservative Spot slippage assumption for a Track 2 symbol."""

    symbol: str
    spot_slippage_bps: float
    tier: str = "satellite"

    def __post_init__(self) -> None:
        if not isinstance(self.symbol, str) or not _SYMBOL_RE.match(self.symbol):
            raise ValueError(
                f"Track2SymbolSpec.symbol must be an uppercase *USDT symbol, got {self.symbol!r}",
            )
        if not _is_finite_number(self.spot_slippage_bps) or self.spot_slippage_bps < 0.0:
            raise ValueError(
                f"Track2SymbolSpec.spot_slippage_bps must be finite and >= 0.0, "
                f"got {self.spot_slippage_bps!r}",
            )


# 25 active Spot USDT symbols aligned with research DEFAULT_TREND_CARRY_UNIVERSE
# (excluding the 5 historical delisted/rebranded anti-survivorship tokens).
# NOTE: SOLUSDT is explicitly a satellite alt; only BTCUSDT and ETHUSDT are core.
DEFAULT_TRACK2_UNIVERSE_SPECS: tuple[Track2SymbolSpec, ...] = (
    Track2SymbolSpec("BTCUSDT", 1.5, "core"),
    Track2SymbolSpec("ETHUSDT", 2.0, "core"),
    Track2SymbolSpec("SOLUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("BNBUSDT", 2.0, "large_cap"),
    Track2SymbolSpec("XRPUSDT", 2.5, "large_cap"),
    Track2SymbolSpec("ADAUSDT", 2.5, "large_cap"),
    Track2SymbolSpec("DOGEUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("LINKUSDT", 2.5, "large_cap"),
    Track2SymbolSpec("AVAXUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("DOTUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("LTCUSDT", 2.5, "large_cap"),
    Track2SymbolSpec("BCHUSDT", 2.5, "large_cap"),
    Track2SymbolSpec("UNIUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("ATOMUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("ETCUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("FILUSDT", 3.5, "mid_cap"),
    Track2SymbolSpec("NEARUSDT", 3.5, "mid_cap"),
    Track2SymbolSpec("AAVEUSDT", 3.5, "mid_cap"),
    Track2SymbolSpec("TRXUSDT", 2.5, "large_cap"),
    Track2SymbolSpec("XLMUSDT", 3.0, "large_cap"),
    Track2SymbolSpec("APTUSDT", 3.5, "new_cycle"),
    Track2SymbolSpec("ARBUSDT", 3.5, "new_cycle"),
    Track2SymbolSpec("OPUSDT", 3.5, "new_cycle"),
    Track2SymbolSpec("SUIUSDT", 3.5, "new_cycle"),
    Track2SymbolSpec("INJUSDT", 4.0, "new_cycle"),
)

DEFAULT_TRACK2_UNIVERSE: tuple[str, ...] = tuple(
    spec.symbol for spec in DEFAULT_TRACK2_UNIVERSE_SPECS
)

_KNOWN_SPOT_SLIPPAGE_BPS: dict[str, float] = {
    **{spec.symbol: spec.spot_slippage_bps for spec in DEFAULT_TRACK2_UNIVERSE_SPECS},
    "MATICUSDT": 3.0,
    "FTMUSDT": 3.5,
    "EOSUSDT": 3.0,
    "WAVESUSDT": 5.0,
    "LUNAUSDT": 5.0,
}


def _locked_dd_halt_for_target_vol(target_vol: float) -> float:
    raw = round(
        _MIN_DD_HALT + (target_vol - _BASE_TARGET_VOL) / 0.15 * (_MAX_DD_HALT - _MIN_DD_HALT),
        6,
    )
    return min(_MAX_DD_HALT, max(_MIN_DD_HALT, raw))


def _proportional_caps(target_vol: float) -> tuple[float, float]:
    scale = target_vol / _BASE_TARGET_VOL
    max_core = min(1.0, round(_BASE_CORE_CAP * scale, 6))
    max_alt = min(1.0, round(_BASE_ALT_CAP * scale, 6))
    return max_core, max_alt


def _freeze_sequence(value: object, field_name: str) -> tuple[object, ...]:
    if isinstance(value, (str, bytes)) or not isinstance(value, Sequence):
        raise ValueError(f"{field_name} must be a sequence, got {type(value).__name__}")
    return tuple(value)


@dataclass(frozen=True)
class Track2SizingConfig:
    """Immutable, validated Sleeve A sizing dial and strategy parameters."""

    target_vol: float = _BASE_TARGET_VOL
    max_core_weight: float = _BASE_CORE_CAP
    max_alt_weight: float = _BASE_ALT_CAP
    max_gross_leverage: float = 1.0
    dd_halt_pct: float = _MIN_DD_HALT
    cash_reserve_pct: float = 0.02
    universe_symbols: tuple[str, ...] = DEFAULT_TRACK2_UNIVERSE
    core_symbols: tuple[str, ...] = _CORE_SYMBOLS
    symbol_specs: tuple[Track2SymbolSpec, ...] = DEFAULT_TRACK2_UNIVERSE_SPECS
    signal_mode: str = "continuous_nw"
    top_n_liquid: int = 15
    liquidity_window_days: int = 30
    min_daily_quote_vol_usd: float = 10_000_000.0
    yz_window_days: int = 10
    ewma_vol_span_days: int = 60
    cov_window_days: int = 150
    cov_shrinkage: float = 0.25
    core_risk_share: float = 0.40
    core_vol_floor: float = 0.30
    alt_vol_floor: float = 0.45
    rebalance_buffer: float = 0.15
    min_trade_weight: float = 0.01
    min_history_days: int = 121
    warmup_days: int = 200

    def __post_init__(self) -> None:  # noqa: C901, PLR0912
        object.__setattr__(
            self,
            "universe_symbols",
            _freeze_sequence(self.universe_symbols, "universe_symbols"),
        )
        object.__setattr__(
            self,
            "core_symbols",
            _freeze_sequence(self.core_symbols, "core_symbols"),
        )
        object.__setattr__(
            self,
            "symbol_specs",
            _freeze_sequence(self.symbol_specs, "symbol_specs"),
        )
        for spec in self.symbol_specs:
            if not isinstance(spec, Track2SymbolSpec):
                raise ValueError(
                    f"symbol_specs entries must be Track2SymbolSpec, got {type(spec).__name__}",
                )

        if not _is_finite_number(self.target_vol) or not (0.0 < self.target_vol <= _MAX_TARGET_VOL):
            raise ValueError(
                f"target_vol must be finite and in (0.0, {_MAX_TARGET_VOL}], got {self.target_vol!r}",
            )

        if not _is_finite_number(self.max_gross_leverage) or not (
            0.0 < self.max_gross_leverage <= 1.0
        ):
            raise ValueError(
                f"max_gross_leverage must be finite and in (0.0, 1.0], got {self.max_gross_leverage!r}",
            )

        if not _is_finite_number(self.cash_reserve_pct) or not (
            0.0 <= self.cash_reserve_pct <= 0.10
        ):
            raise ValueError(
                f"cash_reserve_pct must be finite and in [0.0, 0.10], got {self.cash_reserve_pct!r}",
            )

        max_allowed_core, max_allowed_alt = _proportional_caps(self.target_vol)
        if not _is_finite_number(self.max_core_weight) or not (
            0.0 < self.max_core_weight <= max_allowed_core
        ):
            raise ValueError(
                f"max_core_weight must be in (0.0, {max_allowed_core}], got {self.max_core_weight!r}",
            )
        if not _is_finite_number(self.max_alt_weight) or not (
            0.0 < self.max_alt_weight <= max_allowed_alt
        ):
            raise ValueError(
                f"max_alt_weight must be in (0.0, {max_allowed_alt}], got {self.max_alt_weight!r}",
            )
        if self.max_alt_weight > self.max_core_weight:
            raise ValueError("max_alt_weight cannot exceed max_core_weight")

        locked_dd = _locked_dd_halt_for_target_vol(self.target_vol)
        if not _is_finite_number(self.dd_halt_pct) or not (0.0 < self.dd_halt_pct <= locked_dd):
            raise ValueError(
                f"dd_halt_pct must be finite and in (0.0, {locked_dd}] for "
                f"target_vol={self.target_vol}, got {self.dd_halt_pct!r}",
            )

        if self.core_symbols != _CORE_SYMBOLS:
            raise ValueError(
                f"core_symbols must be {_CORE_SYMBOLS!r} (SOLUSDT is satellite alt), "
                f"got {self.core_symbols!r}",
            )

        if not (_MIN_UNIVERSE_SIZE <= len(self.universe_symbols) <= _MAX_UNIVERSE_SIZE):
            raise ValueError(
                f"universe_symbols must contain {_MIN_UNIVERSE_SIZE}..{_MAX_UNIVERSE_SIZE} "
                f"symbols, got {len(self.universe_symbols)}",
            )

        seen: set[str] = set()
        for sym in self.universe_symbols:
            if not isinstance(sym, str) or not _SYMBOL_RE.match(sym):
                raise ValueError(
                    f"universe_symbols entry must be an uppercase *USDT symbol, got {sym!r}",
                )
            if sym in seen:
                raise ValueError(f"universe_symbols contains duplicate symbol {sym!r}")
            seen.add(sym)

        missing_core = [sym for sym in self.core_symbols if sym not in seen]
        if missing_core:
            raise ValueError(
                f"universe_symbols must include all core_symbols, missing {missing_core!r}",
            )

        if self.signal_mode != "continuous_nw":
            raise ValueError(
                f"Unsupported signal_mode {self.signal_mode!r}; expected 'continuous_nw'",
            )

        self._validate_strategy_hyperparameters()

    def _validate_strategy_hyperparameters(self) -> None:
        int_bounds: tuple[tuple[str, object, int], ...] = (
            ("top_n_liquid", self.top_n_liquid, 1),
            ("liquidity_window_days", self.liquidity_window_days, 1),
            ("yz_window_days", self.yz_window_days, 2),
            ("ewma_vol_span_days", self.ewma_vol_span_days, 1),
            ("cov_window_days", self.cov_window_days, 2),
            ("min_history_days", self.min_history_days, 121),
        )
        for name, val, min_val in int_bounds:
            if not isinstance(val, int) or isinstance(val, bool) or val < min_val:
                raise ValueError(f"{name} must be an integer >= {min_val}, got {val!r}")

        if not _is_strict_int(self.warmup_days) or self.warmup_days < self.min_history_days:
            raise ValueError(
                f"warmup_days ({self.warmup_days!r}) must be an integer >= "
                f"min_history_days ({self.min_history_days})",
            )

        if (
            not _is_finite_number(self.min_daily_quote_vol_usd)
            or self.min_daily_quote_vol_usd < 0.0
        ):
            raise ValueError(
                f"min_daily_quote_vol_usd must be finite and >= 0.0, "
                f"got {self.min_daily_quote_vol_usd!r}",
            )
        if not _is_finite_number(self.cov_shrinkage) or not (0.0 <= self.cov_shrinkage <= 1.0):
            raise ValueError(
                f"cov_shrinkage must be finite and in [0.0, 1.0], got {self.cov_shrinkage!r}",
            )
        if not _is_finite_number(self.core_risk_share) or not (0.0 < self.core_risk_share < 1.0):
            raise ValueError(
                f"core_risk_share must be finite and in (0.0, 1.0), got {self.core_risk_share!r}",
            )
        if not _is_finite_number(self.core_vol_floor) or self.core_vol_floor <= 0.0:
            raise ValueError(
                f"core_vol_floor must be finite and > 0.0, got {self.core_vol_floor!r}",
            )
        if not _is_finite_number(self.alt_vol_floor) or self.alt_vol_floor <= 0.0:
            raise ValueError(
                f"alt_vol_floor must be finite and > 0.0, got {self.alt_vol_floor!r}",
            )
        if not _is_finite_number(self.rebalance_buffer) or not (0.0 <= self.rebalance_buffer < 1.0):
            raise ValueError(
                f"rebalance_buffer must be finite and in [0.0, 1.0), got {self.rebalance_buffer!r}",
            )
        if not _is_finite_number(self.min_trade_weight) or not (
            0.0 <= self.min_trade_weight <= 1.0
        ):
            raise ValueError(
                f"min_trade_weight must be finite and in [0.0, 1.0], got {self.min_trade_weight!r}",
            )

    def spot_slippage_bps_for(self, symbol: str) -> float:
        """Return configured Spot slippage estimate in bps for `symbol`."""
        normalized = symbol.strip().upper()
        for spec in self.symbol_specs:
            if spec.symbol == normalized:
                return spec.spot_slippage_bps
        return _KNOWN_SPOT_SLIPPAGE_BPS.get(normalized, _DEFAULT_SLIPPAGE_BPS)


def make_track2_sizing_config(
    target_vol: float = _BASE_TARGET_VOL,
    *,
    universe_symbols: Sequence[str] = DEFAULT_TRACK2_UNIVERSE,
    dd_halt_pct: float | None = None,
    cash_reserve_pct: float = 0.02,
) -> Track2SizingConfig:
    """Build a validated Track2SizingConfig from the target volatility dial."""
    if not _is_finite_number(target_vol) or not (0.0 < target_vol <= _MAX_TARGET_VOL):
        raise ValueError(
            f"target_vol must be finite and in (0.0, {_MAX_TARGET_VOL}], got {target_vol!r}",
        )
    if not _is_finite_number(cash_reserve_pct) or not (0.0 <= cash_reserve_pct <= 0.10):
        raise ValueError(
            f"cash_reserve_pct must be finite and in [0.0, 0.10], got {cash_reserve_pct!r}",
        )

    raw_universe = _freeze_sequence(universe_symbols, "universe_symbols")
    normalized_list: list[str] = []
    for sym in raw_universe:
        if not isinstance(sym, str):
            raise ValueError(
                f"universe_symbols entry must be a string *USDT symbol, got {sym!r}",
            )
        normalized_list.append(sym.strip().upper())
    normalized_universe = tuple(normalized_list)

    max_core, max_alt = _proportional_caps(float(target_vol))
    resolved_dd = (
        _locked_dd_halt_for_target_vol(float(target_vol)) if dd_halt_pct is None else dd_halt_pct
    )

    specs_by_symbol = {spec.symbol: spec for spec in DEFAULT_TRACK2_UNIVERSE_SPECS}
    resolved_specs = tuple(
        specs_by_symbol.get(
            sym,
            Track2SymbolSpec(
                symbol=sym,
                spot_slippage_bps=_KNOWN_SPOT_SLIPPAGE_BPS.get(sym, _DEFAULT_SLIPPAGE_BPS),
                tier="core" if sym in _CORE_SYMBOLS else "satellite",
            ),
        )
        for sym in normalized_universe
        if _SYMBOL_RE.match(sym)
    )

    return Track2SizingConfig(
        target_vol=float(target_vol),
        max_core_weight=max_core,
        max_alt_weight=max_alt,
        max_gross_leverage=1.0,
        dd_halt_pct=resolved_dd,
        cash_reserve_pct=float(cash_reserve_pct),
        universe_symbols=normalized_universe,
        core_symbols=_CORE_SYMBOLS,
        symbol_specs=resolved_specs,
    )


def load_track2_config_from_env(
    environ: Mapping[str, str] | None = None,
) -> Track2SizingConfig:
    """Load and validate Track2SizingConfig from environment variables."""
    env = os.environ if environ is None else environ

    raw_tv = env.get("TRACK2_TARGET_VOL", "").strip()
    target_vol = _BASE_TARGET_VOL if not raw_tv else float(raw_tv)

    raw_reserve = env.get("TRACK2_CASH_RESERVE_PCT", "").strip()
    cash_reserve_pct = 0.02 if not raw_reserve else float(raw_reserve)

    raw_dd = env.get("TRACK2_DD_HALT_PCT", "").strip()
    dd_halt_pct = None if not raw_dd else float(raw_dd)

    raw_universe = env.get("TRACK2_UNIVERSE_SYMBOLS", "").strip()
    if raw_universe:
        universe_symbols: Sequence[str] = tuple(
            part.strip().upper() for part in raw_universe.split(",") if part.strip()
        )
    else:
        universe_symbols = DEFAULT_TRACK2_UNIVERSE

    return make_track2_sizing_config(
        target_vol=target_vol,
        universe_symbols=universe_symbols,
        dd_halt_pct=dd_halt_pct,
        cash_reserve_pct=cash_reserve_pct,
    )
