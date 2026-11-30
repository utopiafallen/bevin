package geo

import (
	"math"
	"strconv"
	"strings"
)

// geoFormatFloat renders a coordinate the way the APIs want it (plain
// decimal, no exponent notation, trailing zeros trimmed): 37.42,
// -122.083739.
func geoFormatFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', 7, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" || s == "-" {
		s = "0"
	}
	return s
}

// rectFromBias expands a point+radius bias into a lat/lon rectangle
// (low = the southwest corner, high = the northeast corner) — the shape
// both v1 providers accept (Google's locationBias.rectangle, Nominatim's
// viewbox).
func rectFromBias(b *Bias) (low, high Point) {
	r := float64(b.RadiusM)
	if r <= 0 {
		r = 50000
	}
	dLat := r / 111320.0
	lonFactor := math.Cos(b.Point.Lat * math.Pi / 180)
	if lonFactor < 0.01 {
		lonFactor = 0.01 // polar guard: don't divide into ~zero
	}
	dLon := r / (111320.0 * lonFactor)
	low = Point{Lat: clampLat(b.Point.Lat - dLat), Lon: clampLon(b.Point.Lon - dLon)}
	high = Point{Lat: clampLat(b.Point.Lat + dLat), Lon: clampLon(b.Point.Lon + dLon)}
	return low, high
}

func clampLat(f float64) float64 {
	if f < -90 {
		return -90
	}
	if f > 90 {
		return 90
	}
	return f
}

func clampLon(f float64) float64 {
	if f < -180 {
		return -180
	}
	if f > 180 {
		return 180
	}
	return f
}

// errorSnippet bounds an API error body for inclusion in a tool result
// (the model sees a snippet, never the whole page — the exaErrorBody
// discipline).
func errorSnippet(b []byte) string {
	s := string(b)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		s = "(no body)"
	}
	return s
}
