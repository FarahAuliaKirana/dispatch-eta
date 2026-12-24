package eta

import (
	"context"
	"fmt"
	"time"

	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/metrics"
)

// Pair is one possible assignment: a driver's position and a rider's pickup.
type Pair struct{ Driver, Pickup geo.Point }

// PairETA is the estimate for one Pair.
type PairETA struct {
	Seconds        float64
	P90Seconds     float64 // 0 when unknown
	Source         string  // "model" or "fallback"
	FallbackReason string
	ModelVersion   string
}

// Pairs asks the model for many pickups in one call. A pair the model does not
// cover comes back with an empty Source.
func (c *Client) Pairs(ctx context.Context, pairs []Pair) ([]PairETA, error) {
	body := struct {
		Pairs [][4]float64 `json:"pairs"`
	}{make([][4]float64, len(pairs))}
	for i, p := range pairs {
		body.Pairs[i] = [4]float64{p.Driver.Lat, p.Driver.Lon, p.Pickup.Lat, p.Pickup.Lon}
	}
	var out struct {
		ModelVersion string     `json:"model_version"`
		Seconds      []*float64 `json:"eta_seconds"`
		P90          []*float64 `json:"eta_p90_seconds"`
	}
	if err := c.post(ctx, "/v1/eta/pairs", body, &out); err != nil {
		return nil, err
	}
	if len(out.Seconds) != len(pairs) || len(out.P90) != len(pairs) {
		return nil, fmt.Errorf("decode: got %d etas for %d pairs", len(out.Seconds), len(pairs))
	}
	res := make([]PairETA, len(pairs))
	for i, s := range out.Seconds {
		if s == nil {
			continue
		}
		res[i] = PairETA{Seconds: *s, Source: "model", ModelVersion: out.ModelVersion}
		if out.P90[i] != nil {
			res[i].P90Seconds = *out.P90[i]
		}
	}
	return res, nil
}

// EstimatePairs is Estimate for many riders at once. It shares the circuit
// breaker, and like Estimate it never fails.
func (e *Estimator) EstimatePairs(ctx context.Context, pairs []Pair) []PairETA {
	reason := "circuit_open"
	var res []PairETA
	if allowed, probe := e.admit(); allowed {
		timeout := e.cfg.PairsTimeout
		if timeout == 0 {
			timeout = e.cfg.Timeout
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		start := time.Now()
		var err error
		res, err = e.client.Pairs(callCtx, pairs)
		outcome := "pairs_ok"
		reason = "out_of_coverage" // for single pairs the model skipped
		if err != nil {
			reason = classify(err)
			outcome = "pairs_" + reason
			e.log.Warn("eta_fallback", "reason", reason, "pairs", len(pairs), "error", err.Error())
		}
		metrics.ETACallDuration.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
		e.record(err != nil, probe)
	}
	if res == nil {
		res = make([]PairETA, len(pairs))
	}
	speed := e.fallbackSpeed()
	for i, p := range pairs {
		if res[i].Source == "" {
			res[i] = PairETA{Source: "fallback", FallbackReason: reason,
				Seconds: geo.HeuristicETASeconds(geo.HaversineKm(p.Driver, p.Pickup), speed, e.cfg.MinSeconds)}
		}
	}
	return res
}
