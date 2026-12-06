package matching

import (
	"context"
	"errors"
	"testing"
	"time"

	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/store"
)

type fakeStore struct {
	cands   []store.Candidate
	taken   map[string]bool
	err     error
	claimed []string
}

func (f *fakeStore) Nearby(context.Context, geo.Point, float64, int, time.Duration) ([]store.Candidate, error) {
	return f.cands, f.err
}

func (f *fakeStore) Claim(_ context.Context, id string) (bool, error) {
	f.claimed = append(f.claimed, id)
	if f.taken[id] {
		return false, nil
	}
	if f.taken == nil {
		f.taken = map[string]bool{}
	}
	f.taken[id] = true
	return true, nil
}

type fakeEstimator struct{ res eta.Result }

func (f fakeEstimator) Estimate(context.Context, geo.Point, []eta.Origin) eta.Result { return f.res }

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
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{600, 240, 400}, Source: "model"}}, cfg)
	m, err := svc.Request(context.Background(), geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.DriverID != "b" || m.ETASeconds != 240 || m.ETASource != "model" || m.Considered != 3 {
		t.Fatalf("unexpected match %+v", m)
	}
}

func TestFallsThroughWhenBestDriverAlreadyClaimed(t *testing.T) {
	s := &fakeStore{cands: threeDrivers(), taken: map[string]bool{"b": true}}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{600, 240, 400}, Source: "model"}}, cfg)
	m, err := svc.Request(context.Background(), geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.DriverID != "c" {
		t.Fatalf("want c (second best), got %s; claims tried %v", m.DriverID, s.claimed)
	}
}

func TestNoCandidates(t *testing.T) {
	svc := NewService(&fakeStore{}, fakeEstimator{}, cfg)
	if _, err := svc.Request(context.Background(), geo.Point{}); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("want ErrNoDriver, got %v", err)
	}
}

func TestAllCandidatesLostToOtherRequests(t *testing.T) {
	s := &fakeStore{cands: threeDrivers(), taken: map[string]bool{"a": true, "b": true, "c": true}}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{1, 2, 3}, Source: "model"}}, cfg)
	if _, err := svc.Request(context.Background(), geo.Point{}); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("want ErrNoDriver, got %v", err)
	}
}

func TestStoreErrorPropagates(t *testing.T) {
	boom := errors.New("redis down")
	svc := NewService(&fakeStore{err: boom}, fakeEstimator{}, cfg)
	if _, err := svc.Request(context.Background(), geo.Point{}); !errors.Is(err, boom) {
		t.Fatalf("want redis error, got %v", err)
	}
}

func TestFallbackSourceIsReported(t *testing.T) {
	s := &fakeStore{cands: threeDrivers()}
	svc := NewService(s, fakeEstimator{eta.Result{Seconds: []float64{70, 190, 350}, Source: "fallback", FallbackReason: "timeout"}}, cfg)
	m, err := svc.Request(context.Background(), geo.Point{})
	if err != nil {
		t.Fatal(err)
	}
	if m.ETASource != "fallback" || m.FallbackReason != "timeout" || m.DriverID != "a" {
		t.Fatalf("unexpected match %+v", m)
	}
}
