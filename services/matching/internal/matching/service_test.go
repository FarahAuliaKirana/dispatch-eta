package matching

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/store"
)

type fakeStore struct {
	mu      sync.Mutex
	cands   []store.Candidate
	taken   map[string]bool
	err     error
	claimed []string
	rides   []store.Ride
}

func (f *fakeStore) MarkArrived(_ context.Context, id string, at time.Time) (*store.Ride, bool, error) {
	for i := range f.rides {
		if f.rides[i].ID == id {
			first := f.rides[i].Status != "arrived"
			if first {
				f.rides[i].Status, f.rides[i].ArrivedAt = "arrived", at
			}
			r := f.rides[i]
			return &r, first, nil
		}
	}
	return nil, false, store.ErrRideNotFound
}

func (f *fakeStore) SetPrediction(_ context.Context, ride store.Ride) error {
	for i := range f.rides {
		if f.rides[i].ID == ride.ID {
			f.rides[i] = ride
			return nil
		}
	}
	return store.ErrRideNotFound
}

func (f *fakeStore) Complete(context.Context, string, geo.Point) error { return nil }

// Rejections and cancellations are tested against real Redis in ../../integration.
func (f *fakeStore) GetRide(context.Context, string) (*store.Ride, error) {
	return nil, store.ErrRideNotFound
}
func (f *fakeStore) Cancel(context.Context, string) (string, error) {
	return "", store.ErrRideNotFound
}
func (f *fakeStore) Reject(context.Context, string, string) (*store.Ride, []string, bool, error) {
	return nil, nil, false, store.ErrRideNotFound
}
func (f *fakeStore) SetTrip(_ context.Context, id string, t store.Trip) error {
	for i := range f.rides {
		if f.rides[i].ID == id {
			f.rides[i].Trip = &t
			return nil
		}
	}
	return store.ErrRideNotFound
}
func (f *fakeStore) MarkNoDriver(context.Context, string) error { return nil }

func (f *fakeStore) Nearby(context.Context, geo.Point, float64, int, time.Duration) ([]store.Candidate, error) {
	return f.cands, f.err
}

func (f *fakeStore) Claim(_ context.Context, ride store.Ride) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := ride.DriverID
	f.claimed = append(f.claimed, id)
	if f.taken[id] {
		return false, nil
	}
	if f.taken == nil {
		f.taken = map[string]bool{}
	}
	f.taken[id] = true
	f.rides = append(f.rides, ride)
	return true, nil
}

type fakeEstimator struct{ res eta.Result }

func (f fakeEstimator) Estimate(context.Context, geo.Point, []eta.Origin) eta.Result { return f.res }

func (f fakeEstimator) EstimatePairs(_ context.Context, pairs []eta.Pair) []eta.PairETA {
	return make([]eta.PairETA, len(pairs))
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var cfg = Config{RadiusKm: 5, Candidates: 8, DriverMaxAge: 30 * time.Second}

func threeDrivers() []store.Candidate {
	return []store.Candidate{
		{DriverID: "a", DistanceKm: 0.3}, // nearest by straight line
		{DriverID: "b", DistanceKm: 0.8},
		{DriverID: "c", DistanceKm: 1.5},
	}
}

func TestPicksLowestETANotNearest(t *testing.T) {
	// "a" is closest but across a river; the model says "b" arrives first.
	s := &fakeStore{cands: threeDrivers()}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{600, 240, 400}, Source: "model"}}, cfg, quiet)
	m, err := svc.Request(context.Background(), "u1", geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.DriverID != "b" || m.ETASeconds != 240 || m.ETASource != "model" || m.Considered != 3 {
		t.Fatalf("unexpected match %+v", m)
	}
}

func TestFallsThroughWhenBestDriverAlreadyClaimed(t *testing.T) {
	s := &fakeStore{cands: threeDrivers(), taken: map[string]bool{"b": true}}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{600, 240, 400}, Source: "model"}}, cfg, quiet)
	m, err := svc.Request(context.Background(), "u1", geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.DriverID != "c" {
		t.Fatalf("want c (second best), got %s; claims tried %v", m.DriverID, s.claimed)
	}
}

func TestNoCandidates(t *testing.T) {
	svc := NewService(&fakeStore{}, fakeEstimator{}, cfg, quiet)
	if _, err := svc.Request(context.Background(), "u1", geo.Point{}); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("want ErrNoDriver, got %v", err)
	}
}

func TestAllCandidatesLostToOtherRequests(t *testing.T) {
	s := &fakeStore{cands: threeDrivers(), taken: map[string]bool{"a": true, "b": true, "c": true}}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{1, 2, 3}, Source: "model"}}, cfg, quiet)
	if _, err := svc.Request(context.Background(), "u1", geo.Point{}); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("want ErrNoDriver, got %v", err)
	}
}

type countingEstimator struct {
	fakeEstimator
	calls int
}

func (c *countingEstimator) Estimate(ctx context.Context, p geo.Point, o []eta.Origin) eta.Result {
	c.calls++
	return c.fakeEstimator.Estimate(ctx, p, o)
}

func TestSingleCandidateIsClaimedBeforeTheModelIsAsked(t *testing.T) {
	est := &countingEstimator{fakeEstimator: fakeEstimator{eta.Result{
		Seconds: []float64{240}, P90Seconds: []float64{300}, Source: "model", ModelVersion: "v"}}}
	s := &fakeStore{cands: threeDrivers()[:1]}
	svc := NewService(s, est, cfg, quiet)

	m, err := svc.Request(context.Background(), "u1", geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.DriverID != "a" || m.ETASeconds != 240 || m.ETAP90Seconds != 300 || m.Considered != 1 {
		t.Fatalf("unexpected match %+v", m)
	}
	if r := s.rides[0]; r.ID != m.RideID || r.ETASeconds != 240 || r.ETASource != "model" || r.RiderID != "u1" {
		t.Fatalf("prediction not stored on the ride: %+v", r)
	}

	// the next rider sees the same, now taken, driver and must not spend a model call
	if _, err := svc.Request(context.Background(), "u2", geo.Point{}); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("want ErrNoDriver, got %v", err)
	}
	if est.calls != 1 {
		t.Fatalf("model asked %d times, want 1", est.calls)
	}
}

func TestStoreErrorPropagates(t *testing.T) {
	boom := errors.New("redis down")
	svc := NewService(&fakeStore{err: boom}, fakeEstimator{}, cfg, quiet)
	if _, err := svc.Request(context.Background(), "u1", geo.Point{}); !errors.Is(err, boom) {
		t.Fatalf("want redis error, got %v", err)
	}
}

func TestFallbackSourceIsReported(t *testing.T) {
	s := &fakeStore{cands: threeDrivers()}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{70, 190, 350}, Source: "fallback", FallbackReason: "timeout"}}, cfg, quiet)
	m, err := svc.Request(context.Background(), "u1", geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.ETASource != "fallback" || m.FallbackReason != "timeout" || m.DriverID != "a" {
		t.Fatalf("unexpected match %+v", m)
	}
}

func TestRideRecordsPredictionAndOutcome(t *testing.T) {
	s := &fakeStore{cands: threeDrivers()}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{600, 240, 400}, P90Seconds: []float64{900, 300, 500},
		Source: "model", ModelVersion: "v"}}, cfg, quiet)
	start := time.Unix(1_700_000_000, 0)
	svc.now = func() time.Time { return start }
	m, err := svc.Request(context.Background(), "u1", geo.Point{Lat: 40.7, Lon: -73.9})
	if err != nil {
		t.Fatal(err)
	}
	r := s.rides[len(s.rides)-1]
	if r.ID != m.RideID || r.ETASeconds != 240 || r.ETAP90Seconds != 300 || r.RiderID != "u1" || r.ETASource != "model" {
		t.Fatalf("ride not recorded with its prediction: %+v", r)
	}

	svc.now = func() time.Time { return start.Add(270 * time.Second) } // 30 s late
	o, err := svc.Arrived(context.Background(), m.RideID)
	if err != nil {
		t.Fatal(err)
	}
	if o.ActualS != 270 || o.ErrorS != 30 || o.WithinP90 == nil || !*o.WithinP90 || o.AlreadyArrived {
		t.Fatalf("unexpected outcome %+v", o)
	}
	again, _ := svc.Arrived(context.Background(), m.RideID)
	if !again.AlreadyArrived || again.ActualS != 270 {
		t.Fatalf("a retried arrival must not be re-timed: %+v", again)
	}
	if _, err := svc.Arrived(context.Background(), "nope"); !errors.Is(err, store.ErrRideNotFound) {
		t.Fatalf("want ErrRideNotFound, got %v", err)
	}
}
