package matching

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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

type decision struct {
	Msg        string       `json:"msg"`
	RideID     string       `json:"ride_id"`
	BatchID    string       `json:"batch_id"`
	Candidates []considered `json:"considered"`
}

func decisions(t *testing.T, log *bytes.Buffer) []decision {
	t.Helper()
	var out []decision
	for line := range bytes.Lines(log.Bytes()) {
		var d decision
		if err := json.Unmarshal(line, &d); err != nil {
			t.Fatal(err)
		}
		if d.Msg == "dispatch_decision" {
			out = append(out, d)
		}
	}
	return out
}

func TestDecisionNamesEveryCandidate(t *testing.T) {
	var log bytes.Buffer
	s := NewService(&fakeStore{cands: threeDrivers(), taken: map[string]bool{"b": true}},
		fakeEstimator{eta.Result{Seconds: []float64{300, 100, 200}, Source: "model"}}, cfg, slog.New(slog.NewJSONHandler(&log, nil)))
	m, err := s.Request(context.Background(), "u", geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	got := decisions(t, &log)
	want := []considered{{"b", 100, 0.8, taken}, {"c", 200, 1.5, chosen}, {"a", 300, 0.3, passed}}
	if len(got) != 1 || got[0].RideID != m.RideID || got[0].BatchID != "" || !slices.Equal(got[0].Candidates, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDecisionOfASingleCandidateHasItsETA(t *testing.T) {
	var log bytes.Buffer
	s := NewService(&fakeStore{cands: threeDrivers()[:1]}, fakeEstimator{eta.Result{Seconds: []float64{90}, Source: "model"}},
		cfg, slog.New(slog.NewJSONHandler(&log, nil)))
	if _, err := s.Request(context.Background(), "u", geo.Point{}); err != nil {
		t.Fatal(err)
	}
	got := decisions(t, &log)
	if len(got) != 1 || !slices.Equal(got[0].Candidates, []considered{{"a", 90, 0.3, chosen}}) {
		t.Fatalf("got %+v", got)
	}
}

// The promise that the audit relies on, for batches: whoever was passed over
// would have been no faster. Drivers with another rider are marked as such.
func TestBatchDecisionsKeepThePromise(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	compared := 0
	for range 100 {
		var log bytes.Buffer
		riders, drivers := 2+rng.IntN(5), 1+rng.IntN(8)
		cands := make([]store.Candidate, drivers)
		cost := map[[2]float64]float64{}
		for j := range cands {
			cands[j] = store.Candidate{DriverID: "d" + strconv.Itoa(j), Location: geo.Point{Lat: float64(j)}}
			for i := range riders {
				cost[[2]float64{float64(j), float64(100 + i)}] = rng.Float64() * 1000
			}
		}
		s := batchService(&fakeStore{cands: cands}, pairEstimator{cost: cost}, time.Hour)
		s.log = slog.New(slog.NewJSONHandler(&log, nil))
		ws := make([]*waiter, riders)
		for i := range ws {
			ws[i] = &waiter{riderID: strconv.Itoa(i), pickup: geo.Point{Lat: float64(100 + i)},
				asked: s.now().Add(-time.Duration(rng.IntN(300)) * time.Second), done: make(chan answer, 1)}
		}
		s.resolve(ws)

		got := decisions(t, &log)
		if len(got) != min(riders, drivers) {
			t.Fatalf("%d riders, %d drivers: %d decisions", riders, drivers, len(got))
		}
		winners := map[string]bool{}
		for _, d := range got {
			for _, c := range d.Candidates {
				if c.Outcome == chosen {
					winners[c.DriverID] = true
				}
			}
		}
		for _, d := range got {
			if d.BatchID == "" || d.BatchID != got[0].BatchID || len(d.Candidates) != drivers {
				t.Fatalf("bad decision %+v", d)
			}
			best := d.Candidates[slices.IndexFunc(d.Candidates, func(c considered) bool { return c.Outcome == chosen })]
			for _, c := range d.Candidates {
				if (c.Outcome == passed) == winners[c.DriverID] {
					t.Fatalf("%s has the wrong outcome in %+v", c.DriverID, got)
				}
				if c.Outcome == passed {
					compared++
					if c.ETASeconds < best.ETASeconds-1e-6 {
						t.Fatalf("%s was passed over for a slower driver: %+v", c.DriverID, d)
					}
				}
			}
		}
	}
	if compared == 0 {
		t.Fatal("nothing was compared")
	}
}

func TestDecisionsAreWrittenOncePerRideUnderLoad(t *testing.T) {
	var log syncBuffer
	cands := make([]store.Candidate, 8)
	secs := make([]float64, 8)
	for i := range cands {
		cands[i], secs[i] = store.Candidate{DriverID: strconv.Itoa(i)}, float64(i)
	}
	s := NewService(&fakeStore{cands: cands}, fakeEstimator{eta.Result{Seconds: secs, Source: "model"}}, cfg,
		slog.New(slog.NewJSONHandler(&log, nil)))
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { _, _ = s.Request(context.Background(), "", geo.Point{}) })
	}
	wg.Wait()
	rides := map[string]bool{}
	for _, d := range decisions(t, &log.Buffer) {
		rides[d.RideID] = true
	}
	if n := len(decisions(t, &log.Buffer)); n != 8 || len(rides) != 8 {
		t.Fatalf("%d decisions for %d rides, want 8", n, len(rides))
	}
}

type syncBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}
