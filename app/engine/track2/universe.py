"""Pre-barrier and pre-execution Spot symbol health and delisting classification."""

from __future__ import annotations

from collections.abc import Callable, Sequence
from dataclasses import dataclass
from datetime import UTC, datetime
from enum import Enum
import math
from typing import Any, Protocol


class SymbolHealthStatus(str, Enum):
    """3-tier Spot symbol tradability and delisting health status."""

    HEALTHY = "HEALTHY"
    FORCE_EXIT_TRADABLE = "FORCE_EXIT_TRADABLE"
    NON_TRADABLE_STRANDED = "NON_TRADABLE_STRANDED"


class SymbolHealthUnavailableError(RuntimeError):
    """Raised fail-closed when symbol health or monitoring tag feeds cannot be verified."""


@dataclass(frozen=True)
class TagFeedSnapshot:
    """Timestamped snapshot of symbols flagged for Monitoring/Delisting auto-exit."""

    flagged_symbols: frozenset[str]
    observed_at: datetime
    source: str = "external"


class MonitoringTagFeed(Protocol):
    """Pluggable Monitoring/Delisting tag source with freshness TTL."""

    @property
    def max_age_seconds(self) -> float: ...

    async def fetch_flagged_symbols(self, symbols: Sequence[str]) -> TagFeedSnapshot: ...


class ExchangeInfoClient(Protocol):
    """Minimal Binance Spot REST surface needed for symbol health checks."""

    async def get_exchange_info(self, symbol: str | None = None) -> dict[str, Any]: ...


class StaticDenylistTagFeed:
    """Operator-controlled MonitoringTagFeed backed by a static symbol denylist."""

    def __init__(
        self,
        flagged_symbols: Sequence[str] = (),
        *,
        max_age_seconds: float = 3600.0,
        clock: Callable[[], datetime] | None = None,
    ) -> None:
        if not math.isfinite(max_age_seconds) or max_age_seconds <= 0.0:
            raise ValueError(f"max_age_seconds must be finite and > 0, got {max_age_seconds!r}")
        self._flagged = frozenset(s.strip().upper() for s in flagged_symbols if s.strip())
        self._max_age_seconds = float(max_age_seconds)
        self._clock = clock or (lambda: datetime.now(UTC))

    @property
    def max_age_seconds(self) -> float:
        return self._max_age_seconds

    async def fetch_flagged_symbols(self, symbols: Sequence[str]) -> TagFeedSnapshot:
        _ = symbols
        return TagFeedSnapshot(
            flagged_symbols=self._flagged,
            observed_at=self._clock(),
            source="static_denylist",
        )


def parse_force_exit_symbols_env(raw: str | None) -> frozenset[str]:
    """Parse comma-separated TRACK2_FORCE_EXIT_SYMBOLS into normalized uppercase symbols."""
    if not raw:
        return frozenset()
    return frozenset(part.strip().upper() for part in raw.split(",") if part.strip())


_MONITORING_KEYWORDS = ("MONITORING", "DELIST")
_MAX_FUTURE_SKEW_SECONDS = 300.0


def _has_monitoring_or_delisting_marker(entry: dict[str, Any]) -> bool:
    raw_tags = entry.get("tags")
    if isinstance(raw_tags, list):
        for tag in raw_tags:
            if isinstance(tag, str):
                upper = tag.strip().upper()
                if any(kw in upper for kw in _MONITORING_KEYWORDS):
                    return True

    raw_perm_sets = entry.get("permissionSets")
    if isinstance(raw_perm_sets, list):
        for perm_set in raw_perm_sets:
            if isinstance(perm_set, list):
                for perm in perm_set:
                    if isinstance(perm, str):
                        upper = perm.strip().upper()
                        if any(kw in upper for kw in _MONITORING_KEYWORDS):
                            return True
    return False


async def check_spot_symbol_health(
    rest_client: ExchangeInfoClient,
    symbols: Sequence[str],
    *,
    tag_feed: MonitoringTagFeed | None = None,
    force_exit_symbols: frozenset[str] = frozenset(),
    now_utc: datetime | None = None,
) -> dict[str, SymbolHealthStatus]:
    """Classify Spot symbol health across exchangeInfo, MonitoringTagFeed, and operator denylist.

    Fails closed (raises `SymbolHealthUnavailableError`) when `exchangeInfo` is unavailable or
    malformed, or when a configured `tag_feed` raises, returns a naive timestamp, or is stale.
    """
    now = now_utc or datetime.now(UTC)
    if now.tzinfo is None:
        raise SymbolHealthUnavailableError("now_utc must be timezone-aware")

    normalized_symbols = [s.strip().upper() for s in symbols if s.strip()]
    if not normalized_symbols:
        return {}

    try:
        exchange_info = await rest_client.get_exchange_info()
    except Exception as exc:  # noqa: BLE001
        raise SymbolHealthUnavailableError(f"exchangeInfo request failed: {exc}") from exc

    if not isinstance(exchange_info, dict) or not isinstance(exchange_info.get("symbols"), list):
        raise SymbolHealthUnavailableError("exchangeInfo payload missing 'symbols' list")

    info_by_symbol: dict[str, dict[str, Any]] = {}
    for entry in exchange_info["symbols"]:
        if isinstance(entry, dict) and isinstance(entry.get("symbol"), str):
            info_by_symbol[entry["symbol"].strip().upper()] = entry

    feed_flagged: set[str] = set()
    if tag_feed is not None:
        max_age = tag_feed.max_age_seconds
        if not math.isfinite(max_age) or max_age <= 0.0:
            raise SymbolHealthUnavailableError(f"Invalid tag_feed.max_age_seconds: {max_age!r}")
        try:
            snapshot = await tag_feed.fetch_flagged_symbols(normalized_symbols)
        except Exception as exc:  # noqa: BLE001
            raise SymbolHealthUnavailableError(f"MonitoringTagFeed failed: {exc}") from exc
        if snapshot.observed_at.tzinfo is None:
            raise SymbolHealthUnavailableError("MonitoringTagFeed observed_at must be tz-aware")
        age_seconds = (now - snapshot.observed_at.astimezone(UTC)).total_seconds()
        if age_seconds > max_age or age_seconds < -_MAX_FUTURE_SKEW_SECONDS:
            raise SymbolHealthUnavailableError(
                f"MonitoringTagFeed snapshot is stale or invalid (age={age_seconds:.1f}s, "
                f"max_age={max_age:.1f}s, source={snapshot.source})",
            )
        feed_flagged = {s.strip().upper() for s in snapshot.flagged_symbols if s.strip()}

    denylist = {s.strip().upper() for s in force_exit_symbols if s.strip()} | feed_flagged

    result: dict[str, SymbolHealthStatus] = {}
    for sym in normalized_symbols:
        entry = info_by_symbol.get(sym)
        if entry is None:
            result[sym] = SymbolHealthStatus.NON_TRADABLE_STRANDED
            continue

        status = str(entry.get("status", "")).strip().upper()
        spot_allowed = entry.get("isSpotTradingAllowed")
        if status != "TRADING" or spot_allowed is not True:
            result[sym] = SymbolHealthStatus.NON_TRADABLE_STRANDED
            continue

        if sym in denylist or _has_monitoring_or_delisting_marker(entry):
            result[sym] = SymbolHealthStatus.FORCE_EXIT_TRADABLE
            continue

        result[sym] = SymbolHealthStatus.HEALTHY

    return result
