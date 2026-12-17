// Package node is the node's core service: it ties the SQLite store and the
// WireGuard manager together to provision peers and build credential bundles.
// Phase 2 extends Service with sing-box (VLESS/Hysteria2) provisioning; the
// api.Provisioner interface it satisfies stays unchanged.
package node

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/api"
	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netenv"
	"github.com/NetSepio/erebrus/internal/pq"
	"github.com/NetSepio/erebrus/internal/stealth"
	"github.com/NetSepio/erebrus/internal/store"
	"github.com/NetSepio/erebrus/internal/telemetry"
	"github.com/NetSepio/erebrus/internal/wg"
	"github.com/google/uuid"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// Service provisions peers across all protocols and renders credential bundles.
type Service struct {
	cfg       *config.Config
	st        *store.Store
	wg        *wg.Manager
	stealth   *stealth.Manager
	metrics   *telemetry.Metrics
	startedAt time.Time
	apiStatus func(string)

	// pqKeys opens sealed PSKs; nil means this node does not accept them.
	pqKeys *pq.Keyring
	nodeID string

	// egress is the egress self-check; nil leaves services.vpn at active
	// while WireGuard is up.
	egress EgressStatus
}

// EgressStatus reports the most recent egress self-check.
type EgressStatus interface {
	Last() (netenv.EgressResult, bool)
}

// SetEgress sets the egress self-check that VPNState consults.
func (s *Service) SetEgress(e EgressStatus) { s.egress = e }

// VPN states reported in services.vpn (I6).
const (
	VPNActive   = "active"
	VPNDegraded = "degraded"
	VPNDown     = "down"
)

// VPNState is the live services.vpn value: down while the WireGuard
// interface is not up, degraded while the egress self-check has not passed,
// active otherwise.
func (s *Service) VPNState() string {
	if !s.wg.Up() {
		return VPNDown
	}
	if s.egress == nil {
		return VPNActive
	}
	if last, ok := s.egress.Last(); !ok || !last.OK {
		return VPNDegraded
	}
	return VPNActive
}

// New constructs the node service. stealthMgr may be nil when the stealth
// carriers are not in use.
func New(cfg *config.Config, st *store.Store, wgm *wg.Manager, stealthMgr *stealth.Manager, m *telemetry.Metrics) *Service {
	return &Service{cfg: cfg, st: st, wg: wgm, stealth: stealthMgr, metrics: m, startedAt: time.Now()}
}

// SetPQ enables sealed PSK intake. nodeID is this node's peer ID, which a
// sealed PSK must name.
func (s *Service) SetPQ(keys *pq.Keyring, nodeID string) {
	s.pqKeys = keys
	s.nodeID = nodeID
}

// SetAPIStatusHook mirrors drain/online state to the HTTP /api/v2/status field.
func (s *Service) SetAPIStatusHook(fn func(string)) { s.apiStatus = fn }

// ResyncPeers deletes local peers not present in the authoritative peer_ids list
// from the gateway, applying WireGuard once for the whole batch. Probe peers
// are never deleted here: the gateway does not list them. Returns peer ids
// the gateway listed that are missing locally.
func (s *Service) ResyncPeers(ctx context.Context, keep []string) ([]string, error) {
	want := map[string]struct{}{}
	for _, id := range keep {
		want[id] = struct{}{}
	}
	peers, err := s.st.ListPeers(ctx)
	if err != nil {
		return nil, err
	}
	have := map[string]struct{}{}
	var drop []string
	for _, p := range peers {
		have[p.ID] = struct{}{}
		if _, ok := want[p.ID]; !ok && !IsProbePeer(p.ID) {
			drop = append(drop, p.ID)
		}
	}
	if len(drop) > 0 {
		if err := s.wg.DeletePeers(ctx, drop); err != nil {
			return nil, err
		}
		if s.metrics != nil {
			s.metrics.PeerDeprovisioned.Add(float64(len(drop)))
			s.updatePeerGauge(ctx)
		}
	}
	var missing []string
	for id := range want {
		if _, ok := have[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// Stats returns coarse public aggregates for the local dashboard. It exposes
// only totals — never per-client rows.
func (s *Service) Stats(ctx context.Context) (*api.NodeStats, error) {
	peers, err := s.st.ListPeers(ctx)
	if err != nil {
		return nil, err
	}
	live := s.wg.Stats()
	protocols := []string{"wireguard"}
	if s.cfg.EnableStealth {
		protocols = append(protocols, "vless-reality", "hysteria2")
	}
	return &api.NodeStats{
		Status:         "online",
		Version:        s.cfg.Version,
		Region:         s.cfg.Region,
		Zone:           s.cfg.Zone,
		Protocols:      protocols,
		TotalPeers:     len(clientPeers(peers)),
		ConnectedPeers: clientConnected(s.wg.PeerTransfers(), probeKeys(peers), time.Now()),
		RxBytes:        live.RxBytes,
		TxBytes:        live.TxBytes,
		UptimeSec:      int64(time.Since(s.startedAt).Seconds()),
	}, nil
}

// UpsertPeer creates or updates a peer and returns its credential bundle. The
// store allocates the WireGuard IP and persists generated proxy credentials
// atomically; the WireGuard interface is then synced live.
func (s *Service) UpsertPeer(ctx context.Context, id string, req api.PeerRequest) (*api.CredentialBundle, error) {
	if id == "" {
		id = uuid.NewString()
	}
	// Validation accepts keys with surrounding whitespace, so store them
	// trimmed: WireGuard sync parses every stored key, and one it cannot parse
	// fails the sync for every peer on this node.
	req.WGPublicKey = strings.TrimSpace(req.WGPublicKey)
	req.WGPresharedKey = strings.TrimSpace(req.WGPresharedKey)
	if err := validatePeerInput(id, req); err != nil {
		return nil, fmt.Errorf("%w: %w", api.ErrInvalidPeer, err)
	}
	psk, sealed, err := s.peerPSK(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", api.ErrInvalidPeer, err)
	}
	gen := store.GeneratedCreds{
		ProxyUUID:     uuid.NewString(),
		ProxyPassword: randomToken(24),
	}
	in := &store.Peer{
		ID:             id,
		Name:           req.Name,
		Wallet:         req.Wallet,
		WGPublicKey:    req.WGPublicKey,
		WGPresharedKey: psk,
		PSKSealed:      sealed,
		Enabled:        true,
		ExpiresAt:      req.ExpiresAt,
	}
	peer, err := s.wg.UpsertPeer(ctx, in, gen)
	if err != nil {
		return nil, err
	}
	if peer.ExpiresAt > 0 && peer.ExpiresAt <= time.Now().Unix() {
		return nil, fmt.Errorf("%w: peer expired during provisioning", api.ErrInvalidPeer)
	}
	if s.metrics != nil {
		s.metrics.PeerProvisioned.Inc()
		s.updatePeerGauge(ctx)
	}
	return s.buildBundle(peer)
}

// peerPSK returns the PSK to install and whether it arrived sealed. A sealed
// PSK is opened here and checked against this request, this node and its
// expiry; the error says why without containing key material.
func (s *Service) peerPSK(req api.PeerRequest) (string, bool, error) {
	if req.WGPSKSealed == "" {
		return req.WGPresharedKey, false, nil
	}
	if s.pqKeys == nil || s.nodeID == "" {
		return "", false, fmt.Errorf("sealed PSK: this node has no PQ identity")
	}
	psk, err := s.pqKeys.OpenPSK(req.WGPSKSealed, pq.Binding{
		ClientWGPublicKey: strings.TrimSpace(req.WGPublicKey),
		NodeWGPublicKey:   s.wg.ServerPublicKey(),
		NodeID:            s.nodeID,
	})
	if err != nil {
		return "", false, fmt.Errorf("sealed PSK: %w", err)
	}
	return psk, true, nil
}

// DeletePeer removes a peer and re-syncs WireGuard. Idempotent.
func (s *Service) DeletePeer(ctx context.Context, id string) error {
	if err := s.wg.DeletePeer(ctx, id); err != nil {
		return err
	}
	if s.metrics != nil {
		s.metrics.PeerDeprovisioned.Inc()
		s.updatePeerGauge(ctx)
	}
	return nil
}

// Credentials re-fetches the bundle for an existing peer.
func (s *Service) Credentials(ctx context.Context, id string) (*api.CredentialBundle, error) {
	peer, err := s.st.GetPeer(ctx, id)
	if err != nil {
		return nil, err
	}
	if !peer.Enabled || (peer.ExpiresAt > 0 && peer.ExpiresAt <= time.Now().Unix()) {
		return nil, store.ErrNotFound
	}
	if !peer.WGSynced {
		return nil, api.ErrPeerPending
	}
	return s.buildBundle(peer)
}

// ListPeers returns metadata-only peer info.
func (s *Service) ListPeers(ctx context.Context) ([]api.PeerInfo, error) {
	peers, err := s.st.ListPeers(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	out := make([]api.PeerInfo, 0, len(peers))
	for _, p := range peers {
		enabled := p.WGSynced && p.Enabled && (p.ExpiresAt == 0 || p.ExpiresAt > now)
		out = append(out, api.PeerInfo{
			ID: p.ID, Name: p.Name, WGAllowedIP: p.WGAllowedIP,
			Enabled: enabled, CreatedAt: p.CreatedAt, ExpiresAt: p.ExpiresAt,
		})
	}
	return out, nil
}

func validatePeerInput(id string, req api.PeerRequest) error {
	for name, value := range map[string]string{"id": id, "name": req.Name, "wallet": req.Wallet} {
		if len(value) > 256 || strings.ContainsAny(value, "\r\n\x00") {
			return fmt.Errorf("invalid peer %s", name)
		}
	}
	if _, err := wgtypes.ParseKey(strings.TrimSpace(req.WGPublicKey)); err != nil {
		return fmt.Errorf("invalid WireGuard public key: %w", err)
	}
	if req.WGPresharedKey != "" && req.WGPSKSealed != "" {
		return fmt.Errorf("wg_preshared_key and wg_psk_sealed are mutually exclusive")
	}
	if req.WGPresharedKey != "" {
		if _, err := wgtypes.ParseKey(strings.TrimSpace(req.WGPresharedKey)); err != nil {
			return fmt.Errorf("invalid WireGuard preshared key: %w", err)
		}
	}
	if len(req.WGPSKSealed) > pq.MaxSealedLen {
		return pq.ErrSealedSize
	}
	if req.ExpiresAt > 0 && req.ExpiresAt <= time.Now().Unix() {
		return fmt.Errorf("peer expiration must be in the future")
	}
	return nil
}

func (s *Service) buildBundle(p *store.Peer) (*api.CredentialBundle, error) {
	// A sealed PSK is never echoed: the client generated it and already holds
	// it. Render every client-facing artefact from a copy without it.
	pskMode := ""
	if p.PSKSealed {
		redacted := *p
		redacted.WGPresharedKey = ""
		p = &redacted
		pskMode = api.PSKModeSealed
	}
	conf, err := s.wg.ClientConfig(p)
	if err != nil {
		return nil, err
	}
	bundle := &api.CredentialBundle{
		BundleVersion: api.BundleVersion,
		NodeID:        s.cfg.CurrentNodeID(),
		ID:            p.ID,
		IssuedAt:      time.Now().Unix(),
		ExpiresAt:     p.ExpiresAt,
		WireGuard: api.WireGuardBundle{
			ClientConf:      conf,
			ServerPublicKey: s.wg.ServerPublicKey(),
			Endpoint:        s.wg.Endpoint(),
			Address:         s.wg.ClientAddresses(p),
			DNS:             s.cfg.WGDNS,
			PSKMode:         pskMode,
		},
	}
	// Stealth carriers (when enabled): the same WireGuard tunnel, wrapped in a
	// DPI-resistant transport for clients whose UDP is blocked.
	if s.stealth != nil && s.stealth.Enabled() {
		label := p.Name
		if label == "" {
			label = s.cfg.NodeName
		}
		ps := s.stealth.BuildPeer(label, s.wg.ServerPublicKey(), s.wg.ClientAddresses(p), p.WGPresharedKey)
		bundle.VLESSURI = ps.VLESSURI
		bundle.Hysteria2URI = ps.Hysteria2URI
		bundle.SingboxProfile = ps.SingboxProfile
		bundle.Transports = []api.TransportEntry{
			{Kind: "direct_wireguard_udp", URI: s.wg.Endpoint()},
			{Kind: "vless_reality_tcp", URI: ps.VLESSURI},
			{Kind: "hysteria2_quic_udp", URI: ps.Hysteria2URI},
		}
	}
	return bundle, nil
}

func (s *Service) updatePeerGauge(ctx context.Context) {
	peers, err := s.st.ListPeers(ctx)
	if err != nil {
		return
	}
	s.metrics.WGPeers.Set(float64(len(clientPeers(peers))))
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
