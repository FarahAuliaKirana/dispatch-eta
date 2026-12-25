package matching

import "dispatch-eta/matching/internal/store"

// What happened to a candidate when a ride was assigned.
const (
	chosen    = "chosen"
	taken     = "taken"      // tried first, but another request had claimed the driver
	otherRide = "other_ride" // given to another rider of the same batch
	passed    = "passed"     // left without this ride although it was a candidate
)

// considered is one candidate of a decision, as it goes into the log.
type considered struct {
	DriverID   string  `json:"driver_id"`
	ETASeconds float64 `json:"eta_s"`
	DistanceKm float64 `json:"distance_km"`
	Outcome    string  `json:"outcome"`
}

func consider(c store.Candidate, etaSeconds float64, outcome string) considered {
	return considered{DriverID: c.DriverID, ETASeconds: etaSeconds, DistanceKm: c.DistanceKm, Outcome: outcome}
}

// decided writes down why a driver got a ride, so that somebody else can check
// it with tools/audit_log.py. The rule to check: the chosen driver's ETA is
// never higher than that of a candidate who was passed over. batchID is empty
// for a ride that was matched at once.
func (s *Service) decided(rideID, batchID string, candidates []considered) {
	s.log.Info("dispatch_decision", "ride_id", rideID, "batch_id", batchID, "considered", candidates)
}
