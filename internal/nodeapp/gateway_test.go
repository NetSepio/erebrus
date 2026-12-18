package nodeapp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/node"
	"github.com/NetSepio/erebrus/internal/peerpolicy"
	"github.com/NetSepio/erebrus/internal/stealth"
	"github.com/NetSepio/erebrus/internal/wg"
	"github.com/gorilla/websocket"
)

// stubGateway is a local WebSocket control plane: it answers hello with an
// ack naming a different observed address, then sends a probe result.
func stubGateway(t *testing.T, frames ...string) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/nodes/ws" {
			http.NotFound(w, r)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		var hello gatewayclient.Envelope
		if err := ws.ReadJSON(&hello); err != nil || hello.Type != gatewayclient.TypeHello {
			return
		}
		for _, f := range frames {
			_ = ws.WriteMessage(websocket.TextMessage, []byte(f))
		}
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testBridge(t *testing.T, cfg *config.Config) *node.GatewayBridge {
	t.Helper()
	st := testStore(t)
	carrier := stealth.New(cfg, st)
	svc := node.New(cfg, st, wg.New(cfg, st, nil), carrier, nil)
	return node.NewGatewayBridge(svc, testPeerID, "did:erebrus:"+testPeerID, testPeerID, nil, nil, nil, nil)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ND-02: registration that fails at boot is retried until it succeeds, and
// the control channel then starts. I4/I5: the observed address and probe
// results are handled.
func TestGatewayRuntimeRetriesRegistration(t *testing.T) {
	gwSrv := stubGateway(t,
		`{"type":"hello_ack","data":{"heartbeat_interval_sec":30,"observed_ip":"198.51.100.77","country":"IS","city":"Reykjavik"}}`,
		`{"type":"probe_result","data":{"ok":false,"error":"no_egress","checked_at":"2026-12-17T10:00:00Z","protocols":{"wireguard":"ok"}}}`,
	)
	cfg := &config.Config{
		GatewayURL: gwSrv.URL, GatewayAutoRegister: true, NodeRegistrationToken: "tok",
		WGEndpointHost: "203.0.113.5", WGEndpointPort: "51820", HTTPPort: "9080", RunType: "debug",
	}
	cfg.NoteDerived("WG_ENDPOINT_HOST", "203.0.113.5", "gateway whoami")
	st := testStore(t)

	prevReg, prevBase := register, registerBaseDelay
	registerBaseDelay = time.Millisecond
	var attempts atomic.Int32
	var sentAccess atomic.Value
	register = func(_ context.Context, in gatewayclient.RegistrationInput) (*gatewayclient.RegistrationResult, error) {
		sentAccess.Store(in.AccessMode)
		if attempts.Add(1) < 3 {
			return nil, errors.New("dial tcp: lookup gateway: no such host")
		}
		return &gatewayclient.RegistrationResult{
			NodeID: testPeerID, NodeToken: "node-token", NodeKey: "node-key", GatewayPublicKey: "ab",
			ObservedIP: "203.0.113.5", Country: "IS", City: "Reykjavik",
		}, nil
	}
	t.Cleanup(func() { register, registerBaseDelay = prevReg, prevBase })

	g := &gatewayRuntime{cfg: cfg, st: st, peerID: testPeerID, did: "did", bridge: testBridge(t, cfg)}
	var registeredToken atomic.Value
	g.onRegistered = func(_ context.Context, tok string) { registeredToken.Store(tok) }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { g.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitUntil(t, "registration", g.Registered)
	if attempts.Load() != 3 {
		t.Fatalf("registration attempts = %d", attempts.Load())
	}
	if got, _ := sentAccess.Load().(string); got != "" {
		t.Fatalf("access_mode sent = %q, want empty (token decides)", got)
	}
	if registeredToken.Load() != "node-token" {
		t.Fatal("onRegistered not called with the token")
	}
	nodeID, nodeKey, keys := cfg.NodeAuth()
	if nodeID != testPeerID || nodeKey != "node-key" || len(keys) != 1 || keys[0] != "ab" {
		t.Fatalf("credentials not live: %q %q %v", nodeID, nodeKey, keys)
	}
	creds, _ := gatewayclient.LoadCredentials(t.Context(), st)
	if creds.NodeToken != "node-token" || creds.NodeKey != "node-key" {
		t.Fatalf("credentials not stored: %+v", creds)
	}

	waitUntil(t, "control channel", g.Connected)
	waitUntil(t, "probe result", func() bool { return g.Probe() != nil })
	raw, _ := json.Marshal(g.Probe())
	var probe map[string]any
	_ = json.Unmarshal(raw, &probe)
	if probe["ok"] != false || probe["error"] != "no_egress" || probe["hint"] == "" {
		t.Fatalf("probe = %s", raw)
	}
	waitUntil(t, "observed address stored", func() bool {
		v, _ := st.GetSetting(t.Context(), settingDerivedHost)
		return v == "198.51.100.77"
	})
}

// ND-07: a GATEWAY_PUBLIC_KEY pin wins over the key stored at registration,
// and a stored key fills in when there is no pin.
func TestGatewayKeyPinWinsOverStored(t *testing.T) {
	st := testStore(t)
	if err := gatewayclient.SaveCredentials(t.Context(), st, &gatewayclient.Credentials{
		NodeID: testPeerID, NodeToken: "tok", NodeKey: "key", GatewayPublicKey: "stored",
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GATEWAY_URL", "off")
	t.Setenv("GATEWAY_PUBLIC_KEY", "pinned,next")
	t.Setenv("GATEWAY_NEXT_PUBLIC_KEY", "")
	pinned := config.Load()
	g := &gatewayRuntime{cfg: pinned, st: st, peerID: testPeerID}
	if _, _, ok := g.credentials(t.Context()); !ok {
		t.Fatal("stored credentials not loaded")
	}
	if keys := pinned.GatewayVerifyKeys(); len(keys) != 2 || keys[0] != "pinned" || keys[1] != "next" {
		t.Fatalf("pinned keys = %v", keys)
	}

	t.Setenv("GATEWAY_PUBLIC_KEY", "")
	unpinned := config.Load()
	g = &gatewayRuntime{cfg: unpinned, st: st, peerID: testPeerID}
	g.credentials(t.Context())
	if keys := unpinned.GatewayVerifyKeys(); len(keys) != 1 || keys[0] != "stored" {
		t.Fatalf("unpinned keys = %v", keys)
	}
	if _, key, _ := unpinned.NodeAuth(); key != "key" {
		t.Fatalf("node key = %q", key)
	}
}

type recordingFirewall struct{ chain map[bool][]string }

func (f *recordingFirewall) ReplaceChain(_ context.Context, ipv6 bool, rules []string) error {
	if f.chain == nil {
		f.chain = map[bool][]string{}
	}
	f.chain[ipv6] = append([]string(nil), rules...)
	return nil
}

// hello_ack decides member-to-member traffic on the running interface: only
// a fresh legacy statement for a private node opens it, and a later ack
// without one closes it again.
func TestHelloAckAppliesMemberPolicyLive(t *testing.T) {
	_, v4, err := net.ParseCIDR("100.64.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	fw := &recordingFirewall{}
	st := testStore(t)
	policy := peerpolicy.New(peerpolicy.Config{V4: v4, Up: func() bool { return true }}, st, fw)
	g := &gatewayRuntime{policy: policy}
	chain := func() string { return strings.Join(fw.chain[false], "; ") }
	fresh := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	ack := func(mode *gatewayclient.AuthoritativeAccessMode) {
		g.noteAuthoritativeAccess(t.Context(), gatewayclient.HelloAck{AuthoritativeAccessMode: mode})
	}

	ack(nil) // an older gateway sends no object
	if chain() != "-j DROP" {
		t.Fatalf("missing object: %q", chain())
	}
	ack(&gatewayclient.AuthoritativeAccessMode{Mode: "public", Forwarding: "legacy", Reason: "ok", FreshUntil: fresh})
	if chain() != "-j DROP" {
		t.Fatalf("public node opened: %q", chain())
	}
	ack(&gatewayclient.AuthoritativeAccessMode{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: fresh})
	if chain() != "-j RETURN" {
		t.Fatalf("private legacy node not opened: %q", chain())
	}
	if stored, err := st.GetSetting(t.Context(), peerpolicy.SettingDecision); err != nil || !strings.Contains(stored, `"forwarding":"legacy"`) {
		t.Fatalf("statement not stored: %q, %v", stored, err)
	}
	ack(&gatewayclient.AuthoritativeAccessMode{Mode: "closed", Forwarding: "deny", Reason: "missing", FreshUntil: fresh})
	if chain() != "-j DROP" {
		t.Fatalf("deny did not close: %q", chain())
	}

	// A runtime without a policy must not panic on an ack.
	(&gatewayRuntime{}).noteAuthoritativeAccess(t.Context(), gatewayclient.HelloAck{})
}

func TestGatewayRuntimeNeedsToken(t *testing.T) {
	cfg := &config.Config{GatewayURL: "https://gateway.invalid", GatewayAutoRegister: true}
	g := &gatewayRuntime{cfg: cfg, st: testStore(t), peerID: testPeerID}
	prev := register
	register = func(context.Context, gatewayclient.RegistrationInput) (*gatewayclient.RegistrationResult, error) {
		t.Fatal("registered without a token")
		return nil, nil
	}
	t.Cleanup(func() { register = prev })
	done := make(chan struct{})
	go func() { g.Run(t.Context()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime kept going without a registration token")
	}
	if g.Registered() {
		t.Fatal("registered without a token")
	}
}
