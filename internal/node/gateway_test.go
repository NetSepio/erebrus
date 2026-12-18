package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/firewall"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/stealth"
	"github.com/NetSepio/erebrus/internal/store"
	"github.com/NetSepio/erebrus/internal/wg"
	"github.com/gorilla/websocket"
)

func TestSyncFirewallCommandReportsAppliedVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	bridge := &GatewayBridge{fw: firewall.New(&config.Config{FirewallProvider: config.FirewallUnboundErebrus, SentinelAPIURL: srv.URL}, nil)}
	for _, tc := range []struct {
		args    string
		ok      bool
		version string
	}{
		{`{"licensed":true,"rules":[],"policy_version":0}`, true, "0"},
		{`{"licensed":true,"rules":null}`, true, ""},
		{`{"licensed":false,"rules":[],"policy_version":9}`, false, ""},
	} {
		res := bridge.HandleCommand(context.Background(), gatewayclient.Command{Action: gatewayclient.ActionSyncFirewall, RequestID: "req", Args: json.RawMessage(tc.args)})
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if res.RequestID != "req" || res.OK != tc.ok || string(fields["policy_version"]) != tc.version {
			t.Errorf("args %s produced %s", tc.args, raw)
		}
	}
}

// fakePeerPolicy records what the bridge hands to the policy.
type fakePeerPolicy struct {
	decisions []netcidr.PeerForwarding
	synced    []string
	err       error
}

func (f *fakePeerPolicy) SetDecision(_ context.Context, p netcidr.PeerForwarding) error {
	f.decisions = append(f.decisions, p)
	return f.err
}

func (f *fakePeerPolicy) SyncNetwork(_ context.Context, raw json.RawMessage) (string, int64, error) {
	f.synced = append(f.synced, string(raw))
	if f.err != nil {
		return "net-1", 0, f.err
	}
	return "net-1", 7, nil
}

// The gateway records a network as applied only when the reply carries
// network_id and applied_version, so both must be on the wire.
func TestSyncNetworkCommandReportsAppliedVersion(t *testing.T) {
	policy := &fakePeerPolicy{}
	bridge := &GatewayBridge{}
	bridge.SetPeerPolicy(policy)
	run := func() map[string]json.RawMessage {
		t.Helper()
		res := bridge.HandleCommand(t.Context(), gatewayclient.Command{
			Action: gatewayclient.ActionSyncNetwork, RequestID: "net", Args: json.RawMessage(`{"network_id":"net-1","version":7}`),
		})
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}

	ok := run()
	if string(ok["ok"]) != "true" || string(ok["network_id"]) != `"net-1"` || string(ok["applied_version"]) != "7" || string(ok["request_id"]) != `"net"` {
		t.Fatalf("success reply = %v", ok)
	}
	if len(policy.synced) != 1 || policy.synced[0] != `{"network_id":"net-1","version":7}` {
		t.Fatalf("policy saw %v", policy.synced)
	}

	policy.err = errors.New("network snapshot: version must be greater than 0")
	failed := run()
	if string(failed["ok"]) != "false" || string(failed["network_id"]) != `"net-1"` || failed["applied_version"] != nil ||
		!strings.Contains(string(failed["error"]), "version must be greater") {
		t.Fatalf("failure reply = %v", failed)
	}

	without := &GatewayBridge{}
	if res := without.HandleCommand(t.Context(), gatewayclient.Command{Action: gatewayclient.ActionSyncNetwork, RequestID: "net", Args: json.RawMessage(`{}`)}); res.OK || res.AppliedVersion != nil {
		t.Fatalf("bridge without a policy accepted sync_network: %+v", res)
	}
}

func TestSyncAccessModeCommandReachesPolicy(t *testing.T) {
	policy := &fakePeerPolicy{}
	bridge := &GatewayBridge{}
	bridge.SetPeerPolicy(policy)
	fresh := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	args := `{"mode":"private","forwarding":"legacy","reason":"ok","as_of":"2026-12-18T12:00:00Z","fresh_until":"` + fresh.Format(time.RFC3339) + `"}`
	res := bridge.HandleCommand(t.Context(), gatewayclient.Command{Action: gatewayclient.ActionSyncAccessMode, RequestID: "mode", Args: json.RawMessage(args)})
	if !res.OK || res.Error != "" || res.RequestID != "mode" {
		t.Fatalf("reply = %+v", res)
	}
	if len(policy.decisions) != 1 {
		t.Fatalf("decisions = %v", policy.decisions)
	}
	got := policy.decisions[0]
	if got.Mode != "private" || got.Forwarding != "legacy" || got.Reason != "ok" || !got.FreshUntil.Equal(fresh) {
		t.Fatalf("decision = %+v", got)
	}

	for _, bad := range []string{``, `{`, `"legacy"`} {
		res := bridge.HandleCommand(t.Context(), gatewayclient.Command{Action: gatewayclient.ActionSyncAccessMode, RequestID: "mode", Args: json.RawMessage(bad)})
		if res.OK {
			t.Errorf("args %q accepted", bad)
		}
	}
	if len(policy.decisions) != 1 {
		t.Fatalf("bad args reached the policy: %v", policy.decisions)
	}
	if res := (&GatewayBridge{}).HandleCommand(t.Context(), gatewayclient.Command{Action: gatewayclient.ActionSyncAccessMode, Args: json.RawMessage(args)}); res.OK {
		t.Fatal("bridge without a policy accepted sync_access_mode")
	}
}

func TestBootstrapHelloAndRotation(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Port zero lets the OS allocate test listeners. Only the credential is used here.
	cfg := &config.Config{EnableStealth: true, GatewayURL: "https://gateway.example", WGEndpointPort: "51820"}
	carrier := stealth.New(cfg, st)
	if err := carrier.Init(ctx); err != nil {
		t.Fatal(err)
	}
	bridge := &GatewayBridge{svc: &Service{cfg: cfg, st: st, wg: wg.New(cfg, st, nil), stealth: carrier}, peerID: "node"}
	checkHello := func(h gatewayclient.Hello, wantBootstrap string) {
		t.Helper()
		if h.Endpoints.VLESSReality.BootstrapUUID != wantBootstrap {
			t.Fatal("hello reported an incorrect bootstrap credential")
		}
		b, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(`"bootstrap_uuid"`)) != (wantBootstrap != "") || bytes.Contains(b, []byte(carrier.Params().VLESSUUID)) {
			t.Fatal("hello exposed the wrong credentials")
		}
	}
	checkHello(bridge.BuildHello("node"), "")
	if err := carrier.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer carrier.Close()
	expected := carrier.Params()

	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	defer gw.Close()
	clientCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	client := gatewayclient.New(gw.URL, "node", "test-token", bridge, bridge, bridge.Status)
	go func() { defer close(done); client.Run(clientCtx) }()
	defer func() { cancel(); <-done }()
	var ws *websocket.Conn
	select {
	case ws = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not receive a connection")
	}
	defer ws.Close()
	read := func(kind string, dst any) {
		t.Helper()
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		var frame gatewayclient.Envelope
		if err := ws.ReadJSON(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type != kind {
			t.Fatalf("got %s, want %s", frame.Type, kind)
		}
		if err := json.Unmarshal(frame.Data, dst); err != nil {
			t.Fatal(err)
		}
	}
	var hello gatewayclient.Hello
	read(gatewayclient.TypeHello, &hello)
	checkHello(hello, expected.VLESSBootstrapUUID)
	if err := ws.WriteJSON(gatewayclient.Envelope{Type: gatewayclient.TypeCommand, Data: json.RawMessage(`{"action":"rotate_reality","request_id":"r1"}`)}); err != nil {
		t.Fatal(err)
	}
	var result gatewayclient.CommandResult
	read(gatewayclient.TypeCommandResult, &result)
	if !result.OK || result.RequestID != "r1" {
		t.Fatalf("rotation failed: %s", result.Error)
	}
	var refreshed gatewayclient.Hello
	read(gatewayclient.TypeHello, &refreshed)
	checkHello(refreshed, expected.VLESSBootstrapUUID)
	if len(refreshed.Endpoints.VLESSReality.ShortIDs) != 1 || refreshed.Endpoints.VLESSReality.ShortIDs[0] == expected.RealityShortID {
		t.Fatal("gateway retained a stale REALITY short ID")
	}
}
