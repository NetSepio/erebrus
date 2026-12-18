package nodeapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/node"
	"github.com/NetSepio/erebrus/internal/store"
)

// Registration retry timing (tests shorten it).
var (
	registerBaseDelay = 5 * time.Second
	registerMaxDelay  = 5 * time.Minute
)

// register performs gateway registration (tests replace it).
var register = gatewayclient.Register

// gatewayRuntime joins the node to the gateway in the background: it
// registers, retrying until the gateway accepts (ND-02), then keeps the
// control channel up. The API serves throughout and reads the credentials
// as they arrive.
type gatewayRuntime struct {
	cfg    *config.Config
	st     *store.Store
	peerID string
	did    string
	bridge *node.GatewayBridge
	// setup configures a new client (attester) before it runs.
	setup func(*gatewayclient.Client)
	// onRegistered runs once the node holds credentials, with its token.
	onRegistered func(ctx context.Context, nodeToken string)

	registered atomic.Bool
	mu         sync.RWMutex
	client     *gatewayclient.Client
	probe      *probeStatus
	// peerForward is the last hello_ack decision. A running interface is not
	// changed here. The decision is stored and applied the next time the
	// tunnel starts.
	peerForward atomic.Value // netcidr.PeerForwarding
}

// probeStatus is the last traffic-probe result shown under probe in
// /api/v2/status (I5).
type probeStatus struct {
	OK         bool              `json:"ok"`
	Error      string            `json:"error,omitempty"`
	Hint       string            `json:"hint,omitempty"`
	CheckedAt  string            `json:"checked_at,omitempty"`
	Protocols  map[string]string `json:"protocols,omitempty"`
	ReceivedAt time.Time         `json:"received_at"`
}

// Registered reports whether the node holds gateway credentials.
func (g *gatewayRuntime) Registered() bool { return g != nil && g.registered.Load() }

// Connected reports whether the control channel is up.
func (g *gatewayRuntime) Connected() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.client != nil && g.client.Connected()
}

// RequestHello sends a fresh hello when connected.
func (g *gatewayRuntime) RequestHello() {
	if g == nil {
		return
	}
	g.mu.RLock()
	c := g.client
	g.mu.RUnlock()
	if c != nil {
		c.RequestHello()
	}
}

// Probe returns the last probe result, or nil before the first.
func (g *gatewayRuntime) Probe() any {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.probe == nil {
		return nil
	}
	p := *g.probe
	return p
}

// Run registers if needed, then runs the control channel until ctx ends.
func (g *gatewayRuntime) Run(ctx context.Context) {
	nodeID, nodeToken, ok := g.credentials(ctx)
	if !ok {
		var err error
		nodeID, nodeToken, err = g.registerUntilDone(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("gateway control plane disabled", "err", err)
			}
			return
		}
	}
	g.registered.Store(true)
	if g.onRegistered != nil {
		g.onRegistered(ctx, nodeToken)
	}

	client := gatewayclient.New(g.cfg.GatewayURL, nodeID, nodeToken, g.bridge, g.bridge, g.bridge.Status)
	client.SetTokenRefresher(g.refreshToken)
	client.SetHelloAckHandler(func(ack gatewayclient.HelloAck) {
		g.noteAuthoritativeAccess(ctx, ack)
		g.checkObservedIP(ctx, "hello_ack", ack.ObservedIP)
	})
	client.SetProbeResultHandler(g.onProbeResult)
	if g.setup != nil {
		g.setup(client)
	}
	g.mu.Lock()
	g.client = client
	g.mu.Unlock()
	client.Run(ctx)
}

// credentials returns stored or configured credentials for this peer id.
func (g *gatewayRuntime) credentials(ctx context.Context) (nodeID, nodeToken string, ok bool) {
	creds, err := gatewayclient.LoadCredentials(ctx, g.st)
	if err != nil {
		slog.Warn("load gateway credentials failed", "err", err)
		creds = &gatewayclient.Credentials{}
	}
	nodeID, nodeToken = creds.NodeID, creds.NodeToken
	if nodeID == "" {
		nodeID = g.cfg.CurrentNodeID()
	}
	if nodeToken == "" {
		nodeToken = g.cfg.CurrentNodeToken()
	}
	if nodeID != "" && nodeID != g.peerID {
		slog.Warn("stored gateway node_id is not peer_id; will re-register", "stored", nodeID, "peer_id", g.peerID)
		nodeID, nodeToken = "", ""
	}
	// A GATEWAY_PUBLIC_KEY pin wins over the stored key (ND-07).
	g.cfg.SetGatewayCredentials(nodeID, nodeToken, creds.NodeKey, creds.GatewayPublicKey)
	return nodeID, nodeToken, nodeID != "" && nodeToken != ""
}

// registerUntilDone retries registration with backoff until the gateway
// accepts it or ctx ends.
func (g *gatewayRuntime) registerUntilDone(ctx context.Context) (string, string, error) {
	if !g.cfg.GatewayAutoRegister {
		return "", "", errors.New("node has no gateway credentials and GATEWAY_AUTO_REGISTER is off")
	}
	if g.cfg.EffectiveRegistrationToken() == "" {
		return "", "", errors.New("node is not registered and EREBRUS_NODE_REGISTRATION_TOKEN is not set; add it to .env and restart")
	}
	delay := registerBaseDelay
	for {
		res, err := register(ctx, gatewayclient.RegistrationInput{
			GatewayURL: g.cfg.GatewayURL, RegistrationToken: g.cfg.EffectiveRegistrationToken(),
			WalletChain: g.cfg.WalletChain, Mnemonic: g.cfg.Mnemonic, PeerID: g.peerID, DID: g.did,
			Name: g.cfg.NodeName, Region: g.cfg.Region, Zone: g.cfg.Zone,
			APIBaseURL: g.cfg.PublicAPIBaseURL(), NodeKey: g.cfg.EffectiveNodeKey(),
			AccessMode: g.cfg.Mode.GatewayAccessMode(), DeploymentProfile: g.cfg.ErebrusProfile,
		})
		if err == nil {
			g.cfg.SetGatewayCredentials(res.NodeID, res.NodeToken, res.NodeKey, res.GatewayPublicKey)
			if g.cfg.GatewayPublicKeyPinned && res.GatewayPublicKey != "" && !containsKey(g.cfg.GatewayVerifyKeys(), res.GatewayPublicKey) {
				slog.Warn("the gateway's key is not in GATEWAY_PUBLIC_KEY; gateway calls will be refused until the pin matches",
					"gateway_key", res.GatewayPublicKey)
			}
			if err := gatewayclient.SaveCredentials(ctx, g.st, &gatewayclient.Credentials{
				NodeID: res.NodeID, NodeToken: res.NodeToken, NodeKey: res.NodeKey, GatewayPublicKey: g.storedGatewayKey(res.GatewayPublicKey),
			}); err != nil {
				slog.Warn("persist gateway credentials failed", "err", err)
			}
			slog.Info("gateway registered", "node_id", res.NodeID, "observed_ip", res.ObservedIP, "country", res.Country, "city", res.City)
			g.checkObservedIP(ctx, "registration", res.ObservedIP)
			return res.NodeID, res.NodeToken, nil
		}
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		var re *gatewayclient.RegisterError
		if errors.As(err, &re) && re.Permanent() {
			slog.Error("gateway refused registration; check EREBRUS_NODE_REGISTRATION_TOKEN (retrying)", "status", re.Status, "detail", re.Body, "retry_in", registerMaxDelay)
			delay = registerMaxDelay
		} else {
			slog.Warn("gateway registration failed; retrying", "err", err, "retry_in", delay)
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, registerMaxDelay)
	}
}

func (g *gatewayRuntime) storedGatewayKey(issued string) string {
	if issued != "" {
		return issued
	}
	return g.cfg.CurrentGatewayPublicKey()
}

func (g *gatewayRuntime) refreshToken(ctx context.Context) (string, error) {
	nodeID, nodeKey, _ := g.cfg.NodeAuth()
	if nodeKey == "" {
		return "", fmt.Errorf("node_key not configured")
	}
	tok, err := gatewayclient.RefreshNodeToken(ctx, g.cfg.GatewayURL, nodeID, nodeKey)
	if err != nil {
		return "", err
	}
	g.cfg.SetGatewayCredentials("", tok, "", "")
	if err := gatewayclient.SaveCredentials(ctx, g.st, &gatewayclient.Credentials{
		NodeID: nodeID, NodeToken: tok, NodeKey: nodeKey, GatewayPublicKey: g.cfg.CurrentGatewayPublicKey(),
	}); err != nil {
		slog.Warn("persist refreshed gateway token failed", "err", err)
	}
	return tok, nil
}

// noteAuthoritativeAccess stores the gateway decision in memory and in
// node_settings. It does not change PostUp or remove the same-tunnel DROP
// on a running interface.
func (g *gatewayRuntime) noteAuthoritativeAccess(ctx context.Context, ack gatewayclient.HelloAck) {
	p := ack.PeerForwarding()
	g.peerForward.Store(p)
	g.persistPeerForwarding(ctx, p)
}

// peerForwarding returns the stored decision. No hello_ack yet is missing,
// which denies same-tunnel forwarding.
func (g *gatewayRuntime) peerForwarding() netcidr.PeerForwarding {
	v, ok := g.peerForward.Load().(netcidr.PeerForwarding)
	if !ok {
		return netcidr.PeerForwarding{Reason: "missing"}
	}
	return v
}

// checkObservedIP compares the address the gateway saw (I4) with the one the
// node advertises. A derived address that changed is stored for the next
// restart; an explicit WG_ENDPOINT_HOST is only warned about.
func (g *gatewayRuntime) checkObservedIP(ctx context.Context, where, observed string) {
	ip := net.ParseIP(observed)
	if ip == nil || (g.cfg.RunType != "debug" && !publicWhoamiIP(observed)) || sameHost(g.cfg.WGEndpointHost, ip) {
		return
	}
	if hostDerived(g.cfg) {
		if err := g.st.SetSetting(ctx, settingDerivedHost, ip.String()); err != nil {
			slog.Warn("store observed address failed", "err", err)
		}
		slog.Warn("the gateway sees this node at a different address; it is used after the next restart",
			"from", where, "observed_ip", ip.String(), "advertised", g.cfg.WGEndpointHost)
		return
	}
	slog.Warn("the gateway sees this node at a different address than WG_ENDPOINT_HOST; clients may not reach it",
		"from", where, "observed_ip", ip.String(), "WG_ENDPOINT_HOST", g.cfg.WGEndpointHost)
}

func hostDerived(cfg *config.Config) bool {
	for _, d := range cfg.Derived {
		if d.Key == "WG_ENDPOINT_HOST" {
			return d.Source != "env"
		}
	}
	return false
}

func sameHost(host string, ip net.IP) bool {
	if h := net.ParseIP(host); h != nil {
		return h.Equal(ip)
	}
	// A hostname: resolve it rather than warn on every connect.
	addrs, err := net.LookupIP(host)
	if err != nil {
		return true
	}
	for _, a := range addrs {
		if a.Equal(ip) {
			return true
		}
	}
	return false
}

func containsKey(keys []string, k string) bool {
	for _, v := range keys {
		if v == k {
			return true
		}
	}
	return false
}

// probeHints tell the operator where to look for each probe failure (I5).
var probeHints = map[string]string{
	gatewayclient.ProbeProvisionFailed: "the gateway could not add its test peer: check that the node API port (HTTP_PORT) is reachable from the gateway",
	gatewayclient.ProbeNoHandshake:     "no WireGuard handshake: open UDP WG_PORT in the host and cloud firewalls, and check WG_ENDPOINT_HOST",
	gatewayclient.ProbeNoDNS:           "DNS through the tunnel failed: check WG_DNS and that the node can reach it",
	gatewayclient.ProbeNoEgress:        "tunnel traffic does not reach the internet: see the egress readiness check (ip_forward, NAT on the default-route interface, host FORWARD rules)",
	gatewayclient.ProbeWrongExitIP:     "tunnel traffic leaves from another address than WG_ENDPOINT_HOST: check the host's outbound routing",
}

func (g *gatewayRuntime) onProbeResult(res gatewayclient.ProbeResult) {
	st := &probeStatus{
		OK: res.OK, Error: res.Error, CheckedAt: res.CheckedAt,
		Protocols: res.Protocols, ReceivedAt: time.Now().UTC(),
	}
	if !res.OK {
		st.Hint = probeHints[res.Error]
		if st.Hint == "" {
			st.Hint = "the gateway hides this node until its traffic probe passes"
		}
	}
	g.mu.Lock()
	prev := g.probe
	g.probe = st
	g.mu.Unlock()

	switch {
	case !res.OK:
		slog.Warn("gateway traffic probe failed; the node is hidden from the directory until it passes",
			"error", res.Error, "hint", st.Hint, "protocols", res.Protocols, "checked_at", res.CheckedAt)
	case prev != nil && !prev.OK:
		slog.Info("gateway traffic probe passes again", "protocols", res.Protocols, "checked_at", res.CheckedAt)
	default:
		slog.Debug("gateway traffic probe passed", "checked_at", res.CheckedAt)
	}
}
