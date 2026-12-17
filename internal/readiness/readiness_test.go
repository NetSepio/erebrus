package readiness

import (
	"testing"

	"github.com/NetSepio/erebrus/internal/config"
)

func TestEvaluateReadyPrivate(t *testing.T) {
	cfg := config.Load()
	cfg.Mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	cfg.WGEndpointHost = "203.0.113.1"
	cfg.NodeAPIToken = "secret"
	cfg.RunType = "release"

	r := Evaluate(Input{
		Cfg:                cfg,
		IdentityConfigured: true,
		WireGuardOK:        true,
		EgressChecked:      true,
		EgressOK:           true,
		StealthListening:   true,
		GatewayRegistered:  true,
		GatewayConnected:   true,
	})
	if !r.OK {
		t.Fatalf("expected ready, got %+v", r)
	}
}

// ND-18: a node whose client traffic cannot leave is not ready.
func TestEgressFailureFailsReadiness(t *testing.T) {
	cfg := config.Load()
	cfg.Mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	cfg.WGEndpointHost = "203.0.113.1"
	cfg.NodeAPIToken = "secret"
	base := Input{Cfg: cfg, IdentityConfigured: true, WireGuardOK: true, StealthListening: true, GatewayRegistered: true}
	for name, tc := range map[string]struct {
		in   func(Input) Input
		want bool
	}{
		"pending": {func(in Input) Input { return in }, false},
		"failing": {func(in Input) Input {
			in.EgressChecked, in.EgressDetail = true, "net.ipv4.ip_forward is 0"
			return in
		}, false},
		"wireguard down": {func(in Input) Input {
			in.EgressChecked, in.EgressOK, in.WireGuardOK = true, true, false
			return in
		}, false},
		"passing": {func(in Input) Input {
			in.EgressChecked, in.EgressOK = true, true
			return in
		}, true},
	} {
		r := Evaluate(tc.in(base))
		if r.OK != tc.want {
			t.Errorf("%s: ready = %v, want %v (%+v)", name, r.OK, tc.want, r.Checks)
		}
		var found bool
		for _, c := range r.Checks {
			if c.ID == "egress" {
				found = true
				if c.Optional {
					t.Errorf("%s: egress check is optional", name)
				}
			}
		}
		if !found {
			t.Errorf("%s: no egress check", name)
		}
	}
}

func TestEvaluateMissingPublicAddress(t *testing.T) {
	cfg := config.Load()
	cfg.Mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	cfg.NodeAPIToken = "secret"

	r := Evaluate(Input{Cfg: cfg, IdentityConfigured: true, WireGuardOK: true})
	if r.OK {
		t.Fatal("expected not ready")
	}
}

func TestPreboot(t *testing.T) {
	cfg := config.Load()
	cfg.Mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	cfg.WGEndpointHost = "203.0.113.1"
	cfg.NodeAPIToken = "secret"
	r := Preboot(cfg)
	if !r.OK {
		t.Fatalf("preboot should pass config checks: %+v", r)
	}
}

func TestDropFailureDoesNotFailVPNReadiness(t *testing.T) {
	cfg := config.Load()
	cfg.Mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	cfg.WGEndpointHost = "203.0.113.1"
	cfg.NodeAPIToken = "secret"
	cfg.RunType = "release"
	cfg.DropEnabled = true

	r := Evaluate(Input{
		Cfg: cfg, IdentityConfigured: true, WireGuardOK: true, EgressChecked: true, EgressOK: true,
		StealthListening: true, DropState: "unreachable", GatewayRegistered: true,
	})
	if !r.OK {
		t.Fatalf("Drop must be optional for VPN readiness: %+v", r)
	}
	for _, check := range r.Checks {
		if check.ID == "drop" && (!check.Optional || check.OK) {
			t.Fatalf("unexpected Drop readiness check: %+v", check)
		}
	}
}

func TestAccessModeLabel(t *testing.T) {
	if AccessModeLabel(config.ModePublic) != "Public" {
		t.Fatalf("public label = %q", AccessModeLabel(config.ModePublic))
	}
}

func TestRegionLabel(t *testing.T) {
	if RegionLabel("NO") != "Norway" {
		t.Fatalf("NO = %q", RegionLabel("NO"))
	}
	if RegionLabel("EU-WEST") != "EU-WEST" {
		t.Fatalf("custom region = %q", RegionLabel("EU-WEST"))
	}
}

func TestZoneLabel(t *testing.T) {
	if ZoneLabel("") != "" {
		t.Fatalf("empty zone")
	}
	if ZoneLabel("east") != "US East" {
		t.Fatalf("east = %q", ZoneLabel("east"))
	}
	if ZoneLabel("us-west") != "US West" {
		t.Fatalf("us-west = %q", ZoneLabel("us-west"))
	}
	if ZoneLabel("nyc-1") != "nyc-1" {
		t.Fatalf("custom zone = %q", ZoneLabel("nyc-1"))
	}
}
