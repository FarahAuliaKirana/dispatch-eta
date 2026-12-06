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
	Source         string // "model" or "fallback"
	FallbackReason string // empty when Source == "model"
	ModelVersion   string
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
		ID         string  `json:"id"`
		EtaSeconds float64 `json:"eta_seconds"`
	} `json:"etas"`
}

// StatusError is returned for non-2xx responses.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("eta service returned %d", e.Code) }

// Batch asks the model for every origin's ETA to pickup. The caller owns the deadline.
func (c *Client) Batch(ctx context.Context, pickup geo.Point, origins []Origin) ([]float64, string, error) {
	body := batchRequest{Pickup: pickup, Candidates: make([]candidate, len(origins))}
	for i, o := range origins {
		body.Candidates[i] = candidate{ID: o.ID, Lat: o.Location.Lat, Lon: o.Location.Lon}
	}
	buf, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/eta/batch", bytes.NewReader(buf))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return nil, "", &StatusError{Code: resp.StatusCode}
	}
	var out batchResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, "", fmt.Errorf("decode: %w", err)
	}
	if len(out.Etas) != len(origins) {
		return nil, "", fmt.Errorf("decode: got %d etas for %d origins", len(out.Etas), len(origins))
	}
	secs := make([]float64, len(origins))
	for i, e := range out.Etas {
		if e.ID != origins[i].ID {
			return nil, "", fmt.Errorf("decode: eta %d is for %q, want %q", i, e.ID, origins[i].ID)
		}
		secs[i] = e.EtaSeconds
	}
	return secs, out.ModelVersion, nil
}

// Batcher is what the estimator needs from a client; tests swap in fakes.
type Batcher interface {
	Batch(ctx context.Context, pickup geo.Point, origins []Origin) ([]float64, string, error)
}

// Config controls the fallback estimator.
type Config struct {
	Timeout          time.Duration // per-call deadline for the ETA service
	FallbackSpeedKmh float64       // effective straight-line speed for the heuristic
	MinSeconds       float64       // floor for heuristic ETAs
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
	if e.breakerOpen() {
		return e.fallback(pickup, origins, "circuit_open", nil)
	}
	callCtx, cancel := context.WithTimeout(ctx, e.cfg.Timeout)
	defer cancel()
	start := time.Now()
	secs, version, err := e.client.Batch(callCtx, pickup, origins)
	elapsed := time.Since(start).Seconds()
	if err != nil {
		reason := classify(err)
		metrics.ETACallDuration.WithLabelValues(reason).Observe(elapsed)
		e.recordFailure()
		return e.fallback(pickup, origins, reason, err)
	}
	metrics.ETACallDuration.WithLabelValues("ok").Observe(elapsed)
	e.recordSuccess()
	return Result{Seconds: secs, Source: "model", ModelVersion: version}
}

func (e *Estimator) fallback(pickup geo.Point, origins []Origin, reason string, err error) Result {
	metrics.ETAFallbacks.WithLabelValues(reason).Inc()
	attrs := []any{"reason", reason, "candidates", len(origins), "pickup_lat", pickup.Lat, "pickup_lon", pickup.Lon}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	e.log.Warn("eta_fallback", attrs...)
	secs := make([]float64, len(origins))
	for i, o := range origins {
		secs[i] = geo.HeuristicETASeconds(geo.HaversineKm(o.Location, pickup), e.cfg.FallbackSpeedKmh, e.cfg.MinSeconds)
	}
	return Result{Seconds: secs, Source: "fallback", FallbackReason: reason}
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

func (e *Estimator) breakerOpen() bool {
	if e.outcomes == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	open := e.now().Before(e.openUntil)
	if open {
		metrics.BreakerOpen.Set(1)
	} else {
		metrics.BreakerOpen.Set(0)
	}
	return open
}

func (e *Estimator) recordFailure() { e.record(true) }
func (e *Estimator) recordSuccess() { e.record(false) }

func (e *Estimator) record(failed bool) {
	if e.outcomes == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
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
