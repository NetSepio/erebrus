package gatewayauth

import (
	"crypto/ed25519"
	"encoding/hex"
	"testing"
	"time"

	"github.com/vk-rv/pvx"
)

func TestValidatePurposeClaims(t *testing.T) {
	claims := &Claims{Role: roleGatewayCall, NodeID: "12D3node", Purpose: "drop_upload"}
	if err := validatePurposeClaims(claims, "12D3node", "drop_upload"); err != nil {
		t.Fatal(err)
	}
	if err := validatePurposeClaims(claims, "12D3node", "drop_read"); err == nil {
		t.Fatal("expected exact purpose mismatch")
	}
	if err := validatePurposeClaims(claims, "12D3other", "drop_upload"); err == nil {
		t.Fatal("expected exact node mismatch")
	}
}

func TestValidatePurposeClaimsAcceptsPeerIDAlias(t *testing.T) {
	claims := &Claims{Role: roleGatewayCall, PeerID: "12D3node", Purpose: "drop_status"}
	if err := validatePurposeClaims(claims, "12D3node", "drop_status"); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePurposeClaimsRejectsMissingTarget(t *testing.T) {
	claims := &Claims{Role: roleGatewayCall, Purpose: "drop_status"}
	if err := validatePurposeClaims(claims, "12D3node", "drop_status"); err == nil {
		t.Fatal("expected missing node target to be rejected")
	}
}

func TestValidateNodeClaimsRequiresExactTarget(t *testing.T) {
	if err := validateNodeClaims(&Claims{}, "12D3node"); err == nil {
		t.Fatal("expected missing target rejection")
	}
	if err := validateNodeClaims(&Claims{PeerID: "12D3other"}, "12D3node"); err == nil {
		t.Fatal("expected mismatched target rejection")
	}
	if err := validateNodeClaims(&Claims{PeerID: "12D3node"}, "12D3node"); err != nil {
		t.Fatalf("peer_id alias rejected: %v", err)
	}
}

func signCall(t *testing.T, priv ed25519.PrivateKey, claims *Claims) string {
	t.Helper()
	tok, err := pvx.NewPV4Public().Sign(pvx.NewAsymmetricSecretKey(priv, pvx.Version4), claims)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// ND-08: a call token must expire, and soon.
func TestCallTokenLifetime(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(pub)
	at := time.Now()
	ptr := func(d time.Duration) *time.Time { v := at.Add(d); return &v }
	for name, tc := range map[string]struct {
		reg pvx.RegisteredClaims
		ok  bool
	}{
		"gateway's 60s token": {pvx.RegisteredClaims{IssuedAt: ptr(0), NotBefore: ptr(0), Expiration: ptr(time.Minute)}, true},
		"no iat, short exp":   {pvx.RegisteredClaims{Expiration: ptr(time.Minute)}, true},
		"no exp":              {pvx.RegisteredClaims{IssuedAt: ptr(0)}, false},
		"exp a day away":      {pvx.RegisteredClaims{Expiration: ptr(24 * time.Hour)}, false},
		"iat to exp too long": {pvx.RegisteredClaims{IssuedAt: ptr(-time.Hour), Expiration: ptr(time.Minute)}, false},
		"expired":             {pvx.RegisteredClaims{IssuedAt: ptr(-2 * time.Minute), Expiration: ptr(-time.Minute)}, false},
	} {
		tok := signCall(t, priv, &Claims{Role: roleGatewayCall, NodeID: "12D3node", Purpose: "peer_list", RegisteredClaims: tc.reg})
		_, err := VerifyGatewayCallPurpose(tok, key, "12D3node", "peer_list")
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, tc.ok)
		}
	}
}

// ND-07: a token from either the current or the next gateway key passes.
func TestVerifyAnyGatewayKey(t *testing.T) {
	oldPub, oldPriv, _ := ed25519.GenerateKey(nil)
	newPub, newPriv, _ := ed25519.GenerateKey(nil)
	_, strayPriv, _ := ed25519.GenerateKey(nil)
	keys := []string{hex.EncodeToString(oldPub), hex.EncodeToString(newPub)}
	exp := time.Now().Add(time.Minute)
	claims := func() *Claims {
		return &Claims{Role: roleGatewayCall, NodeID: "n", Purpose: "p", RegisteredClaims: pvx.RegisteredClaims{Expiration: &exp}}
	}
	for _, priv := range []ed25519.PrivateKey{oldPriv, newPriv} {
		if _, err := VerifyGatewayCallPurposeAny(signCall(t, priv, claims()), keys, "n", "p"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := VerifyGatewayCallPurposeAny(signCall(t, strayPriv, claims()), keys, "n", "p"); err == nil {
		t.Fatal("token from an unknown key accepted")
	}
	if _, err := VerifyGatewayCallPurposeAny(signCall(t, oldPriv, claims()), nil, "n", "p"); err == nil {
		t.Fatal("accepted with no key configured")
	}
}
