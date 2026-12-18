// Package netcidr holds shared IPv4/IPv6 subnet helpers for WireGuard addressing
// and derived NAT rules. Operator-configured prefixes are followed as-is.
package netcidr

import (
	"encoding/binary"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

const (
	minIPv4Prefix = 16
	maxIPv4Prefix = 28
	minIPv6Prefix = 64
	maxIPv6Prefix = 112
	defaultNATIF  = "eth0"
)

// ParseIPv4Subnet accepts a host CIDR such as "100.64.0.1/24" and returns the
// network (100.64.0.0/24). Prefix must be /16–/28.
func ParseIPv4Subnet(s string) (*net.IPNet, error) {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("WG_IPv4_SUBNET: %w", err)
	}
	if ip.To4() == nil {
		return nil, fmt.Errorf("WG_IPv4_SUBNET must be an IPv4 CIDR")
	}
	ones, bits := n.Mask.Size()
	if bits != 32 || ones < minIPv4Prefix || ones > maxIPv4Prefix {
		return nil, fmt.Errorf("WG_IPv4_SUBNET prefix must be /%d to /%d", minIPv4Prefix, maxIPv4Prefix)
	}
	return n, nil
}

// ParseIPv6Subnet accepts a host CIDR such as "fd00:64:64::1/64" and returns
// the network. Prefix must be /64–/112.
func ParseIPv6Subnet(s string) (*net.IPNet, error) {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("WG_IPv6_SUBNET: %w", err)
	}
	if ip.To4() != nil || ip.To16() == nil {
		return nil, fmt.Errorf("WG_IPv6_SUBNET must be an IPv6 CIDR")
	}
	ones, bits := n.Mask.Size()
	if bits != 128 || ones < minIPv6Prefix || ones > maxIPv6Prefix {
		return nil, fmt.Errorf("WG_IPv6_SUBNET prefix must be /%d to /%d", minIPv6Prefix, maxIPv6Prefix)
	}
	return n, nil
}

// HostCIDR formats the host address with the prefix length, e.g. 100.64.0.1/24.
func HostCIDR(s string) string {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil {
		return s
	}
	ones, _ := n.Mask.Size()
	return fmt.Sprintf("%s/%d", ip.String(), ones)
}

// HostOffset is the integer distance from the network address to ip.
func HostOffset(ip net.IP, n *net.IPNet) (uint64, error) {
	ip4 := ip.To4()
	if ip4 == nil || n == nil {
		return 0, fmt.Errorf("not IPv4")
	}
	net4 := n.IP.To4()
	if net4 == nil {
		net4 = n.IP.Mask(n.Mask).To4()
	}
	if net4 == nil {
		return 0, fmt.Errorf("not IPv4 subnet")
	}
	a := binary.BigEndian.Uint32(ip4)
	b := binary.BigEndian.Uint32(net4)
	if a < b {
		return 0, fmt.Errorf("address outside subnet")
	}
	return uint64(a - b), nil
}

// AddOffset returns network+offset as a 16-byte IP (IPv4-mapped or IPv6).
func AddOffset(network net.IP, offset uint64) net.IP {
	out := make(net.IP, 16)
	src := network.To16()
	if src == nil {
		return network
	}
	copy(out, src)
	carry := offset
	for i := 15; i >= 0 && carry > 0; i-- {
		sum := uint64(out[i]) + (carry & 0xff)
		out[i] = byte(sum)
		carry = (carry >> 8) + (sum >> 8)
	}
	return out
}

// SkipIPv4Host reports addresses that confuse some clients (.0 and .255).
func SkipIPv4Host(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && (ip4[3] == 0 || ip4[3] == 255)
}

// Rule is one firewall rule the node installs for client traffic.
type Rule struct {
	IPv6  bool
	Table string   // "" is the filter table
	Chain string   // FORWARD or POSTROUTING
	Spec  []string // match and target, without -A/-I/-D/-C
}

// Binary is the iptables binary for the rule's address family.
func (r Rule) Binary() string {
	if r.IPv6 {
		return "ip6tables"
	}
	return "iptables"
}

// Args returns the iptables arguments for op (-I, -D or -C).
func (r Rule) Args(op string) []string {
	var args []string
	if r.Table != "" {
		args = append(args, "-t", r.Table)
	}
	args = append(args, op, r.Chain)
	return append(args, r.Spec...)
}

// WithInterface returns the rule with the wg-quick %i placeholder replaced.
func (r Rule) WithInterface(iface string) Rule {
	out := r
	out.Spec = make([]string, len(r.Spec))
	for i, v := range r.Spec {
		out.Spec[i] = strings.ReplaceAll(v, "%i", iface)
	}
	return out
}

func (r Rule) command(op string) string {
	return r.Binary() + " " + strings.Join(r.Args(op), " ")
}

func (r Rule) insertCommand() string {
	return r.command("-C") + " 2>/dev/null || " + r.command("-I")
}

func (r Rule) deleteCommand() string {
	return r.command("-D") + " 2>/dev/null || true"
}

// PeerForwarding is the gateway's instruction for same-tunnel member
// forwarding. Mode is closed or private. Forwarding is deny or legacy.
// Reason is ok, missing, stale, or unverified. The node's own access mode
// is not an input.
type PeerForwarding struct {
	Mode       string
	Forwarding string
	Reason     string
	FreshUntil time.Time
}

// IsolationEnabled reports whether same-tunnel forwarding is denied.
// It is false only for a fresh legacy allow on a private node. A zero
// PeerForwarding denies.
func IsolationEnabled(p PeerForwarding, now time.Time) bool {
	if p.Forwarding == "legacy" && p.Reason == "ok" && p.Mode == "private" &&
		!p.FreshUntil.IsZero() && p.FreshUntil.After(now) {
		return false
	}
	return true
}

// PeerChain is the filter chain that decides traffic from one tunnel member
// to another. PostUp creates it holding a single DROP and jumps to it from
// the head of FORWARD. The running node replaces its contents (see
// internal/peerpolicy); nothing else writes to it.
const PeerChain = "EREBRUS-PEERS"

// PeerChainJump is the FORWARD rule that sends same-tunnel traffic to
// PeerChain. wgIface may be wg-quick's %i placeholder.
func PeerChainJump(ipv6 bool, wgIface string) Rule {
	return Rule{IPv6: ipv6, Chain: "FORWARD", Spec: []string{"-i", wgIface, "-o", wgIface, "-j", PeerChain}}
}

// NATRules lists the FORWARD and MASQUERADE rules for the tunnel subnets.
// wgIface may be wg-quick's %i placeholder. outIface is the uplink. The
// same-tunnel decision is not in this list: PeerChainJump sends that traffic
// to PeerChain before either accept is reached.
func NATRules(v4Net, v6Net *net.IPNet, wgIface, outIface string) []Rule {
	if outIface == "" {
		outIface = defaultNATIF
	}
	var rules []Rule
	add := func(ipv6 bool, n *net.IPNet) {
		s := n.String()
		rules = append(rules,
			Rule{IPv6: ipv6, Chain: "FORWARD", Spec: []string{"-i", wgIface, "-s", s, "-j", "ACCEPT"}},
			Rule{IPv6: ipv6, Chain: "FORWARD", Spec: []string{"-o", wgIface, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"}},
			Rule{IPv6: ipv6, Table: "nat", Chain: "POSTROUTING", Spec: []string{"-s", s, "-o", outIface, "-j", "MASQUERADE"}},
		)
	}
	if v4Net != nil {
		add(false, v4Net)
	}
	if v6Net != nil {
		add(true, v6Net)
	}
	return rules
}

func hookScripts(rules []Rule) (up, down string) {
	upParts := make([]string, 0, len(rules))
	downParts := make([]string, 0, len(rules))
	for _, r := range rules {
		upParts = append(upParts, r.insertCommand())
	}
	for i := len(rules) - 1; i >= 0; i-- {
		downParts = append(downParts, rules[i].deleteCommand())
	}
	return strings.Join(upParts, "; "), strings.Join(downParts, "; ")
}

// peerChainCommands returns the PostUp and PostDown commands for one address
// family. PostUp leaves PeerChain holding only a DROP and puts the jump at
// position 1 of FORWARD: the jump is deleted and inserted again, so it ends
// above every rule an earlier command or an earlier run inserted.
func peerChainCommands(ipv6 bool) (up, down []string) {
	jump := PeerChainJump(ipv6, "%i")
	bin := jump.Binary()
	spec := strings.Join(jump.Spec, " ")
	quiet := " 2>/dev/null || true"
	up = []string{
		bin + " -N " + PeerChain + quiet,
		bin + " -F " + PeerChain,
		bin + " -A " + PeerChain + " -j DROP",
		bin + " -D FORWARD " + spec + quiet,
		bin + " -I FORWARD 1 " + spec,
	}
	down = []string{
		bin + " -D FORWARD " + spec + quiet,
		bin + " -F " + PeerChain + quiet,
		bin + " -X " + PeerChain + quiet,
	}
	return up, down
}

func peerChainHooks(v4, v6 bool) (up, down []string) {
	if v4 {
		u, d := peerChainCommands(false)
		up, down = append(up, u...), append(down, d...)
	}
	if v6 {
		u, d := peerChainCommands(true)
		up, down = append(up, u...), append(down, d...)
	}
	return up, down
}

// DeriveHooks builds wg-quick PostUp/PostDown from the configured subnets.
// outIface is the uplink, normally the default-route interface. %i is the
// WG interface.
//
// The NAT and FORWARD rules are inserted at the top of their chains, so a
// host firewall that ends FORWARD with a REJECT cannot shadow them, and each
// insert is skipped when the rule is already there. The same-tunnel chain
// and its jump come last, so the jump is the first FORWARD rule and member
// to member traffic is dropped until the node applies the gateway's
// decision. PostDown removes the jump and the chain, then deletes the other
// rules in reverse order; it tolerates rules that are already gone, so
// wg-quick down always runs to the end.
func DeriveHooks(v4Net, v6Net *net.IPNet, outIface string) (up, down string) {
	natUp, natDown := hookScripts(NATRules(v4Net, v6Net, "%i", outIface))
	chainUp, chainDown := peerChainHooks(v4Net != nil, v6Net != nil)
	// An earlier build inserted a bare same-tunnel DROP into FORWARD, and
	// wg-quick down of the new config does not run that build's PostDown.
	// The leftover rule sits under the jump and drops traffic an open chain
	// returns. Delete it before the chain is created. An operator who wants
	// the same rule puts it back in a custom PostUp, which runs after this
	// delete and before the jump.
	for _, f := range []struct {
		on  bool
		bin string
	}{{v4Net != nil, "iptables"}, {v6Net != nil, "ip6tables"}} {
		if f.on {
			chainUp = append([]string{legacySameTunnelDropDelete(f.bin)}, chainUp...)
		}
	}
	return joinHooks(natUp, strings.Join(chainUp, "; ")), joinHooks(strings.Join(chainDown, "; "), natDown)
}

// legacySameTunnelDropDelete removes one bare same-tunnel DROP. The rule
// text is the same as an operator rule, so the delete runs before a custom
// PostUp and the operator script can insert its own copy again.
func legacySameTunnelDropDelete(bin string) string {
	return bin + " -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"
}

func legacySameTunnelDropDeletes(ipv6 bool) []string {
	out := []string{legacySameTunnelDropDelete("iptables")}
	if ipv6 {
		out = append(out, legacySameTunnelDropDelete("ip6tables"))
	}
	return out
}

// EnsurePeerChain adds the same-tunnel chain to a custom hook. A leftover
// same-tunnel DROP is deleted first, then the operator's PostUp commands
// run, then the chain commands, so the jump lands above any rule the
// operator inserts. The chain commands go before the operator's PostDown
// commands. MASQUERADE is left in place. ipv6 adds the ip6tables commands.
// A later call replaces the commands an earlier call added.
func EnsurePeerChain(postUp, postDown string, ipv6 bool) (string, string) {
	allUp, allDown := peerChainHooks(true, true)
	allUp = append(legacySameTunnelDropDeletes(true), allUp...)
	postUp = removeCommands(postUp, allUp)
	postDown = removeCommands(postDown, allDown)
	// A trailing ";" on the operator's script would join into ";;".
	postUp = strings.TrimRight(strings.TrimSpace(postUp), "; ")
	postDown = strings.TrimLeft(strings.TrimSpace(postDown), "; ")
	up, down := peerChainHooks(true, ipv6)
	return joinHooks(strings.Join(legacySameTunnelDropDeletes(ipv6), "; "), joinHooks(postUp, strings.Join(up, "; "))), joinHooks(strings.Join(down, "; "), postDown)
}

func removeCommands(script string, cmds []string) string {
	drop := make(map[string]struct{}, len(cmds))
	for _, c := range cmds {
		drop[c] = struct{}{}
	}
	parts := strings.Split(script, ";")
	kept := make([]string, 0, len(parts))
	removed := false
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if _, ok := drop[trimmed]; ok {
			removed = true
			continue
		}
		kept = append(kept, trimmed)
	}
	if !removed {
		return strings.TrimSpace(script)
	}
	return strings.Join(kept, "; ")
}

func joinHooks(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "; " + b
}

// The .env template before 2b9d8f3 (2026-09-09), the installer of that time
// and the old Compose defaults wrote these hooks. They hard-code the uplink,
// append behind any host REJECT and NAT either 10.0.0.0/16 or everything.
var (
	legacyPostUp = regexp.MustCompile(`^iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; ` +
		`iptables -t nat -A POSTROUTING (-s 10\.0\.0\.0/16 )?-o [A-Za-z0-9_.@-]+ -j MASQUERADE;?$`)
	legacyPostDown = regexp.MustCompile(`^iptables -D FORWARD -i %i -j ACCEPT; iptables -D FORWARD -o %i -j ACCEPT; ` +
		`iptables -t nat -D POSTROUTING (-s 10\.0\.0\.0/16 )?-o [A-Za-z0-9_.@-]+ -j MASQUERADE;?$`)
)

// IsLegacyPostUp reports whether s is a PostUp hook from the old templates.
func IsLegacyPostUp(s string) bool { return legacyPostUp.MatchString(normalizeHook(s)) }

// IsLegacyPostDown reports whether s is a PostDown hook from the old templates.
func IsLegacyPostDown(s string) bool { return legacyPostDown.MatchString(normalizeHook(s)) }

func normalizeHook(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	s = strings.Join(strings.Fields(s), " ")
	return strings.ReplaceAll(s, " ;", ";")
}

// MasqueradesSubnet reports whether a custom PostUp appears to NAT the tunnel
// subnet: it has a MASQUERADE rule that is either unrestricted or names the
// subnet. It is a heuristic for an operator warning, not a parser.
func MasqueradesSubnet(postUp string, n *net.IPNet) bool {
	for _, cmd := range strings.Split(postUp, ";") {
		f := strings.Fields(cmd)
		if !containsWord(f, "MASQUERADE") {
			continue
		}
		src := ""
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "-s" || f[i] == "--source" {
				src = f[i+1]
			}
		}
		if src == "" || n == nil {
			return true
		}
		if _, sn, err := net.ParseCIDR(src); err == nil && Overlaps(sn, n) {
			return true
		}
	}
	return false
}

func containsWord(fields []string, w string) bool {
	for _, f := range fields {
		if f == w {
			return true
		}
	}
	return false
}

// Overlaps reports whether two networks share any address.
func Overlaps(a, b *net.IPNet) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Contains(b.IP) || b.Contains(a.IP)
}
