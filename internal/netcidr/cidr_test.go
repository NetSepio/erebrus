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
	if strings.Contains(up, " -A ") {
		t.Fatalf("PostUp must not append rules: %s", up)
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
	upRules := strings.Split(up, "; ")
	downRules := strings.Split(down, "; ")
	if len(upRules) != len(downRules) {
		t.Fatalf("PostUp has %d rules, PostDown %d", len(upRules), len(downRules))
	}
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
	if got := strings.Join(rules[3].WithInterface("wg0").Args("-C"), " "); got != "-C FORWARD -i wg0 -o wg0 -j DROP" {
		t.Fatalf("drop args = %s", got)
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

func TestSameTunnelDropInsertedLast(t *testing.T) {
	v4, _ := ParseIPv4Subnet("100.64.0.1/24")
	v6, _ := ParseIPv6Subnet("fd00:64:64::1/64")
	up, down := DeriveHooks(v4, v6, "ens3")
	masq4 := "iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE"
	masq6 := "ip6tables -t nat -I POSTROUTING -s fd00:64:64::/64 -o ens3 -j MASQUERADE"
	if !strings.Contains(up, masq4) || !strings.Contains(up, masq6) {
		t.Fatalf("masquerade changed:\n%s", up)
	}
	if !lastForwardInsertIsDrop(up, "iptables") || !lastForwardInsertIsDrop(up, "ip6tables") {
		t.Fatalf("DROP is not inserted after the accepts:\n%s", up)
	}
	for _, bin := range []string{"iptables", "ip6tables"} {
		del := bin + " -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true"
		if !strings.Contains(down, del) {
			t.Fatalf("PostDown missing %s:\n%s", del, down)
		}
	}
	if len(NATRules(v4, nil, "%i", "ens3")) != 4 || len(NATRules(v4, v6, "%i", "ens3")) != 8 {
		t.Fatal("DROP was not appended after each family's accepts and masquerade")
	}
}

func TestIsolationEnabled(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(time.Minute)
	allow := PeerForwarding{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: fresh}
	if IsolationEnabled(allow, now) {
		t.Fatal("fresh legacy private must not isolate")
	}
	v4, _ := ParseIPv4Subnet("100.64.0.1/24")
	v6, _ := ParseIPv6Subnet("fd00:64:64::1/64")
	isolated := []PeerForwarding{
		{},
		{Reason: "missing"},
		{Mode: "", Forwarding: "", Reason: ""},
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
		up, down := DeriveHooksWith(v4, v6, "ens3", p, now)
		if !strings.Contains(up, "iptables -I FORWARD -i %i -o %i -j DROP") || !strings.Contains(up, "ip6tables -I FORWARD -i %i -o %i -j DROP") {
			t.Fatalf("public/empty/missing forwarding opened:\n%+v\n%s", p, up)
		}
		if !strings.Contains(down, "-D FORWARD -i %i -o %i -j DROP") {
			t.Fatalf("PostDown lost DROP for %+v:\n%s", p, down)
		}
		if !strings.Contains(up, "iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE") {
			t.Fatalf("masquerade changed for %+v:\n%s", p, up)
		}
	}
	up, down := DeriveHooksWith(v4, v6, "ens3", allow, now)
	if strings.Contains(up, "-j DROP") || strings.Contains(down, "-j DROP") {
		t.Fatalf("legacy allow kept DROP:\n%s\n%s", up, down)
	}
	if !strings.Contains(up, "iptables -t nat -I POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE") ||
		!strings.Contains(up, "ip6tables -t nat -I POSTROUTING -s fd00:64:64::/64 -o ens3 -j MASQUERADE") {
		t.Fatalf("masquerade changed when isolation is off:\n%s", up)
	}
}

func TestEnsureSameTunnelDropKeepsOperatorCommands(t *testing.T) {
	const opUp = "iptables -t nat -A POSTROUTING -o eth1 -j MASQUERADE"
	const opDown = "iptables -t nat -D POSTROUTING -o eth1 -j MASQUERADE"
	up, down := EnsureSameTunnelDrop(opUp, opDown, true)
	if !strings.HasSuffix(up, opUp) || strings.Count(up, "MASQUERADE") != 1 {
		t.Fatalf("operator MASQUERADE rewritten: %s", up)
	}
	if !strings.HasSuffix(down, opDown) {
		t.Fatalf("operator PostDown rewritten: %s", down)
	}
	if !strings.Contains(up, "iptables -I FORWARD -i %i -o %i -j DROP") || !strings.Contains(up, "ip6tables -I FORWARD -i %i -o %i -j DROP") {
		t.Fatalf("DROP missing: %s", up)
	}
	againUp, againDown := EnsureSameTunnelDrop(up, down, false)
	wantUp := "iptables -C FORWARD -i %i -o %i -j DROP 2>/dev/null || iptables -I FORWARD -i %i -o %i -j DROP; " + opUp
	wantDown := "iptables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true; " + opDown
	if againUp != wantUp || againDown != wantDown {
		t.Fatalf("re-ensure:\n up   %s\n down %s", againUp, againDown)
	}
}

func lastForwardInsertIsDrop(script, bin string) bool {
	var inserts []string
	for _, part := range strings.Split(script, "; ") {
		inserted := part
		if i := strings.Index(part, "|| "); i >= 0 {
			inserted = part[i+3:]
		}
		if strings.HasPrefix(inserted, bin+" -I FORWARD") {
			inserts = append(inserts, inserted)
		}
	}
	return len(inserts) > 0 && strings.Contains(inserts[len(inserts)-1], "-i %i -o %i -j DROP")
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
