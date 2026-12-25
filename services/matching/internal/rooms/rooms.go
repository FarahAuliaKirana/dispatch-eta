// Package rooms gives every visitor of the map demo a city of their own: separate
// drivers, rides and batches behind /v1/rooms/{room}/. Without it, visitors would
// be sent each other's simulated cabs.
package rooms

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"dispatch-eta/matching/internal/geo"
)

// IdleAfter is how long a room must be unused before a new visitor may take its
// place. An open page reports its cabs every few seconds.
const IdleAfter = 30 * time.Second

const (
	prefix     = "/v1/rooms/"
	maxDrivers = 200 // per request and enough for one page
)

var validID = regexp.MustCompile(`^[a-z0-9]{8,32}$`)

// Drivers takes location pings.
type Drivers interface {
	UpsertLocation(ctx context.Context, driverID string, p geo.Point, available bool) (ignoredBusy bool, err error)
}

// Room is one visitor's city. Handler serves the normal API.
type Room struct {
	Handler http.Handler
	Drivers Drivers
	Close   func()
}

type entry struct {
	Room
	used time.Time
}

// Rooms routes requests to rooms and everything else to the shared API.
type Rooms struct {
	max    int
	shared http.Handler
	open   func(id string) Room
	now    func() time.Time

	mu    sync.Mutex
	rooms map[string]*entry
}

func New(max int, shared http.Handler, open func(id string) Room) *Rooms {
	return &Rooms{max: max, shared: shared, open: open, now: time.Now, rooms: map[string]*entry{}}
}

func (rs *Rooms) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		rs.shared.ServeHTTP(w, r)
		return
	}
	id, path, _ := strings.Cut(rest, "/")
	if !validID.MatchString(id) {
		fail(w, http.StatusBadRequest, "invalid room")
		return
	}
	room, ok := rs.enter(id)
	if !ok {
		fail(w, http.StatusTooManyRequests, "demo_full")
		return
	}
	if path == "drivers" && r.Method == http.MethodPost {
		postDrivers(w, r, room.Drivers)
		return
	}
	in := r.Clone(r.Context())
	in.URL.Path, in.URL.RawPath = "/v1/"+path, ""
	room.Handler.ServeHTTP(w, in)
}

// enter returns the room, opening it if needed. When all are in use, the one
// unused for the longest time makes way, but only if it is idle.
func (rs *Rooms) enter(id string) (Room, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	now := rs.now()
	if e := rs.rooms[id]; e != nil {
		e.used = now
		return e.Room, true
	}
	if len(rs.rooms) >= rs.max {
		oldest := ""
		for k, e := range rs.rooms {
			if oldest == "" || e.used.Before(rs.rooms[oldest].used) {
				oldest = k
			}
		}
		if now.Sub(rs.rooms[oldest].used) < IdleAfter {
			return Room{}, false
		}
		rs.rooms[oldest].Close()
		delete(rs.rooms, oldest)
	}
	e := &entry{Room: rs.open(id), used: now}
	rs.rooms[id] = e
	return e.Room, true
}

// postDrivers takes the pings of all cabs of a page in one request. Real drivers
// each report for themselves; a page that simulates 70 of them would otherwise
// send 28 requests a second.
func postDrivers(w http.ResponseWriter, r *http.Request, drivers Drivers) {
	var body []struct {
		ID        string    `json:"id"`
		At        geo.Point `json:"at"`
		Available bool      `json:"available"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || len(body) > maxDrivers {
		fail(w, http.StatusBadRequest, "body must be [{id, at: {lat, lon}, available}], at most 200")
		return
	}
	for _, d := range body {
		if d.ID == "" || len(d.ID) > 64 || !d.At.Valid() {
			fail(w, http.StatusBadRequest, "invalid driver")
			return
		}
	}
	for _, d := range body {
		if _, err := drivers.UpsertLocation(r.Context(), d.ID, d.At, d.Available); err != nil {
			fail(w, http.StatusServiceUnavailable, "store unavailable")
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
