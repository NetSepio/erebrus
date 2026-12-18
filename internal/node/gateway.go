package node

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"

	droppkg "github.com/NetSepio/erebrus/internal/drop"
	"github.com/NetSepio/erebrus/internal/firewall"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/networkpolicy"
	"github.com/NetSepio/erebrus/internal/pq"
	"github.com/NetSepio/erebrus/internal/privdns"
	"github.com/NetSepio/erebrus/internal/registrar"
	"github.com/NetSepio/erebrus/internal/serviceagent"
	"github.com/NetSepio/erebrus/internal/speedtest"
	"github.com/NetSepio/erebrus/internal/store"
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/mem"
)

// GatewayBridge implements gatewayclient.SnapshotProvider and CommandHandler.
type GatewayBridge struct {
	svc       *Service
	peerID    string
	did       string
	nodeID    string
	speedtest *speedtest.Cache
	agent     *serviceagent.Agent
	fw        *firewall.Client
	drop      *droppkg.Service
	pq        *pq.Advertiser

	mu     sync.RWMutex
	status string

	lastUsage map[string]usageCounters

	// networkApplied is set only after sync_network validates and the
	// version is stored. A rejected snapshot leaves it unchanged.
	networkApplied bool
	networkID      string
	networkVersion int64
	// onNetworkSnapshot receives the stored document after it validates.
	// The DNS forwarder builds its private hook from that document.
	onNetworkSnapshot func(stored string)
}

// appliedNetworkSnapshot is the stored sync_network document. Grants are
// validated by networkpolicy. Name fields are kept so a forwarder can build
// a privdns.Snapshot. Rules are not installed.
type appliedNetworkSnapshot struct {
	networkpolicy.Snapshot
	DNSLabel  string            `json:"dns_label,omitempty"`
	DNSSuffix string            `json:"dns_suffix,omitempty"`
	Members   []privdns.Member  `json:"members,omitempty"`
	Services  []privdns.Service `json:"services,omitempty"`
}

type usageCounters struct {
	rx int64
	tx int64
}

// NewGatewayBridge wires the node service to the gateway control plane.
func NewGatewayBridge(svc *Service, peerID, did, nodeID string, speedtestCache *speedtest.Cache, agent *serviceagent.Agent, fw *firewall.Client, dropService *droppkg.Service) *GatewayBridge {
	return &GatewayBridge{
		svc:       svc,
		peerID:    peerID,
		did:       did,
		nodeID:    nodeID,
		speedtest: speedtestCache,
		agent:     agent,
		fw:        fw,
		drop:      dropService,
		status:    "online",
		lastUsage: map[string]usageCounters{},
	}
}

// SetPQ sets the source of capabilities.pq for hello. nil sends none.
func (g *GatewayBridge) SetPQ(a *pq.Advertiser) { g.pq = a }

// pqCapability maps the node's PQ capability onto the wire struct.
func (g *GatewayBridge) pqCapability() *gatewayclient.PQCapability {
	c := g.pq.Capability()
	if c == nil {
		return nil
	}
	return &gatewayclient.PQCapability{
		V: c.V, PSKRecipient: c.PSKRecipient, PSKRecipientSig: c.PSKRecipientSig,
		APITLSSPKISHA256: c.APITLSSPKISHA256,
	}
}

// Status returns the node's operational status for heartbeats.
func (g *GatewayBridge) Status() string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.status
}

// SetStatus sets online/draining and updates the public API status mirror.
// The state is stored, so a drained node stays drained across restarts.
func (g *GatewayBridge) SetStatus(status string) {
	g.mu.Lock()
	g.status = status
	g.mu.Unlock()
	if err := g.svc.st.SetSetting(context.Background(), DrainStateKey, status); err != nil {
		slog.Warn("could not store drain state; it resets on restart", "status", status, "err", err)
	}
	if g.svc.apiStatus != nil {
		g.svc.apiStatus(status)
	}
}

// DrainStateKey is the node_settings key holding online/draining.
const DrainStateKey = "node_status"

// NetworkGrantAppliedKey is the last sync_network snapshot that validated.
// The version inside it is the applied version. Name fields in that
// document are kept. A failed command does not write this key.
const NetworkGrantAppliedKey = "network_grant_applied"

// SetAppliedNetworkHook is called with the stored snapshot after
// sync_network validates. Nil is ignored. The DNS forwarder uses it to
// set or clear its private-name hook.
func (g *GatewayBridge) SetAppliedNetworkHook(fn func(stored string)) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.onNetworkSnapshot = fn
	g.mu.Unlock()
}

// LoadStatus returns the stored online/draining state, online by default.
func LoadStatus(ctx context.Context, st *store.Store) string {
	v, err := st.GetSetting(ctx, DrainStateKey)
	if err == nil && v == "draining" {
		return "draining"
	}
	return "online"
}

// RestoreStatus sets the bridge to the stored state without writing it back.
func (g *GatewayBridge) RestoreStatus(status string) {
	g.mu.Lock()
	g.status = status
	g.mu.Unlock()
}

func (g *GatewayBridge) BuildHello(_ string) gatewayclient.Hello {
	cfg := g.svc.cfg
	eps := gatewayclient.Endpoints{
		WireGuard: gatewayclient.WireGuardEndpoint{
			Host:      cfg.WGEndpointHost,
			Port:      cfg.WGEndpointPortInt(),
			PublicKey: g.svc.wg.ServerPublicKey(),
		},
	}
	if p := g.svc.stealth.ActiveParams(); p.Enabled {
		obfs := ""
		if cfg.Hysteria2ObfsPassword != "" {
			obfs = "salamander"
		}
		eps.VLESSReality = gatewayclient.VLESSEndpoint{
			BootstrapUUID: p.VLESSBootstrapUUID,
			Port:          cfg.VLESSPortInt(),
			PublicKey:     p.RealityPublicKey,
			ShortIDs:      []string{p.RealityShortID},
			SNI:           p.SNI,
		}
		eps.Hysteria2 = gatewayclient.Hysteria2Endpoint{
			Port: cfg.Hysteria2PortInt(),
			Obfs: obfs,
		}
	}
	services := g.serviceSnapshot()
	return gatewayclient.Hello{
		NodeID:  g.peerID,
		Version: cfg.Version,
		Identity: gatewayclient.Identity{
			PeerID: g.peerID,
			DID:    g.did,
			IPHash: registrar.HashIP(cfg.WGEndpointHost),
		},
		Spec: gatewayclient.Spec{
			CPU:    fmt.Sprintf("%d CPU", runtime.NumCPU()),
			MemMB:  hostMemMB(),
			Region: cfg.Region,
			Zone:   cfg.Zone,
			IP:     cfg.WGEndpointHost,
		},
		Capabilities: gatewayclient.Capabilities{
			AccessMode: cfg.Mode.GatewayAccessMode(),
			Drop:       g.dropCapability(),
			PQ:         g.pqCapability(),
			Services:   map[string]string{"vpn": services["vpn"]},
		},
		Endpoints:         eps,
		DeploymentProfile: cfg.ErebrusProfile,
		Services:          services,
	}
}

func (g *GatewayBridge) BuildHeartbeat(status string) gatewayclient.Heartbeat {
	live := g.svc.wg.Stats()
	peers, peersErr := g.svc.st.ListPeers(context.Background())
	var pqPeers *int
	connected := live.Connected
	if peersErr != nil {
		slog.Warn("peer list unavailable; omitting wg_peers_pq", "err", peersErr)
		peers = nil
	} else {
		// Probe peers are the gateway's own test tunnels, not clients (I7).
		connected = clientConnected(g.svc.wg.PeerTransfers(), probeKeys(peers), time.Now())
		peers = clientPeers(peers)
		n := countSealedPeers(peers, time.Now())
		pqPeers = &n
	}
	versions := map[string]string{
		"node":    g.svc.cfg.Version,
		"singbox": "1.11.15",
	}
	var dropStatus *gatewayclient.DropStatus
	if g.drop != nil {
		snapshot := g.drop.Snapshot()
		dropStatus = &gatewayclient.DropStatus{
			State: snapshot.State, KuboVersion: snapshot.KuboVersion,
			RepoSizeBytes: snapshot.RepoSizeBytes, StorageMaxBytes: snapshot.StorageMaxBytes,
			NumObjects: snapshot.NumObjects,
		}
		if snapshot.KuboVersion != "" {
			versions["kubo"] = snapshot.KuboVersion
		}
	}
	services := g.serviceSnapshot()
	return gatewayclient.Heartbeat{
		TS:     time.Now().Unix(),
		Status: status,
		Load: gatewayclient.Load{
			WGPeersRegistered: len(peers),
			WGPeersConnected:  connected,
			WGPeersPQ:         pqPeers,
			ProxySessions:     0,
			CPUPct:            g.cpuUsedPct(),
			MemPct:            memUsedPct(),
			RxBytes:           live.RxBytes,
			TxBytes:           live.TxBytes,
		},
		Speedtest:    g.cachedSpeedtest(),
		Versions:     versions,
		Services:     services,
		Capabilities: &gatewayclient.Capabilities{Services: map[string]string{"vpn": services["vpn"]}},
		Drop:         dropStatus,
	}
}

// countSealedPeers counts confirmed, enabled, unexpired peers whose PSK arrived sealed.
func countSealedPeers(peers []*store.Peer, now time.Time) int {
	n := 0
	for _, p := range peers {
		if p.WGSynced && p.PSKSealed && p.Enabled && (p.ExpiresAt == 0 || p.ExpiresAt > now.Unix()) {
			n++
		}
	}
	return n
}

func (g *GatewayBridge) serviceSnapshot() map[string]string {
	services := map[string]string{"vpn": g.svc.VPNState()}
	if g.agent == nil {
		if g.drop != nil {
			services["drop"] = g.drop.Snapshot().State
		}
		return services
	}
	for name, state := range g.agent.Snapshot() {
		if name == "vpn" {
			continue // the live state above wins over the agent's static entry
		}
		services[name] = state
	}
	if g.drop != nil {
		services["drop"] = g.drop.Snapshot().State
	}
	return services
}

func (g *GatewayBridge) dropCapability() *gatewayclient.DropCapability {
	if g.drop == nil {
		return nil
	}
	return &gatewayclient.DropCapability{
		Enabled:              g.drop.Enabled(),
		AcceptsPublicUploads: g.drop.AcceptsPublicUploads(),
		WebUIAvailable:       g.drop.WebUIAvailable(),
	}
}

func (g *GatewayBridge) cachedSpeedtest() gatewayclient.Speedtest {
	if g.speedtest == nil {
		return gatewayclient.Speedtest{}
	}
	return g.speedtest.Get()
}

func (g *GatewayBridge) BuildUsageReport() gatewayclient.UsageReport {
	ctx := context.Background()
	peers, err := g.svc.st.ListPeers(ctx)
	if err != nil {
		return gatewayclient.UsageReport{TS: time.Now().Unix()}
	}
	byKey := map[string]string{}
	for _, p := range peers {
		if IsProbePeer(p.ID) {
			continue // probe traffic is not client usage (I7)
		}
		byKey[p.WGPublicKey] = p.ID
	}
	transfers := g.svc.wg.PeerTransfers()
	out := make([]gatewayclient.PeerUsage, 0)
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, tr := range transfers {
		peerID, ok := byKey[tr.WGPublicKey]
		if !ok {
			continue
		}
		prev := g.lastUsage[peerID]
		dRx := tr.RxBytes - prev.rx
		dTx := tr.TxBytes - prev.tx
		if dRx < 0 {
			dRx = tr.RxBytes
		}
		if dTx < 0 {
			dTx = tr.TxBytes
		}
		g.lastUsage[peerID] = usageCounters{rx: tr.RxBytes, tx: tr.TxBytes}
		if dRx == 0 && dTx == 0 {
			continue
		}
		out = append(out, gatewayclient.PeerUsage{
			PeerID:        peerID,
			RxBytesDelta:  dRx,
			TxBytesDelta:  dTx,
			LastHandshake: tr.LastHandshake,
		})
	}
	return gatewayclient.UsageReport{TS: time.Now().Unix(), Peers: out}
}

// AppliedNetworkVersion reports the sync_network version recorded after a
// snapshot validated. The second result is false until that happens.
func (g *GatewayBridge) AppliedNetworkVersion() (networkID string, version int64, ok bool) {
	if g == nil {
		return "", 0, false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.networkApplied {
		return "", 0, false
	}
	return g.networkID, g.networkVersion, true
}

// acceptNetworkSnapshot validates args and records the snapshot version.
// It does not change firewall scripts, so the same-tunnel DROP stays.
// DNS names in the document are stored with the grants.
func (g *GatewayBridge) acceptNetworkSnapshot(ctx context.Context, raw json.RawMessage) error {
	if g == nil || g.svc == nil || g.svc.st == nil {
		return fmt.Errorf("network grants cannot be recorded")
	}
	var snap appliedNetworkSnapshot
	if len(strings.TrimSpace(string(raw))) == 0 || json.Unmarshal(raw, &snap) != nil {
		return fmt.Errorf("invalid args")
	}
	snap.NetworkID = strings.TrimSpace(snap.NetworkID)
	if _, err := networkpolicy.Rules(snap.Snapshot); err != nil {
		return err
	}
	encoded, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if err := g.svc.st.SetSetting(ctx, NetworkGrantAppliedKey, string(encoded)); err != nil {
		return err
	}
	g.mu.Lock()
	g.networkID = snap.NetworkID
	g.networkVersion = snap.Version
	g.networkApplied = true
	hook := g.onNetworkSnapshot
	g.mu.Unlock()
	if hook != nil {
		hook(string(encoded))
	}
	return nil
}

func (g *GatewayBridge) HandleCommand(ctx context.Context, cmd gatewayclient.Command) gatewayclient.CommandResult {
	res := gatewayclient.CommandResult{RequestID: cmd.RequestID, OK: true}
	switch cmd.Action {
	case gatewayclient.ActionDrain:
		g.SetStatus("draining")
	case gatewayclient.ActionUndrain:
		g.SetStatus("online")
	case gatewayclient.ActionRotateReality:
		if g.svc.stealth == nil {
			res.OK = false
			res.Error = "stealth not enabled"
			return res
		}
		if _, err := g.svc.stealth.RotateReality(ctx); err != nil {
			res.OK = false
			res.Error = err.Error()
		}
	case gatewayclient.ActionResyncPeers:
		// peer_ids is the authoritative list. Missing or misspelt arguments
		// must not read as "keep nothing", so the key is required and an
		// empty list needs confirm_empty: true.
		var args struct {
			PeerIDs      *[]string `json:"peer_ids"`
			ConfirmEmpty bool      `json:"confirm_empty"`
		}
		if len(cmd.Args) == 0 || json.Unmarshal(cmd.Args, &args) != nil || args.PeerIDs == nil {
			res.OK = false
			res.Error = "invalid args: peer_ids is required"
			return res
		}
		if len(*args.PeerIDs) == 0 && !args.ConfirmEmpty {
			res.OK = false
			res.Error = "refused: an empty peer_ids deletes every peer; send confirm_empty: true to do that"
			return res
		}
		missing, err := g.svc.ResyncPeers(ctx, *args.PeerIDs)
		if err != nil {
			res.OK = false
			res.Error = err.Error()
			return res
		}
		if len(missing) > 0 {
			b, _ := json.Marshal(map[string]any{"missing_on_node": missing})
			res.Error = string(b)
		}
	case gatewayclient.ActionSyncApps:
		// Phase 5 — acknowledge without effect in v2.0.
	case gatewayclient.ActionSyncFirewall:
		if g.fw == nil {
			res.OK = false
			res.Error = "firewall not configured"
			return res
		}
		var err error
		res.PolicyVersion, err = g.fw.Sync(ctx, cmd.Args)
		if err != nil {
			res.OK = false
			res.Error = err.Error()
		}
	case gatewayclient.ActionRestartFirewall:
		if g.fw == nil {
			res.OK = false
			res.Error = "firewall not configured"
			return res
		}
		if err := g.fw.Restart(ctx); err != nil {
			res.OK = false
			res.Error = err.Error()
		}
	case gatewayclient.ActionResetFirewallCredentials:
		if g.fw == nil {
			res.OK = false
			res.Error = "firewall not configured"
			return res
		}
		if err := g.fw.ResetCredentials(ctx); err != nil {
			res.OK = false
			res.Error = err.Error()
		}
	case gatewayclient.ActionSetFirewallCredentials:
		if g.fw == nil {
			res.OK = false
			res.Error = "firewall not configured"
			return res
		}
		var args struct {
			AdminUser     string `json:"admin_user"`
			AdminPassword string `json:"admin_password"`
		}
		if err := json.Unmarshal(cmd.Args, &args); err != nil || args.AdminPassword == "" {
			res.OK = false
			res.Error = "invalid args"
			return res
		}
		if err := g.fw.SetAdminPassword(ctx, args.AdminUser, args.AdminPassword); err != nil {
			res.OK = false
			res.Error = err.Error()
		}
	case gatewayclient.ActionSyncNetwork:
		// Validate the snapshot and record its version. Do not install
		// rules and do not remove the same-tunnel DROP.
		if err := g.acceptNetworkSnapshot(ctx, cmd.Args); err != nil {
			res.OK = false
			res.Error = err.Error()
		}
	default:
		res.OK = false
		res.Error = "unknown action"
	}
	return res
}

func hostMemMB() int {
	vm, err := mem.VirtualMemory()
	if err != nil {
		return 0
	}
	return int(vm.Total / (1024 * 1024))
}

func memUsedPct() float64 {
	vm, err := mem.VirtualMemory()
	if err != nil {
		return 0
	}
	return vm.UsedPercent
}

func (g *GatewayBridge) cpuUsedPct() float64 {
	pct, err := cpu.PercentWithContext(context.Background(), 0, false)
	if err != nil || len(pct) == 0 {
		return 0
	}
	return pct[0]
}
