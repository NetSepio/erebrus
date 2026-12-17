// Package gatewayauth verifies gateway-issued PASETO tokens on node private APIs.
package gatewayauth

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vk-rv/pvx"
)

const roleGatewayCall = "gateway_call"

// MaxCallLifetime bounds a gateway call token. The gateway issues them for
// 60 seconds; a token that lives longer, or never expires, is refused so a
// leaked one stays useful only briefly.
const MaxCallLifetime = 5 * time.Minute

// clockSkew tolerates small clock differences between gateway and node.
const clockSkew = 30 * time.Second

// Claims is the gateway call token payload.
type Claims struct {
	Role    string `json:"role,omitempty"`
	NodeID  string `json:"node_id,omitempty"`
	PeerID  string `json:"peer_id,omitempty"`
	Purpose string `json:"purpose,omitempty"`
	pvx.RegisteredClaims
}

// VerifyGatewayCallPurpose requires an exact purpose and exact node target.
func VerifyGatewayCallPurpose(token, gatewayPublicKeyHex, expectNodeID, expectPurpose string) (*Claims, error) {
	c, err := verifyGatewayCall(token, gatewayPublicKeyHex)
	if err != nil {
		return nil, err
	}
	if err := validatePurposeClaims(c, expectNodeID, expectPurpose); err != nil {
		return nil, err
	}
	return c, nil
}

// VerifyGatewayCallPurposeAny accepts a token signed by any of the given
// gateway keys, so a gateway key can rotate without locking nodes out.
func VerifyGatewayCallPurposeAny(token string, gatewayPublicKeysHex []string, expectNodeID, expectPurpose string) (*Claims, error) {
	if len(gatewayPublicKeysHex) == 0 {
		return nil, errors.New("no gateway public key configured")
	}
	var errs []error
	for _, key := range gatewayPublicKeysHex {
		c, err := VerifyGatewayCallPurpose(token, key, expectNodeID, expectPurpose)
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

func verifyGatewayCall(token, gatewayPublicKeyHex string) (*Claims, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(gatewayPublicKeyHex, "0x"))
	if err != nil {
		return nil, fmt.Errorf("decode gateway public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("gateway public key must be %d bytes", ed25519.PublicKeySize)
	}
	pk := pvx.NewAsymmetricPublicKey(ed25519.PublicKey(raw), pvx.Version4)
	pv4 := pvx.NewPV4Public()

	var c Claims
	if err := pv4.Verify(token, pk).ScanClaims(&c); err != nil {
		return nil, err
	}
	if c.Role != roleGatewayCall {
		return nil, fmt.Errorf("unexpected role %q", c.Role)
	}
	if err := validateLifetime(&c, time.Now()); err != nil {
		return nil, err
	}
	return &c, nil
}

// validateLifetime requires an expiry no more than MaxCallLifetime away, and
// no more than MaxCallLifetime after the issue time when one is present.
// pvx has already refused a token that is expired or not yet valid.
func validateLifetime(c *Claims, at time.Time) error {
	if c.Expiration == nil || c.Expiration.IsZero() {
		return errors.New("gateway call token has no expiry")
	}
	exp := *c.Expiration
	if exp.Sub(at) > MaxCallLifetime+clockSkew {
		return fmt.Errorf("gateway call token lives too long (expires in %s)", exp.Sub(at).Round(time.Second))
	}
	if c.IssuedAt != nil && !c.IssuedAt.IsZero() && exp.Sub(*c.IssuedAt) > MaxCallLifetime+clockSkew {
		return fmt.Errorf("gateway call token lifetime %s is over %s", exp.Sub(*c.IssuedAt), MaxCallLifetime)
	}
	return nil
}

func validatePurposeClaims(c *Claims, expectNodeID, expectPurpose string) error {
	if err := validateNodeClaims(c, expectNodeID); err != nil {
		return err
	}
	if expectPurpose == "" || c.Purpose != expectPurpose {
		return fmt.Errorf("purpose mismatch")
	}
	return nil
}

func validateNodeClaims(c *Claims, expectNodeID string) error {
	nodeID := c.NodeID
	if nodeID == "" {
		nodeID = c.PeerID
	}
	if expectNodeID == "" || nodeID != expectNodeID {
		return fmt.Errorf("node_id mismatch")
	}
	return nil
}
