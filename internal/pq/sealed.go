package pq

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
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

// sealedPayload is the plaintext inside the age file (contract C2).
type sealedPayload struct {
	V                 int
	PSK               string
	ClientWGPublicKey string
	NodeWGPublicKey   string
	NodeID            string
	Exp               int64
}

// Decode each required field by its exact name, once. Go's struct decoder
// also matches case-insensitively and accepts duplicate members.
func decodePayload(plain []byte) (*sealedPayload, error) {
	var p sealedPayload
	fields := map[string]any{
		"v":                    &p.V,
		"psk":                  &p.PSK,
		"exp":                  &p.Exp,
		"node_id":              &p.NodeID,
		"client_wg_public_key": &p.ClientWGPublicKey,
		"node_wg_public_key":   &p.NodeWGPublicKey,
	}
	dec := json.NewDecoder(bytes.NewReader(plain))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, ErrSealedPayload
	}
	for dec.More() {
		tok, err := dec.Token()
		name, ok := tok.(string)
		dest := fields[name]
		if err != nil || !ok || dest == nil {
			return nil, ErrSealedPayload
		}
		if err := dec.Decode(dest); err != nil {
			return nil, ErrSealedPayload
		}
		delete(fields, name)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || len(fields) != 0 {
		return nil, ErrSealedPayload
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, ErrSealedPayload
	}
	return &p, nil
}

// OpenPSK decrypts a sealed PSK with the current identity, or the previous one
// within its grace period, checks every binding and returns the PSK in
// WireGuard's base64 form.
func (k *Keyring) OpenPSK(sealed string, b Binding) (string, error) {
	if sealed == "" || len(sealed) > MaxSealedLen {
		return "", ErrSealedSize
	}
	raw, err := decodeBase64(sealed)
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
	p, err := decodePayload(plain)
	if err != nil || p.V != 1 {
		return "", ErrSealedPayload
	}
	psk, err := decodeBase64(p.PSK)
	// WireGuard treats a zero key as a request to clear the PSK.
	var zero [32]byte
	if err != nil || len(psk) != len(zero) || subtle.ConstantTimeCompare(psk, zero[:]) == 1 {
		return "", ErrSealedPayload
	}
	if !sameKey(p.ClientWGPublicKey, b.ClientWGPublicKey) ||
		!sameKey(p.NodeWGPublicKey, b.NodeWGPublicKey) ||
		b.NodeID == "" || p.NodeID != b.NodeID {
		return "", ErrSealedBinding
	}
	now := k.now().Unix()
	if p.Exp <= now || p.Exp > now+int64(MaxExpAhead/time.Second) {
		return "", ErrSealedExpiry
	}
	return p.PSK, nil
}

// sameKey compares two base64 WireGuard keys by their 32 decoded bytes.
func sameKey(a, b string) bool {
	ka, errA := decodeBase64(a)
	kb, errB := decodeBase64(b)
	return errA == nil && errB == nil && len(ka) == 32 && subtle.ConstantTimeCompare(ka, kb) == 1
}

func decodeBase64(value string) ([]byte, error) {
	// Strict otherwise still ignores embedded newlines.
	if strings.ContainsAny(value, "\r\n") {
		return nil, ErrSealedEncoding
	}
	return base64.StdEncoding.Strict().DecodeString(value)
}
