package peerpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/networkpolicy"
	"github.com/NetSepio/erebrus/internal/privdns"
)

const (
	// SettingDecision is the last same-tunnel statement from the gateway.
	SettingDecision = "peer_forwarding_decision"
	// SettingNetworks is the private networks this node holds, including
	// the version of each one the gateway closed.
	SettingNetworks = "network_grant_applied"
)

// Settings is the part of the node store the manager uses.
type Settings interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
}

// Config describes the node's tunnel.
type Config struct {
	// V4 and V6 are the WireGuard networks. V6 is nil when IPv6 is off.
	V4, V6 *net.IPNet
	// NodeAddrs are the node's own tunnel addresses.
	NodeAddrs []net.IP
	// PeerID is this node's id. A snapshot for another node is refused.
	PeerID string
	// Up reports whether the WireGuard interface, and so the chain, exists.
	Up func() bool
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Status is the policy in force.
type Status struct {
	// Open is true when every member may reach every other member.
	Open     bool
	Decision netcidr.PeerForwarding
	Networks int
	Flows    int
	Names    int
}

type storedDecision struct {
	Mode       string    `json:"mode,omitempty"`
	Forwarding string    `json:"forwarding,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	FreshUntil time.Time `json:"fresh_until,omitempty"`
}

type storedNetworks struct {
	Networks []networkpolicy.Snapshot `json:"networks"`
}

// Manager holds the gateway's decision and the node's private networks and
// writes the resulting rules. All methods are safe for concurrent use.
type Manager struct {
	cfg Config
	st  Settings
	fw  Firewall

	mu       sync.Mutex
	decision netcidr.PeerForwarding
	networks map[string]networkpolicy.Snapshot
	// applied is the rule set last written per family; empty before the
	// first write and after the interface went away.
	applied   [2]string
	status    Status
	logged    string
	namesHook func(privdns.Table)
	namesKey  string
}

// New builds a manager with nothing allowed. Call Load, then Reconcile
// whenever the interface comes up, and Run for expiry.
func New(cfg Config, st Settings, fw Firewall) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Manager{
		cfg: cfg, st: st, fw: fw,
		decision: netcidr.PeerForwarding{Reason: "missing"},
		networks: map[string]networkpolicy.Snapshot{},
	}
}

// Load reads the stored decision and networks. Anything missing or
// unreadable is left out, which denies.
func (m *Manager) Load(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if raw, err := m.st.GetSetting(ctx, SettingDecision); err != nil {
		slog.Warn("load same-tunnel decision failed; members stay isolated", "err", err)
	} else if strings.TrimSpace(raw) != "" {
		var doc storedDecision
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			slog.Warn("stored same-tunnel decision is not valid JSON; members stay isolated", "err", err)
		} else {
			m.decision = netcidr.PeerForwarding{Mode: doc.Mode, Forwarding: doc.Forwarding, Reason: doc.Reason, FreshUntil: doc.FreshUntil}
		}
	}
	raw, err := m.st.GetSetting(ctx, SettingNetworks)
	if err != nil {
		slog.Warn("load private networks failed; none are applied", "err", err)
		return
	}
	var doc storedNetworks
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &doc) != nil {
		return
	}
	for _, snap := range doc.Networks {
		if err := networkpolicy.Validate(snap, m.subnets(), m.cfg.NodeAddrs); err != nil {
			slog.Warn("stored private network ignored", "network_id", snap.NetworkID, "err", err)
			continue
		}
		m.networks[snap.NetworkID] = snap
	}
}

// SetNamesHook registers fn to receive the private name table each time it
// changes, and calls it once with the current table.
func (m *Manager) SetNamesHook(fn func(privdns.Table)) {
	m.mu.Lock()
	m.namesHook = fn
	m.namesKey = ""
	m.mu.Unlock()
	_ = m.Reconcile(context.Background(), false)
}

// Status returns the policy computed by the last Reconcile.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// SetDecision records the gateway's statement and applies it to the running
// interface. The statement is kept even when the firewall write fails; Run
// retries the write.
func (m *Manager) SetDecision(ctx context.Context, p netcidr.PeerForwarding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.decision = p
	raw, err := json.Marshal(storedDecision{Mode: p.Mode, Forwarding: p.Forwarding, Reason: p.Reason, FreshUntil: p.FreshUntil.UTC()})
	if err == nil {
		err = m.st.SetSetting(ctx, SettingDecision, string(raw))
	}
	if err != nil {
		slog.Warn("store same-tunnel decision failed; it is lost on restart", "err", err)
	}
	return m.reconcileLocked(ctx, false)
}

// SyncNetwork validates one sync_network snapshot, stores it and applies
// it. It returns the snapshot's network id whenever the document could be
// read, so a failure can be reported against the network. A snapshot older
// than the one held, for another node, or failing validation changes
// nothing. When the firewall write fails the previous snapshot is restored.
func (m *Manager) SyncNetwork(ctx context.Context, raw json.RawMessage) (networkID string, version int64, err error) {
	var snap networkpolicy.Snapshot
	if len(strings.TrimSpace(string(raw))) == 0 || json.Unmarshal(raw, &snap) != nil {
		return "", 0, errors.New("invalid args")
	}
	snap.NetworkID = strings.TrimSpace(snap.NetworkID)
	id := snap.NetworkID
	if want := strings.TrimSpace(snap.NodePeerID); want != "" && m.cfg.PeerID != "" && want != m.cfg.PeerID {
		return id, 0, errors.New("network snapshot is bound to another node")
	}
	if err := networkpolicy.Validate(snap, m.subnets(), m.cfg.NodeAddrs); err != nil {
		return id, 0, err
	}
	if snap.Closed() {
		// Keep only the version, so an older open snapshot cannot return.
		snap = networkpolicy.Snapshot{NetworkID: id, Status: networkpolicy.StatusClosed, Version: snap.Version}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	prev, had := m.networks[id]
	if had && snap.Version < prev.Version {
		return id, 0, fmt.Errorf("network snapshot version %d is older than applied version %d", snap.Version, prev.Version)
	}
	restore := func() {
		if had {
			m.networks[id] = prev
		} else {
			delete(m.networks, id)
		}
	}
	m.networks[id] = snap
	if err := m.persistNetworksLocked(ctx); err != nil {
		restore()
		return id, 0, err
	}
	if err := m.reconcileLocked(ctx, false); err != nil {
		restore()
		if perr := m.persistNetworksLocked(ctx); perr != nil {
			slog.Warn("restore private networks after a failed apply", "err", perr)
		}
		if rerr := m.reconcileLocked(ctx, false); rerr != nil {
			return id, 0, fmt.Errorf("apply network snapshot: %v; restoring the previous rules: %v", err, rerr)
		}
		return id, 0, err
	}
	return id, snap.Version, nil
}

// Reconcile recomputes the policy and writes it when it changed. force
// writes even when nothing changed; use it after the interface came up,
// because PostUp resets the chain to a single DROP.
func (m *Manager) Reconcile(ctx context.Context, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconcileLocked(ctx, force)
}

// Run re-evaluates the policy once a minute until ctx ends. That is what
// expires a legacy statement the gateway stopped refreshing and a grant
// past its expiry, and what retries a failed firewall write.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.Reconcile(ctx, false); err != nil {
				slog.Warn("apply member policy failed; the previous rules stay in place", "err", err)
			}
		}
	}
}

func (m *Manager) subnets() []*net.IPNet {
	out := []*net.IPNet{}
	if m.cfg.V4 != nil {
		out = append(out, m.cfg.V4)
	}
	if m.cfg.V6 != nil {
		out = append(out, m.cfg.V6)
	}
	return out
}

func (m *Manager) persistNetworksLocked(ctx context.Context) error {
	doc := storedNetworks{Networks: make([]networkpolicy.Snapshot, 0, len(m.networks))}
	for _, id := range m.networkIDsLocked() {
		doc.Networks = append(doc.Networks, m.networks[id])
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return m.st.SetSetting(ctx, SettingNetworks, string(raw))
}

func (m *Manager) networkIDsLocked() []string {
	ids := make([]string, 0, len(m.networks))
	for id := range m.networks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (m *Manager) reconcileLocked(ctx context.Context, force bool) error {
	now := m.cfg.Now()
	open := !netcidr.IsolationEnabled(m.decision, now)
	var flows []networkpolicy.Flow
	names := privdns.Table{}
	active := 0
	for _, id := range m.networkIDsLocked() {
		snap := m.networks[id]
		if snap.Closed() {
			continue
		}
		c, err := networkpolicy.Compile(snap, m.subnets(), m.cfg.NodeAddrs, now)
		if err != nil {
			slog.Warn("private network not applied", "network_id", id, "err", err)
			continue
		}
		active++
		flows = append(flows, c.Flows...)
		for _, n := range c.Names {
			names.Add(n.FQDN, n.Address, n.Allowed)
		}
	}
	m.status = Status{Open: open, Decision: m.decision, Networks: active, Flows: len(flows), Names: len(names)}
	m.publishNamesLocked(names)

	if m.cfg.Up != nil && !m.cfg.Up() {
		// The chain does not exist yet; PostUp creates it closed and the
		// caller reconciles again once the interface is up.
		m.applied = [2]string{}
		return nil
	}
	families := []bool{false}
	if m.cfg.V6 != nil {
		families = append(families, true)
	}
	prev := m.applied
	next := m.applied
	wrote := make([]bool, len(families))
	for i, ipv6 := range families {
		rules := ChainRules(open, flows, ipv6)
		key := strings.Join(rules, "\n")
		if !force && prev[i] == key {
			next[i] = key
			continue
		}
		if err := m.fw.ReplaceChain(ctx, ipv6, rules); err != nil {
			m.rollbackFamilies(ctx, families, wrote, prev)
			return err
		}
		wrote[i] = true
		next[i] = key
	}
	m.applied = next
	m.logLocked()
	return nil
}

// rollbackFamilies writes the last successful rules back into families this
// call already changed. applied is left unchanged, so the next pass retries
// both families together.
func (m *Manager) rollbackFamilies(ctx context.Context, families []bool, wrote []bool, prev [2]string) {
	for j, ipv6 := range families {
		if j >= len(wrote) || !wrote[j] {
			continue
		}
		rules := []string{"-j DROP"}
		if prev[j] != "" {
			rules = strings.Split(prev[j], "\n")
		}
		if err := m.fw.ReplaceChain(ctx, ipv6, rules); err != nil {
			slog.Warn("restore member policy after a failed apply", "family_ipv6", ipv6, "err", err)
		}
	}
}

func (m *Manager) publishNamesLocked(names privdns.Table) {
	if m.namesHook == nil {
		return
	}
	keys := make([]string, 0, len(names))
	for name, rec := range names {
		allowed := make([]string, 0, len(rec.Allowed))
		for _, a := range rec.Allowed {
			allowed = append(allowed, a.String())
		}
		sort.Strings(allowed)
		keys = append(keys, name+"="+rec.Address.String()+"<"+strings.Join(allowed, ","))
	}
	sort.Strings(keys)
	key := "names:" + strings.Join(keys, ";")
	if key == m.namesKey {
		return
	}
	m.namesKey = key
	m.namesHook(names)
}

// logLocked writes one line whenever the policy in force changes, so an
// operator can see why members can or cannot reach each other.
func (m *Manager) logLocked() {
	s := m.status
	mode := "isolated"
	if s.Open {
		mode = "open to each other (legacy private node)"
	}
	line := fmt.Sprintf("%s|%s|%s|%s|%d|%d", mode, s.Decision.Mode, s.Decision.Forwarding, s.Decision.Reason, s.Networks, s.Flows)
	if line == m.logged {
		return
	}
	m.logged = line
	attrs := []any{
		"members", mode, "gateway_mode", s.Decision.Mode, "gateway_forwarding", s.Decision.Forwarding,
		"gateway_reason", s.Decision.Reason, "networks", s.Networks, "allowed_flows", s.Flows,
	}
	if !s.Decision.FreshUntil.IsZero() {
		attrs = append(attrs, "fresh_until", s.Decision.FreshUntil.UTC().Format(time.RFC3339))
		if s.Decision.Forwarding == "legacy" && !s.Open {
			attrs = append(attrs, "note", "the gateway's legacy statement is not in force (expired, or the node is not private)")
		}
	}
	slog.Info("member-to-member policy applied", attrs...)
}
