"""Track 2 Sleeve A pure math and sizing configuration."""

from __future__ import annotations

from app.engine.track2.allocator import (
    DailyTargetComputation,
    apply_rebalance_buffer,
    compute_daily_trend_targets,
)
from app.engine.track2.config import (
    DEFAULT_TRACK2_UNIVERSE,
    Track2SizingConfig,
    Track2SymbolSpec,
    load_track2_config_from_env,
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
    compute_realized_portfolio_vol,
    compute_shrunk_correlation_matrix,
)

__all__ = [
    "DEFAULT_TRACK2_UNIVERSE",
    "DailyTargetComputation",
    "Track2SizingConfig",
    "Track2SymbolSpec",
    "apply_rebalance_buffer",
    "compute_causal_ewma_vol",
    "compute_causal_newey_west_tstat",
    "compute_causal_yang_zhang_vol",
    "compute_continuous_nw_trend_score",
    "compute_daily_trend_targets",
    "compute_dual_speed_vol",
    "compute_realized_portfolio_vol",
    "compute_shrunk_correlation_matrix",
    "load_track2_config_from_env",
    "make_track2_sizing_config",
]
