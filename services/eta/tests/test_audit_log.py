import json
import sys
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "tools"))
from audit_log import broken_rule, read, report, unexplained  # noqa: E402


def line(n, *considered, second=0, batch=""):
    return json.dumps({"time": f"2026-12-25T10:{n % 60:02}:{second:02}.123456789Z", "msg": "dispatch_decision", "ride_id": f"r{n}",
                       "batch_id": batch, "considered": [dict(zip(("driver_id", "eta_s", "distance_km", "outcome"), c)) for c in considered]})


def test_other_log_lines_are_ignored():
    assert len(read(["not json", '{"msg":"eta_prediction","candidates":3}', "7", line(1, ("a", 60, 0.2, "chosen"))])) == 1


def test_only_a_slower_choice_breaks_the_rule():
    ok = read([line(1, ("a", 60, 0.2, "taken"), ("b", 90, 0.5, "chosen"), ("c", 95, 0.4, "passed")),
               line(2, ("a", 60, 0.2, "other_ride"), ("b", 90, 0.5, "chosen"), batch="x"),
               line(3, ("a", 90, 0.2, "passed"), ("b", 90, 0.5, "chosen"))])
    assert broken_rule(ok) == []
    bad = read([line(4, ("a", 60, 0.2, "passed"), ("b", 90, 0.5, "chosen"))])
    assert [(w["driver_id"], b["driver_id"]) for _, w, b in broken_rule(bad)] == [("b", "a")]


def test_a_taken_driver_needs_another_ride():
    taken = line(5, ("a", 60, 0.2, "taken"), ("b", 90, 0.5, "chosen"), second=20)
    assert unexplained(read([taken, line(5, ("a", 50, 0.1, "chosen"), second=19)])) == (1, [])
    marks, odd = unexplained(read([taken, line(7, ("a", 50, 0.1, "chosen"))]))
    assert marks == 1 and odd[0][1]["driver_id"] == "a"


def test_report_finds_a_favoured_driver_even_in_an_altered_log():
    rng = np.random.default_rng(0)
    honest, altered = [], []
    for n in range(600):
        ids = rng.permutation(30)[:6]
        km = rng.uniform(0.1, 2, 6)
        eta = 200 * km * rng.uniform(0.9, 1.1, 6)
        for out, head_start in ((honest, 0), (altered, 150)):
            shown = eta - head_start * (ids == 0)
            order = np.argsort(shown)
            out.append(line(n, *[(f"cab-{ids[k]}", shown[k], km[k], "chosen" if r == 0 else "passed") for r, k in enumerate(order)]))
    text = report(read(honest), "cab-3")
    assert "rule       OK" in text and "distances  OK" in text and "cab-3:" in text
    text = report(read(altered))
    assert "rule       OK" in text and "distances  CHECK: 1 drivers" in text and "cab-0:" in text
    assert "never considered" in report(read(honest), "cab-99")
