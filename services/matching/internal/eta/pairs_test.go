package eta

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func pairs() []Pair {
	return []Pair{{Driver: origins[0].Location, Pickup: pickup}, {Driver: origins[1].Location, Pickup: pickup}}
}

func TestPairsOutOfCoverageFallsBackAlone(t *testing.T) {
	srv := etaServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Pairs [][4]float64 }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/v1/eta/pairs" || req.Pairs[0] != [4]float64{40.76, -73.984, 40.758, -73.9855} {
			t.Errorf("unexpected request %s %v", r.URL.Path, req.Pairs)
		}
		_, _ = w.Write([]byte(`{"model_version":"v","eta_seconds":[120.5,null],"eta_p90_seconds":[200,null]}`))
	})
	got := NewEstimator(NewClient(srv.URL), cfg(), quietLog).EstimatePairs(context.Background(), pairs())
	if got[0] != (PairETA{Seconds: 120.5, P90Seconds: 200, Source: "model", ModelVersion: "v"}) {
		t.Fatalf("covered pair: %+v", got[0])
	}
	if got[1].Source != "fallback" || got[1].FallbackReason != "out_of_coverage" || got[1].Seconds < 60 {
		t.Fatalf("uncovered pair: %+v", got[1])
	}
}

func TestPairsFailuresFallBackAndOpenTheBreaker(t *testing.T) {
	var calls atomic.Int32
	mode := "down"
	srv := etaServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode {
		case "down":
			w.WriteHeader(503)
		case "short":
			_, _ = w.Write([]byte(`{"eta_seconds":[1],"eta_p90_seconds":[1]}`))
		}
	})
	e := NewEstimator(NewClient(srv.URL), cfg(), quietLog)
	reason := func() string {
		got := e.EstimatePairs(context.Background(), pairs())
		if len(got) != 2 || got[0].Source != "fallback" || got[0].Seconds >= got[1].Seconds {
			t.Fatalf("unexpected fallback %+v", got)
		}
		return got[1].FallbackReason
	}
	if r := reason(); r != "http_5xx" {
		t.Fatalf("got %s", r)
	}
	mode = "short"
	if r := reason(); r != "bad_response" {
		t.Fatalf("got %s", r)
	}
	reason()
	reason()
	if r := reason(); r != "circuit_open" || calls.Load() != 4 {
		t.Fatalf("breaker should be open after 4 failures: %s, %d calls", r, calls.Load())
	}
}

func TestPairsHaveTheirOwnDeadline(t *testing.T) {
	srv := etaServer(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond) // over Timeout, under PairsTimeout
		_, _ = w.Write([]byte(`{"eta_seconds":[1,2],"eta_p90_seconds":[null,null]}`))
	})
	c := cfg()
	c.PairsTimeout = 2 * time.Second
	if got := NewEstimator(NewClient(srv.URL), c, quietLog).EstimatePairs(context.Background(), pairs()); got[1].Source != "model" {
		t.Fatalf("got %+v", got)
	}
}
