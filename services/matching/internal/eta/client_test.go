package eta

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"dispatch-eta/matching/internal/geo"
)

var (
	pickup  = geo.Point{Lat: 40.7580, Lon: -73.9855}
	origins = []Origin{
		{ID: "near", Location: geo.Point{Lat: 40.7600, Lon: -73.9840}},
		{ID: "far", Location: geo.Point{Lat: 40.7800, Lon: -73.9600}},
	}
	quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))
)

func cfg() Config {
	return Config{Timeout: 50 * time.Millisecond, FallbackSpeedKmh: 15, MinSeconds: 60, BreakerWindow: 4, BreakerRatio: 0.75, BreakerCooldown: time.Minute}
}

func etaServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func okHandler(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req batchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := map[string]any{"model_version": "test", "pickup_zone": 161}
		etas := []map[string]any{}
		for i, c := range req.Candidates {
			etas = append(etas, map[string]any{"id": c.ID, "eta_seconds": 100 + i, "eta_p90_seconds": 150 + i, "distance_km": 1})
		}
		resp["etas"] = etas
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func TestEstimateUsesModelWhenHealthy(t *testing.T) {
	var calls atomic.Int32
	srv := etaServer(t, okHandler(&calls))
	res := NewEstimator(NewClient(srv.URL), cfg(), quietLog).Estimate(context.Background(), pickup, origins)
	if res.Source != "model" || res.FallbackReason != "" {
		t.Fatalf("want model result, got %+v", res)
	}
	if res.Seconds[0] != 100 || res.Seconds[1] != 101 || res.ModelVersion != "test" || res.P90Seconds[1] != 151 {
		t.Fatalf("unexpected seconds %+v", res)
	}
}

func TestEstimateFallbackReasons(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		reason  string
	}{
		{"slow service hits timeout", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
			}
		}, "timeout"},
		{"server error", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, "http_5xx"},
		{"out of coverage", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(422) }, "http_4xx"},
		{"garbage body", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("not json")) }, "bad_response"},
		{"wrong ids", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"etas":[{"id":"x","eta_seconds":1},{"id":"y","eta_seconds":2}]}`))
		}, "bad_response"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := etaServer(t, tc.handler)
			start := time.Now()
			res := NewEstimator(NewClient(srv.URL), cfg(), quietLog).Estimate(context.Background(), pickup, origins)
			if res.Source != "fallback" || res.FallbackReason != tc.reason {
				t.Fatalf("want fallback/%s, got %s/%s", tc.reason, res.Source, res.FallbackReason)
			}
			if time.Since(start) > 300*time.Millisecond {
				t.Fatalf("fallback took %v, the timeout should cap it", time.Since(start))
			}
			if !(res.Seconds[0] < res.Seconds[1]) {
				t.Fatalf("heuristic should rank the nearer driver first: %v", res.Seconds)
			}
		})
	}
}

func TestEstimateConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	res := NewEstimator(NewClient(url), cfg(), quietLog).Estimate(context.Background(), pickup, origins)
	if res.FallbackReason != "connection_error" {
		t.Fatalf("want connection_error, got %q", res.FallbackReason)
	}
}

func TestHeuristicMatchesFormula(t *testing.T) {
	srv := etaServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	res := NewEstimator(NewClient(srv.URL), cfg(), quietLog).Estimate(context.Background(), pickup, origins)
	want := geo.HeuristicETASeconds(geo.HaversineKm(origins[1].Location, pickup), 15, 60)
	if res.Seconds[1] != want {
		t.Fatalf("got %v want %v", res.Seconds[1], want)
	}
}

// flakyServer fails the calls whose index (0-based) is in fail.
func flakyServer(t *testing.T, calls *atomic.Int32, fail func(i int32) bool) *httptest.Server {
	var ok atomic.Int32
	return etaServer(t, func(w http.ResponseWriter, r *http.Request) {
		i := calls.Add(1) - 1
		if fail(i) {
			w.WriteHeader(500)
			return
		}
		okHandler(&ok)(w, r)
	})
}

func TestCircuitBreakerOpensOnFailureRateAndCloses(t *testing.T) {
	var calls atomic.Int32
	srv := flakyServer(t, &calls, func(i int32) bool { return i != 2 })
	now := time.Unix(1_700_000_000, 0)
	est := NewEstimator(NewClient(srv.URL), cfg(), quietLog) // window 4, ratio 0.75
	est.now = func() time.Time { return now }

	// fail, fail, ok, fail -> 3 of 4 failed -> open
	for i := 0; i < 4; i++ {
		est.Estimate(context.Background(), pickup, origins)
	}
	res := est.Estimate(context.Background(), pickup, origins)
	if res.FallbackReason != "circuit_open" || calls.Load() != 4 {
		t.Fatalf("breaker should short-circuit: reason=%q calls=%d", res.FallbackReason, calls.Load())
	}

	// still failing after the cooldown: the single probe fails and the
	// breaker opens again without letting other calls through
	now = now.Add(2 * time.Minute)
	if res = est.Estimate(context.Background(), pickup, origins); res.FallbackReason == "circuit_open" {
		t.Fatalf("after cooldown one probe should reach the service, got %+v", res)
	}
	if calls.Load() != 5 {
		t.Fatalf("probe should have been sent, calls=%d", calls.Load())
	}
	if res = est.Estimate(context.Background(), pickup, origins); res.FallbackReason != "circuit_open" || calls.Load() != 5 {
		t.Fatalf("failed probe must reopen the breaker: reason=%q calls=%d", res.FallbackReason, calls.Load())
	}

	srvOK := etaServer(t, okHandler(&calls)) // the service has recovered
	est.client = NewClient(srvOK.URL)
	now = now.Add(2 * time.Minute)
	for i := 0; i < 3; i++ {
		if res = est.Estimate(context.Background(), pickup, origins); res.Source != "model" {
			t.Fatalf("call %d: breaker should close after a successful probe, got %+v", i, res)
		}
	}
}

func TestHalfOpenAllowsOneProbeAtATime(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := etaServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		<-release
		r.Body = io.NopCloser(bytes.NewReader(body))
		okHandler(&calls)(w, r)
	})
	c := cfg()
	c.Timeout = 2 * time.Second
	now := time.Unix(1_700_000_000, 0)
	est := NewEstimator(NewClient(srv.URL), c, quietLog)
	est.now = func() time.Time { return now }
	est.openUntil = now.Add(-time.Second) // cooldown just ended

	done := make(chan Result)
	go func() { done <- est.Estimate(context.Background(), pickup, origins) }()
	deadline := time.Now().Add(time.Second)
	for {
		est.mu.Lock()
		p := est.probing
		est.mu.Unlock()
		if p || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if res := est.Estimate(context.Background(), pickup, origins); res.FallbackReason != "circuit_open" {
		t.Fatalf("second caller during the probe should fall back immediately, got %+v", res)
	}
	close(release)
	if res := <-done; res.Source != "model" {
		t.Fatalf("probe should succeed, got %+v", res)
	}
	if res := est.Estimate(context.Background(), pickup, origins); res.Source != "model" {
		t.Fatalf("breaker should be closed after the probe, got %+v", res)
	}
}

func TestCircuitBreakerIgnoresSparseFailures(t *testing.T) {
	var calls atomic.Int32
	srv := flakyServer(t, &calls, func(i int32) bool { return i%2 == 0 }) // 50% < 75%
	est := NewEstimator(NewClient(srv.URL), cfg(), quietLog)
	for i := 0; i < 20; i++ {
		if res := est.Estimate(context.Background(), pickup, origins); res.FallbackReason == "circuit_open" {
			t.Fatalf("breaker opened at call %d on a 50%% failure rate", i)
		}
	}
	if calls.Load() != 20 {
		t.Fatalf("every call should reach the service, got %d", calls.Load())
	}
}

func TestCallerDeadlineIsRespected(t *testing.T) {
	srv := etaServer(t, func(w http.ResponseWriter, r *http.Request) {
		// net/http only notices a client hang-up once the body has been read.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	c := cfg()
	c.Timeout = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := NewEstimator(NewClient(srv.URL), c, quietLog).Estimate(ctx, pickup, origins)
	if res.FallbackReason != "timeout" || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("parent deadline should win: %+v after %v", res, time.Since(start))
	}
}

func TestFallbackUsesSpeedForLocalHour(t *testing.T) {
	srv := etaServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	c := cfg()
	c.FallbackSpeedByHour = make([]float64, 24)
	for h := range c.FallbackSpeedByHour {
		c.FallbackSpeedByHour[h] = 20
	}
	c.FallbackSpeedByHour[18] = 10 // evening peak, NYC time
	est := NewEstimator(NewClient(srv.URL), c, quietLog)
	// 23:30 UTC on 12 Mar 2024 is 19:30 EDT; 22:30 UTC is 18:30 EDT
	est.now = func() time.Time { return time.Date(2024, 3, 12, 22, 30, 0, 0, time.UTC) }
	peak := est.Estimate(context.Background(), pickup, origins).Seconds[1]
	est.now = func() time.Time { return time.Date(2024, 3, 12, 23, 30, 0, 0, time.UTC) }
	later := est.Estimate(context.Background(), pickup, origins).Seconds[1]
	if peak <= later*1.9 {
		t.Fatalf("18:00 NYC should use 10 km/h (twice the time of 20 km/h): peak=%v later=%v", peak, later)
	}
}
