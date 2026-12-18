package networkpolicy

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestMeshAdmissionStaysClosed(t *testing.T) {
	clearAdmission(t)
	withoutEnv(t, "EREBRUS_MESH_ADMISSION")
	if MeshAdmissionEnabled() {
		t.Fatal("direct and relay mesh admission is enabled")
	}
}

func TestMeshAdmissionEnabledRequiresEnvAndSnapshot(t *testing.T) {
	clearAdmission(t)
	withoutEnv(t, "EREBRUS_MESH_ADMISSION")
	if MeshAdmissionEnabled() {
		t.Fatal("enabled with env unset")
	}

	t.Setenv("EREBRUS_MESH_ADMISSION", "1")
	if MeshAdmissionEnabled() {
		t.Fatal("enabled with env set but no snapshot")
	}

	now := int64(1_700_000_000)
	snap := signedSnapshot(t, now, nil)
	if err := InstallAdmissionSnapshot(snap, now); err != nil {
		t.Fatal(err)
	}
	if !MeshAdmissionEnabled() {
		t.Fatal("expected admission after a valid snapshot and env")
	}

	snap.Grants[0].Signature[0] ^= 0xff
	got, ok := InstalledAdmissionSnapshot()
	if !ok || bytes.Equal(got.Grants[0].Signature, snap.Grants[0].Signature) {
		t.Fatal("installed snapshot aliases the caller")
	}

	t.Setenv("EREBRUS_MESH_ADMISSION", "true")
	if MeshAdmissionEnabled() {
		t.Fatal("enabled when env is not exactly 1")
	}
	t.Setenv("EREBRUS_MESH_ADMISSION", "1")
	if !MeshAdmissionEnabled() {
		t.Fatal("valid snapshot did not stay installed")
	}
}

func TestInstallAdmissionSnapshotRejectsBadSignature(t *testing.T) {
	clearAdmission(t)
	t.Setenv("EREBRUS_MESH_ADMISSION", "1")
	now := int64(1_700_000_000)
	good := signedSnapshot(t, now, nil)
	if err := InstallAdmissionSnapshot(good, now); err != nil {
		t.Fatal(err)
	}
	bad := signedSnapshot(t, now, func(s *AdmissionSnapshot) {
		sig := s.Grants[0].Signature
		sig[len(sig)-1] ^= 0x01
		s.Grants[0].Signature = sig
	})
	err := InstallAdmissionSnapshot(bad, now)
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("bad signature err = %v", err)
	}
	if !MeshAdmissionEnabled() {
		t.Fatal("rejected snapshot cleared admission")
	}
	got, ok := InstalledAdmissionSnapshot()
	if !ok || !bytes.Equal(got.Grants[0].Signature, good.Grants[0].Signature) {
		t.Fatal("rejected snapshot replaced the installed one")
	}
}

func TestInstallAdmissionSnapshotRejects(t *testing.T) {
	clearAdmission(t)
	t.Setenv("EREBRUS_MESH_ADMISSION", "1")
	now := int64(1_700_000_000)
	cases := []struct {
		name  string
		alter func(*AdmissionSnapshot)
		want  string
	}{
		{name: "empty network id", alter: func(s *AdmissionSnapshot) { s.NetworkID = "  " }, want: "network id"},
		{name: "short admission key", alter: func(s *AdmissionSnapshot) { s.AdmissionPublicKey = s.AdmissionPublicKey[:31] }, want: "32 bytes"},
		{name: "long admission key", alter: func(s *AdmissionSnapshot) {
			s.AdmissionPublicKey = append(s.AdmissionPublicKey, 0x01)
		}, want: "32 bytes"},
		{name: "inner private key", alter: func(s *AdmissionSnapshot) { s.Grants[0].PrivateKey = []byte{1} }, want: "inner private key"},
		{name: "expires now", alter: func(s *AdmissionSnapshot) { s.Grants[0].ExpiryUnix = now }, want: "expired"},
		{name: "expired", alter: func(s *AdmissionSnapshot) { s.Grants[0].ExpiryUnix = now - 1 }, want: "expired"},
		{name: "empty scope", alter: func(s *AdmissionSnapshot) { s.Grants[0].Scope = " " }, want: "scope"},
		{name: "star scope", alter: func(s *AdmissionSnapshot) { s.Grants[0].Scope = "*" }, want: "scope"},
		{name: "default route", alter: func(s *AdmissionSnapshot) { s.Grants[0].Scope = "10.0.0.0/8,0.0.0.0/0" }, want: "scope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAdmission(t)
			err := InstallAdmissionSnapshot(signedSnapshot(t, now, tc.alter), now)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
			if MeshAdmissionEnabled() {
				t.Fatal("rejected snapshot enabled admission")
			}
		})
	}
}

func TestCanonicalGrantText(t *testing.T) {
	peer := bytes.Repeat([]byte{0xab}, 32)
	const exp = int64(99)
	got := CanonicalGrantText("net", "mem", peer, "relay", exp)
	want := "v1\nnet\nmem\n" + base64.StdEncoding.EncodeToString(peer) + "\nrelay\n" + strconv.FormatInt(exp, 10) + "\n"
	if got != want {
		t.Fatalf("canonical text = %q", got)
	}
}

func signedSnapshot(t *testing.T, now int64, alter func(*AdmissionSnapshot)) AdmissionSnapshot {
	t.Helper()
	priv := fixedCustomerKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	peer := bytes.Repeat([]byte{0x44}, ed25519.PublicKeySize)
	const (
		networkID = "net-1"
		memberID  = "member-a"
		scope     = "relay"
	)
	exp := now + 60
	text := CanonicalGrantText(networkID, memberID, peer, scope, exp)
	snap := AdmissionSnapshot{
		NetworkID:          networkID,
		AdmissionPublicKey: append([]byte(nil), pub...),
		Grants: []AdmissionGrant{{
			MemberID:      memberID,
			PeerPublicKey: append([]byte(nil), peer...),
			Scope:         scope,
			ExpiryUnix:    exp,
			Signature:     ed25519.Sign(priv, []byte(text)),
			Address:       "100.64.0.2:1000",
		}},
	}
	if alter != nil {
		alter(&snap)
	}
	return snap
}

func fixedCustomerKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	var seed [ed25519.SeedSize]byte
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	return ed25519.NewKeyFromSeed(seed[:])
}

func clearAdmission(t *testing.T) {
	t.Helper()
	admissionMu.Lock()
	installedAdmission = nil
	admissionMu.Unlock()
	t.Cleanup(func() {
		admissionMu.Lock()
		installedAdmission = nil
		admissionMu.Unlock()
	})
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
