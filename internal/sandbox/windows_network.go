//go:build windows

package sandbox

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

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

// natSchema pins the HNS V2 API schema on every object we create. This
// matters: a zero-valued SchemaVersion marshals to
// {"Major":0,"Minor":0} (Go's omitempty does not skip structs), and HNS
// parses an unknown/zero schema as the LEGACY V1 schema — where
// "Ipams"/"HostComputeNetwork" do not exist (V1 uses "Subnets"/
// "VirtualNetwork"). An object with a zero schema therefore silently
// loses its entire spec: the NAT network is created with NO subnets, and
// hcnCreateEndpoint on such a network dies with a bare
// "Unspecified error (0x80004005)" E_FAIL (the 2026-12-03 live report).
// hcsshim's own NewNamespace already pins {2,0}; pin it on the network and
// endpoint too (hcsshim's test suite does the same).
var natSchema = hcn.SchemaVersion{Major: 2, Minor: 0}

// natMacPool is the range HNS assigns endpoint MAC addresses from. A NAT
// network with an empty MacPool ({} — the zero value, which omitempty
// also cannot skip) cannot hand an endpoint a MAC; NAT networks are
// separate L2 domains, so the same range may be shared across containers
// (like the subnet prefix).
const (
	natMacStart = "00-15-5D-52-C0-00"
	natMacEnd   = "00-15-5D-52-C0-0F"
)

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
// and the container never starts), and the spec must pin the V2 schema + a
// real MAC pool or HNS silently drops it (natSchema / natMacPool). The
// route's NextHop is the network's gateway; HCN keeps it for the host-side
// NAT interface and auto-assigns the endpoint a different address from the
// same subnet.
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
		MacPool: hcn.MacPool{Ranges: []hcn.MacRange{{
			StartMacAddress: natMacStart,
			EndMacAddress:   natMacEnd,
		}}},
		SchemaVersion: natSchema,
	}
}

// natEndpointSpec builds the container's NAT endpoint definition (on the
// network identified by networkID). Same V2-schema pin as the network.
func natEndpointSpec(name, networkID string) *hcn.HostComputeEndpoint {
	return &hcn.HostComputeEndpoint{
		Name:               name,
		HostComputeNetwork: networkID,
		SchemaVersion:      natSchema,
	}
}

// natNetworkSpecOK reports whether a live HNS network can host this
// container's endpoint. The deciding invariant is the SUBNET: a network
// HNS parsed with the legacy schema (a zero SchemaVersion — see natSchema)
// comes back with NO subnets at all ("Ipams" was silently dropped), and a
// subnet-less NAT network rejects every endpoint with a bare E_FAIL. A
// network that carries our 172.68.0.0/16 subnet is reusable.
//
// The check is deliberately NOT stricter (e.g. requiring the default
// route): hcsshim's client-side validation already guarantees a default
// route before anything is sent, and HNS's property query may not echo
// routes back verbatim — a too-strict check would false-fail a healthy
// network and rebuild it on every start. (A network that has our subnet
// yet still refuses endpoints is caught by setupNetwork's last-resort
// rebuild.)
func natNetworkSpecOK(net *hcn.HostComputeNetwork) bool {
	if net.Type != hcn.NAT {
		return false
	}
	for _, ipam := range net.Ipams {
		for _, sn := range ipam.Subnets {
			if sn.IpAddressPrefix == natSubnetPrefix {
				return true
			}
		}
	}
	return false
}

// deleteNetworkWithContents removes an HCN network and everything attached
// to it (its endpoints first, then the network). Tolerant: HNS state from
// a crashed run may be half-gone — a step's failure is not fatal (the
// caller proceeds to a fresh create).
func deleteNetworkWithContents(networkID string) {
	eps, e := hcn.ListEndpointsOfNetwork(networkID)
	if e != nil {
		fmt.Fprintf(os.Stderr, "bevin: sandbox: listing endpoints of NAT network %s: %v\n", networkID, e)
	}
	for _, ep := range eps {
		if e := ep.Delete(); e != nil {
			fmt.Fprintf(os.Stderr, "bevin: sandbox: deleting endpoint %s of NAT network %s: %v\n", ep.Name, networkID, e)
		}
	}
	if net, e := hcn.GetNetworkByID(networkID); e == nil {
		if e := net.Delete(); e != nil {
			fmt.Fprintf(os.Stderr, "bevin: sandbox: deleting NAT network %s: %v\n", networkID, e)
		}
	}
}

// ensureNATNetwork returns the id of a NAT network that is VERIFIED to
// carry the required spec (natNetworkSpecOK). It reuses the persisted
// network when it still exists AND is healthy; a broken same-name or
// same-id network (a stale artifact of an older bevin) is deleted and the
// network created fresh. This is the self-heal for hosts whose network was
// created before the V2 schema pin (such a network has no subnets and
// rejects every endpoint with a bare E_FAIL).
func (b *windowsBackend) ensureNATNetwork(handle string, st *windowsState) (string, error) {
	name := b.natNetworkName(handle)

	// 1. Reuse the persisted network when it is still there and healthy.
	if st.NetNetworkID != "" {
		if net, e := hcn.GetNetworkByID(st.NetNetworkID); e == nil {
			if natNetworkSpecOK(net) {
				return net.Id, nil
			}
			fmt.Fprintf(os.Stderr, "bevin: sandbox: NAT network %s exists with a broken spec — rebuilding\n", st.NetNetworkID)
			deleteNetworkWithContents(st.NetNetworkID)
			st.NetNetworkID = ""
		}
	}

	// 2. Create the network (or adopt a healthy same-name one).
	created, e := natNetworkSpec(name).Create()
	if e != nil {
		if byName, ge := hcn.GetNetworkByName(name); ge == nil {
			if natNetworkSpecOK(byName) {
				return byName.Id, nil
			}
			fmt.Fprintf(os.Stderr, "bevin: sandbox: NAT network %q exists with a broken spec — rebuilding\n", name)
			deleteNetworkWithContents(byName.Id)
			created, e = natNetworkSpec(name).Create()
		}
	}
	if e != nil {
		return "", fmt.Errorf("creating the container's NAT network failed: %w", e)
	}
	return created.Id, nil
}

// createNATEndpoint creates the container's NAT endpoint on networkID
// (deterministic name) and returns its id. An endpoint with the same name
// on the SAME network (a crashed run left it) is reused. HNS provisions a
// NAT network's engine asynchronously, so a just-created network can
// reject the first endpoint with a bare E_FAIL — retry a few times.
func (b *windowsBackend) createNATEndpoint(handle, networkID string) (string, error) {
	name := b.natEndpointName(handle)
	const attempts = 3
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			time.Sleep(2 * time.Second)
		}
		created, e := natEndpointSpec(name, networkID).Create()
		if e == nil {
			return created.Id, nil
		}
		if byName, ge := hcn.GetEndpointByName(name); ge == nil && byName.HostComputeNetwork == networkID {
			return byName.Id, nil
		}
		lastErr = e
	}
	return "", fmt.Errorf("creating the NAT endpoint failed: %w", lastErr)
}

// setupNetwork returns the container's HCN networking ids (the NAT network,
// the NAT endpoint, and the host namespace the endpoint is attached to),
// creating anything missing. It is idempotent: a re-attach (a bevin
// restart, a Restart) reuses the persisted ids when the resources still
// exist, and recreates only what is gone. A network that passes
// natNetworkSpecOK yet still refuses endpoints is rebuilt ONCE and retried
// (last-resort repair for unknown HNS states). The namespace id is what
// the HCS document's Container.Networking.Namespace carries.
func (b *windowsBackend) setupNetwork(handle string) (networkID, endpointID, namespaceID string, err error) {
	st := b.loadNetState(handle)

	// 1. The NAT network (verified-healthy, see ensureNATNetwork).
	networkID, err = b.ensureNATNetwork(handle, &st)
	if err != nil {
		return "", "", "", err
	}

	// 2. The NAT endpoint on that network.
	endpointID, err = b.createNATEndpoint(handle, networkID)
	if err != nil {
		// The network was spec-healthy but cannot host an endpoint —
		// rebuild it from scratch and try once more. If the old network
		// would not die (HNS refusal), the fresh create reports it.
		fmt.Fprintf(os.Stderr, "bevin: sandbox: NAT network %s cannot host an endpoint — rebuilding: %v\n", networkID, err)
		deleteNetworkWithContents(networkID)
		st.NetNetworkID, st.NetEndpointID = "", ""
		networkID, err = b.ensureNATNetwork(handle, &st)
		if err != nil {
			return "", "", "", fmt.Errorf("rebuilding the container's NAT network failed: %w", err)
		}
		endpointID, err = b.createNATEndpoint(handle, networkID)
		if err != nil {
			return "", "", "", err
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
		deleteNetworkWithContents(st.NetNetworkID)
	}
	// Clear the persisted ids (the sandbox dir is removed after this).
	st.NetNetworkID, st.NetEndpointID, st.NetNamespaceID = "", "", ""
	b.saveNetState(handle, st)
}
