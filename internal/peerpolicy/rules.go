// Package peerpolicy decides which tunnel members may reach each other and
// keeps netcidr.PeerChain in step with that decision. Its inputs are the
// gateway's same-tunnel statement (hello_ack and sync_access_mode) and the
// private networks bound to this node (sync_network). With neither, the
// chain holds a single DROP.
package peerpolicy

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/networkpolicy"
)

// ChainRules returns the rules of netcidr.PeerChain for one address family,
// in order, without the "-A chain" prefix.
//
// Open (a fresh legacy statement on a private node) is a single RETURN, so
// member traffic falls through to the node's ordinary forwarding rules.
// Otherwise each flow gets an ACCEPT for its own direction and an ACCEPT
// for replies that conntrack has matched to it, and the chain ends in DROP.
// Replies are matched per flow rather than by one ESTABLISHED rule, so
// removing a grant cuts its open connections too.
func ChainRules(open bool, flows []networkpolicy.Flow, ipv6 bool) []string {
	if open {
		return []string{"-j RETURN"}
	}
	bits := "/32"
	if ipv6 {
		bits = "/128"
	}
	var rules []string
	seen := map[string]struct{}{}
	add := func(rule string) {
		if _, dup := seen[rule]; !dup {
			seen[rule] = struct{}{}
			rules = append(rules, rule)
		}
	}
	for _, f := range flows {
		if f.IPv6() != ipv6 {
			continue
		}
		src, dst := f.Src.String()+bits, f.Dst.String()+bits
		switch {
		case f.Protocol == "":
			add(fmt.Sprintf("-s %s -d %s -j ACCEPT", src, dst))
			add(fmt.Sprintf("-s %s -d %s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT", dst, src))
		default:
			add(fmt.Sprintf("-s %s -d %s -p %s --dport %d -j ACCEPT", src, dst, f.Protocol, f.Port))
			add(fmt.Sprintf("-s %s -d %s -p %s --sport %d -m conntrack --ctstate ESTABLISHED -j ACCEPT", dst, src, f.Protocol, f.Port))
		}
	}
	return append(rules, "-j DROP")
}

// Firewall replaces the contents of netcidr.PeerChain.
type Firewall interface {
	// ReplaceChain swaps the chain's rules for one address family in a
	// single step. On an error the chain keeps its previous rules.
	ReplaceChain(ctx context.Context, ipv6 bool, rules []string) error
}

// HostFirewall runs iptables-restore and ip6tables-restore.
type HostFirewall struct{}

// RestoreInput is the iptables-restore document for rules. With --noflush,
// naming the chain empties it and the rules that follow refill it in the
// same commit; no other chain is touched.
func RestoreInput(rules []string) string {
	var b strings.Builder
	b.WriteString("*filter\n:" + netcidr.PeerChain + " - [0:0]\n")
	for _, r := range rules {
		b.WriteString("-A " + netcidr.PeerChain + " " + r + "\n")
	}
	b.WriteString("COMMIT\n")
	return b.String()
}

// ReplaceChain retries a few times, because another iptables command can
// hold the xtables lock for a moment.
func (HostFirewall) ReplaceChain(ctx context.Context, ipv6 bool, rules []string) error {
	bin := "iptables-restore"
	if ipv6 {
		bin = "ip6tables-restore"
	}
	input := RestoreInput(rules)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(cctx, bin, "--noflush")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		cancel()
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("%s: %v: %s", bin, err, strings.TrimSpace(string(out)))
	}
	return lastErr
}
