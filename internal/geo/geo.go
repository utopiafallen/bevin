// Package geo is the mapping/geocoding backend for the agent's geo tools
// (geocode, reverse_geocode, nearby_places, route).
//
// The tools (internal/agent) are PROVIDER-AGNOSTIC by design (user
// directive: the implementation must support swapping out the provider):
// each tool reads the admin's provider choice from the live config,
// resolves a Provider here, and formats the provider-neutral results — no
// vendor's API shape leaks into the tool. Adding a maps provider = a new
// Provider implementation + a registry entry in New/Providers; the tools,
// the config schema, and the admin UI don't change (the same "no vendor
// if/else in the harness" rule internal/websearch follows).
//
// Provider implementations must pass the conformance suite
// (RunConformance, conformance_test.go): a provider that passes it is
// swappable by config alone (the design log's GEO GROUNDING section,
// 2026-11-29).
package geo

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// The tool names the executors register (Capabilities is keyed by these).
const (
	ToolGeocode      = "geocode"
	ToolReverse      = "reverse_geocode"
	ToolNearbyPlaces = "nearby_places"
	ToolRoute        = "route"
)

// The neutral travel modes (the model-facing names; each provider maps
// them onto its API's modes — a provider that can't serve a mode doesn't
// claim it, and the tool clamps with a loud note instead of guessing).
const (
	ModeDriving   = "driving"
	ModeWalking   = "walking"
	ModeBicycling = "bicycling"
	ModeTransit   = "transit"
)

// Point is a WGS84 location (degrees).
type Point struct {
	Lat float64
	Lon float64
}

// Bias constrains a geocode query to an area (a point + radius in meters;
// the provider shapes it to its API — a rectangle for Google, a viewbox
// for Nominatim).
type Bias struct {
	Point   Point
	RadiusM int
}

// RouteEnd is a route endpoint: exact coordinates (Point set — preferred
// when the model has them, e.g. from a shared-location attachment) or an
// address string (the provider geocodes it server-side — Google's Routes
// API does; the coordinates may differ slightly from a Geocoding call,
// the docs note).
type RouteEnd struct {
	Point   *Point
	Address string
}

// Place is one resolved location, provider-neutral: what every maps
// backend can give bevin — a name (when it has one), a formatted address
// (when it has one), coordinates, and a deep link to the spot. A provider
// that can't fill a field leaves it empty.
type Place struct {
	// Name is the place's human name when it has one (a POI's display
	// name). A pure address geocode may have no distinct name — then
	// Address carries the whole string.
	Name string
	// Address is the formatted address ("").
	Address string
	// Lat/Lon are WGS84 degrees (0,0 = unknown).
	Lat float64
	Lon float64
	// MapURL is the deep link to the spot ("" if the provider can't
	// build one) — the visual affordance in place of a rendered map.
	MapURL string
}

// RouteResult is one provider-neutral route summary (v1: distance +
// duration — no polyline, no steps, no legs).
type RouteResult struct {
	DistanceM  int64
	Duration   time.Duration
	TravelMode string // the neutral mode actually used ("driving"…)
}

// QuotaState is one provider's verdict for a call about to be made (the
// fail-closed quota enforcement — user directive 2026-11-29: each
// provider tracks its own throttling/limit requirements and a call close
// to a usage limit or one that would cross into a paid tier FAILS the
// operation — the refusal is a tool result the model relays, never a
// silent bill).
type QuotaState int

const (
	QuotaOK     QuotaState = iota // proceed
	QuotaWarn                     // proceed; the result carries Detail (a usage line)
	QuotaRefuse                   // do NOT call the API; the result IS Detail
)

// QuotaInfo is one CheckQuota verdict.
type QuotaInfo struct {
	State  QuotaState
	Detail string // the usage line (Warn) or the refusal text (Refuse)
}

// QuotaCounter persists a provider's per-(sku, period) call count (the
// fail-closed paid-tier boundary must survive a restart — usage METADATA,
// never provider content, so the no-caching constraint is untouched). The
// server wires the ServerStore-backed counter; nil degrades to
// in-memory (tests / single process — a restart then resets the count).
type QuotaCounter interface {
	Count(sku, periodKey string) (int, error)
	Inc(sku, periodKey string) error
}

// Config is one maps provider's admin-entered settings (the [tools.geo]
// area of server.toml; the same flat shape for every provider — adding a
// deployment shape never changes the schema).
type Config struct {
	// APIKey is the provider's key ("" for keyless providers like
	// Nominatim).
	APIKey string
	// BaseURL overrides the provider's endpoint host: a self-hosted
	// instance (e.g. a loopback Nominatim sidecar) or a test server.
	// "" = the provider's public default.
	BaseURL string
	// Counter is the persisted quota ledger (nil = in-memory fallback).
	Counter QuotaCounter
}

// Provider is one maps backend behind the geo tools. The interface is
// capability-shaped, not vendor-shaped: every provider maps its API onto
// the neutral types above, and Capabilities() says which tools it can
// serve — a turn never offers a tool its live provider can't do (the wire
// list is filtered per turn by it).
type Provider interface {
	// Name is the provider's config name (what the admin config stores:
	// "google", "nominatim").
	Name() string
	// Capabilities reports which tool names (the Tool* consts) this
	// provider serves.
	Capabilities() map[string]bool
	// Geocode resolves a place name/address to locations, most specific
	// first (a nil bias = unconstrained).
	Geocode(ctx context.Context, query string, bias *Bias) ([]Place, error)
	// Reverse resolves a location to addresses, most specific first.
	Reverse(ctx context.Context, at Point) ([]Place, error)
	// Nearby finds places matching query within radiusM of at (limit is
	// the result cap the provider clamps to its API's own).
	Nearby(ctx context.Context, query string, at Point, radiusM, limit int) ([]Place, error)
	// Route summarizes the route from origin to destination by mode (the
	// neutral mode names above). Each endpoint is coordinates or an
	// address string (RouteEnd).
	Route(ctx context.Context, origin, dest RouteEnd, mode string) (*RouteResult, error)
	// CheckQuota is the fail-closed pre-call quota verdict for one tool
	// (the executor refuses the call on QuotaRefuse and appends Detail
	// on QuotaWarn — before any API request is made).
	CheckQuota(tool string) QuotaInfo
	// Attribution is the data-source line the tool appends to every
	// result (ToS-mandated for Google; the ODbL credit for the OSM
	// stack).
	Attribution() string
	// LinkURL is the map deep link for a point (provider-owned, so the
	// link always matches the data source: Google → maps.google.com,
	// OSM-stack → openstreetmap.org).
	LinkURL(at Point) string
}

// New resolves a provider by its config name, built with the admin's
// settings (providers are stateless apart from the quota ledger, so the
// build is cheap — the tool re-resolves from LIVE config on every call,
// which is what makes an admin key edit apply from the next call with no
// cache to invalidate). An unknown name is an error (config.Validate
// already rejects one while geo is enabled — this is the runtime's
// defensive twin: a turn must not crash on a config anomaly).
func New(name string, cfg Config) (Provider, error) {
	switch name {
	case "google":
		return newGoogle(cfg), nil
	case "nominatim":
		return newNominatim(cfg), nil
	default:
		return nil, fmt.Errorf("unknown geo provider %q (this build knows: %s)", name, strings.Join(Providers(), ", "))
	}
}

// Providers lists the provider names this build knows. It is the source
// of truth for the admin UI's provider select (like the search-provider
// registry: the UI never hardcodes the list).
func Providers() []string {
	return []string{"google", "nominatim"}
}
