package node

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/firewall"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/networkpolicy"
	"github.com/NetSepio/erebrus/internal/privdns"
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

func TestSyncNetworkRecordsVersionWithoutRemovingDrop(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const dropUp = "iptables -C FORWARD -i %i -o %i -j DROP 2>/dev/null || iptables -I FORWARD -i %i -o %i -j DROP"
	cfg := &config.Config{WGPostUp: dropUp, WGPostDown: "iptables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"}
	bridge := &GatewayBridge{svc: &Service{cfg: cfg, st: st}}
	run := func(args string) gatewayclient.CommandResult {
		t.Helper()
		return bridge.HandleCommand(t.Context(), gatewayclient.Command{
			Action: gatewayclient.ActionSyncNetwork, RequestID: "net", Args: json.RawMessage(args),
		})
	}

	wildcard := `{"network_id":"net-1","version":4,"grants":[{"src":"100.64.0.2/32","dst":"0.0.0.0/0","protocol":"tcp","port":443}]}`
	if res := run(wildcard); res.OK || res.PolicyVersion != nil {
		t.Fatalf("wildcard applied: %+v", res)
	}
	if _, _, ok := bridge.AppliedNetworkVersion(); ok {
		t.Fatal("wildcard reported a version")
	}
	if stored, err := st.GetSetting(t.Context(), NetworkGrantAppliedKey); err != nil || stored != "" {
		t.Fatalf("wildcard stored %q (%v)", stored, err)
	}
	if cfg.WGPostUp != dropUp {
		t.Fatalf("wildcard removed the DROP: %s", cfg.WGPostUp)
	}

	good := `{"network_id":"net-1","version":4,"grants":[{"src":"100.64.0.2/32","dst":"100.64.0.3/32","protocol":"tcp","port":443}]}`
	if res := run(good); !res.OK || res.Error != "" || res.PolicyVersion != nil {
		t.Fatalf("grant not accepted: %+v", res)
	}
	id, version, ok := bridge.AppliedNetworkVersion()
	if !ok || id != "net-1" || version != 4 {
		t.Fatalf("applied = %q %d %v", id, version, ok)
	}
	stored, err := st.GetSetting(t.Context(), NetworkGrantAppliedKey)
	if err != nil {
		t.Fatal(err)
	}
	var snap networkpolicy.Snapshot
	if err := json.Unmarshal([]byte(stored), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Version != 4 || snap.NetworkID != "net-1" || len(snap.Grants) != 1 {
		t.Fatalf("stored snapshot = %+v", snap)
	}
	if cfg.WGPostUp != dropUp || !strings.Contains(cfg.WGPostUp, "-j DROP") {
		t.Fatalf("accepted grant removed the DROP: %s", cfg.WGPostUp)
	}

	if res := run(wildcard); res.OK {
		t.Fatal("later wildcard replaced the applied snapshot")
	}
	if _, version, ok := bridge.AppliedNetworkVersion(); !ok || version != 4 {
		t.Fatalf("applied version changed after reject: %d %v", version, ok)
	}
	if again, _ := st.GetSetting(t.Context(), NetworkGrantAppliedKey); again != stored {
		t.Fatalf("stored snapshot changed after reject: %s", again)
	}
	if cfg.WGPostUp != dropUp {
		t.Fatalf("rejected grant removed the DROP: %s", cfg.WGPostUp)
	}
}

func TestSyncNetworkStoresPrivateNames(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const dropUp = "iptables -C FORWARD -i %i -o %i -j DROP 2>/dev/null || iptables -I FORWARD -i %i -o %i -j DROP"
	cfg := &config.Config{WGPostUp: dropUp}
	bridge := &GatewayBridge{svc: &Service{cfg: cfg, st: st}}
	var storedHook string
	bridge.SetAppliedNetworkHook(func(stored string) { storedHook = stored })

	rejected := `{"network_id":"net-1","version":4,"dns_suffix":"lab.erebrus.internal","grants":[{"src":"100.96.4.2/32","dst":"0.0.0.0/0","protocol":"tcp","port":443}],"members":[{"dns_label":"laptop","tunnel_address":"100.96.4.2/32"}]}`
	if res := bridge.HandleCommand(t.Context(), gatewayclient.Command{
		Action: gatewayclient.ActionSyncNetwork, RequestID: "net", Args: json.RawMessage(rejected),
	}); res.OK || storedHook != "" {
		t.Fatalf("wildcard published names: %+v hook=%q", res, storedHook)
	}

	good := `{
		"network_id":"net-1",
		"version":4,
		"dns_suffix":"lab.erebrus.internal",
		"grants":[{"src":"100.96.4.2/32","dst":"100.96.4.5/32","protocol":"tcp","port":11434}],
		"members":[{"dns_label":"laptop","tunnel_address":"100.96.4.2/32"}],
		"services":[{"dns_label":"ollama","endpoint":"100.96.4.5:11434"}]
	}`
	if res := bridge.HandleCommand(t.Context(), gatewayclient.Command{
		Action: gatewayclient.ActionSyncNetwork, RequestID: "net", Args: json.RawMessage(good),
	}); !res.OK || res.Error != "" {
		t.Fatalf("named snapshot not accepted: %+v", res)
	}
	if cfg.WGPostUp != dropUp {
		t.Fatalf("names changed the DROP: %s", cfg.WGPostUp)
	}
	stored, err := st.GetSetting(t.Context(), NetworkGrantAppliedKey)
	if err != nil {
		t.Fatal(err)
	}
	if storedHook != stored {
		t.Fatalf("hook saw %q, stored %q", storedHook, stored)
	}
	var names privdns.Snapshot
	if err := json.Unmarshal([]byte(stored), &names); err != nil {
		t.Fatal(err)
	}
	addr, err := names.Lookup("ollama.lab.erebrus.internal", "100.96.4.2/32")
	if err != nil || addr != "100.96.4.5" {
		t.Fatalf("stored names Lookup = %q, %v", addr, err)
	}
	var grants networkpolicy.Snapshot
	if err := json.Unmarshal([]byte(stored), &grants); err != nil {
		t.Fatal(err)
	}
	if grants.Version != 4 || len(grants.Grants) != 1 {
		t.Fatalf("grants dropped: %+v", grants)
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
