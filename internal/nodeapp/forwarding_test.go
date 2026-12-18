package nodeapp

import (
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
)

func derivedTunnelConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := &config.Config{
		WGIPv4Subnet: "100.64.0.1/24",
		WGIPv6Subnet: "fd00:64:64::1/64",
		WGNATIface:   "ens3",
	}
	cfg.DeriveWGHooks()
	if !cfg.WGHooksDerived() || !strings.Contains(cfg.WGPostUp, "-i %i -o %i -j DROP") {
		t.Fatalf("derived hooks missing DROP: %s", cfg.WGPostUp)
	}
	return cfg
}

// A stored fresh legacy private decision omits the same-tunnel DROP from
// derived hooks. A stale decision keeps it. EREBRUS_ACCESS is not an input
// and this test does not install host firewall rules.
func TestFreshLegacyJSONOmitsDrop(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	st := testStore(t)
	g := &gatewayRuntime{st: st}
	g.noteAuthoritativeAccess(t.Context(), gatewayclient.HelloAck{AuthoritativeAccessMode: &gatewayclient.AuthoritativeAccessMode{
		Mode: "private", Forwarding: "legacy", Reason: "ok",
		FreshUntil: now.Add(time.Hour).Format(time.RFC3339),
	}})
	raw, err := st.GetSetting(t.Context(), settingPeerForwardingDecision)
	if err != nil || !strings.Contains(raw, `"forwarding":"legacy"`) {
		t.Fatalf("decision not stored: %v %q", err, raw)
	}

	t.Setenv("EREBRUS_ACCESS", "public")
	cfg := derivedTunnelConfig(t)
	cfg.Mode.RuntimeMode = config.ModePublic
	applyPeerForwardingDecision(cfg, loadPeerForwardingDecision(t.Context(), st), now)
	if strings.Contains(cfg.WGPostUp, "-j DROP") || strings.Contains(cfg.WGPostDown, "-j DROP") {
		t.Fatalf("fresh legacy JSON kept the DROP:\n%s\n%s", cfg.WGPostUp, cfg.WGPostDown)
	}
	if !strings.Contains(cfg.WGPostUp, "iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE") ||
		!strings.Contains(cfg.WGPostUp, "ip6tables -t nat -I POSTROUTING -s fd00:64:64::/64 -o ens3 -j MASQUERADE") {
		t.Fatalf("fresh legacy JSON dropped NAT:\n%s", cfg.WGPostUp)
	}

	const stale = `{"mode":"private","forwarding":"legacy","reason":"ok","fresh_until":"2026-12-18T11:00:00Z"}`
	if err := st.SetSetting(t.Context(), settingPeerForwardingDecision, stale); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EREBRUS_ACCESS", "private")
	cfg = derivedTunnelConfig(t)
	cfg.Mode.RuntimeMode = config.ModePrivate
	applyPeerForwardingDecision(cfg, loadPeerForwardingDecision(t.Context(), st), now)
	for _, bin := range []string{"iptables", "ip6tables"} {
		if !strings.Contains(cfg.WGPostUp, bin+" -I FORWARD -i %i -o %i -j DROP") ||
			!strings.Contains(cfg.WGPostDown, bin+" -D FORWARD -i %i -o %i -j DROP") {
			t.Fatalf("stale JSON removed the %s DROP:\n%s\n%s", bin, cfg.WGPostUp, cfg.WGPostDown)
		}
	}
}
