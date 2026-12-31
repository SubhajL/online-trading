"""Flag-gated factory wiring Track 2 services into Engine lifespan."""

from __future__ import annotations

from collections.abc import Mapping
from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
import logging
from typing import Any, Literal

from app.engine.ingest.binance_rest import BinanceRestClient
from app.engine.track2.barrier_poller import Track2BarrierPoller, Track2Scheduler
from app.engine.track2.config import load_track2_config_from_env
from app.engine.track2.executor import Track2LiveSpotExecutor, Track2PaperSpotExecutor
from app.engine.track2.repository import Track2DBAdapter, Track2Repository
from app.engine.track2.service import (
    LiveAuthorizationConfig,
    LiveAuthorizationError,
    Track2Service,
    verify_live_authorization,
)
from app.engine.track2.universe import MonitoringTagFeed, parse_force_exit_symbols_env

logger = logging.getLogger(__name__)


def _env_truthy(environ: Mapping[str, str], key: str, default: str = "0") -> bool:
    return environ.get(key, default).strip().lower() in {"1", "true", "yes", "on"}


def _parse_optional_date(raw: str | None) -> date | None:
    if not raw or not raw.strip():
        return None
    return date.fromisoformat(raw.strip())


async def initialize_track2_services(  # noqa: PLR0913
    *,
    environ: Mapping[str, str],
    db_adapter: Track2DBAdapter,
    router_client: Any | None = None,
    correlation_store: Any | None = None,
    rest_client: Any | None = None,
    tag_feed: MonitoringTagFeed | None = None,
    legacy_spot_execution_active: bool = False,
) -> dict[str, object]:
    """Build Track 2 service & scheduler when `TRACK2_ENABLED=1`, or `{}` when disabled."""
    if not _env_truthy(environ, "TRACK2_ENABLED", "0"):
        return {}

    config = load_track2_config_from_env(environ)
    raw_mode = environ.get("TRACK2_EXECUTION_MODE", "paper").strip().lower() or "paper"
    if raw_mode not in {"paper", "live"}:
        raise ValueError(
            f"TRACK2_EXECUTION_MODE must be 'paper' or 'live', got {raw_mode!r}",
        )
    execution_mode: Literal["paper", "live"] = "live" if raw_mode == "live" else "paper"

    portfolio_key = (
        environ.get("TRACK2_PORTFOLIO_KEY", "").strip() or f"track2-spot-{execution_mode}-default"
    )
    raw_starting = environ.get("TRACK2_PAPER_STARTING_BALANCE", "100000").strip() or "100000"
    starting_balance = Decimal(raw_starting)
    if not starting_balance.is_finite() or starting_balance <= Decimal("0"):
        raise ValueError(
            f"TRACK2_PAPER_STARTING_BALANCE must be finite and > 0, got {raw_starting!r}",
        )
    history_origin_date = _parse_optional_date(environ.get("TRACK2_HISTORY_ORIGIN_DATE"))
    if history_origin_date is None:
        history_origin_date = datetime.now(UTC).date() - timedelta(
            days=max(config.warmup_days, 200)
        )
    force_exit_symbols = parse_force_exit_symbols_env(environ.get("TRACK2_FORCE_EXIT_SYMBOLS"))

    live_auth: LiveAuthorizationConfig | None = None
    if execution_mode == "live":
        raw_max_eq = environ.get("TRACK2_LIVE_MAX_EQUITY_USD", "0").strip() or "0"
        try:
            live_max_equity = Decimal(raw_max_eq)
        except Exception as exc:
            raise LiveAuthorizationError(
                f"Invalid TRACK2_LIVE_MAX_EQUITY_USD={raw_max_eq!r}",
            ) from exc
        expected_env = (
            environ.get("TRACK2_EXPECTED_EXECUTION_ENV", "mainnet").strip().lower() or "mainnet"
        )
        live_auth = LiveAuthorizationConfig(
            i_understand_live_trading=(environ.get("I_UNDERSTAND_LIVE_TRADING", "").strip() == "1"),
            live_max_equity_usd=live_max_equity,
            expected_execution_env=expected_env,
            legacy_spot_execution_active=legacy_spot_execution_active,
        )
        await verify_live_authorization(auth=live_auth, router_client=router_client)

    repository = Track2Repository(db_adapter)

    owns_rest = rest_client is None
    market_rest = rest_client
    if market_rest is None:
        market_rest = BinanceRestClient(
            api_key="",
            api_secret="",
            base_url=environ.get("TRACK2_BINANCE_DATA_URL", "").strip()
            or "https://api.binance.com",
            testnet=False,
        )

    poller = Track2BarrierPoller(
        kline_fetcher=market_rest,
        repository=repository,
        warmup_days=config.warmup_days,
        max_lag_seconds=900.0,
        history_origin_date=history_origin_date,
    )

    executor: Any
    if execution_mode == "paper":
        executor = Track2PaperSpotExecutor(
            repository=repository,
            config=config,
            portfolio_key=portfolio_key,
            starting_balance_usd=starting_balance,
            history_origin_date=history_origin_date,
        )
    else:
        executor = Track2LiveSpotExecutor(
            router_client=router_client,
            repository=repository,
            correlation_store=correlation_store,
        )

    service = Track2Service(
        config=config,
        execution_mode=execution_mode,
        portfolio_key=portfolio_key,
        repository=repository,
        barrier_poller=poller,
        rest_client=market_rest,
        executor=executor,
        router_client=router_client,
        live_auth=live_auth,
        tag_feed=tag_feed,
        force_exit_symbols=force_exit_symbols,
        starting_balance_usd=starting_balance,
        history_origin_date=history_origin_date,
    )
    scheduler = Track2Scheduler(
        service=service,
        rest_client=market_rest,
        owns_rest_client=owns_rest,
    )

    logger.info(
        "Initialized Track 2 services (mode=%s, portfolio=%s, target_vol=%.2f)",
        execution_mode,
        portfolio_key,
        config.target_vol,
    )
    return {
        "track2_service": service,
        "track2_scheduler": scheduler,
    }
