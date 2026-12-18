package nodeapp

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/store"
)

// settingPeerForwardingDecision is the last hello_ack same-tunnel decision.
// It is JSON written when the ack is stored and read before the tunnel starts.
const settingPeerForwardingDecision = "peer_forwarding_decision"

// storedPeerForwarding is the node_settings document. It is the gateway
// decision, not the node's EREBRUS_ACCESS.
type storedPeerForwarding struct {
	Mode       string    `json:"mode,omitempty"`
	Forwarding string    `json:"forwarding,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	FreshUntil time.Time `json:"fresh_until,omitempty"`
}

func (g *gatewayRuntime) persistPeerForwarding(ctx context.Context, p netcidr.PeerForwarding) {
	if g == nil || g.st == nil {
		return
	}
	doc := storedPeerForwarding{
		Mode: p.Mode, Forwarding: p.Forwarding, Reason: p.Reason,
		FreshUntil: p.FreshUntil.UTC(),
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		slog.Warn("encode peer forwarding decision failed", "err", err)
		return
	}
	if err := g.st.SetSetting(ctx, settingPeerForwardingDecision, string(raw)); err != nil {
		slog.Warn("store peer forwarding decision failed", "err", err)
	}
}

// loadPeerForwardingDecision reads the stored hello_ack decision. Missing,
// unreadable, and invalid JSON deny same-tunnel forwarding. EREBRUS_ACCESS
// is not read.
func loadPeerForwardingDecision(ctx context.Context, st *store.Store) netcidr.PeerForwarding {
	missing := netcidr.PeerForwarding{Reason: "missing"}
	if st == nil {
		return missing
	}
	raw, err := st.GetSetting(ctx, settingPeerForwardingDecision)
	if err != nil {
		slog.Warn("load peer forwarding decision failed", "err", err)
		return missing
	}
	p, ok := parsePeerForwardingDecision(raw)
	if !ok {
		return missing
	}
	return p
}

func parsePeerForwardingDecision(raw string) (netcidr.PeerForwarding, bool) {
	if strings.TrimSpace(raw) == "" {
		return netcidr.PeerForwarding{}, false
	}
	var doc storedPeerForwarding
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		slog.Warn("peer forwarding decision is not valid JSON; keeping the same-tunnel DROP", "err", err)
		return netcidr.PeerForwarding{}, false
	}
	return netcidr.PeerForwarding{
		Mode: doc.Mode, Forwarding: doc.Forwarding, Reason: doc.Reason, FreshUntil: doc.FreshUntil,
	}, true
}

// applyPeerForwardingDecision re-derives hooks so a fresh legacy private
// allow omits the same-tunnel DROP. Stale, missing, public, and deny leave
// the DROP that netenv.Apply installed. Custom WG_POST_UP is not rewritten.
func applyPeerForwardingDecision(cfg *config.Config, p netcidr.PeerForwarding, now time.Time) {
	if cfg == nil || netcidr.IsolationEnabled(p, now) {
		return
	}
	if !cfg.WGHooksDerived() {
		slog.Warn("custom WG_POST_UP keeps the same-tunnel DROP; a fresh legacy decision only changes derived hooks")
		return
	}
	v4, err := netcidr.ParseIPv4Subnet(cfg.WGIPv4Subnet)
	if err != nil {
		slog.Warn("fresh legacy decision not applied; keeping the same-tunnel DROP", "err", err)
		return
	}
	var v6 *net.IPNet
	if cfg.WGIPv6Subnet != "" {
		n, err := netcidr.ParseIPv6Subnet(cfg.WGIPv6Subnet)
		if err != nil {
			slog.Warn("fresh legacy decision not applied; keeping the same-tunnel DROP", "err", err)
			return
		}
		v6 = n
	}
	cfg.WGPostUp, cfg.WGPostDown = netcidr.DeriveHooksWith(v4, v6, cfg.WGNATIface, p, now)
}
