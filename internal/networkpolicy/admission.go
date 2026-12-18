package networkpolicy

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

const envMeshAdmission = "EREBRUS_MESH_ADMISSION"

// AdmissionSnapshot is a customer-signed member list. The node verifies it
// and does not derive an identity from a mnemonic.
type AdmissionSnapshot struct {
	NetworkID          string           `json:"network_id"`
	AdmissionPublicKey []byte           `json:"admission_public_key"`
	Grants             []AdmissionGrant `json:"grants"`
	PrivateKey         []byte           `json:"private_key,omitempty"`
	PreSharedKey       []byte           `json:"pre_shared_key,omitempty"`
	Mnemonic           string           `json:"mnemonic,omitempty"`
}

// AdmissionGrant is one member authorized by the customer's admission key.
// Address is the enrolled relay address. It is compared as given and is not
// part of CanonicalGrantText.
type AdmissionGrant struct {
	MemberID      string `json:"member_id"`
	PeerPublicKey []byte `json:"peer_public_key"`
	Scope         string `json:"scope"`
	ExpiryUnix    int64  `json:"expiry_unix"`
	Signature     []byte `json:"signature"`
	Address       string `json:"address,omitempty"`
	PrivateKey    []byte `json:"private_key,omitempty"`
	PreSharedKey  []byte `json:"pre_shared_key,omitempty"`
	Mnemonic      string `json:"mnemonic,omitempty"`
}

// CanonicalGrantText is the UTF-8 message the customer signs for one member.
func CanonicalGrantText(networkID, memberID string, peerPublicKey []byte, scope string, expiryUnix int64) string {
	return "v1\n" + networkID + "\n" + memberID + "\n" +
		base64.StdEncoding.EncodeToString(peerPublicKey) + "\n" +
		scope + "\n" + strconv.FormatInt(expiryUnix, 10) + "\n"
}

var (
	admissionMu        sync.RWMutex
	installedAdmission *AdmissionSnapshot
)

// MeshAdmissionEnabled reports whether direct or relay mesh is admitted.
// It is false unless EREBRUS_MESH_ADMISSION is exactly "1" and
// InstallAdmissionSnapshot has accepted a snapshot. The env alone is not
// enough. A client hello or a node config file cannot turn it on by itself.
func MeshAdmissionEnabled() bool {
	if os.Getenv(envMeshAdmission) != "1" {
		return false
	}
	admissionMu.RLock()
	defer admissionMu.RUnlock()
	return installedAdmission != nil
}

// InstallAdmissionSnapshot verifies a customer snapshot and retains it.
// A rejected snapshot does not replace one that was already accepted.
// now is unix seconds. A grant expiring at or before now is rejected.
func InstallAdmissionSnapshot(s AdmissionSnapshot, now int64) error {
	if err := ValidateAdmissionSnapshot(s, now); err != nil {
		return err
	}
	cp := cloneAdmission(s)
	admissionMu.Lock()
	installedAdmission = &cp
	admissionMu.Unlock()
	return nil
}

// ClearAdmissionSnapshot forgets the installed snapshot. It cannot enable admission.
func ClearAdmissionSnapshot() {
	admissionMu.Lock()
	installedAdmission = nil
	admissionMu.Unlock()
}

// InstalledAdmissionSnapshot returns a copy of the accepted snapshot.
func InstalledAdmissionSnapshot() (AdmissionSnapshot, bool) {
	admissionMu.RLock()
	defer admissionMu.RUnlock()
	if installedAdmission == nil {
		return AdmissionSnapshot{}, false
	}
	return cloneAdmission(*installedAdmission), true
}

// ValidateAdmissionSnapshot checks the customer signature and refuses secret
// material. The node only verifies. now is unix seconds.
func ValidateAdmissionSnapshot(s AdmissionSnapshot, now int64) error {
	if strings.TrimSpace(s.NetworkID) == "" {
		return errors.New("admission snapshot: network id is empty")
	}
	if len(s.AdmissionPublicKey) != ed25519.PublicKeySize {
		return errors.New("admission snapshot: admission public key must be 32 bytes")
	}
	if err := rejectSecretMaterial(s); err != nil {
		return err
	}
	if strings.ContainsAny(s.NetworkID, "\r\n") {
		return errors.New("admission snapshot: network id contains a newline")
	}
	seenID := make(map[string]struct{}, len(s.Grants))
	seenKey := make(map[[ed25519.PublicKeySize]byte]struct{}, len(s.Grants))
	pub := ed25519.PublicKey(s.AdmissionPublicKey)
	for _, g := range s.Grants {
		if strings.TrimSpace(g.MemberID) == "" {
			return errors.New("admission snapshot: member id is empty")
		}
		if strings.ContainsAny(g.MemberID, "\r\n") || strings.ContainsAny(g.Scope, "\r\n") {
			return errors.New("admission snapshot: grant field contains a newline")
		}
		if err := rejectMeshScope(g.Scope); err != nil {
			return err
		}
		if len(g.PeerPublicKey) != ed25519.PublicKeySize {
			return errors.New("admission snapshot: peer public key must be 32 bytes")
		}
		if g.ExpiryUnix <= now {
			return errors.New("admission snapshot: grant is expired")
		}
		var key [ed25519.PublicKeySize]byte
		copy(key[:], g.PeerPublicKey)
		if _, ok := seenKey[key]; ok {
			return errors.New("admission snapshot: duplicate peer public key")
		}
		if _, ok := seenID[g.MemberID]; ok {
			return errors.New("admission snapshot: duplicate member id")
		}
		seenKey[key] = struct{}{}
		seenID[g.MemberID] = struct{}{}
		msg := CanonicalGrantText(s.NetworkID, g.MemberID, g.PeerPublicKey, g.Scope, g.ExpiryUnix)
		if !ed25519.Verify(pub, []byte(msg), g.Signature) {
			return errors.New("admission snapshot: grant signature does not verify")
		}
	}
	return nil
}

// rejectMeshScope matches the VPN client. An empty scope, "*", or any scope
// that contains 0.0.0.0/0 is refused before the signature is checked.
func rejectMeshScope(scope string) error {
	if strings.TrimSpace(scope) == "" || scope == "*" || strings.Contains(scope, "0.0.0.0/0") {
		return errors.New("admission snapshot: scope is not allowed")
	}
	return nil
}

func rejectSecretMaterial(s AdmissionSnapshot) error {
	for _, g := range s.Grants {
		if len(g.PrivateKey) > 0 {
			return errors.New("admission snapshot: grant carries an inner private key")
		}
		if len(g.PreSharedKey) > 0 {
			return errors.New("admission snapshot: field pre_shared_key is not allowed")
		}
		if g.Mnemonic != "" {
			return errors.New("admission snapshot: field mnemonic is not allowed")
		}
	}
	if len(s.PrivateKey) > 0 {
		return errors.New("admission snapshot: field private_key is not allowed")
	}
	if len(s.PreSharedKey) > 0 {
		return errors.New("admission snapshot: field pre_shared_key is not allowed")
	}
	if s.Mnemonic != "" {
		return errors.New("admission snapshot: field mnemonic is not allowed")
	}
	if err := rejectForbiddenJSON(s); err != nil {
		return err
	}
	return nil
}

// rejectForbiddenJSON marshals the snapshot and refuses the named secret
// keys anywhere in that document. Values are not reported.
func rejectForbiddenJSON(s AdmissionSnapshot) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("admission snapshot: %w", err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("admission snapshot: %w", err)
	}
	if name := forbiddenKey(doc); name != "" {
		return fmt.Errorf("admission snapshot: field %s is not allowed", name)
	}
	return nil
}

func forbiddenKey(v any) string {
	switch t := v.(type) {
	case map[string]any:
		for _, name := range []string{"private_key", "pre_shared_key", "mnemonic"} {
			if _, ok := t[name]; ok {
				return name
			}
		}
		for _, child := range t {
			if name := forbiddenKey(child); name != "" {
				return name
			}
		}
	case []any:
		for _, child := range t {
			if name := forbiddenKey(child); name != "" {
				return name
			}
		}
	}
	return ""
}

func cloneAdmission(s AdmissionSnapshot) AdmissionSnapshot {
	out := s
	out.AdmissionPublicKey = append([]byte(nil), s.AdmissionPublicKey...)
	out.PrivateKey = nil
	out.PreSharedKey = nil
	out.Mnemonic = ""
	out.Grants = make([]AdmissionGrant, len(s.Grants))
	for i, g := range s.Grants {
		g.PeerPublicKey = append([]byte(nil), g.PeerPublicKey...)
		g.Signature = append([]byte(nil), g.Signature...)
		g.PrivateKey = nil
		g.PreSharedKey = nil
		g.Mnemonic = ""
		out.Grants[i] = g
	}
	return out
}
