package matching

import (
	"sync"
	"time"

	"dispatch-eta/matching/internal/geo"
)

// forgetAfter is how long after the last request a rider counts as gone. It has
// to be longer than a client waits between retries.
const forgetAfter = 30 * time.Second

// demand remembers who asked for a ride recently. It answers how many riders
// compete for the drivers in an area, and how long a retrying rider has waited.
type demand struct {
	mu     sync.Mutex
	riders map[string]ask
	swept  time.Time

	// pickups the latest batch had no driver for
	unserved   []geo.Point
	unservedAt time.Time
}

type ask struct {
	first, last time.Time
	pickup      geo.Point
	served      bool
}

func newDemand() *demand { return &demand{riders: map[string]ask{}} }

// record notes a request and returns when this rider first asked.
func (d *demand) record(riderID string, pickup geo.Point, now time.Time) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if now.Sub(d.swept) > forgetAfter {
		for id, a := range d.riders {
			if now.Sub(a.last) > forgetAfter {
				delete(d.riders, id)
			}
		}
		d.swept = now
	}
	a, ok := d.riders[riderID]
	if !ok || a.served || now.Sub(a.last) > forgetAfter {
		a = ask{first: now}
	}
	a.last, a.pickup = now, pickup
	d.riders[riderID] = a
	return a.first
}

// served ends a rider's wait. The rider still counts as recent demand.
func (d *demand) served(riderID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if a, ok := d.riders[riderID]; ok {
		a.served = true
		d.riders[riderID] = a
	}
}

// batchLeft replaces the riders the previous batch could not serve.
func (d *demand) batchLeft(pickups []geo.Point, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unserved, d.unservedAt = pickups, now
}

// unservedNear counts riders within radiusKm of p that the latest batch, if it
// closed after since, left without a driver.
func (d *demand) unservedNear(p geo.Point, radiusKm float64, since time.Time) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unservedAt.Before(since) {
		return 0
	}
	n := 0
	for _, u := range d.unserved {
		if geo.HaversineKm(u, p) <= radiusKm {
			n++
		}
	}
	return n
}

// moreThan reports whether over n riders asked within radiusKm of p since then.
func (d *demand) moreThan(n int, p geo.Point, radiusKm float64, since time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.riders {
		if a.last.Before(since) || geo.HaversineKm(a.pickup, p) > radiusKm {
			continue
		}
		if n--; n < 0 {
			return true
		}
	}
	return false
}
