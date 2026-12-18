package config

import (
	"os"
	"strings"
	"testing"
)

// ND-19 / I4: with EREBRUS_ACCESS unset the registration token decides, so
// the node sends an empty access_mode.
func TestParseModeDefaults(t *testing.T) {
	m, err := ParseModeSettings("", "")
	if err != nil {
		t.Fatal(err)
	}
	if m.RuntimeMode != ModeFromToken || m.NetworkProfile != NetworkBridge || m.AccessSet() {
		t.Fatalf("got access=%s profile=%s", m.RuntimeMode, m.NetworkProfile)
	}
	if m.GatewayAccessMode() != "" || m.IsPublic() || m.IsPrivate() {
		t.Fatalf("gateway access = %q, want empty", m.GatewayAccessMode())
	}
	for raw, want := range map[string]string{"public": "public", "private": "private"} {
		m, _ := ParseModeSettings(raw, "")
		if m.GatewayAccessMode() != want || !m.AccessSet() {
			t.Fatalf("%s: gateway access = %q", raw, m.GatewayAccessMode())
		}
	}
}

func TestParseAccessSharedRejected(t *testing.T) {
	_, err := ParseModeSettings("shared", "bridge")
	if err == nil || !strings.Contains(err.Error(), "private or public") {
		t.Fatalf("expected shared access error, got %v", err)
	}
}

func TestParsePublicHostNetwork(t *testing.T) {
	m, err := ParseModeSettings("public", "host-network")
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsPublic() || m.NetworkProfile != NetworkHostNetwork {
		t.Fatalf("got access=%s profile=%s", m.RuntimeMode, m.NetworkProfile)
	}
}

func TestPublicContainer(t *testing.T) {
	m, err := ParseModeSettings("public", "")
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsPublic() || m.NetworkProfile != NetworkBridge {
		t.Fatalf("got access=%s profile=%s", m.RuntimeMode, m.NetworkProfile)
	}
}

func TestLegacyAccessInModeEnv(t *testing.T) {
	m, err := ParseModeSettings("", "gateway")
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsPublic() {
		t.Fatalf("got access=%s profile=%s", m.RuntimeMode, m.NetworkProfile)
	}
	if len(m.Warnings) == 0 || !strings.Contains(m.Warnings[0], "deprecated") {
		t.Fatalf("expected deprecation warning, got %v", m.Warnings)
	}
}

func TestLegacyHostNetworkProfileFromAccess(t *testing.T) {
	m, err := ParseModeSettings("", "host-network")
	if err != nil {
		t.Fatal(err)
	}
	if m.RuntimeMode != ModeFromToken || m.NetworkProfile != NetworkHostNetwork {
		t.Fatalf("got access=%s profile=%s", m.RuntimeMode, m.NetworkProfile)
	}
}

func TestInvalidAccess(t *testing.T) {
	if _, err := ParseModeSettings("astro", "bridge"); err == nil {
		t.Fatal("expected error for invalid access")
	}
}

func TestInvalidProfile(t *testing.T) {
	if _, err := ParseModeSettings("private", "container"); err == nil {
		t.Fatal("expected error for invalid profile")
	}
}

func TestLoadAPIBindDefault(t *testing.T) {
	t.Setenv("SERVER", "")
	t.Setenv("API_BIND_ADDR", "")
	t.Setenv("UNSAFE_PUBLIC_API", "")
	t.Setenv("MNEMONIC", "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	t.Setenv("WG_ENDPOINT_HOST", "203.0.113.1")
	c := Load()
	if c.BindAddr != "0.0.0.0" {
		t.Fatalf("bind addr = %q, want 0.0.0.0 default during testing", c.BindAddr)
	}
}

func TestValidateRejectsInvalidRuntimePortsAndInterface(t *testing.T) {
	t.Setenv("EREBRUS_ACCESS", "private")
	t.Setenv("EREBRUS_NETWORK_PROFILE", "bridge")
	c := Load()
	c.Mnemonic = "test"
	c.WGEndpointHost = "203.0.113.1"
	c.WGEndpointPort = "65536"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "WG_ENDPOINT_PORT") {
		t.Fatalf("expected WireGuard port error, got %v", err)
	}
	c.WGEndpointPort = "51820"
	c.WGInterface = "../wg0"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "WG_INTERFACE_NAME") {
		t.Fatalf("expected interface error, got %v", err)
	}
}

func TestLoadRegistrationTokenAlias(t *testing.T) {
	t.Setenv("EREBRUS_NODE_REGISTRATION_TOKEN", "")
	t.Setenv("EREBRUS_ORG_ENROLLMENT_SECRET", "ere_reg_legacy")
	c := Load()
	if c.EffectiveRegistrationToken() != "ere_reg_legacy" {
		t.Fatalf("token = %q, want legacy alias", c.EffectiveRegistrationToken())
	}
	t.Setenv("EREBRUS_NODE_REGISTRATION_TOKEN", "ere_reg_new")
	c = Load()
	if c.EffectiveRegistrationToken() != "ere_reg_new" {
		t.Fatalf("token = %q, want ere_reg_new", c.EffectiveRegistrationToken())
	}
}

func TestLoadDropDefaultsAndOverrides(t *testing.T) {
	t.Setenv("DROP_ENABLED", "")
	t.Setenv("DROP_STORAGE_MAX", "")
	t.Setenv("DROP_SWARM_PORT", "")
	t.Setenv("DROP_WEBUI_ENABLED", "")
	c := Load()
	if c.DropEnabled || c.DropStorageMax != "10GB" || c.DropStorageMaxBytes != 10_000_000_000 ||
		c.DropSwarmPortInt() != 4001 || c.DropWebUIEnabled {
		t.Fatalf("Drop defaults = %+v", c)
	}

	t.Setenv("DROP_ENABLED", "true")
	t.Setenv("DROP_STORAGE_MAX", "5GB")
	t.Setenv("DROP_SWARM_PORT", "4101")
	t.Setenv("DROP_WEBUI_ENABLED", "true")
	t.Setenv("EREBRUS_ACCESS", "private")
	c = Load()
	if !c.DropEnabled || c.DropStorageMaxBytes != 5_000_000_000 ||
		c.DropSwarmPortInt() != 4101 || !c.DropWebUIAvailable() {
		t.Fatalf("Drop overrides = %+v", c)
	}
}

func TestDropValidation(t *testing.T) {
	t.Setenv("DROP_ENABLED", "true")
	t.Setenv("DROP_STORAGE_MAX", "invalid")
	t.Setenv("EREBRUS_ACCESS", "private")
	c := Load()
	c.Mnemonic = "test"
	c.WGEndpointHost = "203.0.113.1"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "DROP_STORAGE_MAX") {
		t.Fatalf("expected storage validation error, got %v", err)
	}

	t.Setenv("DROP_STORAGE_MAX", "10GB")
	t.Setenv("EREBRUS_ACCESS", "public")
	t.Setenv("DROP_WEBUI_ENABLED", "true")
	c = Load()
	c.Mnemonic = "test"
	c.WGEndpointHost = "203.0.113.1"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "private nodes") {
		t.Fatalf("expected public WebUI error, got %v", err)
	}
}

func TestLoadDerivesNATFromOperatorSubnet(t *testing.T) {
	t.Setenv("WG_IPv4_SUBNET", "10.42.0.1/24")
	t.Setenv("WG_IPv6_SUBNET", "fd00:64:64::1/64")
	t.Setenv("WG_POST_UP", "")
	t.Setenv("WG_POST_DOWN", "")
	t.Setenv("WG_NAT_IFACE", "eth0")
	c := Load()
	if !strings.Contains(c.WGPostUp, "10.42.0.0/24") || strings.Contains(c.WGPostUp, "10.0.0.0/16") {
		t.Fatalf("PostUp must follow operator subnet: %s", c.WGPostUp)
	}
	if !strings.Contains(c.WGPostUp, "fd00:64:64::/64") || !strings.Contains(c.WGPostUp, "ip6tables") {
		t.Fatalf("PostUp must include IPv6 NAT: %s", c.WGPostUp)
	}
	if !strings.Contains(c.WGPostDown, "10.42.0.0/24") {
		t.Fatalf("PostDown = %s", c.WGPostDown)
	}
}

func TestLoadKeepsExplicitPostUp(t *testing.T) {
	const opUp = "iptables -t nat -A POSTROUTING -o eth1 -j MASQUERADE"
	const opDown = "iptables -t nat -D POSTROUTING -o eth1 -j MASQUERADE"
	t.Setenv("WG_POST_UP", opUp)
	t.Setenv("WG_POST_DOWN", opDown)
	t.Setenv("WG_IPv6_SUBNET", "")
	t.Setenv("EREBRUS_ACCESS", "public")
	c := Load()
	// A leftover same-tunnel DROP is deleted first. The operator's command
	// stays, and the member chain is set up after it for both families.
	del4 := "iptables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"
	del6 := "ip6tables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"
	if !strings.HasPrefix(c.WGPostUp, del4+"; "+del6+"; "+opUp+"; ") ||
		!strings.Contains(c.WGPostUp, "; iptables -I FORWARD 1 -i %i -o %i -j EREBRUS-PEERS") ||
		!strings.HasSuffix(c.WGPostUp, "; ip6tables -I FORWARD 1 -i %i -o %i -j EREBRUS-PEERS") {
		t.Fatalf("explicit PostUp overwritten: %s", c.WGPostUp)
	}
	if !strings.HasSuffix(c.WGPostDown, "; "+opDown) ||
		!strings.Contains(c.WGPostDown, "iptables -X EREBRUS-PEERS") || !strings.Contains(c.WGPostDown, "ip6tables -X EREBRUS-PEERS") {
		t.Fatalf("explicit PostDown overwritten: %s", c.WGPostDown)
	}
	if c.WGHooksDerived() || strings.Count(c.WGPostUp, "MASQUERADE") != 1 {
		t.Fatalf("operator MASQUERADE rewritten: derived=%v %s", c.WGHooksDerived(), c.WGPostUp)
	}
}

func TestValidateSubnet(t *testing.T) {
	c := Load()
	c.Mnemonic = "test"
	c.WGEndpointHost = "203.0.113.1"
	c.WGIPv4Subnet = "2001:db8::1/64"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "IPv4") {
		t.Fatalf("expected IPv4 subnet error, got %v", err)
	}
	c.WGIPv4Subnet = "10.0.0.1/8"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "prefix") {
		t.Fatalf("expected prefix error, got %v", err)
	}
	c.WGIPv4Subnet = "100.64.0.1/24"
	c.WGIPv6Subnet = "10.0.0.1/24"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "IPv6") {
		t.Fatalf("expected IPv6 subnet error, got %v", err)
	}
}

func TestLoadIPv6Off(t *testing.T) {
	t.Setenv("WG_IPv6_SUBNET", "off")
	t.Setenv("WG_POST_UP", "")
	c := Load()
	if c.WGIPv6Subnet != "" {
		t.Fatalf("ipv6 subnet = %q", c.WGIPv6Subnet)
	}
	if strings.Contains(c.WGPostUp, "ip6tables") {
		t.Fatalf("disabled IPv6 still in PostUp: %s", c.WGPostUp)
	}
}

func TestLoadAPIBindOverride(t *testing.T) {
	t.Setenv("API_BIND_ADDR", "127.0.0.1")
	t.Setenv("SERVER", "0.0.0.0")
	t.Setenv("MNEMONIC", "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	t.Setenv("WG_ENDPOINT_HOST", "203.0.113.1")
	c := Load()
	if c.BindAddr != "127.0.0.1" {
		t.Fatalf("bind addr = %q, want 127.0.0.1 from API_BIND_ADDR", c.BindAddr)
	}
}

func TestPublicAPIBaseURL(t *testing.T) {
	cfg := Config{WGEndpointHost: "node.example.org", HTTPPort: "19080"}
	if got := cfg.PublicAPIBaseURL(); got != "https://node.example.org:19080" {
		t.Fatalf("default provisioning URL = %q", got)
	}
	cfg.WGEndpointHost = "2001:db8::1"
	if got := cfg.PublicAPIBaseURL(); got != "https://[2001:db8::1]:19080" {
		t.Fatalf("IPv6 provisioning URL = %q", got)
	}
	cfg.APIPublicURL = "https://control.example.org/"
	if got := cfg.PublicAPIBaseURL(); got != "https://control.example.org" {
		t.Fatalf("explicit provisioning URL = %q", got)
	}
}

const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// ND-19: GATEWAY_URL defaults to the production gateway; off or set-empty
// runs without a control plane.
func TestGatewayURLDefaultAndOff(t *testing.T) {
	t.Setenv("MNEMONIC", testMnemonic)
	t.Setenv("WG_ENDPOINT_HOST", "")
	for raw, want := range map[string]string{"off": "", "": "", "none": "", "https://gateway.dev.example": "https://gateway.dev.example"} {
		t.Setenv("GATEWAY_URL", raw)
		if got := Load().GatewayURL; got != want {
			t.Errorf("GATEWAY_URL=%q: got %q, want %q", raw, got, want)
		}
	}
	t.Setenv("GATEWAY_URL", "x") // restores the original value after the test
	if err := os.Unsetenv("GATEWAY_URL"); err != nil {
		t.Fatal(err)
	}
	c := Load()
	if c.GatewayURL != DefaultGatewayURL || !c.GatewayEnabled() {
		t.Fatalf("unset GATEWAY_URL = %q", c.GatewayURL)
	}
	// With a gateway, the public address is asked from it.
	if err := c.Validate(); err != nil {
		t.Fatalf("two settings must validate: %v", err)
	}
	// Without one, WG_ENDPOINT_HOST stays required.
	t.Setenv("GATEWAY_URL", "off")
	if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), "WG_ENDPOINT_HOST") {
		t.Fatalf("gateway off without WG_ENDPOINT_HOST: %v", err)
	}
}

func TestRegistrationKeyAlias(t *testing.T) {
	t.Setenv("EREBRUS_NODE_REGISTRATION_TOKEN", "")
	t.Setenv("EREBRUS_ORG_ENROLLMENT_SECRET", "")
	t.Setenv("ORG_ENROLLMENT_SECRET", "")
	t.Setenv("NODE_REGISTRATION_KEY", "alias-token")
	if got := Load().EffectiveRegistrationToken(); got != "alias-token" {
		t.Fatalf("NODE_REGISTRATION_KEY not read: %q", got)
	}
	t.Setenv("EREBRUS_NODE_REGISTRATION_TOKEN", "main-token")
	if got := Load().EffectiveRegistrationToken(); got != "main-token" {
		t.Fatalf("EREBRUS_NODE_REGISTRATION_TOKEN should win: %q", got)
	}
}

// ND-07: a plain-HTTP gateway is refused outside debug mode, except on
// loopback.
func TestGatewayURLMustBeHTTPS(t *testing.T) {
	t.Setenv("MNEMONIC", testMnemonic)
	t.Setenv("WG_ENDPOINT_HOST", "203.0.113.1")
	for url, ok := range map[string]bool{
		"https://gateway.erebrus.io": true,
		"http://gateway.erebrus.io":  false,
		"http://127.0.0.1:8080":      true,
		"http://localhost:8080":      true,
		"ftp://gateway.erebrus.io":   false,
		"gateway.erebrus.io":         false,
	} {
		t.Setenv("GATEWAY_URL", url)
		t.Setenv("RUNTYPE", "release")
		err := Load().Validate()
		if (err == nil) != ok {
			t.Errorf("%s in release: %v", url, err)
		}
	}
	t.Setenv("GATEWAY_URL", "http://gateway.dev.example")
	t.Setenv("RUNTYPE", "debug")
	if err := Load().Validate(); err != nil {
		t.Fatalf("http allowed in debug: %v", err)
	}
}

// ND-11: yes/no/on/off work, and anything unrecognised fails validation
// instead of falling back to the default.
func TestBooleanSettings(t *testing.T) {
	t.Setenv("MNEMONIC", testMnemonic)
	t.Setenv("WG_ENDPOINT_HOST", "203.0.113.1")
	t.Setenv("GATEWAY_URL", "off")
	for raw, want := range map[string]bool{"no": false, "off": false, "NO": false, "0": false, "false": false, "disabled": false,
		"yes": true, "on": true, "1": true, "true": true, "Enabled": true} {
		t.Setenv("ENABLE_STEALTH", raw)
		c := Load()
		if err := c.Validate(); err != nil {
			t.Fatalf("ENABLE_STEALTH=%q: %v", raw, err)
		}
		if c.EnableStealth != want {
			t.Errorf("ENABLE_STEALTH=%q gave %v", raw, c.EnableStealth)
		}
	}
	t.Setenv("ENABLE_STEALTH", "nope")
	if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), "ENABLE_STEALTH") {
		t.Fatalf("unrecognised value accepted: %v", err)
	}
}

func TestGatewayCredentialsAreLiveAndPinWins(t *testing.T) {
	c := &Config{}
	c.SetGatewayCredentials("node", "tok", "key", "stored-key")
	id, key, keys := c.NodeAuth()
	if id != "node" || key != "key" || len(keys) != 1 || keys[0] != "stored-key" {
		t.Fatalf("auth = %q %q %v", id, key, keys)
	}
	c.SetGatewayCredentials("", "tok2", "", "")
	if c.CurrentNodeToken() != "tok2" || c.CurrentNodeID() != "node" {
		t.Fatal("partial update lost values")
	}
	pinned := &Config{GatewayPublicKey: "0xAA, bb", GatewayPublicKeyPinned: true, GatewayNextPublicKey: "cc"}
	pinned.SetGatewayCredentials("node", "tok", "key", "stored-key")
	if keys := pinned.GatewayVerifyKeys(); strings.Join(keys, ",") != "aa,bb,cc" {
		t.Fatalf("pinned keys = %v", keys)
	}
}
