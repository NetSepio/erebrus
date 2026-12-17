package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/NetSepio/erebrus/internal/config"
)

type nopProvisioner struct{}

func (nopProvisioner) UpsertPeer(context.Context, string, PeerRequest) (*CredentialBundle, error) {
	return nil, nil
}
func (nopProvisioner) DeletePeer(context.Context, string) error { return nil }
func (nopProvisioner) Credentials(context.Context, string) (*CredentialBundle, error) {
	return nil, nil
}
func (nopProvisioner) ListPeers(context.Context) ([]PeerInfo, error) { return nil, nil }
func (nopProvisioner) Stats(context.Context) (*NodeStats, error)     { return &NodeStats{}, nil }

func testServer() *Server {
	cfg := &config.Config{
		RunType: "release", WGEndpointHost: "203.0.113.5", WGEndpointPort: "51820", HTTPPort: "9080",
		Mnemonic: "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about",
	}
	cfg.NoteDerived("WG_ENDPOINT_HOST", "203.0.113.5", "gateway whoami")
	return NewServer(cfg, nopProvisioner{}, Identity{PeerID: "12D3node"})
}

func get(t *testing.T, h http.Handler, path, remote string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ND-10: /metrics answers loopback callers only.
func TestMetricsLoopbackOnly(t *testing.T) {
	r := testServer().Router()
	if rec := get(t, r, "/metrics", "198.51.100.7:40000"); rec.Code != http.StatusNotFound {
		t.Fatalf("remote /metrics = %d", rec.Code)
	}
	for _, remote := range []string{"127.0.0.1:40000", "[::1]:40000"} {
		if rec := get(t, r, "/metrics", remote); rec.Code != http.StatusOK {
			t.Fatalf("loopback %s /metrics = %d", remote, rec.Code)
		}
	}
}

// ND-01: the container healthcheck follows the live WireGuard state.
func TestHealthzFollowsWireGuard(t *testing.T) {
	s := testServer()
	state := "down"
	s.SetVPNState(func() string { return state })
	r := s.Router()
	if rec := get(t, r, "/healthz", "127.0.0.1:1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("healthz with WireGuard down = %d", rec.Code)
	}
	for _, state = range []string{"degraded", "active"} {
		if rec := get(t, r, "/healthz", "127.0.0.1:1"); rec.Code != http.StatusOK {
			t.Fatalf("healthz with vpn %s = %d", state, rec.Code)
		}
	}
}

// ND-19 and I5: status shows derived settings, the probe result and the
// live vpn state; the wallet address is worked out once.
func TestStatusShowsDerivedProbeAndVPN(t *testing.T) {
	s := testServer()
	s.SetVPNState(func() string { return "degraded" })
	s.SetProbeResult(func() any { return map[string]any{"ok": false, "error": "no_egress"} })
	r := s.Router()
	var body struct {
		Identity     IdentityStatus      `json:"identity"`
		Capabilities map[string]any      `json:"capabilities"`
		Derived      []config.Derivation `json:"derived"`
		Probe        map[string]any      `json:"probe"`
	}
	rec := get(t, r, "/api/v2/status", "198.51.100.7:1")
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Derived) != 1 || body.Derived[0].Source != "gateway whoami" {
		t.Fatalf("derived = %+v", body.Derived)
	}
	if body.Probe["error"] != "no_egress" {
		t.Fatalf("probe = %+v", body.Probe)
	}
	if svc, _ := body.Capabilities["services"].(map[string]any); svc["vpn"] != "degraded" {
		t.Fatalf("services = %+v", body.Capabilities["services"])
	}
	first := body.Identity.WalletAddress
	if first == "" {
		t.Fatal("no wallet address")
	}
	s.cfg.Mnemonic = "" // a second derivation would now produce nothing
	rec = get(t, r, "/api/v2/status", "198.51.100.7:1")
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Identity.WalletAddress != first {
		t.Fatal("wallet address derived again per request")
	}
}
