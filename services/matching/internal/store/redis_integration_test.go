package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dispatch-eta/matching/internal/geo"
)

// Runs against a real Redis when REDIS_ADDR is set (CI starts one). Uses DB 15
// and flushes it, so it never touches the data of a running stack on DB 0.
func testRedis(t *testing.T) *Redis {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis integration test")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: 15})
	ctx := context.Background()
	if err := rdb.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("redis: %v", err)
	}
	t.Cleanup(func() { rdb.FlushDB(ctx); rdb.Close() })
	return NewRedis(rdb)
}

var timesSquare = geo.Point{Lat: 40.7580, Lon: -73.9855}

func TestNearbyOrdersByDistanceAndRespectsRadius(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	must(t, s.UpsertLocation(ctx, "far", geo.Point{Lat: 40.7800, Lon: -73.9600}, true))  // ~3 km
	must(t, s.UpsertLocation(ctx, "near", geo.Point{Lat: 40.7590, Lon: -73.9845}, true)) // ~0.15 km
	must(t, s.UpsertLocation(ctx, "jfk", geo.Point{Lat: 40.6413, Lon: -73.7781}, true))  // ~21 km

	got, err := s.Nearby(ctx, timesSquare, 5, 8, time.Minute)
	must(t, err)
	if len(got) != 2 || got[0].DriverID != "near" || got[1].DriverID != "far" {
		t.Fatalf("unexpected candidates %+v", got)
	}
	if want := geo.HaversineKm(timesSquare, got[1].Location); abs(got[1].DistanceKm-want) > 0.05 {
		t.Fatalf("redis distance %.3f vs haversine %.3f", got[1].DistanceKm, want)
	}
}

func TestUnavailableDriversAreNotReturned(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	must(t, s.UpsertLocation(ctx, "d1", timesSquare, true))
	must(t, s.UpsertLocation(ctx, "d1", timesSquare, false))
	got, err := s.Nearby(ctx, timesSquare, 5, 8, time.Minute)
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("offline driver returned: %+v", got)
	}
}

func TestStaleDriversAreSkippedAndEvicted(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	base := time.Now()
	s.now = func() time.Time { return base.Add(-2 * time.Minute) }
	must(t, s.UpsertLocation(ctx, "stale", timesSquare, true))
	s.now = func() time.Time { return base }
	must(t, s.UpsertLocation(ctx, "fresh", geo.Point{Lat: 40.7600, Lon: -73.9840}, true))

	got, err := s.Nearby(ctx, timesSquare, 5, 8, 30*time.Second)
	must(t, err)
	if len(got) != 1 || got[0].DriverID != "fresh" {
		t.Fatalf("want only fresh, got %+v", got)
	}
	if n, _ := s.rdb.ZScore(ctx, keyAvailable, "stale").Result(); n != 0 {
		t.Fatal("stale driver should be evicted from the geo set")
	}
}

func TestClaimIsExclusive(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	must(t, s.UpsertLocation(ctx, "d1", timesSquare, true))

	const racers = 32
	wins := make(chan bool, racers)
	for i := 0; i < racers; i++ {
		go func() {
			ok, err := s.Claim(ctx, "d1")
			if err != nil {
				t.Error(err)
			}
			wins <- ok
		}()
	}
	n := 0
	for i := 0; i < racers; i++ {
		if <-wins {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("driver claimed %d times, want exactly 1", n)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
