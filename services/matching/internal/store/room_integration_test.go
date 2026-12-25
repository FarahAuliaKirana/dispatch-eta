package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"dispatch-eta/matching/internal/geo"
)

// Rides release their driver inside Lua, where the room has to be found again.
func TestRoomsDoNotTouchEachOther(t *testing.T) {
	r := testRedis(t)
	ctx, here := context.Background(), geo.Point{Lat: 40.75, Lon: -73.98}
	one, two := r.Room("one"), r.Room("two")
	free := func(s *Redis) int {
		t.Helper()
		if _, err := s.UpsertLocation(ctx, "cab", here, true); err != nil {
			t.Fatal(err)
		}
		c, err := s.Nearby(ctx, here, 5, 8, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return len(c)
	}
	for _, s := range []*Redis{r, one, two} {
		if n := free(s); n != 1 {
			t.Fatalf("%q: %d drivers, want 1", s.prefix, n)
		}
	}
	for name, end := range map[string]func(id string) error{
		"complete": func(id string) error { return one.Complete(ctx, id, here) },
		"cancel":   func(id string) error { _, err := one.Cancel(ctx, id); return err },
		"reject":   func(id string) error { _, _, _, err := one.Reject(ctx, id, "cab"); return err },
	} {
		for _, s := range []*Redis{one, two} {
			if ok, err := s.Claim(ctx, Ride{ID: name, DriverID: "cab", CreatedAt: time.Now(), Pickup: here}); !ok || err != nil {
				t.Fatalf("%s in %q: %v %v", name, s.prefix, ok, err)
			}
		}
		if free(one) != 0 || free(two) != 0 || free(r) != 1 {
			t.Fatalf("%s: a claim must block the cab in its own room only", name)
		}
		if err := end(name); err != nil {
			t.Fatal(name, err)
		}
		if free(one) != 1 || free(two) != 0 {
			t.Fatalf("%s must free the cab in its own room only", name)
		}
		if _, err := two.Cancel(ctx, name); err != nil {
			t.Fatal(err)
		}
		free(two)
	}
	if _, err := r.GetRide(ctx, "cancel"); !errors.Is(err, ErrRideNotFound) {
		t.Fatalf("a ride leaked out of its room: %v", err)
	}
	if err := one.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if c, _ := one.Nearby(ctx, here, 5, 8, time.Minute); len(c) != 0 || free(two) != 1 {
		t.Fatal("clearing a room must empty that room only")
	}
}
