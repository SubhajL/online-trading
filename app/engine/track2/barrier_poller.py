"""Synchronized 00:00 UTC closed-bar barrier poller and Track 2 scheduler."""

from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable, Sequence
from dataclasses import dataclass
from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
import logging
from typing import Any, Literal

from app.engine.models import Candle, TimeFrame

logger = logging.getLogger(__name__)


@dataclass(frozen=True)
class BarrierResult:
    """Result of waiting for the synchronized 00:00 UTC daily closed-bar barrier."""

    status: Literal["COMPLETE", "STALE_FAIL_CLOSED", "ERROR"]
    rebalance_date: date
    signal_date: date
    lag_seconds: float
    candles_by_symbol: dict[str, list[Candle]]
    day_open_prices: dict[str, Decimal]
    missing_symbols: tuple[str, ...]
    observed_at: datetime


def _ensure_utc(dt: datetime) -> datetime:
    if dt.tzinfo is None:
        return dt.replace(tzinfo=UTC)
    return dt.astimezone(UTC)


def _deduplicate_and_filter_closed(
    candles: Sequence[Candle],
    *,
    origin_utc: datetime,
    barrier_utc: datetime,
    now_utc: datetime,
) -> list[Candle]:
    close_cutoff = min(barrier_utc, now_utc)
    by_open: dict[datetime, Candle] = {}
    for candle in candles:
        ot = _ensure_utc(candle.open_time)
        ct = _ensure_utc(candle.close_time)
        if ot < origin_utc:
            continue
        # Strictly exclude any forming bar whose close_time exceeds barrier_utc or current clock
        if ct > close_cutoff or ot >= barrier_utc:
            continue
        by_open[ot] = candle
    return [by_open[k] for k in sorted(by_open.keys())]


def _trailing_consecutive_days_ending_at(
    bars: Sequence[Candle],
    signal_open_utc: datetime,
) -> int:
    if not bars:
        return 0
    if _ensure_utc(bars[-1].open_time) != signal_open_utc:
        return 0
    count = 1
    expected = signal_open_utc - timedelta(days=1)
    for idx in range(len(bars) - 2, -1, -1):
        ot = _ensure_utc(bars[idx].open_time)
        if ot == expected:
            count += 1
            expected -= timedelta(days=1)
        else:
            break
    return count


class Track2BarrierPoller:
    """Maintains expanding closed-bar history from `history_origin_date` and enforces 00:00 UTC barrier."""

    def __init__(  # noqa: PLR0913
        self,
        *,
        kline_fetcher: Any,
        repository: Any | None = None,
        warmup_days: int = 200,
        max_lag_seconds: float = 900.0,
        poll_interval_seconds: float = 15.0,
        history_origin_date: date | None = None,
        clock: Callable[[], datetime] | None = None,
        sleep_fn: Callable[[float], Awaitable[None]] | None = None,
    ) -> None:
        self._kline_fetcher = kline_fetcher
        self._repository = repository
        self.warmup_days = warmup_days
        self.max_lag_seconds = max_lag_seconds
        self.poll_interval_seconds = poll_interval_seconds
        self.history_origin_date = history_origin_date
        self._clock = clock or (lambda: datetime.now(UTC))
        self._sleep = sleep_fn or asyncio.sleep

    def _resolve_origin_utc(self, rebalance_date: date) -> datetime:
        origin_date = self.history_origin_date or (
            rebalance_date - timedelta(days=max(self.warmup_days, 200))
        )
        return datetime(origin_date.year, origin_date.month, origin_date.day, tzinfo=UTC)

    async def _fetch_day_open_price(
        self,
        symbol: str,
        *,
        barrier_utc: datetime,
    ) -> Decimal | None:
        """Best-effort fetch of day-D open price (`open_time == barrier_utc`) for paper fills."""
        try:
            batch = await self._kline_fetcher.get_klines(
                symbol=symbol,
                timeframe=TimeFrame.D1,
                start_time=barrier_utc,
                end_time=barrier_utc,
                limit=1,
            )
        except Exception:  # noqa: BLE001
            return None
        for candle in batch:
            if _ensure_utc(candle.open_time) == barrier_utc and candle.open_price > Decimal("0"):
                return candle.open_price
        return None

    async def fetch_latest_mark_price(
        self,
        symbol: str,
        *,
        rebalance_date: date,
    ) -> Decimal | None:
        """Fetch latest tradable mark price for a FORCE_EXIT_TRADABLE symbol without 200d barrier."""
        barrier_utc = datetime(
            rebalance_date.year,
            rebalance_date.month,
            rebalance_date.day,
            tzinfo=UTC,
        )
        day_open = await self._fetch_day_open_price(symbol, barrier_utc=barrier_utc)
        if day_open is not None:
            return day_open
        try:
            batch = await self._kline_fetcher.get_klines(
                symbol=symbol,
                timeframe=TimeFrame.D1,
                start_time=barrier_utc - timedelta(days=5),
                end_time=barrier_utc,
                limit=5,
            )
        except Exception:  # noqa: BLE001
            return None
        for candle in reversed(batch):
            if candle.close_price > Decimal("0"):
                return candle.close_price
        return None

    async def _fetch_symbol_closed_bars(
        self,
        symbol: str,
        *,
        origin_utc: datetime,
        barrier_utc: datetime,
        now_utc: datetime,
    ) -> tuple[list[Candle], Decimal | None]:
        """Fetch expanding closed bars through `barrier_utc` and extract day-D open when present."""
        fetched_all: list[Candle] = []
        cursor = origin_utc
        while cursor <= barrier_utc:
            batch = await self._kline_fetcher.get_klines(
                symbol=symbol,
                timeframe=TimeFrame.D1,
                start_time=cursor,
                end_time=barrier_utc,
                limit=1000,
            )
            if not batch:
                break
            fetched_all.extend(batch)
            last_open = _ensure_utc(batch[-1].open_time)
            next_cursor = last_open + timedelta(days=1)
            if next_cursor <= cursor:
                break
            cursor = next_cursor
            if len(batch) < 1000:
                break

        closed = _deduplicate_and_filter_closed(
            fetched_all,
            origin_utc=origin_utc,
            barrier_utc=barrier_utc,
            now_utc=now_utc,
        )
        if self._repository is not None and closed:
            await self._repository.upsert_daily_candles(closed)

        # Extract true day-D open observation (`open_time == barrier_utc`) for paper fills
        day_open: Decimal | None = None
        for candle in fetched_all:
            if _ensure_utc(candle.open_time) == barrier_utc and candle.open_price > Decimal("0"):
                day_open = candle.open_price
                break
        if day_open is None and closed:
            day_open = closed[-1].close_price
        return closed, day_open

    async def warmup(
        self,
        symbols: Sequence[str],
        *,
        as_of_date: date,
    ) -> dict[str, int]:
        """Backfill durable `candles` history from `history_origin_date` through `as_of_date`."""
        barrier_utc = datetime(as_of_date.year, as_of_date.month, as_of_date.day, tzinfo=UTC)
        origin_utc = self._resolve_origin_utc(as_of_date)
        now_utc = _ensure_utc(self._clock())
        counts: dict[str, int] = {}
        for sym in [s.strip().upper() for s in symbols if s.strip()]:
            bars, _ = await self._fetch_symbol_closed_bars(
                sym,
                origin_utc=origin_utc,
                barrier_utc=barrier_utc,
                now_utc=now_utc,
            )
            counts[sym] = len(bars)
        return counts

    async def wait_for_clock_window(self, rebalance_date: date) -> BarrierResult:
        """Wait for `now >= D 00:00 UTC` and enforce `<= max_lag_seconds` when no healthy symbols need bars."""
        barrier_utc = datetime(
            rebalance_date.year,
            rebalance_date.month,
            rebalance_date.day,
            tzinfo=UTC,
        )
        signal_date = rebalance_date - timedelta(days=1)
        while True:
            now = _ensure_utc(self._clock())
            if now < barrier_utc:
                wait_until_boundary = max(0.01, (barrier_utc - now).total_seconds())
                await self._sleep(min(self.poll_interval_seconds, wait_until_boundary))
                continue
            lag_seconds = (now - barrier_utc).total_seconds()
            if lag_seconds <= self.max_lag_seconds:
                return BarrierResult(
                    status="COMPLETE",
                    rebalance_date=rebalance_date,
                    signal_date=signal_date,
                    lag_seconds=lag_seconds,
                    candles_by_symbol={},
                    day_open_prices={},
                    missing_symbols=(),
                    observed_at=now,
                )
            return BarrierResult(
                status="STALE_FAIL_CLOSED",
                rebalance_date=rebalance_date,
                signal_date=signal_date,
                lag_seconds=lag_seconds,
                candles_by_symbol={},
                day_open_prices={},
                missing_symbols=(),
                observed_at=now,
            )

    async def wait_for_barrier(  # noqa: C901, PLR0912
        self,
        rebalance_date: date,
        active_symbols: Sequence[str],
    ) -> BarrierResult:
        """Wait until `now >= D 00:00 UTC` and all `active_symbols` have `>= warmup_days` closed bars.

        Never accepts forming `D-1` bars before `D 00:00 UTC`. Accepts `0.0 <= lag <= max_lag_seconds`
        (900.0s); returns `STALE_FAIL_CLOSED` if `lag > 900.0s` or incomplete at deadline.
        """
        norm_symbols = tuple(dict.fromkeys(s.strip().upper() for s in active_symbols if s.strip()))
        barrier_utc = datetime(
            rebalance_date.year,
            rebalance_date.month,
            rebalance_date.day,
            tzinfo=UTC,
        )
        signal_date = rebalance_date - timedelta(days=1)
        signal_open_utc = barrier_utc - timedelta(days=1)
        origin_utc = self._resolve_origin_utc(rebalance_date)

        if not norm_symbols:
            now = _ensure_utc(self._clock())
            lag = (now - barrier_utc).total_seconds()
            return BarrierResult(
                status="STALE_FAIL_CLOSED",
                rebalance_date=rebalance_date,
                signal_date=signal_date,
                lag_seconds=lag,
                candles_by_symbol={},
                day_open_prices={},
                missing_symbols=(),
                observed_at=now,
            )

        while True:
            now = _ensure_utc(self._clock())
            # Never poll or accept D-1 candles before the D 00:00 UTC close boundary
            if now < barrier_utc:
                wait_until_boundary = max(0.01, (barrier_utc - now).total_seconds())
                await self._sleep(min(self.poll_interval_seconds, wait_until_boundary))
                continue

            lag_seconds = (now - barrier_utc).total_seconds()
            if lag_seconds > self.max_lag_seconds:
                return BarrierResult(
                    status="STALE_FAIL_CLOSED",
                    rebalance_date=rebalance_date,
                    signal_date=signal_date,
                    lag_seconds=lag_seconds,
                    candles_by_symbol={},
                    day_open_prices={},
                    missing_symbols=norm_symbols,
                    observed_at=now,
                )

            cached_by_symbol: dict[str, list[Candle]] = {}
            if self._repository is not None:
                cached_by_symbol = await self._repository.load_daily_candles(
                    norm_symbols,
                    start_time_utc=origin_utc,
                    end_close_time_utc=barrier_utc,
                )

            candles_by_symbol: dict[str, list[Candle]] = {}
            day_open_prices: dict[str, Decimal] = {}
            missing: list[str] = []

            for sym in norm_symbols:
                bars = _deduplicate_and_filter_closed(
                    cached_by_symbol.get(sym, []),
                    origin_utc=origin_utc,
                    barrier_utc=barrier_utc,
                    now_utc=now,
                )
                day_open: Decimal | None = None
                consec = _trailing_consecutive_days_ending_at(bars, signal_open_utc)
                if consec < self.warmup_days:
                    try:
                        fetched, day_open = await self._fetch_symbol_closed_bars(
                            sym,
                            origin_utc=origin_utc,
                            barrier_utc=barrier_utc,
                            now_utc=now,
                        )
                    except Exception:  # noqa: BLE001
                        logger.warning(
                            "Transient kline fetch error for %s during barrier poll; will retry",
                            sym,
                            exc_info=True,
                        )
                        missing.append(sym)
                        continue
                    bars = _deduplicate_and_filter_closed(
                        [*bars, *fetched],
                        origin_utc=origin_utc,
                        barrier_utc=barrier_utc,
                        now_utc=now,
                    )
                    consec = _trailing_consecutive_days_ending_at(bars, signal_open_utc)
                else:
                    day_open = await self._fetch_day_open_price(sym, barrier_utc=barrier_utc)

                if consec >= self.warmup_days:
                    candles_by_symbol[sym] = bars
                    day_open_prices[sym] = (
                        day_open if day_open is not None else bars[-1].close_price
                    )
                else:
                    missing.append(sym)

            now_after = _ensure_utc(self._clock())
            lag_after = (now_after - barrier_utc).total_seconds()

            if not missing:
                if 0.0 <= lag_after <= self.max_lag_seconds:
                    return BarrierResult(
                        status="COMPLETE",
                        rebalance_date=rebalance_date,
                        signal_date=signal_date,
                        lag_seconds=lag_after,
                        candles_by_symbol=candles_by_symbol,
                        day_open_prices=day_open_prices,
                        missing_symbols=(),
                        observed_at=now_after,
                    )
                return BarrierResult(
                    status="STALE_FAIL_CLOSED",
                    rebalance_date=rebalance_date,
                    signal_date=signal_date,
                    lag_seconds=lag_after,
                    candles_by_symbol={},
                    day_open_prices={},
                    missing_symbols=(),
                    observed_at=now_after,
                )

            if lag_after >= self.max_lag_seconds:
                return BarrierResult(
                    status="STALE_FAIL_CLOSED",
                    rebalance_date=rebalance_date,
                    signal_date=signal_date,
                    lag_seconds=lag_after,
                    candles_by_symbol={},
                    day_open_prices={},
                    missing_symbols=tuple(missing),
                    observed_at=now_after,
                )

            remaining = self.max_lag_seconds - lag_after
            wait_s = min(self.poll_interval_seconds, max(0.01, remaining))
            await self._sleep(wait_s)


class Track2Scheduler:
    """Lifecycle-managed daily 00:00 UTC Track 2 scheduler with startup recovery."""

    def __init__(  # noqa: PLR0913
        self,
        *,
        service: Any,
        rest_client: Any | None = None,
        owns_rest_client: bool = False,
        max_lag_seconds: float = 900.0,
        retry_backoff_seconds: float = 15.0,
        clock: Callable[[], datetime] | None = None,
        sleep_fn: Callable[[float], Awaitable[None]] | None = None,
    ) -> None:
        self._service = service
        self._rest_client = rest_client
        self._owns_rest_client = owns_rest_client
        self._max_lag_seconds = max_lag_seconds
        self._retry_backoff_seconds = retry_backoff_seconds
        self._clock = clock or (lambda: datetime.now(UTC))
        self._sleep = sleep_fn or asyncio.sleep
        self._task: asyncio.Task[None] | None = None
        self._stop_event = asyncio.Event()

    async def start(self) -> None:
        if self._task is not None and not self._task.done():
            return
        self._stop_event.clear()
        if (
            self._owns_rest_client
            and self._rest_client is not None
            and hasattr(self._rest_client, "start")
        ):
            await self._rest_client.start()
        self._task = asyncio.create_task(self._run_loop(), name="track2-daily-scheduler")
        logger.info("Track2Scheduler started")

    async def stop(self) -> None:
        self._stop_event.set()
        if self._task is not None:
            self._task.cancel()
            try:
                await self._task
            except asyncio.CancelledError:
                pass
            self._task = None
        if (
            self._owns_rest_client
            and self._rest_client is not None
            and hasattr(self._rest_client, "stop")
        ):
            await self._rest_client.stop()
        logger.info("Track2Scheduler stopped")

    async def _run_loop(self) -> None:
        try:
            if hasattr(self._service, "recover_pending_runs"):
                await self._service.recover_pending_runs()
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("Track2 startup recovery failed; continuing to schedule loop")

        last_terminal_date: date | None = None
        while not self._stop_event.is_set():
            now = _ensure_utc(self._clock())
            today = now.date()
            today_barrier = datetime(today.year, today.month, today.day, tzinfo=UTC)
            lag_today = (now - today_barrier).total_seconds()

            if last_terminal_date != today and 0.0 <= lag_today <= self._max_lag_seconds:
                try:
                    report = await self._service.run_daily_rebalance(today)
                    if report.status in {"COMPLETED", "STALE_FAIL_CLOSED", "FAILED"}:
                        last_terminal_date = today
                        continue
                except asyncio.CancelledError:
                    raise
                except Exception:
                    logger.exception("Track2 daily rebalance failed for %s; will retry", today)
                await self._sleep(self._retry_backoff_seconds)
                continue

            next_day = today + timedelta(days=1)
            next_barrier = datetime(next_day.year, next_day.month, next_day.day, tzinfo=UTC)
            sleep_seconds = max(1.0, (next_barrier - now).total_seconds())
            await self._sleep(min(sleep_seconds, 60.0))
