package node

import (
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/store"
	"github.com/NetSepio/erebrus/internal/wg"
)

// ProbePeerPrefix marks the gateway's traffic-probe peers (I7): "probe-"
// followed by a UUID. They are not VPN clients, so they stay out of peer
// counts, connected counts, usage reports and resync deletes.
const ProbePeerPrefix = "probe-"

// IsProbePeer reports whether id names a gateway probe peer.
func IsProbePeer(id string) bool { return strings.HasPrefix(id, ProbePeerPrefix) }

// clientPeers drops probe peers.
func clientPeers(peers []*store.Peer) []*store.Peer {
	out := make([]*store.Peer, 0, len(peers))
	for _, p := range peers {
		if !IsProbePeer(p.ID) {
			out = append(out, p)
		}
	}
	return out
}

// connectedWindow matches the device-level count: a handshake in the last
// three minutes.
const connectedWindow = 3 * time.Minute

// clientConnected counts client peers with a recent handshake. probeKeys are
// the WireGuard keys of probe peers.
func clientConnected(transfers []wg.PeerTransfer, probeKeys map[string]bool, now time.Time) int {
	cutoff := now.Add(-connectedWindow).Unix()
	n := 0
	for _, t := range transfers {
		if t.LastHandshake > cutoff && !probeKeys[t.WGPublicKey] {
			n++
		}
	}
	return n
}

func probeKeys(peers []*store.Peer) map[string]bool {
	keys := map[string]bool{}
	for _, p := range peers {
		if IsProbePeer(p.ID) {
			keys[p.WGPublicKey] = true
		}
	}
	return keys
}
