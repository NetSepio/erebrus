// Package privdns projects private DNS names from one network snapshot.
// Lookup answers only an exact label.network.erebrus.internal name for a
// member of that snapshot. It does not listen, and it does not forward a
// miss, a public name, a .local name, or a loopback endpoint.
package privdns

import (
	"errors"
	"net"
	"strings"
)

const zone = "erebrus.internal"

var (
	// ErrNotFound is a name this snapshot does not answer. A public name is
	// not found. Lookup does not forward it.
	ErrNotFound = errors.New("private dns name not found")
	// ErrNotMember is an exact private name asked by a requester that is not
	// a member of the snapshot. The address is not returned.
	ErrNotMember = errors.New("private dns requester is not a member")
	// ErrLoopback is a recorded endpoint of 127.0.0.1 or ::1, or any other
	// loopback address. The address is not returned.
	ErrLoopback = errors.New("private dns endpoint is loopback")
	// ErrLocal is a .local name. It is rejected and not answered.
	ErrLocal = errors.New("private dns name uses .local")

	errNoAddress  = errors.New("private dns endpoint is not an address")
	errAmbiguous  = errors.New("private dns label is ambiguous")
	errBadNetwork = errors.New("private dns network label is invalid")
)

// Snapshot is one network's private names, in the same shape sync_network
// carries: a network DNS label (dns_suffix is label.erebrus.internal),
// members, and services. Members carry a DNS label and a tunnel address.
// Services carry a DNS label and an endpoint address.
type Snapshot struct {
	NetworkID string    `json:"network_id,omitempty"`
	DNSLabel  string    `json:"dns_label,omitempty"`
	DNSSuffix string    `json:"dns_suffix,omitempty"`
	Version   int64     `json:"version,omitempty"`
	Members   []Member  `json:"members"`
	Services  []Service `json:"services"`
}

// Member is a device, application, or agent. TunnelAddress is the member
// CIDR. Address and CIDR are accepted as the same kind of address.
type Member struct {
	DNSLabel      string `json:"dns_label,omitempty"`
	DNSName       string `json:"dns_name,omitempty"`
	TunnelAddress string `json:"tunnel_address,omitempty"`
	Address       string `json:"address,omitempty"`
	CIDR          string `json:"cidr,omitempty"`
}

// Service is a named endpoint. Endpoint is the recorded address, with or
// without a port. Address is accepted as the same kind of address.
type Service struct {
	DNSLabel string `json:"dns_label,omitempty"`
	DNSName  string `json:"dns_name,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Address  string `json:"address,omitempty"`
}

// Lookup returns the address for name when it is exactly
// {label}.{network}.erebrus.internal and requesterCIDR is a member of s.
// Any other name, including a public name, is ErrNotFound. .local names
// are ErrLocal. A recorded loopback endpoint is ErrLoopback and is never
// returned as 127.0.0.1 or ::1. Lookup does not query an upstream resolver.
func (s Snapshot) Lookup(name, requesterCIDR string) (string, error) {
	query, err := normalizeQuery(name)
	if err != nil {
		return "", err
	}
	// A bad or .local network label does not own public names. Those stay
	// not-found so a caller can still tell a miss from a rejected name.
	network, err := s.networkLabel()
	if err != nil {
		return "", ErrNotFound
	}
	label, ok := splitExact(query, network)
	if !ok {
		return "", ErrNotFound
	}
	addr, found, err := s.find(network, label)
	if !found {
		return "", ErrNotFound
	}
	if !s.member(requesterCIDR) {
		return "", ErrNotMember
	}
	if err != nil {
		return "", err
	}
	if isLoopbackAddress(addr) {
		return "", ErrLoopback
	}
	return addr, nil
}

func (s Snapshot) networkLabel() (string, error) {
	label := strings.ToLower(strings.TrimSpace(s.DNSLabel))
	suffix := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s.DNSSuffix), "."))
	if isLocal(label) || isLocal(suffix) {
		return "", ErrLocal
	}
	if suffix != "" {
		if !strings.HasSuffix(suffix, "."+zone) {
			return "", errBadNetwork
		}
		head := strings.TrimSuffix(suffix, "."+zone)
		if !validLabel(head) {
			return "", errBadNetwork
		}
		if label != "" && label != head {
			return "", errBadNetwork
		}
		label = head
	}
	if !validLabel(label) {
		return "", errBadNetwork
	}
	return label, nil
}

func (s Snapshot) find(network, label string) (string, bool, error) {
	var addrs []string
	var matchErr error
	matched := false
	scan := func(recLabel, recName, raw string) {
		got, ok := recordLabel(network, recLabel, recName)
		if !ok || got != label {
			return
		}
		matched = true
		if matchErr != nil {
			return
		}
		addr, err := parseAddress(raw)
		if err != nil {
			matchErr = err
			return
		}
		addrs = append(addrs, addr)
	}
	for _, m := range s.Members {
		scan(m.DNSLabel, m.DNSName, firstSet(m.TunnelAddress, m.Address, m.CIDR))
	}
	for _, svc := range s.Services {
		scan(svc.DNSLabel, svc.DNSName, firstSet(svc.Endpoint, svc.Address))
	}
	if !matched {
		return "", false, nil
	}
	if matchErr != nil {
		return "", true, matchErr
	}
	uniq := map[string]struct{}{}
	for _, addr := range addrs {
		uniq[addr] = struct{}{}
	}
	if len(uniq) != 1 {
		return "", true, errAmbiguous
	}
	return addrs[0], true, nil
}

func (s Snapshot) member(requesterCIDR string) bool {
	ip := requesterIP(requesterCIDR)
	if ip == nil {
		return false
	}
	for _, m := range s.Members {
		for _, raw := range []string{m.TunnelAddress, m.Address, m.CIDR} {
			if prefixContains(raw, ip) {
				return true
			}
		}
	}
	return false
}

func normalizeQuery(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" || strings.Contains(n, "..") {
		return "", ErrNotFound
	}
	n = strings.TrimSuffix(n, ".")
	if n == "" {
		return "", ErrNotFound
	}
	if isLocal(n) {
		return "", ErrLocal
	}
	return n, nil
}

func splitExact(name, network string) (string, bool) {
	suffix := network + "." + zone
	if name == suffix || !strings.HasSuffix(name, "."+suffix) {
		return "", false
	}
	label := strings.TrimSuffix(name, "."+suffix)
	if !validLabel(label) {
		return "", false
	}
	return label, true
}

func recordLabel(network, dnsLabel, dnsName string) (string, bool) {
	label := strings.ToLower(strings.TrimSpace(dnsLabel))
	recName := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dnsName), "."))
	if recName != "" {
		if isLocal(recName) {
			return "", false
		}
		suffix := "." + network + "." + zone
		if !strings.HasSuffix(recName, suffix) {
			return "", false
		}
		head := strings.TrimSuffix(recName, suffix)
		if !validLabel(head) {
			return "", false
		}
		if label == "" {
			label = head
		} else if label != head {
			return "", false
		}
	}
	if !validLabel(label) {
		return "", false
	}
	return label, true
}

func validLabel(label string) bool {
	if label == "" || len(label) > 63 || isLocal(label) {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func isLocal(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.Trim(n, ".")
	return n == "local" || strings.Contains(n, ".local")
}

func parseAddress(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errNoAddress
	}
	if isLocal(raw) {
		return "", ErrLocal
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" || isLocal(host) {
		return "", ErrLocal
	}
	if ip := net.ParseIP(host); ip != nil {
		return canonicalIP(ip)
	}
	if strings.Contains(host, "/") {
		ip, network, err := net.ParseCIDR(host)
		if err != nil || network == nil {
			return "", errNoAddress
		}
		ones, bits := network.Mask.Size()
		if ones != bits {
			return "", errNoAddress
		}
		return canonicalIP(ip)
	}
	return "", errNoAddress
}

func canonicalIP(ip net.IP) (string, error) {
	if ip == nil {
		return "", errNoAddress
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	s := ip.String()
	if ip.IsLoopback() || s == "127.0.0.1" || s == "::1" {
		return "", ErrLoopback
	}
	return s, nil
}

func isLoopbackAddress(addr string) bool {
	ip := net.ParseIP(strings.TrimSpace(addr))
	if ip == nil {
		return addr == "127.0.0.1" || addr == "::1"
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	s := ip.String()
	return ip.IsLoopback() || s == "127.0.0.1" || s == "::1"
}

func requesterIP(raw string) net.IP {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	if ip := net.ParseIP(raw); ip != nil {
		return ip
	}
	host, _, ok := strings.Cut(raw, "/")
	if !ok {
		return nil
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return nil
	}
	_, network, err := net.ParseCIDR(raw)
	if err != nil || network == nil || !network.Contains(ip) {
		return nil
	}
	return ip
}

func prefixContains(raw string, ip net.IP) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || ip == nil {
		return false
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	if other := net.ParseIP(raw); other != nil {
		return other.Equal(ip)
	}
	if _, network, err := net.ParseCIDR(raw); err == nil && network != nil {
		return network.Contains(ip)
	}
	return false
}

func firstSet(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
