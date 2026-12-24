// devices.go — the service's device views (the REST + agent-bridge data
// plane): a user's devices with their live-session state folded in (the
// store row + the hub's presence), the per-capability command timeout
// policy, and the node's result→wake glue already on the Service.

package nodes

import (
	"time"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// DeviceView is one device in the user's device list (the devices page +
// the agent's devices tool render from the same shape).
type DeviceView struct {
	Name         string              `json:"name"`
	ID           string              `json:"id"`
	OS           string              `json:"os"`
	Caps         []string            `json:"caps"`
	Online       bool                `json:"online"`
	LastSeen     string              `json:"last_seen"`
	Created      string              `json:"created_at"`
	Version      string              `json:"version,omitempty"`       // the node binary's reported version (blank offline / pre-0.2 nodes)
	Arch         string              `json:"arch,omitempty"`          // the node's reported GOARCH (blank on pre-0.3 nodes)
	ReportedCaps []string            `json:"reported_caps,omitempty"` // caps the running binary reports implementing (hello claim — delta vs Caps = newly available)
	Presence     *nodeproto.Presence `json:"presence,omitempty"`
}

// Devices returns the user's paired devices (store rows) with the hub's
// live state folded in (online + the last presence snapshot). Revoked
// nodes are excluded (the list is "what I can drive right now").
func (s *Service) Devices(handle string) ([]DeviceView, error) {
	rows, err := s.srv.ListNodes(handle)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceView, 0, len(rows))
	for _, n := range rows {
		if n.Status != "paired" {
			continue
		}
		p := s.hub.Snapshot(n.ID)
		v := DeviceView{
			Name:         n.Name,
			ID:           n.ID,
			OS:           n.OS,
			Caps:         n.Caps,
			Online:       p.Online,
			LastSeen:     p.LastSeen,
			Created:      n.CreatedAt,
			Version:      p.Version,
			Arch:         p.Arch,
			ReportedCaps: p.Caps,
			Presence:     p.At,
		}
		if v.LastSeen == "" {
			v.LastSeen = n.LastSeen // the row's stamp (a never-seen offline node)
		}
		out = append(out, v)
	}
	return out, nil
}

// defaultCapTimeout is the server's per-capability command timeout (the
// agent passes 0 = "server default" — the policy lives here, not in the
// model's tools).
func defaultCapTimeout(cap string) time.Duration {
	switch cap {
	case "app":
		// A connector capability can be a long job (a render kick, a
		// build) — the connector reports progress as a job event; the
		// command itself gets the widest bound.
		return 120 * time.Second
	case "screen", "launch", "file":
		return 30 * time.Second
	default:
		// status, shortcuts — cheap local reads.
		return 15 * time.Second
	}
}
