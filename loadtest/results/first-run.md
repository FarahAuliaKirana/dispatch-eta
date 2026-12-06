# First baseline run, before the fixes

Same command and load as `baseline.json` (100 rides/s, 300 pings/s, 2,000
drivers, 2 minutes), run against the first version of the stack: circuit
breaker opening after 5 consecutive failures with a 5 s cooldown, 2 uvicorn
workers, model input built as a pandas DataFrame. `baseline.json` was later
overwritten by the rerun after the fixes; these values were copied from that
run's k6 summary and from the matching service's `/metrics` right after it.

k6 summary (ride requests, ms):

| p50 | p90 | p95 | p99 | max |
|---:|---:|---:|---:|---:|
| 11.75 | 17.15 | 37.48 | 153.18 | 160.06 |

Pings: p50 1.20 ms, p95 2.06 ms. HTTP errors: 0. Rides: 7,804 ranked by the
model, 4,197 by the fallback (35%).

`/metrics` on the matching service:

```
matching_eta_call_duration_seconds_count{outcome="ok"} 7804
matching_eta_call_duration_seconds_count{outcome="timeout"} 151
matching_eta_fallback_total{reason="circuit_open"} 4046
matching_eta_fallback_total{reason="timeout"} 151
```

The ETA service reported `eta_inference_duration_seconds` with mean 10.6 ms
over 3,982 batches, about half of the 7,804 successful calls: with 2 workers
and no multiprocess mode, a scrape saw only one worker's counters.
