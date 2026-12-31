"""Behavioral unit tests for Track 2 symbol health (T10) and production risk overlay (T11)."""

from __future__ import annotations

from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from decimal import Decimal
import math
from typing import Any

import pytest

from app.engine.track2.allocator import apply_rebalance_buffer
from app.engine.track2.config import make_track2_sizing_config
from app.engine.track2.risk import apply_production_risk_overlay
from app.engine.track2.universe import (
    StaticDenylistTagFeed,
    SymbolHealthStatus,
    SymbolHealthUnavailableError,
    TagFeedSnapshot,
    check_spot_symbol_health,
    parse_force_exit_symbols_env,
)
from app.engine.track2.vol import compute_realized_portfolio_vol


class _FakeExchangeInfoClient:
    def __init__(self, payload: dict[str, Any] | Exception) -> None:
        self._payload = payload

    async def get_exchange_info(self, symbol: str | None = None) -> dict[str, Any]:
        _ = symbol
        if isinstance(self._payload, Exception):
            raise self._payload
        return self._payload


class _FakeTagFeed:
    def __init__(
        self,
        snapshot: TagFeedSnapshot | Exception,
        *,
        max_age_seconds: float = 3600.0,
    ) -> None:
        self._snapshot = snapshot
        self._max_age_seconds = max_age_seconds

    @property
    def max_age_seconds(self) -> float:
        return self._max_age_seconds

    async def fetch_flagged_symbols(self, symbols: Sequence[str]) -> TagFeedSnapshot:
        _ = symbols
        if isinstance(self._snapshot, Exception):
            raise self._snapshot
        return self._snapshot


@pytest.mark.asyncio
async def test_t10_check_spot_symbol_health_classifications() -> None:
    now = datetime(2026, 4, 2, 0, 0, 10, tzinfo=UTC)
    client = _FakeExchangeInfoClient(
        {
            "symbols": [
                {
                    "symbol": "BTCUSDT",
                    "status": "TRADING",
                    "isSpotTradingAllowed": True,
                    "permissionSets": [["SPOT", "MARGIN"]],
                },
                {
                    "symbol": "ETHUSDT",
                    "status": "TRADING",
                    "isSpotTradingAllowed": True,
                    "tags": ["Monitoring"],
                },
                {
                    "symbol": "SOLUSDT",
                    "status": "TRADING",
                    "isSpotTradingAllowed": True,
                },
                {
                    "symbol": "ADAUSDT",
                    "status": "BREAK",
                    "isSpotTradingAllowed": True,
                },
                {
                    "symbol": "DOTUSDT",
                    "status": "TRADING",
                    "isSpotTradingAllowed": False,
                },
                {
                    "symbol": "LINKUSDT",
                    "status": "TRADING",
                    "isSpotTradingAllowed": True,
                },
            ],
        },
    )
    feed = _FakeTagFeed(
        TagFeedSnapshot(
            flagged_symbols=frozenset({"LINKUSDT"}),
            observed_at=now - timedelta(minutes=5),
            source="monitoring_api",
        ),
        max_age_seconds=3600.0,
    )

    health = await check_spot_symbol_health(
        client,
        ["BTCUSDT", "ETHUSDT", "SOLUSDT", "ADAUSDT", "DOTUSDT", "LINKUSDT", "MISSINGUSDT"],
        tag_feed=feed,
        force_exit_symbols=frozenset({"SOLUSDT"}),
        now_utc=now,
    )

    assert health == {
        "BTCUSDT": SymbolHealthStatus.HEALTHY,
        "ETHUSDT": SymbolHealthStatus.FORCE_EXIT_TRADABLE,
        "SOLUSDT": SymbolHealthStatus.FORCE_EXIT_TRADABLE,
        "LINKUSDT": SymbolHealthStatus.FORCE_EXIT_TRADABLE,
        "ADAUSDT": SymbolHealthStatus.NON_TRADABLE_STRANDED,
        "DOTUSDT": SymbolHealthStatus.NON_TRADABLE_STRANDED,
        "MISSINGUSDT": SymbolHealthStatus.NON_TRADABLE_STRANDED,
    }


@pytest.mark.asyncio
async def test_t10_check_spot_symbol_health_fails_closed_on_errors_or_stale_feed() -> None:
    now = datetime(2026, 4, 2, 0, 0, 10, tzinfo=UTC)

    with pytest.raises(SymbolHealthUnavailableError):
        await check_spot_symbol_health(
            _FakeExchangeInfoClient(RuntimeError("binance 503")),
            ["BTCUSDT"],
            now_utc=now,
        )

    with pytest.raises(SymbolHealthUnavailableError):
        await check_spot_symbol_health(
            _FakeExchangeInfoClient({"unexpected": []}),
            ["BTCUSDT"],
            now_utc=now,
        )

    ok_client = _FakeExchangeInfoClient(
        {
            "symbols": [
                {
                    "symbol": "BTCUSDT",
                    "status": "TRADING",
                    "isSpotTradingAllowed": True,
                },
            ],
        },
    )

    stale_feed = _FakeTagFeed(
        TagFeedSnapshot(
            flagged_symbols=frozenset(),
            observed_at=now - timedelta(seconds=3601),
            source="monitoring_api",
        ),
        max_age_seconds=3600.0,
    )
    with pytest.raises(SymbolHealthUnavailableError):
        await check_spot_symbol_health(ok_client, ["BTCUSDT"], tag_feed=stale_feed, now_utc=now)

    broken_feed = _FakeTagFeed(RuntimeError("tag feed timeout"), max_age_seconds=3600.0)
    with pytest.raises(SymbolHealthUnavailableError):
        await check_spot_symbol_health(ok_client, ["BTCUSDT"], tag_feed=broken_feed, now_utc=now)

    naive_feed = _FakeTagFeed(
        TagFeedSnapshot(
            flagged_symbols=frozenset(),
            observed_at=datetime(2026, 4, 2, 0, 0, 0),
            source="naive",
        ),
        max_age_seconds=3600.0,
    )
    with pytest.raises(SymbolHealthUnavailableError):
        await check_spot_symbol_health(ok_client, ["BTCUSDT"], tag_feed=naive_feed, now_utc=now)


@pytest.mark.asyncio
async def test_t10_static_denylist_and_env_parsing() -> None:
    parsed = parse_force_exit_symbols_env(" solusdt , , ADAUSDT,btcusdt ")
    assert parsed == frozenset({"SOLUSDT", "ADAUSDT", "BTCUSDT"})

    feed = StaticDenylistTagFeed(["ethusdt"])
    snap = await feed.fetch_flagged_symbols(["ETHUSDT", "BTCUSDT"])
    assert snap.flagged_symbols == frozenset({"ETHUSDT"})
    assert snap.observed_at.tzinfo is not None


def test_t11_post_buffer_single_name_caps_and_gross_cap() -> None:
    cfg = make_track2_sizing_config(target_vol=0.20)
    # Reference buffer alone preserves an overweight core holding (0.380) when target is 0.350
    # because relative drift |0.35 - 0.38| / 0.38 = 0.0789 < 0.15.
    buffered_arr = apply_rebalance_buffer(
        [0.380, 0.140, 0.100],
        [0.350, 0.120, 0.100],
        rebalance_buffer=cfg.rebalance_buffer,
        min_trade_weight=cfg.min_trade_weight,
        max_gross_leverage=cfg.max_gross_leverage,
    )
    assert math.isclose(float(buffered_arr[0]), 0.380, rel_tol=0.0, abs_tol=1e-9)

    result = apply_production_risk_overlay(
        current_weights={"BTCUSDT": 0.380, "SOLUSDT": 0.140, "LINKUSDT": 0.100},
        buffered_weights={
            "BTCUSDT": float(buffered_arr[0]),
            "SOLUSDT": float(buffered_arr[1]),
            "LINKUSDT": float(buffered_arr[2]),
        },
        is_core_map={"BTCUSDT": True, "SOLUSDT": False, "LINKUSDT": False},
        health_map={
            "BTCUSDT": SymbolHealthStatus.HEALTHY,
            "SOLUSDT": SymbolHealthStatus.HEALTHY,
            "LINKUSDT": SymbolHealthStatus.HEALTHY,
        },
        equity_usd=Decimal("100000"),
        peak_equity_usd=Decimal("100000"),
        config=cfg,
        barrier_stale=False,
    )

    assert not result.blocked
    assert not result.dd_halt_active
    assert math.isclose(result.final_weights["BTCUSDT"], 0.350, abs_tol=1e-9)
    assert math.isclose(result.final_weights["SOLUSDT"], 0.120, abs_tol=1e-9)
    assert math.isclose(result.final_weights["LINKUSDT"], 0.100, abs_tol=1e-9)
    assert set(result.clipped_symbols) == {"BTCUSDT", "SOLUSDT"}

    # Gross leverage cap > 1.0 scaled down cleanly
    gross_res = apply_production_risk_overlay(
        current_weights={},
        buffered_weights={
            "BTCUSDT": 0.35,
            "ETHUSDT": 0.35,
            "SOLUSDT": 0.12,
            "BNBUSDT": 0.12,
            "XRPUSDT": 0.12,
        },
        is_core_map={"BTCUSDT": True, "ETHUSDT": True},
        health_map={
            s: SymbolHealthStatus.HEALTHY
            for s in ("BTCUSDT", "ETHUSDT", "SOLUSDT", "BNBUSDT", "XRPUSDT")
        },
        equity_usd=Decimal("100000"),
        peak_equity_usd=Decimal("100000"),
        config=cfg,
        barrier_stale=False,
    )
    assert sum(gross_res.final_weights.values()) <= 1.0 + 1e-12


def test_t11_dd_halt_clamps_increases_while_allowing_exits_and_trims() -> None:
    cfg_tv20 = make_track2_sizing_config(target_vol=0.20)
    res_tv20 = apply_production_risk_overlay(
        current_weights={
            "BTCUSDT": 0.38,  # overweight -> mandatory cap trim to 0.35
            "ETHUSDT": 0.15,  # wants increase to 0.25 -> must clamp to 0.15
            "SOLUSDT": 0.10,  # target 0.0 -> normal exit allowed
            "ADAUSDT": 0.08,  # FORCE_EXIT_TRADABLE -> forced 0.0 exit allowed
            "DOTUSDT": 0.05,  # NON_TRADABLE_STRANDED -> preserved with stranded alert
            "LINKUSDT": 0.00,  # wants new buy 0.10 -> must clamp to 0.0
        },
        buffered_weights={
            "BTCUSDT": 0.38,
            "ETHUSDT": 0.25,
            "SOLUSDT": 0.00,
            "ADAUSDT": 0.08,
            "DOTUSDT": 0.00,
            "LINKUSDT": 0.10,
        },
        is_core_map={"BTCUSDT": True, "ETHUSDT": True},
        health_map={
            "BTCUSDT": SymbolHealthStatus.HEALTHY,
            "ETHUSDT": SymbolHealthStatus.HEALTHY,
            "SOLUSDT": SymbolHealthStatus.HEALTHY,
            "ADAUSDT": SymbolHealthStatus.FORCE_EXIT_TRADABLE,
            "DOTUSDT": SymbolHealthStatus.NON_TRADABLE_STRANDED,
            "LINKUSDT": SymbolHealthStatus.HEALTHY,
        },
        equity_usd=Decimal("89900"),
        peak_equity_usd=Decimal("100000"),  # dd = -10.1% <= -10.0%
        config=cfg_tv20,
        barrier_stale=False,
    )

    assert res_tv20.dd_halt_active is True
    assert not res_tv20.blocked
    assert math.isclose(res_tv20.final_weights["BTCUSDT"], 0.35, abs_tol=1e-9)
    assert math.isclose(res_tv20.final_weights["ETHUSDT"], 0.15, abs_tol=1e-9)
    assert math.isclose(res_tv20.final_weights["SOLUSDT"], 0.00, abs_tol=1e-9)
    assert math.isclose(res_tv20.final_weights["ADAUSDT"], 0.00, abs_tol=1e-9)
    assert math.isclose(res_tv20.final_weights["DOTUSDT"], 0.05, abs_tol=1e-9)
    assert math.isclose(res_tv20.final_weights["LINKUSDT"], 0.00, abs_tol=1e-9)
    assert res_tv20.forced_exit_symbols == ("ADAUSDT",)
    assert res_tv20.stranded_symbols == ("DOTUSDT",)

    # tv35 at -12% drawdown MUST NOT halt; at -15.1% MUST halt
    cfg_tv35 = make_track2_sizing_config(target_vol=0.35)
    no_halt = apply_production_risk_overlay(
        current_weights={"BTCUSDT": 0.20},
        buffered_weights={"BTCUSDT": 0.40},
        is_core_map={"BTCUSDT": True},
        health_map={"BTCUSDT": SymbolHealthStatus.HEALTHY},
        equity_usd=Decimal("88000"),
        peak_equity_usd=Decimal("100000"),
        config=cfg_tv35,
        barrier_stale=False,
    )
    assert no_halt.dd_halt_active is False
    assert math.isclose(no_halt.final_weights["BTCUSDT"], 0.40, abs_tol=1e-9)

    halt_tv35 = apply_production_risk_overlay(
        current_weights={"BTCUSDT": 0.20},
        buffered_weights={"BTCUSDT": 0.40},
        is_core_map={"BTCUSDT": True},
        health_map={"BTCUSDT": SymbolHealthStatus.HEALTHY},
        equity_usd=Decimal("84900"),
        peak_equity_usd=Decimal("100000"),
        config=cfg_tv35,
        barrier_stale=False,
    )
    assert halt_tv35.dd_halt_active is True
    assert math.isclose(halt_tv35.final_weights["BTCUSDT"], 0.20, abs_tol=1e-9)


def test_t11_stale_barrier_blocks_all_rebalances_and_realized_vol_null_safety() -> None:
    cfg = make_track2_sizing_config(target_vol=0.20)
    stale = apply_production_risk_overlay(
        current_weights={"BTCUSDT": 0.30, "ETHUSDT": 0.10},
        buffered_weights={"BTCUSDT": 0.00, "ETHUSDT": 0.30},
        is_core_map={"BTCUSDT": True, "ETHUSDT": True},
        health_map={
            "BTCUSDT": SymbolHealthStatus.HEALTHY,
            "ETHUSDT": SymbolHealthStatus.HEALTHY,
        },
        equity_usd=Decimal("100000"),
        peak_equity_usd=Decimal("100000"),
        config=cfg,
        barrier_stale=True,
    )
    assert stale.blocked is True
    assert stale.final_weights == {"BTCUSDT": 0.30, "ETHUSDT": 0.10}

    # Realized vol: 14 observations -> None for 20d; 21/61 -> exact ddof=1 * sqrt(365)
    import numpy as np

    from app.engine.track2.recovery import _extract_consecutive_equity_tail

    short_series = [Decimal("100000") + Decimal(i * 100) for i in range(14)]
    assert compute_realized_portfolio_vol(short_series, 20) is None

    eq_21 = [
        Decimal("100000") * (Decimal("1.01") if i % 2 == 0 else Decimal("0.995")) ** (i // 2 + 1)
        for i in range(21)
    ]
    rv20 = compute_realized_portfolio_vol(eq_21, 20)
    expected_rv20 = float(
        np.std(np.diff(np.log(np.array([float(x) for x in eq_21]))), ddof=1) * math.sqrt(365.0),
    )
    assert rv20 is not None
    assert float(rv20) == pytest.approx(expected_rv20, rel=1e-9, abs=1e-9)

    eq_61 = [Decimal("100000") + Decimal((i % 5) * 350 + i * 50) for i in range(61)]
    rv60 = compute_realized_portfolio_vol(eq_61, 60)
    expected_rv60 = float(
        np.std(np.diff(np.log(np.array([float(x) for x in eq_61]))), ddof=1) * math.sqrt(365.0),
    )
    assert rv60 is not None
    assert float(rv60) == pytest.approx(expected_rv60, rel=1e-9, abs=1e-9)

    # Calendar gap in consecutive daily tail shortens the series below 21 -> returns None
    from datetime import date as _date

    base_d = _date(2026, 3, 1)
    gapped = [(base_d + timedelta(days=i), Decimal("100000") + Decimal(i * 100)) for i in range(25)]
    # Remove day 15 so only 10 consecutive days precede day 25
    gapped = [item for item in gapped if item[0] != base_d + timedelta(days=15)]
    tail = _extract_consecutive_equity_tail(
        gapped,
        current_date=base_d + timedelta(days=25),
        current_equity=Decimal("102500"),
    )
    assert len(tail) == 10
    assert compute_realized_portfolio_vol(tail, 20) is None


def test_t11_missing_health_map_entry_fails_closed_as_stranded() -> None:
    cfg = make_track2_sizing_config(target_vol=0.20)
    res = apply_production_risk_overlay(
        current_weights={"BTCUSDT": 0.25, "RESIDUALUSDT": 0.08},
        buffered_weights={"BTCUSDT": 0.25, "RESIDUALUSDT": 0.0},
        is_core_map={"BTCUSDT": True, "RESIDUALUSDT": False},
        health_map={"BTCUSDT": SymbolHealthStatus.HEALTHY},
        equity_usd=Decimal("100000"),
        peak_equity_usd=Decimal("100000"),
        config=cfg,
        barrier_stale=False,
    )
    assert res.final_weights["RESIDUALUSDT"] == pytest.approx(0.08)
    assert res.stranded_symbols == ("RESIDUALUSDT",)
    assert res.status_reasons["RESIDUALUSDT"] == "STRANDED_HOLDING"
