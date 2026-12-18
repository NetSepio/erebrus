package gatewayclient

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
)

const canonicalHello = `{
  "type": "hello",
  "data": {
    "node_id": "12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK",
    "version": "2.0.0",
    "identity": {
      "peer_id": "12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK",
      "did": "did:erebrus:12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK",
      "ip_hash": "f1820f54e0e51b8a1a47b0ec96265d6021b3a0b6c6c61563b1d62fa4a4b0d3c2"
    },
    "spec": { "cpu": "4 vCPU", "mem_mb": 8192, "region": "SG", "ip": "203.0.113.10" },
    "capabilities": {},
    "endpoints": {
      "wireguard":     { "port": 51820, "public_key": "wOLuwnTGzkkCC1WiV2t5HpJ56FftZyXTK0WnWxSDFkI=" },
      "vless_reality": { "port": 8443,  "public_key": "SRYxyiZ1Tr3w0aV3PXAhd1NSjpvm8wOCnnlLWWBd7Vc", "short_ids": ["6ba85179e30d4fc2"], "sni": "www.microsoft.com" },
      "hysteria2":     { "port": 4443,  "obfs": "" }
    }
  }
}`

func TestParseCanonicalHello(t *testing.T) {
	var env Envelope
	if err := json.Unmarshal([]byte(canonicalHello), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.Type != TypeHello {
		t.Fatalf("type = %q, want %q", env.Type, TypeHello)
	}
	var h Hello
	if err := json.Unmarshal(env.Data, &h); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if h.NodeID != "12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK" {
		t.Errorf("node_id = %q", h.NodeID)
	}
	if h.NodeID != h.Identity.PeerID {
		t.Errorf("node_id %q should equal peer_id %q", h.NodeID, h.Identity.PeerID)
	}
	if h.Identity.DID != "did:erebrus:"+"12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK" {
		t.Errorf("did = %q", h.Identity.DID)
	}
	if h.Spec.MemMB != 8192 || h.Spec.Region != "SG" {
		t.Errorf("spec = %+v", h.Spec)
	}
	if h.Endpoints.WireGuard.Port != 51820 || h.Endpoints.Hysteria2.Port != 4443 {
		t.Errorf("endpoints ports wrong: %+v", h.Endpoints)
	}
	if len(h.Endpoints.VLESSReality.ShortIDs) != 1 || h.Endpoints.VLESSReality.SNI != "www.microsoft.com" {
		t.Errorf("vless endpoint = %+v", h.Endpoints.VLESSReality)
	}
}

func TestHeartbeatAndUsageRoundTrip(t *testing.T) {
	hb := Heartbeat{
		TS: 1765584000, Status: "online",
		Load:      Load{WGPeersRegistered: 42, WGPeersConnected: 40, ProxySessions: 7, CPUPct: 23.5, MemPct: 41.2, RxBytes: 123456789, TxBytes: 987654321},
		Speedtest: Speedtest{DownloadMbps: 940.2, UploadMbps: 870.1, LatencyMs: 3.2, MeasuredAt: 1765580400},
		Versions:  map[string]string{"node": "2.0.0", "singbox": "1.11.4", "kubo": "0.42.0"},
		Services:  map[string]string{"vpn": "active", "drop": "active"},
		Drop: &DropStatus{
			State: "active", KuboVersion: "0.42.0", RepoSizeBytes: 1048576,
			StorageMaxBytes: 10000000000, NumObjects: 12,
		},
	}
	frame, err := wrap(TypeHeartbeat, hb)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	var env Envelope
	if err := json.Unmarshal(frame, &env); err != nil || env.Type != TypeHeartbeat {
		t.Fatalf("envelope: %v type=%s", err, env.Type)
	}
	var got Heartbeat
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("unmarshal heartbeat: %v", err)
	}
	if got.Load.RxBytes != 123456789 || got.Load.TxBytes != 987654321 {
		t.Errorf("byte counters lost: %+v", got.Load)
	}
	if got.Speedtest.DownloadMbps != 940.2 || got.Speedtest.UploadMbps != 870.1 ||
		got.Speedtest.LatencyMs != 3.2 || got.Speedtest.MeasuredAt != 1765580400 {
		t.Errorf("speedtest fields lost: %+v", got.Speedtest)
	}
	if got.Drop == nil || got.Drop.State != "active" || got.Drop.StorageMaxBytes != 10000000000 {
		t.Errorf("drop status lost: %+v", got.Drop)
	}
	if got.Services["drop"] != "active" || got.Versions["kubo"] != "0.42.0" {
		t.Errorf("drop service metadata lost: services=%v versions=%v", got.Services, got.Versions)
	}

	ur := UsageReport{TS: 1765584000, Peers: []PeerUsage{{PeerID: "c0a4f1de", RxBytesDelta: 1048576, TxBytesDelta: 8388608, LastHandshake: 1765583970}}}
	frame, _ = wrap(TypeUsageReport, ur)
	_ = json.Unmarshal(frame, &env)
	var gotUR UsageReport
	if err := json.Unmarshal(env.Data, &gotUR); err != nil {
		t.Fatalf("unmarshal usage: %v", err)
	}
	if len(gotUR.Peers) != 1 || gotUR.Peers[0].TxBytesDelta != 8388608 {
		t.Errorf("usage peers wrong: %+v", gotUR.Peers)
	}
}

func TestDropCapabilityRoundTrip(t *testing.T) {
	h := Hello{
		Capabilities: Capabilities{
			Drop: &DropCapability{
				Enabled: true, AcceptsPublicUploads: true, WebUIAvailable: false,
			},
		},
	}
	frame, err := wrap(TypeHello, h)
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(frame, &env); err != nil {
		t.Fatal(err)
	}
	var got Hello
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Capabilities.Drop == nil || !got.Capabilities.Drop.Enabled ||
		!got.Capabilities.Drop.AcceptsPublicUploads ||
		got.Capabilities.Drop.WebUIAvailable {
		t.Fatalf("drop capability = %+v", got.Capabilities.Drop)
	}
}

// v2.1 canonical examples, as written in ws-protocol.md.
const (
	canonicalHelloAckV21 = `{"type":"hello_ack","data":{"heartbeat_interval_sec":30,"observed_ip":"203.0.113.5","country":"IS","city":"Reykjavik"}}`
	canonicalProbeResult = `{"type":"probe_result","data":{"ok":false,"error":"no_egress","checked_at":"2026-12-17T10:00:00Z","protocols":{"wireguard":"ok","vless-reality":"ok","hysteria2":"unreachable"}}}`
	canonicalResyncArgs  = `{"peer_ids":[],"confirm_empty":true}`
	canonicalHelloV21    = `{"type":"hello","data":{"node_id":"12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK","version":"2.1.0",` +
		`"identity":{"peer_id":"12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK"},"spec":{"region":"","ip":"203.0.113.5"},` +
		`"capabilities":{"services":{"vpn":"degraded"}},"endpoints":{"wireguard":{"port":51820}},"services":{"vpn":"degraded"}}}`
)

func TestParseV21Messages(t *testing.T) {
	var env Envelope
	if err := json.Unmarshal([]byte(canonicalHelloAckV21), &env); err != nil || env.Type != TypeHelloAck {
		t.Fatalf("hello_ack envelope: %v %q", err, env.Type)
	}
	var ack HelloAck
	if err := json.Unmarshal(env.Data, &ack); err != nil {
		t.Fatal(err)
	}
	if ack.HeartbeatIntervalSec != 30 || ack.ObservedIP != "203.0.113.5" || ack.Country != "IS" || ack.City != "Reykjavik" {
		t.Fatalf("hello_ack = %+v", ack)
	}
	// A v2.0 ack still parses, with the new fields empty.
	if err := json.Unmarshal([]byte(`{"heartbeat_interval_sec":30}`), &ack); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal([]byte(canonicalProbeResult), &env); err != nil || env.Type != TypeProbeResult {
		t.Fatalf("probe_result envelope: %v %q", err, env.Type)
	}
	var pr ProbeResult
	if err := json.Unmarshal(env.Data, &pr); err != nil {
		t.Fatal(err)
	}
	if pr.OK || pr.Error != ProbeNoEgress || pr.CheckedAt != "2026-12-17T10:00:00Z" || pr.Protocols["hysteria2"] != "unreachable" {
		t.Fatalf("probe_result = %+v", pr)
	}

	if err := json.Unmarshal([]byte(canonicalHelloV21), &env); err != nil {
		t.Fatal(err)
	}
	var h Hello
	if err := json.Unmarshal(env.Data, &h); err != nil {
		t.Fatal(err)
	}
	if h.Capabilities.Services["vpn"] != "degraded" || h.Services["vpn"] != "degraded" || h.Capabilities.AccessMode != "" {
		t.Fatalf("hello v2.1 = %+v", h)
	}
	// An empty access_mode is left out, so the registration token decides.
	out, err := json.Marshal(Capabilities{})
	if err != nil || string(out) != `{}` {
		t.Fatalf("empty capabilities = %s, %v", out, err)
	}

	var args struct {
		PeerIDs      *[]string `json:"peer_ids"`
		ConfirmEmpty bool      `json:"confirm_empty"`
	}
	if err := json.Unmarshal([]byte(canonicalResyncArgs), &args); err != nil || args.PeerIDs == nil || !args.ConfirmEmpty {
		t.Fatalf("resync args = %+v, %v", args, err)
	}
}

func TestHelloAckAuthoritativeAccessMode(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	c := New("https://gateway.example", "node", "tok", nil, nil, nil)
	if got := c.PeerForwarding(); got.Reason != "missing" || !netcidr.IsolationEnabled(got, now) {
		t.Fatalf("before hello_ack = %+v", got)
	}
	allow := `{"type":"hello_ack","data":{"heartbeat_interval_sec":30,"authoritative_access_mode":{"mode":"private","forwarding":"legacy","reason":"ok","as_of":"2026-12-18T11:00:00Z","fresh_until":"2026-12-18T13:00:00Z"}}}`
	if err := c.handleFrame(t.Context(), nil, []byte(allow)); err != nil {
		t.Fatal(err)
	}
	if netcidr.IsolationEnabled(c.PeerForwarding(), now) {
		t.Fatalf("fresh legacy private stored as deny: %+v", c.PeerForwarding())
	}
	v4, err := netcidr.ParseIPv4Subnet("100.64.0.1/24")
	if err != nil {
		t.Fatal(err)
	}
	up, _ := netcidr.DeriveHooks(v4, nil, "eth0")
	if !strings.Contains(up, "-i %i -o %i -j DROP") {
		t.Fatalf("default hooks dropped isolation before a loaded decision: %s", up)
	}

	if err := c.handleFrame(t.Context(), nil, []byte(`{"type":"hello_ack","data":{"heartbeat_interval_sec":30}}`)); err != nil {
		t.Fatal(err)
	}
	if got := c.PeerForwarding(); got.Reason != "missing" || !netcidr.IsolationEnabled(got, now) {
		t.Fatalf("missing object = %+v", got)
	}
	public := `{"type":"hello_ack","data":{"authoritative_access_mode":{"mode":"public","forwarding":"legacy","reason":"ok","fresh_until":"2026-12-18T13:00:00Z"}}}`
	if err := c.handleFrame(t.Context(), nil, []byte(public)); err != nil {
		t.Fatal(err)
	}
	if !netcidr.IsolationEnabled(c.PeerForwarding(), now) {
		t.Fatal("public authoritative mode opened forwarding")
	}
	empty := `{"type":"hello_ack","data":{"authoritative_access_mode":{}}}`
	if err := c.handleFrame(t.Context(), nil, []byte(empty)); err != nil {
		t.Fatal(err)
	}
	if !netcidr.IsolationEnabled(c.PeerForwarding(), now) {
		t.Fatal("empty authoritative mode opened forwarding")
	}
}

// The v2.1 examples in ws-protocol.md are the canonical ones above.
func TestProtocolDocCarriesV21Examples(t *testing.T) {
	doc, err := os.ReadFile("../../ws-protocol.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, example := range []string{canonicalHelloAckV21, canonicalProbeResult, canonicalResyncArgs} {
		if !strings.Contains(string(doc), example) {
			t.Errorf("ws-protocol.md lacks %s", example)
		}
	}
}

// The gateway reads these names; a rename here silently stops network
// acknowledgements and the capability check.
func TestNetworkSyncWireNames(t *testing.T) {
	version := int64(7)
	raw, err := json.Marshal(CommandResult{RequestID: "r", OK: true, NetworkID: "net-1", AppliedVersion: &version})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != `{"network_id":"net-1","applied_version":7,"request_id":"r","ok":true,"error":""}` {
		t.Fatalf("command_result = %s", got)
	}
	raw, err = json.Marshal(CommandResult{RequestID: "r", OK: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != `{"request_id":"r","ok":true,"error":""}` {
		t.Fatalf("plain command_result = %s", got)
	}
	raw, err = json.Marshal(Capabilities{NetworkSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != `{"network_sync":true}` {
		t.Fatalf("capabilities = %s", got)
	}
	if ActionSyncNetwork != "sync_network" || ActionSyncAccessMode != "sync_access_mode" {
		t.Fatal("command action names changed")
	}
	var none *AuthoritativeAccessMode
	if p := none.PeerForwarding(); p.Reason != "missing" {
		t.Fatalf("nil statement = %+v", p)
	}
}
