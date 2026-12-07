package pq

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/NetSepio/erebrus/internal/store"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Cross-repo vector: the gateway verifies the same values
// (erebrus-gateway internal/nodehub). The age identity is a test value only.
const (
	vectorSeedHex   = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	vectorNodeID    = "12D3KooWJ1TsijH7H5F74hfAD5XishQz3sxrmAtVY37GtNd9CqYf"
	vectorWGPub     = "wOLuwnTGzkkCC1WiV2t5HpJ56FftZyXTK0WnWxSDFkI="
	vectorIdentity  = "AGE-SECRET-KEY-PQ-1T4LLWHCW4HF4DTJM9NH7PJNWNVCVJ20JVYSZR98SU6GGY3KEW7XS5TM9ES"
	vectorRcptSHA   = "b5b5522d67198d354dc1cf4dc2875dae0da2ceb40270ea64218ccfd04f75830a"
	vectorSignature = "Nci8X9UsTJotDAN16dQB43lA8mdLlzmpI2FrsH+xNMdNJIYirGXv+M3HhHRi3LBddJI1LvrhEjJUtA2NjYQGCA=="
)

func TestSignatureVector(t *testing.T) {
	seed, _ := hex.DecodeString(vectorSeedHex)
	priv, err := crypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(priv)
	if err != nil || id.String() != vectorNodeID {
		t.Fatalf("peer id = %s, %v", id, err)
	}
	ident, err := age.ParseHybridIdentity(vectorIdentity)
	if err != nil {
		t.Fatal(err)
	}
	rcpt := ident.Recipient().String()
	if sum := sha256.Sum256([]byte(rcpt)); hex.EncodeToString(sum[:]) != vectorRcptSHA || !strings.HasPrefix(rcpt, "age1pq1") {
		t.Fatal("recipient does not match the vector")
	}
	sig, err := SignRecipient(priv, vectorNodeID, vectorWGPub, rcpt)
	if err != nil || sig != vectorSignature {
		t.Fatalf("signature = %s, %v", sig, err)
	}
	if !VerifyRecipient(vectorNodeID, vectorWGPub, rcpt, sig) {
		t.Fatal("vector does not verify")
	}
	for name, args := range map[string][4]string{
		"other wg key":    {vectorNodeID, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", rcpt, sig},
		"other recipient": {vectorNodeID, vectorWGPub, rcpt + "x", sig},
		"other node":      {"12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK", vectorWGPub, rcpt, sig},
		"bad base64":      {vectorNodeID, vectorWGPub, rcpt, "%%%"},
	} {
		if VerifyRecipient(args[0], args[1], args[2], args[3]) {
			t.Errorf("%s verified", name)
		}
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestKeyringSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "node.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	k, err := Load(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	first := k.Recipient()
	if !strings.HasPrefix(first, "age1pq1") {
		t.Fatalf("recipient %q", first[:10])
	}
	_ = st.Close()
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	k, err = Load(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if k.Recipient() != first {
		t.Fatal("identity changed across restart")
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

type payload struct {
	V                 int    `json:"v"`
	PSK               string `json:"psk"`
	ClientWGPublicKey string `json:"client_wg_public_key"`
	NodeWGPublicKey   string `json:"node_wg_public_key"`
	NodeID            string `json:"node_id"`
	Exp               int64  `json:"exp"`
}

func seal(t *testing.T, recipient string, plaintext []byte) string {
	t.Helper()
	r, err := age.ParseHybridRecipient(recipient)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plaintext); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func randKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOpenPSK(t *testing.T) {
	ctx := context.Background()
	clk := &clock{t: time.Unix(1_765_584_000, 0)}
	k, err := load(ctx, openStore(t), clk.now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	clientPub, nodePub, psk := randKey(t), randKey(t), randKey(t)
	bind := Binding{ClientWGPublicKey: clientPub, NodeWGPublicKey: nodePub, NodeID: vectorNodeID}
	good := payload{V: 1, PSK: psk, ClientWGPublicKey: clientPub, NodeWGPublicKey: nodePub, NodeID: vectorNodeID, Exp: clk.t.Unix() + 300}
	with := func(edit func(*payload)) []byte {
		p := good
		edit(&p)
		return mustJSON(t, p)
	}

	valid := seal(t, k.Recipient(), mustJSON(t, good))
	if len(valid) > MaxSealedLen {
		t.Fatalf("a real sealed PSK is %d bytes base64, over the %d cap", len(valid), MaxSealedLen)
	}
	t.Logf("sealed PSK size: %d bytes base64", len(valid))
	got, err := k.OpenPSK(valid, bind)
	if err != nil || got != psk {
		t.Fatalf("valid sealed PSK rejected: %v", err)
	}

	cases := []struct {
		name   string
		sealed string
		want   error
	}{
		{"wrong recipient", seal(t, other.Recipient().String(), mustJSON(t, good)), ErrSealedRecipient},
		{"wrong client key", seal(t, k.Recipient(), with(func(p *payload) { p.ClientWGPublicKey = randKey(t) })), ErrSealedBinding},
		{"wrong node key", seal(t, k.Recipient(), with(func(p *payload) { p.NodeWGPublicKey = randKey(t) })), ErrSealedBinding},
		{"wrong node id", seal(t, k.Recipient(), with(func(p *payload) { p.NodeID = "12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK" })), ErrSealedBinding},
		{"expired", seal(t, k.Recipient(), with(func(p *payload) { p.Exp = clk.t.Unix() })), ErrSealedExpiry},
		{"far future exp", seal(t, k.Recipient(), with(func(p *payload) { p.Exp = clk.t.Unix() + 601 })), ErrSealedExpiry},
		{"short psk", seal(t, k.Recipient(), with(func(p *payload) { p.PSK = base64.StdEncoding.EncodeToString(make([]byte, 16)) })), ErrSealedPayload},
		{"zero psk", seal(t, k.Recipient(), with(func(p *payload) { p.PSK = base64.StdEncoding.EncodeToString(make([]byte, 32)) })), ErrSealedPayload},
		{"version 2", seal(t, k.Recipient(), with(func(p *payload) { p.V = 2 })), ErrSealedPayload},
		{"trailing data", seal(t, k.Recipient(), append(mustJSON(t, good), []byte(`{}`)...)), ErrSealedPayload},
		{"unknown field", seal(t, k.Recipient(), []byte(strings.Replace(string(mustJSON(t, good)), `{`, `{"extra":1,`, 1))), ErrSealedPayload},
		{"duplicate field", seal(t, k.Recipient(), []byte(strings.Replace(string(mustJSON(t, good)), `{`, `{"v":1,`, 1))), ErrSealedPayload},
		{"wrong field case", seal(t, k.Recipient(), []byte(strings.Replace(string(mustJSON(t, good)), `"psk"`, `"PSK"`, 1))), ErrSealedPayload},
		{"missing field", seal(t, k.Recipient(), []byte(strings.Replace(string(mustJSON(t, good)), `"v":1,`, ``, 1))), ErrSealedPayload},
		{"oversize plaintext", seal(t, k.Recipient(), append(mustJSON(t, good), bytes.Repeat([]byte(" "), maxPlaintext)...)), ErrSealedSize},
		{"oversize blob", strings.Repeat("A", MaxSealedLen+4), ErrSealedSize},
		{"not base64", "not base64!", ErrSealedEncoding},
		{"noncanonical base64", valid + "\n", ErrSealedEncoding},
		{"empty", "", ErrSealedSize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := k.OpenPSK(tc.sealed, bind); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// Whitespace after the object is not trailing data.
	if _, err := k.OpenPSK(seal(t, k.Recipient(), append(mustJSON(t, good), '\n')), bind); err != nil {
		t.Fatalf("trailing newline rejected: %v", err)
	}
	// The errors name no key material.
	for _, e := range []error{ErrSealedSize, ErrSealedEncoding, ErrSealedRecipient, ErrSealedPayload, ErrSealedBinding, ErrSealedExpiry} {
		if strings.Contains(e.Error(), psk) {
			t.Fatal("error contains the PSK")
		}
	}
}

func TestSoleRecipientRejectsAdditionalStanzas(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	stanzas, err := id.Recipient().Wrap(make([]byte, 16))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (soleRecipient{id}).Unwrap(append(stanzas, &age.Stanza{})); !errors.Is(err, ErrSealedRecipient) {
		t.Fatalf("additional stanza: got %v, want ErrSealedRecipient", err)
	}
}

func TestRotationGrace(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	clk := &clock{t: time.Unix(1_765_584_000, 0)}
	k, err := load(ctx, st, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	oldRcpt := k.Recipient()
	clientPub, nodePub := randKey(t), randKey(t)
	bind := Binding{ClientWGPublicKey: clientPub, NodeWGPublicKey: nodePub, NodeID: vectorNodeID}
	sealAt := func(rcpt string) string {
		return seal(t, rcpt, mustJSON(t, payload{V: 1, PSK: randKey(t), ClientWGPublicKey: clientPub,
			NodeWGPublicKey: nodePub, NodeID: vectorNodeID, Exp: clk.t.Unix() + 300}))
	}

	clk.t = clk.t.Add(RotateEvery - time.Minute)
	if rotated, err := k.Maintain(ctx); err != nil || rotated {
		t.Fatalf("rotated early: %v %v", rotated, err)
	}
	clk.t = clk.t.Add(time.Minute)
	if rotated, err := k.Maintain(ctx); err != nil || !rotated {
		t.Fatalf("did not rotate: %v %v", rotated, err)
	}
	if k.Recipient() == oldRcpt {
		t.Fatal("recipient unchanged after rotation")
	}
	if _, err := k.OpenPSK(sealAt(oldRcpt), bind); err != nil {
		t.Fatalf("previous recipient rejected inside grace: %v", err)
	}
	if _, err := k.OpenPSK(sealAt(k.Recipient()), bind); err != nil {
		t.Fatalf("current recipient rejected: %v", err)
	}

	// A restart inside the grace window keeps the previous identity.
	reloaded, err := load(ctx, st, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.OpenPSK(sealAt(oldRcpt), bind); err != nil {
		t.Fatalf("previous recipient lost on restart: %v", err)
	}

	clk.t = clk.t.Add(Grace)
	if _, err := k.OpenPSK(sealAt(oldRcpt), bind); !errors.Is(err, ErrSealedRecipient) {
		t.Fatalf("previous recipient accepted after grace: %v", err)
	}
	if _, err := k.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.GetSetting(ctx, keyPrevious); v != "" {
		t.Fatal("previous identity not deleted after grace")
	}
}

func TestCapabilityCarriesNoSecret(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	k, err := Load(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := hex.DecodeString(vectorSeedHex)
	priv, _ := crypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(seed))
	a := &Advertiser{Keys: k, Priv: priv, NodeID: vectorNodeID, WGPublicKey: func() string { return vectorWGPub }, SPKISHA256: strings.Repeat("ab", 32)}
	c := a.Capability()
	if c == nil || c.V != 1 || c.PSKRecipient != k.Recipient() || c.APITLSSPKISHA256 == "" {
		t.Fatalf("capability = %+v", c)
	}
	if !VerifyRecipient(vectorNodeID, vectorWGPub, c.PSKRecipient, c.PSKRecipientSig) {
		t.Fatal("advertised signature does not verify")
	}
	secret, _ := st.GetSetting(ctx, keyIdentity)
	if b := mustJSON(t, c); secret == "" || bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte("AGE-SECRET-KEY")) {
		t.Fatal("capability exposes the identity")
	}

	// Pin only: no keyring.
	if c := (&Advertiser{SPKISHA256: "ab"}).Capability(); c == nil || c.PSKRecipient != "" || c.PSKRecipientSig != "" {
		t.Fatalf("pin-only capability = %+v", c)
	}
	// Nothing to advertise.
	if c := (&Advertiser{}).Capability(); c != nil {
		t.Fatalf("empty advertiser = %+v", c)
	}
	// No WireGuard key yet: no recipient, since the signature would not bind it.
	if c := (&Advertiser{Keys: k, Priv: priv, NodeID: vectorNodeID, WGPublicKey: func() string { return "" }}).Capability(); c != nil {
		t.Fatalf("capability without wg key = %+v", c)
	}
}
