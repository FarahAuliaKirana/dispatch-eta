// Package store keeps driver positions in Redis.
//
// Keys:
//
//	drivers:available  GEO set of drivers that can take a ride (member = driver id)
//	drivers:seen       ZSET driver id -> unix seconds of the last location ping
//	driver:{id}:ride   ride id while the driver is on a ride (see rides.go)
//	ride:{id}          HASH ride state, prediction and outcome (see rides.go)
//	ride:{id}:rejected SET of drivers who turned the ride down
//
// A driver is matchable only if it is in drivers:available and its last ping is
// recent; a phone that drops off the network stops being offered after MaxAge.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"dispatch-eta/matching/internal/geo"
)

const (
	keyAvailable = "drivers:available"
	keySeen      = "drivers:seen"
)

// Candidate is a nearby available driver.
type Candidate struct {
	DriverID   string
	Location   geo.Point
	DistanceKm float64
}

// Redis implements the matcher's driver store.
type Redis struct {
	rdb    *redis.Client
	prefix string // before every key; empty except in a room
	now    func() time.Time
}

func NewRedis(rdb *redis.Client) *Redis {
	return &Redis{rdb: rdb, now: time.Now}
}

// Room returns a store that shares nothing with other rooms but the server.
func (r *Redis) Room(id string) *Redis {
	return &Redis{rdb: r.rdb, prefix: "room:" + id + ":", now: r.now}
}

// Clear forgets the drivers. Rides and idempotency keys expire by themselves.
func (r *Redis) Clear(ctx context.Context) error {
	return r.rdb.Del(ctx, r.prefix+keyAvailable, r.prefix+keySeen).Err()
}

func (r *Redis) Ping(ctx context.Context) error { return r.rdb.Ping(ctx).Err() }

// upsertScript applies a ping atomically. available=1 re-adds the driver to
// the geo set unless it is on a ride: a driver app that keeps sending
// "available" during a trip must not be offered to a second rider.
var upsertScript = redis.NewScript(`
local result = 1
if ARGV[5] == '1' then
  if redis.call('EXISTS', KEYS[3]) == 0 then
    redis.call('GEOADD', KEYS[1], ARGV[2], ARGV[3], ARGV[1])
  else
    result = 2
  end
else
  redis.call('ZREM', KEYS[1], ARGV[1])
end
redis.call('ZADD', KEYS[2], ARGV[4], ARGV[1])
return result`)

// UpsertLocation records a ping. Unavailable drivers are removed from the geo
// set. ignoredBusy is true when the driver claimed to be available while still
// on a ride; the position is refreshed but the driver is not offered.
func (r *Redis) UpsertLocation(ctx context.Context, driverID string, p geo.Point, available bool) (ignoredBusy bool, err error) {
	avail := "0"
	if available {
		avail = "1"
	}
	n, err := upsertScript.Run(ctx, r.rdb, []string{r.prefix + keyAvailable, r.prefix + keySeen, r.driverRideKey(driverID)},
		driverID, fmtF(p.Lon), fmtF(p.Lat), r.now().Unix(), avail).Int()
	return n == 2, err
}

// Nearby returns up to k fresh available drivers within radiusKm, closest first.
func (r *Redis) Nearby(ctx context.Context, p geo.Point, radiusKm float64, k int, maxAge time.Duration) ([]Candidate, error) {
	// Over-fetch so that dropping stale drivers still leaves k candidates.
	locs, err := r.rdb.GeoSearchLocation(ctx, r.prefix+keyAvailable, &redis.GeoSearchLocationQuery{
		GeoSearchQuery: redis.GeoSearchQuery{
			Longitude: p.Lon, Latitude: p.Lat,
			Radius: radiusKm, RadiusUnit: "km",
			Sort: "ASC", Count: k * 2,
		},
		WithCoord: true, WithDist: true,
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("geosearch: %w", err)
	}
	if len(locs) == 0 {
		return nil, nil
	}
	ids := make([]string, len(locs))
	for i, l := range locs {
		ids[i] = l.Name
	}
	seen, err := r.rdb.ZMScore(ctx, r.prefix+keySeen, ids...).Result()
	if err != nil {
		return nil, fmt.Errorf("zmscore: %w", err)
	}
	cutoff := float64(r.now().Add(-maxAge).Unix())
	out := make([]Candidate, 0, k)
	var stale []any
	for i, l := range locs {
		if seen[i] < cutoff {
			stale = append(stale, l.Name)
			continue
		}
		if len(out) < k {
			out = append(out, Candidate{DriverID: l.Name, Location: geo.Point{Lat: l.Latitude, Lon: l.Longitude}, DistanceKm: l.Dist})
		}
	}
	if len(stale) > 0 {
		// Best effort: a stale driver should not keep showing up in searches.
		r.rdb.ZRem(ctx, r.prefix+keyAvailable, stale...)
	}
	return out, nil
}
