package integration

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// All riders stand at one spot, so their 8 nearest drivers are the same 8. The
// batch still has to use the drivers further out.
func TestBatchReachesBeyondTheNearestDrivers(t *testing.T) {
	s := newStackWindow(t, 300*time.Millisecond)
	ask := func(rider string) (int, map[string]any) {
		return s.post(t, "/v1/rides", map[string]any{"rider_id": rider,
			"pickup": map[string]float64{"lat": 40.7500, "lon": -73.9900}})
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	assigned := map[string]bool{}
	for i := range 40 {
		wg.Go(func() {
			if code, m := ask(fmt.Sprintf("u%d", i)); code == 201 {
				mu.Lock()
				defer mu.Unlock()
				assigned[m["driver_id"].(string)] = true
			}
		})
	}
	time.Sleep(100 * time.Millisecond) // everyone waits; then drivers are freed
	for i := range 30 {
		s.driver(t, fmt.Sprintf("d%02d", i), 40.7510+float64(i)*0.0005, -73.9900)
	}
	wg.Wait()
	if len(assigned) != 30 {
		t.Fatalf("%d of 30 free drivers used", len(assigned))
	}
}

// 60 riders, 20 drivers. Without batching a rider can lose every candidate to
// others while drivers are still free; one batch must use the whole fleet.
func TestBatchUsesEveryDriverOnce(t *testing.T) {
	for _, mode := range []string{"ok", "down"} {
		t.Run("eta="+mode, func(t *testing.T) {
			s := newStackWindow(t, 300*time.Millisecond)
			s.etaMode.Store(mode)
			// fewer than 8 drivers in reach of each rider, so the search reports scarcity
			for i := range 20 {
				s.driver(t, fmt.Sprintf("d%02d", i), 40.60+float64(i%4)*0.1, -73.95+float64(i/4)*0.001)
			}
			var mu sync.Mutex
			assigned, batched, notFound := map[string]int{}, 0, 0
			ask := func(n int) {
				var wg sync.WaitGroup
				for i := range n {
					wg.Go(func() {
						code, m := s.post(t, "/v1/rides", map[string]any{"rider_id": fmt.Sprintf("n%d-%d", n, i),
							"pickup": map[string]float64{"lat": 40.60 + float64(i%4)*0.1, "lon": -73.951}})
						mu.Lock()
						defer mu.Unlock()
						switch code {
						case 201:
							assigned[m["driver_id"].(string)]++
							if m["batched"] == true {
								batched++
							}
							if want := map[string]string{"ok": "model", "down": "fallback"}[mode]; m["batched"] == true && m["eta_source"] != want {
								t.Errorf("eta source %v", m["eta_source"])
							}
						case 404:
							notFound++
						default:
							t.Errorf("unexpected %d %v", code, m)
						}
					})
				}
				wg.Wait()
			}
			ask(60)
			if len(assigned) != 20 || notFound != 40 || batched == 0 {
				t.Fatalf("%d drivers used, %d riders without, %d batched", len(assigned), notFound, batched)
			}
			for d, n := range assigned {
				if n != 1 {
					t.Fatalf("driver %s assigned %d times", d, n)
				}
			}
		})
	}
}
