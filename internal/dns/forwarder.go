package dns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/NetSepio/erebrus/internal/privdns"
	"github.com/miekg/dns"
)

// PrivateNames answers names under erebrus.internal for the tunnel DNS
// servers. The zero value holds no names. Every name in the zone is answered
// here and never sent upstream, whether or not it exists.
type PrivateNames struct {
	mu    sync.RWMutex
	table privdns.Table
}

// Set replaces the records. It is safe to call while a server is running.
func (p *PrivateNames) Set(t privdns.Table) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.table = t
	p.mu.Unlock()
}

// Answer writes the reply to a query for a private name and reports true.
// It writes nothing and reports false for every other name, which the
// caller resolves as before.
//
// A name the requester may resolve gets its address, or an empty NOERROR
// reply when the query type has no record (AAAA for an IPv4 member, HTTPS,
// and so on). A name that does not exist and a name the requester may not
// resolve both get NXDOMAIN.
func (p *PrivateNames) Answer(w dns.ResponseWriter, r *dns.Msg) bool {
	if p == nil || w == nil || r == nil || len(r.Question) == 0 {
		return false
	}
	inZone := false
	for _, q := range r.Question {
		if privdns.InZoneName(q.Name) {
			inZone = true
			break
		}
	}
	if !inZone {
		return false
	}
	// A second question would be forwarded with the private name. Refuse
	// the whole message instead.
	if len(r.Question) != 1 {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true
		m.Rcode = dns.RcodeRefused
		_ = w.WriteMsg(m)
		return true
	}
	q := r.Question[0]
	requester := ""
	if w.RemoteAddr() != nil {
		requester = w.RemoteAddr().String()
	}
	p.mu.RLock()
	table := p.table
	p.mu.RUnlock()
	ip, err := table.Lookup(q.Name, requester)
	if errors.Is(err, privdns.ErrNotFound) {
		return false
	}
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true
	if err != nil {
		m.Rcode = dns.RcodeNameError
	} else {
		appendPrivateAnswer(m, q, ip)
	}
	_ = w.WriteMsg(m)
	return true
}

// ForwarderConfig forwards queries from VPN clients to an upstream resolver.
type ForwarderConfig struct {
	ListenAddr string // e.g. 10.0.0.1:53
	Upstream   string // e.g. adguardhome:53 or erebrus-sentinel:53
	// Private, when set, answers erebrus.internal names before any upstream
	// exchange.
	Private *PrivateNames
}

// Forwarder is a simple DNS proxy for Shield/Sentinel profiles.
type Forwarder struct {
	cfg ForwarderConfig
	srv *dns.Server
	// upstreamExchange, when set, replaces the dial to Upstream. Production
	// leaves it nil. Tests set it to see which queries leave the node.
	upstreamExchange func(m *dns.Msg, address string) (*dns.Msg, time.Duration, error)
}

// NewForwarder constructs a forwarder (call Start to listen).
func NewForwarder(cfg ForwarderConfig) *Forwarder {
	return &Forwarder{cfg: cfg}
}

// Start listens until ctx is cancelled.
func (f *Forwarder) Start(ctx context.Context) error {
	if f.cfg.ListenAddr == "" || strings.TrimSpace(f.cfg.Upstream) == "" {
		return fmt.Errorf("forwarder listen and upstream are required")
	}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", f.handle)
	f.srv = &dns.Server{Addr: f.cfg.ListenAddr, Net: "udp", Handler: mux}
	go func() {
		<-ctx.Done()
		_ = f.srv.Shutdown()
	}()
	return f.srv.ListenAndServe()
}

func (f *Forwarder) handle(w dns.ResponseWriter, r *dns.Msg) {
	if f.cfg.Private.Answer(w, r) {
		return
	}
	up := f.cfg.Upstream
	if !strings.Contains(up, ":") {
		up = net.JoinHostPort(up, "53")
	}
	msg, _, err := f.exchangeQuery(r, up)
	if err != nil {
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeServerFailure)
		_ = w.WriteMsg(m)
		return
	}
	_ = w.WriteMsg(msg)
}

func (f *Forwarder) exchangeQuery(m *dns.Msg, addr string) (*dns.Msg, time.Duration, error) {
	if f != nil && f.upstreamExchange != nil {
		return f.upstreamExchange(m, addr)
	}
	c := &dns.Client{Timeout: 5 * time.Second}
	return c.Exchange(m, addr)
}

func appendPrivateAnswer(m *dns.Msg, q dns.Question, ip net.IP) {
	if q.Qclass != dns.ClassINET && q.Qclass != dns.ClassANY {
		return
	}
	if ip4 := ip.To4(); ip4 != nil {
		if q.Qtype == dns.TypeA || q.Qtype == dns.TypeANY {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   ip4,
			})
		}
		return
	}
	if q.Qtype == dns.TypeAAAA || q.Qtype == dns.TypeANY {
		m.Answer = append(m.Answer, &dns.AAAA{
			Hdr:  dns.RR_Header{Name: q.Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 60},
			AAAA: ip,
		})
	}
}
