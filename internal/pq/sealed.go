package pq

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"time"

	"filippo.io/age"
)

const (
	// MaxSealedLen caps the base64 wg_psk_sealed field. The gateway applies the
	// same cap. One hybrid stanza plus the payload is about 2.4 KiB encoded.
	MaxSealedLen = 4096
	// maxPlaintext caps the decrypted payload.
	maxPlaintext = 1024
	// MaxExpAhead is the furthest in the future a sealed PSK's exp may be.
	MaxExpAhead = 10 * time.Minute
)

// The errors carry no key material and no attacker-supplied text, so callers
// may log them. They are still not returned to the API caller (finding F4).
var (
	ErrSealedSize      = errors.New("sealed PSK has an invalid size")
	ErrSealedEncoding  = errors.New("sealed PSK is not standard base64")
	ErrSealedRecipient = errors.New("sealed PSK is not addressed to this node")
	ErrSealedPayload   = errors.New("sealed PSK payload is malformed")
	ErrSealedBinding   = errors.New("sealed PSK is bound to a different peer or node")
	ErrSealedExpiry    = errors.New("sealed PSK has expired or expires too far ahead")
)

// Binding is what a sealed PSK must name to be accepted.
type Binding struct {
	ClientWGPublicKey string
	NodeWGPublicKey   string
	NodeID            string
}

// sealedPayload is the plaintext inside the age file (contract C2). Pointers
// tell a missing field from a zero one.
type sealedPayload struct {
	V                 *int    `json:"v"`
	PSK               *string `json:"psk"`
	ClientWGPublicKey *string `json:"client_wg_public_key"`
	NodeWGPublicKey   *string `json:"node_wg_public_key"`
	NodeID            *string `json:"node_id"`
	Exp               *int64  `json:"exp"`
}

// OpenPSK decrypts a sealed PSK with the current identity, or the previous one
// within its grace period, checks every binding and returns the PSK in
// WireGuard's base64 form.
func (k *Keyring) OpenPSK(sealed string, b Binding) (string, error) {
	if sealed == "" || len(sealed) > MaxSealedLen {
		return "", ErrSealedSize
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(sealed)
	if err != nil {
		return "", ErrSealedEncoding
	}
	r, err := age.Decrypt(bytes.NewReader(raw), k.identities()...)
	if err != nil {
		return "", ErrSealedRecipient
	}
	plain, err := io.ReadAll(io.LimitReader(r, maxPlaintext+1))
	if err != nil {
		// A failed final chunk means the payload was altered.
		return "", ErrSealedPayload
	}
	if len(plain) > maxPlaintext {
		return "", ErrSealedSize
	}
	var p sealedPayload
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return "", ErrSealedPayload
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", ErrSealedPayload // trailing data after the object
	}
	if p.V == nil || *p.V != 1 || p.PSK == nil || p.ClientWGPublicKey == nil ||
		p.NodeWGPublicKey == nil || p.NodeID == nil || p.Exp == nil {
		return "", ErrSealedPayload
	}
	psk, err := base64.StdEncoding.Strict().DecodeString(*p.PSK)
	if err != nil || len(psk) != 32 {
		return "", ErrSealedPayload
	}
	if !sameKey(*p.ClientWGPublicKey, b.ClientWGPublicKey) ||
		!sameKey(*p.NodeWGPublicKey, b.NodeWGPublicKey) ||
		b.NodeID == "" || *p.NodeID != b.NodeID {
		return "", ErrSealedBinding
	}
	now := k.now().Unix()
	if *p.Exp <= now || *p.Exp > now+int64(MaxExpAhead/time.Second) {
		return "", ErrSealedExpiry
	}
	return base64.StdEncoding.EncodeToString(psk), nil
}

// sameKey compares two base64 WireGuard keys by their 32 decoded bytes.
func sameKey(a, b string) bool {
	ka, errA := base64.StdEncoding.Strict().DecodeString(a)
	kb, errB := base64.StdEncoding.Strict().DecodeString(b)
	return errA == nil && errB == nil && len(ka) == 32 && subtle.ConstantTimeCompare(ka, kb) == 1
}
