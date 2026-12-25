// Package matching assigns a ride request to the available driver with the lowest ETA.
package matching

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"slices"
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
	SetTrip(ctx context.Context, rideID string, t store.Trip) error
	MarkArrived(ctx context.Context, rideID string, at time.Time) (*store.Ride, bool, error)
	Complete(ctx context.Context, rideID string, dropoff geo.Point) error
	GetRide(ctx context.Context, rideID string) (*store.Ride, error)
	Cancel(ctx context.Context, rideID string) (was string, err error)
	Reject(ctx context.Context, rideID, driverID string) (ride *store.Ride, rejected []string, first bool, err error)
	MarkNoDriver(ctx context.Context, rideID string) error
}

// Estimator returns ETAs and never fails (it falls back internally).
type Estimator interface {
	Estimate(ctx context.Context, pickup geo.Point, origins []eta.Origin) eta.Result
	EstimatePairs(ctx context.Context, pairs []eta.Pair) []eta.PairETA
}

// Config tunes candidate search.
type Config struct {
	RadiusKm     float64
	Candidates   int
	DriverMaxAge time.Duration
	// BatchWindow is how long riders wait to be matched together when they
	// outnumber the free drivers around them. 0 always matches at once.
	BatchWindow time.Duration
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
	Batched        bool    `json:"batched,omitempty"`
	Trip           *Trip   `json:"trip,omitempty"`
}

// Trip tells the rider how long the drive from the pickup to the destination takes.
type Trip struct {
	Dropoff       geo.Point `json:"dropoff"`
	ETASeconds    float64   `json:"eta_seconds"`
	ETAP90Seconds float64   `json:"eta_p90_seconds,omitempty"`
	ETASource     string    `json:"eta_source"`
}

// sourcePending marks a ride whose driver was claimed before its ETA was known.
const sourcePending = "pending"

type Service struct {
	store Store
	eta   Estimator
	cfg   Config
	log   *slog.Logger
	now   func() time.Time

	batch  *batcher // nil when BatchWindow is 0
	demand *demand
}

func NewService(s Store, e Estimator, cfg Config, log *slog.Logger) *Service {
	svc := &Service{store: s, eta: e, cfg: cfg, log: log, now: time.Now}
	if cfg.BatchWindow > 0 {
		svc.demand = newDemand()
		svc.batch = &batcher{window: cfg.BatchWindow, flush: svc.resolve}
	}
	return svc
}

// Request creates a ride and assigns a driver. While drivers are scarce the
// rider first waits for the current batch to close.
func (s *Service) Request(ctx context.Context, riderID string, pickup geo.Point) (*Match, error) {
	if s.batch == nil {
		return s.assign(ctx, newID(), riderID, pickup, nil)
	}
	who := riderID
	if who == "" {
		who = newID() // unnamed riders cannot be told apart, so each request counts
	}
	now := s.now()
	asked := s.demand.record(who, pickup, now)
	cands, err := s.nearby(ctx, pickup, nil)
	if err != nil {
		return nil, err
	}
	var m *Match
	if s.scarce(len(cands), pickup, now) {
		m, err = s.batch.wait(ctx, &waiter{riderID: riderID, pickup: pickup, asked: asked, done: make(chan answer, 1)})
	} else {
		m, err = s.assignFrom(ctx, newID(), riderID, pickup, cands)
	}
	if err == nil {
		s.demand.served(who)
	}
	return m, err
}

// scarce reports whether the riders around the pickup outnumber the free
// drivers the search found (at most cfg.Candidates). Two signs count:
//
//   - fewer free drivers than riders who asked within the last window;
//   - the latest batch left at least that many riders nearby without a driver.
//
// The second one keeps a shortage from hiding itself. Drivers freed while a
// batch is open pile up until searches come back full, and new riders would
// take them ahead of the riders already waiting.
func (s *Service) scarce(free int, pickup geo.Point, now time.Time) bool {
	left := s.demand.unservedNear(pickup, s.cfg.RadiusKm, now.Add(-2*s.cfg.BatchWindow))
	if left > 0 && left >= free {
		return true
	}
	return free < s.cfg.Candidates && s.demand.moreThan(free, pickup, s.cfg.RadiusKm, now.Add(-s.cfg.BatchWindow))
}

func (s *Service) nearby(ctx context.Context, pickup geo.Point, rejected []string) ([]store.Candidate, error) {
	// search wider by the number of excluded drivers, so they do not use up the k slots
	cands, err := s.store.Nearby(ctx, pickup, s.cfg.RadiusKm, s.cfg.Candidates+len(rejected), s.cfg.DriverMaxAge)
	if err != nil {
		metrics.Matches.WithLabelValues("error").Inc()
		return nil, err
	}
	if len(rejected) > 0 {
		cands = slices.DeleteFunc(cands, func(c store.Candidate) bool { return slices.Contains(rejected, c.DriverID) })
		cands = cands[:min(len(cands), s.cfg.Candidates)]
	}
	return cands, nil
}

// assign gives the ride the best driver free right now. Drivers in rejected
// already turned this ride down and are not asked again.
func (s *Service) assign(ctx context.Context, rideID, riderID string, pickup geo.Point, rejected []string) (*Match, error) {
	cands, err := s.nearby(ctx, pickup, rejected)
	if err != nil {
		return nil, err
	}
	return s.assignFrom(ctx, rideID, riderID, pickup, cands)
}

// assignFrom ranks candidates by ETA and claims the best one still free.
func (s *Service) assignFrom(ctx context.Context, rideID, riderID string, pickup geo.Point, cands []store.Candidate) (*Match, error) {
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
		return s.claimThenEstimate(ctx, rideID, riderID, pickup, cands[0], origins)
	}
	res := s.eta.Estimate(ctx, pickup, origins)

	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return res.Seconds[order[a]] < res.Seconds[order[b]] })

	// Another request may claim our first choice between search and claim;
	// walk down the ranking instead of failing.
	for rank, i := range order {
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
			return nil, claimFailed(err)
		}
		if !ok {
			continue
		}
		log := make([]considered, len(order))
		for r, k := range order {
			outcome := passed
			if r < rank {
				outcome = taken
			} else if r == rank {
				outcome = chosen
			}
			log[r] = consider(cands[k], res.Seconds[k], outcome)
		}
		s.decided(rideID, "", log)
		return s.matched(rideID, cands[i], res.At(i), len(cands)), nil
	}
	metrics.Matches.WithLabelValues("lost_race").Inc()
	return nil, ErrNoDriver
}

// claimThenEstimate takes the only candidate first and asks for its ETA after,
// so only the rider who won the driver spends a model call.
func (s *Service) claimThenEstimate(ctx context.Context, rideID, riderID string, pickup geo.Point, c store.Candidate, origins []eta.Origin) (*Match, error) {
	ride := store.Ride{ID: rideID, DriverID: c.DriverID, RiderID: riderID, CreatedAt: s.now(),
		ETASource: sourcePending, Pickup: pickup}
	ok, err := s.store.Claim(ctx, ride)
	if err != nil {
		return nil, claimFailed(err)
	}
	if !ok {
		metrics.Matches.WithLabelValues("lost_race").Inc()
		return nil, ErrNoDriver
	}
	res := s.eta.Estimate(ctx, pickup, origins)
	s.decided(ride.ID, "", []considered{consider(c, res.Seconds[0], chosen)})
	m := s.matched(ride.ID, c, res.At(0), 1)
	ride.ETASeconds, ride.ETAP90Seconds, ride.ETASource = m.ETASeconds, m.ETAP90Seconds, m.ETASource
	ride.FallbackReason, ride.ModelVersion = m.FallbackReason, m.ModelVersion
	// The driver is already assigned, so a failed write must not fail the ride;
	// it only leaves the ride out of the ETA evaluation.
	if err := s.store.SetPrediction(context.WithoutCancel(ctx), ride); err != nil {
		s.log.Error("prediction_store_failed", "ride_id", ride.ID, "error", err.Error())
	}
	return m, nil
}

// AddTrip estimates the drive from the pickup to the destination and adds it to
// a ride that was just matched. It runs after the match, so riders who retry
// because no driver is free do not spend model calls on their trip.
func (s *Service) AddTrip(ctx context.Context, m *Match, pickup, dropoff geo.Point) {
	// EstimatePairs, because a destination the model does not cover must not
	// count as a failed call and open the circuit breaker.
	e := s.eta.EstimatePairs(ctx, []eta.Pair{{Driver: pickup, Pickup: dropoff}})[0]
	if e.FallbackReason != "" {
		metrics.ETAFallbacks.WithLabelValues(e.FallbackReason).Inc()
	}
	m.Trip = &Trip{Dropoff: dropoff, ETASeconds: e.Seconds, ETAP90Seconds: e.P90Seconds, ETASource: e.Source}
	// The driver is already on the way, so a failed write must not fail the ride.
	if err := s.store.SetTrip(context.WithoutCancel(ctx), m.RideID, store.Trip(*m.Trip)); err != nil {
		s.log.Error("trip_store_failed", "ride_id", m.RideID, "error", err.Error())
	}
}

// matched records a successful assignment and builds the response.
func (s *Service) matched(rideID string, c store.Candidate, e eta.PairETA, considered int) *Match {
	m := &Match{
		RideID:         rideID,
		DriverID:       c.DriverID,
		ETASeconds:     e.Seconds,
		ETAP90Seconds:  e.P90Seconds,
		DistanceKm:     c.DistanceKm,
		ETASource:      e.Source,
		FallbackReason: e.FallbackReason,
		ModelVersion:   e.ModelVersion,
		Considered:     considered,
	}
	metrics.Matches.WithLabelValues("matched_" + e.Source).Inc()
	// Prediction log: joined with eta_outcome on ride_id for offline evaluation.
	s.log.Info("eta_prediction", "ride_id", rideID, "driver_id", m.DriverID,
		"eta_s", m.ETASeconds, "eta_p90_s", m.ETAP90Seconds, "eta_source", m.ETASource, "model_version", m.ModelVersion,
		"distance_km", m.DistanceKm, "candidates", considered)
	return m
}

// claimFailed counts err unless the ride simply stopped needing a driver.
func claimFailed(err error) error {
	if !errors.Is(err, store.ErrRideState) {
		metrics.Matches.WithLabelValues("error").Inc()
	}
	return err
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

// rematchTimeout bounds the search for a replacement driver.
const rematchTimeout = 3 * time.Second

// Cancel ends a ride before the trip starts and frees its driver.
func (s *Service) Cancel(ctx context.Context, rideID string) error {
	was, err := s.store.Cancel(ctx, rideID)
	if err != nil {
		return err
	}
	if was != store.StatusCancelled {
		metrics.RidesCancelled.WithLabelValues(was).Inc()
		s.log.Info("ride_cancelled", "ride_id", rideID, "was", was)
	}
	return nil
}

// Reject lets the assigned driver turn a ride down and looks for the next best
// driver under the same ride id. The rider sees the result through Ride. A
// retried call resumes a search that an earlier one did not finish.
func (s *Service) Reject(ctx context.Context, rideID, driverID string) error {
	// The rider still needs a driver if the rejecting driver hangs up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rematchTimeout)
	defer cancel()
	ride, rejected, first, err := s.store.Reject(ctx, rideID, driverID)
	if err != nil {
		return err
	}
	if first {
		metrics.RidesRejected.Inc()
		s.log.Info("ride_rejected", "ride_id", rideID, "driver_id", driverID, "rejections", len(rejected))
	}
	if ride.Status != store.StatusSearching {
		return nil
	}
	_, err = s.assign(ctx, rideID, ride.RiderID, ride.Pickup, rejected)
	switch {
	case errors.Is(err, ErrNoDriver):
		return s.store.MarkNoDriver(ctx, rideID)
	case errors.Is(err, store.ErrRideState):
		return nil // cancelled, or assigned by a concurrent retry
	}
	return err
}

// RideView is what a rider or driver app may poll.
type RideView struct {
	RideID        string  `json:"ride_id"`
	Status        string  `json:"status"`
	DriverID      string  `json:"driver_id,omitempty"`
	ETASeconds    float64 `json:"eta_seconds,omitempty"`
	ETAP90Seconds float64 `json:"eta_p90_seconds,omitempty"`
	ETASource     string  `json:"eta_source,omitempty"`
	Trip          *Trip   `json:"trip,omitempty"`
}

// Ride returns the current state of a ride. Driver and ETA are left out when no
// driver is on it.
func (s *Service) Ride(ctx context.Context, rideID string) (*RideView, error) {
	r, err := s.store.GetRide(ctx, rideID)
	if err != nil {
		return nil, err
	}
	v := &RideView{RideID: rideID, Status: r.Status}
	if r.Trip != nil {
		t := Trip(*r.Trip)
		v.Trip = &t
	}
	switch r.Status {
	case store.StatusAssigned, store.StatusArrived, store.StatusCompleted:
		v.DriverID, v.ETASeconds, v.ETAP90Seconds, v.ETASource = r.DriverID, r.ETASeconds, r.ETAP90Seconds, r.ETASource
	}
	return v, nil
}
