// Package matching assigns a ride request to the available driver with the lowest ETA.
package matching

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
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
	Claim(ctx context.Context, ride store.Ride) (bool, error)
	SetPrediction(ctx context.Context, ride store.Ride) error
	MarkArrived(ctx context.Context, rideID string, at time.Time) (*store.Ride, bool, error)
	Complete(ctx context.Context, rideID string, dropoff geo.Point) error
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
	ETAP90Seconds  float64 `json:"eta_p90_seconds,omitempty"`
	DistanceKm     float64 `json:"distance_km"`
	ETASource      string  `json:"eta_source"`
	FallbackReason string  `json:"fallback_reason,omitempty"`
	ModelVersion   string  `json:"model_version,omitempty"`
	Considered     int     `json:"candidates_considered"`
}

// sourcePending marks a ride whose driver was claimed before its ETA was known.
const sourcePending = "pending"

type Service struct {
	store Store
	eta   Estimator
	cfg   Config
	log   *slog.Logger
	now   func() time.Time
}

func NewService(s Store, e Estimator, cfg Config, log *slog.Logger) *Service {
	return &Service{store: s, eta: e, cfg: cfg, log: log, now: time.Now}
}

// Request finds candidates, ranks them by ETA and claims the best one still free.
func (s *Service) Request(ctx context.Context, riderID string, pickup geo.Point) (*Match, error) {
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

	// With one candidate there is nothing to rank. In a shortage many riders
	// see the same freed driver at once; if each asked the model first, all but
	// one call would be wasted, and the added load would slow the winner too.
	if len(cands) == 1 {
		return s.claimThenEstimate(ctx, riderID, pickup, cands[0], origins)
	}
	res := s.eta.Estimate(ctx, pickup, origins)

	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return res.Seconds[order[a]] < res.Seconds[order[b]] })

	// Another request may claim our first choice between search and claim;
	// walk down the ranking instead of failing.
	rideID := newID()
	for _, i := range order {
		var p90 float64
		if res.P90Seconds != nil {
			p90 = res.P90Seconds[i]
		}
		ok, err := s.store.Claim(ctx, store.Ride{
			ID: rideID, DriverID: cands[i].DriverID, RiderID: riderID, CreatedAt: s.now(),
			ETASeconds: res.Seconds[i], ETAP90Seconds: p90, ETASource: res.Source,
			FallbackReason: res.FallbackReason, ModelVersion: res.ModelVersion, Pickup: pickup,
		})
		if err != nil {
			metrics.Matches.WithLabelValues("error").Inc()
			return nil, err
		}
		if !ok {
			continue
		}
		return s.matched(rideID, cands[i], res, i, len(cands)), nil
	}
	metrics.Matches.WithLabelValues("lost_race").Inc()
	return nil, ErrNoDriver
}

// claimThenEstimate takes the only candidate first and asks for its ETA after,
// so only the rider who won the driver spends a model call.
func (s *Service) claimThenEstimate(ctx context.Context, riderID string, pickup geo.Point, c store.Candidate, origins []eta.Origin) (*Match, error) {
	ride := store.Ride{ID: newID(), DriverID: c.DriverID, RiderID: riderID, CreatedAt: s.now(),
		ETASource: sourcePending, Pickup: pickup}
	ok, err := s.store.Claim(ctx, ride)
	if err != nil {
		metrics.Matches.WithLabelValues("error").Inc()
		return nil, err
	}
	if !ok {
		metrics.Matches.WithLabelValues("lost_race").Inc()
		return nil, ErrNoDriver
	}
	res := s.eta.Estimate(ctx, pickup, origins)
	m := s.matched(ride.ID, c, res, 0, 1)
	ride.ETASeconds, ride.ETAP90Seconds, ride.ETASource = m.ETASeconds, m.ETAP90Seconds, m.ETASource
	ride.FallbackReason, ride.ModelVersion = m.FallbackReason, m.ModelVersion
	// The driver is already assigned, so a failed write must not fail the ride;
	// it only leaves the ride out of the ETA evaluation.
	if err := s.store.SetPrediction(context.WithoutCancel(ctx), ride); err != nil {
		s.log.Error("prediction_store_failed", "ride_id", ride.ID, "error", err.Error())
	}
	return m, nil
}

// matched records a successful assignment of cands[i] and builds the response.
func (s *Service) matched(rideID string, c store.Candidate, res eta.Result, i, considered int) *Match {
	m := &Match{
		RideID:         rideID,
		DriverID:       c.DriverID,
		ETASeconds:     res.Seconds[i],
		DistanceKm:     c.DistanceKm,
		ETASource:      res.Source,
		FallbackReason: res.FallbackReason,
		ModelVersion:   res.ModelVersion,
		Considered:     considered,
	}
	if res.P90Seconds != nil {
		m.ETAP90Seconds = res.P90Seconds[i]
	}
	metrics.Matches.WithLabelValues("matched_" + res.Source).Inc()
	// Prediction log: joined with eta_outcome on ride_id for offline evaluation.
	s.log.Info("eta_prediction", "ride_id", rideID, "driver_id", m.DriverID,
		"eta_s", m.ETASeconds, "eta_p90_s", m.ETAP90Seconds, "eta_source", m.ETASource, "model_version", m.ModelVersion,
		"distance_km", m.DistanceKm, "candidates", considered)
	return m
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Outcome compares what was promised with what happened.
type Outcome struct {
	RideID         string  `json:"ride_id"`
	PredictedS     float64 `json:"predicted_s"`
	ActualS        float64 `json:"actual_s"`
	ErrorS         float64 `json:"error_s"` // actual - predicted
	WithinP90      *bool   `json:"within_p90,omitempty"`
	ETASource      string  `json:"eta_source"`
	AlreadyArrived bool    `json:"already_arrived,omitempty"`
}

// Arrived records the driver reaching the pickup and feeds online ETA
// evaluation. A repeated call returns the same outcome without counting it again.
func (s *Service) Arrived(ctx context.Context, rideID string) (*Outcome, error) {
	ride, first, err := s.store.MarkArrived(ctx, rideID, s.now())
	if err != nil {
		return nil, err
	}
	actual := ride.ArrivedAt.Sub(ride.CreatedAt).Seconds()
	o := &Outcome{RideID: rideID, PredictedS: ride.ETASeconds, ActualS: math.Round(actual*10) / 10,
		ErrorS: math.Round((actual-ride.ETASeconds)*10) / 10, ETASource: ride.ETASource, AlreadyArrived: !first}
	if ride.ETAP90Seconds > 0 {
		within := actual <= ride.ETAP90Seconds
		o.WithinP90 = &within
	}
	if first && ride.ETASource != sourcePending {
		metrics.ETAAbsError.WithLabelValues(ride.ETASource).Observe(math.Abs(o.ErrorS))
		metrics.ETASignedError.WithLabelValues(ride.ETASource).Observe(o.ErrorS)
		if o.WithinP90 != nil {
			metrics.ETAP90Covered.WithLabelValues(map[bool]string{true: "yes", false: "no"}[*o.WithinP90]).Inc()
		}
		s.log.Info("eta_outcome", "ride_id", rideID, "driver_id", ride.DriverID, "predicted_s", ride.ETASeconds,
			"actual_s", o.ActualS, "error_s", o.ErrorS, "eta_source", ride.ETASource, "model_version", ride.ModelVersion)
	}
	return o, nil
}

// Complete ends the ride and frees the driver at the drop-off.
func (s *Service) Complete(ctx context.Context, rideID string, dropoff geo.Point) error {
	return s.store.Complete(ctx, rideID, dropoff)
}
