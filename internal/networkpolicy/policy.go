// Package networkpolicy turns a versioned member-grant snapshot into
// iptables and ip6tables insert lines. It does not run those commands.
package networkpolicy

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// Snapshot is one network's member-to-member grants. Version is monotonic
// and starts at 1. A snapshot is rejected whole: Rules returns no lines.
type Snapshot struct {
	NetworkID string  `json:"network_id"`
	Version   int64   `json:"version"`
	Grants    []Grant `json:"grants"`
}

// Grant is one allowed flow. Src and Dst are CIDRs. Protocol is tcp or udp.
// Port is the destination port.
type Grant struct {
	Src      string `json:"src"`
	Dst      string `json:"dst"`
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

// Rules returns one check-or-insert line per grant. IPv4 uses iptables and
// IPv6 uses ip6tables. Each line is -C FORWARD ... || -I FORWARD with
// -s src -d dst -p proto --dport port -j ACCEPT. Later -I commands land
// above earlier ones, which is what puts these ACCEPTs above the
// same-tunnel DROP after AppendGrantInserts. Version 0, an empty network
// id, a wildcard destination, port 0, or a protocol other than tcp or udp
// returns an error and no lines.
func Rules(s Snapshot) ([]string, error) {
	if s.Version <= 0 {
		return nil, errors.New("network snapshot: version must be greater than 0")
	}
	if strings.TrimSpace(s.NetworkID) == "" {
		return nil, errors.New("network snapshot: network id is empty")
	}
	lines := make([]string, 0, len(s.Grants))
	for _, g := range s.Grants {
		line, err := grantInsert(g)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil, nil
	}
	return lines, nil
}

func grantInsert(g Grant) (string, error) {
	proto := strings.TrimSpace(g.Protocol)
	if proto != "tcp" && proto != "udp" {
		return "", fmt.Errorf("network snapshot: protocol %q is not tcp or udp", g.Protocol)
	}
	if g.Port <= 0 || g.Port > 65535 {
		return "", fmt.Errorf("network snapshot: port %d", g.Port)
	}
	src4, src, err := parseGrantCIDR(g.Src)
	if err != nil {
		return "", fmt.Errorf("network snapshot: src %q: %w", g.Src, err)
	}
	dst4, dst, err := parseGrantCIDR(g.Dst)
	if err != nil {
		return "", fmt.Errorf("network snapshot: dst %q: %w", g.Dst, err)
	}
	if dst == "0.0.0.0/0" || dst == "::/0" {
		return "", fmt.Errorf("network snapshot: wildcard destination %s", dst)
	}
	if src4 != dst4 {
		return "", errors.New("network snapshot: src and dst address families differ")
	}
	bin := "iptables"
	if !src4 {
		bin = "ip6tables"
	}
	spec := fmt.Sprintf("-s %s -d %s -p %s --dport %d -j ACCEPT", src, dst, proto, g.Port)
	return bin + " -C FORWARD " + spec + " 2>/dev/null || " + bin + " -I FORWARD " + spec, nil
}

func parseGrantCIDR(s string) (v4 bool, norm string, err error) {
	_, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil || n == nil {
		return false, "", errors.New("invalid CIDR")
	}
	_, bits := n.Mask.Size()
	switch bits {
	case 32:
		return true, n.String(), nil
	case 128:
		return false, n.String(), nil
	default:
		return false, "", errors.New("invalid CIDR")
	}
}

// AppendGrantInserts places grant insert lines after the same-tunnel DROP
// inserts in postUp. iptables and ip6tables -I run in script order, so an
// insert that follows the DROP lands above it. DROP lines are not removed.
// When postUp has no DROP insert, the lines are appended and no DROP is added.
func AppendGrantInserts(postUp string, inserts []string) string {
	kept := make([]string, 0, len(inserts))
	for _, line := range inserts {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) == 0 {
		return postUp
	}
	parts := splitCommands(postUp)
	lastDrop := -1
	for i, part := range parts {
		if isSameTunnelDropInsert(part) {
			lastDrop = i
		}
	}
	if lastDrop == -1 {
		return joinCommands(append(parts, kept...))
	}
	out := make([]string, 0, len(parts)+len(kept))
	out = append(out, parts[:lastDrop+1]...)
	out = append(out, kept...)
	out = append(out, parts[lastDrop+1:]...)
	return joinCommands(out)
}

func splitCommands(script string) []string {
	raw := strings.Split(script, ";")
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func joinCommands(parts []string) string {
	return strings.Join(parts, "; ")
}

// MeshAdmissionEnabled reports whether direct or relay mesh is admitted.
// Direct and relay mesh are not enabled on this engine. S6B governance
// cannot turn the flag on from a node config or a client hello.
func MeshAdmissionEnabled() bool {
	return false
}

func isSameTunnelDropInsert(cmd string) bool {
	inserted := cmd
	if i := strings.Index(cmd, "|| "); i >= 0 {
		inserted = strings.TrimSpace(cmd[i+3:])
	}
	fields := strings.Fields(inserted)
	if len(fields) == 0 || (fields[0] != "iptables" && fields[0] != "ip6tables") {
		return false
	}
	in, out, target := "", "", ""
	insert := false
	for i := 0; i < len(fields); i++ {
		switch fields[i] {
		case "-I":
			if i+1 < len(fields) && fields[i+1] == "FORWARD" {
				insert = true
			}
		case "-i", "-o", "-j":
			if i+1 >= len(fields) {
				continue
			}
			switch fields[i] {
			case "-i":
				in = fields[i+1]
			case "-o":
				out = fields[i+1]
			case "-j":
				target = fields[i+1]
			}
			i++
		}
	}
	return insert && target == "DROP" && in != "" && in == out
}
