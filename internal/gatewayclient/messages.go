// Package gatewayclient implements the node side of the node↔gateway control
// plane: HTTPS registration and the WebSocket client.
//
// Message structs are a hand-mirrored copy of erebrus-gateway/docs/ws-protocol.md (FROZEN
// v2.0) and erebrus-gateway/internal/nodehub/messages.go. Change
// ws-protocol.md first, then both repos.
package gatewayclient

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
)

// Message types.
const (
	TypeHello         = "hello"
	TypeHelloAck      = "hello_ack"
	TypeHeartbeat     = "heartbeat"
	TypeUsageReport   = "usage_report"
	TypeCommand       = "command"
	TypeCommandResult = "command_result"
	// TypeProbeResult is gateway → node, v2.1 (I5).
	TypeProbeResult = "probe_result"
)

// Command actions (v2.0).
const (
	ActionDrain                    = "drain"
	ActionUndrain                  = "undrain"
	ActionRotateReality            = "rotate_reality"
	ActionResyncPeers              = "resync_peers"
	ActionSyncApps                 = "sync_apps"
	ActionSyncFirewall             = "sync_firewall"
	ActionRestartFirewall          = "restart_firewall"
	ActionResetFirewallCredentials = "reset_firewall_credentials"
	ActionSetFirewallCredentials   = "set_firewall_credentials"
	// ActionSyncNetwork carries one private network's versioned snapshot.
	// The node installs its grants and answers with network_id and, on
	// success, applied_version.
	ActionSyncNetwork = "sync_network"
	// ActionSyncAccessMode carries the same object as
	// hello_ack.authoritative_access_mode. The gateway sends it when the
	// statement changes and as a periodic refresh.
	ActionSyncAccessMode = "sync_access_mode"
)

// Envelope wraps every WebSocket frame: {"type": "...", "data": {...}}.
type Envelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// Identity is the node's stable identity anchor.
type Identity struct {
	PeerID string `json:"peer_id"`
	DID    string `json:"did"`
	IPHash string `json:"ip_hash"`
}

// Spec is coarse node hardware/placement.
type Spec struct {
	CPU    string `json:"cpu"`
	MemMB  int    `json:"mem_mb"`
	Region string `json:"region"`
	Zone   string `json:"zone,omitempty"` // optional; gateway may ignore until v2.1+
	IP     string `json:"ip"`
}

// Capabilities advertises optional node features.
type Capabilities struct {
	// AccessMode is private or public; empty lets the registration token
	// decide (v2.1).
	AccessMode string          `json:"access_mode,omitempty"`
	Drop       *DropCapability `json:"drop,omitempty"`
	PQ         *PQCapability   `json:"pq,omitempty"` // additive; absent on older nodes
	// Services carries vpn: active | degraded | down (v2.1, I6). The
	// top-level services map carries the same value for older gateways.
	Services map[string]string `json:"services,omitempty"`
	// NetworkSync is true on a node that applies sync_network and
	// sync_access_mode. The gateway sends neither to a node without it.
	NetworkSync bool `json:"network_sync,omitempty"`
}

// DropCapability advertises stable Drop feature flags.
type DropCapability struct {
	Enabled              bool `json:"enabled"`
	AcceptsPublicUploads bool `json:"accepts_public_uploads"`
	WebUIAvailable       bool `json:"webui_available"`
}

// PQCapability advertises post-quantum PSK delivery and the node API
// certificate pin (ws-protocol.md "Post-quantum PSK delivery"). The recipient
// and its signature appear together or not at all; the pin may appear alone.
type PQCapability struct {
	V                int    `json:"v"`
	PSKRecipient     string `json:"psk_recipient,omitempty"`
	PSKRecipientSig  string `json:"psk_recipient_sig,omitempty"`
	APITLSSPKISHA256 string `json:"api_tls_spki_sha256,omitempty"`
}

// Endpoints describes the connection endpoints clients dial.
type Endpoints struct {
	WireGuard    WireGuardEndpoint `json:"wireguard"`
	VLESSReality VLESSEndpoint     `json:"vless_reality"`
	Hysteria2    Hysteria2Endpoint `json:"hysteria2"`
}

type WireGuardEndpoint struct {
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port"`
	PublicKey string `json:"public_key"`
}

type VLESSEndpoint struct {
	BootstrapUUID string   `json:"bootstrap_uuid,omitempty"`
	Port          int      `json:"port"`
	PublicKey     string   `json:"public_key"`
	ShortIDs      []string `json:"short_ids"`
	SNI           string   `json:"sni"`
}

type Hysteria2Endpoint struct {
	Port int    `json:"port"`
	Obfs string `json:"obfs"`
}

// Hello is sent by the node on every (re)connect.
type Hello struct {
	NodeID            string            `json:"node_id"`
	Version           string            `json:"version"`
	Identity          Identity          `json:"identity"`
	Spec              Spec              `json:"spec"`
	Capabilities      Capabilities      `json:"capabilities"`
	Endpoints         Endpoints         `json:"endpoints"`
	DeploymentProfile string            `json:"deployment_profile,omitempty"`
	Services          map[string]string `json:"services,omitempty"`
}

// AuthoritativeAccessMode is the gateway's same-tunnel forwarding decision.
// A missing object denies. The node does not substitute its own EREBRUS_ACCESS.
type AuthoritativeAccessMode struct {
	Mode       string `json:"mode,omitempty"`
	Forwarding string `json:"forwarding,omitempty"`
	Reason     string `json:"reason,omitempty"`
	AsOf       string `json:"as_of,omitempty"`
	FreshUntil string `json:"fresh_until,omitempty"`
}

// HelloAck is the gateway's response to hello. The v2.1 fields (I4) are the
// address the gateway saw the node connect from and its GeoIP location;
// each is omitted when empty. authoritative_access_mode is the gateway's
// same-tunnel forwarding decision; a missing object denies.
type HelloAck struct {
	HeartbeatIntervalSec    int                      `json:"heartbeat_interval_sec"`
	ObservedIP              string                   `json:"observed_ip,omitempty"`
	Country                 string                   `json:"country,omitempty"`
	City                    string                   `json:"city,omitempty"`
	AuthoritativeAccessMode *AuthoritativeAccessMode `json:"authoritative_access_mode,omitempty"`
}

// PeerForwarding converts the gateway object. A missing object is reason
// "missing", which denies same-tunnel forwarding.
func (a HelloAck) PeerForwarding() netcidr.PeerForwarding {
	return a.AuthoritativeAccessMode.PeerForwarding()
}

// PeerForwarding converts the gateway object. A nil object is reason
// "missing", and a fresh_until that does not parse is left zero; both deny.
func (m *AuthoritativeAccessMode) PeerForwarding() netcidr.PeerForwarding {
	if m == nil {
		return netcidr.PeerForwarding{Reason: "missing"}
	}
	p := netcidr.PeerForwarding{Mode: m.Mode, Forwarding: m.Forwarding, Reason: m.Reason}
	if raw := strings.TrimSpace(m.FreshUntil); raw != "" {
		if ts, err := time.Parse(time.RFC3339, raw); err == nil {
			p.FreshUntil = ts
		}
	}
	return p
}

// ProbeResult is gateway → node, v2.1 (I5): the result of the gateway's
// traffic probe of this node. Error is one of the ProbeError values, or ""
// when OK. Protocols maps each carrier to "ok" or "unreachable".
type ProbeResult struct {
	OK        bool              `json:"ok"`
	Error     string            `json:"error"`
	CheckedAt string            `json:"checked_at"`
	Protocols map[string]string `json:"protocols,omitempty"`
}

// Probe failure codes (I5).
const (
	ProbeProvisionFailed = "provision_failed"
	ProbeNoHandshake     = "no_handshake"
	ProbeNoDNS           = "no_dns"
	ProbeNoEgress        = "no_egress"
	ProbeWrongExitIP     = "wrong_exit_ip"
)

// Load is the node's coarse load snapshot.
type Load struct {
	WGPeersRegistered int `json:"wg_peers_registered"`
	WGPeersConnected  int `json:"wg_peers_connected"`
	// Nil when the peer list could not be read. Zero is a real count.
	WGPeersPQ     *int    `json:"wg_peers_pq,omitempty"`
	ProxySessions int     `json:"proxy_sessions"`
	CPUPct        float64 `json:"cpu_pct"`
	MemPct        float64 `json:"mem_pct"`
	RxBytes       int64   `json:"rx_bytes"`
	TxBytes       int64   `json:"tx_bytes"`
}

// Speedtest is the node's most recent self-measured throughput.
type Speedtest struct {
	DownloadMbps float64 `json:"download_mbps"`
	UploadMbps   float64 `json:"upload_mbps"`
	LatencyMs    float64 `json:"latency_ms"`
	MeasuredAt   int64   `json:"measured_at"`
}

// Heartbeat is sent every heartbeat_interval_sec.
type Heartbeat struct {
	Capabilities *Capabilities     `json:"capabilities,omitempty"`
	TS           int64             `json:"ts"`
	Status       string            `json:"status"` // online | draining
	Load         Load              `json:"load"`
	Speedtest    Speedtest         `json:"speedtest"`
	Versions     map[string]string `json:"versions"`
	Services     map[string]string `json:"services,omitempty"`
	Drop         *DropStatus       `json:"drop,omitempty"`
}

// DropStatus reports Kubo health and capacity to the gateway.
type DropStatus struct {
	State           string `json:"state"`
	KuboVersion     string `json:"kubo_version"`
	RepoSizeBytes   int64  `json:"repo_size_bytes"`
	StorageMaxBytes int64  `json:"storage_max_bytes"`
	NumObjects      int64  `json:"num_objects"`
}

// PeerUsage is one client's traffic delta in a usage_report.
type PeerUsage struct {
	PeerID        string `json:"peer_id"`
	RxBytesDelta  int64  `json:"rx_bytes_delta"`
	TxBytesDelta  int64  `json:"tx_bytes_delta"`
	LastHandshake int64  `json:"last_handshake"`
}

// UsageReport is sent every 60s with per-client deltas.
type UsageReport struct {
	TS    int64       `json:"ts"`
	Peers []PeerUsage `json:"peers"`
}

// Command is gateway → node.
type Command struct {
	Action    string          `json:"action"`
	RequestID string          `json:"request_id"`
	Args      json.RawMessage `json:"args,omitempty"`
}

// CommandResult is node → gateway.
type CommandResult struct {
	PolicyVersion *int64 `json:"policy_version,omitempty"`
	// NetworkID and AppliedVersion answer sync_network. NetworkID is set
	// whenever the snapshot named one; AppliedVersion only on success.
	NetworkID      string `json:"network_id,omitempty"`
	AppliedVersion *int64 `json:"applied_version,omitempty"`
	RequestID      string `json:"request_id"`
	OK             bool   `json:"ok"`
	Error          string `json:"error"`
}

func wrap(msgType string, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{Type: msgType, Data: data})
}
