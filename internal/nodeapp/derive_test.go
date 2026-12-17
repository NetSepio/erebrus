package nodeapp

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/store"
)

const testPeerID = "12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMr3F2A"

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// minimalEnv is a node configured with only the two required settings. The
// gateway URL points nowhere real: whoami is stubbed.
func minimalEnv(t *testing.T) *config.Config {
	t.Helper()
	for _, k := range []string{"WG_ENDPOINT_HOST", "REGION", "NODE_NAME", "EREBRUS_ACCESS", "HYSTERIA2_OBFS_PASSWORD",
		"WG_IPv4_SUBNET", "WG_IPv6_SUBNET", "WG_NAT_IFACE", "WG_POST_UP", "WG_POST_DOWN", "P2P_ENABLED", "API_PUBLIC_URL"} {
		t.Setenv(k, "")
	}
	t.Setenv("GATEWAY_URL", "https://gateway.invalid")
	t.Setenv("MNEMONIC", "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	t.Setenv("EREBRUS_NODE_REGISTRATION_TOKEN", "tok")
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("two settings must be enough: %v", err)
	}
	return cfg
}

func stubWhoami(t *testing.T, fn func(context.Context, string) (gatewayclient.WhoamiResult, error)) {
	t.Helper()
	prev, prevAttempts, prevDelay := whoami, whoamiAttempts, whoamiBaseDelay
	whoami, whoamiAttempts, whoamiBaseDelay = fn, 2, time.Millisecond
	t.Cleanup(func() { whoami, whoamiAttempts, whoamiBaseDelay = prev, prevAttempts, prevDelay })
}

func derived(cfg *config.Config, key string) (config.Derivation, bool) {
	for _, d := range cfg.Derived {
		if d.Key == key {
			return d, true
		}
	}
	return config.Derivation{}, false
}

// ND-19 / I3: with only the two required settings the node asks the gateway
// for its address, region and a name.
func TestDeriveFromWhoami(t *testing.T) {
	cfg := minimalEnv(t)
	st := testStore(t)
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		return gatewayclient.WhoamiResult{IP: "203.0.113.5", Country: "is", City: "Reykjavik"}, nil
	})
	if err := deriveSettings(t.Context(), cfg, st, testPeerID); err != nil {
		t.Fatal(err)
	}
	if cfg.WGEndpointHost != "203.0.113.5" || cfg.Region != "IS" || cfg.NodeName != "Reykjavik-3f2a" {
		t.Fatalf("derived host=%q region=%q name=%q", cfg.WGEndpointHost, cfg.Region, cfg.NodeName)
	}
	if d, _ := derived(cfg, "WG_ENDPOINT_HOST"); d.Source != "gateway whoami" {
		t.Fatalf("source = %+v", d)
	}
	if d, _ := derived(cfg, "API_PUBLIC_URL"); d.Value != "https://203.0.113.5:9080" {
		t.Fatalf("api url = %+v", d)
	}
	if d, _ := derived(cfg, "EREBRUS_ACCESS"); d.Source != "set by the registration token" || cfg.Mode.GatewayAccessMode() != "" {
		t.Fatalf("access = %+v, %q", d, cfg.Mode.GatewayAccessMode())
	}
	// ND-16: a Hysteria2 password is generated once and kept.
	pw := cfg.Hysteria2ObfsPassword
	if len(pw) < 24 {
		t.Fatalf("obfs password = %q", pw)
	}
	for _, d := range cfg.Derived {
		if strings.Contains(d.Value, pw) {
			t.Fatal("derived settings expose the obfs password")
		}
	}
	again := minimalEnv(t)
	if err := deriveSettings(t.Context(), again, st, testPeerID); err != nil {
		t.Fatal(err)
	}
	if again.Hysteria2ObfsPassword != pw {
		t.Fatal("obfs password changed across restarts")
	}
}

func TestExplicitSettingsWin(t *testing.T) {
	minimalEnv(t)
	t.Setenv("WG_ENDPOINT_HOST", "198.51.100.9")
	t.Setenv("REGION", "SE")
	t.Setenv("NODE_NAME", "my-node")
	t.Setenv("HYSTERIA2_OBFS_PASSWORD", "off")
	cfg := config.Load()
	var calls atomic.Int32
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		calls.Add(1)
		return gatewayclient.WhoamiResult{IP: "203.0.113.5", Country: "IS", City: "Reykjavik"}, nil
	})
	if err := deriveSettings(t.Context(), cfg, testStore(t), testPeerID); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("asked the gateway although everything was set")
	}
	if cfg.WGEndpointHost != "198.51.100.9" || cfg.Region != "SE" || cfg.NodeName != "my-node" || cfg.Hysteria2ObfsPassword != "" {
		t.Fatalf("explicit values changed: %+v", cfg.Derived)
	}
}

// The last answer is kept, so a restart while the gateway is down still
// comes up; an old gateway without whoami needs WG_ENDPOINT_HOST.
func TestWhoamiFallbacks(t *testing.T) {
	st := testStore(t)
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		return gatewayclient.WhoamiResult{}, gatewayclient.ErrWhoamiUnsupported
	})
	if err := deriveSettings(t.Context(), minimalEnv(t), st, testPeerID); err == nil || !strings.Contains(err.Error(), "set WG_ENDPOINT_HOST") {
		t.Fatalf("old gateway, nothing stored: %v", err)
	}

	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		return gatewayclient.WhoamiResult{IP: "203.0.113.5", Country: "IS", City: "Reykjavik"}, nil
	})
	if err := deriveSettings(t.Context(), minimalEnv(t), st, testPeerID); err != nil {
		t.Fatal(err)
	}
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		return gatewayclient.WhoamiResult{}, errors.New("dial tcp: connection refused")
	})
	cfg := minimalEnv(t)
	if err := deriveSettings(t.Context(), cfg, st, testPeerID); err != nil {
		t.Fatal(err)
	}
	if cfg.WGEndpointHost != "203.0.113.5" || cfg.NodeName != "Reykjavik-3f2a" {
		t.Fatalf("stored fallback not used: %q %q", cfg.WGEndpointHost, cfg.NodeName)
	}
	if d, _ := derived(cfg, "WG_ENDPOINT_HOST"); !strings.Contains(d.Source, "stored") {
		t.Fatalf("source = %+v", d)
	}
}

// With nothing stored and the address required, the node keeps asking.
func TestWhoamiRetriesUntilAnswered(t *testing.T) {
	var calls atomic.Int32
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		if calls.Add(1) < 4 {
			return gatewayclient.WhoamiResult{}, errors.New("503")
		}
		return gatewayclient.WhoamiResult{IP: "203.0.113.5"}, nil
	})
	cfg := minimalEnv(t)
	if err := deriveSettings(t.Context(), cfg, testStore(t), testPeerID); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 || cfg.WGEndpointHost != "203.0.113.5" {
		t.Fatalf("calls=%d host=%q", calls.Load(), cfg.WGEndpointHost)
	}
	if cfg.Region != "unknown" || cfg.NodeName != "erebrus-3f2a" {
		t.Fatalf("no GeoIP: region=%q name=%q", cfg.Region, cfg.NodeName)
	}
}

func TestDerivedNodeName(t *testing.T) {
	for _, tc := range []struct{ city, country, want string }{
		{"Reykjavik", "IS", "Reykjavik-3f2a"},
		{"New York", "US", "New-York-3f2a"},
		{"São Paulo", "BR", "São-Paulo-3f2a"},
		{"", "se", "SE-3f2a"},
		{"", "", "erebrus-3f2a"},
	} {
		if got := derivedNodeName(tc.city, tc.country, testPeerID); got != tc.want {
			t.Errorf("derivedNodeName(%q, %q) = %q, want %q", tc.city, tc.country, got, tc.want)
		}
	}
}

func TestGatewayOffKeepsHostname(t *testing.T) {
	minimalEnv(t)
	t.Setenv("GATEWAY_URL", "off")
	t.Setenv("WG_ENDPOINT_HOST", "198.51.100.9")
	cfg := config.Load()
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		t.Fatal("whoami called with the gateway off")
		return gatewayclient.WhoamiResult{}, nil
	})
	if err := deriveSettings(t.Context(), cfg, testStore(t), testPeerID); err != nil {
		t.Fatal(err)
	}
	if d, _ := derived(cfg, "NODE_NAME"); d.Source != "hostname" {
		t.Fatalf("name = %+v", d)
	}
	if d, _ := derived(cfg, "GATEWAY_URL"); d.Value != "off" {
		t.Fatalf("gateway = %+v", d)
	}
}

// A private address from whoami (a gateway that doesn't trust its proxy) is
// never adopted as the endpoint; the node keeps asking.
func TestWhoamiRefusesPrivateAddress(t *testing.T) {
	var calls atomic.Int32
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		if calls.Add(1) < 3 {
			return gatewayclient.WhoamiResult{IP: "172.18.0.5"}, nil
		}
		return gatewayclient.WhoamiResult{IP: "203.0.113.9"}, nil
	})
	cfg := minimalEnv(t)
	if err := deriveSettings(t.Context(), cfg, testStore(t), testPeerID); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || cfg.WGEndpointHost != "203.0.113.9" {
		t.Fatalf("calls=%d host=%q", calls.Load(), cfg.WGEndpointHost)
	}
}
