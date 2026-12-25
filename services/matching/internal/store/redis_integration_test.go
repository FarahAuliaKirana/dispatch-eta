package store

import (
	"context"
	"os"
	"strconv"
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
	upsert(t, s, "far", geo.Point{Lat: 40.7800, Lon: -73.9600}, true)  // ~3 km
	upsert(t, s, "near", geo.Point{Lat: 40.7590, Lon: -73.9845}, true) // ~0.15 km
	upsert(t, s, "jfk", geo.Point{Lat: 40.6413, Lon: -73.7781}, true)  // ~21 km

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
	upsert(t, s, "d1", timesSquare, true)
	upsert(t, s, "d1", timesSquare, false)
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
	upsert(t, s, "stale", timesSquare, true)
	s.now = func() time.Time { return base }
	upsert(t, s, "fresh", geo.Point{Lat: 40.7600, Lon: -73.9840}, true)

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
	upsert(t, s, "d1", timesSquare, true)

	const racers = 32
	wins := make(chan bool, racers)
	for i := 0; i < racers; i++ {
		go func(i int) {
			ok, err := s.Claim(ctx, Ride{ID: "r" + strconv.Itoa(i), DriverID: "d1", CreatedAt: time.Now()})
			if err != nil {
				t.Error(err)
			}
			wins <- ok
		}(i)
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

func TestRideLifecycle(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	upsert(t, s, "d1", timesSquare, true)
	created := time.UnixMilli(1_700_000_000_000)
	ok, err := s.Claim(ctx, Ride{ID: "r1", DriverID: "d1", RiderID: "u1", CreatedAt: created,
		ETASeconds: 240, ETAP90Seconds: 330, ETASource: "model", ModelVersion: "abc", Pickup: timesSquare})
	must(t, err)
	if !ok {
		t.Fatal("claim failed")
	}
	if n, _ := s.rdb.Exists(ctx, s.driverRideKey("d1")).Result(); n != 1 {
		t.Fatal("driver should be marked busy")
	}

	ride, first, err := s.MarkArrived(ctx, "r1", created.Add(250*time.Second))
	must(t, err)
	if !first || ride.Status != "arrived" || ride.ArrivedAt.Sub(ride.CreatedAt) != 250*time.Second ||
		ride.ETASeconds != 240 || ride.ETAP90Seconds != 330 || ride.Pickup != timesSquare {
		t.Fatalf("unexpected ride after arrival: %+v first=%v", ride, first)
	}
	if _, first, _ = s.MarkArrived(ctx, "r1", created.Add(999*time.Second)); first {
		t.Fatal("second arrival must not overwrite the first")
	}

	dropoff := geo.Point{Lat: 40.7359, Lon: -73.9911}
	must(t, s.Complete(ctx, "r1", dropoff))
	must(t, s.Complete(ctx, "r1", dropoff)) // idempotent
	if n, _ := s.rdb.Exists(ctx, s.driverRideKey("d1")).Result(); n != 0 {
		t.Fatal("driver should be free after completion")
	}
	got, err := s.Nearby(ctx, dropoff, 1, 8, time.Minute)
	must(t, err)
	if len(got) != 1 || got[0].DriverID != "d1" {
		t.Fatalf("driver should be available at the drop-off, got %+v", got)
	}
	if _, _, err := s.MarkArrived(ctx, "nope", time.Now()); err != ErrRideNotFound {
		t.Fatalf("want ErrRideNotFound, got %v", err)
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

func upsert(t *testing.T, s *Redis, id string, p geo.Point, available bool) {
	t.Helper()
	if _, err := s.UpsertLocation(context.Background(), id, p, available); err != nil {
		t.Fatal(err)
	}
}

func TestBusyDriverIsNotReofferedByItsOwnPings(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	upsert(t, s, "d1", timesSquare, true)
	ok, err := s.Claim(ctx, Ride{ID: "r1", DriverID: "d1", RiderID: "u1", CreatedAt: time.Now(), Pickup: timesSquare})
	must(t, err)
	if !ok {
		t.Fatal("claim failed")
	}
	// the driver app keeps saying "available" during the trip
	ignored, err := s.UpsertLocation(ctx, "d1", geo.Point{Lat: 40.7590, Lon: -73.9845}, true)
	must(t, err)
	if !ignored {
		t.Fatal("ping from a busy driver should be reported as ignored")
	}
	if got, _ := s.Nearby(ctx, timesSquare, 5, 8, time.Minute); len(got) != 0 {
		t.Fatalf("busy driver offered again: %+v", got)
	}
	must(t, s.Complete(ctx, "r1", timesSquare))
	if ignored, _ = s.UpsertLocation(ctx, "d1", timesSquare, true); ignored {
		t.Fatal("free driver ping should not be ignored")
	}
}

func TestIdempotencyKey(t *testing.T) {
	s := testRedis(t)
	ctx := context.Background()
	replay, err := s.BeginIdempotent(ctx, "u1", "k1")
	if err != nil || replay != nil {
		t.Fatalf("first use: replay=%q err=%v", replay, err)
	}
	if _, err = s.BeginIdempotent(ctx, "u1", "k1"); err != ErrInProgress {
		t.Fatalf("concurrent retry: want ErrInProgress, got %v", err)
	}
	if replay, err = s.BeginIdempotent(ctx, "u2", "k1"); err != nil || replay != nil {
		t.Fatalf("same key from another rider must be independent: %q %v", replay, err)
	}
	must(t, s.FinishIdempotent(ctx, "u1", "k1", []byte(`{"ride_id":"r1"}`)))
	if replay, err = s.BeginIdempotent(ctx, "u1", "k1"); err != nil || string(replay) != `{"ride_id":"r1"}` {
		t.Fatalf("retry after finish: replay=%q err=%v", replay, err)
	}
	must(t, s.AbortIdempotent(ctx, "u2", "k1"))
	if replay, err = s.BeginIdempotent(ctx, "u2", "k1"); err != nil || replay != nil {
		t.Fatalf("after abort the key is free: %q %v", replay, err)
	}
}
