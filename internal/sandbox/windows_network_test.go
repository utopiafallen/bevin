//go:build windows

package sandbox

import "testing"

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
