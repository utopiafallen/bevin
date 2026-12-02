//go:build windows

package sandbox

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/Microsoft/hcsshim/hcn"
)

// Container networking (the fix for the process-isolated container being
// offline).
//
// A process-isolated (WCOW) container created with a plain HCS v2 document
// and NO Networking field ends up with ZERO network adapters — not even
// loopback (verified live, 2026-12-02: `ipconfig` in the container lists
// nothing; raw TCP to a hardcoded IP fails; DNS has no servers). HCS gives
// the container process an empty HCN namespace by default, which is no
// network at all.
//
// The standard Windows-container internet path (what containerd/moby's
// lxcgw does) is an HCN NAT endpoint: a NAT network + a NAT endpoint on it,
// in a host namespace; the container's processes are attached to that
// namespace (the HCS document's Container.Networking.Namespace), so their
// traffic is NATed through the host — full internet + the host's DNS.
//
// Lifecycle: created ONCE per container (by deterministic name, so a
// recreate reuses it), the ids persisted in state.json (next to the scratch
// baseline) so a bevin restart re-attaches the SAME networking instead of
// leaking new HCN resources, and deleted on Remove.

// natSubnet is the container's NAT address space. Each container has its
// OWN NAT network (a separate L2 domain), so the fixed prefix never
// conflicts across containers; HCN auto-assigns the endpoint an address
// from it.
const natSubnetPrefix = "172.68.0.0/16"

// natGateway is the NAT network's default gateway (the host-side NAT
// address — HCN reserves it for the network, so an auto-assigned endpoint
// never takes it). It is the subnet's 0.0.0.0/0 route's NextHop; hcsshim's
// Create() validates this client-side — a prefixed subnet without a
// default route is a "no default gateway" error that breaks container
// startup (the 2026-12-02 netfix).
const natGateway = "172.68.0.1"

// natNetworkName / natEndpointName are the deterministic HCN resource names
// for a container's networking (a recreate reuses them).
func (b *windowsBackend) natNetworkName(handle string) string { return "bevin-" + handle + "-net" }
func (b *windowsBackend) natEndpointName(handle string) string {
	return "bevin-" + handle + "-ep"
}

// natNetworkSpec builds the container's NAT network definition. A named
// function so the shape is unit-testable: hcsshim's Create() validates it
// client-side (a prefixed subnet must carry a default route with a
// NextHop — without one, network creation fails with "no default gateway"
// and the container never starts). The route's NextHop is the network's
// gateway; HCN keeps it for the host-side NAT interface and auto-assigns
// the endpoint a different address from the same subnet.
func natNetworkSpec(name string) *hcn.HostComputeNetwork {
	return &hcn.HostComputeNetwork{
		Name: name,
		Type: hcn.NAT,
		Ipams: []hcn.Ipam{{
			Type: "Static",
			Subnets: []hcn.Subnet{{
				IpAddressPrefix: natSubnetPrefix,
				Routes: []hcn.Route{{
					NextHop:           natGateway,
					DestinationPrefix: "0.0.0.0/0",
				}},
			}},
		}},
	}
}

// loadNetState / saveNetState read + write the networking ids from the
// per-user state.json (the same file the scratch baseline lives in). A
// missing/corrupt file yields an empty netState (the caller creates fresh).
func (b *windowsBackend) loadNetState(handle string) windowsState {
	var st windowsState
	if data, err := os.ReadFile(b.statePath(handle)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func (b *windowsBackend) saveNetState(handle string, st windowsState) {
	if data, err := json.Marshal(st); err == nil {
		_ = os.WriteFile(b.statePath(handle), data, 0o600)
	}
}

// setupNetwork returns the container's HCN networking ids (the NAT network,
// the NAT endpoint, and the host namespace the endpoint is attached to),
// creating anything missing. It is idempotent: a re-attach (a bevin
// restart, a Restart) reuses the persisted ids when the resources still
// exist, and recreates only what is gone. The namespace id is what the HCS
// document's Container.Networking.Namespace carries.
func (b *windowsBackend) setupNetwork(handle string) (networkID, endpointID, namespaceID string, err error) {
	st := b.loadNetState(handle)

	// 1. The NAT network (deterministic name). Reuse when it still exists;
	// otherwise create it.
	if st.NetNetworkID != "" {
		if _, e := hcn.GetNetworkByID(st.NetNetworkID); e == nil {
			networkID = st.NetNetworkID
		}
	}
	if networkID == "" {
		net := natNetworkSpec(b.natNetworkName(handle))
		created, e := net.Create()
		if e != nil {
			// A same-name network may already exist (a prior run
			// created it but did not record the id) — reuse it.
			if byName, ge := hcn.GetNetworkByName(b.natNetworkName(handle)); ge == nil {
				networkID = byName.Id
			} else {
				return "", "", "", fmt.Errorf("creating the container's NAT network failed: %w", e)
			}
		} else {
			networkID = created.Id
		}
	}

	// 2. The NAT endpoint on that network (deterministic name). Reuse when
	// it still exists; otherwise create it.
	if st.NetEndpointID != "" {
		if _, e := hcn.GetEndpointByID(st.NetEndpointID); e == nil {
			endpointID = st.NetEndpointID
		}
	}
	if endpointID == "" {
		ep := &hcn.HostComputeEndpoint{
			Name:               b.natEndpointName(handle),
			HostComputeNetwork: networkID,
		}
		created, e := ep.Create()
		if e != nil {
			if byName, ge := hcn.GetEndpointByName(b.natEndpointName(handle)); ge == nil {
				endpointID = byName.Id
			} else {
				return "", "", "", fmt.Errorf("creating the container's NAT endpoint failed: %w", e)
			}
		} else {
			endpointID = created.Id
		}
	}

	// 3. The host namespace. Reuse when it still exists; otherwise create
	// it fresh (namespaces are per-container, created new each time the
	// networking is (re)established — a Stop/Restart does not recreate
	// networking, so there is no leak on the re-attach path).
	if st.NetNamespaceID != "" {
		if _, e := hcn.GetNamespaceByID(st.NetNamespaceID); e == nil {
			namespaceID = st.NetNamespaceID
		}
	}
	if namespaceID == "" {
		ns := hcn.NewNamespace(hcn.NamespaceTypeHost)
		created, e := ns.Create()
		if e != nil {
			return "", "", "", fmt.Errorf("creating the container's network namespace failed: %w", e)
		}
		namespaceID = created.Id
	}

	// 4. Attach the endpoint to the namespace (idempotent — an already-
	// attached endpoint is a no-op success; a fresh namespace needs it).
	if e := epAttach(endpointID, namespaceID); e != nil {
		return "", "", "", fmt.Errorf("attaching the NAT endpoint to the namespace failed: %w", e)
	}

	// Persist the ids (a bevin restart reuses them — no HCN leak).
	st.NetNetworkID = networkID
	st.NetEndpointID = endpointID
	st.NetNamespaceID = namespaceID
	b.saveNetState(handle, st)

	return networkID, endpointID, namespaceID, nil
}

// epAttach attaches an HCN endpoint to a namespace, idempotently: it
// detaches first (tolerating the fresh-namespace / not-a-member case) and
// then adds fresh — so it works whether the endpoint is already attached
// (the bevin-restart reuse path), was detached (a crash mid-op), or the
// namespace is brand new. A bare AddNamespaceEndpoint would fail on the
// already-attached case (hcsshim's own flow never hits it — it always
// creates a fresh namespace).
func epAttach(endpointID, namespaceID string) error {
	_ = hcn.RemoveNamespaceEndpoint(namespaceID, endpointID)
	return hcn.AddNamespaceEndpoint(namespaceID, endpointID)
}

// teardownNetwork releases the container's HCN networking (Remove — the
// per-user sandbox dir is deleted afterwards). It detaches + deletes the
// endpoint, then the namespace, then the network, and clears the persisted
// ids. Tolerant: each resource may already be gone (a crashed bevin, a
// host reboot) — a missing resource is not an error.
func (b *windowsBackend) teardownNetwork(handle string) {
	st := b.loadNetState(handle)
	if st.NetEndpointID != "" && st.NetNamespaceID != "" {
		_ = hcn.RemoveNamespaceEndpoint(st.NetNamespaceID, st.NetEndpointID)
	}
	if st.NetEndpointID != "" {
		if ep, e := hcn.GetEndpointByID(st.NetEndpointID); e == nil {
			_ = ep.Delete()
		}
	}
	if st.NetNamespaceID != "" {
		if ns, e := hcn.GetNamespaceByID(st.NetNamespaceID); e == nil {
			_ = ns.Delete()
		}
	}
	if st.NetNetworkID != "" {
		if net, e := hcn.GetNetworkByID(st.NetNetworkID); e == nil {
			_ = net.Delete()
		}
	}
	// Clear the persisted ids (the sandbox dir is removed after this).
	st.NetNetworkID, st.NetEndpointID, st.NetNamespaceID = "", "", ""
	b.saveNetState(handle, st)
}
