package geo

import (
	"context"
	"sync"
	"testing"
)

// fakeCounter is an in-memory QuotaCounter for tests (the real counter
// is server-level — the ServerStore-backed wiring; the seam stays
// store-agnostic by design).
type fakeCounter struct {
	mu sync.Mutex
	m  map[string]int
}

func newFakeCounter() *fakeCounter {
	return &fakeCounter{m: map[string]int{}}
}

func (f *fakeCounter) Count(sku, period string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[sku+"/"+period], nil
}

func (f *fakeCounter) Inc(sku, period string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[sku+"/"+period]++
	return nil
}

// RunConformance is the ONE conformance suite every Provider
// implementation must pass (the design log's GEO GROUNDING section,
// point 3): the neutral functional scenarios — capabilities, geocode,
// reverse (when claimed), nearby (when claimed), route (when claimed).
// Each provider's test file builds its provider against its own
// httptest fake (the vendor's grounded response shapes) and calls this;
// a provider that passes it is swappable by config alone.
//
// Quota is NOT part of the suite — it is provider policy (the Google
// monthly caps vs Nominatim's 1 rps rate), so each provider tests it
// against its own semantics (TestGoogleQuota, TestNominatimRate). The
// methods are exercised here directly, the way the executor drives them
// AFTER a successful CheckQuota.
func RunConformance(t *testing.T, p Provider) {
	t.Helper()
	ctx := context.Background()

	t.Run("capabilities", func(t *testing.T) {
		caps := p.Capabilities()
		if !caps[ToolGeocode] {
			t.Fatalf("provider %q must at least serve geocode", p.Name())
		}
		for tool := range caps {
			switch tool {
			case ToolGeocode, ToolReverse, ToolNearbyPlaces, ToolRoute:
			default:
				t.Fatalf("provider %q claims an unknown tool %q", p.Name(), tool)
			}
		}
	})

	t.Run("geocode", func(t *testing.T) {
		places, err := p.Geocode(ctx, "1600 Amphitheatre Parkway, Mountain View, CA", nil)
		if err != nil {
			t.Fatalf("Geocode: %v", err)
		}
		if len(places) == 0 {
			t.Fatalf("Geocode: no places")
		}
		top := places[0]
		if top.Lat == 0 && top.Lon == 0 {
			t.Errorf("Geocode: top place has no coordinates: %+v", top)
		}
		if top.Address == "" && top.Name == "" {
			t.Errorf("Geocode: top place has no name or address: %+v", top)
		}
	})

	if p.Capabilities()[ToolReverse] {
		t.Run("reverse", func(t *testing.T) {
			places, err := p.Reverse(ctx, Point{Lat: 37.4220108, Lon: -122.0847478})
			if err != nil {
				t.Fatalf("Reverse: %v", err)
			}
			if len(places) == 0 {
				t.Fatalf("Reverse: no places")
			}
			if places[0].Lat == 0 && places[0].Lon == 0 {
				t.Errorf("Reverse: top place has no coordinates: %+v", places[0])
			}
		})
	}

	if p.Capabilities()[ToolNearbyPlaces] {
		t.Run("nearby", func(t *testing.T) {
			places, err := p.Nearby(ctx, "coffee", Point{Lat: 37.4220108, Lon: -122.0847478}, 1000, 3)
			if err != nil {
				t.Fatalf("Nearby: %v", err)
			}
			if len(places) > 3 {
				t.Errorf("Nearby: %d places, limit was 3", len(places))
			}
			for _, pl := range places {
				if pl.Lat == 0 && pl.Lon == 0 {
					t.Errorf("Nearby: a place has no coordinates: %+v", pl)
					break
				}
			}
		})
	}

	if p.Capabilities()[ToolRoute] {
		t.Run("route", func(t *testing.T) {
			res, err := p.Route(ctx,
				RouteEnd{Address: "1600 Amphitheatre Parkway, Mountain View, CA"},
				RouteEnd{Address: "450 Serra Mall, Stanford, CA 94305"},
				ModeDriving)
			if err != nil {
				t.Fatalf("Route: %v", err)
			}
			if res == nil {
				t.Fatalf("Route: nil result")
			}
			if res.DistanceM <= 0 {
				t.Errorf("Route: distance %d, want > 0", res.DistanceM)
			}
			if res.Duration <= 0 {
				t.Errorf("Route: duration %s, want > 0", res.Duration)
			}
		})
	}
}
