// Package wg manages the node's WireGuard server: the server keypair (stored
// in SQLite node_settings), rendering the interface config and per-client
// configs, and applying peer changes live. It carries forward the v1 template
// and wgctrl logic but sources state from the store instead of JSON files.
package wg

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/store"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	settingServerPrivateKey = "wg_server_private_key"
	settingServerPublicKey  = "wg_server_public_key"
)

// Manager owns the node's WireGuard state.
type Manager struct {
	cfg  *config.Config
	st   *store.Store
	ctrl Controller

	applyMu    sync.Mutex
	retrySync  bool // protected by applyMu, includes failed deletes
	mu         sync.RWMutex
	privateKey string
	publicKey  string

	// up is true while the interface is known to be up: set by a successful
	// bring-up, cleared when a bring-up fails or the device disappears.
	up          atomic.Bool
	onUp        func()
	quarantined func(n int)
	// retryMin and retryMax bound the bring-up retry backoff (tests shorten them).
	retryMin, retryMax time.Duration
}

// New constructs a Manager. Call Init before use, then Run.
func New(cfg *config.Config, st *store.Store, ctrl Controller) *Manager {
	return &Manager{cfg: cfg, st: st, ctrl: ctrl, retryMin: time.Second, retryMax: 5 * time.Minute}
}

// SetOnUp registers fn to run after each successful bring-up.
func (m *Manager) SetOnUp(fn func()) { m.onUp = fn }

// SetQuarantineHook registers fn to count peers disabled because their stored
// keys or addresses cannot be parsed.
func (m *Manager) SetQuarantineHook(fn func(n int)) { m.quarantined = fn }

// Up reports whether the WireGuard interface is up.
func (m *Manager) Up() bool { return m.up.Load() }

// Init loads or generates the server keypair, writes the interface config and
// brings the interface up once. A failure (for example no NET_ADMIN, a missing
// kernel module or a broken hook) is returned; Run keeps retrying it.
func (m *Manager) Init(ctx context.Context) error {
	if err := m.loadOrCreateKeys(ctx); err != nil {
		return err
	}
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	if err := os.MkdirAll(m.cfg.WGConfDir, 0o700); err != nil {
		return err
	}
	peers, err := m.st.ListPeers(ctx)
	if err != nil {
		return err
	}
	if err := m.writeServerConf(m.tunnelPeers(m.usablePeers(ctx, activePeers(peers, time.Now())))); err != nil {
		return err
	}
	if err := m.ctrl.BringUp(m.cfg.WGInterface, m.confPath()); err != nil {
		m.up.Store(false)
		return err
	}
	if err := m.st.SetPeersSynced(ctx, true); err != nil {
		return err
	}
	m.retrySync = false
	m.up.Store(true)
	if m.onUp != nil {
		go m.onUp()
	}
	return nil
}

// Run keeps the interface up until ctx ends: it retries a failed bring-up
// with backoff, notices a device that disappeared, and applies peer expiry
// once a minute. It runs whether or not the first Init succeeded.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	backoff := m.retryMin
	for {
		if !m.up.Load() {
			err := m.Init(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				slog.Warn("wireguard interface not up; retrying", "err", err, "retry_in", backoff)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = min(2*backoff, m.retryMax)
				continue
			}
			slog.Info("wireguard interface up", "iface", m.cfg.WGInterface)
			backoff = m.retryMin
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tick(ctx)
		}
	}
}

// tick is one minute of Run while the interface is up: notice a device that
// disappeared, otherwise apply peer expiry and retry failed syncs.
func (m *Manager) tick(ctx context.Context) {
	if _, err := m.ctrl.Stats(m.cfg.WGInterface); err != nil {
		slog.Warn("wireguard interface disappeared; bringing it up again", "iface", m.cfg.WGInterface, "err", err)
		m.up.Store(false)
		return
	}
	if err := m.expireOnce(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("wireguard peer sync failed", "err", err)
	}
}

// usablePeers drops peers whose keys or addresses cannot be parsed, which
// would otherwise fail the kernel sync and wg-quick up for every peer. They
// are disabled in the store, logged and counted; a later valid upsert of the
// same peer enables it again.
func (m *Manager) usablePeers(ctx context.Context, peers []*store.Peer) []*store.Peer {
	out := make([]*store.Peer, 0, len(peers))
	var bad []string
	for _, p := range peers {
		if _, err := parseDesiredPeer(m.tunnelPeer(p)); err != nil {
			slog.Error("quarantining unusable peer: disabled until the gateway provisions it again", "peer", p.ID, "err", err)
			bad = append(bad, p.ID)
			continue
		}
		out = append(out, p)
	}
	if len(bad) > 0 {
		if err := m.st.DisablePeers(ctx, bad); err != nil {
			slog.Warn("disable unusable peers failed", "err", err)
		}
		if m.quarantined != nil {
			m.quarantined(len(bad))
		}
	}
	return out
}

// ServerPublicKey returns the node's WireGuard public key.
func (m *Manager) ServerPublicKey() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.publicKey
}

// Endpoint returns host:port clients should dial.
func (m *Manager) Endpoint() string {
	return fmt.Sprintf("%s:%s", m.cfg.WGEndpointHost, m.cfg.WGEndpointPort)
}

// Stats returns a live device snapshot (transfer counters, active peers).
// Returns a zero value when the interface is not up (e.g. dev without NET_ADMIN).
func (m *Manager) Stats() DeviceStats {
	st, err := m.ctrl.Stats(m.cfg.WGInterface)
	if err != nil {
		return DeviceStats{}
	}
	return st
}

// PeerTransfers returns per-peer transfer counters keyed by WG public key.
func (m *Manager) PeerTransfers() []PeerTransfer {
	pt, err := m.ctrl.PeerTransfers(m.cfg.WGInterface)
	if err != nil {
		return nil
	}
	return pt
}

// UpsertPeer serializes the desired-state write, live update and confirmation.
func (m *Manager) UpsertPeer(ctx context.Context, in *store.Peer, gen store.GeneratedCreds) (*store.Peer, error) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	p, err := m.st.UpsertPeer(ctx, in, m.cfg.WGIPv4Subnet, gen)
	if err != nil {
		return nil, err
	}
	if err := m.apply(ctx); err != nil {
		return nil, err
	}
	p.WGSynced = true
	return p, nil
}

// DeletePeer removes a peer from desired state and reconciles the interface.
func (m *Manager) DeletePeer(ctx context.Context, id string) error {
	return m.DeletePeers(ctx, []string{id})
}

// DeletePeers removes several peers and reconciles the interface once.
func (m *Manager) DeletePeers(ctx context.Context, ids []string) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	for _, id := range ids {
		if err := m.st.DeletePeer(ctx, id); err != nil {
			m.retrySync = true
			return err
		}
	}
	return m.apply(ctx)
}

// apply runs under applyMu. A failed apply is retried on the next expiry tick.
// Startup always reconciles the full persisted set, including removals.
func (m *Manager) apply(ctx context.Context) error {
	m.retrySync = true
	peers, err := m.st.ListPeers(ctx)
	if err != nil {
		return err
	}
	active := m.tunnelPeers(m.usablePeers(ctx, activePeers(peers, time.Now())))
	if err := m.writeServerConf(active); err != nil {
		return err
	}
	if err := m.ctrl.SyncPeers(m.cfg.WGInterface, active); err != nil {
		return err
	}
	if err := m.st.SetPeersSynced(ctx, true); err != nil {
		return err
	}
	m.retrySync = false
	return nil
}

// ClientConfig renders a wg-quick config for a peer, with the private key left
// as a placeholder for the client to fill in.
func (m *Manager) ClientConfig(p *store.Peer) (string, error) {
	return renderClient(clientTplData{
		Address:         m.ClientAddresses(p),
		DNS:             m.cfg.WGDNS,
		ServerPublicKey: m.ServerPublicKey(),
		PresharedKey:    p.WGPresharedKey,
		Endpoint:        m.Endpoint(),
	})
}

// ClientAddresses is the dual-stack tunnel address list for a peer.
func (m *Manager) ClientAddresses(p *store.Peer) string {
	if p == nil {
		return ""
	}
	addrs := []string{p.WGAllowedIP}
	if v6 := m.peerIPv6CIDR(p); v6 != "" {
		addrs = append(addrs, v6)
	}
	return strings.Join(addrs, ", ")
}

func (m *Manager) loadOrCreateKeys(ctx context.Context) error {
	priv, err := m.st.GetSetting(ctx, settingServerPrivateKey)
	if err != nil {
		return err
	}
	if priv == "" {
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			return err
		}
		priv = key.String()
		pub := key.PublicKey().String()
		if err := m.st.SetSetting(ctx, settingServerPrivateKey, priv); err != nil {
			return err
		}
		if err := m.st.SetSetting(ctx, settingServerPublicKey, pub); err != nil {
			return err
		}
	}
	pub, err := m.st.GetSetting(ctx, settingServerPublicKey)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.privateKey = priv
	m.publicKey = pub
	m.mu.Unlock()
	return nil
}

func (m *Manager) writeServerConf(active []*store.Peer) error {
	m.mu.RLock()
	priv := m.privateKey
	m.mu.RUnlock()

	data, err := renderServer(serverTplData{
		Address:    m.serverAddress(),
		ListenPort: m.cfg.WGEndpointPortInt(),
		PrivateKey: priv,
		PreUp:      m.cfg.WGPreUp,
		PostUp:     m.cfg.WGPostUp,
		PreDown:    m.cfg.WGPreDown,
		PostDown:   m.cfg.WGPostDown,
		Peers:      active,
	})
	if err != nil {
		return err
	}
	return writeFileAtomic(m.confPath(), data, 0o600)
}

func activePeers(peers []*store.Peer, now time.Time) []*store.Peer {
	cutoff := now.Unix()
	out := make([]*store.Peer, 0, len(peers))
	for _, peer := range peers {
		if peer.Enabled && (peer.ExpiresAt == 0 || peer.ExpiresAt > cutoff) {
			out = append(out, peer)
		}
	}
	return out
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".wg-conf-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (m *Manager) expireOnce(ctx context.Context) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	if m.retrySync {
		return m.apply(ctx)
	}
	peers, err := m.st.ListPeers(ctx)
	if err != nil {
		return err
	}
	if !hasExpiredEnabledPeer(peers, time.Now()) {
		return nil
	}
	return m.apply(ctx)
}

func hasExpiredEnabledPeer(peers []*store.Peer, now time.Time) bool {
	cutoff := now.Unix()
	for _, peer := range peers {
		if peer.Enabled && peer.ExpiresAt > 0 && peer.ExpiresAt <= cutoff {
			return true
		}
	}
	return false
}

func (m *Manager) tunnelPeers(peers []*store.Peer) []*store.Peer {
	out := make([]*store.Peer, len(peers))
	for i, p := range peers {
		out[i] = m.tunnelPeer(p)
	}
	return out
}

func (m *Manager) tunnelPeer(p *store.Peer) *store.Peer {
	cp := *p
	cp.WGAllowedIP = m.ClientAddresses(p)
	return &cp
}

func (m *Manager) peerIPv6CIDR(p *store.Peer) string {
	if m.cfg == nil || m.cfg.WGIPv6Subnet == "" || p == nil {
		return ""
	}
	ip, _, err := net.ParseCIDR(p.WGAllowedIP)
	if err != nil {
		return ""
	}
	v4net, err := netcidr.ParseIPv4Subnet(m.cfg.WGIPv4Subnet)
	if err != nil {
		return ""
	}
	v6net, err := netcidr.ParseIPv6Subnet(m.cfg.WGIPv6Subnet)
	if err != nil {
		return ""
	}
	off, err := netcidr.HostOffset(ip, v4net)
	if err != nil {
		return ""
	}
	return netcidr.AddOffset(v6net.IP, off).String() + "/128"
}

// serverAddress returns the server's dual-stack interface addresses.
func (m *Manager) serverAddress() string {
	v4 := netcidr.HostCIDR(m.cfg.WGIPv4Subnet)
	if m.cfg.WGIPv6Subnet == "" {
		return v4
	}
	return v4 + ", " + netcidr.HostCIDR(m.cfg.WGIPv6Subnet)
}

func (m *Manager) confPath() string {
	name := m.cfg.WGInterface
	if !strings.HasSuffix(name, ".conf") {
		name += ".conf"
	}
	return filepath.Join(m.cfg.WGConfDir, name)
}
