package geo

import (
	"math"
	"testing"
)

func TestHaversineKnownDistance(t *testing.T) {
	// Times Square -> JFK Airport terminal area, roughly 21.5 km straight line.
	times := Point{Lat: 40.7580, Lon: -73.9855}
	jfk := Point{Lat: 40.6413, Lon: -73.7781}
	got := HaversineKm(times, jfk)
	if math.Abs(got-21.6) > 0.5 {
		t.Fatalf("HaversineKm = %.2f, want about 21.6", got)
	}
	if HaversineKm(times, times) != 0 {
		t.Fatal("distance to self should be 0")
	}
	if math.Abs(HaversineKm(times, jfk)-HaversineKm(jfk, times)) > 1e-9 {
		t.Fatal("distance should be symmetric")
	}
}

func TestHeuristicETA(t *testing.T) {
	tests := []struct {
		name                 string
		km, speed, min, want float64
	}{
		{"10 km at 20 km/h", 10, 20, 60, 1800},
		{"floor applies", 0.01, 20, 60, 60},
		{"zero distance", 0, 20, 60, 60},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := HeuristicETASeconds(tc.km, tc.speed, tc.min); math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestPointValid(t *testing.T) {
	if !(Point{40.7, -73.9}).Valid() {
		t.Fatal("NYC should be valid")
	}
	for _, p := range []Point{{91, 0}, {0, 181}, {math.NaN(), 0}} {
		if p.Valid() {
			t.Fatalf("%v should be invalid", p)
		}
	}
}
