package geo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// googleFakeHeaders captures the auth/field-mask headers the fake saw
// (the conformance check: the provider authenticates with
// X-Goog-Api-Key and sends the grounded field masks).
type googleFakeHeaders struct {
	mu         sync.Mutex
	key        string
	nearbyMask string
	routeMask  string
}

// newGoogleFake builds the httptest fake of the Google endpoints the
// provider calls (the grounded response shapes — the API grounding block).
func newGoogleFake(h *googleFakeHeaders) *httptest.Server {
	write := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v4/geocode/address/", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.key = r.Header.Get("X-Goog-Api-Key")
		h.mu.Unlock()
		write(w, `{"results":[{"placeId":"ChIJt1","location":{"latitude":37.4220108,"longitude":-122.0847478},"granularity":"ROOFTOP","formattedAddress":"1600 Amphitheatre Pkwy, Mountain View, CA 94043, USA"}]}`)
	})
	mux.HandleFunc("/v4/geocode/location/", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.key = r.Header.Get("X-Goog-Api-Key")
		h.mu.Unlock()
		write(w, `{"results":[{"placeId":"ChIJt2","location":{"latitude":37.4220108,"longitude":-122.0847478},"granularity":"ROOFTOP","formattedAddress":"1600 Amphitheatre Pkwy, Mountain View, CA 94043, USA"}]}`)
	})
	mux.HandleFunc("/v1/places:searchText", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.key = r.Header.Get("X-Goog-Api-Key")
		h.nearbyMask = r.Header.Get("X-Goog-FieldMask")
		h.mu.Unlock()
		write(w, `{"places":[{"displayName":{"text":"The Coffee House"},"formattedAddress":"120 Castro St, Mountain View, CA 94041, USA","location":{"latitude":37.3943,"longitude":-122.0790},"primaryTypeDisplayName":{"text":"coffee shop"},"googleMapsUri":"https://maps.google.com/?cid=123"}]}`)
	})
	mux.HandleFunc("/directions/v2:computeRoutes", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.key = r.Header.Get("X-Goog-Api-Key")
		h.routeMask = r.Header.Get("X-Goog-FieldMask")
		h.mu.Unlock()
		write(w, `{"routes":[{"distanceMeters":772,"duration":"165s"}]}`)
	})
	return httptest.NewServer(mux)
}

func TestGoogleConformance(t *testing.T) {
	h := &googleFakeHeaders{}
	srv := newGoogleFake(h)
	defer srv.Close()
	fc := newFakeCounter()
	p, err := New("google", Config{APIKey: "test-key", BaseURL: srv.URL, Counter: fc})
	if err != nil {
		t.Fatalf("New(google): %v", err)
	}
	RunConformance(t, p)

	h.mu.Lock()
	if h.key != "test-key" {
		t.Errorf("X-Goog-Api-Key = %q, want test-key", h.key)
	}
	if !strings.Contains(h.nearbyMask, "places.displayName") {
		t.Errorf("nearby field mask = %q, want the Pro set", h.nearbyMask)
	}
	if h.routeMask != "routes.duration,routes.distanceMeters" {
		t.Errorf("route field mask = %q, want the summary-only mask", h.routeMask)
	}
	h.mu.Unlock()

	// The counters: geocode + reverse bill as "geocoding", nearby as
	// "text_search_pro", route as "compute_routes_essentials".
	if n, _ := fc.Count("geocoding", geoPeriodKey()); n != 2 {
		t.Errorf("geocoding count = %d, want 2 (geocode + reverse)", n)
	}
	if n, _ := fc.Count("text_search_pro", geoPeriodKey()); n != 1 {
		t.Errorf("text_search_pro count = %d, want 1 (nearby)", n)
	}
	if n, _ := fc.Count("compute_routes_essentials", geoPeriodKey()); n != 1 {
		t.Errorf("compute_routes_essentials count = %d, want 1 (route)", n)
	}
}

// TestGoogleQuota is the fail-closed quota policy (
// the first call that would be billed is refused; past 90% the call
// proceeds with a usage line; SKUs are independent).
func TestGoogleQuota(t *testing.T) {
	fc := newFakeCounter()
	p, err := New("google", Config{APIKey: "k", Counter: fc})
	if err != nil {
		t.Fatalf("New(google): %v", err)
	}
	for i := 0; i < 9000; i++ { // 90% of the geocoding cap (10k)
		_ = fc.Inc("geocoding", geoPeriodKey())
	}
	if q := p.CheckQuota(ToolGeocode); q.State != QuotaWarn {
		t.Errorf("at 90%%: state = %v, want Warn (%s)", q.State, q.Detail)
	}
	for i := 0; i < 1000; i++ { // to the cap
		_ = fc.Inc("geocoding", geoPeriodKey())
	}
	if q := p.CheckQuota(ToolGeocode); q.State != QuotaRefuse {
		t.Errorf("at cap: state = %v, want Refuse (%s)", q.State, q.Detail)
	}
	if q := p.CheckQuota(ToolNearbyPlaces); q.State != QuotaOK {
		t.Errorf("other SKUs must be independent: state = %v, want OK", q.State)
	}
}

// TestGoogleErrorMapping pins the 403 → key/service message (the admin
// must be pointed at the Tools page, not at the sky).
func TestGoogleErrorMapping(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v4/geocode/address/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"API key not valid","status":"REQUEST_DENIED"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p, err := New("google", Config{APIKey: "bad", BaseURL: srv.URL, Counter: newFakeCounter()})
	if err != nil {
		t.Fatalf("New(google): %v", err)
	}
	_, err = p.Geocode(context.Background(), "x", nil)
	if err == nil || !strings.Contains(err.Error(), "rejected the request") {
		t.Errorf("403 error = %v, want the key/service message", err)
	}
}

// TestGoogleRouteFlexInt pins the proto3 int64 duality: the docs show
// distanceMeters as a number, but the API may serialize it as a string —
// both must decode (the grounding note).
func TestGoogleRouteFlexInt(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/directions/v2:computeRoutes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"routes":[{"distanceMeters":"772","duration":"165s"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p, err := New("google", Config{APIKey: "k", BaseURL: srv.URL, Counter: newFakeCounter()})
	if err != nil {
		t.Fatalf("New(google): %v", err)
	}
	res, err := p.Route(context.Background(),
		RouteEnd{Point: &Point{Lat: 37.419734, Lon: -122.0827784}},
		RouteEnd{Point: &Point{Lat: 37.417670, Lon: -122.079595}},
		ModeDriving)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if res.DistanceM != 772 {
		t.Errorf("distance = %d, want 772 (string form)", res.DistanceM)
	}
	if res.Duration.Seconds() != 165 {
		t.Errorf("duration = %s, want 165s", res.Duration)
	}
}

// TestGoogleNearbyRestriction pins the searchText REQUEST contract: the
// tool promises "places within radiusM of the point", so the request must
// send locationRestriction — the hard constraint ("results outside given
// location will not be returned") — as the circle's bounding rectangle
// (SearchText's restriction type is rectangle-only; a circle exists only
// in SearchNearby/Autocomplete restrictions), NOT locationBias (a soft
// ranking hint the API may ignore, which let out-of-radius results
// through: a 1 km search returned places up to 4.3 km away). The
// conformance fake never inspected the request body, so the regression is
// pinned here.
func TestGoogleNearbyRestriction(t *testing.T) {
	var mu sync.Mutex
	var body []byte
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/places:searchText", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"places":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p, err := New("google", Config{APIKey: "k", BaseURL: srv.URL, Counter: newFakeCounter()})
	if err != nil {
		t.Fatalf("New(google): %v", err)
	}
	if _, err := p.Nearby(context.Background(), "coffee", Point{Lat: 37.422, Lon: -122.0847}, 1000, 5); err != nil {
		t.Fatalf("Nearby: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("request body is not a JSON object: %s", body)
	}
	if _, ok := req["locationBias"]; ok {
		t.Errorf("request must not send locationBias (a soft hint the API may ignore): %s", body)
	}
	restr, ok := req["locationRestriction"].(map[string]any)
	if !ok {
		t.Fatalf("request must send locationRestriction (the hard constraint): %s", body)
	}
	if _, ok := restr["circle"]; ok {
		t.Fatalf("SearchText's restriction type is rectangle-only — a circle is INVALID here (it exists only in SearchNearby/Autocomplete restrictions): %s", body)
	}
	rect, ok := restr["rectangle"].(map[string]any)
	if !ok {
		t.Fatalf("locationRestriction must be a rectangle (the circle's bounding box): %s", body)
	}
	at := Point{Lat: 37.422, Lon: -122.0847}
	wantLow, wantHigh := rectFromBias(&Bias{Point: at, RadiusM: 1000})
	corner := func(name string, want Point) {
		t.Helper()
		c, ok := rect[name].(map[string]any)
		if !ok {
			t.Fatalf("rectangle.%s missing: %s", name, body)
		}
		lat, _ := c["latitude"].(float64)
		lon, _ := c["longitude"].(float64)
		if lat != want.Lat || lon != want.Lon {
			t.Errorf("rectangle.%s = (%v, %v), want (%v, %v): %s", name, lat, lon, want.Lat, want.Lon, body)
		}
	}
	corner("low", wantLow)
	corner("high", wantHigh)
	if ps, _ := req["pageSize"].(float64); ps != 5 {
		t.Errorf("pageSize = %v, want 5: %s", req["pageSize"], body)
	}
}
