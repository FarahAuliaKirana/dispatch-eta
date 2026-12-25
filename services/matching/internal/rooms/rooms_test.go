package rooms

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dispatch-eta/matching/internal/geo"
)

type fakeDrivers map[string]bool

func (f fakeDrivers) UpsertLocation(_ context.Context, id string, _ geo.Point, available bool) (bool, error) {
	f[id] = available
	return false, nil
}

func do(h http.Handler, method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	b, _ := io.ReadAll(w.Result().Body)
	return w.Code, string(b)
}

func named(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, name+" "+r.URL.Path) })
}

func TestEachRoomHasItsOwnAPI(t *testing.T) {
	rs := New(5, named("shared"), func(id string) Room { return Room{Handler: named(id), Close: func() {}} })
	for path, want := range map[string]string{
		"/v1/rides":                      "shared /v1/rides",
		"/v1/rooms/aaaaaaaa/rides":       "aaaaaaaa /v1/rides",
		"/v1/rooms/bbbbbbbb/rides/x/end": "bbbbbbbb /v1/rides/x/end",
	} {
		if code, got := do(rs, "POST", path, ""); code != 200 || got != want {
			t.Errorf("%s: %d %q, want %q", path, code, got, want)
		}
	}
	for _, bad := range []string{"short", "UPPERCASE", "a:b:c:d:e:f", strings.Repeat("a", 33)} {
		if code, _ := do(rs, "POST", "/v1/rooms/"+bad+"/rides", ""); code != 400 {
			t.Errorf("room %q: %d, want 400", bad, code)
		}
	}
}

func TestOnlyAnIdleRoomMakesWay(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var closed []string
	rs := New(2, nil, func(id string) Room { return Room{Handler: named(id), Close: func() { closed = append(closed, id) }} })
	rs.now = func() time.Time { return now }
	enter := func(id string) int { code, _ := do(rs, "GET", "/v1/rooms/"+id+"/x", ""); return code }

	enter("aaaaaaaa")
	enter("bbbbbbbb")
	if code := enter("cccccccc"); code != 429 || len(closed) != 0 {
		t.Fatalf("a full demo let somebody in: %d, closed %v", code, closed)
	}
	now = now.Add(IdleAfter)
	enter("aaaaaaaa") // still there
	if code := enter("cccccccc"); code != 200 || len(closed) != 1 || closed[0] != "bbbbbbbb" {
		t.Fatalf("the idle room should have made way: %d, closed %v", code, closed)
	}
}

func TestManyCabsInOneRequest(t *testing.T) {
	got := fakeDrivers{}
	rs := New(1, nil, func(string) Room { return Room{Handler: named("x"), Drivers: got, Close: func() {}} })
	code, _ := do(rs, "POST", "/v1/rooms/aaaaaaaa/drivers",
		`[{"id":"a","at":{"lat":40.7,"lon":-74},"available":true},{"id":"b","at":{"lat":40.7,"lon":-74},"available":false}]`)
	if code != 204 || !got["a"] || got["b"] || len(got) != 2 {
		t.Fatalf("%d %v", code, got)
	}
	for _, bad := range []string{`{}`, `[{"id":"","at":{"lat":1,"lon":1}}]`, `[{"id":"c","at":{"lat":100,"lon":1}}]`} {
		if code, _ := do(rs, "POST", "/v1/rooms/aaaaaaaa/drivers", bad); code != 400 || len(got) != 2 {
			t.Errorf("%s: %d %v", bad, code, got)
		}
	}
}
