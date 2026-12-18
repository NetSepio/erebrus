// Package networkpolicy turns the gateway's sync_network snapshot into the
// member-to-member flows a node allows. It is pure: it reads no state and
// runs no commands. internal/peerpolicy stores snapshots and installs the
// rules.
package networkpolicy

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

const (
	// StatusActive and StatusClosed are the snapshot status values. An empty
	// status is active.
	StatusActive = "active"
	StatusClosed = "closed"

	maxMembers  = 4096
	maxServices = 4096
	maxGrants   = 8192
)

// Snapshot is the args document of the sync_network command: one private
// network bound to this node. Version is the network's policy version and
// only increases for a network id.
type Snapshot struct {
	NetworkID  string    `json:"network_id"`
	NodePeerID string    `json:"node_peer_id,omitempty"`
	Status     string    `json:"status,omitempty"`
	Version    int64     `json:"version"`
	DNSSuffix  string    `json:"dns_suffix,omitempty"`
	Members    []Member  `json:"members,omitempty"`
	Services   []Service `json:"services,omitempty"`
	Grants     []Grant   `json:"grants,omitempty"`
}

// Member is a device, application or agent. TunnelAddress is its single
// address on this node's WireGuard subnet; it is empty until the member has
// connected. State is active or disabled.
type Member struct {
	ID            string `json:"id"`
	DNSLabel      string `json:"dns_label,omitempty"`
	DNSName       string `json:"dns_name,omitempty"`
	TunnelAddress string `json:"tunnel_address,omitempty"`
	State         string `json:"state,omitempty"`
}

// Service is a named port on a member.
type Service struct {
	ID       string `json:"id"`
	MemberID string `json:"member_id"`
	DNSLabel string `json:"dns_label,omitempty"`
	DNSName  string `json:"dns_name,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Port     int    `json:"port,omitempty"`
}

// Grant allows one source member to reach a member or a service. Exactly
// one of DstMemberID and DstServiceID is set.
type Grant struct {
	ID           string     `json:"id,omitempty"`
	SrcMemberID  string     `json:"src_member_id"`
	DstMemberID  string     `json:"dst_member_id,omitempty"`
	DstServiceID string     `json:"dst_service_id,omitempty"`
	Protocol     string     `json:"protocol"`
	Port         int        `json:"port"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// Closed reports whether the gateway closed or deleted the network.
func (s Snapshot) Closed() bool { return strings.TrimSpace(s.Status) == StatusClosed }

// Flow is one allowed direction between two tunnel addresses. Protocol is
// tcp, udp, or "" for every protocol. Port 0 is every port.
type Flow struct {
	Src, Dst net.IP
	Protocol string
	Port     int
}

// IPv6 reports the flow's address family.
func (f Flow) IPv6() bool { return f.Src.To4() == nil }

// Name is a private DNS record and the tunnel addresses allowed to resolve
// it: the member itself and every member holding a live grant to it.
type Name struct {
	FQDN    string
	Address net.IP
	Allowed []net.IP
}

// Compiled is what one snapshot allows at a point in time.
type Compiled struct {
	Flows []Flow
	Names []Name
	// Skipped counts grants left out because a member is disabled or has no
	// tunnel address yet, or the grant has expired.
	Skipped int
	// NextExpiry is the earliest expiry among the grants still in force. It
	// is zero when none expires.
	NextExpiry time.Time
}

// Validate checks everything Compile checks that does not depend on time.
func Validate(s Snapshot, subnets []*net.IPNet, nodeAddrs []net.IP) error {
	_, err := Compile(s, subnets, nodeAddrs, time.Time{})
	return err
}

// Compile resolves a snapshot to flows and names. subnets are the node's
// WireGuard networks and nodeAddrs its own tunnel addresses. Any error
// rejects the whole snapshot: an empty id, a version below 1, an unknown
// status, a member address that is not one host inside subnets or is the
// node itself, a grant that names a member or service the snapshot does not
// carry, and a protocol or port outside the contract. A closed snapshot
// compiles to nothing.
func Compile(s Snapshot, subnets []*net.IPNet, nodeAddrs []net.IP, now time.Time) (Compiled, error) {
	out, err := compile(s, subnets, nodeAddrs, now)
	if err != nil {
		return Compiled{}, err
	}
	return out, nil
}

func compile(s Snapshot, subnets []*net.IPNet, nodeAddrs []net.IP, now time.Time) (Compiled, error) {
	var out Compiled
	if strings.TrimSpace(s.NetworkID) == "" {
		return out, errors.New("network snapshot: network id is empty")
	}
	if s.Version <= 0 {
		return out, errors.New("network snapshot: version must be greater than 0")
	}
	switch strings.TrimSpace(s.Status) {
	case "", StatusActive:
	case StatusClosed:
		return out, nil
	default:
		return out, fmt.Errorf("network snapshot: status %q", s.Status)
	}
	if len(s.Members) > maxMembers || len(s.Services) > maxServices || len(s.Grants) > maxGrants {
		return out, errors.New("network snapshot: too many members, services or grants")
	}

	type member struct {
		addr net.IP // nil when disabled or not connected
		name string
	}
	members := make(map[string]member, len(s.Members))
	for _, m := range s.Members {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			return out, errors.New("network snapshot: member id is empty")
		}
		if _, dup := members[id]; dup {
			return out, fmt.Errorf("network snapshot: member %s is listed twice", id)
		}
		var addr net.IP
		if raw := strings.TrimSpace(m.TunnelAddress); raw != "" {
			ip, err := hostAddress(raw)
			if err != nil {
				return out, fmt.Errorf("network snapshot: member %s tunnel address %q: %w", id, m.TunnelAddress, err)
			}
			if !inAny(subnets, ip) {
				return out, fmt.Errorf("network snapshot: member %s tunnel address %s is outside this node's tunnel subnet", id, ip)
			}
			for _, own := range nodeAddrs {
				if own.Equal(ip) {
					return out, fmt.Errorf("network snapshot: member %s uses the node's own address %s", id, ip)
				}
			}
			addr = ip
		}
		switch strings.TrimSpace(m.State) {
		case "", "active":
		case "disabled":
			addr = nil
		default:
			return out, fmt.Errorf("network snapshot: member %s state %q", id, m.State)
		}
		members[id] = member{addr: addr, name: recordName(m.DNSName, m.DNSLabel, s.DNSSuffix)}
	}

	type service struct {
		memberID string
		name     string
	}
	services := make(map[string]service, len(s.Services))
	hosted := map[string][]string{} // member id -> names of its services
	for _, svc := range s.Services {
		id := strings.TrimSpace(svc.ID)
		if id == "" {
			return out, errors.New("network snapshot: service id is empty")
		}
		if _, dup := services[id]; dup {
			return out, fmt.Errorf("network snapshot: service %s is listed twice", id)
		}
		if _, ok := members[strings.TrimSpace(svc.MemberID)]; !ok {
			return out, fmt.Errorf("network snapshot: service %s names member %q, which is not in the snapshot", id, svc.MemberID)
		}
		rec := service{memberID: strings.TrimSpace(svc.MemberID), name: recordName(svc.DNSName, svc.DNSLabel, s.DNSSuffix)}
		services[id] = rec
		hosted[rec.memberID] = append(hosted[rec.memberID], rec.name)
	}

	// allowed maps a record name to the addresses that may resolve it.
	allowed := map[string][]net.IP{}
	allow := func(name string, ip net.IP) {
		if name == "" || ip == nil {
			return
		}
		for _, have := range allowed[name] {
			if have.Equal(ip) {
				return
			}
		}
		allowed[name] = append(allowed[name], ip)
	}
	seen := map[string]struct{}{}
	for _, g := range s.Grants {
		src, ok := members[strings.TrimSpace(g.SrcMemberID)]
		if !ok {
			return out, fmt.Errorf("network snapshot: grant %s names source member %q, which is not in the snapshot", g.ID, g.SrcMemberID)
		}
		dstMember, dstService := strings.TrimSpace(g.DstMemberID), strings.TrimSpace(g.DstServiceID)
		if (dstMember == "") == (dstService == "") {
			return out, fmt.Errorf("network snapshot: grant %s needs exactly one destination", g.ID)
		}
		var dst member
		var names []string
		if dstService != "" {
			svc, ok := services[dstService]
			if !ok {
				return out, fmt.Errorf("network snapshot: grant %s names service %q, which is not in the snapshot", g.ID, g.DstServiceID)
			}
			dst = members[svc.memberID]
			names = []string{svc.name}
		} else {
			dst, ok = members[dstMember]
			if !ok {
				return out, fmt.Errorf("network snapshot: grant %s names member %q, which is not in the snapshot", g.ID, g.DstMemberID)
			}
			// Reaching the whole member includes the services it hosts.
			names = append([]string{dst.name}, hosted[dstMember]...)
		}
		protocols, port, err := protoPort(g.Protocol, g.Port, dstMember != "")
		if err != nil {
			return out, fmt.Errorf("network snapshot: grant %s: %w", g.ID, err)
		}
		if g.ExpiresAt != nil && !now.IsZero() && !g.ExpiresAt.After(now) {
			out.Skipped++
			continue
		}
		if src.addr == nil || dst.addr == nil || src.addr.Equal(dst.addr) || (src.addr.To4() == nil) != (dst.addr.To4() == nil) {
			out.Skipped++
			continue
		}
		if g.ExpiresAt != nil && (out.NextExpiry.IsZero() || g.ExpiresAt.Before(out.NextExpiry)) {
			out.NextExpiry = *g.ExpiresAt
		}
		for _, name := range names {
			allow(name, src.addr)
		}
		for _, proto := range protocols {
			key := fmt.Sprintf("%s>%s/%s/%d", src.addr, dst.addr, proto, port)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out.Flows = append(out.Flows, Flow{Src: src.addr, Dst: dst.addr, Protocol: proto, Port: port})
		}
	}
	sort.Slice(out.Flows, func(i, j int) bool { return flowKey(out.Flows[i]) < flowKey(out.Flows[j]) })

	// Every connected member resolves its own name and its own services.
	add := func(name string, addr net.IP) {
		if name == "" || addr == nil {
			return
		}
		allow(name, addr)
		out.Names = append(out.Names, Name{FQDN: name, Address: addr, Allowed: allowed[name]})
	}
	for _, m := range s.Members {
		rec := members[strings.TrimSpace(m.ID)]
		add(rec.name, rec.addr)
	}
	for _, svc := range s.Services {
		rec := services[strings.TrimSpace(svc.ID)]
		add(rec.name, members[rec.memberID].addr)
	}
	sort.Slice(out.Names, func(i, j int) bool { return out.Names[i].FQDN < out.Names[j].FQDN })
	return out, nil
}

func flowKey(f Flow) string {
	return fmt.Sprintf("%s>%s/%s/%05d", f.Src, f.Dst, f.Protocol, f.Port)
}

// protoPort maps a grant to iptables protocols. "any" with port 0 is every
// protocol and is only valid for a member-to-member grant.
func protoPort(protocol string, port int, memberWide bool) ([]string, int, error) {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	if proto == "any" && port == 0 {
		if !memberWide {
			return nil, 0, errors.New("a service grant needs a port")
		}
		return []string{""}, 0, nil
	}
	if port < 1 || port > 65535 {
		return nil, 0, fmt.Errorf("port %d", port)
	}
	switch proto {
	case "tcp", "udp":
		return []string{proto}, port, nil
	case "any":
		return []string{"tcp", "udp"}, port, nil
	default:
		return nil, 0, fmt.Errorf("protocol %q is not tcp, udp or any", protocol)
	}
}

// hostAddress accepts one address, bare or with a /32 or /128 prefix.
func hostAddress(raw string) (net.IP, error) {
	if !strings.Contains(raw, "/") {
		ip := net.ParseIP(raw)
		if ip == nil {
			return nil, errors.New("not an address")
		}
		return canonical(ip), nil
	}
	ip, n, err := net.ParseCIDR(raw)
	if err != nil {
		return nil, errors.New("not an address")
	}
	if ones, bits := n.Mask.Size(); ones != bits {
		return nil, errors.New("not a single host")
	}
	return canonical(ip), nil
}

func canonical(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

func inAny(subnets []*net.IPNet, ip net.IP) bool {
	for _, n := range subnets {
		if n != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// recordName returns the record's full name in lower case. The gateway
// sends dns_name; label plus suffix is the fallback.
func recordName(dnsName, label, suffix string) string {
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dnsName), "."))
	if name != "" {
		return name
	}
	label = strings.ToLower(strings.TrimSpace(label))
	suffix = strings.ToLower(strings.Trim(strings.TrimSpace(suffix), "."))
	if label == "" || suffix == "" {
		return ""
	}
	return label + "." + suffix
}
