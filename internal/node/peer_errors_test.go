package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/api"
	"github.com/NetSepio/erebrus/internal/gatewayauth"
	"github.com/vk-rv/pvx"
)

// TestPeerUpsertStatusSeparatesRefusalFromFailure pins the status the peer
// API gives each kind of failure. The gateway reads a 400 on a sealed upsert
// as "the node refused this PSK" and tells the client PQ_UNAVAILABLE, so a
// 400 must mean the request itself, never a failure on the node.
func TestPeerUpsertStatusSeparatesRefusalFromFailure(t *testing.T) {
	f := newSealedFixture(t)
	srv := httptest.NewServer(api.NewServer(f.cfg, f.svc, api.Identity{PeerID: testNodeID}).Router())
	defer srv.Close()
	put := func(id string, body map[string]string) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, srv.URL+"/api/v2/peers/"+id, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.Bytes()
	}
	nodePub := f.svc.wg.ServerPublicKey()
	soon := time.Now().Add(5 * time.Minute).Unix()
	sealedFor := func(clientPub, nodeID string) string {
		return sealTo(t, f.keys.Recipient(), sealedBody(t, newKey(t), clientPub, nodePub, nodeID, soon))
	}

	// Refusals: the request is at fault. 400.
	clientPub := newKey(t)
	for name, body := range map[string]map[string]string{
		"seal bound to another node": {"name": "phone", "wg_public_key": clientPub, "wg_psk_sealed": sealedFor(clientPub, "someone-else")},
		"seal that is not age":       {"name": "phone", "wg_public_key": clientPub, "wg_psk_sealed": "AAAA"},
		"bad WireGuard key":          {"name": "phone", "wg_public_key": "not-a-key"},
		"bad legacy PSK":             {"name": "phone", "wg_public_key": clientPub, "wg_preshared_key": "short"},
		"line break in the name":     {"name": "two\nlines", "wg_public_key": clientPub},
	} {
		if code, body := put("refused", body); code != http.StatusBadRequest {
			t.Errorf("%s: status %d %s, want 400", name, code, body)
		}
	}

	// Failures: a valid sealed peer the node could not install. 500, so the
	// gateway reports the node, not the PSK.
	f.ctrl.failSync(errors.New("netlink: operation not permitted"))
	clientPub = newKey(t)
	code, body := put("sync-fails", map[string]string{
		"name": "phone", "wg_public_key": clientPub, "wg_psk_sealed": sealedFor(clientPub, testNodeID),
	})
	if code != http.StatusInternalServerError {
		t.Fatalf("WireGuard sync failure on a valid sealed peer: status %d %s, want 500", code, body)
	}
	if bytes.Contains(body, []byte("netlink")) {
		t.Fatalf("internal cause returned to the caller: %s", body)
	}
	f.ctrl.failSync(nil)

	// A store failure is the node's too.
	_ = f.st.Close()
	clientPub = newKey(t)
	if code, body := put("store-fails", map[string]string{
		"name": "phone", "wg_public_key": clientPub, "wg_psk_sealed": sealedFor(clientPub, testNodeID),
	}); code != http.StatusInternalServerError {
		t.Fatalf("store failure on a valid sealed peer: status %d %s, want 500", code, body)
	}
}

// TestPaddedKeysAreStoredTrimmed: the node accepts keys with surrounding
// whitespace, so it must store them trimmed. WireGuard sync parses every
// stored key and one it cannot parse fails the sync for every peer.
func TestPaddedKeysAreStoredTrimmed(t *testing.T) {
	f := newSealedFixture(t)
	ctx := t.Context()
	pub, psk := newKey(t), newKey(t)
	if _, err := f.svc.UpsertPeer(ctx, "padded", api.PeerRequest{
		Name: "laptop", WGPublicKey: " " + pub + "\n", WGPresharedKey: psk + "\n",
	}); err != nil {
		t.Fatalf("padded keys: %v", err)
	}
	peer, err := f.st.GetPeer(ctx, "padded")
	if err != nil {
		t.Fatal(err)
	}
	if peer.WGPublicKey != pub || peer.WGPresharedKey != psk {
		t.Fatalf("stored keys not trimmed: %q %q", peer.WGPublicKey, peer.WGPresharedKey)
	}
	if got, ok := f.ctrl.installedPSK(pub); !ok || got != psk {
		t.Fatal("padded peer not installed")
	}
	// Later peers still sync.
	if _, err := f.svc.UpsertPeer(ctx, "next", api.PeerRequest{Name: "phone", WGPublicKey: newKey(t)}); err != nil {
		t.Fatalf("upsert after a padded peer: %v", err)
	}
	// The same key, padded differently, is the same peer.
	if _, err := f.svc.UpsertPeer(ctx, "padded-again", api.PeerRequest{Name: "laptop", WGPublicKey: pub + " "}); err != nil {
		t.Fatal(err)
	}
	peers, _ := f.st.ListPeers(ctx)
	if len(peers) != 2 {
		t.Fatalf("%d peers stored, want 2 (a padded key re-registered as a new peer)", len(peers))
	}
	// ND-04 (D1): the row moved to the new id, so deleting the new id
	// removes the tunnel and deleting the old one cannot.
	if _, err := f.st.GetPeer(ctx, "padded"); err == nil {
		t.Fatal("old id still holds the key")
	}
	if err := f.svc.DeletePeer(ctx, "padded"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.ctrl.installedPSK(pub); !ok {
		t.Fatal("deleting the old id removed the re-keyed peer")
	}
	if err := f.svc.DeletePeer(ctx, "padded-again"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.ctrl.installedPSK(pub); ok {
		t.Fatal("deleting the new id left the tunnel installed")
	}
}

func TestReleasePeerRoutesRequireTheirSignedPurpose(t *testing.T) {
	f := newSealedFixture(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.RunType, f.cfg.NodeID, f.cfg.NodeKey = "release", testNodeID, "fixture-node-key"
	f.cfg.GatewayPublicKey = hex.EncodeToString(pub)
	router := api.NewServer(f.cfg, f.svc, api.Identity{PeerID: testNodeID}).Router()
	peer := api.PeerRequest{Name: "phone", WGPublicKey: newKey(t)}
	if _, err := f.svc.UpsertPeer(t.Context(), "existing", peer); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}
	routes := []struct {
		method, path, purpose string
		status                int
	}{
		{"GET", "/api/v2/peers", "peer_list", 200},
		{"PUT", "/api/v2/peers/existing", "peer_upsert", 200},
		{"DELETE", "/api/v2/peers/absent", "peer_delete", 204},
		{"GET", "/api/v2/peers/existing/credentials", "peer_credentials", 200},
	}
	for _, route := range routes {
		for _, purpose := range []string{"peer_list", "peer_upsert", "peer_delete", "peer_credentials", "drop_read", ""} {
			now := time.Now()
			exp := now.Add(time.Minute)
			token, err := pvx.NewPV4Public().Sign(pvx.NewAsymmetricSecretKey(priv, pvx.Version4), &gatewayauth.Claims{
				Role: "gateway_call", NodeID: testNodeID, Purpose: purpose,
				RegisteredClaims: pvx.RegisteredClaims{IssuedAt: &now, Expiration: &exp},
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(route.method, route.path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Erebrus-Node-Key", f.cfg.NodeKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			want := http.StatusUnauthorized
			if purpose == route.purpose {
				want = route.status
			}
			if rec.Code != want {
				t.Errorf("%s %s with purpose %q: got %d, want %d", route.method, route.path, purpose, rec.Code, want)
			}
		}
	}
}
