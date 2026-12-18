package peerpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
	"github.com/NetSepio/erebrus/internal/privdns"
)

type memSettings map[string]string

func (m memSettings) GetSetting(_ context.Context, key string) (string, error) { return m[key], nil }
func (m memSettings) SetSetting(_ context.Context, key, value string) error {
	m[key] = value
	return nil
}

// fakeFirewall keeps the chain per family, like the kernel would.
type fakeFirewall struct {
	chain  map[bool][]string
	writes int
	fail   error
	failV6 bool
}

func (f *fakeFirewall) ReplaceChain(_ context.Context, ipv6 bool, rules []string) error {
	if f.fail != nil || (ipv6 && f.failV6) {
		if f.fail != nil {
			return f.fail
		}
		return errors.New("ip6tables-restore failed")
	}
	if f.chain == nil {
		f.chain = map[bool][]string{}
	}
	f.chain[ipv6] = append([]string(nil), rules...)
	f.writes++
	return nil
}

func (f *fakeFirewall) v4() string { return strings.Join(f.chain[false], "\n") }

type harness struct {
	m   *Manager
	fw  *fakeFirewall
	st  memSettings
	now time.Time
	up  bool
}

func newHarness(t *testing.T, st memSettings, v6 bool) *harness {
	t.Helper()
	if st == nil {
		st = memSettings{}
	}
	h := &harness{fw: &fakeFirewall{}, st: st, now: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC), up: true}
	_, n4, _ := net.ParseCIDR("100.64.0.0/24")
	cfg := Config{
		V4: n4, NodeAddrs: []net.IP{net.ParseIP("100.64.0.1")}, PeerID: "node-1",
		Up: func() bool { return h.up }, Now: func() time.Time { return h.now },
	}
	if v6 {
		_, n6, _ := net.ParseCIDR("fd00:64:64::/64")
		cfg.V6 = n6
	}
	h.m = New(cfg, st, h.fw)
	h.m.Load(t.Context())
	return h
}

func (h *harness) legacy(freshFor time.Duration) netcidr.PeerForwarding {
	return netcidr.PeerForwarding{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: h.now.Add(freshFor)}
}

const labSnapshot = `{
	"network_id":"net-1","org_id":"org","node_peer_id":"node-1","status":"active","version":%d,
	"cidr_v4":"100.96.4.0/24","dns_suffix":"lab.erebrus.internal",
	"members":[
		{"id":"laptop","dns_name":"laptop.lab.erebrus.internal","tunnel_address":"100.64.0.2","state":"active"},
		{"id":"server","dns_name":"server.lab.erebrus.internal","tunnel_address":"100.64.0.3","state":"active"}
	],
	"services":[{"id":"ollama","member_id":"server","dns_name":"ollama.lab.erebrus.internal","protocol":"tcp","port":11434}],
	"grants":[{"id":"g1","src_member_id":"laptop","dst_service_id":"ollama","protocol":"tcp","port":11434%s}]
}`

func snapshot(version int64, grantExtra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(labSnapshot, version, grantExtra))
}

const (
	grantForward = "-s 100.64.0.2/32 -d 100.64.0.3/32 -p tcp --dport 11434 -j ACCEPT"
	grantReply   = "-s 100.64.0.3/32 -d 100.64.0.2/32 -p tcp --sport 11434 -m conntrack --ctstate ESTABLISHED -j ACCEPT"
)

func TestStartsClosedAndStaysClosedWithoutAStatement(t *testing.T) {
	h := newHarness(t, nil, true)
	if err := h.m.Reconcile(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if h.fw.v4() != "-j DROP" || strings.Join(h.fw.chain[true], "\n") != "-j DROP" {
		t.Fatalf("chains = %v", h.fw.chain)
	}
	if s := h.m.Status(); s.Open || s.Decision.Reason != "missing" {
		t.Fatalf("status = %+v", s)
	}
}

// The gateway's statement takes effect on the running interface, in both
// directions, without a restart.
func TestDecisionAppliesLive(t *testing.T) {
	h := newHarness(t, nil, false)
	if err := h.m.Reconcile(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if err := h.m.SetDecision(t.Context(), h.legacy(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if h.fw.v4() != "-j RETURN" || !h.m.Status().Open {
		t.Fatalf("legacy private did not open: %q", h.fw.v4())
	}
	for _, p := range []netcidr.PeerForwarding{
		{Mode: "closed", Forwarding: "deny", Reason: "missing", FreshUntil: h.now.Add(time.Hour)},
		{Mode: "public", Forwarding: "legacy", Reason: "ok", FreshUntil: h.now.Add(time.Hour)},
		{Reason: "missing"},
	} {
		if err := h.m.SetDecision(t.Context(), h.legacy(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := h.m.SetDecision(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		if h.fw.v4() != "-j DROP" || h.m.Status().Open {
			t.Fatalf("%+v left members open: %q", p, h.fw.v4())
		}
	}
}

// A failed second address family must not leave the first family on the
// new policy. Both stay on the rules that were in place, and the next
// successful pass writes both.
func TestFailedFamilyRollsBackTheOneThatCommitted(t *testing.T) {
	h := newHarness(t, nil, true)
	if err := h.m.Reconcile(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	h.fw.failV6 = true
	if err := h.m.SetDecision(t.Context(), h.legacy(time.Hour)); err == nil {
		t.Fatal("IPv6 failure was ignored")
	}
	if h.fw.v4() != "-j DROP" || strings.Join(h.fw.chain[true], "\n") != "-j DROP" {
		t.Fatalf("partial apply left chains at v4 %q v6 %q", h.fw.v4(), h.fw.chain[true])
	}
	h.fw.failV6 = false
	if err := h.m.Reconcile(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if h.fw.v4() != "-j RETURN" || strings.Join(h.fw.chain[true], "\n") != "-j RETURN" {
		t.Fatalf("retry did not open both families: v4 %q v6 %q", h.fw.v4(), h.fw.chain[true])
	}
}

// A legacy statement the gateway stops refreshing closes by itself, and a
// refresh before that keeps it open.
func TestLegacyStatementExpires(t *testing.T) {
	h := newHarness(t, nil, false)
	if err := h.m.SetDecision(t.Context(), h.legacy(time.Hour)); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(59 * time.Minute)
	if err := h.m.Reconcile(t.Context(), false); err != nil || h.fw.v4() != "-j RETURN" {
		t.Fatalf("closed early: %q, %v", h.fw.v4(), err)
	}
	if err := h.m.SetDecision(t.Context(), h.legacy(time.Hour)); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(59 * time.Minute)
	if err := h.m.Reconcile(t.Context(), false); err != nil || h.fw.v4() != "-j RETURN" {
		t.Fatalf("refresh ignored: %q, %v", h.fw.v4(), err)
	}
	h.now = h.now.Add(2 * time.Minute)
	if err := h.m.Reconcile(t.Context(), false); err != nil || h.fw.v4() != "-j DROP" {
		t.Fatalf("expired statement still open: %q, %v", h.fw.v4(), err)
	}
}

// After a restart the stored statement applies as soon as the interface is
// up, if it is still fresh, and not otherwise.
func TestStoredStatementSurvivesRestartOnlyWhileFresh(t *testing.T) {
	first := newHarness(t, nil, false)
	if err := first.m.SetDecision(t.Context(), first.legacy(24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	restarted := newHarness(t, first.st, false)
	restarted.up = false
	if err := restarted.m.Reconcile(t.Context(), true); err != nil || restarted.fw.writes != 0 {
		t.Fatalf("wrote before the interface was up: %d writes, %v", restarted.fw.writes, err)
	}
	restarted.up = true
	if err := restarted.m.Reconcile(t.Context(), true); err != nil || restarted.fw.v4() != "-j RETURN" {
		t.Fatalf("fresh stored statement not applied: %q, %v", restarted.fw.v4(), err)
	}

	late := newHarness(t, first.st, false)
	late.now = late.now.Add(25 * time.Hour)
	if err := late.m.Reconcile(t.Context(), true); err != nil || late.fw.v4() != "-j DROP" {
		t.Fatalf("stale stored statement applied: %q, %v", late.fw.v4(), err)
	}

	broken := newHarness(t, memSettings{SettingDecision: "{not json"}, false)
	if err := broken.m.Reconcile(t.Context(), true); err != nil || broken.fw.v4() != "-j DROP" {
		t.Fatalf("unreadable statement applied: %q, %v", broken.fw.v4(), err)
	}
}

// PostUp resets the chain to a single DROP, so a bring-up must rewrite it
// even when the policy has not changed.
func TestReconcileForceRewritesAfterInterfaceRestart(t *testing.T) {
	h := newHarness(t, nil, false)
	if err := h.m.SetDecision(t.Context(), h.legacy(time.Hour)); err != nil {
		t.Fatal(err)
	}
	writes := h.fw.writes
	if err := h.m.Reconcile(t.Context(), false); err != nil || h.fw.writes != writes {
		t.Fatalf("unchanged policy rewritten: %d -> %d", writes, h.fw.writes)
	}
	h.fw.chain[false] = []string{"-j DROP"} // what PostUp leaves behind
	if err := h.m.Reconcile(t.Context(), true); err != nil || h.fw.v4() != "-j RETURN" {
		t.Fatalf("not restored after bring-up: %q, %v", h.fw.v4(), err)
	}
}

func TestSyncNetworkInstallsGrantsAndAcknowledgesVersion(t *testing.T) {
	h := newHarness(t, nil, true)
	id, version, err := h.m.SyncNetwork(t.Context(), snapshot(4, ""))
	if err != nil || id != "net-1" || version != 4 {
		t.Fatalf("SyncNetwork = %q %d %v", id, version, err)
	}
	if want := grantForward + "\n" + grantReply + "\n-j DROP"; h.fw.v4() != want {
		t.Fatalf("chain =\n%s\nwant\n%s", h.fw.v4(), want)
	}
	if got := strings.Join(h.fw.chain[true], "\n"); got != "-j DROP" {
		t.Fatalf("IPv6 chain = %q", got)
	}
	if s := h.m.Status(); s.Networks != 1 || s.Flows != 1 || s.Names != 3 {
		t.Fatalf("status = %+v", s)
	}

	// Same version again is a re-apply; an older one is refused.
	if _, v, err := h.m.SyncNetwork(t.Context(), snapshot(4, "")); err != nil || v != 4 {
		t.Fatalf("re-apply: %d, %v", v, err)
	}
	if id, _, err := h.m.SyncNetwork(t.Context(), snapshot(3, "")); err == nil || id != "net-1" {
		t.Fatalf("older snapshot accepted: %q, %v", id, err)
	}

	// The stored networks come back after a restart.
	restarted := newHarness(t, h.st, false)
	if err := restarted.m.Reconcile(t.Context(), true); err != nil || !strings.Contains(restarted.fw.v4(), grantForward) {
		t.Fatalf("grants lost on restart: %q, %v", restarted.fw.v4(), err)
	}
}

func TestSyncNetworkRejectsWithoutChangingAnything(t *testing.T) {
	h := newHarness(t, nil, false)
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(4, "")); err != nil {
		t.Fatal(err)
	}
	before, stored := h.fw.v4(), h.st[SettingNetworks]
	bad := map[string]string{
		"empty":            ``,
		"not json":         `{`,
		"another node":     strings.Replace(string(snapshot(5, "")), `"node-1"`, `"node-2"`, 1),
		"wide address":     strings.Replace(string(snapshot(5, "")), `"100.64.0.2"`, `"0.0.0.0/0"`, 1),
		"off the tunnel":   strings.Replace(string(snapshot(5, "")), `"100.64.0.2"`, `"10.9.9.9"`, 1),
		"unknown member":   strings.Replace(string(snapshot(5, "")), `"src_member_id":"laptop"`, `"src_member_id":"ghost"`, 1),
		"the old contract": `{"network_id":"net-1","version":5,"grants":[{"src":"100.64.0.2/32","dst":"0.0.0.0/0","protocol":"tcp","port":443}]}`,
	}
	for name, raw := range bad {
		if _, v, err := h.m.SyncNetwork(t.Context(), json.RawMessage(raw)); err == nil || v != 0 {
			t.Errorf("%s: accepted with version %d", name, v)
		}
		if h.fw.v4() != before || h.st[SettingNetworks] != stored {
			t.Fatalf("%s: changed the applied policy", name)
		}
	}
}

// A failed firewall write leaves the node on the previous snapshot and
// reports the failure, so the gateway does not record the new version.
func TestSyncNetworkRollsBackWhenFirewallFails(t *testing.T) {
	h := newHarness(t, nil, false)
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(4, "")); err != nil {
		t.Fatal(err)
	}
	before, stored := h.fw.v4(), h.st[SettingNetworks]
	h.fw.fail = errors.New("iptables-restore: exit status 4")
	const extra = `},{"id":"g2","src_member_id":"server","dst_member_id":"laptop","protocol":"any","port":0`
	wider := string(snapshot(5, extra))
	if id, v, err := h.m.SyncNetwork(t.Context(), json.RawMessage(wider)); err == nil || v != 0 || id != "net-1" {
		t.Fatalf("failed apply reported success: %q %d %v", id, v, err)
	}
	h.fw.fail = nil
	if h.fw.v4() != before || h.st[SettingNetworks] != stored {
		t.Fatal("failed apply changed the stored or installed policy")
	}
	if _, v, err := h.m.SyncNetwork(t.Context(), json.RawMessage(wider)); err != nil || v != 5 {
		t.Fatalf("retry: %d, %v", v, err)
	}
}

func TestClosedNetworkIsRemovedAndCannotReturn(t *testing.T) {
	h := newHarness(t, nil, false)
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(4, "")); err != nil {
		t.Fatal(err)
	}
	closed := json.RawMessage(`{"network_id":"net-1","node_peer_id":"node-1","status":"closed","version":6,"members":[],"services":[],"grants":[]}`)
	if _, v, err := h.m.SyncNetwork(t.Context(), closed); err != nil || v != 6 {
		t.Fatalf("close: %d, %v", v, err)
	}
	if h.fw.v4() != "-j DROP" || h.m.Status().Networks != 0 || h.m.Status().Names != 0 {
		t.Fatalf("closed network still applied: %q, %+v", h.fw.v4(), h.m.Status())
	}
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(5, "")); err == nil {
		t.Fatal("an older open snapshot replaced the closed network")
	}
	restarted := newHarness(t, h.st, false)
	if _, _, err := restarted.m.SyncNetwork(t.Context(), snapshot(5, "")); err == nil {
		t.Fatal("the closed version was forgotten on restart")
	}
}

func TestGrantExpiresOnTheNode(t *testing.T) {
	h := newHarness(t, nil, false)
	expires := h.now.Add(10 * time.Minute).Format(time.RFC3339)
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(4, `,"expires_at":"`+expires+`"`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.fw.v4(), grantForward) {
		t.Fatalf("grant not installed: %q", h.fw.v4())
	}
	h.now = h.now.Add(11 * time.Minute)
	if err := h.m.Reconcile(t.Context(), false); err != nil || h.fw.v4() != "-j DROP" {
		t.Fatalf("expired grant still installed: %q, %v", h.fw.v4(), err)
	}
}

// Two networks on one node: each keeps its own grants and closing one
// leaves the other alone.
func TestNetworksAreIndependent(t *testing.T) {
	h := newHarness(t, nil, false)
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(4, "")); err != nil {
		t.Fatal(err)
	}
	other := json.RawMessage(`{"network_id":"net-2","version":1,"dns_suffix":"ops.erebrus.internal",
		"members":[{"id":"a","dns_name":"a.ops.erebrus.internal","tunnel_address":"100.64.0.20"},{"id":"b","dns_name":"b.ops.erebrus.internal","tunnel_address":"100.64.0.21"}],
		"grants":[{"id":"x","src_member_id":"a","dst_member_id":"b","protocol":"any","port":0}]}`)
	if _, _, err := h.m.SyncNetwork(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	all := "-s 100.64.0.20/32 -d 100.64.0.21/32 -j ACCEPT"
	allReply := "-s 100.64.0.21/32 -d 100.64.0.20/32 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"
	if want := strings.Join([]string{grantForward, grantReply, all, allReply, "-j DROP"}, "\n"); h.fw.v4() != want {
		t.Fatalf("chain =\n%s\nwant\n%s", h.fw.v4(), want)
	}
	closed := json.RawMessage(`{"network_id":"net-1","status":"closed","version":5}`)
	if _, _, err := h.m.SyncNetwork(t.Context(), closed); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join([]string{all, allReply, "-j DROP"}, "\n"); h.fw.v4() != want {
		t.Fatalf("chain after close =\n%s", h.fw.v4())
	}
}

func TestNamesHookFollowsNetworks(t *testing.T) {
	h := newHarness(t, nil, false)
	var table privdns.Table
	calls := 0
	h.m.SetNamesHook(func(tb privdns.Table) { table, calls = tb, calls+1 })
	if calls != 1 || len(table) != 0 {
		t.Fatalf("initial table: %d calls, %v", calls, table)
	}
	if _, _, err := h.m.SyncNetwork(t.Context(), snapshot(4, "")); err != nil {
		t.Fatal(err)
	}
	if ip, err := table.Lookup("ollama.lab.erebrus.internal", "100.64.0.2:5353"); err != nil || ip.String() != "100.64.0.3" {
		t.Fatalf("granted member lookup = %v, %v", ip, err)
	}
	if _, err := table.Lookup("laptop.lab.erebrus.internal", "100.64.0.3"); !errors.Is(err, privdns.ErrNoName) {
		t.Fatalf("member without a grant resolved the name: %v", err)
	}
	before := calls
	if err := h.m.Reconcile(t.Context(), false); err != nil || calls != before {
		t.Fatalf("unchanged names republished: %d -> %d", before, calls)
	}
	if _, _, err := h.m.SyncNetwork(t.Context(), json.RawMessage(`{"network_id":"net-1","status":"closed","version":9}`)); err != nil {
		t.Fatal(err)
	}
	if len(table) != 0 {
		t.Fatalf("names kept after close: %v", table)
	}
}

func TestRestoreInputReplacesOnlyTheMemberChain(t *testing.T) {
	got := RestoreInput([]string{grantForward, "-j DROP"})
	want := "*filter\n:EREBRUS-PEERS - [0:0]\n-A EREBRUS-PEERS " + grantForward + "\n-A EREBRUS-PEERS -j DROP\nCOMMIT\n"
	if got != want {
		t.Fatalf("restore input =\n%s", got)
	}
}
