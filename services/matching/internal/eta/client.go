// Package eta calls the ETA model service and falls back to a haversine
// heuristic when the call fails, times out, or the circuit breaker is open.
package eta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/metrics"
)

// Origin is a driver whose travel time to the pickup is wanted.
type Origin struct {
	ID       string
	Location geo.Point
}

// Result holds one ETA per origin, in the same order as the request.
type Result struct {
	Seconds        []float64
	P90Seconds     []float64 // nil when the model gave no interval (or on fallback)
	Source         string    // "model" or "fallback"
	FallbackReason string    // empty when Source == "model"
	ModelVersion   string
}

// At returns the estimate for origin i.
func (r Result) At(i int) PairETA {
	p := PairETA{Seconds: r.Seconds[i], Source: r.Source, FallbackReason: r.FallbackReason, ModelVersion: r.ModelVersion}
	if r.P90Seconds != nil {
		p.P90Seconds = r.P90Seconds[i]
	}
	return p
}

// Client talks to the ETA service.
type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 256
	tr.MaxIdleConnsPerHost = 256
	return &Client{baseURL: baseURL, http: &http.Client{Transport: tr}}
}

type batchRequest struct {
	Pickup     geo.Point   `json:"pickup"`
	Candidates []candidate `json:"candidates"`
}

type candidate struct {
	ID  string  `json:"id"`
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type batchResponse struct {
	ModelVersion string `json:"model_version"`
	Etas         []struct {
		ID            string  `json:"id"`
		EtaSeconds    float64 `json:"eta_seconds"`
		EtaP90Seconds float64 `json:"eta_p90_seconds"`
	} `json:"etas"`
}

// StatusError is returned for non-2xx responses.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("eta service returned %d", e.Code) }

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return &StatusError{Code: resp.StatusCode}
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// Batch asks the model for every origin's ETA to pickup. The caller owns the deadline.
func (c *Client) Batch(ctx context.Context, pickup geo.Point, origins []Origin) (Prediction, error) {
	body := batchRequest{Pickup: pickup, Candidates: make([]candidate, len(origins))}
	for i, o := range origins {
		body.Candidates[i] = candidate{ID: o.ID, Lat: o.Location.Lat, Lon: o.Location.Lon}
	}
	var out batchResponse
	if err := c.post(ctx, "/v1/eta/batch", body, &out); err != nil {
		return Prediction{}, err
	}
	if len(out.Etas) != len(origins) {
		return Prediction{}, fmt.Errorf("decode: got %d etas for %d origins", len(out.Etas), len(origins))
	}
	p := Prediction{Seconds: make([]float64, len(origins)), ModelVersion: out.ModelVersion}
	hasP90 := true
	p90 := make([]float64, len(origins))
	for i, e := range out.Etas {
		if e.ID != origins[i].ID {
			return Prediction{}, fmt.Errorf("decode: eta %d is for %q, want %q", i, e.ID, origins[i].ID)
		}
		p.Seconds[i] = e.EtaSeconds
		p90[i] = e.EtaP90Seconds
		hasP90 = hasP90 && e.EtaP90Seconds > 0
	}
	if hasP90 {
		p.P90Seconds = p90
	}
	return p, nil
}

// Prediction is one successful model answer.
type Prediction struct {
	Seconds      []float64
	P90Seconds   []float64
	ModelVersion string
}

// Batcher is what the estimator needs from a client; tests swap in fakes.
type Batcher interface {
	Batch(ctx context.Context, pickup geo.Point, origins []Origin) (Prediction, error)
	Pairs(ctx context.Context, pairs []Pair) ([]PairETA, error)
}

// Config controls the fallback estimator.
type Config struct {
	Timeout          time.Duration // per-call deadline for the ETA service
	PairsTimeout     time.Duration // deadline for a whole matching batch; 0 = Timeout
	FallbackSpeedKmh float64       // effective straight-line speed for the heuristic
	// Optional: 24 speeds indexed by local NYC hour; overrides FallbackSpeedKmh.
	// Evening peak is far slower than 4 am, so one constant is wrong most of the day.
	FallbackSpeedByHour []float64
	MinSeconds          float64 // floor for heuristic ETAs
	// The breaker opens when at least BreakerRatio of the last BreakerWindow
	// calls failed. A rate over a window, not a run of consecutive failures:
	// at 100 rps many calls are in flight at once, so one 150 ms latency spike
	// produces a burst of simultaneous timeouts that says little about health.
	BreakerWindow   int           // calls remembered; 0 disables the breaker
	BreakerRatio    float64       // failure share that opens it, e.g. 0.5
	BreakerCooldown time.Duration // how long it stays open before calls resume
}

// Estimator wraps a Batcher with a timeout, a heuristic fallback and a circuit breaker.
type Estimator struct {
	client Batcher
	cfg    Config
	log    *slog.Logger
	now    func() time.Time

	mu        sync.Mutex
	outcomes  []bool // ring buffer, true = failure
	next      int
	filled    int
	failures  int
	openUntil time.Time
	// After the cooldown the breaker is half-open: exactly one call (the
	// probe) goes to the service while the rest keep falling back. Without
	// this, every call after a cooldown hit a dead service and waited out
	// the full timeout until the failure window filled again.
	probing bool
}

func NewEstimator(client Batcher, cfg Config, log *slog.Logger) *Estimator {
	e := &Estimator{client: client, cfg: cfg, log: log, now: time.Now}
	if cfg.BreakerWindow > 0 {
		e.outcomes = make([]bool, cfg.BreakerWindow)
	}
	return e
}

// Estimate never fails: on any problem it returns heuristic ETAs and says why.
func (e *Estimator) Estimate(ctx context.Context, pickup geo.Point, origins []Origin) Result {
	allowed, probe := e.admit()
	if !allowed {
		return e.fallback(pickup, origins, "circuit_open", nil)
	}
	callCtx, cancel := context.WithTimeout(ctx, e.cfg.Timeout)
	defer cancel()
	start := time.Now()
	pred, err := e.client.Batch(callCtx, pickup, origins)
	elapsed := time.Since(start).Seconds()
	if err != nil {
		reason := classify(err)
		metrics.ETACallDuration.WithLabelValues(reason).Observe(elapsed)
		e.record(true, probe)
		return e.fallback(pickup, origins, reason, err)
	}
	metrics.ETACallDuration.WithLabelValues("ok").Observe(elapsed)
	e.record(false, probe)
	return Result{Seconds: pred.Seconds, P90Seconds: pred.P90Seconds, Source: "model", ModelVersion: pred.ModelVersion}
}

func (e *Estimator) fallback(pickup geo.Point, origins []Origin, reason string, err error) Result {
	metrics.ETAFallbacks.WithLabelValues(reason).Inc()
	attrs := []any{"reason", reason, "candidates", len(origins), "pickup_lat", pickup.Lat, "pickup_lon", pickup.Lon}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	e.log.Warn("eta_fallback", attrs...)
	speed := e.fallbackSpeed()
	secs := make([]float64, len(origins))
	for i, o := range origins {
		secs[i] = geo.HeuristicETASeconds(geo.HaversineKm(o.Location, pickup), speed, e.cfg.MinSeconds)
	}
	return Result{Seconds: secs, Source: "fallback", FallbackReason: reason}
}

var nyc = mustLoad("America/New_York")

func mustLoad(name string) *time.Location {
	loc, err := time.LoadLocation(name) // tzdata is embedded in main via time/tzdata
	if err != nil {
		return time.UTC
	}
	return loc
}

func (e *Estimator) fallbackSpeed() float64 {
	if len(e.cfg.FallbackSpeedByHour) == 24 {
		return e.cfg.FallbackSpeedByHour[e.now().In(nyc).Hour()]
	}
	return e.cfg.FallbackSpeedKmh
}

func classify(err error) string {
	var se *StatusError
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &se) && se.Code >= 500:
		return "http_5xx"
	case errors.As(err, &se):
		return "http_4xx"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.As(err, &ne):
		return "connection_error"
	default:
		return "bad_response"
	}
}

// admit decides whether this call may reach the ETA service. probe is true
// for the single call let through while the breaker is half-open.
func (e *Estimator) admit() (allowed, probe bool) {
	if e.outcomes == nil {
		return true, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.openUntil.IsZero():
		metrics.BreakerOpen.Set(0)
		return true, false
	case e.now().Before(e.openUntil) || e.probing:
		metrics.BreakerOpen.Set(1)
		return false, false
	default: // cooldown over: half-open, let one probe through
		e.probing = true
		return true, true
	}
}

func (e *Estimator) record(failed, probe bool) {
	if e.outcomes == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if probe {
		e.probing = false
		if failed {
			e.openUntil = e.now().Add(e.cfg.BreakerCooldown)
			e.log.Warn("eta_circuit_probe_failed", "cooldown", e.cfg.BreakerCooldown.String())
		} else {
			e.openUntil = time.Time{}
			e.log.Info("eta_circuit_closed")
		}
		return
	}
	if !e.openUntil.IsZero() {
		return // a call admitted before the breaker opened; its outcome is stale
	}
	if e.filled == len(e.outcomes) && e.outcomes[e.next] {
		e.failures--
	}
	e.outcomes[e.next] = failed
	if failed {
		e.failures++
	}
	e.next = (e.next + 1) % len(e.outcomes)
	if e.filled < len(e.outcomes) {
		e.filled++
	}
	if e.filled == len(e.outcomes) && float64(e.failures) >= e.cfg.BreakerRatio*float64(len(e.outcomes)) {
		e.openUntil = e.now().Add(e.cfg.BreakerCooldown)
		e.log.Error("eta_circuit_open", "failures", e.failures, "window", len(e.outcomes), "cooldown", e.cfg.BreakerCooldown.String())
		// start the next window fresh so one bad window opens the breaker once
		clear(e.outcomes)
		e.next, e.filled, e.failures = 0, 0, 0
	}
}
