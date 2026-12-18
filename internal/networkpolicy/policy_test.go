package networkpolicy

import (
	"net"
	"strings"
	"testing"
	"time"
)

var (
	_, tunnel4, _ = net.ParseCIDR("100.64.0.0/24")
	_, tunnel6, _ = net.ParseCIDR("fd00:64:64::/64")
	subnets       = []*net.IPNet{tunnel4, tunnel6}
	nodeAddrs     = []net.IP{net.ParseIP("100.64.0.1"), net.ParseIP("fd00:64:64::1")}
	now           = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
)

// lab is the gateway's snapshot shape: members and services by id, grants
// that refer to them.
func lab() Snapshot {
	return Snapshot{
		NetworkID: "net-1", Version: 3, Status: "active", DNSSuffix: "lab.erebrus.internal",
		Members: []Member{
			{ID: "laptop", DNSLabel: "laptop", DNSName: "laptop.lab.erebrus.internal", TunnelAddress: "100.64.0.2", State: "active"},
			{ID: "server", DNSLabel: "server", DNSName: "server.lab.erebrus.internal", TunnelAddress: "100.64.0.3/32", State: "active"},
			{ID: "phone", DNSLabel: "phone", DNSName: "phone.lab.erebrus.internal", TunnelAddress: "100.64.0.4", State: "active"},
			{ID: "agent", DNSLabel: "agent", DNSName: "agent.lab.erebrus.internal", State: "active"},
			{ID: "old", DNSLabel: "old", DNSName: "old.lab.erebrus.internal", TunnelAddress: "100.64.0.9", State: "disabled"},
		},
		Services: []Service{
			{ID: "ollama", MemberID: "server", DNSLabel: "ollama", DNSName: "ollama.lab.erebrus.internal", Protocol: "tcp", Port: 11434},
		},
		Grants: []Grant{
			{ID: "g1", SrcMemberID: "laptop", DstServiceID: "ollama", Protocol: "tcp", Port: 11434},
			{ID: "g2", SrcMemberID: "laptop", DstMemberID: "phone", Protocol: "any", Port: 0},
		},
	}
}

func flowStrings(c Compiled) []string {
	out := make([]string, 0, len(c.Flows))
	for _, f := range c.Flows {
		out = append(out, flowKey(f))
	}
	return out
}

func TestCompileResolvesMemberAndServiceGrants(t *testing.T) {
	c, err := Compile(lab(), subnets, nodeAddrs, now)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(flowStrings(c), " ")
	want := "100.64.0.2>100.64.0.3/tcp/11434 100.64.0.2>100.64.0.4//00000"
	if got != want {
		t.Fatalf("flows = %s\nwant    %s", got, want)
	}
	if c.Skipped != 0 || !c.NextExpiry.IsZero() {
		t.Fatalf("skipped = %d, next expiry = %v", c.Skipped, c.NextExpiry)
	}
}

func TestCompileAnyProtocolWithPortIsTCPAndUDP(t *testing.T) {
	s := lab()
	s.Grants = []Grant{{ID: "g", SrcMemberID: "laptop", DstMemberID: "server", Protocol: "any", Port: 53}}
	c, err := Compile(s, subnets, nodeAddrs, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(flowStrings(c), " "); got != "100.64.0.2>100.64.0.3/tcp/00053 100.64.0.2>100.64.0.3/udp/00053" {
		t.Fatalf("flows = %s", got)
	}
}

// Grants that cannot be enforced yet are left out without failing the rest.
func TestCompileSkipsDisabledUnconnectedAndExpired(t *testing.T) {
	s := lab()
	past, future := now.Add(-time.Minute), now.Add(time.Hour)
	s.Grants = []Grant{
		{ID: "to-disabled", SrcMemberID: "laptop", DstMemberID: "old", Protocol: "any"},
		{ID: "from-disabled", SrcMemberID: "old", DstMemberID: "laptop", Protocol: "any"},
		{ID: "not-connected", SrcMemberID: "agent", DstMemberID: "server", Protocol: "tcp", Port: 22},
		{ID: "expired", SrcMemberID: "phone", DstMemberID: "server", Protocol: "tcp", Port: 22, ExpiresAt: &past},
		{ID: "self", SrcMemberID: "server", DstServiceID: "ollama", Protocol: "tcp", Port: 11434},
		{ID: "live", SrcMemberID: "phone", DstMemberID: "server", Protocol: "tcp", Port: 443, ExpiresAt: &future},
	}
	c, err := Compile(s, subnets, nodeAddrs, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(flowStrings(c), " "); got != "100.64.0.4>100.64.0.3/tcp/00443" {
		t.Fatalf("flows = %s", got)
	}
	if c.Skipped != 5 || !c.NextExpiry.Equal(future) {
		t.Fatalf("skipped = %d, next expiry = %v", c.Skipped, c.NextExpiry)
	}
	// Once its time passes, the live grant goes too.
	c, err = Compile(s, subnets, nodeAddrs, future)
	if err != nil || len(c.Flows) != 0 {
		t.Fatalf("after expiry: flows = %v, err = %v", flowStrings(c), err)
	}
}

func TestCompileRejectsWholeSnapshot(t *testing.T) {
	cases := map[string]func(*Snapshot){
		"empty network id":       func(s *Snapshot) { s.NetworkID = " " },
		"version 0":              func(s *Snapshot) { s.Version = 0 },
		"unknown status":         func(s *Snapshot) { s.Status = "paused" },
		"address is a range":     func(s *Snapshot) { s.Members[0].TunnelAddress = "100.64.0.0/24" },
		"address is everything":  func(s *Snapshot) { s.Members[0].TunnelAddress = "0.0.0.0/0" },
		"address is not one":     func(s *Snapshot) { s.Members[0].TunnelAddress = "laptop" },
		"address off the tunnel": func(s *Snapshot) { s.Members[0].TunnelAddress = "192.168.1.10" },
		"address of another net": func(s *Snapshot) { s.Members[0].TunnelAddress = "8.8.8.8/32" },
		"address is the node":    func(s *Snapshot) { s.Members[0].TunnelAddress = "100.64.0.1" },
		"duplicate member":       func(s *Snapshot) { s.Members[1].ID = "laptop" },
		"unknown member state":   func(s *Snapshot) { s.Members[0].State = "banned" },
		"service on no member":   func(s *Snapshot) { s.Services[0].MemberID = "ghost" },
		"grant from no member":   func(s *Snapshot) { s.Grants[0].SrcMemberID = "ghost" },
		"grant to no service":    func(s *Snapshot) { s.Grants[0].DstServiceID = "ghost" },
		"grant to no member":     func(s *Snapshot) { s.Grants[1].DstMemberID = "ghost" },
		"grant with two targets": func(s *Snapshot) { s.Grants[0].DstMemberID = "phone" },
		"grant with no target":   func(s *Snapshot) { s.Grants[0].DstServiceID = "" },
		"protocol icmp":          func(s *Snapshot) { s.Grants[0].Protocol = "icmp" },
		"tcp without a port":     func(s *Snapshot) { s.Grants[0].Port = 0 },
		"port too high":          func(s *Snapshot) { s.Grants[0].Port = 70000 },
		"whole service, no port": func(s *Snapshot) { s.Grants[0].Protocol, s.Grants[0].Port = "any", 0 },
	}
	for name, mutate := range cases {
		s := lab()
		mutate(&s)
		if c, err := Compile(s, subnets, nodeAddrs, now); err == nil || len(c.Flows) != 0 || len(c.Names) != 0 {
			t.Errorf("%s: accepted (flows %v, err %v)", name, flowStrings(c), err)
		}
		if err := Validate(s, subnets, nodeAddrs); err == nil {
			t.Errorf("%s: Validate accepted", name)
		}
	}
}

func TestCompileClosedNetworkAllowsNothing(t *testing.T) {
	s := lab()
	s.Status = StatusClosed
	c, err := Compile(s, subnets, nodeAddrs, now)
	if err != nil || len(c.Flows) != 0 || len(c.Names) != 0 || !s.Closed() {
		t.Fatalf("closed network: flows %v, names %v, err %v", flowStrings(c), c.Names, err)
	}
}

func TestCompileIPv6Members(t *testing.T) {
	s := Snapshot{
		NetworkID: "net-6", Version: 1,
		Members: []Member{
			{ID: "a", TunnelAddress: "fd00:64:64::2/128"},
			{ID: "b", TunnelAddress: "fd00:64:64::3"},
			{ID: "c", TunnelAddress: "100.64.0.7"},
		},
		Grants: []Grant{
			{ID: "v6", SrcMemberID: "a", DstMemberID: "b", Protocol: "udp", Port: 53},
			{ID: "mixed", SrcMemberID: "a", DstMemberID: "c", Protocol: "tcp", Port: 22},
		},
	}
	c, err := Compile(s, subnets, nodeAddrs, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Flows) != 1 || !c.Flows[0].IPv6() || c.Skipped != 1 {
		t.Fatalf("flows = %v, skipped = %d", flowStrings(c), c.Skipped)
	}
}

// A name resolves for the member itself and for members holding a grant to
// it, and for nobody else.
func TestCompileNamesFollowGrants(t *testing.T) {
	c, err := Compile(lab(), subnets, nodeAddrs, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, n := range c.Names {
		var allowed []string
		for _, a := range n.Allowed {
			allowed = append(allowed, a.String())
		}
		got[n.FQDN] = n.Address.String() + " <- " + strings.Join(allowed, ",")
	}
	want := map[string]string{
		"laptop.lab.erebrus.internal": "100.64.0.2 <- 100.64.0.2",
		"server.lab.erebrus.internal": "100.64.0.3 <- 100.64.0.3",
		"phone.lab.erebrus.internal":  "100.64.0.4 <- 100.64.0.2,100.64.0.4",
		"ollama.lab.erebrus.internal": "100.64.0.3 <- 100.64.0.2,100.64.0.3",
	}
	if len(got) != len(want) {
		t.Fatalf("names = %v", got)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %q, want %q", name, got[name], w)
		}
	}
}
