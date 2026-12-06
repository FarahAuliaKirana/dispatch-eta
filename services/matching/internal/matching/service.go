// Package matching assigns a ride request to the available driver with the lowest ETA.
package matching

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"time"

	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/metrics"
	"dispatch-eta/matching/internal/store"
)

// ErrNoDriver means no fresh available driver was found (or all were claimed first).
var ErrNoDriver = errors.New("no driver available")

// Store is the subset of the driver store the matcher uses.
type Store interface {
	Nearby(ctx context.Context, p geo.Point, radiusKm float64, k int, maxAge time.Duration) ([]store.Candidate, error)
	Claim(ctx context.Context, driverID string) (bool, error)
}

// Estimator returns ETAs and never fails (it falls back internally).
type Estimator interface {
	Estimate(ctx context.Context, pickup geo.Point, origins []eta.Origin) eta.Result
}

// Config tunes candidate search.
type Config struct {
	RadiusKm     float64
	Candidates   int
	DriverMaxAge time.Duration
}

// Match is the outcome of a successful assignment.
type Match struct {
	RideID         string  `json:"ride_id"`
	DriverID       string  `json:"driver_id"`
	ETASeconds     float64 `json:"eta_seconds"`
	DistanceKm     float64 `json:"distance_km"`
	ETASource      string  `json:"eta_source"`
	FallbackReason string  `json:"fallback_reason,omitempty"`
	ModelVersion   string  `json:"model_version,omitempty"`
	Considered     int     `json:"candidates_considered"`
}

type Service struct {
	store Store
	eta   Estimator
	cfg   Config
}

func NewService(s Store, e Estimator, cfg Config) *Service {
	return &Service{store: s, eta: e, cfg: cfg}
}

// Request finds candidates, ranks them by ETA and claims the best one still free.
func (s *Service) Request(ctx context.Context, pickup geo.Point) (*Match, error) {
	cands, err := s.store.Nearby(ctx, pickup, s.cfg.RadiusKm, s.cfg.Candidates, s.cfg.DriverMaxAge)
	if err != nil {
		metrics.Matches.WithLabelValues("error").Inc()
		return nil, err
	}
	metrics.Candidates.Observe(float64(len(cands)))
	if len(cands) == 0 {
		metrics.Matches.WithLabelValues("no_driver").Inc()
		return nil, ErrNoDriver
	}

	origins := make([]eta.Origin, len(cands))
	for i, c := range cands {
		origins[i] = eta.Origin{ID: c.DriverID, Location: c.Location}
	}
	res := s.eta.Estimate(ctx, pickup, origins)

	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return res.Seconds[order[a]] < res.Seconds[order[b]] })

	// Another request may claim our first choice between search and claim;
	// walk down the ranking instead of failing.
	for _, i := range order {
		ok, err := s.store.Claim(ctx, cands[i].DriverID)
		if err != nil {
			metrics.Matches.WithLabelValues("error").Inc()
			return nil, err
		}
		if !ok {
			continue
		}
		metrics.Matches.WithLabelValues("matched_" + res.Source).Inc()
		return &Match{
			RideID:         newID(),
			DriverID:       cands[i].DriverID,
			ETASeconds:     res.Seconds[i],
			DistanceKm:     cands[i].DistanceKm,
			ETASource:      res.Source,
			FallbackReason: res.FallbackReason,
			ModelVersion:   res.ModelVersion,
			Considered:     len(cands),
		}, nil
	}
	metrics.Matches.WithLabelValues("lost_race").Inc()
	return nil, ErrNoDriver
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
