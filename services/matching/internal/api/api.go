// Package api exposes the matching service over HTTP.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/matching"
	"dispatch-eta/matching/internal/metrics"
	"dispatch-eta/matching/internal/store"
)

// LocationStore ingests driver pings.
type LocationStore interface {
	UpsertLocation(ctx context.Context, driverID string, p geo.Point, available bool) error
	Ping(ctx context.Context) error
}

// Matcher assigns rides and tracks them until the driver is free again.
type Matcher interface {
	Request(ctx context.Context, riderID string, pickup geo.Point) (*matching.Match, error)
	Arrived(ctx context.Context, rideID string) (*matching.Outcome, error)
	Complete(ctx context.Context, rideID string, dropoff geo.Point) error
}

type Server struct {
	locations LocationStore
	matcher   Matcher
	log       *slog.Logger
}

func New(locations LocationStore, matcher Matcher, log *slog.Logger) *Server {
	return &Server{locations: locations, matcher: matcher, log: log}
}

// Handler wires the routes. Each route is wrapped to record latency under its pattern.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	route := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, instrument(pattern, h))
	}
	route("POST /v1/drivers/{id}/location", s.postLocation)
	route("POST /v1/rides", s.postRide)
	route("POST /v1/rides/{id}/arrived", s.postArrived)
	route("POST /v1/rides/{id}/complete", s.postComplete)
	route("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	route("GET /readyz", s.readyz)
	mux.Handle("GET /metrics", promhttp.Handler())
	return mux
}

type locationBody struct {
	Lat       *float64 `json:"lat"`
	Lon       *float64 `json:"lon"`
	Available *bool    `json:"available"`
}

func (s *Server) postLocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" || len(id) > 64 {
		writeErr(w, http.StatusBadRequest, "invalid driver id")
		return
	}
	var b locationBody
	if err := decode(r, &b); err != nil || b.Lat == nil || b.Lon == nil {
		writeErr(w, http.StatusBadRequest, "body must be {lat, lon, available?}")
		return
	}
	p := geo.Point{Lat: *b.Lat, Lon: *b.Lon}
	if !p.Valid() {
		writeErr(w, http.StatusBadRequest, "lat/lon out of range")
		return
	}
	available := b.Available == nil || *b.Available
	if err := s.locations.UpsertLocation(r.Context(), id, p, available); err != nil {
		s.log.Error("location_upsert_failed", "driver_id", id, "error", err.Error())
		writeErr(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	metrics.LocationUpdates.Inc()
	w.WriteHeader(http.StatusNoContent)
}

type rideBody struct {
	RiderID string     `json:"rider_id"`
	Pickup  *geo.Point `json:"pickup"`
}

func (s *Server) postRide(w http.ResponseWriter, r *http.Request) {
	var b rideBody
	if err := decode(r, &b); err != nil || b.Pickup == nil || !b.Pickup.Valid() {
		writeErr(w, http.StatusBadRequest, "body must be {rider_id, pickup: {lat, lon}}")
		return
	}
	m, err := s.matcher.Request(r.Context(), b.RiderID, *b.Pickup)
	switch {
	case errors.Is(err, matching.ErrNoDriver):
		writeErr(w, http.StatusNotFound, "no_driver_available")
	case err != nil:
		s.log.Error("match_failed", "rider_id", b.RiderID, "error", err.Error())
		writeErr(w, http.StatusServiceUnavailable, "matching unavailable")
	default:
		s.log.Info("ride_matched", "ride_id", m.RideID, "rider_id", b.RiderID, "driver_id", m.DriverID,
			"eta_s", m.ETASeconds, "eta_source", m.ETASource)
		writeJSON(w, http.StatusCreated, m)
	}
}

func (s *Server) postArrived(w http.ResponseWriter, r *http.Request) {
	o, err := s.matcher.Arrived(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrRideNotFound):
		writeErr(w, http.StatusNotFound, "ride_not_found")
	case err != nil:
		s.log.Error("arrived_failed", "ride_id", r.PathValue("id"), "error", err.Error())
		writeErr(w, http.StatusServiceUnavailable, "store unavailable")
	default:
		writeJSON(w, http.StatusOK, o)
	}
}

func (s *Server) postComplete(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Lat *float64 `json:"lat"`
		Lon *float64 `json:"lon"`
	}
	if err := decode(r, &b); err != nil || b.Lat == nil || b.Lon == nil || !(geo.Point{Lat: *b.Lat, Lon: *b.Lon}).Valid() {
		writeErr(w, http.StatusBadRequest, "body must be the drop-off {lat, lon}")
		return
	}
	p := geo.Point{Lat: *b.Lat, Lon: *b.Lon}
	err := s.matcher.Complete(r.Context(), r.PathValue("id"), p)
	switch {
	case errors.Is(err, store.ErrRideNotFound):
		writeErr(w, http.StatusNotFound, "ride_not_found")
	case err != nil:
		s.log.Error("complete_failed", "ride_id", r.PathValue("id"), "error", err.Error())
		writeErr(w, http.StatusServiceUnavailable, "store unavailable")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()
	if err := s.locations.Ping(ctx); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "redis unreachable")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

func instrument(route string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		h(rec, r)
		metrics.HTTPDuration.WithLabelValues(route, strconv.Itoa(rec.code)).Observe(time.Since(start).Seconds())
	})
}
