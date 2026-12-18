package netcidr

import (
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseIPv4Subnet(t *testing.T) {
	n, err := ParseIPv4Subnet("100.64.0.1/24")
	if err != nil {
		t.Fatal(err)
	}
	if n.String() != "100.64.0.0/24" {
		t.Fatalf("network = %s", n)
	}
	if _, err := ParseIPv4Subnet("fd00::1/64"); err == nil {
		t.Fatal("expected IPv4 error")
	}
	if _, err := ParseIPv4Subnet("10.0.0.1/8"); err == nil {
		t.Fatal("expected prefix error")
	}
}

func TestHostOffsetAndIPv6(t *testing.T) {
	_, v4, _ := net.ParseCIDR("100.64.0.1/24")
	off, err := HostOffset(net.ParseIP("100.64.0.7"), v4)
	if err != nil || off != 7 {
		t.Fatalf("offset = %d, %v", off, err)
	}
	_, v6, _ := net.ParseCIDR("fd00:64:64::1/64")
	got := AddOffset(v6.IP, off)
	if got.String() != "fd00:64:64::7" {
		t.Fatalf("ipv6 = %s", got)
	}
}

func TestDeriveHooksFollowsSubnet(t *testing.T) {
	v4, err := ParseIPv4Subnet("10.42.0.1/24")
	if err != nil {
		t.Fatal(err)
	}
	v6, err := ParseIPv6Subnet("fd00:64:64::1/64")
	if err != nil {
		t.Fatal(err)
	}
	up, down := DeriveHooks(v4, v6, "eth0")
	for _, s := range []string{up, down} {
		if !strings.Contains(s, "10.42.0.0/24") || strings.Contains(s, "10.0.0.0/16") {
			t.Fatalf("hooks must use operator subnet: %s", s)
		}
		if !strings.Contains(s, "fd00:64:64::/64") || !strings.Contains(s, "ip6tables") {
			t.Fatalf("hooks must include IPv6 NAT: %s", s)
		}
		if !strings.Contains(s, "conntrack") {
			t.Fatalf("hooks must restrict return traffic: %s", s)
		}
	}
}

func TestSkipIPv4Host(t *testing.T) {
	if !SkipIPv4Host(net.ParseIP("10.0.1.0")) || !SkipIPv4Host(net.ParseIP("10.0.1.255")) {
		t.Fatal("expected .0 and .255 skipped")
	}
	if SkipIPv4Host(net.ParseIP("10.0.1.2")) {
		t.Fatal("usable host skipped")
	}
}

// ND-18: the FORWARD rules go above any host REJECT, every insert is skipped
// when the rule is already present, and PostDown removes the same rules.
func TestDeriveHooksInsertsAndDeletesSymmetrically(t *testing.T) {
	v4, _ := ParseIPv4Subnet("100.64.0.1/24")
	up, down := DeriveHooks(v4, nil, "ens3")
	if strings.Contains(up, " -A FORWARD") || strings.Contains(up, " -A POSTROUTING") {
		t.Fatalf("PostUp must not append to a built-in chain: %s", up)
	}
	for _, want := range []string{
		"iptables -C FORWARD -i %i -s 100.64.0.0/24 -j ACCEPT 2>/dev/null || iptables -I FORWARD -i %i -s 100.64.0.0/24 -j ACCEPT",
		"iptables -I FORWARD -o %i -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
		"iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE",
	} {
		if !strings.Contains(up, want) {
			t.Fatalf("PostUp lacks %q:\n%s", want, up)
		}
	}
	// The three NAT and FORWARD rules are deleted in reverse order, after
	// the member chain has been removed.
	upRules := strings.Split(up, "; ")[:3]
	allDown := strings.Split(down, "; ")
	downRules := allDown[len(allDown)-3:]
	for i, u := range upRules {
		inserted := u[strings.Index(u, "|| ")+3:]
		deleted := strings.TrimSuffix(downRules[len(downRules)-1-i], " 2>/dev/null || true")
		if strings.Replace(inserted, " -I ", " -D ", 1) != deleted {
			t.Fatalf("rule %d not deleted symmetrically:\n up   %s\n down %s", i, inserted, deleted)
		}
	}
}

func TestNATRulesWithInterfaceForCheck(t *testing.T) {
	v4, _ := ParseIPv4Subnet("100.64.0.1/24")
	rules := NATRules(v4, nil, "%i", "eth1")
	got := rules[0].WithInterface("wg0").Args("-C")
	if strings.Join(got, " ") != "-C FORWARD -i wg0 -s 100.64.0.0/24 -j ACCEPT" {
		t.Fatalf("check args = %v", got)
	}
	if rules[0].Spec[1] != "%i" {
		t.Fatal("WithInterface changed the original rule")
	}
	nat := rules[2].Args("-C")
	if strings.Join(nat, " ") != "-t nat -C POSTROUTING -s 100.64.0.0/24 -o eth1 -j MASQUERADE" {
		t.Fatalf("nat args = %v", nat)
	}
	if len(rules) != 3 {
		t.Fatalf("NATRules = %d rules, want 3", len(rules))
	}
	if got := strings.Join(PeerChainJump(false, "%i").WithInterface("wg0").Args("-C"), " "); got != "-C FORWARD -i wg0 -o wg0 -j EREBRUS-PEERS" {
		t.Fatalf("jump args = %s", got)
	}
}

// The hooks written by the old templates (see git show 2b9d8f3) are
// recognised so the node can replace them with derived rules.
func TestLegacyTemplateHooksRecognised(t *testing.T) {
	legacyUp := []string{
		"iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; iptables -t nat -A POSTROUTING -o eth0 -j MASQUERADE",
		"iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; iptables -t nat -A POSTROUTING -s 10.0.0.0/16 -o eth0 -j MASQUERADE",
		// The installer's $(default_iface) variant, expanded at install time.
		"iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; iptables -t nat -A POSTROUTING -o ens3 -j MASQUERADE",
		`"iptables -A FORWARD -i %i -j ACCEPT;  iptables -A FORWARD -o %i -j ACCEPT; iptables -t nat -A POSTROUTING -o eth0 -j MASQUERADE"`,
	}
	for _, s := range legacyUp {
		if !IsLegacyPostUp(s) {
			t.Errorf("not recognised as legacy PostUp: %s", s)
		}
	}
	if !IsLegacyPostDown("iptables -D FORWARD -i %i -j ACCEPT; iptables -D FORWARD -o %i -j ACCEPT; iptables -t nat -D POSTROUTING -s 10.0.0.0/16 -o eth0 -j MASQUERADE") {
		t.Error("legacy PostDown not recognised")
	}
	for _, s := range []string{
		"iptables -t nat -A POSTROUTING -o eth1 -j MASQUERADE",
		"iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; iptables -t nat -A POSTROUTING -o eth0 -j MASQUERADE; ip route add 10.9.0.0/16 dev eth1",
		"",
	} {
		if IsLegacyPostUp(s) {
			t.Errorf("custom hook taken for legacy: %q", s)
		}
	}
}

func TestMasqueradesSubnet(t *testing.T) {
	v4, _ := ParseIPv4Subnet("100.64.0.1/24")
	for s, want := range map[string]bool{
		"iptables -t nat -A POSTROUTING -o eth1 -j MASQUERADE":                     true,
		"iptables -t nat -A POSTROUTING -s 100.64.0.0/24 -o eth1 -j MASQUERADE":    true,
		"iptables -t nat -A POSTROUTING -s 10.0.0.0/16 -o eth1 -j MASQUERADE":      false,
		"iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT": false,
	} {
		if got := MasqueradesSubnet(s, v4); got != want {
			t.Errorf("MasqueradesSubnet(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestDeriveHooksEndWithClosedMemberChain(t *testing.T) {
	v4, _ := ParseIPv4Subnet("100.64.0.1/24")
	v6, _ := ParseIPv6Subnet("fd00:64:64::1/64")
	up, down := DeriveHooks(v4, v6, "ens3")
	masq4 := "iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE"
	masq6 := "ip6tables -t nat -I POSTROUTING -s fd00:64:64::/64 -o ens3 -j MASQUERADE"
	if !strings.Contains(up, masq4) || !strings.Contains(up, masq6) {
		t.Fatalf("masquerade changed:\n%s", up)
	}
	for _, bin := range []string{"iptables", "ip6tables"} {
		assertChainSetup(t, up, bin)
		for _, want := range []string{
			bin + " -D FORWARD -i %i -o %i -j EREBRUS-PEERS 2>/dev/null || true",
			bin + " -F EREBRUS-PEERS 2>/dev/null || true",
			bin + " -X EREBRUS-PEERS 2>/dev/null || true",
		} {
			if !strings.Contains(down, want) {
				t.Fatalf("PostDown missing %q:\n%s", want, down)
			}
		}
	}
	// IPv4 only: no ip6tables command at all.
	up4, down4 := DeriveHooks(v4, nil, "ens3")
	if strings.Contains(up4, "ip6tables") || strings.Contains(down4, "ip6tables") {
		t.Fatalf("IPv6 commands without an IPv6 subnet:\n%s\n%s", up4, down4)
	}
}

// assertChainSetup checks that, for bin, the chain is created holding only
// a DROP and that the jump is the last FORWARD insert, at position 1, after
// being deleted, so nothing inserted earlier can sit above it.
func assertChainSetup(t *testing.T, up, bin string) {
	t.Helper()
	parts := strings.Split(up, "; ")
	index := func(cmd string) int {
		for i, p := range parts {
			if p == cmd {
				return i
			}
		}
		t.Fatalf("PostUp missing %q:\n%s", cmd, up)
		return -1
	}
	create := index(bin + " -N EREBRUS-PEERS 2>/dev/null || true")
	flush := index(bin + " -F EREBRUS-PEERS")
	drop := index(bin + " -A EREBRUS-PEERS -j DROP")
	del := index(bin + " -D FORWARD -i %i -o %i -j EREBRUS-PEERS 2>/dev/null || true")
	jump := index(bin + " -I FORWARD 1 -i %i -o %i -j EREBRUS-PEERS")
	if !(create < flush && flush < drop && drop < del && del < jump) {
		t.Fatalf("%s chain commands out of order:\n%s", bin, up)
	}
	for i, p := range parts {
		inserted := p
		if k := strings.Index(p, "|| "); k >= 0 {
			inserted = p[k+3:]
		}
		if i > jump && strings.HasPrefix(inserted, bin+" ") && strings.Contains(inserted, " FORWARD ") &&
			(strings.Contains(inserted, " -I ") || strings.Contains(inserted, " -A ")) {
			t.Fatalf("%s rule added to FORWARD after the jump: %s", bin, p)
		}
	}
}

func TestIsolationEnabled(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(time.Minute)
	allow := PeerForwarding{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: fresh}
	if IsolationEnabled(allow, now) {
		t.Fatal("fresh legacy private must not isolate")
	}
	isolated := []PeerForwarding{
		{},
		{Reason: "missing"},
		{Mode: "public", Forwarding: "legacy", Reason: "ok", FreshUntil: fresh},
		{Mode: "closed", Forwarding: "legacy", Reason: "ok", FreshUntil: fresh},
		{Mode: "private", Forwarding: "deny", Reason: "ok", FreshUntil: fresh},
		{Mode: "private", Forwarding: "legacy", Reason: "missing", FreshUntil: fresh},
		{Mode: "private", Forwarding: "legacy", Reason: "stale", FreshUntil: fresh},
		{Mode: "private", Forwarding: "legacy", Reason: "unverified", FreshUntil: fresh},
		{Mode: "private", Forwarding: "legacy", Reason: "ok"},
		{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: now},
		{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: now.Add(-time.Second)},
	}
	for _, p := range isolated {
		if !IsolationEnabled(p, now) {
			t.Fatalf("IsolationEnabled(%+v) = false", p)
		}
	}
}

// An operator hook that inserts its own FORWARD rule must not end up above
// the jump: the chain commands come after the operator's commands.
func TestEnsurePeerChainFollowsOperatorCommands(t *testing.T) {
	const opUp = "iptables -I FORWARD -i %i -j ACCEPT; iptables -t nat -A POSTROUTING -o eth1 -j MASQUERADE;"
	const opDown = "iptables -D FORWARD -i %i -j ACCEPT; iptables -t nat -D POSTROUTING -o eth1 -j MASQUERADE"
	up, down := EnsurePeerChain(opUp, opDown, true)
	del4 := "iptables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"
	del6 := "ip6tables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"
	if !strings.HasPrefix(up, del4+"; "+del6+"; ") || strings.Count(up, "MASQUERADE") != 1 || strings.Contains(up, ";;") {
		t.Fatalf("operator PostUp rewritten: %s", up)
	}
	if strings.Index(up, del4) > strings.Index(up, "iptables -I FORWARD -i %i -j ACCEPT") {
		t.Fatalf("leftover DROP is deleted after the operator rules: %s", up)
	}
	if strings.Index(up, "MASQUERADE") > strings.Index(up, "iptables -N EREBRUS-PEERS") {
		t.Fatalf("operator commands run after the chain: %s", up)
	}
	if !strings.HasSuffix(down, "; "+opDown) {
		t.Fatalf("operator PostDown rewritten: %s", down)
	}
	assertChainSetup(t, up, "iptables")
	assertChainSetup(t, up, "ip6tables")

	// Applying it again, now without IPv6, replaces what was added.
	againUp, againDown := EnsurePeerChain(up, down, false)
	if strings.Contains(againUp, "ip6tables") || strings.Contains(againDown, "ip6tables") {
		t.Fatalf("IPv6 commands kept:\n%s\n%s", againUp, againDown)
	}
	assertChainSetup(t, againUp, "iptables")
	if strings.Count(againUp, "-I FORWARD 1 ") != 1 || strings.Count(againDown, "-X EREBRUS-PEERS") != 1 {
		t.Fatalf("chain commands duplicated:\n%s\n%s", againUp, againDown)
	}
	thirdUp, thirdDown := EnsurePeerChain(againUp, againDown, false)
	if thirdUp != againUp || thirdDown != againDown {
		t.Fatalf("EnsurePeerChain is not stable:\n%s\n%s", thirdUp, thirdDown)
	}
}

func TestOverlaps(t *testing.T) {
	_, oracle, _ := net.ParseCIDR("10.0.0.0/16")
	_, oldTunnel, _ := net.ParseCIDR("10.0.0.0/16")
	_, tunnel, _ := net.ParseCIDR("100.64.0.0/24")
	_, sub, _ := net.ParseCIDR("10.0.5.0/24")
	if !Overlaps(oracle, oldTunnel) || !Overlaps(oracle, sub) || !Overlaps(sub, oracle) {
		t.Fatal("expected overlap")
	}
	if Overlaps(oracle, tunnel) {
		t.Fatal("unexpected overlap")
	}
}
