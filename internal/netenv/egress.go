package netenv

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netcidr"
)

// Egress check timing: every 5 minutes, and every minute while failing so a
// fixed node is listed again quickly.
const (
	EgressInterval      = 5 * time.Minute
	EgressRetryInterval = time.Minute
	egressDialTimeout   = 5 * time.Second
)

// defaultEgressTargets are public addresses the self-check dials. Any one
// answering is enough. EGRESS_CHECK_TARGETS (host:port, comma-separated)
// replaces them.
var defaultEgressTargets = []string{"1.1.1.1:443", "9.9.9.9:443", "8.8.8.8:443"}

// EgressResult is the outcome of one egress self-check.
type EgressResult struct {
	OK        bool      `json:"ok"`
	Detail    string    `json:"detail"`
	CheckedAt time.Time `json:"checked_at"`
}

// Checker verifies that client traffic can leave the node: IP forwarding is
// on, the node's FORWARD and MASQUERADE rules are in place, and a connection
// from the node's own tunnel address reaches the internet. The node's packets
// with a tunnel source address take the same NAT rule as client traffic.
type Checker struct {
	cfg     *config.Config
	sys     System
	up      func() bool
	targets []string

	checkMu sync.Mutex
	mu      sync.RWMutex
	last    EgressResult
	checked bool
	kick    chan struct{}
}

// NewChecker builds the egress self-check. up reports whether the WireGuard
// interface is up; the check fails without it.
func NewChecker(cfg *config.Config, sys System, up func() bool) *Checker {
	return &Checker{cfg: cfg, sys: sys, up: up, targets: egressTargets(cfg), kick: make(chan struct{}, 1)}
}

func egressTargets(cfg *config.Config) []string {
	if raw := strings.TrimSpace(os.Getenv("EGRESS_CHECK_TARGETS")); raw != "" {
		var out []string
		for _, t := range strings.Split(raw, ",") {
			if t = strings.TrimSpace(t); t != "" {
				out = append(out, t)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	out := append([]string{}, defaultEgressTargets...)
	// The gateway host is a last resort: the node already reaches it.
	if u, err := url.Parse(cfg.GatewayURL); err == nil && u.Hostname() != "" && cfg.GatewayEnabled() {
		port := u.Port()
		if port == "" {
			port = "443"
			if u.Scheme == "http" {
				port = "80"
			}
		}
		out = append(out, net.JoinHostPort(u.Hostname(), port))
	}
	return out
}

// SetTargets replaces the dial targets (tests).
func (c *Checker) SetTargets(targets []string) { c.targets = targets }

// Last returns the most recent result and whether a check has run.
func (c *Checker) Last() (EgressResult, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last, c.checked
}

// Kick asks Run to check now, for example right after WireGuard comes up.
func (c *Checker) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Run checks every EgressInterval (EgressRetryInterval while failing) and on
// each Kick until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	for {
		wait := EgressInterval
		if last, ok := c.Last(); ok && !last.OK {
			wait = EgressRetryInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.kick:
			timer.Stop()
		case <-timer.C:
		}
		c.Check(ctx)
	}
}

// Check runs the self-check once, records it and logs a change of state.
func (c *Checker) Check(ctx context.Context) EgressResult {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	res := c.evaluate(ctx)
	res.CheckedAt = time.Now().UTC()

	c.mu.Lock()
	prev, hadPrev := c.last, c.checked
	c.last, c.checked = res, true
	c.mu.Unlock()

	switch {
	case !res.OK && (!hadPrev || prev.OK || prev.Detail != res.Detail):
		slog.Warn("egress self-check failed: client traffic cannot leave this node; the gateway hides the node until it passes",
			"detail", res.Detail,
			"hint", "check net.ipv4.ip_forward, that WG_NAT_IFACE is the default-route interface, and that no host FORWARD rule rejects tunnel traffic")
	case res.OK && hadPrev && !prev.OK:
		slog.Info("egress self-check passes again", "detail", res.Detail)
	case res.OK && !hadPrev:
		slog.Info("egress self-check passed", "detail", res.Detail)
	}
	return res
}

func (c *Checker) evaluate(ctx context.Context) EgressResult {
	if c.up != nil && !c.up() {
		return EgressResult{Detail: "WireGuard interface is not up"}
	}
	fwd, err := c.sys.IPForward()
	if err != nil {
		return EgressResult{Detail: "cannot read net.ipv4.ip_forward: " + err.Error()}
	}
	if !fwd {
		return EgressResult{Detail: "net.ipv4.ip_forward is 0"}
	}
	v4, err := netcidr.ParseIPv4Subnet(c.cfg.WGIPv4Subnet)
	if err != nil {
		return EgressResult{Detail: err.Error()}
	}
	rulesDetail := "custom WG_POST_UP (rules not checked)"
	if c.cfg.WGHooksDerived() {
		var v6 *net.IPNet
		if c.cfg.WGIPv6Subnet != "" {
			v6, _ = netcidr.ParseIPv6Subnet(c.cfg.WGIPv6Subnet)
		}
		for _, r := range netcidr.NATRules(v4, v6, c.cfg.WGInterface, c.cfg.WGNATIface) {
			// A fresh legacy decision re-derives PostUp without the same-tunnel
			// DROP. Do not require a rule the script no longer installs.
			if !ruleInDerivedHooks(c.cfg.WGPostUp, c.cfg.WGInterface, r) {
				continue
			}
			ok, err := c.sys.RuleExists(r)
			if err != nil {
				return EgressResult{Detail: "cannot check firewall rules: " + err.Error()}
			}
			if !ok {
				return EgressResult{Detail: "missing rule: " + r.Binary() + " " + strings.Join(r.Args("-A"), " ")}
			}
		}
		rulesDetail = "NAT via " + c.cfg.WGNATIface
	}
	src, _, err := net.ParseCIDR(c.cfg.WGIPv4Subnet)
	if err != nil {
		return EgressResult{Detail: err.Error()}
	}
	var errs []string
	for _, target := range c.targets {
		dctx, cancel := context.WithTimeout(ctx, egressDialTimeout)
		err := c.sys.DialFrom(dctx, src, target)
		cancel()
		if err == nil {
			return EgressResult{OK: true, Detail: fmt.Sprintf("ip_forward on, %s, %s reaches %s", rulesDetail, src, target)}
		}
		errs = append(errs, target+": "+err.Error())
		if ctx.Err() != nil {
			break
		}
	}
	return EgressResult{Detail: fmt.Sprintf("no connection from the tunnel address %s reaches the internet (%s)", src, strings.Join(errs, "; "))}
}

// ruleInDerivedHooks reports whether the derived PostUp still installs r.
// %i in the script is the WireGuard interface name.
func ruleInDerivedHooks(postUp, wgIface string, r netcidr.Rule) bool {
	script := postUp
	if wgIface != "" {
		script = strings.ReplaceAll(script, "%i", wgIface)
	}
	return strings.Contains(script, strings.Join(r.Args("-I"), " "))
}
