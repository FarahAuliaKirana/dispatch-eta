// Package geo holds the small amount of geometry the matcher needs.
package geo

import "math"

const earthRadiusKm = 6371.0088

// Point is a WGS84 coordinate.
type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// Valid reports whether the point is a real coordinate.
func (p Point) Valid() bool {
	return p.Lat >= -90 && p.Lat <= 90 && p.Lon >= -180 && p.Lon <= 180 &&
		!math.IsNaN(p.Lat) && !math.IsNaN(p.Lon)
}

// HaversineKm is the great-circle distance between two points.
func HaversineKm(a, b Point) float64 {
	lat1, lat2 := a.Lat*math.Pi/180, b.Lat*math.Pi/180
	dLat := lat2 - lat1
	dLon := (b.Lon - a.Lon) * math.Pi / 180
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1)*math.Cos(lat2)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * earthRadiusKm * math.Asin(math.Sqrt(h))
}

// HeuristicETASeconds converts a straight-line distance into seconds at a fixed
// effective speed, with a floor so very short hops are not reported as ~0s.
func HeuristicETASeconds(distanceKm, speedKmh, minSeconds float64) float64 {
	return math.Round(math.Max(distanceKm/speedKmh*3600, minSeconds)*10) / 10
}
