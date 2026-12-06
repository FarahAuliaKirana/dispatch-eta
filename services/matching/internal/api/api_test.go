package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/matching"
	"dispatch-eta/matching/internal/store"
)

type fakeLocations struct {
	got       []geo.Point
	available []bool
	err       error
}

func (f *fakeLocations) UpsertLocation(_ context.Context, _ string, p geo.Point, available bool) error {
	f.got = append(f.got, p)
	f.available = append(f.available, available)
	return f.err
}
func (f *fakeLocations) Ping(context.Context) error { return f.err }

type fakeMatcher struct {
	m   *matching.Match
	err error
}

func (f fakeMatcher) Request(context.Context, string, geo.Point) (*matching.Match, error) {
	return f.m, f.err
}

func (f fakeMatcher) Arrived(_ context.Context, id string) (*matching.Outcome, error) {
	if id == "missing" {
		return nil, store.ErrRideNotFound
	}
	return &matching.Outcome{RideID: id, PredictedS: 200, ActualS: 230, ErrorS: 30}, f.err
}

func (f fakeMatcher) Complete(_ context.Context, id string, _ geo.Point) error {
	if id == "missing" {
		return store.ErrRideNotFound
	}
	return f.err
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestLocationIngest(t *testing.T) {
	loc := &fakeLocations{}
	h := New(loc, fakeMatcher{}, quiet).Handler()

	tests := []struct {
		name, body string
		code       int
	}{
		{"valid default available", `{"lat":40.75,"lon":-73.98}`, 204},
		{"valid unavailable", `{"lat":40.75,"lon":-73.98,"available":false}`, 204},
		{"missing lon", `{"lat":40.75}`, 400},
		{"out of range", `{"lat":140,"lon":-73.98}`, 400},
		{"unknown field", `{"lat":40.75,"lon":-73.98,"speed":3}`, 400},
		{"not json", `hello`, 400},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if rec := do(t, h, "POST", "/v1/drivers/d1/location", tc.body); rec.Code != tc.code {
				t.Fatalf("code %d want %d (%s)", rec.Code, tc.code, rec.Body)
			}
		})
	}
	if len(loc.available) != 2 || !loc.available[0] || loc.available[1] {
		t.Fatalf("availability flags not passed through: %v", loc.available)
	}
}

func TestLocationStoreDown(t *testing.T) {
	h := New(&fakeLocations{err: errors.New("down")}, fakeMatcher{}, quiet).Handler()
	if rec := do(t, h, "POST", "/v1/drivers/d1/location", `{"lat":40.75,"lon":-73.98}`); rec.Code != 503 {
		t.Fatalf("want 503, got %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/readyz", ""); rec.Code != 503 {
		t.Fatalf("readyz should fail when redis is down, got %d", rec.Code)
	}
}

func TestRideRequest(t *testing.T) {
	match := &matching.Match{RideID: "r1", DriverID: "d1", ETASeconds: 200, ETASource: "model"}
	tests := []struct {
		name    string
		matcher fakeMatcher
		body    string
		code    int
		contain string
	}{
		{"matched", fakeMatcher{m: match}, `{"rider_id":"u1","pickup":{"lat":40.75,"lon":-73.98}}`, 201, `"driver_id":"d1"`},
		{"no driver", fakeMatcher{err: matching.ErrNoDriver}, `{"rider_id":"u1","pickup":{"lat":40.75,"lon":-73.98}}`, 404, "no_driver_available"},
		{"backend error", fakeMatcher{err: errors.New("x")}, `{"rider_id":"u1","pickup":{"lat":40.75,"lon":-73.98}}`, 503, "matching unavailable"},
		{"missing pickup", fakeMatcher{m: match}, `{"rider_id":"u1"}`, 400, "pickup"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := New(&fakeLocations{}, tc.matcher, quiet).Handler()
			rec := do(t, h, "POST", "/v1/rides", tc.body)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.contain) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestMetricsEndpoint(t *testing.T) {
	h := New(&fakeLocations{}, fakeMatcher{}, quiet).Handler()
	do(t, h, "GET", "/healthz", "")
	rec := do(t, h, "GET", "/metrics", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "matching_http_request_duration_seconds") {
		t.Fatalf("metrics missing: %d", rec.Code)
	}
}

func TestRideLifecycleEndpoints(t *testing.T) {
	h := New(&fakeLocations{}, fakeMatcher{}, quiet).Handler()
	tests := []struct {
		name, path, body string
		code             int
	}{
		{"arrived", "/v1/rides/r1/arrived", "", 200},
		{"arrived unknown ride", "/v1/rides/missing/arrived", "", 404},
		{"complete", "/v1/rides/r1/complete", `{"lat":40.7,"lon":-73.9}`, 204},
		{"complete unknown ride", "/v1/rides/missing/complete", `{"lat":40.7,"lon":-73.9}`, 404},
		{"complete without drop-off", "/v1/rides/r1/complete", `{}`, 400},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if rec := do(t, h, "POST", tc.path, tc.body); rec.Code != tc.code {
				t.Fatalf("got %d want %d: %s", rec.Code, tc.code, rec.Body)
			}
		})
	}
}
