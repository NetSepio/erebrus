package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/api"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/netenv"
	"github.com/NetSepio/erebrus/internal/wg"
)

// transferWG reports live counters for the fixture's peers.
type transferWG struct {
	*fakeWG
	transfers []wg.PeerTransfer
}

func (t *transferWG) PeerTransfers(string) ([]wg.PeerTransfer, error) { return t.transfers, nil }
func (t *transferWG) Stats(string) (wg.DeviceStats, error) {
	return wg.DeviceStats{Connected: len(t.transfers)}, nil
}

func newBridgeFixture(t *testing.T) (*sealedFixture, *GatewayBridge, *transferWG) {
	t.Helper()
	f := newSealedFixture(t)
	ctrl := &transferWG{fakeWG: f.ctrl}
	f.svc.wg = wg.New(f.cfg, f.st, ctrl)
	if err := f.svc.wg.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	return f, &GatewayBridge{svc: f.svc, peerID: testNodeID, lastUsage: map[string]usageCounters{}, status: "online"}, ctrl
}

// I7: probe peers stay out of counts, usage reports and resync deletes.
func TestProbePeersExcluded(t *testing.T) {
	f, bridge, ctrl := newBridgeFixture(t)
	ctx := t.Context()
	client, probe := newKey(t), newKey(t)
	if _, err := f.svc.UpsertPeer(ctx, "client-1", api.PeerRequest{Name: "phone", WGPublicKey: client}); err != nil {
		t.Fatal(err)
	}
	probeID := "probe-6f1c2b4e-8f3a-4d55-9c1e-1a2b3c4d5e6f"
	if _, err := f.svc.UpsertPeer(ctx, probeID, api.PeerRequest{Name: "probe", WGPublicKey: probe}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	ctrl.transfers = []wg.PeerTransfer{
		{WGPublicKey: client, RxBytes: 100, TxBytes: 200, LastHandshake: now},
		{WGPublicKey: probe, RxBytes: 5000, TxBytes: 9000, LastHandshake: now},
	}

	hb := bridge.BuildHeartbeat("online")
	if hb.Load.WGPeersRegistered != 1 || hb.Load.WGPeersConnected != 1 {
		t.Fatalf("heartbeat counts probe peers: registered=%d connected=%d", hb.Load.WGPeersRegistered, hb.Load.WGPeersConnected)
	}
	usage := bridge.BuildUsageReport()
	if len(usage.Peers) != 1 || usage.Peers[0].PeerID != "client-1" {
		t.Fatalf("usage report = %+v", usage.Peers)
	}
	stats, err := f.svc.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalPeers != 1 || stats.ConnectedPeers != 1 {
		t.Fatalf("dashboard stats = %+v", stats)
	}

	res := bridge.HandleCommand(ctx, gatewayclient.Command{
		Action: gatewayclient.ActionResyncPeers, Args: json.RawMessage(`{"peer_ids":["client-1"]}`),
	})
	if !res.OK {
		t.Fatalf("resync: %+v", res)
	}
	if _, err := f.st.GetPeer(ctx, probeID); err != nil {
		t.Fatal("resync deleted an in-flight probe peer")
	}
}

// ND-06: missing, null or misspelt arguments never delete every peer.
func TestResyncPeersRequiresExplicitList(t *testing.T) {
	f, bridge, _ := newBridgeFixture(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		if _, err := f.svc.UpsertPeer(ctx, id, api.PeerRequest{Name: id, WGPublicKey: newKey(t)}); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		peers, _ := f.st.ListPeers(ctx)
		return len(peers)
	}
	for _, args := range []string{``, `null`, `{}`, `{"peer_id":["a"]}`, `{"peer_ids":null}`, `{"peer_ids":[]}`, `{"peer_ids":"a"}`} {
		res := bridge.HandleCommand(ctx, gatewayclient.Command{Action: gatewayclient.ActionResyncPeers, Args: json.RawMessage(args)})
		if res.OK {
			t.Fatalf("args %q accepted: %+v", args, res)
		}
		if count() != 3 {
			t.Fatalf("args %q deleted peers", args)
		}
	}
	res := bridge.HandleCommand(ctx, gatewayclient.Command{Action: gatewayclient.ActionResyncPeers, Args: json.RawMessage(`{"peer_ids":["a","gone"]}`)})
	if !res.OK || count() != 1 || !strings.Contains(res.Error, "gone") {
		t.Fatalf("resync to [a]: %+v, %d peers", res, count())
	}
	res = bridge.HandleCommand(ctx, gatewayclient.Command{Action: gatewayclient.ActionResyncPeers, Args: json.RawMessage(`{"peer_ids":[],"confirm_empty":true}`)})
	if !res.OK || count() != 0 {
		t.Fatalf("confirmed empty resync: %+v, %d peers", res, count())
	}
}

type fixedEgress struct {
	res netenv.EgressResult
	ok  bool
}

func (e fixedEgress) Last() (netenv.EgressResult, bool) { return e.res, e.ok }

// I6: services.vpn follows WireGuard and the egress self-check.
func TestServicesVPNState(t *testing.T) {
	f, bridge, _ := newBridgeFixture(t)
	if got := bridge.BuildHello("").Services["vpn"]; got != VPNActive {
		t.Fatalf("no egress checker: vpn = %q", got)
	}
	f.svc.SetEgress(fixedEgress{})
	if got := bridge.BuildHeartbeat("online").Services["vpn"]; got != VPNDegraded {
		t.Fatalf("egress not yet checked: vpn = %q", got)
	}
	f.svc.SetEgress(fixedEgress{res: netenv.EgressResult{OK: false, Detail: "ip_forward is 0"}, ok: true})
	if got := bridge.BuildHeartbeat("online").Services["vpn"]; got != VPNDegraded {
		t.Fatalf("egress failing: vpn = %q", got)
	}
	f.svc.SetEgress(fixedEgress{res: netenv.EgressResult{OK: true}, ok: true})
	if got := bridge.BuildHeartbeat("online").Services["vpn"]; got != VPNActive {
		t.Fatalf("egress passing: vpn = %q", got)
	}
	down := wg.New(f.cfg, f.st, &transferWG{fakeWG: f.ctrl})
	f.svc.wg = down // never brought up
	if got := bridge.BuildHeartbeat("online").Services["vpn"]; got != VPNDown {
		t.Fatalf("interface down: vpn = %q", got)
	}
}

// ND-13: a drained node stays drained across a restart.
func TestDrainSurvivesRestart(t *testing.T) {
	f, bridge, _ := newBridgeFixture(t)
	ctx := t.Context()
	var mirrored string
	f.svc.SetAPIStatusHook(func(s string) { mirrored = s })
	if res := bridge.HandleCommand(ctx, gatewayclient.Command{Action: gatewayclient.ActionDrain}); !res.OK {
		t.Fatal(res.Error)
	}
	if mirrored != "draining" || LoadStatus(ctx, f.st) != "draining" {
		t.Fatalf("drain not stored: mirror=%q stored=%q", mirrored, LoadStatus(ctx, f.st))
	}
	restarted := &GatewayBridge{svc: f.svc, status: "online"}
	restarted.RestoreStatus(LoadStatus(ctx, f.st))
	if restarted.Status() != "draining" {
		t.Fatal("restart undrained the node")
	}
	if res := restarted.HandleCommand(ctx, gatewayclient.Command{Action: gatewayclient.ActionUndrain}); !res.OK {
		t.Fatal(res.Error)
	}
	if LoadStatus(ctx, f.st) != "online" {
		t.Fatal("undrain not stored")
	}
}
