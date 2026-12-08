package geo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Google Maps Platform contract (API grounding block):
//
//	geocode: GET {geocode}/v4/geocode/address/{URL-encoded address}
//	reverse: GET {geocode}/v4/geocode/location/{LAT},{LON}
//	nearby: POST {places}/v1/places:searchText
//	 (X-Goog-FieldMask REQUIRED — omit = error; the Pro field set
//	 — displayName is Pro in BOTH search and details, which is why
//	 v1 is a single Pro search call; rating is Enterprise and
//	 stays out)
//	route: POST {routes}/directions/v2:computeRoutes
//	 (X-Goog-FieldMask REQUIRED; mask routes.duration,
//	 routes.distanceMeters — the summary, no polyline)
//
// Auth: the X-Goog-Api-Key header (the ?key= query param also works; the
// header is the docs' recommended form). Config.BaseURL, when set,
// overrides the host for ALL three endpoint families (a test server;
// Google itself has no self-hosted form, so production always uses the
// real hosts below).
const (
	googleGeocodeHost = "https://geocode.googleapis.com"
	googlePlacesHost  = "https://places.googleapis.com"
	googleRoutesHost  = "https://routes.googleapis.com"

	// googleNearbyFieldMask is the Pro-tier field set (the SKU the call
	// bills as — see the grounding note on why a single Pro search call
	// beats the 2-step ID-Only + Details design).
	googleNearbyFieldMask = "places.displayName,places.formattedAddress,places.location,places.primaryType,places.primaryTypeDisplayName,places.googleMapsUri"

	// googleRouteFieldMask is the route summary (no polyline — v1 needs
	// distance + duration only, and every extra field is latency + cost).
	googleRouteFieldMask = "routes.duration,routes.distanceMeters"
)

// googleClient is the shared HTTP client (the exaClient ceiling — a hung
// API must not hold a user's turn open).
var googleClient = &http.Client{Timeout: 30 * time.Second}

// googleProvider is the Google Maps Platform backend (the keyed provider;
// all four tools).
type googleProvider struct {
	cfg Config

	// In-memory fallback ledger (used only when cfg.Counter is nil —
	// tests and any server that hasn't wired the ServerStore counter;
	// the production wiring persists the counts so the paid boundary
	// survives a restart — the fail-closed design).
	memMu    sync.Mutex
	memCount map[string]int
}

func newGoogle(cfg Config) Provider {
	return &googleProvider{cfg: cfg, memCount: map[string]int{}}
}

// Name is the provider's config name.
func (p *googleProvider) Name() string { return "google" }

// Capabilities: all four tools.
func (p *googleProvider) Capabilities() map[string]bool {
	return map[string]bool{
		ToolGeocode:      true,
		ToolReverse:      true,
		ToolNearbyPlaces: true,
		ToolRoute:        true,
	}
}

// Attribution is ToS-mandated in every Google result.
func (p *googleProvider) Attribution() string { return "Data: Google" }

// LinkURL is the google maps deep link for a point.
func (p *googleProvider) LinkURL(at Point) string {
	return fmt.Sprintf("https://www.google.com/maps?q=%s,%s", geoFormatFloat(at.Lat), geoFormatFloat(at.Lon))
}

// host is the endpoint family's root (the admin's BaseURL override, or
// the family's production host).
func (p *googleProvider) host(family string) string {
	if p.cfg.BaseURL != "" {
		return strings.TrimRight(p.cfg.BaseURL, "/")
	}
	switch family {
	case "geocode":
		return googleGeocodeHost
	case "places":
		return googlePlacesHost
	default:
		return googleRoutesHost
	}
}

// googleSKU is one tool's billing SKU (the pricing page's free caps:
// Geocoding 10k/mo, Text Search Pro 5k/mo, Compute Routes Essentials 10k/mo).
// key is the counter row's sku; label rides
// in the user-facing quota text.
type googleSKU struct {
	key   string
	label string
	cap   int
}

func (p *googleProvider) skuFor(tool string) googleSKU {
	switch tool {
	case ToolNearbyPlaces:
		return googleSKU{key: "text_search_pro", label: "nearby place search", cap: 5000}
	case ToolRoute:
		return googleSKU{key: "compute_routes_essentials", label: "route", cap: 10000}
	default: // ToolGeocode + ToolReverse — both bill as "Geocoding"
		return googleSKU{key: "geocoding", label: "geocoding", cap: 10000}
	}
}

// geoPeriodKey is the counter's period: the UTC calendar month (Google
// aggregates usage monthly — a call in the last hour of a month and one
// in the first hour of the next are different quotas).
func geoPeriodKey() string {
	return time.Now().UTC().Format("2006-01")
}

// CheckQuota is the fail-closed pre-call verdict: the first call that
// would be BILLED is refused (no API call, no bill); past 90% of the cap
// the call proceeds with a usage line. A ledger read error fails OPEN
// (the counter is the guardrail, not the API — if it's broken, the call
// proceeds and the bill is the fallback signal).
func (p *googleProvider) CheckQuota(tool string) QuotaInfo {
	sku := p.skuFor(tool)
	n, err := p.count(sku.key)
	if err != nil {
		return QuotaInfo{State: QuotaOK}
	}
	if n >= sku.cap {
		return QuotaInfo{State: QuotaRefuse, Detail: fmt.Sprintf(
			"the Google free tier for %s is exhausted this month (%d/%d); the next call would be charged. Tell the user — the cap resets on the 1st of next month.",
			sku.label, n, sku.cap)}
	}
	if n >= sku.cap*9/10 {
		return QuotaInfo{State: QuotaWarn, Detail: fmt.Sprintf("%s %d/%d this month", sku.label, n, sku.cap)}
	}
	return QuotaInfo{State: QuotaOK}
}

// record bumps the counter after a successful (billed) call — a failed
// API call is not a billable event, so it is not counted.
func (p *googleProvider) record(sku string) {
	period := geoPeriodKey()
	if p.cfg.Counter != nil {
		_ = p.cfg.Counter.Inc(sku, period)
		return
	}
	p.memMu.Lock()
	defer p.memMu.Unlock()
	p.memCount[sku+"/"+period]++
}

func (p *googleProvider) count(sku string) (int, error) {
	period := geoPeriodKey()
	if p.cfg.Counter != nil {
		return p.cfg.Counter.Count(sku, period)
	}
	p.memMu.Lock()
	defer p.memMu.Unlock()
	return p.memCount[sku+"/"+period], nil
}

// doGet runs one authenticated GET.
func (p *googleProvider) doGet(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Goog-Api-Key", p.cfg.APIKey)
	return p.do(req)
}

// doPost runs one authenticated POST with a JSON body (+ an optional
// required field mask).
func (p *googleProvider) doPost(ctx context.Context, u string, body []byte, fieldMask string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", p.cfg.APIKey)
	if fieldMask != "" {
		req.Header.Set("X-Goog-FieldMask", fieldMask)
	}
	return p.do(req)
}

// do executes the request and maps the failure modes to the errors the
// executor relays (the model sees an actionable message, never a raw
// dump): 401/403 = key/service problem (admin action), 429 = provider
// quota (wait + retry), anything else = passthrough with a bounded body.
func (p *googleProvider) do(req *http.Request) ([]byte, error) {
	res, err := googleClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("google: %w", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("google: reading response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		switch res.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("google: the API rejected the request (HTTP %d) — the API key may be invalid or the service not enabled; the admin should check the Tools page. Body: %s", res.StatusCode, errorSnippet(b))
		case http.StatusTooManyRequests:
			return nil, fmt.Errorf("google: the provider's per-project quota is exceeded (HTTP 429) — wait a moment and retry. Body: %s", errorSnippet(b))
		default:
			return nil, fmt.Errorf("google: the API returned HTTP %d: %s", res.StatusCode, errorSnippet(b))
		}
	}
	return b, nil
}

// ---- geocode + reverse (Geocoding API v4) ----

// googleGeoResponse is the Geocoding API v4 response (only the fields
// bevin uses — the API carries more; unknown fields are ignored on
// unmarshal). camelCase throughout (v3's snake_case is gone).
type googleGeoResponse struct {
	Results []googleGeoResult `json:"results"`
}

type googleGeoResult struct {
	PlaceID          string `json:"placeId"`
	Location         geoLL  `json:"location"`
	Granularity      string `json:"granularity"`
	FormattedAddress string `json:"formattedAddress"`
}

// geoLL is a flat lat/lon pair (the v4 GeocodeResult.location shape).
type geoLL struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// Geocode calls the Geocoding API v4 (forward):
// GET {geocode}/v4/geocode/address/{URL-encoded address}, with an
// optional locationBias rectangle (the bias shaped by rectFromBias).
func (p *googleProvider) Geocode(ctx context.Context, query string, bias *Bias) ([]Place, error) {
	u := p.host("geocode") + "/v4/geocode/address/" + url.PathEscape(query)
	if bias != nil {
		low, high := rectFromBias(bias)
		q := url.Values{}
		q.Set("locationBias.rectangle.low.latitude", geoFormatFloat(low.Lat))
		q.Set("locationBias.rectangle.low.longitude", geoFormatFloat(low.Lon))
		q.Set("locationBias.rectangle.high.latitude", geoFormatFloat(high.Lat))
		q.Set("locationBias.rectangle.high.longitude", geoFormatFloat(high.Lon))
		u += "?" + q.Encode()
	}
	b, err := p.doGet(ctx, u)
	if err != nil {
		return nil, err
	}
	places, err := p.parseGeoResults(b)
	if err != nil {
		return nil, err
	}
	p.record(p.skuFor(ToolGeocode).key)
	return places, nil
}

// Reverse calls the Geocoding API v4 (reverse):
// GET {geocode}/v4/geocode/location/{LAT},{LON} — the most exact address
// is the FIRST result (the docs guarantee), so the tool uses [0].
func (p *googleProvider) Reverse(ctx context.Context, at Point) ([]Place, error) {
	u := p.host("geocode") + "/v4/geocode/location/" + geoFormatFloat(at.Lat) + "," + geoFormatFloat(at.Lon)
	b, err := p.doGet(ctx, u)
	if err != nil {
		return nil, err
	}
	places, err := p.parseGeoResults(b)
	if err != nil {
		return nil, err
	}
	p.record(p.skuFor(ToolReverse).key)
	return places, nil
}

// parseGeoResults maps v4 GeocodeResult(s) to the neutral Place shape
// (v4 has no displayName — formattedAddress carries the whole string, so
// the neutral Name stays empty and the formatter falls back to Address).
func (p *googleProvider) parseGeoResults(b []byte) ([]Place, error) {
	var out googleGeoResponse
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("google: the API returned an unparseable response: %v", err)
	}
	places := make([]Place, 0, len(out.Results))
	for _, r := range out.Results {
		at := Point{Lat: r.Location.Latitude, Lon: r.Location.Longitude}
		places = append(places, Place{
			Address: r.FormattedAddress,
			Lat:     at.Lat,
			Lon:     at.Lon,
			MapURL:  p.LinkURL(at),
		})
	}
	return places, nil
}

// ---- nearby (Places API (New) Text Search) ----

// googlePlace is one Places (New) entry (only the Pro-tier fields bevin
// requests — see googleNearbyFieldMask).
type googlePlace struct {
	DisplayName            googleText `json:"displayName"`
	FormattedAddress       string     `json:"formattedAddress"`
	Location               geoLL      `json:"location"`
	PrimaryTypeDisplayName googleText `json:"primaryTypeDisplayName"`
	GoogleMapsURI          string     `json:"googleMapsUri"`
}

type googleText struct {
	Text string `json:"text"`
}

type googleSearchResponse struct {
	Places      []googlePlace `json:"places"`
	NextPageTok string        `json:"nextPageToken"`
}

// Nearby calls the Places (New) Text Search API:
// POST {places}/v1/places:searchText with the Pro field mask (REQUIRED —
// omit = error) + a locationRestriction rectangle (the HARD constraint —
// "results outside given location will not be returned" — shaped as the
// circle's bounding box: SearchText's restriction type is rectangle-ONLY,
// a circle exists only in SearchNearby/Autocomplete restrictions) +
// pageSize (1–20). The box is the API-level pre-filter; the executor
// trims the corners to the exact radius and sorts nearest-first. One call,
// one SKU (Text Search Pro) — the grounding note explains why this beats
// the 2-step ID-Only + Details design.
func (p *googleProvider) Nearby(ctx context.Context, query string, at Point, radiusM, limit int) ([]Place, error) {
	if radiusM <= 0 {
		radiusM = 1000
	}
	if radiusM > 50000 { // the API's circle limit
		radiusM = 50000
	}
	if limit < 1 {
		limit = 5
	}
	if limit > 20 { // the API's pageSize limit
		limit = 20
	}
	// locationRestriction, not locationBias: the tool promises
	// "within radiusM of the point" — a bias is a soft hint the API
	// may ignore (a 1 km search returned places up to 4.3 km away).
	// SearchText's restriction is rectangle-only (the proto's
	// SearchTextRequest.LocationRestriction has no circle — that shape
	// belongs to SearchNearby/Autocomplete), so the circle rides as its
	// bounding box; the executor enforces the exact radius and
	// nearest-first order, provider-agnostic.
	low, high := rectFromBias(&Bias{Point: at, RadiusM: radiusM})
	body, err := json.Marshal(map[string]any{
		"textQuery": query,
		"locationRestriction": map[string]any{
			"rectangle": map[string]any{
				"low":  map[string]any{"latitude": low.Lat, "longitude": low.Lon},
				"high": map[string]any{"latitude": high.Lat, "longitude": high.Lon},
			},
		},
		"pageSize": limit,
	})
	if err != nil {
		return nil, err
	}
	b, err := p.doPost(ctx, p.host("places")+"/v1/places:searchText", body, googleNearbyFieldMask)
	if err != nil {
		return nil, err
	}
	var out googleSearchResponse
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("google: the API returned an unparseable response: %v", err)
	}
	places := make([]Place, 0, len(out.Places))
	for _, r := range out.Places {
		at2 := Point{Lat: r.Location.Latitude, Lon: r.Location.Longitude}
		link := r.GoogleMapsURI
		if link == "" {
			link = p.LinkURL(at2)
		}
		places = append(places, Place{
			Name:    r.DisplayName.Text,
			Address: r.FormattedAddress,
			Lat:     at2.Lat,
			Lon:     at2.Lon,
			MapURL:  link,
		})
	}
	p.record(p.skuFor(ToolNearbyPlaces).key)
	return places, nil
}

// ---- route (Routes API) ----

// flexInt64 decodes a proto3 int64 JSON value: the Routes API docs show
// distanceMeters as a number, but proto3 int64 may serialize as a
// string — accept both (the grounding note).
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexInt64(n)
	return nil
}

// googleRoute is one Routes API route (only the masked fields: the
// summary). duration is a protobuf Duration STRING ("165s").
type googleRoute struct {
	DistanceMeters flexInt64 `json:"distanceMeters"`
	Duration       string    `json:"duration"`
}

type googleRouteResponse struct {
	Routes []googleRoute `json:"routes"`
}

// googleTravelMode maps the neutral mode names onto the API's enum
// (grounded: the docs' example uses "DRIVE"; walking/bicycling/transit
// are the API's other core modes — the docs note walk/bike are beta and
// the warning must be shown to the user; the executor adds the line).
var googleTravelMode = map[string]string{
	ModeDriving:   "DRIVE",
	ModeWalking:   "WALK",
	ModeBicycling: "BICYCLE",
	ModeTransit:   "TRANSIT",
}

// routeEndJSON is one computeRoutes waypoint: exact coordinates (the
// docs' preferred explicit form) or an address string (the API geocodes
// it server-side — the coordinates may differ slightly from a Geocoding
// call, the docs note).
func routeEndJSON(e RouteEnd) map[string]any {
	if e.Point != nil {
		return map[string]any{
			"location": map[string]any{
				"latLng": map[string]any{"latitude": e.Point.Lat, "longitude": e.Point.Lon},
			},
		}
	}
	return map[string]any{"address": e.Address}
}

// Route calls the Routes API: POST {routes}/directions/v2:computeRoutes
// with the summary field mask (REQUIRED) → distance + duration. The
// summary is the whole of v1 (no polyline, no steps).
func (p *googleProvider) Route(ctx context.Context, origin, dest RouteEnd, mode string) (*RouteResult, error) {
	travel, ok := googleTravelMode[mode]
	if !ok {
		return nil, fmt.Errorf("google: unknown travel mode %q (this build serves: driving, walking, bicycling, transit)", mode)
	}
	reqBody := map[string]any{
		"origin":                   routeEndJSON(origin),
		"destination":              routeEndJSON(dest),
		"travelMode":               travel,
		"computeAlternativeRoutes": false,
		"units":                    "METRIC",
	}
	if mode == ModeDriving {
		reqBody["routingPreference"] = "TRAFFIC_AWARE"
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	b, err := p.doPost(ctx, p.host("routes")+"/directions/v2:computeRoutes", body, googleRouteFieldMask)
	if err != nil {
		return nil, err
	}
	var out googleRouteResponse
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("google: the API returned an unparseable response: %v", err)
	}
	if len(out.Routes) == 0 {
		return nil, fmt.Errorf("google: no route found — the endpoints may not be routable (try broader addresses)")
	}
	d, err := time.ParseDuration(out.Routes[0].Duration)
	if err != nil {
		return nil, fmt.Errorf("google: the API returned an unparseable duration %q: %v", out.Routes[0].Duration, err)
	}
	p.record(p.skuFor(ToolRoute).key)
	return &RouteResult{
		DistanceM:  int64(out.Routes[0].DistanceMeters),
		Duration:   d,
		TravelMode: mode,
	}, nil
}
