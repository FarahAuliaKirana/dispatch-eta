// Package metrics declares the Prometheus series the matching service exports.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	HTTPDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "matching_http_request_duration_seconds",
		Help:    "HTTP request latency by route and status.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1},
	}, []string{"route", "status"})

	ETACallDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "matching_eta_call_duration_seconds",
		Help:    "Latency of calls to the ETA service, by outcome.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .15, .25, .5},
	}, []string{"outcome"})

	ETAFallbacks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "matching_eta_fallback_total",
		Help: "Matches that used the haversine heuristic instead of the model, by reason.",
	}, []string{"reason"})

	Matches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "matching_matches_total",
		Help: "Assignment attempts by result: ride requests plus rematches after a rejection.",
	}, []string{"result"})

	Candidates = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "matching_candidates",
		Help:    "Fresh available drivers found per ride request.",
		Buckets: []float64{0, 1, 2, 4, 6, 8, 12, 16},
	})

	LocationUpdates = promauto.NewCounter(prometheus.CounterOpts{
		Name: "matching_location_updates_total",
		Help: "Driver location pings ingested.",
	})

	// Online evaluation: filled when a driver reports arrival at the pickup.
	ETAAbsError = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "matching_eta_abs_error_seconds",
		Help:    "|actual - predicted| pickup time, by ETA source.",
		Buckets: []float64{10, 30, 60, 90, 120, 180, 240, 300, 450, 600, 900},
	}, []string{"source"})

	ETASignedError = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "matching_eta_signed_error_seconds",
		Help:    "actual - predicted pickup time (positive = driver later than promised), by ETA source.",
		Buckets: []float64{-600, -300, -180, -120, -60, -30, 0, 30, 60, 120, 180, 300, 600},
	}, []string{"source"})

	ETAP90Covered = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "matching_eta_p90_covered_total",
		Help: "Arrivals by whether the driver arrived within the promised p90.",
	}, []string{"covered"})

	BusyAvailableIgnored = promauto.NewCounter(prometheus.CounterOpts{
		Name: "matching_busy_available_ignored_total",
		Help: "Pings that said available while the driver was still on a ride (not re-offered).",
	})

	IdempotentReplays = promauto.NewCounter(prometheus.CounterOpts{
		Name: "matching_idempotent_replays_total",
		Help: "Ride requests answered from a stored response because the Idempotency-Key was seen before.",
	})

	RidesCancelled = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "matching_rides_cancelled_total",
		Help: "Cancelled rides, by the state they were in.",
	}, []string{"was"})

	RidesRejected = promauto.NewCounter(prometheus.CounterOpts{
		Name: "matching_rides_rejected_total",
		Help: "Assignments turned down by the driver.",
	})

	BatchRiders = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "matching_batch_riders",
		Help:    "Riders per batch. Batches only form while drivers are scarce.",
		Buckets: []float64{1, 2, 5, 10, 20, 50, 100, 200, 500},
	})

	BatchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "matching_batch_duration_seconds",
		Help:    "Time to resolve a batch once it closed: search, ETAs, assignment, claims.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
	})

	BreakerOpen = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "matching_eta_circuit_open",
		Help: "1 while the ETA circuit breaker is open.",
	})
)
