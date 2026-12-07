package pq

import (
	"log/slog"
	"sync"

	"github.com/libp2p/go-libp2p/core/crypto"
)

// Capability is the capabilities.pq object (contract C1) sent in hello and
// shown in /api/v2/status. It never contains a secret.
type Capability struct {
	V                int    `json:"v"`
	PSKRecipient     string `json:"psk_recipient,omitempty"`
	PSKRecipientSig  string `json:"psk_recipient_sig,omitempty"`
	APITLSSPKISHA256 string `json:"api_tls_spki_sha256,omitempty"`
}

// Advertiser builds the node's Capability. Any part may be missing: a node
// without a keyring still advertises its API certificate pin, and one without
// a certificate still advertises its recipient.
type Advertiser struct {
	Keys        *Keyring
	Priv        crypto.PrivKey
	NodeID      string
	WGPublicKey func() string
	SPKISHA256  string

	mu     sync.Mutex
	signed string // recipient + "\n" + wg key the cached signature covers
	sig    string
	warned bool
}

// Capability returns the object to advertise, or nil when there is nothing.
func (a *Advertiser) Capability() *Capability {
	if a == nil {
		return nil
	}
	c := &Capability{V: 1, APITLSSPKISHA256: a.SPKISHA256}
	if a.Keys != nil && a.Priv != nil && a.WGPublicKey != nil && a.NodeID != "" {
		recipient, wgPub := a.Keys.Recipient(), a.WGPublicKey()
		if sig := a.signature(recipient, wgPub); wgPub != "" && sig != "" {
			c.PSKRecipient, c.PSKRecipientSig = recipient, sig
		}
	}
	if c.PSKRecipient == "" && c.APITLSSPKISHA256 == "" {
		return nil
	}
	return c
}

// signature signs once per recipient and WireGuard key pair.
func (a *Advertiser) signature(recipient, wgPub string) string {
	if wgPub == "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	covered := recipient + "\n" + wgPub
	if a.signed == covered {
		return a.sig
	}
	sig, err := SignRecipient(a.Priv, a.NodeID, wgPub, recipient)
	if err != nil {
		if !a.warned {
			slog.Warn("PQ recipient not advertised", "err", err)
			a.warned = true
		}
		return ""
	}
	a.signed, a.sig = covered, sig
	return sig
}
