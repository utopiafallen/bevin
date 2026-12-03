//go:build windows

package sandbox

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Microsoft/hcsshim/hcn"
)

// The NAT network's shape must satisfy hcsshim's client-side Create()
// validation (hcnnetwork.go): every subnet with an address prefix needs
// at least one route with a non-empty NextHop, and one of them must be
// the default route (0.0.0.0/0) — otherwise network creation fails with
// "no default gateway" and container startup breaks (the 2026-12-02
// netfix: the first shipped spec had no routes at all).
func TestNatNetworkSpecSatisfiesHcsshimValidation(t *testing.T) {
	net := natNetworkSpec("bevin-test-net")
	if net.Type != "NAT" {
		t.Fatalf("network type = %q, want NAT", net.Type)
	}
	if len(net.Ipams) != 1 || len(net.Ipams[0].Subnets) != 1 {
		t.Fatalf("network = %+v, want one ipam with one subnet", net)
	}
	sub := net.Ipams[0].Subnets[0]
	if sub.IpAddressPrefix == "" {
		t.Fatalf("subnet has no address prefix")
	}
	hasDefault := false
	for _, r := range sub.Routes {
		if r.NextHop == "" {
			t.Fatalf("route with empty NextHop: %+v (hcsshim rejects it: 'no gateway specified')", r)
		}
		if r.DestinationPrefix == "0.0.0.0/0" {
			hasDefault = true
		}
	}
	if !hasDefault {
		t.Fatalf("no default route (0.0.0.0/0) on the subnet — hcsshim's Create() rejects the network: %+v", sub)
	}
}

// The 2026-12-03 live bug ("hcnCreateEndpoint ... Unspecified error
// (0x80004005)"): the spec structs were sent with a zero SchemaVersion,
// which Go marshals to {"Major":0,"Minor":0} (omitempty does not skip
// structs). HNS parses a zero schema as the legacy V1 schema, where
// "Ipams"/"HostComputeNetwork" do not exist (V1: "Subnets"/
// "VirtualNetwork") — the objects silently lost their entire spec: the
// NAT network was created WITHOUT subnets and every endpoint creation on
// it died with a bare E_FAIL. Pin the V2 schema on the wire and assert
// it: a spec that marshals a zero schema is broken by construction.
func TestNatNetworkSpecPinsV2Schema(t *testing.T) {
	b, err := json.Marshal(natNetworkSpec("bevin-test-net"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	js := string(b)
	if !strings.Contains(js, `"SchemaVersion":{"Major":2,"Minor":0}`) {
		t.Fatalf("network JSON does not pin the V2 schema (HNS parses a zero schema as V1 and drops the spec): %s", js)
	}
	if strings.Contains(js, `"SchemaVersion":{"Major":0,"Minor":0}`) || strings.Contains(js, `"SchemaVersion":{}`) {
		t.Fatalf("network JSON carries a zero schema version: %s", js)
	}
	// A zero MacPool ({}) cannot assign an endpoint a MAC — the range
	// must be present on the wire.
	var net hcn.HostComputeNetwork
	if err := json.Unmarshal(b, &net); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(net.MacPool.Ranges) != 1 || net.MacPool.Ranges[0].StartMacAddress == "" || net.MacPool.Ranges[0].EndMacAddress == "" {
		t.Fatalf("network has no usable MAC pool (endpoint creation needs one): %+v", net.MacPool)
	}
}

func TestNatEndpointSpecPinsV2Schema(t *testing.T) {
	b, err := json.Marshal(natEndpointSpec("bevin-test-ep", "11111111-2222-3333-4444-555555555555"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	js := string(b)
	if !strings.Contains(js, `"HostComputeNetwork":"11111111-2222-3333-4444-555555555555"`) {
		t.Fatalf("endpoint JSON must name the V2 network field (V1's \"VirtualNetwork\" is ignored): %s", js)
	}
	if !strings.Contains(js, `"SchemaVersion":{"Major":2,"Minor":0}`) {
		t.Fatalf("endpoint JSON does not pin the V2 schema: %s", js)
	}
}

// natNetworkSpecOK gates network REUSE: a live network that lost its spec
// (the zero-schema V1 parse: no subnets) or never had the right one must
// be rejected and rebuilt, not reused.
func TestNatNetworkSpecOK(t *testing.T) {
	healthy := natNetworkSpec("bevin-test-net")
	healthy.Id = "abc"
	if !natNetworkSpecOK(healthy) {
		t.Fatalf("the shipped spec must pass its own health check: %+v", healthy)
	}

	cases := []struct {
		name string
		mut  func(*hcn.HostComputeNetwork)
		want bool
	}{
		{"healthy", func(n *hcn.HostComputeNetwork) {}, true},
		// The 2026-12-03 broken state: V1 parse dropped "Ipams".
		{"no ipams", func(n *hcn.HostComputeNetwork) { n.Ipams = nil }, false},
		{"no subnets", func(n *hcn.HostComputeNetwork) { n.Ipams[0].Subnets = nil }, false},
		{"wrong prefix", func(n *hcn.HostComputeNetwork) { n.Ipams[0].Subnets[0].IpAddressPrefix = "10.0.0.0/8" }, false},
		// Routes are NOT part of the check (HNS may not echo them back —
		// a strict check would rebuild a healthy network on every start).
		{"routes dropped by the query", func(n *hcn.HostComputeNetwork) { n.Ipams[0].Subnets[0].Routes = nil }, true},
		{"wrong type", func(n *hcn.HostComputeNetwork) { n.Type = hcn.Private }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A fresh spec per case: the healthy spec's slices are shared,
			// so a copy-then-mutate would leak between cases.
			n := natNetworkSpec("bevin-test-net")
			tc.mut(n)
			if got := natNetworkSpecOK(n); got != tc.want {
				t.Fatalf("natNetworkSpecOK = %v, want %v (spec %+v)", got, tc.want, n)
			}
		})
	}
}
