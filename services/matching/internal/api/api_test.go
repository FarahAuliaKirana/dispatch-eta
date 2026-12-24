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

func (f *fakeLocations) UpsertLocation(_ context.Context, _ string, p geo.Point, available bool) (bool, error) {
	f.got = append(f.got, p)
	f.available = append(f.available, available)
	return false, f.err
}

// fakeIdem mimics the Redis idempotency store in memory.
type fakeIdem struct{ m map[string][]byte }

func newIdem() *fakeIdem { return &fakeIdem{m: map[string][]byte{}} }

func (f *fakeIdem) BeginIdempotent(_ context.Context, scope, key string) ([]byte, error) {
	v, ok := f.m[scope+key]
	switch {
	case !ok:
		f.m[scope+key] = nil
		return nil, nil
	case v == nil:
		return nil, store.ErrInProgress
	default:
		return v, nil
	}
}
func (f *fakeIdem) FinishIdempotent(_ context.Context, scope, key string, b []byte) error {
	f.m[scope+key] = b
	return nil
}
func (f *fakeIdem) AbortIdempotent(_ context.Context, scope, key string) error {
	delete(f.m, scope+key)
	return nil
}
func (f *fakeLocations) Ping(context.Context) error { return f.err }

type fakeMatcher struct {
	m   *matching.Match
	err error
}

func (f fakeMatcher) Request(context.Context, string, geo.Point) (*matching.Match, error) {
	return f.m, f.err
}

func (f fakeMatcher) AddTrip(_ context.Context, m *matching.Match, _, dropoff geo.Point) {
	m.Trip = &matching.Trip{Dropoff: dropoff, ETASeconds: 600, ETASource: "model"}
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

func rideErr(id string, err error) error {
	switch id {
	case "missing":
		return store.ErrRideNotFound
	case "done":
		return store.ErrRideState
	}
	return err
}

func (f fakeMatcher) Cancel(_ context.Context, id string) error { return rideErr(id, f.err) }

func (f fakeMatcher) Reject(_ context.Context, id, _ string) error { return rideErr(id, f.err) }

func (f fakeMatcher) Ride(_ context.Context, id string) (*matching.RideView, error) {
	return &matching.RideView{RideID: id, Status: store.StatusAssigned}, rideErr(id, f.err)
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
	h := New(loc, fakeMatcher{}, newIdem(), quiet).Handler()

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
	h := New(&fakeLocations{err: errors.New("down")}, fakeMatcher{}, newIdem(), quiet).Handler()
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
			h := New(&fakeLocations{}, tc.matcher, newIdem(), quiet).Handler()
			rec := do(t, h, "POST", "/v1/rides", tc.body)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.contain) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestMetricsEndpoint(t *testing.T) {
	h := New(&fakeLocations{}, fakeMatcher{}, newIdem(), quiet).Handler()
	do(t, h, "GET", "/healthz", "")
	rec := do(t, h, "GET", "/metrics", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "matching_http_request_duration_seconds") {
		t.Fatalf("metrics missing: %d", rec.Code)
	}
}

func TestRideLifecycleEndpoints(t *testing.T) {
	h := New(&fakeLocations{}, fakeMatcher{}, newIdem(), quiet).Handler()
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

type countingMatcher struct {
	fakeMatcher
	calls *int
}

func (c countingMatcher) Request(ctx context.Context, r string, p geo.Point) (*matching.Match, error) {
	*c.calls++
	return c.fakeMatcher.Request(ctx, r, p)
}

func TestIdempotentRideRequest(t *testing.T) {
	calls := 0
	idem := newIdem()
	m := countingMatcher{fakeMatcher{m: &matching.Match{RideID: "r1", DriverID: "d1"}}, &calls}
	h := New(&fakeLocations{}, m, idem, quiet).Handler()
	body := `{"rider_id":"u1","pickup":{"lat":40.75,"lon":-73.98}}`
	post := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/rides", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", "abc")
		h.ServeHTTP(rec, req)
		return rec
	}
	first, second := post(), post()
	if first.Code != 201 || second.Code != 201 || calls != 1 {
		t.Fatalf("retry must replay, not rematch: codes %d %d, matcher calls %d", first.Code, second.Code, calls)
	}
	if first.Body.String() != second.Body.String() || second.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay differs: %q vs %q", first.Body, second.Body)
	}

	idem.m["u1"+"busy"] = nil // another request with this key is still running
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/rides", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "busy")
	h.ServeHTTP(rec, req)
	if rec.Code != 409 {
		t.Fatalf("in-progress key: want 409, got %d", rec.Code)
	}
}

func TestNoDriverDoesNotBurnIdempotencyKey(t *testing.T) {
	idem := newIdem()
	h := New(&fakeLocations{}, fakeMatcher{err: matching.ErrNoDriver}, idem, quiet).Handler()
	req := httptest.NewRequest("POST", "/v1/rides", strings.NewReader(`{"rider_id":"u1","pickup":{"lat":40.75,"lon":-73.98}}`))
	req.Header.Set("Idempotency-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if _, kept := idem.m["u1k"]; rec.Code != 404 || kept {
		t.Fatalf("a retry after no_driver must run again: code %d kept=%v", rec.Code, kept)
	}
}

func TestCancelRejectAndRideStatusCodes(t *testing.T) {
	h := New(&fakeLocations{}, fakeMatcher{}, newIdem(), quiet).Handler()
	down := New(&fakeLocations{}, fakeMatcher{err: errors.New("redis down")}, newIdem(), quiet).Handler()
	driver := `{"driver_id":"d1"}`
	for _, c := range []struct {
		h                  http.Handler
		method, path, body string
		want               int
	}{
		{h, "GET", "/v1/rides/r1", "", 200},
		{h, "GET", "/v1/rides/missing", "", 404},
		{h, "POST", "/v1/rides/r1/cancel", "", 204},
		{h, "POST", "/v1/rides/missing/cancel", "", 404},
		{h, "POST", "/v1/rides/done/cancel", "", 409},
		{down, "POST", "/v1/rides/r1/cancel", "", 503},
		{h, "POST", "/v1/rides/r1/reject", driver, 204},
		{h, "POST", "/v1/rides/r1/reject", `{}`, 400},
		{h, "POST", "/v1/rides/missing/reject", driver, 404},
		{h, "POST", "/v1/rides/done/reject", driver, 409},
		{down, "POST", "/v1/rides/r1/reject", driver, 503},
	} {
		if rec := do(t, c.h, c.method, c.path, c.body); rec.Code != c.want {
			t.Errorf("%s %s %s: got %d want %d", c.method, c.path, c.body, rec.Code, c.want)
		}
	}
}

func TestRideWithDestination(t *testing.T) {
	for _, tc := range []struct {
		name, dropoff string
		code          int
		trip          bool
	}{
		{"no destination", ``, 201, false},
		{"destination", `,"dropoff":{"lat":40.7506,"lon":-73.9925}`, 201, true},
		{"destination out of range", `,"dropoff":{"lat":140,"lon":-73.9925}`, 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := New(&fakeLocations{}, fakeMatcher{m: &matching.Match{RideID: "r1", DriverID: "d1"}}, newIdem(), quiet).Handler()
			rec := do(t, h, "POST", "/v1/rides", `{"rider_id":"u1","pickup":{"lat":40.758,"lon":-73.9855}`+tc.dropoff+`}`)
			if got := strings.Contains(rec.Body.String(), `"trip"`); rec.Code != tc.code || got != tc.trip {
				t.Fatalf("code %d want %d, trip %v want %v (%s)", rec.Code, tc.code, got, tc.trip, rec.Body)
			}
		})
	}
}
