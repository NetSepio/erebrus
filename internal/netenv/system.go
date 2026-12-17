// Package netenv reads the host's network state that client traffic depends
// on: the default route and the uplink behind it, routes the tunnel subnet
// must not overlap, IPv6 reachability, IP forwarding and the NAT rules. It
// derives the WireGuard NAT settings from that state at startup and runs the
// egress self-check. Everything that touches the host goes through System so
// tests use fakes.
package netenv

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/shirou/gopsutil/v3/mem"
)

// Route is one IPv4 route from the main routing table.
type Route struct {
	Iface  string
	Dst    *net.IPNet
	Metric int
}

// IsDefault reports whether the route is a default route (0.0.0.0/0).
func (r Route) IsDefault() bool {
	if r.Dst == nil {
		return false
	}
	ones, _ := r.Dst.Mask.Size()
	return ones == 0
}

// System is the host access netenv needs.
type System interface {
	// Routes returns the IPv4 routes of the main table, default route included.
	Routes() ([]Route, error)
	// HasGlobalIPv6Route reports whether the host has a usable IPv6 default route.
	HasGlobalIPv6Route() (bool, error)
	// MemoryBytes is the host's total memory, 0 when unknown.
	MemoryBytes() uint64
	// IPForward reports net.ipv4.ip_forward.
	IPForward() (bool, error)
	// RuleExists runs iptables -C (or ip6tables) for the rule.
	RuleExists(r netcidr.Rule) (bool, error)
	// DialFrom opens and closes a TCP connection to addr from source address src.
	DialFrom(ctx context.Context, src net.IP, addr string) error
}

// DefaultRoute returns the default route with the lowest metric.
func DefaultRoute(routes []Route) (Route, bool) {
	var best Route
	found := false
	for _, r := range routes {
		if !r.IsDefault() {
			continue
		}
		if !found || r.Metric < best.Metric {
			best, found = r, true
		}
	}
	return best, found
}

// Host returns the System backed by this machine (Linux /proc, iptables).
func Host() System { return hostSystem{} }

type hostSystem struct{}

const (
	procRoute     = "/proc/net/route"
	procIPv6Route = "/proc/net/ipv6_route"
	procForward   = "/proc/sys/net/ipv4/ip_forward"
)

func (hostSystem) Routes() ([]Route, error) {
	f, err := os.Open(procRoute)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseProcRoute(bufio.NewScanner(f))
}

func (hostSystem) HasGlobalIPv6Route() (bool, error) {
	f, err := os.Open(procIPv6Route)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return parseIPv6DefaultRoute(bufio.NewScanner(f))
}

func (hostSystem) MemoryBytes() uint64 {
	vm, err := mem.VirtualMemory()
	if err != nil {
		return 0
	}
	return vm.Total
}

func (hostSystem) IPForward() (bool, error) {
	b, err := os.ReadFile(procForward)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(b)) == "1", nil
}

func (hostSystem) RuleExists(r netcidr.Rule) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, r.Binary(), r.Args("-C")...).CombinedOutput()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("%s -C: %v: %s", r.Binary(), err, strings.TrimSpace(string(out)))
}

func (hostSystem) DialFrom(ctx context.Context, src net.IP, addr string) error {
	network := "tcp"
	if src.To4() != nil {
		network = "tcp4"
	}
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: src}}
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// rtfUp and rtfReject are route flags from linux/route.h.
const (
	rtfUp     = 0x0001
	rtfReject = 0x0200
)

// parseProcRoute reads /proc/net/route. Destination and mask are hex in host
// byte order.
func parseProcRoute(sc *bufio.Scanner) ([]Route, error) {
	var out []Route
	header := true
	for sc.Scan() {
		if header {
			header = false
			continue
		}
		f := strings.Fields(sc.Text())
		if len(f) < 8 {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&rtfUp == 0 || flags&rtfReject != 0 {
			continue
		}
		dst, err1 := hexIPv4(f[1])
		mask, err2 := hexIPv4(f[7])
		metric, err3 := strconv.Atoi(f[6])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		out = append(out, Route{
			Iface:  f[0],
			Dst:    &net.IPNet{IP: dst.Mask(net.IPMask(mask)), Mask: net.IPMask(mask)},
			Metric: metric,
		})
	}
	return out, sc.Err()
}

func hexIPv4(s string) (net.IP, error) {
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return nil, err
	}
	ip := make(net.IP, 4)
	binary.NativeEndian.PutUint32(ip, uint32(v))
	return ip, nil
}

// parseIPv6DefaultRoute reports whether /proc/net/ipv6_route has an IPv6
// default route that is up, not a reject route and not on loopback.
func parseIPv6DefaultRoute(sc *bufio.Scanner) (bool, error) {
	zero := strings.Repeat("0", 32)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 || f[0] != zero || f[1] != "00" || f[9] == "lo" {
			continue
		}
		flags, err := strconv.ParseUint(f[8], 16, 32)
		if err != nil || flags&rtfUp == 0 || flags&rtfReject != 0 {
			continue
		}
		if _, err := hex.DecodeString(f[4]); err != nil {
			continue
		}
		return true, nil
	}
	return false, sc.Err()
}
