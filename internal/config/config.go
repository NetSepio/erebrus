// Package config centralizes all environment-derived configuration for the
// Erebrus v2 node. It replaces the scattered os.Getenv calls of v1.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/NetSepio/erebrus/internal/netcidr"
)

// DefaultGatewayURL is the control plane a node joins when GATEWAY_URL is not
// set. GATEWAY_URL=off, or GATEWAY_URL set to an empty value, runs the node
// with no control plane.
const DefaultGatewayURL = "https://gateway.erebrus.io"

// DefaultWGIPv4Subnet and DefaultWGIPv6Subnet are the tunnel subnets used when
// WG_IPv4_SUBNET and WG_IPv6_SUBNET are not set.
const (
	DefaultWGIPv4Subnet = "100.64.0.1/24"
	DefaultWGIPv6Subnet = "fd00:64:64::1/64"
)

// Config holds the full node configuration.
type Config struct {
	// app
	RunType  string // debug | release
	BindAddr string // SERVER / API_BIND_ADDR
	HTTPPort string
	NodeName string
	Region   string
	Zone     string // optional placement hint, e.g. east, west, us-east
	Version  string

	// runtime model (v2.1+)
	Mode            ModeSettings
	UnsafePublicAPI bool

	// identity
	Mnemonic string

	// gateway
	GatewayURL            string
	GatewayPeerMultiaddr  string
	P2PListenPort         string
	NodeID                string // canonical peer_id; persisted in SQLite when registered
	NodeToken             string // gateway-issued PASETO for WS control plane
	WalletChain           string // SOLANA | ETHEREUM (aliases sol/evm accepted) — gateway enrollment
	NodeRegistrationToken string // EREBRUS_NODE_REGISTRATION_TOKEN — scoped org registration token
	APIPublicURL          string // URL gateway uses for peer provisioning (api_base_url)
	GatewayAutoRegister   bool
	GatewayPublicKey      string // gateway Ed25519 public key (hex) for verifying API calls

	// NodeKey is the per-node bearer (NODE_KEY). NODE_API_TOKEN is a legacy alias.
	NodeKey      string
	NodeAPIToken string // deprecated alias for NodeKey

	// wireguard
	WGConfDir      string
	WGInterface    string // e.g. "wg0"
	WGEndpointHost string
	WGEndpointPort string // WG_PORT alias
	StealthTCPPort string // STEALTH_TCP_PORT — VLESS+REALITY
	StealthUDPPort string // STEALTH_UDP_PORT — Hysteria2/QUIC
	WGIPv4Subnet   string // e.g. "100.64.0.1/24"
	WGIPv6Subnet   string // e.g. "fd00:64:64::1/64"; "off" disables
	WGNATIface     string // uplink for derived MASQUERADE (eth0 in Compose)
	WGDNS          string
	WGPostUp       string
	WGPostDown     string
	WGPreUp        string
	WGPreDown      string

	// stealth protocols — sing-box carriers for when WireGuard's UDP is
	// throttled or DPI-blocked. VLESS+REALITY presents as ordinary TLS to a
	// borrowed SNI; Hysteria2 presents as QUIC/HTTP3. Both wrap the same
	// WireGuard tunnel (WG stays the endpoint).
	EnableStealth          bool
	VLESSPort              string
	Hysteria2Port          string
	RealityServerNames     []string // SNIs the REALITY handshake borrows; first is the dial target
	RealityHandshakeServer string   // host:port the node proxies the real TLS handshake to
	Hysteria2ObfsPassword  string
	EnableTUIC             bool

	// node-local state
	StateDir string

	// Drop storage
	DropEnabled         bool
	DropStorageMax      string
	DropStorageMaxBytes int64
	DropSwarmPort       string
	DropWebUIEnabled    bool

	// registrar — "off" (default) or an opt-in value: on | true | 1 | yes, or a
	// chain name. The chain itself always follows WALLET_CHAIN.
	ChainRegistration string

	// private DNS (Phase 2)
	PrivateDNSEnabled bool
	PrivateDNSDomain  string
	PrivateDNSAddr    string
	UpstreamDNS       string
	DNSQueryLogs      bool

	// deployment profile (standard | shield | sentinel)
	ErebrusProfile      string
	FirewallProvider    string
	FirewallDNSAddr     string
	ShieldAdminURL      string
	ShieldAdminUser     string
	ShieldAdminPassword string
	// ShieldUpstreamDNS is a comma-separated list of AdGuard upstream resolvers
	// (UDP). Defaults to fast public DNS — avoid DoH here; VPN clients time out on
	// slow cache-miss chains through the tunnel DNS forwarder.
	ShieldUpstreamDNS string
	SentinelAPIURL    string
	SentinelImage     string

	// SentinelLicensed is set at runtime after license check (not from env).
	SentinelLicensed bool

	// P2PEnabled starts the libp2p host and DHT advertisement. Off unless
	// P2P_ENABLED is set; the PeerID is derived from the mnemonic either way.
	P2PEnabled bool

	// The fields below record which settings were left to the node to work
	// out. Load sets them; the node fills the values in at startup.
	NodeNameAuto     bool // NODE_NAME not set
	RegionAuto       bool // REGION not set, or "unknown"
	WGIPv4SubnetAuto bool // WG_IPv4_SUBNET not set
	WGIPv6SubnetAuto bool // WG_IPv6_SUBNET not set
	WGNATIfaceSet    bool // WG_NAT_IFACE set
	// Hysteria2ObfsAuto is true when HYSTERIA2_OBFS_PASSWORD is not set: the
	// node generates a password once and stores it. off/none turns it off.
	Hysteria2ObfsAuto bool
	// GatewayPublicKeyPinned is true when GATEWAY_PUBLIC_KEY is set. The pin
	// then wins over the key stored at registration.
	GatewayPublicKeyPinned bool
	// GatewayNextPublicKey is an extra gateway key accepted alongside the
	// current one during a gateway key rotation (GATEWAY_NEXT_PUBLIC_KEY).
	GatewayNextPublicKey string

	// Derived lists each setting the node worked out, or took from the
	// environment, and where it came from. Filled during startup, before the
	// API serves requests, and read-only afterwards.
	Derived []Derivation

	envErrors      []string
	wgHooksDerived bool

	// credMu guards NodeID, NodeToken, NodeKey, NodeAPIToken and
	// GatewayPublicKey once the node runs: gateway registration fills them in
	// while the API is already serving. Use the accessor methods.
	credMu sync.RWMutex
}

// Derivation is one setting and where its value came from.
type Derivation struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Source string `json:"source"`
}

// NoteDerived records a setting's value and source for the startup log and
// /api/v2/status. A later note for the same key replaces the earlier one.
// Call it only during startup.
func (c *Config) NoteDerived(key, value, source string) {
	for i := range c.Derived {
		if c.Derived[i].Key == key {
			c.Derived[i] = Derivation{Key: key, Value: value, Source: source}
			return
		}
	}
	c.Derived = append(c.Derived, Derivation{Key: key, Value: value, Source: source})
}

// Load reads configuration from the environment, applying sane defaults.
func Load() *Config {
	var envErrors []string
	boolEnv := func(key string, def bool) bool {
		v, ok, err := parseBoolEnv(key)
		if err != nil {
			envErrors = append(envErrors, err.Error())
			return def
		}
		if !ok {
			return def
		}
		return v
	}
	bindAddr := env("API_BIND_ADDR", "")
	if bindAddr == "" {
		bindAddr = env("SERVER", "0.0.0.0")
	}
	gatewayPub := strings.TrimSpace(os.Getenv("GATEWAY_PUBLIC_KEY"))
	c := &Config{
		RunType:                env("RUNTYPE", "release"),
		BindAddr:               bindAddr,
		HTTPPort:               env("HTTP_PORT", "9080"),
		UnsafePublicAPI:        boolEnv("UNSAFE_PUBLIC_API", false),
		NodeName:               env("NODE_NAME", hostnameOr("erebrus-node")),
		NodeNameAuto:           strings.TrimSpace(os.Getenv("NODE_NAME")) == "",
		Region:                 env("REGION", "unknown"),
		RegionAuto:             isUnsetRegion(os.Getenv("REGION")),
		Zone:                   env("ZONE", ""),
		Version:                Version,
		Mnemonic:               os.Getenv("MNEMONIC"),
		GatewayURL:             loadGatewayURL(),
		GatewayPeerMultiaddr:   env("GATEWAY_PEER_MULTIADDR", ""),
		P2PListenPort:          env("P2P_LISTEN_PORT", "9002"),
		P2PEnabled:             boolEnv("P2P_ENABLED", false),
		NodeID:                 os.Getenv("NODE_ID"),
		NodeToken:              os.Getenv("NODE_TOKEN"),
		WalletChain:            env("WALLET_CHAIN", "SOLANA"),
		NodeRegistrationToken:  firstEnv("EREBRUS_NODE_REGISTRATION_TOKEN", "NODE_REGISTRATION_KEY", "EREBRUS_ORG_ENROLLMENT_SECRET", "ORG_ENROLLMENT_SECRET", ""),
		APIPublicURL:           os.Getenv("API_PUBLIC_URL"),
		GatewayAutoRegister:    boolEnv("GATEWAY_AUTO_REGISTER", true),
		GatewayPublicKey:       gatewayPub,
		GatewayPublicKeyPinned: gatewayPub != "",
		GatewayNextPublicKey:   strings.TrimSpace(os.Getenv("GATEWAY_NEXT_PUBLIC_KEY")),
		NodeKey:                firstEnv("NODE_KEY", "NODE_API_TOKEN", ""),
		NodeAPIToken:           firstEnv("NODE_KEY", "NODE_API_TOKEN", ""),
		WGConfDir:              env("WG_CONF_DIR", "/etc/wireguard"),
		WGInterface:            normalizeInterface(env("WG_INTERFACE_NAME", "wg0")),
		WGEndpointHost:         strings.TrimSpace(os.Getenv("WG_ENDPOINT_HOST")),
		WGEndpointPort:         firstEnv("WG_PORT", "WG_ENDPOINT_PORT", "51820"),
		StealthTCPPort:         firstEnv("STEALTH_TCP_PORT", "VLESS_PORT", "443"),
		StealthUDPPort:         firstEnv("STEALTH_UDP_PORT", "HYSTERIA2_PORT", "443"),
		WGIPv4Subnet:           env("WG_IPv4_SUBNET", DefaultWGIPv4Subnet),
		WGIPv4SubnetAuto:       strings.TrimSpace(os.Getenv("WG_IPv4_SUBNET")) == "",
		WGIPv6Subnet:           loadIPv6Subnet(),
		WGIPv6SubnetAuto:       strings.TrimSpace(os.Getenv("WG_IPv6_SUBNET")) == "",
		WGNATIface:             strings.TrimSpace(os.Getenv("WG_NAT_IFACE")),
		WGNATIfaceSet:          strings.TrimSpace(os.Getenv("WG_NAT_IFACE")) != "",
		WGDNS:                  env("WG_DNS", "1.1.1.1"),
		WGPostUp:               os.Getenv("WG_POST_UP"),
		WGPostDown:             os.Getenv("WG_POST_DOWN"),
		WGPreUp:                os.Getenv("WG_PRE_UP"),
		WGPreDown:              os.Getenv("WG_PRE_DOWN"),
		EnableStealth:          boolEnv("ENABLE_STEALTH", true),
		VLESSPort:              "", // synced from StealthTCPPort below
		Hysteria2Port:          "", // synced from StealthUDPPort below
		RealityServerNames:     splitCSV(env("REALITY_SERVER_NAMES", "www.microsoft.com")),
		RealityHandshakeServer: env("REALITY_HANDSHAKE_SERVER", ""),
		Hysteria2ObfsPassword:  loadObfsPassword(),
		Hysteria2ObfsAuto:      strings.TrimSpace(os.Getenv("HYSTERIA2_OBFS_PASSWORD")) == "",
		EnableTUIC:             boolEnv("ENABLE_TUIC", false),
		StateDir:               env("STATE_DIR", "/var/lib/erebrus"),
		DropEnabled:            boolEnv("DROP_ENABLED", false),
		DropStorageMax:         env("DROP_STORAGE_MAX", "10GB"),
		DropSwarmPort:          env("DROP_SWARM_PORT", "4001"),
		DropWebUIEnabled:       boolEnv("DROP_WEBUI_ENABLED", false),
		ChainRegistration:      env("CHAIN_REGISTRATION", "off"),
		PrivateDNSEnabled:      boolEnv("PRIVATE_DNS_ENABLED", false),
		PrivateDNSDomain:       env("PRIVATE_DNS_DOMAIN", "ere"),
		PrivateDNSAddr:         os.Getenv("PRIVATE_DNS_ADDR"),
		UpstreamDNS:            env("UPSTREAM_DNS", "1.1.1.1"),
		DNSQueryLogs:           boolEnv("DNS_QUERY_LOGS", false),
		ErebrusProfile:         env("EREBRUS_PROFILE", ProfileStandard),
		FirewallProvider:       env("FIREWALL_PROVIDER", ""),
		FirewallDNSAddr:        os.Getenv("FIREWALL_DNS_ADDR"),
		ShieldAdminURL:         os.Getenv("SHIELD_ADMIN_URL"),
		ShieldAdminUser:        env("SHIELD_ADMIN_USER", "admin"),
		ShieldAdminPassword:    os.Getenv("SHIELD_ADMIN_PASSWORD"),
		ShieldUpstreamDNS:      env("SHIELD_UPSTREAM_DNS", "1.1.1.1,1.0.0.1"),
		SentinelAPIURL:         os.Getenv("SENTINEL_API_URL"),
		SentinelImage:          env("SENTINEL_IMAGE", "ghcr.io/netsepio/erebrus-sentinel:latest"),
	}
	c.envErrors = envErrors
	c.ApplyProfileDefaults()
	if mode, err := ParseModeSettingsFromEnv(); err == nil {
		c.Mode = mode
	}
	c.VLESSPort = c.StealthTCPPort
	c.Hysteria2Port = c.StealthUDPPort
	c.DropStorageMaxBytes, _ = parseByteSize(c.DropStorageMax)
	c.DeriveWGHooks()
	// The management peer API shares the HTTP listener. When it is bound to a
	// non-loopback address it is reachable off-host (token-gated, fail-closed),
	// so always surface that as a conscious decision — not just under the
	// UNSAFE_PUBLIC_API flag.
	if !isLoopbackAddr(c.BindAddr) {
		c.Mode.Warnings = append(c.Mode.Warnings, fmt.Sprintf(
			"WARNING: management API bound to %s:%s — the token-gated peer API is reachable off-host. "+
				"Firewall this port to the gateway/trusted sources, or set API_BIND_ADDR=127.0.0.1.",
			c.BindAddr, c.HTTPPort))
	}
	return c
}

// loadGatewayURL returns the control-plane URL: the default when GATEWAY_URL
// is not set, and "" (no control plane) when it is set empty or to "off".
func loadGatewayURL() string {
	raw, ok := os.LookupEnv("GATEWAY_URL")
	if !ok {
		return DefaultGatewayURL
	}
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "", "off", "none", "disabled", "false", "no":
		return ""
	}
	return raw
}

// loadObfsPassword returns HYSTERIA2_OBFS_PASSWORD, or "" for off/none.
func loadObfsPassword() string {
	raw := strings.TrimSpace(os.Getenv("HYSTERIA2_OBFS_PASSWORD"))
	switch strings.ToLower(raw) {
	case "off", "none", "disabled", "false", "no":
		return ""
	}
	return raw
}

func isUnsetRegion(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.EqualFold(v, "unknown")
}

// isLoopbackAddr reports whether the bind address is loopback-only.
func isLoopbackAddr(addr string) bool {
	switch addr {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return strings.HasPrefix(addr, "127.")
}

// Validate returns an error if required fields are missing or invalid.
func (c *Config) Validate() error {
	mode, err := ParseModeSettingsFromEnv()
	if err != nil {
		return err
	}
	c.Mode = mode
	if len(c.envErrors) > 0 {
		return fmt.Errorf("invalid config: %s", strings.Join(c.envErrors, "; "))
	}
	var missing []string
	if c.Mnemonic == "" {
		missing = append(missing, "MNEMONIC")
	}
	// With a gateway the node asks it for its public address.
	if c.WGEndpointHost == "" && !c.GatewayEnabled() {
		missing = append(missing, "WG_ENDPOINT_HOST (required when GATEWAY_URL=off)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required config: %s", strings.Join(missing, ", "))
	}
	if err := c.validateGatewayURL(); err != nil {
		return err
	}
	if c.GatewayEnabled() && c.EffectiveRegistrationToken() == "" && c.NodeID == "" {
		c.Mode.Warnings = append(c.Mode.Warnings,
			"WARNING: EREBRUS_NODE_REGISTRATION_TOKEN is not set; a node that has not registered yet cannot join the gateway.")
	}
	for name, value := range map[string]string{
		"HTTP_PORT":        c.HTTPPort,
		"P2P_LISTEN_PORT":  c.P2PListenPort,
		"WG_ENDPOINT_PORT": c.WGEndpointPort,
		"STEALTH_TCP_PORT": c.StealthTCPPort,
		"STEALTH_UDP_PORT": c.StealthUDPPort,
	} {
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("%s must be a valid port", name)
		}
	}
	if !validInterfaceName(c.WGInterface) {
		return fmt.Errorf("WG_INTERFACE_NAME contains invalid characters")
	}
	if _, err := netcidr.ParseIPv4Subnet(c.WGIPv4Subnet); err != nil {
		return err
	}
	if c.WGIPv6Subnet != "" {
		if _, err := netcidr.ParseIPv6Subnet(c.WGIPv6Subnet); err != nil {
			return err
		}
	}
	if c.StealthTCPPort != "443" || c.StealthUDPPort != "443" {
		c.Mode.Warnings = append(c.Mode.Warnings,
			"WARNING: Stealth should expose 443/tcp and 443/udp (STEALTH_TCP_PORT/STEALTH_UDP_PORT) for reachability through restrictive networks.")
	}
	if c.DropEnabled {
		if c.DropStorageMaxBytes <= 0 {
			return fmt.Errorf("DROP_STORAGE_MAX must be a positive byte size")
		}
		port, err := strconv.Atoi(c.DropSwarmPort)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("DROP_SWARM_PORT must be a valid port")
		}
		if c.DropWebUIEnabled && c.Mode.IsPublic() {
			return fmt.Errorf("DROP_WEBUI_ENABLED is allowed only for private nodes")
		}
		if c.DropWebUIEnabled && !c.Mode.AccessSet() {
			c.Mode.Warnings = append(c.Mode.Warnings,
				"WARNING: DROP_WEBUI_ENABLED needs EREBRUS_ACCESS=private; the Kubo WebUI stays off while the registration token decides access.")
		}
	}
	return c.ValidateProfile()
}

// validateGatewayURL refuses a control plane reached over plain HTTP outside
// debug mode: the registration token, NODE_KEY and the first-use gateway key
// would cross the network in the clear. Loopback stays allowed for local runs.
func (c *Config) validateGatewayURL() error {
	if !c.GatewayEnabled() {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(c.GatewayURL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("GATEWAY_URL %q is not an http(s) URL (set GATEWAY_URL=off to run without a gateway)", c.GatewayURL)
	}
	if u.Scheme == "https" || c.RunType == "debug" || isLoopbackHost(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("GATEWAY_URL must use https outside debug mode (got %q)", c.GatewayURL)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func loadIPv6Subnet() string {
	raw := strings.TrimSpace(os.Getenv("WG_IPv6_SUBNET"))
	switch strings.ToLower(raw) {
	case "off", "none", "disabled":
		return ""
	case "":
		return DefaultWGIPv6Subnet
	default:
		return raw
	}
}

// DeriveWGHooks fills WG_POST_UP and WG_POST_DOWN from the tunnel subnets and
// the uplink when no custom PostUp is set. A custom PostUp that is not the
// legacy template keeps the operator's commands, with the same-tunnel chain
// added after them. The legacy template is left unchanged so netenv can
// replace it.
// This does not read EREBRUS_ACCESS.
func (c *Config) DeriveWGHooks() {
	if strings.TrimSpace(c.WGPostUp) != "" {
		if !netcidr.IsLegacyPostUp(c.WGPostUp) {
			c.WGPostUp, c.WGPostDown = netcidr.EnsurePeerChain(c.WGPostUp, c.WGPostDown, c.WGIPv6Subnet != "")
		}
		return
	}
	v4, err := netcidr.ParseIPv4Subnet(c.WGIPv4Subnet)
	if err != nil {
		return
	}
	var v6 *net.IPNet
	if c.WGIPv6Subnet != "" {
		if n, err := netcidr.ParseIPv6Subnet(c.WGIPv6Subnet); err == nil {
			v6 = n
		}
	}
	c.WGPostUp, c.WGPostDown = netcidr.DeriveHooks(v4, v6, c.WGNATIface)
	c.wgHooksDerived = true
}

// WGHooksDerived reports whether PostUp/PostDown are the node's own rules, as
// opposed to a custom WG_POST_UP the operator supplied.
func (c *Config) WGHooksDerived() bool { return c.wgHooksDerived }

func validInterfaceName(value string) bool {
	if value == "" || len(value) > 15 {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// DBPath is the SQLite file path.
func (c *Config) DBPath() string { return c.StateDir + "/erebrus.db" }

// PublicAPIBaseURL returns the URL the gateway should use for peer provisioning.
func (c *Config) PublicAPIBaseURL() string {
	if c.APIPublicURL != "" {
		return strings.TrimRight(c.APIPublicURL, "/")
	}
	host := c.WGEndpointHost
	if host == "" {
		host = "127.0.0.1"
	}
	return "https://" + net.JoinHostPort(strings.Trim(host, "[]"), c.HTTPPort)
}

// GatewayEnabled reports whether the node should connect to the gateway control plane.
func (c *Config) GatewayEnabled() bool { return strings.TrimSpace(c.GatewayURL) != "" }

// ChainRegistrationEnabled reports whether this node may attest its identity to
// the on-chain registry. It is opt-in: the node signs a consent proof and the
// gateway submits and pays for the transaction, so this never requires a funded
// node wallet. Off by default, which leaves existing nodes untouched.
func (c *Config) ChainRegistrationEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(c.ChainRegistration)) {
	case "on", "true", "1", "yes", "enabled", "solana", "sol", "ethereum", "evm":
		return true
	default:
		return false
	}
}

// EffectiveRegistrationToken returns the scoped node registration token.
func (c *Config) EffectiveRegistrationToken() string {
	return strings.TrimSpace(c.NodeRegistrationToken)
}

// EffectiveNodeKey returns the per-node API bearer (NODE_KEY legacy: NODE_API_TOKEN).
func (c *Config) EffectiveNodeKey() string {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.nodeKeyLocked()
}

func (c *Config) nodeKeyLocked() string {
	if k := strings.TrimSpace(c.NodeKey); k != "" {
		return k
	}
	return strings.TrimSpace(c.NodeAPIToken)
}

// CurrentNodeID returns the gateway node id (the peer id) once known.
func (c *Config) CurrentNodeID() string {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.NodeID
}

// CurrentNodeToken returns the gateway control-plane token once known.
func (c *Config) CurrentNodeToken() string {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.NodeToken
}

// NodeAuth returns what the peer API checks a gateway call against: this
// node's id, its NODE_KEY, and every gateway key it currently accepts.
func (c *Config) NodeAuth() (nodeID, nodeKey string, gatewayKeys []string) {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.NodeID, c.nodeKeyLocked(), c.gatewayKeysLocked()
}

// GatewayVerifyKeys lists the gateway public keys (hex) this node accepts:
// the GATEWAY_PUBLIC_KEY pin (a comma-separated list is allowed) or, without
// a pin, the key stored at registration, plus GATEWAY_NEXT_PUBLIC_KEY.
func (c *Config) GatewayVerifyKeys() []string {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.gatewayKeysLocked()
}

func (c *Config) gatewayKeysLocked() []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range []string{c.GatewayPublicKey, c.GatewayNextPublicKey} {
		for _, k := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
			k = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(k), "0x"))
			if k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

// SetGatewayCredentials records what registration or the store produced.
// Empty values leave the current ones in place. A stored or issued gateway
// key never replaces a GATEWAY_PUBLIC_KEY pin.
func (c *Config) SetGatewayCredentials(nodeID, nodeToken, nodeKey, gatewayPublicKey string) {
	c.credMu.Lock()
	defer c.credMu.Unlock()
	if nodeID != "" {
		c.NodeID = nodeID
	}
	if nodeToken != "" {
		c.NodeToken = nodeToken
	}
	if nodeKey != "" {
		c.NodeKey = nodeKey
		c.NodeAPIToken = nodeKey
	}
	if gatewayPublicKey != "" && !c.GatewayPublicKeyPinned {
		c.GatewayPublicKey = gatewayPublicKey
	}
}

// CurrentGatewayPublicKey returns the key to persist with the credentials:
// the stored or issued key, never a pin.
func (c *Config) CurrentGatewayPublicKey() string {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.GatewayPublicKey
}

// WGEndpointPortInt parses the endpoint port.
func (c *Config) WGEndpointPortInt() int {
	n, _ := strconv.Atoi(c.WGEndpointPort)
	return n
}

// VLESSPortInt parses the VLESS+REALITY listen port.
func (c *Config) VLESSPortInt() int { n, _ := strconv.Atoi(c.VLESSPort); return n }

// Hysteria2PortInt parses the Hysteria2 listen port.
func (c *Config) Hysteria2PortInt() int { n, _ := strconv.Atoi(c.Hysteria2Port); return n }

// DropSwarmPortInt parses the Kubo swarm port.
func (c *Config) DropSwarmPortInt() int { n, _ := strconv.Atoi(c.DropSwarmPort); return n }

// DropAcceptsPublicUploads reports whether the gateway may select this node for public Drop storage.
func (c *Config) DropAcceptsPublicUploads() bool {
	return c.DropEnabled && c.Mode.IsPublic()
}

// DropWebUIAvailable reports whether the private Kubo administration proxy is enabled.
func (c *Config) DropWebUIAvailable() bool {
	return c.DropEnabled && c.DropWebUIEnabled && c.Mode.IsPrivate()
}

// RealitySNI returns the primary SNI the REALITY handshake borrows.
func (c *Config) RealitySNI() string {
	if len(c.RealityServerNames) > 0 {
		return c.RealityServerNames[0]
	}
	return "www.microsoft.com"
}

// RealityHandshakeTarget returns host:port the node proxies the real TLS
// handshake to. Defaults to the primary SNI on :443.
func (c *Config) RealityHandshakeTarget() string {
	if c.RealityHandshakeServer != "" {
		return c.RealityHandshakeServer
	}
	return c.RealitySNI() + ":443"
}

func firstEnv(keys ...string) string {
	if len(keys) == 0 {
		return ""
	}
	def := keys[len(keys)-1]
	keys = keys[:len(keys)-1]
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return def
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parseBoolEnv reads a yes/no setting. ok is false when the variable is
// unset or empty; an unrecognised value is an error rather than a silent
// fallback to the default.
func parseBoolEnv(key string) (value, ok bool, err error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return false, false, nil
	}
	if b, known := ParseBool(raw); known {
		return b, true, nil
	}
	return false, false, fmt.Errorf("%s=%q is not a yes/no value (use true/false, yes/no, on/off or 1/0)", key, raw)
}

// ParseBool accepts true/false, yes/no, on/off, enabled/disabled and 1/0 in
// any case. known is false for anything else.
func ParseBool(raw string) (value, known bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "t", "true", "y", "yes", "on", "enable", "enabled":
		return true, true
	case "0", "f", "false", "n", "no", "off", "disable", "disabled":
		return false, true
	}
	return false, false
}

func parseByteSize(value string) (int64, error) {
	s := strings.ToUpper(strings.TrimSpace(value))
	if s == "" {
		return 0, fmt.Errorf("empty byte size")
	}
	units := []struct {
		suffix string
		scale  int64
	}{
		{"TB", 1_000_000_000_000},
		{"GB", 1_000_000_000},
		{"MB", 1_000_000},
		{"KB", 1_000},
		{"B", 1},
	}
	for _, unit := range units {
		if !strings.HasSuffix(s, unit.suffix) {
			continue
		}
		raw := strings.TrimSpace(strings.TrimSuffix(s, unit.suffix))
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 || n > (1<<63-1)/unit.scale {
			return 0, fmt.Errorf("invalid byte size %q", value)
		}
		return n * unit.scale, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid byte size %q", value)
	}
	return n, nil
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// normalizeInterface accepts "wg0" or "wg0.conf" and returns "wg0".
func normalizeInterface(s string) string {
	return strings.TrimSuffix(s, ".conf")
}

func hostnameOr(def string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return def
}
