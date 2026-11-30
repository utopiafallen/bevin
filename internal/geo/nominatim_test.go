package geo

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type nominatimFakeHeaders struct {
	mu sync.Mutex
	ua string
}

// newNominatimFake builds the httptest fake of the Nominatim endpoints
// (the grounded jsonv2 shapes — the API grounding block, design log).
func newNominatimFake(h *nominatimFakeHeaders) *httptest.Server {
	write := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/search", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.ua = r.Header.Get("User-Agent")
		h.mu.Unlock()
		write(w, `[{"place_id":1,"osm_type":"way","osm_id":1,"lat":"37.4220108","lon":"-122.0847478","class":"building","type":"yes","addresstag":{"name":"The Building","road":"Amphitheatre Parkway"},"display_name":"1600 Amphitheatre Pkwy, Mountain View, CA 94043, USA"}]`)
	})
	mux.HandleFunc("/reverse", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.ua = r.Header.Get("User-Agent")
		h.mu.Unlock()
		write(w, `{"place_id":2,"lat":"37.4220108","lon":"-122.0847478","display_name":"1600 Amphitheatre Pkwy, Mountain View, CA 94043, USA"}`)
	})
	return httptest.NewServer(mux)
}

func TestNominatimConformance(t *testing.T) {
	h := &nominatimFakeHeaders{}
	srv := newNominatimFake(h)
	defer srv.Close()
	p, err := New("nominatim", Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New(nominatim): %v", err)
	}
	RunConformance(t, p)

	h.mu.Lock()
	if h.ua != nominatimUserAgent {
		t.Errorf("User-Agent = %q, want %q (the usage policy requires a descriptive one)", h.ua, nominatimUserAgent)
	}
	h.mu.Unlock()

	// Capabilities: geocode + reverse only — nearby/route are NOT
	// claimed, so the wire filter drops them (the point of the
	// capability-shaped seam).
	caps := p.Capabilities()
	if caps[ToolNearbyPlaces] || caps[ToolRoute] {
		t.Errorf("nominatim must not claim nearby/route: %+v", caps)
	}
}

// TestNominatimRate pins the 1 rps hard rate (the provider's entire
// quota story — no monthly caps, just the rate). The 1.1 s refill wait
// is the one slow test in the package, justified: the rate IS the
// policy.
func TestNominatimRate(t *testing.T) {
	p, err := New("nominatim", Config{})
	if err != nil {
		t.Fatalf("New(nominatim): %v", err)
	}
	if q := p.CheckQuota(ToolGeocode); q.State != QuotaOK {
		t.Fatalf("first call: state = %v, want OK", q.State)
	}
	// A same-second sibling is refused (1 rps hard rate).
	if q := p.CheckQuota(ToolGeocode); q.State != QuotaRefuse {
		t.Errorf("second same-second call: state = %v, want Refuse (%s)", q.State, q.Detail)
	}
	// After the refill, the token is back.
	time.Sleep(1100 * time.Millisecond)
	if q := p.CheckQuota(ToolGeocode); q.State != QuotaOK {
		t.Errorf("after refill: state = %v, want OK", q.State)
	}
}
