package nodeapp

import (
	"net"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/peerpolicy"
)

// newPeerPolicy builds the member-to-member policy for the node's tunnel
// subnets. It reads the gateway's stored statement and the stored private
// networks; EREBRUS_ACCESS is not an input. up reports whether the
// WireGuard interface exists.
func newPeerPolicy(cfg *config.Config, st peerpolicy.Settings, peerID string, up func() bool) (*peerpolicy.Manager, error) {
	pc := peerpolicy.Config{PeerID: peerID, Up: up}
	v4, err := netcidr.ParseIPv4Subnet(cfg.WGIPv4Subnet)
	if err != nil {
		return nil, err
	}
	pc.V4 = v4
	if ip, _, err := net.ParseCIDR(cfg.WGIPv4Subnet); err == nil {
		pc.NodeAddrs = append(pc.NodeAddrs, ip)
	}
	if cfg.WGIPv6Subnet != "" {
		v6, err := netcidr.ParseIPv6Subnet(cfg.WGIPv6Subnet)
		if err != nil {
			return nil, err
		}
		pc.V6 = v6
		if ip, _, err := net.ParseCIDR(cfg.WGIPv6Subnet); err == nil {
			pc.NodeAddrs = append(pc.NodeAddrs, ip)
		}
	}
	return peerpolicy.New(pc, st, peerpolicy.HostFirewall{}), nil
}
