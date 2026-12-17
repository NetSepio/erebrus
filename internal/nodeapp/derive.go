package nodeapp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"
	"unicode"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/store"
)

// node_settings keys for values the node works out itself. The last good
// answer from the gateway is kept so a restart while the gateway is
// unreachable still comes up with the same address, region and name.
const (
	settingDerivedHost    = "derived_endpoint_host"
	settingDerivedCountry = "derived_country"
	settingDerivedCity    = "derived_city"
	settingObfsPassword   = "hysteria2_obfs_password"
)

// whoami asks the gateway for this node's public address (tests replace it).
var whoami = gatewayclient.Whoami

// Whoami retry timing (tests shorten it). When the address is required the
// node keeps retrying past whoamiAttempts, capped at whoamiMaxDelay.
var (
	whoamiAttempts  = 3
	whoamiBaseDelay = 2 * time.Second
	whoamiMaxDelay  = 5 * time.Minute
)

// deriveSettings fills in the settings the operator left unset: the public
// endpoint, region and node name from the gateway (I3), and the Hysteria2
// obfuscation password (ND-16). Each value and its source is noted on cfg.
func deriveSettings(ctx context.Context, cfg *config.Config, st *store.Store, peerID string) error {
	if cfg.GatewayEnabled() {
		cfg.NoteDerived("GATEWAY_URL", cfg.GatewayURL, gatewayURLSource(cfg))
	} else {
		cfg.NoteDerived("GATEWAY_URL", "off", "env (no control plane)")
	}

	needHost := cfg.WGEndpointHost == ""
	var who gatewayclient.WhoamiResult
	whoSource := ""
	if cfg.GatewayEnabled() && (needHost || cfg.RegionAuto || cfg.NodeNameAuto) {
		var err error
		who, whoSource, err = lookupWhoami(ctx, cfg, st, needHost)
		if err != nil {
			return err
		}
	}

	if needHost {
		if who.IP == "" {
			return errors.New("WG_ENDPOINT_HOST is not set and the gateway could not tell this node its public address; set WG_ENDPOINT_HOST")
		}
		cfg.WGEndpointHost = who.IP
		cfg.NoteDerived("WG_ENDPOINT_HOST", who.IP, whoSource)
	} else {
		cfg.NoteDerived("WG_ENDPOINT_HOST", cfg.WGEndpointHost, "env")
	}

	switch {
	case !cfg.RegionAuto:
		cfg.NoteDerived("REGION", cfg.Region, "env")
	case who.Country != "":
		cfg.Region = strings.ToUpper(who.Country)
		cfg.NoteDerived("REGION", cfg.Region, "GeoIP country of the public address ("+whoSource+")")
	default:
		cfg.Region = "unknown"
		cfg.NoteDerived("REGION", cfg.Region, "not known yet; the gateway fills it from GeoIP")
	}

	switch {
	case !cfg.NodeNameAuto:
		cfg.NoteDerived("NODE_NAME", cfg.NodeName, "env")
	case cfg.GatewayEnabled():
		cfg.NodeName = derivedNodeName(who.City, who.Country, peerID)
		source := "city and peer id suffix"
		if who.City == "" {
			source = "country and peer id suffix (no city known)"
		}
		cfg.NoteDerived("NODE_NAME", cfg.NodeName, source)
	default:
		cfg.NoteDerived("NODE_NAME", cfg.NodeName, "hostname")
	}

	if v := strings.TrimSpace(cfg.APIPublicURL); v != "" {
		cfg.NoteDerived("API_PUBLIC_URL", v, "env")
	} else {
		cfg.NoteDerived("API_PUBLIC_URL", cfg.PublicAPIBaseURL(), "WG_ENDPOINT_HOST and HTTP_PORT")
	}

	if cfg.Mode.AccessSet() {
		cfg.NoteDerived("EREBRUS_ACCESS", string(cfg.Mode.RuntimeMode), "env")
	} else {
		cfg.NoteDerived("EREBRUS_ACCESS", "", "set by the registration token")
	}

	if err := ensureObfsPassword(ctx, cfg, st); err != nil {
		return err
	}
	if cfg.P2PEnabled {
		cfg.NoteDerived("P2P_ENABLED", "true", "env")
	} else {
		cfg.NoteDerived("P2P_ENABLED", "false", "default (libp2p and the DHT are off)")
	}
	return nil
}

func gatewayURLSource(cfg *config.Config) string {
	if cfg.GatewayURL == config.DefaultGatewayURL {
		return "default"
	}
	return "env"
}

// publicWhoamiIP reports whether ip is usable as this node's public endpoint:
// not private, loopback, link-local, CGNAT, multicast or unspecified.
func publicWhoamiIP(ip string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	return !(a.Is4() && netip.MustParsePrefix("100.64.0.0/10").Contains(a))
}

// lookupWhoami asks the gateway (I3). It falls back to the last stored
// answer when the gateway cannot be asked. When the address is required and
// nothing is stored, it keeps retrying until ctx ends.
func lookupWhoami(ctx context.Context, cfg *config.Config, st *store.Store, required bool) (gatewayclient.WhoamiResult, string, error) {
	stored := gatewayclient.WhoamiResult{}
	stored.IP, _ = st.GetSetting(ctx, settingDerivedHost)
	stored.Country, _ = st.GetSetting(ctx, settingDerivedCountry)
	stored.City, _ = st.GetSetting(ctx, settingDerivedCity)
	haveStored := stored.IP != "" && (cfg.RunType == "debug" || publicWhoamiIP(stored.IP))

	delay := whoamiBaseDelay
	for attempt := 1; ; attempt++ {
		res, err := whoami(ctx, cfg.GatewayURL)
		if err == nil && !publicWhoamiIP(res.IP) && cfg.RunType != "debug" {
			// A gateway behind a proxy it doesn't trust echoes the proxy's
			// private address; advertising that would strand every client.
			err = fmt.Errorf("the gateway reported %s, which is not a public address", res.IP)
		}
		if err == nil {
			if err := st.SetSettings(ctx, map[string]string{
				settingDerivedHost: res.IP, settingDerivedCountry: res.Country, settingDerivedCity: res.City,
			}); err != nil {
				slog.Warn("could not store the gateway's answer for the next restart", "err", err)
			}
			return res, "gateway whoami", nil
		}
		if errors.Is(err, gatewayclient.ErrWhoamiUnsupported) {
			if haveStored {
				slog.Warn("the gateway has no whoami route; using the address it reported before", "ip", stored.IP)
				return stored, "stored from an earlier gateway whoami", nil
			}
			if required {
				return stored, "", fmt.Errorf("WG_ENDPOINT_HOST is not set and %s cannot tell this node its address (%w); set WG_ENDPOINT_HOST", cfg.GatewayURL, err)
			}
			return stored, "", nil
		}
		if ctx.Err() != nil {
			return stored, "", ctx.Err()
		}
		if attempt >= whoamiAttempts {
			if haveStored {
				slog.Warn("gateway unreachable; using the address it reported before", "ip", stored.IP, "err", err)
				return stored, "stored from an earlier gateway whoami", nil
			}
			if !required {
				slog.Warn("gateway unreachable; region and name stay generic until the next restart", "err", err)
				return stored, "", nil
			}
		}
		slog.Warn("asking the gateway for this node's public address failed; retrying (set WG_ENDPOINT_HOST to skip this)",
			"gateway", cfg.GatewayURL, "err", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return stored, "", ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, whoamiMaxDelay)
	}
}

// derivedNodeName is the city (or country) plus the last four characters of
// the peer id, such as Reykjavik-3f2a.
func derivedNodeName(city, country, peerID string) string {
	base := sanitizeName(city)
	if base == "" {
		base = strings.ToUpper(sanitizeName(country))
	}
	if base == "" {
		base = "erebrus"
	}
	suffix := strings.ToLower(peerID)
	if len(suffix) > 4 {
		suffix = suffix[len(suffix)-4:]
	}
	if suffix == "" {
		return base
	}
	return base + "-" + suffix
}

func sanitizeName(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.TrimSpace(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// ensureObfsPassword gives Hysteria2 a Salamander password when the operator
// set none, generated once and stored so it survives restarts (ND-16).
func ensureObfsPassword(ctx context.Context, cfg *config.Config, st *store.Store) error {
	if !cfg.Hysteria2ObfsAuto {
		state := "off"
		if cfg.Hysteria2ObfsPassword != "" {
			state = "set"
		}
		cfg.NoteDerived("HYSTERIA2_OBFS_PASSWORD", state, "env")
		return nil
	}
	pw, err := st.GetSetting(ctx, settingObfsPassword)
	if err != nil {
		return fmt.Errorf("read Hysteria2 obfuscation password: %w", err)
	}
	source := "stored in the node database"
	if pw == "" {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		pw = base64.RawURLEncoding.EncodeToString(b)
		if err := st.SetSetting(ctx, settingObfsPassword, pw); err != nil {
			return fmt.Errorf("store Hysteria2 obfuscation password: %w", err)
		}
		source = "generated and stored in the node database"
	}
	cfg.Hysteria2ObfsPassword = pw
	cfg.NoteDerived("HYSTERIA2_OBFS_PASSWORD", "set", source)
	return nil
}

// logDerived logs each setting and where it came from.
func logDerived(cfg *config.Config) {
	for _, d := range cfg.Derived {
		slog.Info("setting", "key", d.Key, "value", d.Value, "source", d.Source)
	}
}
