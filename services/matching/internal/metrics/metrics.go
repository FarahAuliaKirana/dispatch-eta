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
		Help: "Ride requests by result.",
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

	BreakerOpen = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "matching_eta_circuit_open",
		Help: "1 while the ETA circuit breaker is open.",
	})
)
