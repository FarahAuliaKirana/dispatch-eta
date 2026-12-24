package matching

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/store"
)

// bruteForce returns the best (matches, total cost) over every assignment.
func bruteForce(cost [][]float64, row int, taken []bool) (int, float64) {
	if row == len(cost) {
		return 0, 0
	}
	bestN, bestC := bruteForce(cost, row+1, taken)
	for j, c := range cost[row] {
		if taken[j] || c >= noPair {
			continue
		}
		taken[j] = true
		n, rest := bruteForce(cost, row+1, taken)
		taken[j] = false
		if n+1 > bestN || (n+1 == bestN && rest+c < bestC) {
			bestN, bestC = n+1, rest+c
		}
	}
	return bestN, bestC
}

func TestAssignmentIsOptimal(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		rows, cols := 1+rng.IntN(5), rng.IntN(6)
		cost := make([][]float64, rows)
		for i := range cost {
			cost[i] = make([]float64, cols)
			for j := range cost[i] {
				cost[i][j] = noPair
				if rng.Float64() < 0.6 {
					cost[i][j] = rng.Float64()*3600 - 300 // waited longer than the ETA: negative
				}
			}
		}
		got, n, total := assignMinCost(cost), 0, 0.0
		used := map[int]bool{}
		for i, j := range got {
			if j < 0 {
				continue
			}
			if used[j] || cost[i][j] >= noPair {
				t.Fatalf("invalid assignment %v for %v", got, cost)
			}
			used[j] = true
			n++
			total += cost[i][j]
		}
		wantN, want := bruteForce(cost, 0, make([]bool, cols))
		if n != wantN || math.Abs(total-want) > 1e-3 {
			t.Fatalf("got %d riders at %.3f, want %d at %.3f: %v", n, total, wantN, want, cost)
		}
	}
}

func TestFullBatchIsSolvedQuickly(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	cost := make([][]float64, maxBatch)
	for i := range cost {
		cost[i] = make([]float64, 1500)
		for j := range cost[i] {
			cost[i][j] = noPair
		}
		for range 8 {
			cost[i][rng.IntN(1500)] = rng.Float64() * 2000
		}
	}
	start := time.Now()
	assignMinCost(cost)
	t.Logf("%d riders x 1500 drivers: %v", maxBatch, time.Since(start))
}

func TestDemand(t *testing.T) {
	d, t0 := newDemand(), time.Unix(1_700_000_000, 0)
	here, away := geo.Point{Lat: 40.75, Lon: -73.99}, geo.Point{Lat: 40.65, Lon: -73.78}
	d.record("a", here, t0)
	d.record("far", away, t0)
	if first := d.record("a", here, t0.Add(4*time.Second)); !first.Equal(t0) {
		t.Fatal("a retry must keep the time of the first request")
	}
	if !d.moreThan(0, here, 5, t0) || d.moreThan(1, here, 5, t0) {
		t.Fatal("one rider nearby, retries counted once, the distant rider not at all")
	}
	d.served("a")
	if !d.moreThan(0, here, 5, t0) {
		t.Fatal("a rider served a moment ago is still demand")
	}
	t1 := t0.Add(6 * time.Second)
	if first := d.record("a", here, t1); !first.Equal(t1) {
		t.Fatal("a new ride starts a new wait")
	}
	d.record("b", here, t1.Add(2*forgetAfter))
	if len(d.riders) != 1 {
		t.Fatalf("old riders must be forgotten, have %v", d.riders)
	}
}

// pairEstimator prices a pair by looking up driver latitude and pickup latitude.
type pairEstimator struct {
	fakeEstimator
	cost map[[2]float64]float64
}

func (p pairEstimator) EstimatePairs(_ context.Context, pairs []eta.Pair) []eta.PairETA {
	out := make([]eta.PairETA, len(pairs))
	for i, x := range pairs {
		out[i] = eta.PairETA{Seconds: p.cost[[2]float64{x.Driver.Lat, x.Pickup.Lat}], Source: "model"}
	}
	return out
}

func batchService(s Store, e Estimator, window time.Duration) *Service {
	c := cfg
	c.BatchWindow = window
	return NewService(s, e, c, quiet)
}

// requestAll sends the riders one after another without waiting for answers.
func requestAll(svc *Service, pickups map[string]geo.Point, order []string) map[string]answer {
	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[string]answer{}
	for _, id := range order {
		wg.Go(func() {
			m, err := svc.Request(context.Background(), id, pickups[id])
			mu.Lock()
			got[id] = answer{m, err}
			mu.Unlock()
		})
		time.Sleep(5 * time.Millisecond)
	}
	wg.Wait()
	return got
}

func TestScarceRidersAreMatchedTogether(t *testing.T) {
	// Both drivers are nearer to y. Rider x can only be served well by d1, so
	// y has to take its second choice. Greedy would give d1 to whoever is first.
	s := &fakeStore{cands: []store.Candidate{
		{DriverID: "d1", Location: geo.Point{Lat: 1}}, {DriverID: "d2", Location: geo.Point{Lat: 2}}}}
	e := pairEstimator{cost: map[[2]float64]float64{
		{1, 40.1}: 100, {2, 40.1}: 110, {1, 40.12}: 100, {2, 40.12}: 500, {1, 40.11}: 900, {2, 40.11}: 900}}
	svc := batchService(s, e, 100*time.Millisecond)
	// two riders asked a moment ago, so x and y find 2 drivers for 3 and 4 riders
	for _, id := range []string{"p", "q"} {
		svc.demand.record(id, geo.Point{Lat: 40.11}, time.Now())
	}
	got := requestAll(svc, map[string]geo.Point{"y": {Lat: 40.1}, "x": {Lat: 40.12}}, []string{"y", "x"})
	for id, want := range map[string]string{"y": "d2", "x": "d1"} {
		if a := got[id]; a.err != nil || a.match.DriverID != want || !a.match.Batched || a.match.ETASource != "model" {
			t.Fatalf("%s: want %s, got %+v %v", id, want, a.match, a.err)
		}
	}
}

func TestLongestWaitGoesFirstAndOthersGet404(t *testing.T) {
	s := &fakeStore{cands: []store.Candidate{{DriverID: "d1", Location: geo.Point{Lat: 1}}}}
	e := pairEstimator{cost: map[[2]float64]float64{{1, 40.1}: 100, {1, 40.11}: 115}}
	svc := batchService(s, e, 100*time.Millisecond)
	svc.demand.record("patient", geo.Point{Lat: 40.11}, time.Now().Add(-20*time.Second)) // first try, 20 s ago
	svc.demand.record("other", geo.Point{Lat: 40.1}, time.Now())
	got := requestAll(svc, map[string]geo.Point{"new": {Lat: 40.1}, "patient": {Lat: 40.11}}, []string{"new", "patient"})
	if a := got["patient"]; a.err != nil || a.match.DriverID != "d1" {
		t.Fatalf("patient: %+v %v", a.match, a.err)
	}
	if !errors.Is(got["new"].err, ErrNoDriver) {
		t.Fatalf("new: %v", got["new"].err)
	}
}

func TestNoBatchWithoutCompetition(t *testing.T) {
	for name, tc := range map[string]struct{ drivers, others int }{
		"one rider, few drivers":    {2, 0},
		"many riders, full search":  {cfg.Candidates, 50},
		"as many drivers as riders": {3, 2},
	} {
		t.Run(name, func(t *testing.T) {
			s := &fakeStore{}
			secs := make([]float64, tc.drivers)
			for i := range tc.drivers {
				s.cands = append(s.cands, store.Candidate{DriverID: strconv.Itoa(i)})
				secs[i] = float64(60 + i)
			}
			svc := batchService(s, fakeEstimator{eta.Result{Seconds: secs, Source: "model"}}, time.Hour)
			for i := range tc.others {
				svc.demand.record("o"+strconv.Itoa(i), geo.Point{}, time.Now())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if m, err := svc.Request(ctx, "u1", geo.Point{}); err != nil || m.Batched || m.DriverID != "0" {
				t.Fatalf("got %+v %v", m, err)
			}
		})
	}
}

func TestNewRidersQueueWhileTheLastBatchLeftRidersBehind(t *testing.T) {
	svc := batchService(&fakeStore{}, fakeEstimator{}, time.Second)
	here, away, now := geo.Point{Lat: 40.75, Lon: -73.99}, geo.Point{Lat: 40.65, Lon: -73.78}, time.Unix(1_700_000_000, 0)
	full := cfg.Candidates // the search found as many free drivers as it looks for
	left := make([]geo.Point, full)
	for i := range left {
		left[i] = here
	}
	svc.demand.batchLeft(left, now)
	if !svc.scarce(full, here, now.Add(time.Second)) {
		t.Fatal("a new rider must not jump the queue")
	}
	if svc.scarce(full, away, now.Add(time.Second)) {
		t.Fatal("a shortage elsewhere does not matter")
	}
	if svc.scarce(full, here, now.Add(3*time.Second)) {
		t.Fatal("an old batch does not matter")
	}
	svc.demand.batchLeft(left[1:], now)
	if svc.scarce(full, here, now) {
		t.Fatal("fewer riders left than free drivers")
	}
	svc.demand.batchLeft(nil, now)
	if svc.scarce(0, here, now) {
		t.Fatal("a batch that served everyone ends the shortage")
	}
}

func TestRiderWhoHangsUpGetsNoDriver(t *testing.T) {
	s := &fakeStore{cands: []store.Candidate{{DriverID: "d1", Location: geo.Point{Lat: 1}}}}
	svc := batchService(s, pairEstimator{}, 150*time.Millisecond)
	svc.demand.record("other", geo.Point{}, time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := svc.Request(ctx, "gone", geo.Point{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	// the next batch gets its full window, not the rest of the abandoned one
	start := time.Now()
	m, err := svc.Request(context.Background(), "u2", geo.Point{})
	if err != nil || m.DriverID != "d1" || time.Since(start) < 140*time.Millisecond {
		t.Fatalf("got %+v %v after %v", m, err, time.Since(start))
	}
	if len(s.rides) != 1 {
		t.Fatalf("rides: %+v", s.rides)
	}
}

func TestFullBatchClosesEarly(t *testing.T) {
	sizes := make(chan int, 4)
	b := &batcher{window: time.Hour, flush: func(ws []*waiter) {
		sizes <- len(ws)
		for _, w := range ws {
			w.done <- answer{err: ErrNoDriver}
		}
	}}
	var wg sync.WaitGroup
	for range 2 * maxBatch {
		wg.Go(func() { _, _ = b.wait(context.Background(), &waiter{done: make(chan answer, 1)}) })
	}
	wg.Wait()
	if got := []int{<-sizes, <-sizes}; !slices.Equal(got, []int{maxBatch, maxBatch}) {
		t.Fatalf("batch sizes %v", got)
	}
}

func TestStoreFailureInABatchReachesTheRider(t *testing.T) {
	boom := errors.New("redis down")
	svc := batchService(&fakeStore{err: boom}, pairEstimator{}, time.Hour)
	w := &waiter{done: make(chan answer, 1)}
	svc.resolve([]*waiter{w})
	if a := <-w.done; !errors.Is(a.err, boom) {
		t.Fatalf("got %v", a.err)
	}
}
