package networkpolicy

import (
	"strings"
	"testing"

	"github.com/NetSepio/erebrus/internal/netcidr"
)

func allowSnapshot() Snapshot {
	return Snapshot{
		NetworkID: "net-1",
		Version:   3,
		Grants: []Grant{
			{Src: "100.64.0.2/32", Dst: "100.64.0.3/32", Protocol: "tcp", Port: 443},
			{Src: "fd00:64:64::2/128", Dst: "fd00:64:64::3/128", Protocol: "udp", Port: 53},
		},
	}
}

func TestMeshAdmissionStaysClosed(t *testing.T) {
	if MeshAdmissionEnabled() {
		t.Fatal("direct and relay mesh admission is enabled")
	}
}

func TestRulesAllowMemberGrant(t *testing.T) {
	lines, err := Rules(allowSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"iptables -C FORWARD -s 100.64.0.2/32 -d 100.64.0.3/32 -p tcp --dport 443 -j ACCEPT 2>/dev/null || iptables -I FORWARD -s 100.64.0.2/32 -d 100.64.0.3/32 -p tcp --dport 443 -j ACCEPT",
		"ip6tables -C FORWARD -s fd00:64:64::2/128 -d fd00:64:64::3/128 -p udp --dport 53 -j ACCEPT 2>/dev/null || ip6tables -I FORWARD -s fd00:64:64::2/128 -d fd00:64:64::3/128 -p udp --dport 53 -j ACCEPT",
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %#v", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("line %d =\n%s\nwant\n%s", i, lines[i], want[i])
		}
		if strings.Contains(lines[i], "-j DROP") {
			t.Errorf("grant line removes or adds a DROP: %s", lines[i])
		}
	}
	if !strings.HasPrefix(lines[0], "iptables ") || !strings.HasPrefix(lines[1], "ip6tables ") {
		t.Fatalf("family mixed into the wrong line: %#v", lines)
	}
}

func TestRulesRejectWildcard(t *testing.T) {
	base := allowSnapshot()
	cases := []struct {
		name string
		edit func(*Snapshot)
	}{
		{"version 0", func(s *Snapshot) { s.Version = 0 }},
		{"empty network id", func(s *Snapshot) { s.NetworkID = "  " }},
		{"ipv4 wildcard", func(s *Snapshot) { s.Grants[0].Dst = "0.0.0.0/0" }},
		{"ipv4 wildcard host bits", func(s *Snapshot) { s.Grants[0].Dst = "10.1.2.3/0" }},
		{"ipv6 wildcard", func(s *Snapshot) { s.Grants[1].Dst = "::/0" }},
		{"port 0", func(s *Snapshot) { s.Grants[0].Port = 0 }},
		{"protocol outside tcp/udp", func(s *Snapshot) { s.Grants[1].Protocol = "icmp" }},
		{"second protocol", func(s *Snapshot) { s.Grants[0].Protocol = "tcp,udp" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := base
			snap.Grants = append([]Grant(nil), base.Grants...)
			tc.edit(&snap)
			lines, err := Rules(snap)
			if err == nil || lines != nil {
				t.Fatalf("got lines=%#v err=%v", lines, err)
			}
		})
	}
}

func TestAppendGrantInsertsPlacesAcceptAboveDrop(t *testing.T) {
	v4, err := netcidr.ParseIPv4Subnet("100.64.0.1/24")
	if err != nil {
		t.Fatal(err)
	}
	v6, err := netcidr.ParseIPv6Subnet("fd00:64:64::1/64")
	if err != nil {
		t.Fatal(err)
	}
	up, _ := netcidr.DeriveHooks(v4, v6, "ens3")
	lines, err := Rules(allowSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	got := AppendGrantInserts(up, lines)
	if strings.Count(got, "-j DROP") != strings.Count(up, "-j DROP") {
		t.Fatalf("DROP removed:\n%s", got)
	}
	for _, bin := range []string{"iptables", "ip6tables"} {
		if !strings.Contains(got, bin+" -I FORWARD -i %i -o %i -j DROP") {
			t.Fatalf("%s DROP missing:\n%s", bin, got)
		}
	}
	v4Inserts := forwardInserts(got, "iptables")
	if !strings.Contains(v4Inserts[len(v4Inserts)-1], "--dport 443 -j ACCEPT") {
		t.Fatalf("v4 accept is not inserted after the DROP: %v", v4Inserts)
	}
	if drop, accept := indexOf(v4Inserts, "-j DROP"), indexOf(v4Inserts, "--dport 443"); drop < 0 || accept < drop {
		t.Fatalf("v4 accept not above DROP via later -I: %v", v4Inserts)
	}
	v6Inserts := forwardInserts(got, "ip6tables")
	if drop, accept := indexOf(v6Inserts, "-j DROP"), indexOf(v6Inserts, "--dport 53"); drop < 0 || accept < drop {
		t.Fatalf("v6 accept not above DROP via later -I: %v", v6Inserts)
	}

	const pre = "iptables -C FORWARD -i %i -s 100.64.0.0/24 -j ACCEPT 2>/dev/null || iptables -I FORWARD -i %i -s 100.64.0.0/24 -j ACCEPT"
	const drop = "iptables -C FORWARD -i %i -o %i -j DROP 2>/dev/null || iptables -I FORWARD -i %i -o %i -j DROP"
	const tail = "iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE"
	placed := AppendGrantInserts(pre+"; "+drop+"; "+tail, lines[:1])
	want := pre + "; " + drop + "; " + lines[0] + "; " + tail
	if placed != want {
		t.Fatalf("grant not placed after the DROP:\n%s\nwant\n%s", placed, want)
	}
	if strings.Count(placed, "-j DROP") != strings.Count(drop, "-j DROP") {
		t.Fatalf("DROP rewritten: %s", placed)
	}
}

func forwardInserts(script, bin string) []string {
	var out []string
	for _, part := range strings.Split(script, "; ") {
		inserted := part
		if i := strings.Index(part, "|| "); i >= 0 {
			inserted = strings.TrimSpace(part[i+3:])
		}
		if strings.HasPrefix(inserted, bin+" -I FORWARD") {
			out = append(out, inserted)
		}
	}
	return out
}

func indexOf(lines []string, needle string) int {
	for i, line := range lines {
		if strings.Contains(line, needle) {
			return i
		}
	}
	return -1
}
