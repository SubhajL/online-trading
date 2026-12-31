"""Contract and unit tests for RouterHTTPClient.place_order (Spot MARKET) & get_spot_portfolio."""

from __future__ import annotations

from datetime import UTC, datetime
from decimal import Decimal
import json
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock
from uuid import UUID

import pytest

from app.engine.adapters.router_client.http_client import (
    PlaceSpotOrderRequest,
    RouterHTTPClient,
    RouterHTTPError,
    RouterProtocolError,
    RouterTransportError,
    SingleOrderPlacementResult,
    SpotPortfolioSnapshot,
)
from app.engine.models import OrderType, TradingDecision

FIXTURE_PATH = Path(__file__).resolve().parents[1] / "fixtures" / "place_order_contract.json"


def _load_contract_fixture() -> dict[str, Any]:
    return json.loads(FIXTURE_PATH.read_text(encoding="utf-8"))


@pytest.fixture
def router_client() -> RouterHTTPClient:
    client = RouterHTTPClient(
        base_url="http://localhost:8001",
        api_key="test-key",
        timeout=10,
        retry_attempts=3,
    )
    client._initialized = True
    return client


@pytest.mark.asyncio
async def test_place_order_spot_market_matches_shared_contract_and_disables_retry(
    router_client: RouterHTTPClient,
) -> None:
    fixture = _load_contract_fixture()
    expected_req = fixture["place_order_request"]
    fixture_resp = fixture["place_order_response"]

    captured: dict[str, Any] = {}

    async def capture_request(
        method: str,
        endpoint: str,
        data: dict[str, Any] | None = None,
        params: dict[str, Any] | None = None,
        retry_transport: bool = True,
    ) -> dict[str, Any]:
        captured["method"] = method
        captured["endpoint"] = endpoint
        captured["data"] = data
        captured["params"] = params
        captured["retry_transport"] = retry_transport
        return fixture_resp

    router_client._make_request = AsyncMock(side_effect=capture_request)  # type: ignore[method-assign]

    req = PlaceSpotOrderRequest(
        client_order_id=expected_req["client_order_id"],
        symbol=expected_req["symbol"],
        side=expected_req["side"],
        quantity=Decimal(expected_req["quantity"]),
        reference_price=Decimal(expected_req["reference_price"]),
        metadata=expected_req["metadata"],
    )

    result = await router_client.place_order(decision=req)

    assert captured["method"] == "POST"
    assert captured["endpoint"] == "/place_order"
    assert captured["retry_transport"] is False
    assert captured["data"] == expected_req

    assert isinstance(result, SingleOrderPlacementResult)
    assert result.order_id == fixture_resp["order_id"]
    assert result.client_order_id == expected_req["client_order_id"]
    assert result.symbol == "BTCUSDT"
    assert result.side == "BUY"
    assert result.order_type == "MARKET"
    assert result.status == "FILLED"
    assert result.quantity == Decimal("0.15")
    assert result.executed_qty == Decimal("0.15")
    assert result.average_fill_price == Decimal("65010.25")
    assert result.transact_time == datetime(2026, 4, 1, 0, 0, 5, tzinfo=UTC)
    assert result.idempotent_replay is False


@pytest.mark.asyncio
async def test_place_order_spot_market_parses_idempotent_replay(
    router_client: RouterHTTPClient,
) -> None:
    fixture = _load_contract_fixture()
    expected_req = fixture["place_order_request"]
    router_client._make_request = AsyncMock(  # type: ignore[method-assign]
        return_value=fixture["place_order_replay_response"],
    )

    req = PlaceSpotOrderRequest(
        client_order_id=expected_req["client_order_id"],
        symbol=expected_req["symbol"],
        side=expected_req["side"],
        quantity=Decimal(expected_req["quantity"]),
        reference_price=Decimal(expected_req["reference_price"]),
        metadata=expected_req["metadata"],
    )

    result = await router_client.place_order(req)
    assert result.idempotent_replay is True


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "mutation",
    [
        {"symbol": "ETHUSDT"},
        {"client_order_id": "t2-wrong-id"},
        {"side": "SELL"},
        {"order_type": "LIMIT"},
        {"status": "GARBAGE"},
        {"status": "NEW"},
        {"order_id": True},
        {"order_id": 0},
        {"quantity": "NaN"},
        {"quantity": "10", "executed_qty": "10"},  # exceeds requested 0.15
        {"executed_qty": "-0.01"},
        {"executed_qty": "0.16"},  # exceeds quantity 0.15
        {"status": "FILLED", "executed_qty": "0", "average_fill_price": "0"},
        {"status": "FILLED", "executed_qty": "0.10"},  # partial FILLED inconsistent
        {"average_fill_price": "0"},
        {"average_fill_price": "Infinity"},
        {"transact_time": "2026-04-01T00:00:05"},  # missing timezone
        {"idempotent_replay": "false"},
    ],
)
async def test_place_order_spot_market_rejects_protocol_violations(
    router_client: RouterHTTPClient,
    mutation: dict[str, Any],
) -> None:
    fixture = _load_contract_fixture()
    expected_req = fixture["place_order_request"]
    bad_resp = {**fixture["place_order_response"], **mutation}
    router_client._make_request = AsyncMock(return_value=bad_resp)  # type: ignore[method-assign]

    req = PlaceSpotOrderRequest(
        client_order_id=expected_req["client_order_id"],
        symbol=expected_req["symbol"],
        side=expected_req["side"],
        quantity=Decimal(expected_req["quantity"]),
        reference_price=Decimal(expected_req["reference_price"]),
    )

    with pytest.raises(RouterProtocolError):
        await router_client.place_order(req)


@pytest.mark.asyncio
@pytest.mark.parametrize("status_code", [409, 423, 503])
async def test_place_order_spot_market_propagates_http_errors(
    router_client: RouterHTTPClient,
    status_code: int,
) -> None:
    router_client._make_request = AsyncMock(  # type: ignore[method-assign]
        side_effect=RouterHTTPError(status_code, "router error"),
    )

    req = PlaceSpotOrderRequest(
        client_order_id="t2-20260401-BTCUSDT-B",
        symbol="BTCUSDT",
        side="BUY",
        quantity=Decimal("0.15"),
        reference_price=Decimal("65000"),
    )

    with pytest.raises(RouterHTTPError) as exc_info:
        await router_client.place_order(req)
    assert exc_info.value.status == status_code


@pytest.mark.asyncio
async def test_place_order_spot_market_propagates_transport_error(
    router_client: RouterHTTPClient,
) -> None:
    router_client._make_request = AsyncMock(  # type: ignore[method-assign]
        side_effect=RouterTransportError("connection reset"),
    )

    req = PlaceSpotOrderRequest(
        client_order_id="t2-20260401-BTCUSDT-B",
        symbol="BTCUSDT",
        side="BUY",
        quantity=Decimal("0.15"),
        reference_price=Decimal("65000"),
    )

    with pytest.raises(RouterTransportError):
        await router_client.place_order(req)


@pytest.mark.asyncio
async def test_place_order_preserves_legacy_trading_decision_keyword_compat(
    router_client: RouterHTTPClient,
) -> None:
    captured_endpoint: str | None = None

    async def capture_request(
        _method: str,
        endpoint: str,
        data: dict[str, Any] | None = None,
        **_kwargs: Any,
    ) -> dict[str, Any]:
        nonlocal captured_endpoint
        captured_endpoint = endpoint
        assert data is not None
        assert "newClientOrderId" in data
        return {"success": True, "orderId": "legacy-1"}

    router_client._make_request = AsyncMock(side_effect=capture_request)  # type: ignore[method-assign]

    legacy = TradingDecision(
        decision_id=UUID("12345678-1234-5678-1234-567812345678"),
        venue="SPOT",
        symbol="BTCUSDT",
        timestamp=datetime(2026, 4, 1, tzinfo=UTC),
        action="BUY",
        entry_price=Decimal("65000"),
        quantity=Decimal("0.1"),
        order_type=OrderType.MARKET,
        confidence=Decimal("0.9"),
        reasoning="legacy",
    )

    resp = await router_client.place_order(decision=legacy)
    assert captured_endpoint == "/orders"
    assert resp == {"success": True, "orderId": "legacy-1"}


@pytest.mark.asyncio
async def test_get_spot_portfolio_matches_shared_contract(
    router_client: RouterHTTPClient,
) -> None:
    fixture = _load_contract_fixture()
    portfolio_payload = fixture["spot_portfolio_response"]

    captured: dict[str, Any] = {}

    async def capture_request(
        method: str,
        endpoint: str,
        **_kwargs: Any,
    ) -> dict[str, Any]:
        captured["method"] = method
        captured["endpoint"] = endpoint
        return portfolio_payload

    router_client._make_request = AsyncMock(side_effect=capture_request)  # type: ignore[method-assign]

    snap = await router_client.get_spot_portfolio()

    assert captured["method"] == "GET"
    assert captured["endpoint"] == "/internal/spot-portfolio"
    assert isinstance(snap, SpotPortfolioSnapshot)
    assert snap.execution_env == "mainnet"
    assert snap.observed_at == datetime(2026, 4, 1, 0, 0, 2, tzinfo=UTC)
    assert snap.can_trade is True
    assert snap.total_equity_usd == Decimal("51500.5")
    assert snap.available_usdt == Decimal("12000.5")
    assert snap.unpriced_assets == ("XYZ",)
    assert len(snap.balances) == 3

    btc = snap.balances[0]
    assert btc.asset == "BTC"
    assert btc.free == Decimal("0.5")
    assert btc.locked == Decimal("0.1")
    assert btc.total == Decimal("0.6")
    assert btc.usdt_mark == Decimal("65000")
    assert btc.usd_value == Decimal("39000")

    xyz = snap.balances[2]
    assert xyz.asset == "XYZ"
    assert xyz.usdt_mark is None
    assert xyz.usd_value is None


@pytest.mark.asyncio
async def test_place_order_accepts_valid_downward_rounded_quantity(
    router_client: RouterHTTPClient,
) -> None:
    fixture = _load_contract_fixture()
    rounded_resp = {
        **fixture["place_order_response"],
        "quantity": "0.14",
        "executed_qty": "0.14",
    }
    router_client._make_request = AsyncMock(return_value=rounded_resp)  # type: ignore[method-assign]

    req = PlaceSpotOrderRequest(
        client_order_id=fixture["place_order_request"]["client_order_id"],
        symbol="BTCUSDT",
        side="BUY",
        quantity=Decimal("0.15"),
        reference_price=Decimal("65000.00"),
    )

    result = await router_client.place_order(req)
    assert result.quantity == Decimal("0.14")
    assert result.executed_qty == Decimal("0.14")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "mutation",
    [
        {"available_usdt": "NaN"},
        {"available_usdt": "9999999"},  # contradicts USDT free=12000.5
        {"total_equity_usd": "100"},  # contradicts sum of priced balances
        {
            "balances": [
                {
                    "asset": "USDT",
                    "free": "10",
                    "locked": "5",
                    "total": "20",  # 10 + 5 != 20
                    "usdt_mark": "1",
                    "usd_value": "20",
                },
            ],
            "unpriced_assets": [],
            "total_equity_usd": "20",
            "available_usdt": "10",
        },
        {
            "balances": [
                {
                    "asset": "BTC",
                    "free": "1",
                    "locked": "0",
                    "total": "1",
                    "usdt_mark": "65000",
                    "usd_value": None,  # mismatched paired nullability
                },
            ],
            "unpriced_assets": [],
            "total_equity_usd": "0",
            "available_usdt": "0",
        },
        {
            "balances": [
                {
                    "asset": "USDT",
                    "free": "10",
                    "locked": "0",
                    "total": "10",
                    "usdt_mark": "1",
                    "usd_value": "10",
                },
                {
                    "asset": "USDT",
                    "free": "5",
                    "locked": "0",
                    "total": "5",
                    "usdt_mark": "1",
                    "usd_value": "5",
                },
            ],
            "unpriced_assets": [],
            "total_equity_usd": "15",
            "available_usdt": "10",
        },
        {
            # R3 R2-M4: inflated USDT mark != 1 must be rejected even if usd_value matches 2 * total
            "balances": [
                {
                    "asset": "USDT",
                    "free": "10",
                    "locked": "0",
                    "total": "10",
                    "usdt_mark": "2",
                    "usd_value": "20",
                },
            ],
            "unpriced_assets": [],
            "total_equity_usd": "20",
            "available_usdt": "10",
        },
        {
            # R3 R2-M4: unpriced USDT balance (usdt_mark is None) must be rejected
            "balances": [
                {
                    "asset": "USDT",
                    "free": "10",
                    "locked": "0",
                    "total": "10",
                    "usdt_mark": None,
                    "usd_value": None,
                },
            ],
            "unpriced_assets": ["USDT"],
            "total_equity_usd": "0",
            "available_usdt": "10",
        },
    ],
)
async def test_get_spot_portfolio_rejects_malformed_payload(
    router_client: RouterHTTPClient,
    mutation: dict[str, Any],
) -> None:
    fixture = _load_contract_fixture()
    bad_payload = {**fixture["spot_portfolio_response"], **mutation}
    router_client._make_request = AsyncMock(return_value=bad_payload)  # type: ignore[method-assign]

    with pytest.raises(RouterProtocolError):
        await router_client.get_spot_portfolio()
