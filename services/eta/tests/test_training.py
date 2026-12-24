import sys
from pathlib import Path

import pytest

pytest.importorskip("pandas")
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "training"))
from train import choose  # noqa: E402


def cand(mae, ms):
    return {"val_mae_s": mae, "predict_8_rows_ms": ms}


def test_picks_the_fastest_model_within_tolerance():
    fast_but_worse, good, slightly_better = cand(170.0, 0.5), cand(163.9, 1.8), cand(163.0, 4.0)
    assert choose([fast_but_worse, slightly_better, good]) is good


def test_model_over_the_latency_budget_is_never_chosen():
    slow_best, ok = cand(150.0, 16.7), cand(164.0, 2.0)
    assert choose([slow_best, ok]) is ok


def test_fails_loudly_when_nothing_meets_the_budget():
    with pytest.raises(RuntimeError, match="no candidate"):
        choose([cand(164.0, 5.3), cand(162.5, 16.7)])
