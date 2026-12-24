package integration

import "testing"

func TestTripIsEstimatedAndSurvivesRejection(t *testing.T) {
	s := newStack(t)
	s.driver(t, "d1", 40.7585, -73.9850)
	s.driver(t, "d2", 40.7600, -73.9840)
	code, m := s.post(t, "/v1/rides", map[string]any{"rider_id": "u1", "pickup": pickup["pickup"], "dropoff": dropoff})
	if code != 201 {
		t.Fatalf("ride: %d %v", code, m)
	}
	want, _ := m["trip"].(map[string]any)
	if want == nil || want["eta_seconds"].(float64) <= 0 || want["eta_source"] != "model" {
		t.Fatalf("no trip estimate: %v", m)
	}
	id, first := m["ride_id"].(string), m["driver_id"].(string)
	s.expect(t, 204, "/v1/rides/"+id+"/reject", by(first))

	r := s.ride(t, id)
	got, _ := r["trip"].(map[string]any)
	if r["driver_id"] == first || got == nil || got["eta_seconds"] != want["eta_seconds"] {
		t.Fatalf("the trip should not change with the driver: %v, was %v", r, want)
	}
	at, _ := got["dropoff"].(map[string]any)
	if at["lat"] != dropoff["lat"] || at["lon"] != dropoff["lon"] {
		t.Fatalf("destination %v, want %v", at, dropoff)
	}
}

func TestTripFallsBackWhenTheModelIsDown(t *testing.T) {
	s := newStack(t)
	s.driver(t, "d1", 40.7585, -73.9850)
	s.etaMode.Store("down")
	code, m := s.post(t, "/v1/rides", map[string]any{"rider_id": "u1", "pickup": pickup["pickup"], "dropoff": dropoff})
	trip, _ := m["trip"].(map[string]any)
	if code != 201 || trip == nil || trip["eta_source"] != "fallback" || trip["eta_seconds"].(float64) <= 0 {
		t.Fatalf("want a fallback trip estimate: %d %v", code, m)
	}
}
