package agent

import "fmt"

// TurnLocation is the user's precise location (the browser's Geolocation
// reading) shared with one chat message, for the duration of the turn. It
// is TEXT, not bytes: the coordinates ride the persisted user message as a
// marker line (locationMarker), so the transcript carries the fact, the
// model's wire sees the exact coordinates, and the geo tools (reverse
// geocode, nearby places, route) can use them directly. The precise record
// additionally lands as a P20 location row (the payload JSON — no disk
// file, the store is in the user's data dir; see attachments.go).
type TurnLocation struct {
	Lat float64
	Lon float64
	// AccuracyM is the device-reported horizontal accuracy in meters (0 =
	// the device reported none).
	AccuracyM float64
}

// locationMarker is the transcript text of a shared location (the
// attachedImagesMarker pattern: the web UI's optimistic marker MUST produce
// the same string, so the optimistic bubble and the persisted row — and the
// model's wire — all agree). Five decimal places ≈ 1.1 m, the precision a
// shared device position actually has to spare.
func locationMarker(loc *TurnLocation) string {
	s := fmt.Sprintf("[location shared: %.5f, %.5f", loc.Lat, loc.Lon)
	if loc.AccuracyM > 0 {
		s += fmt.Sprintf(" (accuracy ±%d m)", int(loc.AccuracyM+0.5))
	}
	return s + "]"
}
