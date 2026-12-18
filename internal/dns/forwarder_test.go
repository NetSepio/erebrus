package dns

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/privdns"
	mdns "github.com/miekg/dns"
)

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

const (
	laptop   = "100.96.4.2"
	stranger = "100.96.4.9"
	ollama   = "100.96.4.5"
)

func labNames() *PrivateNames {
	t := privdns.Table{}
	t.Add("ollama.lab.erebrus.internal", net.ParseIP(ollama), []net.IP{net.ParseIP(ollama), net.ParseIP(laptop)})
	p := &PrivateNames{}
	p.Set(t)
	return p
}

func ask(p *PrivateNames, from, name string, qtype uint16) (*mdns.Msg, bool) {
	w := &captureDNS{remote: &net.UDPAddr{IP: net.ParseIP(from), Port: 5353}}
	q := new(mdns.Msg)
	q.SetQuestion(name, qtype)
	handled := p.Answer(w, q)
	return w.msg, handled
}

func TestPrivateNamesAnswerGrantedMember(t *testing.T) {
	msg, handled := ask(labNames(), laptop, "ollama.lab.erebrus.internal.", mdns.TypeA)
	if !handled || msg == nil || msg.Rcode != mdns.RcodeSuccess || len(msg.Answer) != 1 {
		t.Fatalf("reply = %+v, handled = %v", msg, handled)
	}
	a, ok := msg.Answer[0].(*mdns.A)
	if !ok || !a.A.Equal(net.ParseIP(ollama)) {
		t.Fatalf("answer = %#v", msg.Answer[0])
	}
}

// AAAA and HTTPS for a name that has only an IPv4 address must be an empty
// NOERROR reply. SERVFAIL here makes clients retry and stall.
func TestPrivateNamesOtherTypesAreNoData(t *testing.T) {
	for _, qtype := range []uint16{mdns.TypeAAAA, mdns.TypeHTTPS, mdns.TypeTXT} {
		msg, handled := ask(labNames(), laptop, "ollama.lab.erebrus.internal.", qtype)
		if !handled || msg == nil || msg.Rcode != mdns.RcodeSuccess || len(msg.Answer) != 0 {
			t.Errorf("type %d: reply = %+v, handled = %v", qtype, msg, handled)
		}
	}
}

// A member without a grant and a name that does not exist get the same
// reply, and neither query is handed to the upstream.
func TestPrivateNamesHideAndNeverForwardTheZone(t *testing.T) {
	cases := []struct{ from, name string }{
		{stranger, "ollama.lab.erebrus.internal."},
		{laptop, "missing.lab.erebrus.internal."},
		{laptop, "ollama.other.erebrus.internal."},
		{laptop, "erebrus.internal."},
	}
	for _, c := range cases {
		msg, handled := ask(labNames(), c.from, c.name, mdns.TypeA)
		if !handled || msg == nil || msg.Rcode != mdns.RcodeNameError || len(msg.Answer) != 0 {
			t.Errorf("%s from %s: reply = %+v, handled = %v", c.name, c.from, msg, handled)
		}
	}
	// With no networks at all the zone is still answered here.
	if msg, handled := ask(&PrivateNames{}, laptop, "ollama.lab.erebrus.internal.", mdns.TypeA); !handled || msg.Rcode != mdns.RcodeNameError {
		t.Fatalf("empty table: reply = %+v, handled = %v", msg, handled)
	}
}

func TestPrivateNamesRefuseAMixedQuery(t *testing.T) {
	w := &captureDNS{remote: &net.UDPAddr{IP: net.ParseIP(laptop), Port: 5353}}
	q := new(mdns.Msg)
	q.SetQuestion("ollama.lab.erebrus.internal.", mdns.TypeA)
	q.Question = append(q.Question, mdns.Question{Name: "example.com.", Qtype: mdns.TypeA, Qclass: mdns.ClassINET})
	if !labNames().Answer(w, q) || w.msg == nil || w.msg.Rcode != mdns.RcodeRefused {
		t.Fatalf("mixed query reply = %+v", w.msg)
	}
}

func TestPrivateNamesAnswerMalformedZoneNames(t *testing.T) {
	msg, handled := ask(labNames(), laptop, "vpn..lab.erebrus.internal.", mdns.TypeA)
	if !handled || msg == nil || msg.Rcode != mdns.RcodeNameError {
		t.Fatalf("malformed zone name reply = %+v, handled = %v", msg, handled)
	}
}

func TestPrivateNamesLeavePublicNamesToTheUpstream(t *testing.T) {
	for _, name := range []string{"example.com.", "www.localbitcoins.com.", "printer.local.", "erebrus.internal.example.com."} {
		if msg, handled := ask(labNames(), laptop, name, mdns.TypeA); handled || msg != nil {
			t.Errorf("%s was answered locally: %+v", name, msg)
		}
	}
	var none *PrivateNames
	if _, handled := ask(none, laptop, "example.com.", mdns.TypeA); handled {
		t.Fatal("nil PrivateNames answered a query")
	}
}

func TestForwarderOnlyExchangesPublicNames(t *testing.T) {
	var sent []string
	f := NewForwarder(ForwarderConfig{ListenAddr: "127.0.0.1:0", Upstream: "192.0.2.53", Private: labNames()})
	f.upstreamExchange = func(m *mdns.Msg, addr string) (*mdns.Msg, time.Duration, error) {
		sent = append(sent, m.Question[0].Name+"@"+addr)
		return nil, 0, errors.New("no upstream in tests")
	}
	for _, name := range []string{"ollama.lab.erebrus.internal.", "missing.lab.erebrus.internal.", "vpn..lab.erebrus.internal.", "www.localbitcoins.com."} {
		w := &captureDNS{remote: &net.UDPAddr{IP: net.ParseIP(laptop), Port: 5353}}
		q := new(mdns.Msg)
		q.SetQuestion(name, mdns.TypeA)
		f.handle(w, q)
		if w.msg == nil {
			t.Fatalf("%s got no reply", name)
		}
	}
	if len(sent) != 1 || sent[0] != "www.localbitcoins.com.@192.0.2.53:53" {
		t.Fatalf("upstream exchanges = %v", sent)
	}
}
