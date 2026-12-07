package pq

import (
	"encoding/base64"
	"errors"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/crypto/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

// signingDomain prefixes every signed recipient so the signature cannot be
// replayed as any other Erebrus message.
const signingDomain = "erebrus-pq-v1\n"

// SigningMessage is the exact byte string the node signs (contract C1).
func SigningMessage(nodeID, nodeWGPublicKey, recipient string) []byte {
	return []byte(signingDomain + nodeID + "\n" + nodeWGPublicKey + "\n" + recipient)
}

// SignRecipient signs the recipient with the node's libp2p identity key and
// returns standard base64 with padding. The key must be Ed25519, whose libp2p
// Sign is plain Ed25519 over the message.
func SignRecipient(priv crypto.PrivKey, nodeID, nodeWGPublicKey, recipient string) (string, error) {
	if priv == nil || priv.Type() != pb.KeyType_Ed25519 {
		return "", errors.New("node identity key is not Ed25519")
	}
	sig, err := priv.Sign(SigningMessage(nodeID, nodeWGPublicKey, recipient))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyRecipient checks a recipient signature against the Ed25519 key
// embedded in nodeID, the check the gateway and clients make.
func VerifyRecipient(nodeID, nodeWGPublicKey, recipient, sigB64 string) bool {
	id, err := peer.Decode(nodeID)
	if err != nil {
		return false
	}
	pub, err := id.ExtractPublicKey()
	if err != nil || pub.Type() != pb.KeyType_Ed25519 {
		return false
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(sigB64)
	if err != nil {
		return false
	}
	ok, err := pub.Verify(SigningMessage(nodeID, nodeWGPublicKey, recipient), sig)
	return err == nil && ok
}
