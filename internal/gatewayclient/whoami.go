package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// WhoamiResult is the gateway's view of this node (I3): the address it saw
// the request come from and that address's GeoIP location. Country and City
// are empty when the gateway has no GeoIP database.
type WhoamiResult struct {
	IP      string `json:"ip"`
	Country string `json:"country"`
	City    string `json:"city"`
}

// ErrWhoamiUnsupported means the gateway has no whoami route (an older
// gateway); the node then needs WG_ENDPOINT_HOST set.
var ErrWhoamiUnsupported = errors.New("gateway does not support /api/v2/nodes/whoami")

// Whoami asks the gateway which public address this node reaches it from.
// It prefers IPv4, since that is what most clients dial, and falls back to
// whatever route the host has.
func Whoami(ctx context.Context, gatewayURL string) (WhoamiResult, error) {
	base := strings.TrimRight(strings.TrimSpace(gatewayURL), "/")
	if base == "" {
		return WhoamiResult{}, fmt.Errorf("gateway URL is empty")
	}
	var lastErr error
	for _, network := range []string{"tcp4", "tcp"} {
		res, err := whoamiOver(ctx, base, network)
		if err == nil || errors.Is(err, ErrWhoamiUnsupported) {
			return res, err
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return WhoamiResult{}, lastErr
}

func whoamiOver(ctx context.Context, base, network string) (WhoamiResult, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, addr)
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: transport}
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v2/nodes/whoami", nil)
	if err != nil {
		return WhoamiResult{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return WhoamiResult{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		return WhoamiResult{}, ErrWhoamiUnsupported
	case resp.StatusCode != http.StatusOK:
		return WhoamiResult{}, fmt.Errorf("whoami: %d: %s", resp.StatusCode, truncate(raw))
	}
	var out WhoamiResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return WhoamiResult{}, fmt.Errorf("parse whoami: %w", err)
	}
	out.IP = strings.TrimSpace(out.IP)
	ip := net.ParseIP(out.IP)
	if ip == nil {
		return WhoamiResult{}, fmt.Errorf("whoami returned %q, not an IP address", out.IP)
	}
	out.IP = ip.String()
	out.Country = strings.TrimSpace(out.Country)
	out.City = strings.TrimSpace(out.City)
	return out, nil
}
