package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/geo"
)

// The geo tools:
// four STANDALONE tools — geocode, reverse_geocode, nearby_places, route.
// One job each, few arguments ( one tool with many
// complex arguments will trip up a model, especially a small one — bevin
// serves local models over the llama.cpp provider). The provider seam is
// internal/geo (v1: google | nominatim); these executors are
// provider-agnostic: they read the live config, resolve the provider,
// enforce its quota policy (FAIL-CLOSED — a call that would bill is
// refused and the refusal is a tool result the model relays), and format
// the neutral results with the provider's attribution line. No vendor's
// field name, endpoint, or SKU ever appears in this package.

// The four tool descriptions (the wire contract: what the tool does, when
// to use it, the arguments). Each is short enough to stay legible on a
// small model's context, and each says what the result CARRIES (the
// conciseness contract — the model knows what it is already being told,
// so it doesn't re-explain it in the reply).
const (
	geocodeDescription = "Resolve a place name or address to coordinates (WGS84) plus the best-matching formatted address. Use when you need WHERE something is: to answer the user, or to feed nearby_places / route. The result carries coordinates + address + a map link — quote the key facts in the reply, don't re-explain them.\n\nArgs: query — the place name or address (required). region — optional bias: 'lat,lon' or 'lat,lon,radius_m'; matching is pulled toward that area (e.g. the user's shared location, so 'the town hall' resolves where the user is)."

	reverseGeocodeDescription = "Resolve coordinates to the best-matching human address. Use to name a location the user shared (or a point you got from another tool), or to confirm what is at a coordinate. The result carries the address(es), most specific first, plus a map link — say the address in the reply, don't restate the coordinates.\n\nArgs: lat, lon — WGS84 decimals (required; lat -90..90, lon -180..180)."

	nearbyPlacesDescription = "Find real, named places matching a query within a radius of a point — shops, landmarks, services (actual places from the provider's index, never a guess). Use for 'what's near…' / 'is there a … around here' questions. The result carries each place's name, address, distance from the point, and a map link — list the useful ones in the reply, with distances.\n\nArgs: lat, lon — the point (required). query — what to look for, e.g. 'coffee shop' (required). radius_m — optional, default 1000, max 50000. limit — optional, default 5, max 20."

	routeDescription = "Get the distance and travel time between two places (summary only — no turn-by-turn). Use for 'how far / how long from X to Y' questions. The result carries distance + time — say them in the reply.\n\nArgs: origin, destination — each an address OR 'lat,lon' (required). travel_mode — driving | walking | bicycling | transit (optional, default driving). Walking/bike routes carry a beta note — relay it."
)

// newGeoProvider is the seam test hook (the newSearchProvider pattern):
// tests swap it for a fake provider; production resolves the admin's
// provider choice from the live config, wired to the persisted quota
// ledger (a.quotaCounter() — the server's S2 counter, nil in tests).
var newGeoProvider = func(cfg config.Geo, counter geo.QuotaCounter) geo.Provider {
	p, err := geo.New(cfg.Provider, geo.Config{
		APIKey:  cfg.APIKey,
		BaseURL: cfg.BaseURL,
		Counter: counter,
	})
	if err != nil {
		return nil
	}
	return p
}

// registerGeo registers the four geo tools (registered UNCONDITIONALLY,
// the web_search pattern: a turn offers them only while the live config
// has geo enabled + configured + the provider capable (wireTools filters
// the wire per turn — per tool, per provider capability), and a stray
// call that still lands (the model imitating one from its own history
// after an admin disabled it) gets the structured not-enabled result,
// never a turn error).
func registerGeo(r *ToolRegistry, a *Agent) error {
	tools := []Tool{
		{
			Name:        geo.ToolGeocode,
			Description: geocodeDescription,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "the place name or address to resolve",
					},
					"region": map[string]any{
						"type":        "string",
						"description": "optional bias: 'lat,lon' or 'lat,lon,radius_m' — pull matching toward that area (e.g. the user's shared location)",
					},
				},
				"required": []string{"query"},
			},
			Execute: executeGeo(a, geo.ToolGeocode, geoCodeBody),
		},
		{
			Name:        geo.ToolReverse,
			Description: reverseGeocodeDescription,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"lat": map[string]any{
						"type":        "number",
						"description": "latitude, WGS84 decimals (-90..90)",
					},
					"lon": map[string]any{
						"type":        "number",
						"description": "longitude, WGS84 decimals (-180..180)",
					},
				},
				"required": []string{"lat", "lon"},
			},
			Execute: executeGeo(a, geo.ToolReverse, reverseGeocodeBody),
		},
		{
			Name:        geo.ToolNearbyPlaces,
			Description: nearbyPlacesDescription,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"lat": map[string]any{
						"type":        "number",
						"description": "latitude of the point, WGS84 decimals",
					},
					"lon": map[string]any{
						"type":        "number",
						"description": "longitude of the point, WGS84 decimals",
					},
					"query": map[string]any{
						"type":        "string",
						"description": "what to look for, e.g. 'coffee shop'",
					},
					"radius_m": map[string]any{
						"type":        "integer",
						"description": "search radius in meters (optional, default 1000, max 50000)",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "max places to return (optional, default 5, max 20)",
					},
				},
				"required": []string{"lat", "lon", "query"},
			},
			Execute: executeGeo(a, geo.ToolNearbyPlaces, nearbyPlacesBody),
		},
		{
			Name:        geo.ToolRoute,
			Description: routeDescription,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"origin": map[string]any{
						"type":        "string",
						"description": "starting point: an address, or 'lat,lon'",
					},
					"destination": map[string]any{
						"type":        "string",
						"description": "ending point: an address, or 'lat,lon'",
					},
					"travel_mode": map[string]any{
						"type":        "string",
						"enum":        []string{geo.ModeDriving, geo.ModeWalking, geo.ModeBicycling, geo.ModeTransit},
						"description": "driving (default) | walking | bicycling | transit",
					},
				},
				"required": []string{"origin", "destination"},
			},
			Execute: executeGeo(a, geo.ToolRoute, routeBody),
		},
	}
	for _, t := range tools {
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// executeGeo wraps one geo tool's body in the shared discipline: the
// live-config gate (off / unconfigured / unknown provider → the
// structured not-enabled result), the FAIL-CLOSED quota check (Refuse →
// the refusal text IS the result — no API call, nothing billed; Warn →
// a usage line rides the success result), and the result framing
// (attribution on every success that carries provider data). Every path
// returns a tool RESULT string: failures are the model's self-healing
// signal, never a turn error (the executeWebSearch discipline).
func executeGeo(a *Agent, toolName string, body func(ctx context.Context, p geo.Provider, args json.RawMessage) (string, bool, error)) func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	return func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		cfg := a.geoState()
		// The config gates run BEFORE the provider is even built: an
		// unconfigured provider (google without a key) must never dial
		// the real API — the structured result tells the model (and the
		// user) the fix.
		if !cfg.Enabled || cfg.Provider == "" {
			return "the geo tools are not enabled on this server — estimates from your own knowledge are fine, just mark them as estimates.", nil
		}
		if !cfg.Configured() {
			return fmt.Sprintf("the geo tools are not configured (provider %q needs an API key) — estimates from your own knowledge are fine, just mark them as estimates.", cfg.Provider), nil
		}
		p := newGeoProvider(cfg, a.quotaCounter())
		if p == nil {
			return fmt.Sprintf("the geo config has an unknown provider: %q (this build knows: google, nominatim).", cfg.Provider), nil
		}
		q := p.CheckQuota(toolName)
		switch q.State {
		case geo.QuotaRefuse:
			return q.Detail + " (No API call was made — nothing was billed.)", nil
		case geo.QuotaWarn:
			warn := "\n(usage: " + q.Detail + ")"
			out, hasData, err := body(ctx, p, args)
			if err != nil {
				return fmt.Sprintf("%s failed: %s — retry once with simpler or broader arguments.", toolName, err), nil
			}
			if !hasData {
				return out, nil
			}
			return out + "\n" + p.Attribution() + warn, nil
		}
		out, hasData, err := body(ctx, p, args)
		if err != nil {
			return fmt.Sprintf("%s failed: %s — retry once with simpler or broader arguments.", toolName, err), nil
		}
		if !hasData {
			return out, nil
		}
		return out + "\n" + p.Attribution(), nil
	}
}

// geoCodeBody: query + optional region bias → the top matches (most
// specific first).
func geoCodeBody(ctx context.Context, p geo.Provider, args json.RawMessage) (string, bool, error) {
	var in struct {
		Query  string `json:"query"`
		Region string `json:"region"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", false, fmt.Errorf("malformed arguments: %v", err)
	}
	if strings.TrimSpace(in.Query) == "" {
		return "", false, fmt.Errorf("query is required")
	}
	var bias *geo.Bias
	if strings.TrimSpace(in.Region) != "" {
		b, err := parseGeoBias(in.Region)
		if err != nil {
			return "", false, err
		}
		bias = b
	}
	places, err := p.Geocode(ctx, strings.TrimSpace(in.Query), bias)
	if err != nil {
		return "", false, err
	}
	if len(places) == 0 {
		return "no results — try a broader query (or drop the region bias).", false, nil
	}
	return formatPlaces(places, 3, nil), true, nil
}

// reverseGeocodeBody: lat + lon → addresses, most specific first.
func reverseGeocodeBody(ctx context.Context, p geo.Provider, args json.RawMessage) (string, bool, error) {
	var in struct {
		Lat *float64 `json:"lat"`
		Lon *float64 `json:"lon"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", false, fmt.Errorf("malformed arguments: %v", err)
	}
	lat, lon, err := requirePoint(in.Lat, in.Lon)
	if err != nil {
		return "", false, err
	}
	places, err := p.Reverse(ctx, geo.Point{Lat: lat, Lon: lon})
	if err != nil {
		return "", false, err
	}
	if len(places) == 0 {
		return "no results — the provider has no coverage for that point (it may be far from any mapped place).", false, nil
	}
	return formatPlaces(places, 3, nil), true, nil
}

// nearbyPlacesBody: point + query + radius/limit (clamped to the tool's
// documented contract, which matches the v1 providers' limits) → the
// matches with distances from the point.
func nearbyPlacesBody(ctx context.Context, p geo.Provider, args json.RawMessage) (string, bool, error) {
	var in struct {
		Lat     *float64 `json:"lat"`
		Lon     *float64 `json:"lon"`
		Query   string   `json:"query"`
		RadiusM *int     `json:"radius_m"`
		Limit   *int     `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", false, fmt.Errorf("malformed arguments: %v", err)
	}
	lat, lon, err := requirePoint(in.Lat, in.Lon)
	if err != nil {
		return "", false, err
	}
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return "", false, fmt.Errorf("query is required")
	}
	radius := 1000
	if in.RadiusM != nil {
		radius = *in.RadiusM
	}
	if radius < 100 {
		radius = 100
	}
	if radius > 50000 {
		radius = 50000
	}
	limit := 5
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 20 {
		limit = 20
	}
	places, err := p.Nearby(ctx, query, geo.Point{Lat: lat, Lon: lon}, radius, limit)
	if err != nil {
		return "", false, err
	}
	// The provider's location constraint is a bounding box (the Google
	// searchText restriction type is rectangle-only — see the provider's
	// grounding note), so its corners extend ~41% past the radius: trim
	// back to the exact circle. The 0.5% tolerance absorbs the
	// ellipsoid-vs-sphere difference between the provider's geodesic and
	// the haversineM here (the tool contract is "within radiusM").
	maxD := float64(radius) * 1.005
	kept := make([]geo.Place, 0, len(places))
	for _, pl := range places {
		if haversineM(lat, lon, pl.Lat, pl.Lon) <= maxD {
			kept = append(kept, pl)
		}
	}
	places = kept
	if len(places) == 0 {
		return fmt.Sprintf("no places matching %q within %s — try a larger radius or a broader query.", query, formatDistance(float64(radius))), false, nil
	}
	// The nearby contract is proximity: order nearest-first (stable — a
	// tie keeps the provider's relevance order). The providers rank by
	// relevance, so the ordering lives here, provider-agnostic.
	sort.SliceStable(places, func(i, j int) bool {
		return haversineM(lat, lon, places[i].Lat, places[i].Lon) <
			haversineM(lat, lon, places[j].Lat, places[j].Lon)
	})
	return formatPlaces(places, limit, &geo.Point{Lat: lat, Lon: lon}), true, nil
}

// routeBody: origin + destination (address text or 'lat,lon') + mode →
// the summary (distance + duration). Walking/bike results carry the
// docs-mandated beta note (the model relays it — the provider's warning
// must reach the user).
func routeBody(ctx context.Context, p geo.Provider, args json.RawMessage) (string, bool, error) {
	var in struct {
		Origin      string `json:"origin"`
		Destination string `json:"destination"`
		TravelMode  string `json:"travel_mode"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", false, fmt.Errorf("malformed arguments: %v", err)
	}
	if strings.TrimSpace(in.Origin) == "" || strings.TrimSpace(in.Destination) == "" {
		return "", false, fmt.Errorf("origin and destination are required (an address, or 'lat,lon')")
	}
	mode := strings.ToLower(strings.TrimSpace(in.TravelMode))
	if mode == "" {
		mode = geo.ModeDriving
	}
	switch mode {
	case geo.ModeDriving, geo.ModeWalking, geo.ModeBicycling, geo.ModeTransit:
	default:
		return "", false, fmt.Errorf("travel_mode must be one of: driving, walking, bicycling, transit (got %q)", in.TravelMode)
	}
	res, err := p.Route(ctx, routeEnd(in.Origin), routeEnd(in.Destination), mode)
	if err != nil {
		return "", false, err
	}
	if res == nil {
		return "no route found (the endpoints may not be routable as given — try broader addresses).", false, nil
	}
	out := fmt.Sprintf("%s: %s, %s", mode, formatDistance(float64(res.DistanceM)), formatDuration(res.Duration))
	if mode == geo.ModeWalking || mode == geo.ModeBicycling {
		out += fmt.Sprintf("\nnote: %s routes are a beta service (the provider warns the estimates are not guaranteed) — mention that to the user.", mode)
	}
	return out, true, nil
}

// routeEnd shapes one endpoint: coordinates when the model passed them
// (exact — e.g. the user's shared location), otherwise the address text
// the provider geocodes server-side.
func routeEnd(s string) geo.RouteEnd {
	if pt := parseGeoPoint(strings.TrimSpace(s)); pt != nil {
		return geo.RouteEnd{Point: pt}
	}
	return geo.RouteEnd{Address: strings.TrimSpace(s)}
}

// requirePoint pulls a required lat/lon pair out of a model's arguments
// (pointers: a missing field is a bad argument, and 0,0 is a legitimate
// coordinate — absence, not zero, is the error).
func requirePoint(lat, lon *float64) (float64, float64, error) {
	if lat == nil || lon == nil {
		return 0, 0, fmt.Errorf("lat and lon are required (numbers, WGS84 decimals)")
	}
	if *lat < -90 || *lat > 90 || *lon < -180 || *lon > 180 {
		return 0, 0, fmt.Errorf("coordinates out of range (lat must be -90..90, lon -180..180; got %v, %v)", *lat, *lon)
	}
	return *lat, *lon, nil
}

// parseGeoBias parses the geocode tool's region argument: 'lat,lon' or
// 'lat,lon,radius_m' (a bias point + radius; the provider shapes it into
// its API's bias parameter — a rectangle for Google, a viewbox for
// Nominatim).
func parseGeoBias(s string) (*geo.Bias, error) {
	parts := strings.Split(strings.TrimSpace(s), ",")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, fmt.Errorf("region must be 'lat,lon' or 'lat,lon,radius_m' (got %q)", s)
	}
	lat, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return nil, fmt.Errorf("region latitude is not a number (got %q)", strings.TrimSpace(parts[0]))
	}
	lon, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil {
		return nil, fmt.Errorf("region longitude is not a number (got %q)", strings.TrimSpace(parts[1]))
	}
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return nil, fmt.Errorf("region coordinates out of range (lat -90..90, lon -180..180)")
	}
	radius := 50000
	if len(parts) == 3 {
		r, err := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
		if err != nil {
			return nil, fmt.Errorf("region radius is not a number (got %q)", strings.TrimSpace(parts[2]))
		}
		radius = int(r)
	}
	return &geo.Bias{Point: geo.Point{Lat: lat, Lon: lon}, RadiusM: radius}, nil
}

// parseGeoPoint reports whether s is a 'lat,lon' pair (the model passes
// coordinates when it already has them — e.g. the user's shared
// location); anything else is treated as an address string.
func parseGeoPoint(s string) *geo.Point {
	parts := strings.Split(s, ",")
	if len(parts) != 2 {
		return nil
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	lon, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return nil
	}
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return nil
	}
	return &geo.Point{Lat: lat, Lon: lon}
}

// formatPlaces renders neutral places (numbered when several; each: the
// name when it has one, else the address, the coordinates always — they
// are the tool's point of the product — the provider's map link when it
// has one; and the distance from ref when given (nearby)).
func formatPlaces(places []geo.Place, limit int, ref *geo.Point) string {
	var b strings.Builder
	for i, pl := range places {
		if i >= limit {
			break
		}
		if i > 0 {
			b.WriteString("\n")
		}
		if len(places) > 1 {
			b.WriteString(fmt.Sprintf("%d. ", i+1))
		}
		label := strings.TrimSpace(pl.Name)
		if addr := strings.TrimSpace(pl.Address); addr != "" {
			if label == "" {
				label = addr
			} else if !strings.Contains(addr, label) {
				label += " — " + addr
			}
		}
		b.WriteString(fmt.Sprintf("%s (%s, %s)", label, geoFormatCoord(pl.Lat), geoFormatCoord(pl.Lon)))
		if ref != nil {
			b.WriteString("  [" + formatDistance(haversineM(ref.Lat, ref.Lon, pl.Lat, pl.Lon)) + " away]")
		}
		if pl.MapURL != "" {
			b.WriteString(" — " + pl.MapURL)
		}
	}
	return b.String()
}

// geoFormatCoord renders a coordinate for display (5 decimals ≈ 1 m).
func geoFormatCoord(f float64) string {
	return strconv.FormatFloat(f, 'f', 5, 64)
}

// haversineM is the great-circle distance in meters (the nearby results'
// "away" figure — computed here, provider-neutral).
func haversineM(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371000.0
	toRad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat := toRad(lat2 - lat1)
	dLon := toRad(lon2 - lon1)
	s := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(toRad(lat1))*math.Cos(toRad(lat2))*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * r * math.Asin(math.Sqrt(s))
}

// formatDistance renders a meter distance the way a person reads it.
func formatDistance(m float64) string {
	if m < 1000 {
		return fmt.Sprintf("%.0f m", m)
	}
	return fmt.Sprintf("%.1f km", m/1000)
}

// formatDuration renders a travel time the way a person reads it.
func formatDuration(d time.Duration) string {
	m := int(math.Round(d.Minutes()))
	if m < 1 {
		return "under a minute"
	}
	if m < 60 {
		return fmt.Sprintf("%d min", m)
	}
	h := m / 60
	r := m % 60
	if r == 0 {
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, r)
}
