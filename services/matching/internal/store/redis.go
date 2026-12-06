// Package store keeps driver positions in Redis.
//
// Keys:
//
//	drivers:available  GEO set of drivers that can take a ride (member = driver id)
//	drivers:seen       ZSET driver id -> unix seconds of the last location ping
//
// A driver is matchable only if it is in drivers:available and its last ping is
// recent; a phone that drops off the network stops being offered after MaxAge.
package store

import (
	"context"
	"errors"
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
	rdb *redis.Client
	now func() time.Time
}

func NewRedis(rdb *redis.Client) *Redis {
	return &Redis{rdb: rdb, now: time.Now}
}

func (r *Redis) Ping(ctx context.Context) error { return r.rdb.Ping(ctx).Err() }

// UpsertLocation records a ping. Unavailable drivers are removed from the geo set.
func (r *Redis) UpsertLocation(ctx context.Context, driverID string, p geo.Point, available bool) error {
	pipe := r.rdb.TxPipeline()
	if available {
		pipe.GeoAdd(ctx, keyAvailable, &redis.GeoLocation{Name: driverID, Longitude: p.Lon, Latitude: p.Lat})
	} else {
		pipe.ZRem(ctx, keyAvailable, driverID)
	}
	pipe.ZAdd(ctx, keySeen, redis.Z{Score: float64(r.now().Unix()), Member: driverID})
	_, err := pipe.Exec(ctx)
	return err
}

// Nearby returns up to k fresh available drivers within radiusKm, closest first.
func (r *Redis) Nearby(ctx context.Context, p geo.Point, radiusKm float64, k int, maxAge time.Duration) ([]Candidate, error) {
	// Over-fetch so that dropping stale drivers still leaves k candidates.
	locs, err := r.rdb.GeoSearchLocation(ctx, keyAvailable, &redis.GeoSearchLocationQuery{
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
	seen, err := r.rdb.ZMScore(ctx, keySeen, ids...).Result()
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
		r.rdb.ZRem(ctx, keyAvailable, stale...)
	}
	return out, nil
}

// Claim marks a driver busy. Exactly one concurrent caller gets true: ZREM is
// atomic and returns 1 only for the call that actually removed the member.
func (r *Redis) Claim(ctx context.Context, driverID string) (bool, error) {
	n, err := r.rdb.ZRem(ctx, keyAvailable, driverID).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, err
	}
	return n == 1, nil
}
