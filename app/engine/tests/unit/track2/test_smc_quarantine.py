"""Behavioral tests for full SMC quarantine (SMC_ENABLED=0 default)."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import UTC, datetime
from decimal import Decimal
from typing import Any

import pytest

from app.engine.models import EventType


@dataclass
class _StubDatabaseCfg:
    host: str = "localhost"
    port: int = 5432
    database: str = "test"
    username: str = "user"
    password: str = "placeholder"  # noqa: S105


@dataclass
class _StubRedisCfg:
    host: str = "localhost"
    port: int = 6379
    password: str | None = None


@dataclass
class _StubConfig:
    database: _StubDatabaseCfg
    redis: _StubRedisCfg
    binance: object
    risk_parameters: object


class _StubAsyncService:
    def __init__(self) -> None:
        self.started = False
        self.stopped = False

    async def start(self) -> None:
        self.started = True

    async def stop(self) -> None:
        self.stopped = True

    async def health_check(self) -> dict[str, str]:
        return {"status": "healthy"}

    async def get_metrics(self) -> dict[str, int]:
        return {"ok": 1}


class _StubEventBus(_StubAsyncService):
    def __init__(self) -> None:
        super().__init__()
        self.subscribed: list[tuple[str, list[object] | None]] = []
        self.unsubscribed: list[str] = []

    async def subscribe(
        self,
        subscriber_id: str,
        handler: object,
        event_types: list[object] | None = None,
        priority: int = 0,
        max_retries: int = 3,
        *,
        serialize_by_key: bool = False,
        key_extractor: object | None = None,
    ) -> str:
        _ = handler, priority, max_retries, serialize_by_key, key_extractor
        self.subscribed.append((subscriber_id, event_types))
        return f"sub-{len(self.subscribed)}"

    async def unsubscribe(self, subscription_id: str) -> bool:
        self.unsubscribed.append(subscription_id)
        return True


class _StubDBAdapter:
    def __init__(self) -> None:
        self.closed = False

    async def initialize(self) -> None:
        return None

    async def close(self) -> None:
        self.closed = True

    async def health_check(self) -> dict[str, str]:
        return {"status": "healthy"}

    async def has_incomplete_execution_intent_outside_venue(
        self,
        active_venue: str,
    ) -> bool:
        _ = active_venue
        return False

    async def insert_equity_sample(
        self,
        *,
        equity: Decimal,
        timestamp: datetime,
        source_timestamp: datetime | None = None,
    ) -> bool:
        _ = equity, timestamp, source_timestamp
        return True


class _StubRedisAdapter(_StubDBAdapter):
    async def publish(self, channel: str, message: Any) -> int:
        _ = channel, message
        return 1


class _StubRouterClient(_StubDBAdapter):
    async def get_internal_equity(self, *, venue: str | None = None) -> tuple[Decimal, datetime]:
        _ = venue
        return Decimal("10000"), datetime(2026, 2, 6, 12, 0, tzinfo=UTC)


def _stub_cfg() -> _StubConfig:
    return _StubConfig(
        database=_StubDatabaseCfg(),
        redis=_StubRedisCfg(),
        binance=type("BinanceCfg", (), {"api_key": "", "api_secret": "", "testnet": True})(),
        risk_parameters=type(
            "RiskParams",
            (),
            {
                "risk_per_trade": Decimal("0.005"),
                "max_position_size": Decimal("0.1"),
            },
        )(),
    )


def _patch_main_for_quarantine(
    monkeypatch: pytest.MonkeyPatch,
    main_mod: Any,
) -> tuple[_StubEventBus, dict[str, int]]:
    bus = _StubEventBus()
    ctor_counts = {"smc": 0, "retest": 0, "decision_publisher": 0}

    def make_smc(**_kwargs: Any) -> _StubAsyncService:
        ctor_counts["smc"] += 1
        return _StubAsyncService()

    def make_retest(**_kwargs: Any) -> _StubAsyncService:
        ctor_counts["retest"] += 1
        return _StubAsyncService()

    def make_dp(**_kwargs: Any) -> _StubAsyncService:
        ctor_counts["decision_publisher"] += 1
        return _StubAsyncService()

    monkeypatch.setenv("EXECUTION_MODE", "disabled")
    monkeypatch.setenv("TRADING_SYMBOLS", "BTCUSDT")
    monkeypatch.setenv("LIVE_REST_FALLBACK_ENABLED", "0")

    monkeypatch.setattr(main_mod, "TimescaleDBAdapter", lambda **_: _StubDBAdapter())
    monkeypatch.setattr(main_mod, "RedisAdapter", lambda **_: _StubRedisAdapter())
    monkeypatch.setattr(main_mod, "RouterHTTPClient", lambda **_: _StubRouterClient())
    monkeypatch.setattr(main_mod, "IngestService", lambda **_: _StubAsyncService())
    monkeypatch.setattr(main_mod, "FeatureService", lambda **_: _StubAsyncService())
    monkeypatch.setattr(main_mod, "SMCEngine", make_smc)
    monkeypatch.setattr(main_mod, "RetestEngine", make_retest)
    monkeypatch.setattr(main_mod, "DecisionPublisher", make_dp)
    monkeypatch.setattr(main_mod, "RiskManager", lambda *_: object())
    monkeypatch.setattr(main_mod, "set_event_bus", lambda *_: None)

    import app.engine.bus as bus_mod

    monkeypatch.setattr(bus_mod, "create_event_bus", lambda: bus)
    return bus, ctor_counts


def test_smc_enabled_from_env_defaults_false(monkeypatch: pytest.MonkeyPatch) -> None:
    from app.engine import main as main_mod

    monkeypatch.delenv("SMC_ENABLED", raising=False)
    assert main_mod._smc_enabled_from_env() is False


@pytest.mark.parametrize("raw_val", ["1", "true", "TRUE", "yes", "on"])
def test_smc_enabled_from_env_truthy_values(
    monkeypatch: pytest.MonkeyPatch,
    raw_val: str,
) -> None:
    from app.engine import main as main_mod

    monkeypatch.setenv("SMC_ENABLED", raw_val)
    assert main_mod._smc_enabled_from_env() is True


@pytest.mark.parametrize("raw_val", ["0", "false", "no", "off", ""])
def test_smc_enabled_from_env_falsy_values(
    monkeypatch: pytest.MonkeyPatch,
    raw_val: str,
) -> None:
    from app.engine import main as main_mod

    monkeypatch.setenv("SMC_ENABLED", raw_val)
    assert main_mod._smc_enabled_from_env() is False


@pytest.mark.asyncio
async def test_smc_quarantine_default_off_skips_services_and_subscriptions(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from app.engine import main as main_mod

    previous_services = dict(main_mod.services)
    try:
        main_mod.services.clear()
        monkeypatch.delenv("SMC_ENABLED", raising=False)
        monkeypatch.delenv("SIGNAL_EMITTER_SUBSCRIBER_ENABLED", raising=False)

        bus, ctor_counts = _patch_main_for_quarantine(monkeypatch, main_mod)

        await main_mod.initialize_services(_stub_cfg())  # type: ignore[arg-type]
        await main_mod.start_services()

        assert ctor_counts == {"smc": 0, "retest": 0, "decision_publisher": 0}
        assert "smc" not in main_mod.services
        assert "retest_engine" not in main_mod.services
        assert "decision_publisher" not in main_mod.services

        subscribed_types: set[object] = set()
        for _, event_types in bus.subscribed:
            if event_types:
                subscribed_types.update(event_types)

        assert EventType.SMC_EVENT not in subscribed_types
        assert EventType.ZONE_UPDATE not in subscribed_types
        assert EventType.RETEST_SIGNAL not in subscribed_types

        assert EventType.ORDER_UPDATE in subscribed_types
        assert EventType.ORDER_PLACED in subscribed_types
        assert EventType.TRADING_DECISION in subscribed_types

        health = await main_mod.health_check()
        assert health.status == "healthy"
        assert "smc" not in health.services

        metrics = await main_mod.get_metrics()
        assert metrics.smc == {}
        assert metrics.decision == {}

        await main_mod.shutdown_services()
        assert bus.stopped is True
    finally:
        main_mod.services.clear()
        main_mod.services.update(previous_services)


@pytest.mark.asyncio
async def test_signal_emitter_subscriber_fails_fast_when_smc_quarantined(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from app.engine import main as main_mod

    previous_services = dict(main_mod.services)
    try:
        main_mod.services.clear()
        monkeypatch.delenv("SMC_ENABLED", raising=False)
        monkeypatch.setenv("SIGNAL_EMITTER_SUBSCRIBER_ENABLED", "1")
        monkeypatch.delenv("BFF_URL", raising=False)
        monkeypatch.delenv("INTERNAL_ALERTS_TOKEN", raising=False)

        _patch_main_for_quarantine(monkeypatch, main_mod)

        with pytest.raises(RuntimeError, match="SMC_ENABLED"):
            await main_mod.initialize_services(_stub_cfg())  # type: ignore[arg-type]
    finally:
        main_mod.services.clear()
        main_mod.services.update(previous_services)


@pytest.mark.asyncio
async def test_smc_enabled_true_restores_legacy_smc_pipeline(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from app.engine import main as main_mod

    previous_services = dict(main_mod.services)
    try:
        main_mod.services.clear()
        monkeypatch.setenv("SMC_ENABLED", "1")
        monkeypatch.delenv("SIGNAL_EMITTER_SUBSCRIBER_ENABLED", raising=False)

        bus, ctor_counts = _patch_main_for_quarantine(monkeypatch, main_mod)

        await main_mod.initialize_services(_stub_cfg())  # type: ignore[arg-type]
        await main_mod.start_services()

        assert ctor_counts == {"smc": 1, "retest": 1, "decision_publisher": 1}
        assert "smc" in main_mod.services
        assert "retest_engine" in main_mod.services
        assert "decision_publisher" in main_mod.services
        assert main_mod.services["smc"].started is True
        assert main_mod.services["retest_engine"].started is True
        assert main_mod.services["decision_publisher"].started is True

        subscribed_types: set[object] = set()
        for _, event_types in bus.subscribed:
            if event_types:
                subscribed_types.update(event_types)

        assert EventType.SMC_EVENT in subscribed_types
        assert EventType.ZONE_UPDATE in subscribed_types
        assert EventType.RETEST_SIGNAL in subscribed_types

        await main_mod.shutdown_services()
        assert main_mod.services["smc"].stopped is True
        assert main_mod.services["retest_engine"].stopped is True
        assert main_mod.services["decision_publisher"].stopped is True
    finally:
        main_mod.services.clear()
        main_mod.services.update(previous_services)
