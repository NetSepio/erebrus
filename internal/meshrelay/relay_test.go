package meshrelay

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"strings"
	"testing"

	"github.com/NetSepio/erebrus/internal/networkpolicy"
)

func TestForwardDropsUnknownSource(t *testing.T) {
	table, _, peerB := testTable(t)
	payload := []byte("ciphertext")
	dest, got, reason := Forward(table, datagram(peerB, payload), "10.9.9.9:9")
	if reason != "unknown source" || dest != "" || got != nil {
		t.Fatalf("dest=%q payload=%v reason=%q", dest, got, reason)
	}
}

func TestForwardDropsUnknownDest(t *testing.T) {
	table, _, _ := testTable(t)
	unknown := bytes.Repeat([]byte{0x33}, 32)
	dest, got, reason := Forward(table, datagram(unknown, []byte{0x01}), "10.0.0.2:1000")
	if reason != "unknown destination" || dest != "" || got != nil {
		t.Fatalf("dest=%q payload=%v reason=%q", dest, got, reason)
	}
}

func TestForwardOpaquePayloadUnchanged(t *testing.T) {
	table, _, peerB := testTable(t)
	payload := []byte{0x00, 0xff, 0x7f, 'c', 'i', 'p', 'h', 'e', 'r'}
	packet := datagram(peerB, payload)
	before := append([]byte(nil), packet...)
	dest, got, reason := Forward(table, packet, "10.0.0.2:1000")
	if reason != "" {
		t.Fatal(reason)
	}
	if dest != "10.0.0.3:1000" {
		t.Fatalf("dest = %q", dest)
	}
	if !bytes.Equal(got, payload) || bytes.Equal(got, packet) {
		t.Fatalf("payload = %x", got)
	}
	if !bytes.Equal(packet, before) {
		t.Fatal("input packet was modified")
	}
}

func TestForwardRejectsPrivateKeySnapshot(t *testing.T) {
	now := int64(1_700_000_000)
	cases := []struct {
		name string
		edit func(*networkpolicy.AdmissionSnapshot)
		want string
	}{
		{name: "private_key", edit: func(s *networkpolicy.AdmissionSnapshot) { s.PrivateKey = []byte{9} }, want: "private_key"},
		{name: "pre_shared_key", edit: func(s *networkpolicy.AdmissionSnapshot) { s.PreSharedKey = []byte{9} }, want: "pre_shared_key"},
		{name: "mnemonic", edit: func(s *networkpolicy.AdmissionSnapshot) { s.Mnemonic = "rejected" }, want: "mnemonic"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, _, peerB := signedMembers(t, now)
			tc.edit(&snap)
			table, err := NewTable(snap, now)
			if err == nil || table != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("table=%v err=%v", table, err)
			}
			dest, got, reason := Forward(table, datagram(peerB, []byte{1, 2, 3}), snap.Grants[0].Address)
			if dest != "" || got != nil || reason == "" {
				t.Fatalf("forwarded dest=%q payload=%v reason=%q", dest, got, reason)
			}
		})
	}
}

func TestDatagramRejected(t *testing.T) {
	table, peerA, _ := testTable(t)
	payload := []byte{0xaa}
	cases := []struct {
		name   string
		packet []byte
		want   string
	}{
		{name: "empty", packet: nil, want: "short packet"},
		{name: "other version", packet: append([]byte{2}, append(peerA, payload...)...), want: "unsupported version"},
		{name: "short", packet: []byte{1, 2, 3}, want: "short packet"},
		{name: "empty payload", packet: append([]byte{1}, peerA...), want: "empty payload"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest, got, reason := Forward(table, tc.packet, "10.0.0.2:1000")
			if reason != tc.want || dest != "" || got != nil {
				t.Fatalf("dest=%q payload=%v reason=%q", dest, got, reason)
			}
		})
	}
}

func TestRelayStaysOffWithoutListen(t *testing.T) {
	// Gate only. Listen is not called, so this does not bind.
	withoutEnv(t, "EREBRUS_MESH_RELAY")
	withoutEnv(t, "EREBRUS_MESH_ADMISSION")
	if relayEnabled() {
		t.Fatal("relay enabled by default")
	}
	t.Setenv("EREBRUS_MESH_RELAY", "1")
	if relayEnabled() {
		t.Fatal("relay env alone enabled the relay")
	}
	t.Setenv("EREBRUS_MESH_ADMISSION", "1")
	if relayEnabled() {
		t.Fatal("relay enabled without a snapshot")
	}
	now := int64(1_700_000_000)
	snap, _, _ := signedMembers(t, now)
	if err := networkpolicy.InstallAdmissionSnapshot(snap, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(networkpolicy.ClearAdmissionSnapshot)
	if !relayEnabled() {
		t.Fatal("relay stayed off after admission and EREBRUS_MESH_RELAY=1")
	}
	t.Setenv("EREBRUS_MESH_RELAY", "0")
	if relayEnabled() {
		t.Fatal("relay enabled without exact env 1")
	}
}

func testTable(t *testing.T) (*Table, []byte, []byte) {
	t.Helper()
	now := int64(1_700_000_000)
	snap, peerA, peerB := signedMembers(t, now)
	table, err := NewTable(snap, now)
	if err != nil {
		t.Fatal(err)
	}
	return table, peerA, peerB
}

func signedMembers(t *testing.T, now int64) (networkpolicy.AdmissionSnapshot, []byte, []byte) {
	t.Helper()
	priv := fixedCustomerKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	peerA := bytes.Repeat([]byte{0x11}, ed25519.PublicKeySize)
	peerB := bytes.Repeat([]byte{0x22}, ed25519.PublicKeySize)
	grants := []networkpolicy.AdmissionGrant{
		{MemberID: "a", PeerPublicKey: append([]byte(nil), peerA...), Scope: "relay", ExpiryUnix: now + 120, Address: "10.0.0.2:1000"},
		{MemberID: "b", PeerPublicKey: append([]byte(nil), peerB...), Scope: "relay", ExpiryUnix: now + 120, Address: "10.0.0.3:1000"},
	}
	for i := range grants {
		g := &grants[i]
		msg := networkpolicy.CanonicalGrantText("net-1", g.MemberID, g.PeerPublicKey, g.Scope, g.ExpiryUnix)
		g.Signature = ed25519.Sign(priv, []byte(msg))
	}
	snap := networkpolicy.AdmissionSnapshot{
		NetworkID:          "net-1",
		AdmissionPublicKey: append([]byte(nil), pub...),
		Grants:             grants,
	}
	return snap, peerA, peerB
}

func datagram(dst, payload []byte) []byte {
	pkt := make([]byte, 1+len(dst)+len(payload))
	pkt[0] = 1
	copy(pkt[1:], dst)
	copy(pkt[1+len(dst):], payload)
	return pkt
}

func fixedCustomerKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	var seed [ed25519.SeedSize]byte
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	return ed25519.NewKeyFromSeed(seed[:])
}

func withoutEnv(t *testing.T, key string) {
	t.Helper()
	prev, ok := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !ok {
			_ = os.Unsetenv(key)
			return
		}
		_ = os.Setenv(key, prev)
	})
}
