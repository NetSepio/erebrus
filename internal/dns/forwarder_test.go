package dns

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/privdns"
	mdns "github.com/miekg/dns"
)

func labLookup() func(string, string) (string, error) {
	s := privdns.Snapshot{
		DNSSuffix: "lab.erebrus.internal",
		Members: []privdns.Member{{
			DNSLabel:      "laptop",
			TunnelAddress: "100.96.4.2/32",
		}},
		Services: []privdns.Service{{
			DNSLabel: "ollama",
			Endpoint: "100.96.4.5",
		}},
	}
	return s.Lookup
}

func TestClassifyPrivateLeavesPublicNamesUpstream(t *testing.T) {
	lookup := labLookup()
	addr, forward := classifyPrivate(nil, "example.com.", "100.96.4.2/32")
	if !forward || addr != "" {
		t.Fatalf("nil lookup = %q forward=%v", addr, forward)
	}
	addr, forward = classifyPrivate(lookup, "example.com.", "100.96.4.2/32")
	if !forward || addr != "" {
		t.Fatalf("public name = %q forward=%v", addr, forward)
	}
	addr, forward = classifyPrivate(lookup, "ollama.lab.erebrus.internal.", "100.96.4.2:5353")
	if forward || addr != "100.96.4.5" {
		t.Fatalf("hit = %q forward=%v", addr, forward)
	}
	addr, forward = classifyPrivate(lookup, "ollama.lab.erebrus.internal.", "100.96.4.9/32")
	if forward || addr != "" {
		t.Fatalf("non-member = %q forward=%v", addr, forward)
	}
	addr, forward = classifyPrivate(lookup, "printer.local.", "100.96.4.2/32")
	if forward || addr != "" {
		t.Fatalf(".local = %q forward=%v", addr, forward)
	}

	loop := privdns.Snapshot{
		DNSSuffix: "lab.erebrus.internal",
		Members:   []privdns.Member{{DNSLabel: "laptop", TunnelAddress: "100.96.4.2/32"}},
		Services:  []privdns.Service{{DNSLabel: "ollama", Endpoint: "127.0.0.1"}},
	}
	addr, forward = classifyPrivate(loop.Lookup, "ollama.lab.erebrus.internal.", "100.96.4.2/32")
	if forward || addr == "127.0.0.1" || addr == "::1" || addr != "" {
		t.Fatalf("loopback = %q forward=%v", addr, forward)
	}
}

type captureDNS struct {
	msg    *mdns.Msg
	remote net.Addr
}

func (c *captureDNS) LocalAddr() net.Addr  { return c.remote }
func (c *captureDNS) RemoteAddr() net.Addr { return c.remote }
func (c *captureDNS) WriteMsg(m *mdns.Msg) error {
	c.msg = m
	return nil
}
func (c *captureDNS) Write(b []byte) (int, error) { return len(b), nil }
func (c *captureDNS) Close() error                { return nil }
func (c *captureDNS) TsigStatus() error           { return nil }
func (c *captureDNS) TsigTimersOnly(bool)         {}
func (c *captureDNS) Hijack()                     {}

func TestAnswerPrivateDoesNotExchangePublicNames(t *testing.T) {
	f := &Forwarder{cfg: ForwarderConfig{Private: labLookup()}}
	w := &captureDNS{remote: &net.UDPAddr{IP: net.ParseIP("100.96.4.2"), Port: 5353}}
	pub := new(mdns.Msg)
	pub.SetQuestion("example.com.", mdns.TypeA)
	if f.answerPrivate(w, pub) {
		t.Fatal("public name was answered locally")
	}

	q := new(mdns.Msg)
	q.SetQuestion("ollama.lab.erebrus.internal.", mdns.TypeA)
	if !f.answerPrivate(w, q) || w.msg == nil || len(w.msg.Answer) != 1 {
		t.Fatalf("hit was not answered: %+v", w.msg)
	}
	a, ok := w.msg.Answer[0].(*mdns.A)
	if !ok || !a.A.Equal(net.ParseIP("100.96.4.5")) {
		t.Fatalf("answer = %#v", w.msg.Answer[0])
	}

	unset := &Forwarder{}
	if unset.answerPrivate(w, q) {
		t.Fatal("nil projection answered a query")
	}

	loop := privdns.Snapshot{
		DNSSuffix: "lab.erebrus.internal",
		Members:   []privdns.Member{{DNSLabel: "laptop", TunnelAddress: "100.96.4.2/32"}},
		Services:  []privdns.Service{{DNSLabel: "ollama", Endpoint: "::1"}},
	}
	f.cfg.Private = loop.Lookup
	w.msg = nil
	if !f.answerPrivate(w, q) || w.msg == nil {
		t.Fatal("loopback query was left to the upstream exchange")
	}
	raw := w.msg.String()
	if strings.Contains(raw, "127.0.0.1") || strings.Contains(raw, "::1") {
		t.Fatalf("loopback answer leaked: %s", raw)
	}
}

const storedNames = `{
	"network_id": "net-1",
	"version": 4,
	"dns_suffix": "lab.erebrus.internal",
	"grants": [{"src": "100.96.4.2/32", "dst": "100.96.4.5/32", "protocol": "tcp", "port": 11434}],
	"members": [{"dns_label": "laptop", "tunnel_address": "100.96.4.2/32"}],
	"services": [{"dns_label": "ollama", "endpoint": "100.96.4.5:11434"}]
}`

func TestPrivateFromSnapshotNilWithoutStore(t *testing.T) {
	if PrivateFromSnapshot("") != nil || PrivateFromSnapshot("  \n") != nil || PrivateFromSnapshot("{") != nil {
		t.Fatal("missing or unreadable snapshot set a private hook")
	}
	f := NewForwarder(ForwarderConfig{Upstream: "203.0.113.1:53"})
	if f.cfg.Private != nil {
		t.Fatal("forwarder constructed with a private hook")
	}
	called := false
	f.upstreamExchange = func(m *mdns.Msg, address string) (*mdns.Msg, time.Duration, error) {
		called = true
		if address != "203.0.113.1:53" || len(m.Question) != 1 || m.Question[0].Name != "example.com." {
			t.Fatalf("upstream %s for %v", address, m.Question)
		}
		resp := new(mdns.Msg)
		resp.SetReply(m)
		resp.Answer = append(resp.Answer, &mdns.A{
			Hdr: mdns.RR_Header{Name: m.Question[0].Name, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: 30},
			A:   net.ParseIP("203.0.113.5").To4(),
		})
		return resp, 0, nil
	}
	w := &captureDNS{remote: &net.UDPAddr{IP: net.ParseIP("100.96.4.2"), Port: 5353}}
	q := new(mdns.Msg)
	q.SetQuestion("example.com.", mdns.TypeA)
	f.handle(w, q)
	if !called || w.msg == nil || len(w.msg.Answer) != 1 {
		t.Fatalf("public query did not use upstream: called=%v msg=%v", called, w.msg)
	}
	a, ok := w.msg.Answer[0].(*mdns.A)
	if !ok || !a.A.Equal(net.ParseIP("203.0.113.5")) {
		t.Fatalf("public answer = %#v", w.msg.Answer)
	}
}

func TestForwarderAnswersStoredSnapshotWithoutUpstream(t *testing.T) {
	hook := PrivateFromSnapshot(storedNames)
	if hook == nil {
		t.Fatal("stored snapshot left the hook nil")
	}
	f := NewForwarder(ForwarderConfig{Upstream: "203.0.113.1:53", Private: hook})
	f.upstreamExchange = func(m *mdns.Msg, address string) (*mdns.Msg, time.Duration, error) {
		name := ""
		if len(m.Question) == 1 {
			name = m.Question[0].Name
		}
		t.Fatalf("upstream %s called for %q", address, name)
		return nil, 0, nil
	}
	ask := func(name, ip string) *captureDNS {
		t.Helper()
		w := &captureDNS{remote: &net.UDPAddr{IP: net.ParseIP(ip), Port: 5353}}
		q := new(mdns.Msg)
		q.SetQuestion(name, mdns.TypeA)
		f.handle(w, q)
		return w
	}
	hit := ask("ollama.lab.erebrus.internal.", "100.96.4.2")
	if hit.msg == nil || len(hit.msg.Answer) != 1 {
		t.Fatalf("hit was not answered: %+v", hit.msg)
	}
	a, ok := hit.msg.Answer[0].(*mdns.A)
	if !ok || !a.A.Equal(net.ParseIP("100.96.4.5")) {
		t.Fatalf("hit answer = %#v", hit.msg.Answer)
	}
	for _, tc := range []struct{ name, ip string }{
		{"ollama.lab.erebrus.internal.", "100.96.4.9"},
		{"printer.local.", "100.96.4.2"},
	} {
		got := ask(tc.name, tc.ip)
		if got.msg == nil {
			t.Fatalf("%s from %s produced no local answer", tc.name, tc.ip)
		}
		raw := got.msg.String()
		if strings.Contains(raw, "100.96.4.5") || len(got.msg.Answer) != 0 {
			t.Fatalf("%s from %s was answered or sent upstream: %s", tc.name, tc.ip, raw)
		}
	}
}
