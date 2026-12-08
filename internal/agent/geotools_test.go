package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/geo"
)

// fakeGeoProvider is a stand-in maps backend at the provider seam: the geo
// executors must be PROVIDER-AGNOSTIC — they call whatever the admin's
// settings resolve and format the provider-neutral results, so the test
// swaps the factory (newGeoProvider) for this and never touches a vendor's
// API (the fakeSearchProvider pattern).
type fakeGeoProvider struct {
	caps      map[string]bool
	places    []geo.Place
	route     *geo.RouteResult
	err       error
	quota     *geo.QuotaInfo
	lastQuery string
	lastLat   float64
	lastLon   float64
	calls     int
}

func (f *fakeGeoProvider) Name() string { return "fake" }

func (f *fakeGeoProvider) Capabilities() map[string]bool {
	if f.caps != nil {
		return f.caps
	}
	return map[string]bool{geo.ToolGeocode: true, geo.ToolReverse: true, geo.ToolNearbyPlaces: true, geo.ToolRoute: true}
}

func (f *fakeGeoProvider) Geocode(_ context.Context, query string, bias *geo.Bias) ([]geo.Place, error) {
	f.calls++
	f.lastQuery = query
	if f.err != nil {
		return nil, f.err
	}
	return f.places, nil
}

func (f *fakeGeoProvider) Reverse(_ context.Context, at geo.Point) ([]geo.Place, error) {
	f.calls++
	f.lastLat, f.lastLon = at.Lat, at.Lon
	if f.err != nil {
		return nil, f.err
	}
	return f.places, nil
}

func (f *fakeGeoProvider) Nearby(_ context.Context, query string, at geo.Point, radiusM, limit int) ([]geo.Place, error) {
	f.calls++
	f.lastQuery = query
	f.lastLat, f.lastLon = at.Lat, at.Lon
	if f.err != nil {
		return nil, f.err
	}
	if len(f.places) > limit {
		return f.places[:limit], nil
	}
	return f.places, nil
}

func (f *fakeGeoProvider) Route(_ context.Context, origin, dest geo.RouteEnd, mode string) (*geo.RouteResult, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.route, nil
}

func (f *fakeGeoProvider) CheckQuota(tool string) geo.QuotaInfo {
	if f.quota != nil {
		return *f.quota
	}
	return geo.QuotaInfo{State: geo.QuotaOK}
}

func (f *fakeGeoProvider) Attribution() string { return "Data: FakeMaps" }

func (f *fakeGeoProvider) LinkURL(at geo.Point) string { return "" }

// testQuotaCounter is an in-memory geo.QuotaCounter for the agent-level
// wiring test (the real ledger is the server's server.db S2 rows).
type testQuotaCounter struct {
	mu sync.Mutex
	m  map[string]int
}

func newTestQuotaCounter() *testQuotaCounter {
	return &testQuotaCounter{m: map[string]int{}}
}

func (c *testQuotaCounter) Count(sku, period string) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[sku+"/"+period], nil
}

func (c *testQuotaCounter) Inc(sku, period string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[sku+"/"+period]++
	return nil
}

// setGeoLive flips the LIVE geo config (an admin save would do this via
// applyConfig; the test flips it directly, the websearch test's pattern).
func setGeoLive(a *Agent, g config.Geo) {
	a.cfgMu.Lock()
	a.cfg.Tools.Geo = g
	a.cfgMu.Unlock()
}

// TestGeoNotEnabled — with geo disabled (the default), none of the four
// geo tools is offered on the wire, they stay REGISTERED, and a call that
// still lands (the model imitating one from its own history after an admin
// disabled it) gets the structured not-enabled result — a result, never a
// turn error.
func TestGeoNotEnabled(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	for _, name := range []string{"geocode", "reverse_geocode", "nearby_places", "route"} {
		if names[name] {
			t.Fatalf("%s must not be offered while geo is disabled", name)
		}
		if _, ok := a.tools.Get(name); !ok {
			t.Fatalf("%s must stay REGISTERED (only the wire hides it)", name)
		}
	}
	tl, _ := a.tools.Get("geocode")
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"query":"Eiffel Tower"}`))
	if err != nil {
		t.Fatalf("not-enabled must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "not enabled") {
		t.Fatalf("not-enabled result = %q", out)
	}
}

// TestGeoWireByCapability — the wire offers the geo tools PER TOOL, per
// the live provider's capabilities: nominatim (geocode + reverse only)
// hides nearby_places + route; google offers all four. A live provider
// swap re-filters from the next turn (the npCfg pattern).
func TestGeoWireByCapability(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	setGeoLive(a, config.Geo{Enabled: true, Provider: "nominatim"})
	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if !names["geocode"] || !names["reverse_geocode"] {
		t.Fatalf("nominatim must offer geocode + reverse_geocode: %v", names)
	}
	if names["nearby_places"] || names["route"] {
		t.Fatalf("nominatim must NOT offer nearby_places/route (it can't): %v", names)
	}

	setGeoLive(a, config.Geo{Enabled: true, Provider: "google", APIKey: "k"})
	names, _ = wireToolNames(a.wireTools(nil, nil, ""))
	for _, name := range []string{"geocode", "reverse_geocode", "nearby_places", "route"} {
		if !names[name] {
			t.Fatalf("google must offer all four geo tools, missing %s: %v", name, names)
		}
	}

	// Unknown provider: the wire hides all four (and the executor answers
	// the structured unknown-provider result).
	setGeoLive(a, config.Geo{Enabled: true, Provider: "maptiler"})
	names, _ = wireToolNames(a.wireTools(nil, nil, ""))
	if names["geocode"] {
		t.Fatalf("an unknown provider must offer no geo tools: %v", names)
	}
	tl, _ := a.tools.Get("geocode")
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"query":"x"}`))
	if err != nil {
		t.Fatalf("unknown provider must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "unknown provider") {
		t.Fatalf("unknown-provider result = %q", out)
	}
}

// TestGeoUnconfiguredGoogle — google enabled but keyless: Configured() is
// false, the wire hides the tools, and a landed call names the missing key
// (the admin's fix).
func TestGeoUnconfiguredGoogle(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	setGeoLive(a, config.Geo{Enabled: true, Provider: "google"})
	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if names["geocode"] {
		t.Fatalf("keyless google must offer no geo tools: %v", names)
	}
	tl, _ := a.tools.Get("geocode")
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"query":"x"}`))
	if err != nil {
		t.Fatalf("unconfigured must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "needs an API key") {
		t.Fatalf("unconfigured result = %q", out)
	}
}

// TestGeoExecutorFormatting — the executor formats the neutral results
// provider-neutrally: geocode/reverse carry the address + coordinates +
// the provider's attribution; nearby adds the distance from the point;
// route adds the distance + duration (+ the beta note for walk/bike).
func TestGeoExecutorFormatting(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	setGeoLive(a, config.Geo{Enabled: true, Provider: "google", APIKey: "k"})

	fp := &fakeGeoProvider{
		places: []geo.Place{
			{Name: "The Coffee House", Address: "120 Castro St, Mountain View, CA 94041", Lat: 37.3943, Lon: -122.0790, MapURL: "https://maps.example/1"},
			{Address: "1600 Amphitheatre Pkwy, Mountain View, CA 94043", Lat: 37.4220, Lon: -122.0847},
		},
		route: &geo.RouteResult{DistanceM: 12400, Duration: 15 * 60 * 1000000000},
	}
	orig := newGeoProvider
	newGeoProvider = func(cfg config.Geo, counter geo.QuotaCounter) geo.Provider {
		if cfg.Provider != "google" {
			t.Fatalf("the executor resolved provider %q, want the admin's google", cfg.Provider)
		}
		if cfg.APIKey != "k" {
			t.Fatalf("the executor passed key %q, want the live config's", cfg.APIKey)
		}
		return fp
	}
	defer func() { newGeoProvider = orig }()

	mustExec := func(tool, args string) string {
		tl, ok := a.tools.Get(tool)
		if !ok {
			t.Fatalf("%s must resolve", tool)
		}
		out, err := tl.Execute(context.Background(), "u1", json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s(%s): %v", tool, args, err)
		}
		return out
	}

	out := mustExec("geocode", `{"query":"the coffee house"}`)
	for _, want := range []string{"The Coffee House", "120 Castro St", "37.39430", "-122.07900", "Data: FakeMaps"} {
		if !strings.Contains(out, want) {
			t.Fatalf("geocode result missing %q:\n%s", want, out)
		}
	}
	if fp.lastQuery != "the coffee house" {
		t.Fatalf("provider query = %q", fp.lastQuery)
	}

	out = mustExec("reverse_geocode", `{"lat":37.422,"lon":-122.0847}`)
	if !strings.Contains(out, "The Coffee House") || !strings.Contains(out, "Data: FakeMaps") {
		t.Fatalf("reverse result = %q", out)
	}
	if fp.lastLat != 37.422 || fp.lastLon != -122.0847 {
		t.Fatalf("reverse point = %v, %v", fp.lastLat, fp.lastLon)
	}

	// Nearby: the second place is ~3.4 km from the query point — the
	// distance line must be present + the map link from the first place
	// (radius 5 km so both fakes survive the exact-radius trim).
	out = mustExec("nearby_places", `{"lat":37.422,"lon":-122.0847,"query":"coffee","radius_m":5000}`)
	if !strings.Contains(out, "away") || !strings.Contains(out, "https://maps.example/1") {
		t.Fatalf("nearby result = %q", out)
	}

	out = mustExec("route", `{"origin":"37.422,-122.0847","destination":"The campus","travel_mode":"driving"}`)
	for _, want := range []string{"12.4 km", "15 min", "Data: FakeMaps"} {
		if !strings.Contains(out, want) {
			t.Fatalf("route result missing %q:\n%s", want, out)
		}
	}
	// Walking carries the docs-mandated beta note.
	out = mustExec("route", `{"origin":"A","destination":"B","travel_mode":"walking"}`)
	if !strings.Contains(out, "beta") {
		t.Fatalf("walking route must carry the beta note:\n%s", out)
	}
}

// TestGeoQuota — the fail-closed quota gate: a Refuse verdict is the
// result (the provider is NEVER called — no API call, nothing billed); a
// Warn verdict proceeds with a usage line on the success result.
func TestGeoQuota(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	setGeoLive(a, config.Geo{Enabled: true, Provider: "google", APIKey: "k"})

	fp := &fakeGeoProvider{places: []geo.Place{{Address: "A", Lat: 1, Lon: 2}}}
	orig := newGeoProvider
	newGeoProvider = func(config.Geo, geo.QuotaCounter) geo.Provider { return fp }
	defer func() { newGeoProvider = orig }()

	refuse := geo.QuotaInfo{State: geo.QuotaRefuse, Detail: "the free tier is exhausted this month (10000/10000)"}
	fp.quota = &refuse
	tl, _ := a.tools.Get("geocode")
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"query":"x"}`))
	if err != nil {
		t.Fatalf("refuse must be a result, not an error: %v", err)
	}
	if fp.calls != 0 {
		t.Fatalf("a Refuse must not call the provider (calls = %d)", fp.calls)
	}
	if !strings.Contains(out, "exhausted this month") || !strings.Contains(out, "No API call was made") {
		t.Fatalf("refuse result = %q", out)
	}
	if strings.Contains(out, "Data: FakeMaps") {
		t.Fatalf("a refusal carries no provider data, so no attribution: %q", out)
	}

	warn := geo.QuotaInfo{State: geo.QuotaWarn, Detail: "geocoding 9200/10000 this month"}
	fp.quota = &warn
	out, err = tl.Execute(context.Background(), "u1", json.RawMessage(`{"query":"x"}`))
	if err != nil {
		t.Fatalf("warn must proceed: %v", err)
	}
	if !strings.Contains(out, "usage: geocoding 9200/10000") || !strings.Contains(out, "Data: FakeMaps") {
		t.Fatalf("warn result = %q", out)
	}
}

// TestGeoArgValidation — the argument contract: blank query, missing or
// out-of-range coordinates, a malformed region, and an unknown travel_mode
// are all RESULTS (the model fixes its call), never turn errors, and the
// provider is never called.
func TestGeoArgValidation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	setGeoLive(a, config.Geo{Enabled: true, Provider: "nominatim"})

	fp := &fakeGeoProvider{}
	orig := newGeoProvider
	newGeoProvider = func(config.Geo, geo.QuotaCounter) geo.Provider { return fp }
	defer func() { newGeoProvider = orig }()

	cases := []struct {
		tool, args string
	}{
		{"geocode", `{"query":"   "}`},
		{"geocode", `{"query":"x","region":"37.4"}`},
		{"geocode", `{"query":"x","region":"999,0"}`},
		{"geocode", `{`},
		{"reverse_geocode", `{"lat":37.4}`},
		{"reverse_geocode", `{"lat":999,"lon":-122}`},
		{"nearby_places", `{"lat":37.4,"lon":-122,"query":"  "}`},
		{"route", `{"origin":"  "}`},
		{"route", `{"origin":"a","destination":"b","travel_mode":"flying"}`},
	}
	for _, c := range cases {
		tl, ok := a.tools.Get(c.tool)
		if !ok {
			t.Fatalf("%s must resolve", c.tool)
		}
		out, err := tl.Execute(context.Background(), "u1", json.RawMessage(c.args))
		if err != nil {
			t.Fatalf("%s(%s): a bad argument must be a result, not an error: %v", c.tool, c.args, err)
		}
		if strings.Contains(out, "Data: FakeMaps") {
			t.Fatalf("%s(%s): a validation failure must not call the provider:\n%s", c.tool, c.args, out)
		}
	}
	if fp.calls != 0 {
		t.Fatalf("validation failures must never reach the provider (calls = %d)", fp.calls)
	}
}

// TestGeoQuotaLedgerWiring — the agent passes its wired quota ledger
// (SetQuotaCounter — the server's S2 counter) into the provider factory:
// the persisted paid-tier boundary reaches the provider that needs it.
func TestGeoQuotaLedgerWiring(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	setGeoLive(a, config.Geo{Enabled: true, Provider: "google", APIKey: "k"})

	fp := &fakeGeoProvider{}
	fc := newTestQuotaCounter()
	a.SetQuotaCounter(fc)
	var got geo.QuotaCounter
	orig := newGeoProvider
	newGeoProvider = func(cfg config.Geo, c geo.QuotaCounter) geo.Provider {
		got = c
		return fp
	}
	defer func() { newGeoProvider = orig }()

	tl, _ := a.tools.Get("geocode")
	if _, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"query":"x"}`)); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got == nil {
		t.Fatal("the wired quota ledger must reach the provider factory")
	}
	if n, _ := got.Count("geocoding", "2026-11"); n != 0 {
		t.Fatalf("the ledger reached must be the agent's wired one (count = %d)", n)
	}
}

// TestGeoNearbyOrderAndRadius — the executor (1) trims results to the
// exact radius (the provider's location constraint is a bounding box whose
// corners run ~41% past the radius) and (2) orders what remains
// nearest-first: the provider's relevance ranking is not the nearby
// contract (a 1 km search returned distances 1.9, 1.5, 4.3, 4.0, 1.5 km —
// unsorted). A stable sort keeps the provider's order on exact ties.
func TestGeoNearbyOrderAndRadius(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	setGeoLive(a, config.Geo{Enabled: true, Provider: "google", APIKey: "k"})

	// ref point (37.422, -122.0847); the fake returns them far-to-near
	// (same meridian — the distance is latitude only): A ≈ 0.5 km,
	// B ≈ 0.12 km, C ≈ 2.0 km, Delta ≈ 6.0 km (outside the 5 km radius —
	// a bounding box would still contain it, so it must be trimmed).
	fp := &fakeGeoProvider{
		places: []geo.Place{
			{Name: "Alpha Mid", Lat: 37.4266, Lon: -122.0847},
			{Name: "Beta Near", Lat: 37.4231, Lon: -122.0847},
			{Name: "Gamma Far", Lat: 37.4401, Lon: -122.0847},
			{Name: "Delta Out", Lat: 37.4760, Lon: -122.0847},
		},
	}
	orig := newGeoProvider
	newGeoProvider = func(config.Geo, geo.QuotaCounter) geo.Provider { return fp }
	defer func() { newGeoProvider = orig }()

	tl, ok := a.tools.Get("nearby_places")
	if !ok {
		t.Fatal("nearby_places must resolve")
	}
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"lat":37.422,"lon":-122.0847,"query":"coffee","radius_m":5000,"limit":4}`))
	if err != nil {
		t.Fatalf("nearby_places: %v", err)
	}
	if strings.Contains(out, "Delta Out") {
		t.Fatalf("a place ~6 km out must be trimmed from a 5 km search:\n%s", out)
	}
	iBeta, iAlpha, iGamma := strings.Index(out, "Beta Near"), strings.Index(out, "Alpha Mid"), strings.Index(out, "Gamma Far")
	if !(iBeta >= 0 && iBeta < iAlpha && iAlpha < iGamma) {
		t.Fatalf("nearby results must be nearest-first:\n%s", out)
	}
}
