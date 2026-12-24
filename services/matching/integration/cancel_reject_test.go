package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
)

func (s *stack) ride(t *testing.T, id string) map[string]any {
	t.Helper()
	resp, err := http.Get(s.url + "/v1/rides/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 {
		t.Fatalf("get ride: %d %v", resp.StatusCode, out)
	}
	return out
}

func (s *stack) request(t *testing.T) (id, driver string) {
	t.Helper()
	code, m := s.post(t, "/v1/rides", pickup)
	if code != 201 {
		t.Fatalf("ride: %d %v", code, m)
	}
	return m["ride_id"].(string), m["driver_id"].(string)
}

func (s *stack) expect(t *testing.T, want int, path string, body any) {
	t.Helper()
	if code, m := s.post(t, path, body); code != want {
		t.Fatalf("%s: got %d %v, want %d", path, code, m, want)
	}
}

func by(driver string) map[string]string { return map[string]string{"driver_id": driver} }

var dropoff = map[string]float64{"lat": 40.7359, "lon": -73.9911}

func TestCancelFreesDriverOnItsNextPing(t *testing.T) {
	for _, arrived := range []bool{false, true} { // true: the rider does not show up
		t.Run(fmt.Sprintf("arrived=%v", arrived), func(t *testing.T) {
			s := newStack(t)
			s.driver(t, "d1", 40.7585, -73.9850)
			id, _ := s.request(t)
			if arrived {
				s.expect(t, 200, "/v1/rides/"+id+"/arrived", nil)
			}
			s.expect(t, 204, "/v1/rides/"+id+"/cancel", nil)
			s.expect(t, 204, "/v1/rides/"+id+"/cancel", nil) // retry
			if r := s.ride(t, id); r["status"] != "cancelled" || r["driver_id"] != nil {
				t.Fatalf("unexpected ride %v", r)
			}
			s.driver(t, "d1", 40.7585, -73.9850)
			next, _ := s.request(t)

			// late calls about the cancelled ride must not touch the driver's new ride
			s.expect(t, 409, "/v1/rides/"+id+"/complete", dropoff)
			s.expect(t, 409, "/v1/rides/"+id+"/reject", by("d1"))
			s.expect(t, 204, "/v1/rides/"+id+"/cancel", nil)
			s.driver(t, "d1", 40.7585, -73.9850)
			s.expect(t, 404, "/v1/rides", pickup)
			s.expect(t, 204, "/v1/rides/"+next+"/complete", dropoff)
			s.expect(t, 409, "/v1/rides/"+next+"/cancel", nil)
		})
	}
}

func TestArrivalOnCancelledRideIsRefused(t *testing.T) {
	s := newStack(t)
	s.driver(t, "d1", 40.7585, -73.9850)
	id, _ := s.request(t)
	s.expect(t, 204, "/v1/rides/"+id+"/cancel", nil)
	s.expect(t, 409, "/v1/rides/"+id+"/arrived", nil)
}

func TestRejectReassignsUnderTheSameRide(t *testing.T) {
	s := newStack(t)
	s.driver(t, "a", 40.7585, -73.9850)
	s.driver(t, "b", 40.7600, -73.9840)
	id, first := s.request(t)
	s.expect(t, 409, "/v1/rides/"+id+"/reject", by("stranger"))
	s.expect(t, 204, "/v1/rides/"+id+"/reject", by(first))

	r := s.ride(t, id)
	second := r["driver_id"]
	if r["status"] != "assigned" || second == first || second == nil || r["eta_source"] != "model" {
		t.Fatalf("ride should move to the other driver: %v", r)
	}
	// a retried rejection must not take the ride away from the second driver
	s.expect(t, 204, "/v1/rides/"+id+"/reject", by(first))
	if r = s.ride(t, id); r["driver_id"] != second {
		t.Fatalf("retry changed the driver: %v", r)
	}

	// the first driver is free again, but is not asked twice about this ride
	s.driver(t, first, 40.7585, -73.9850)
	s.expect(t, 204, "/v1/rides/"+id+"/reject", by(second.(string)))
	if r = s.ride(t, id); r["status"] != "no_driver" || r["driver_id"] != nil {
		t.Fatalf("both drivers said no: %v", r)
	}
	if _, d := s.request(t); d != first {
		t.Fatalf("another ride should get %s, got %s", first, d)
	}
}

func TestRejectAfterArrivalIsRefused(t *testing.T) {
	s := newStack(t)
	s.driver(t, "d1", 40.7585, -73.9850)
	id, _ := s.request(t)
	s.expect(t, 200, "/v1/rides/"+id+"/arrived", nil)
	s.expect(t, 409, "/v1/rides/"+id+"/reject", by("d1"))
}

// Rejections skip more drivers than one search returns (k = 8).
func TestRejectionsDoNotUseUpTheCandidateSlots(t *testing.T) {
	s := newStack(t)
	const drivers = 12
	for i := range drivers {
		s.driver(t, fmt.Sprintf("d%02d", i), 40.7580+float64(i)*0.0005, -73.9855)
	}
	id, d := s.request(t)
	asked := map[string]bool{d: true}
	for range drivers - 1 {
		s.expect(t, 204, "/v1/rides/"+id+"/reject", by(d))
		s.driver(t, d, 40.7580, -73.9855) // the closest driver again
		r := s.ride(t, id)
		if r["status"] != "assigned" || asked[r["driver_id"].(string)] {
			t.Fatalf("after %d drivers: %v", len(asked), r)
		}
		d = r["driver_id"].(string)
		asked[d] = true
	}
}

// Whatever order a cancel and a rejection land in, the ride ends cancelled and
// no driver stays blocked by it.
func TestCancelRacingRejectNeverBlocksADriver(t *testing.T) {
	s := newStack(t)
	for i := range 30 {
		s.driver(t, "a", 40.7585, -73.9850)
		s.driver(t, "b", 40.7600, -73.9840)
		id, d := s.request(t)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); s.post(t, "/v1/rides/"+id+"/reject", by(d)) }()
		go func() { defer wg.Done(); s.post(t, "/v1/rides/"+id+"/cancel", nil) }()
		wg.Wait()
		if r := s.ride(t, id); r["status"] != "cancelled" {
			t.Fatalf("round %d: %v", i, r)
		}
		s.driver(t, "a", 40.7585, -73.9850)
		s.driver(t, "b", 40.7600, -73.9840)
		for range 2 {
			free, _ := s.request(t)
			s.expect(t, 204, "/v1/rides/"+free+"/complete", dropoff)
			s.expect(t, 204, "/v1/drivers/"+s.ride(t, free)["driver_id"].(string)+"/location",
				map[string]any{"lat": 40.7, "lon": -73.9, "available": false})
		}
	}
}
