package dns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/privdns"
	"github.com/miekg/dns"
)

// ForwarderConfig forwards queries from VPN clients to an upstream resolver.
type ForwarderConfig struct {
	ListenAddr string // e.g. 10.0.0.1:53
	Upstream   string // e.g. adguardhome:53 or erebrus-sentinel:53
	// Private, when set, is asked for one exact name before any upstream
	// exchange. Nil leaves every query on the upstream path. The function
	// must not forward. ErrNotFound, including a public name, still uses
	// Upstream. Any other error is answered here and is not exchanged.
	Private func(name, requesterCIDR string) (string, error)
}

// Forwarder is a simple DNS proxy for Shield/Sentinel profiles.
type Forwarder struct {
	cfg ForwarderConfig
	srv *dns.Server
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
	if f.cfg.Private != nil && f.answerPrivate(w, r) {
		return
	}
	up := f.cfg.Upstream
	if !strings.Contains(up, ":") {
		up = net.JoinHostPort(up, "53")
	}
	c := &dns.Client{Timeout: 5 * time.Second}
	msg, _, err := c.Exchange(r, up)
	if err != nil {
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeServerFailure)
		_ = w.WriteMsg(m)
		return
	}
	_ = w.WriteMsg(msg)
}

// classifyPrivate is the forwarder's private-name decision. A nil lookup
// forwards, which is the production path. Not-found also forwards, so a
// public name stays on the upstream exchange. A hit, a .local name, a
// non-member, and a loopback endpoint do not forward, and a loopback
// address is not returned.
func classifyPrivate(lookup func(name, requesterCIDR string) (string, error), name, requesterCIDR string) (addr string, forward bool) {
	if lookup == nil {
		return "", true
	}
	addr, err := lookup(name, requesterCIDR)
	if errors.Is(err, privdns.ErrNotFound) {
		return "", true
	}
	if err != nil || isLoopbackAnswer(addr) {
		return "", false
	}
	return addr, false
}

func isLoopbackAnswer(addr string) bool {
	ip := net.ParseIP(strings.TrimSpace(addr))
	if ip == nil {
		return addr == "127.0.0.1" || addr == "::1"
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	s := ip.String()
	return ip.IsLoopback() || s == "127.0.0.1" || s == "::1"
}

func (f *Forwarder) answerPrivate(w dns.ResponseWriter, r *dns.Msg) bool {
	if f == nil || f.cfg.Private == nil || r == nil || len(r.Question) != 1 || w == nil {
		return false
	}
	q := r.Question[0]
	requester := ""
	if w.RemoteAddr() != nil {
		requester = w.RemoteAddr().String()
	}
	addr, forward := classifyPrivate(f.cfg.Private, q.Name, requester)
	if forward {
		return false
	}
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true
	if ip := net.ParseIP(addr); ip != nil && !isLoopbackAnswer(addr) {
		appendPrivateAnswer(m, q, ip)
	}
	if len(m.Answer) == 0 {
		m.Rcode = dns.RcodeServerFailure
	}
	_ = w.WriteMsg(m)
	return true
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
