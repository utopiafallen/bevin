package geo

import (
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

// Nominatim contract (grounded 2026-11-29 — API grounding block, design
// log's GEO GROUNDING section):
//
//	geocode: GET {base}/search?q=…&format=jsonv2&limit=N
//	          (format=jsonv2 REQUIRED on the public endpoint — a bare
//	          /search forwards to the web UI)
//	reverse: GET {base}/reverse?lat=..&lon=..&format=jsonv2
//	          (exactly one result, or an error where there is no OSM
//	          coverage)
//
// 1 request/second hard rate (the token bucket below — a rate, not a
// quota, so nothing persists); a descriptive User-Agent is required; no
// persistence of results (the same no-cache posture as Google).
const (
	nominatimDefaultBase = "https://nominatim.openstreetmap.org"

	// nominatimUserAgent identifies the app to the public instance
	// (the usage policy: a descriptive User-Agent).
	nominatimUserAgent = "bevin-personal-assistant/1.0 (single-user self-hosted server)"

	// nominatimRate is the usage policy's hard rate (1 request/second).
	nominatimRatePerSecond = 1.0
)

// nominatimClient is the shared HTTP client (the exaClient ceiling — a
// hung instance must not hold a user's turn open).
var nominatimClient = &http.Client{Timeout: 30 * time.Second}

// nominatimProvider is the OSM Nominatim backend (the keyless provider:
// geocode + reverse only — no POI search, no routing, so Capabilities
// claims only those two tools and the wire list filters the rest out).
type nominatimProvider struct {
	cfg Config

	// The 1 rps token bucket (capacity 1, refilling at 1/sec) —
	// in-memory by design: it is a RATE, not a monthly quota, so there
	// is nothing to persist across restarts. CheckQuota TAKES the token
	// for the call about to happen (the executor always checks before
	// calling), so the methods themselves never re-check.
	rateMu     sync.Mutex
	tokens     float64
	lastRefill time.Time
}

func newNominatim(cfg Config) Provider {
	return &nominatimProvider{cfg: cfg, tokens: 1}
}

// Name is the provider's config name (what the admin's [tools.geo]
// provider field stores).
func (p *nominatimProvider) Name() string { return "nominatim" }

// Capabilities: geocode + reverse only (the /search and /reverse
// endpoints).
func (p *nominatimProvider) Capabilities() map[string]bool {
	return map[string]bool{ToolGeocode: true, ToolReverse: true}
}

// CheckQuota enforces the 1 rps rate: it TAKES the token for the call
// about to happen (QuotaOK) or refuses with the structured wait message
// the model relays (QuotaRefuse). There is no monthly quota to track, so
// no QuotaWarn state.
func (p *nominatimProvider) CheckQuota(tool string) QuotaInfo {
	p.rateMu.Lock()
	defer p.rateMu.Unlock()
	now := time.Now()
	if !p.lastRefill.IsZero() {
		p.tokens += now.Sub(p.lastRefill).Seconds() * nominatimRatePerSecond
		if p.tokens > 1 {
			p.tokens = 1
		}
	}
	p.lastRefill = now
	if p.tokens < 1 {
		return QuotaInfo{State: QuotaRefuse, Detail: "Nominatim allows 1 request/second — wait a moment and retry."}
	}
	p.tokens--
	return QuotaInfo{State: QuotaOK}
}

// Nearby is not served (Nominatim has no POI-search-with-radius
// service — its /search is a text query. The design log's Open/TBD
// "Overpass keyless nearby" is the follow-up that would claim this
// capability; until then the wire filter keeps the tool off the model
// and this path is unreachable — the error is the honest failure if it
// is ever called anyway).
func (p *nominatimProvider) Nearby(ctx context.Context, query string, at Point, radiusM, limit int) ([]Place, error) {
	_ = ctx
	return nil, fmt.Errorf("nominatim does not support nearby place search (its search endpoint is a text query, not a radius query)")
}

// Route is not served (no routing engine behind the public Nominatim).
func (p *nominatimProvider) Route(ctx context.Context, origin, dest RouteEnd, mode string) (*RouteResult, error) {
	_ = ctx
	return nil, fmt.Errorf("nominatim does not support routing")
}

// Attribution is the ODbL credit for the OSM stack.
func (p *nominatimProvider) Attribution() string {
	return "Map data © OpenStreetMap contributors"
}

// LinkURL is the openstreetmap.org deep link for a point (the data
// source's own viewer — the link always matches the data source).
func (p *nominatimProvider) LinkURL(at Point) string {
	return fmt.Sprintf("https://www.openstreetmap.org/?mlat=%s&mlon=%s#map=16/%s/%s",
		geoFormatFloat(at.Lat), geoFormatFloat(at.Lon), geoFormatFloat(at.Lat), geoFormatFloat(at.Lon))
}

// base is the instance root (the admin's BaseURL — a self-hosted
// instance — or the public default).
func (p *nominatimProvider) base() string {
	if p.cfg.BaseURL != "" {
		return strings.TrimRight(p.cfg.BaseURL, "/")
	}
	return nominatimDefaultBase
}

// nominatimGet runs one GET (the descriptive User-Agent the usage policy
// requires; the response is read once and bounded — results are never
// cached or persisted, the same posture as the Google provider).
func (p *nominatimProvider) nominatimGet(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base()+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", nominatimUserAgent)
	res, err := nominatimClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nominatim: %w", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("nominatim: reading response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nominatim: the API returned HTTP %d: %s", res.StatusCode, errorSnippet(b))
	}
	return b, nil
}

// nominatimJSONResult is one Nominatim jsonv2 entry (only the fields
// bevin uses — the API carries more; unknown fields are ignored on
// unmarshal). Nominatim's lat/lon are STRINGS in jsonv2.
type nominatimJSONResult struct {
	PlaceID     int64             `json:"place_id"`
	Lat         string            `json:"lat"`
	Lon         string            `json:"lon"`
	ClassName   string            `json:"class"`
	TypeName    string            `json:"type"`
	AddrTag     map[string]string `json:"addresstag"`
	DisplayName string            `json:"display_name"`
}

// Geocode calls the Nominatim search endpoint:
// GET {base}/search?q=…&format=jsonv2&limit=N (format=jsonv2 REQUIRED —
// a bare /search on the public instance forwards to the web UI), with
// the bias shaped into a viewbox (a SOFT preference — Nominatim has no
// hard-restriction bias; results outside the box can still win).
func (p *nominatimProvider) Geocode(ctx context.Context, query string, bias *Bias) ([]Place, error) {
	q := url.Values{}
	q.Set("q", query)
	q.Set("format", "jsonv2")
	q.Set("limit", "5")
	if bias != nil {
		low, high := rectFromBias(bias)
		q.Set("viewbox", fmt.Sprintf("%s,%s,%s,%s",
			geoFormatFloat(low.Lon), geoFormatFloat(low.Lat),
			geoFormatFloat(high.Lon), geoFormatFloat(high.Lat)))
	}
	b, err := p.nominatimGet(ctx, "/search?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var in []nominatimJSONResult
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("nominatim: the API returned an unparseable response: %v", err)
	}
	places := make([]Place, 0, len(in))
	for _, r := range in {
		lat, err1 := strconv.ParseFloat(r.Lat, 64)
		lon, err2 := strconv.ParseFloat(r.Lon, 64)
		if err1 != nil || err2 != nil {
			continue // a malformed entry — skip it, don't fail the whole search
		}
		at := Point{Lat: lat, Lon: lon}
		places = append(places, Place{
			Address: strings.TrimSpace(r.DisplayName),
			Lat:     at.Lat,
			Lon:     at.Lon,
			MapURL:  p.LinkURL(at),
		})
	}
	return places, nil
}

// Reverse calls the Nominatim reverse endpoint:
// GET {base}/reverse?lat=..&lon=..&format=jsonv2 — exactly ONE result
// (or an error where there is no OSM coverage; that error rides back as
// the tool's no-results path).
func (p *nominatimProvider) Reverse(ctx context.Context, at Point) ([]Place, error) {
	q := url.Values{}
	q.Set("lat", geoFormatFloat(at.Lat))
	q.Set("lon", geoFormatFloat(at.Lon))
	q.Set("format", "jsonv2")
	b, err := p.nominatimGet(ctx, "/reverse?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var r nominatimJSONResult
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("nominatim: the API returned an unparseable response: %v", err)
	}
	lat, err1 := strconv.ParseFloat(r.Lat, 64)
	lon, err2 := strconv.ParseFloat(r.Lon, 64)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("nominatim: the API returned malformed coordinates (%q, %q)", r.Lat, r.Lon)
	}
	resolved := Point{Lat: lat, Lon: lon}
	return []Place{{
		Address: strings.TrimSpace(r.DisplayName),
		Lat:     resolved.Lat,
		Lon:     resolved.Lon,
		MapURL:  p.LinkURL(resolved),
	}}, nil
}
