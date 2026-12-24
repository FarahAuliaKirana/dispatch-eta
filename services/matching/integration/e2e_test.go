// Package integration exercises the full HTTP path against a real Redis, with
// the ETA service replaced by a controllable stub. Requires REDIS_ADDR.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dispatch-eta/matching/internal/api"
	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/matching"
	"dispatch-eta/matching/internal/store"
)

type stack struct {
	url     string
	etaMode atomic.Value // "ok" | "slow" | "down"
}

func newStack(t *testing.T) *stack { return newStackWindow(t, 0) }

func newStackWindow(t *testing.T, batchWindow time.Duration) *stack {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping end-to-end test")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: 14})
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rdb.FlushDB(context.Background()); rdb.Close() })

	st := &stack{}
	st.etaMode.Store("ok")
	etaStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch st.etaMode.Load() {
		case "slow":
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
			return
		case "down":
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/v1/eta/pairs" {
			var req struct {
				Pairs [][4]float64 `json:"pairs"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			secs := make([]float64, len(req.Pairs))
			for i, p := range req.Pairs { // 1 s per 10 m of latitude and longitude
				secs[i] = 1e4 * (math.Abs(p[0]-p[2]) + math.Abs(p[1]-p[3]))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model_version": "stub", "eta_seconds": secs, "eta_p90_seconds": secs})
			return
		}
		var req struct {
			Candidates []struct {
				ID string `json:"id"`
			} `json:"candidates"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		etas := make([]map[string]any, len(req.Candidates))
		for i, c := range req.Candidates {
			// The stub prefers the driver whose id is "slow-but-close" last, to
			// prove the matcher ranks by ETA rather than by distance.
			secs := 100.0 + float64(i)
			if c.ID == "close-but-slow" {
				secs = 900
			}
			etas[i] = map[string]any{"id": c.ID, "eta_seconds": secs}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model_version": "stub", "etas": etas})
	}))
	t.Cleanup(etaStub.Close)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	drivers := store.NewRedis(rdb)
	est := eta.NewEstimator(eta.NewClient(etaStub.URL), eta.Config{
		Timeout: 80 * time.Millisecond, FallbackSpeedKmh: 15, MinSeconds: 60,
	}, log)
	svc := matching.NewService(drivers, est, matching.Config{RadiusKm: 5, Candidates: 8, DriverMaxAge: time.Minute, BatchWindow: batchWindow}, log)
	srv := httptest.NewServer(api.New(drivers, svc, drivers, log).Handler())
	t.Cleanup(srv.Close)
	st.url = srv.URL
	return st
}

func (s *stack) post(t *testing.T, path string, body any) (int, map[string]any) {
	t.Helper()
	buf, _ := json.Marshal(body)
	resp, err := http.Post(s.url+path, "application/json", bytes.NewReader(buf))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (s *stack) driver(t *testing.T, id string, lat, lon float64) {
	t.Helper()
	if code, _ := s.post(t, "/v1/drivers/"+id+"/location", map[string]any{"lat": lat, "lon": lon}); code != 204 {
		t.Fatalf("ingest %s: %d", id, code)
	}
}

var pickup = map[string]any{"rider_id": "u1", "pickup": map[string]float64{"lat": 40.7580, "lon": -73.9855}}

func TestRideUsesModelRanking(t *testing.T) {
	s := newStack(t)
	s.driver(t, "close-but-slow", 40.7585, -73.9850)
	s.driver(t, "further", 40.7650, -73.9800)

	code, m := s.post(t, "/v1/rides", pickup)
	if code != 201 || m["driver_id"] != "further" || m["eta_source"] != "model" {
		t.Fatalf("got %d %v", code, m)
	}
	// the matched driver is no longer available
	code, m = s.post(t, "/v1/rides", pickup)
	if code != 201 || m["driver_id"] != "close-but-slow" {
		t.Fatalf("second ride: %d %v", code, m)
	}
	if code, _ = s.post(t, "/v1/rides", pickup); code != 404 {
		t.Fatalf("third ride should find nobody, got %d", code)
	}
}

func TestRideFallsBackWhenETAIsSlowOrDown(t *testing.T) {
	for _, mode := range []string{"slow", "down"} {
		t.Run(mode, func(t *testing.T) {
			s := newStack(t)
			s.etaMode.Store(mode)
			s.driver(t, "close-but-slow", 40.7585, -73.9850)
			s.driver(t, "further", 40.7650, -73.9800)

			start := time.Now()
			code, m := s.post(t, "/v1/rides", pickup)
			if code != 201 || m["eta_source"] != "fallback" {
				t.Fatalf("got %d %v", code, m)
			}
			// heuristic ranks by straight-line distance
			if m["driver_id"] != "close-but-slow" {
				t.Fatalf("heuristic should pick the nearest driver, got %v", m["driver_id"])
			}
			if el := time.Since(start); el > 500*time.Millisecond {
				t.Fatalf("ride took %v; ETA timeout should bound it", el)
			}
		})
	}
}

func TestConcurrentRidesNeverShareADriver(t *testing.T) {
	s := newStack(t)
	const drivers, riders = 20, 60
	for i := 0; i < drivers; i++ {
		s.driver(t, fmt.Sprintf("d%02d", i), 40.7580+float64(i)*0.0005, -73.9855)
	}
	var mu sync.Mutex
	assigned := map[string]int{}
	var wg sync.WaitGroup
	notFound := atomic.Int32{}
	for i := 0; i < riders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, m := s.post(t, "/v1/rides", pickup)
			switch code {
			case 201:
				mu.Lock()
				assigned[m["driver_id"].(string)]++
				mu.Unlock()
			case 404:
				notFound.Add(1)
			default:
				t.Errorf("unexpected %d %v", code, m)
			}
		}()
	}
	wg.Wait()
	for id, n := range assigned {
		if n != 1 {
			t.Fatalf("driver %s assigned %d times", id, n)
		}
	}
	// A rider can lose every one of its top-K candidates to concurrent riders
	// and get a 404 while a driver further down is still free, so the number
	// assigned may be below `drivers`; it can never exceed it.
	if len(assigned) > drivers || len(assigned)+int(notFound.Load()) != riders {
		t.Fatalf("assigned %d drivers, %d not found", len(assigned), notFound.Load())
	}
	t.Logf("%d/%d drivers assigned, %d riders got 404", len(assigned), drivers, notFound.Load())
}

func TestRideLifecycleFreesDriverAtDropoff(t *testing.T) {
	s := newStack(t)
	s.driver(t, "d1", 40.7585, -73.9850)
	code, m := s.post(t, "/v1/rides", pickup)
	if code != 201 {
		t.Fatalf("ride: %d %v", code, m)
	}
	id := m["ride_id"].(string)
	if code, _ = s.post(t, "/v1/rides", pickup); code != 404 {
		t.Fatalf("driver should be busy, got %d", code)
	}
	code, o := s.post(t, "/v1/rides/"+id+"/arrived", nil)
	if code != 200 || o["predicted_s"] == nil || o["actual_s"] == nil {
		t.Fatalf("arrived: %d %v", code, o)
	}
	// drop-off at Union Square; the driver becomes available there
	if code, _ = s.post(t, "/v1/rides/"+id+"/complete", map[string]float64{"lat": 40.7359, "lon": -73.9911}); code != 204 {
		t.Fatalf("complete: %d", code)
	}
	unionSq := map[string]any{"rider_id": "u2", "pickup": map[string]float64{"lat": 40.7360, "lon": -73.9910}}
	if code, m = s.post(t, "/v1/rides", unionSq); code != 201 || m["driver_id"] != "d1" {
		t.Fatalf("driver should be free at the drop-off: %d %v", code, m)
	}
}
