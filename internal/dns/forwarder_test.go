package dns

import (
	"net"
	"strings"
	"testing"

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
