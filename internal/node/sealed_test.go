package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/NetSepio/erebrus/internal/api"
	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/pq"
	"github.com/NetSepio/erebrus/internal/stealth"
	"github.com/NetSepio/erebrus/internal/store"
	"github.com/NetSepio/erebrus/internal/wg"
	"github.com/libp2p/go-libp2p/core/crypto"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const testNodeID = "12D3KooWJ1TsijH7H5F74hfAD5XishQz3sxrmAtVY37GtNd9CqYf"

// fakeWG records the peer set the service hands to the kernel.
type fakeWG struct {
	mu       sync.Mutex
	peers    []*store.Peer
	syncFail error // when set, SyncPeers fails as the kernel would
}

func (f *fakeWG) BringUp(string, string) error { return nil }
func (f *fakeWG) SyncPeers(_ string, peers []*store.Peer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.syncFail != nil {
		return f.syncFail
	}
	// Parse keys as the kernel sync does: one bad key fails the whole sync.
	for _, p := range peers {
		if _, err := wgtypes.ParseKey(p.WGPublicKey); err != nil {
			return err
		}
		if p.WGPresharedKey != "" {
			if _, err := wgtypes.ParseKey(p.WGPresharedKey); err != nil {
				return err
			}
		}
	}
	f.peers = peers
	return nil
}

func (f *fakeWG) failSync(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncFail = err
}
func (f *fakeWG) Stats(string) (wg.DeviceStats, error)            { return wg.DeviceStats{}, nil }
func (f *fakeWG) PeerTransfers(string) ([]wg.PeerTransfer, error) { return nil, nil }

func (f *fakeWG) installedPSK(pub string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.peers {
		if p.WGPublicKey == pub {
			return p.WGPresharedKey, true
		}
	}
	return "", false
}

type sealedFixture struct {
	svc  *Service
	st   *store.Store
	keys *pq.Keyring
	ctrl *fakeWG
	cfg  *config.Config
}

func newSealedFixture(t *testing.T) *sealedFixture {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		RunType: "debug", EnableStealth: true,
		WGInterface: "wg0", WGConfDir: t.TempDir(), WGIPv4Subnet: "10.0.0.1/24",
		WGEndpointHost: "203.0.113.10", WGEndpointPort: "51820",
	}
	ctrl := &fakeWG{}
	wgm := wg.New(cfg, st, ctrl)
	if err := wgm.Init(ctx); err != nil {
		t.Fatal(err)
	}
	carrier := stealth.New(cfg, st)
	if err := carrier.Init(ctx); err != nil {
		t.Fatal(err)
	}
	keys, err := pq.Load(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(cfg, st, wgm, carrier, nil)
	svc.SetPQ(keys, testNodeID)
	return &sealedFixture{svc: svc, st: st, keys: keys, ctrl: ctrl, cfg: cfg}
}

func newKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func sealTo(t *testing.T, recipient string, plaintext []byte) string {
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
	_, _ = w.Write(plaintext)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// sealedBody is the C2 plaintext.
func sealedBody(t *testing.T, psk, clientPub, nodePub, nodeID string, exp int64) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"v": 1, "psk": psk, "client_wg_public_key": clientPub,
		"node_wg_public_key": nodePub, "node_id": nodeID, "exp": exp,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSealedPSKInstallsAndIsNeverReturned(t *testing.T) {
	f := newSealedFixture(t)
	ctx := t.Context()
	clientPub, psk := newKey(t), newKey(t)
	sealed := sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, f.svc.wg.ServerPublicKey(), testNodeID, time.Now().Add(5*time.Minute).Unix()))

	bundle, err := f.svc.UpsertPeer(ctx, "peer-sealed", api.PeerRequest{Name: "phone", WGPublicKey: clientPub, WGPSKSealed: sealed})
	if err != nil {
		t.Fatalf("sealed upsert: %v", err)
	}
	if got, ok := f.ctrl.installedPSK(clientPub); !ok || got != psk {
		t.Fatal("sealed PSK not installed in the WireGuard peer config")
	}
	stored, err := f.st.GetPeer(ctx, "peer-sealed")
	if err != nil || !stored.PSKSealed || stored.WGPresharedKey != psk {
		t.Fatalf("stored peer = %+v, %v", stored, err)
	}
	creds, err := f.svc.Credentials(ctx, "peer-sealed")
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*api.CredentialBundle{"upsert": bundle, "credentials": creds} {
		raw, _ := json.Marshal(b)
		if bytes.Contains(raw, []byte(psk)) || strings.Contains(b.WireGuard.ClientConf, "PresharedKey") {
			t.Fatalf("%s bundle returned the sealed PSK", name)
		}
		if b.WireGuard.PSKMode != api.PSKModeSealed || !bytes.Contains(raw, []byte(`"psk_mode":"sealed"`)) {
			t.Fatalf("%s bundle missing psk_mode", name)
		}
		if b.SingboxProfile == nil {
			t.Fatalf("%s bundle has no sing-box profile to check", name)
		}
	}
	peers, _ := f.st.ListPeers(ctx)
	if n := countSealedPeers(peers, time.Now()); n != 1 {
		t.Fatalf("wg_peers_pq = %d", n)
	}

	// Re-provisioning the same peer without a sealed PSK makes it classical.
	if _, err := f.svc.UpsertPeer(ctx, "peer-sealed", api.PeerRequest{Name: "phone", WGPublicKey: clientPub}); err != nil {
		t.Fatal(err)
	}
	peers, _ = f.st.ListPeers(ctx)
	if n := countSealedPeers(peers, time.Now()); n != 0 {
		t.Fatalf("wg_peers_pq after downgrade = %d", n)
	}
}

func TestSealedPSKRejections(t *testing.T) {
	f := newSealedFixture(t)
	ctx := t.Context()
	nodePub := f.svc.wg.ServerPublicKey()
	clientPub, psk := newKey(t), newKey(t)
	soon := time.Now().Add(5 * time.Minute).Unix()
	other, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	good := sealedBody(t, psk, clientPub, nodePub, testNodeID, soon)
	cases := []struct {
		name string
		req  api.PeerRequest
	}{
		{"wrong recipient", api.PeerRequest{WGPSKSealed: sealTo(t, other.Recipient().String(), good)}},
		{"wrong client key", api.PeerRequest{WGPSKSealed: sealTo(t, f.keys.Recipient(), sealedBody(t, psk, newKey(t), nodePub, testNodeID, soon))}},
		{"wrong node key", api.PeerRequest{WGPSKSealed: sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, newKey(t), testNodeID, soon))}},
		{"wrong node id", api.PeerRequest{WGPSKSealed: sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, nodePub, "12D3KooWQYhTNQdmr3ArTeo5gCtJ8m1bbb73Bb4Q4xxK9zMrf1nK", soon))}},
		{"expired", api.PeerRequest{WGPSKSealed: sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, nodePub, testNodeID, time.Now().Add(-time.Second).Unix()))}},
		{"far-future exp", api.PeerRequest{WGPSKSealed: sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, nodePub, testNodeID, time.Now().Add(11*time.Minute).Unix()))}},
		{"oversize", api.PeerRequest{WGPSKSealed: strings.Repeat("A", pq.MaxSealedLen+4)}},
		{"trailing data", api.PeerRequest{WGPSKSealed: sealTo(t, f.keys.Recipient(), append(append([]byte{}, good...), "garbage"...))}},
		{"both fields set", api.PeerRequest{WGPresharedKey: newKey(t), WGPSKSealed: sealTo(t, f.keys.Recipient(), good)}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Name, tc.req.WGPublicKey = "phone", clientPub
			id := "rejected-" + string(rune('a'+i))
			if _, err := f.svc.UpsertPeer(ctx, id, tc.req); err == nil {
				t.Fatal("accepted")
			} else if strings.Contains(err.Error(), psk) {
				t.Fatal("error names the PSK")
			}
			if _, err := f.st.GetPeer(ctx, id); !errors.Is(err, store.ErrNotFound) {
				t.Fatal("rejected peer was stored")
			}
		})
	}

	// A node without a PQ identity refuses sealed PSKs.
	bare := New(f.cfg, f.st, f.svc.wg, nil, nil)
	if _, err := bare.UpsertPeer(ctx, "no-pq", api.PeerRequest{Name: "phone", WGPublicKey: clientPub, WGPSKSealed: sealTo(t, f.keys.Recipient(), good)}); err == nil {
		t.Fatal("node without PQ identity accepted a sealed PSK")
	}
}

func TestLegacyAndNoPSKPeersUnchanged(t *testing.T) {
	f := newSealedFixture(t)
	ctx := t.Context()
	legacyPub, legacyPSK := newKey(t), newKey(t)
	b, err := f.svc.UpsertPeer(ctx, "legacy", api.PeerRequest{Name: "laptop", WGPublicKey: legacyPub, WGPresharedKey: legacyPSK})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(b)
	if !strings.Contains(b.WireGuard.ClientConf, "PresharedKey = "+legacyPSK) || bytes.Contains(raw, []byte("psk_mode")) {
		t.Fatalf("legacy bundle changed: %s", b.WireGuard.ClientConf)
	}
	b, err = f.svc.UpsertPeer(ctx, "plain", api.PeerRequest{Name: "tablet", WGPublicKey: newKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(b)
	if strings.Contains(b.WireGuard.ClientConf, "PresharedKey") || bytes.Contains(raw, []byte("psk_mode")) {
		t.Fatal("no-PSK bundle changed")
	}
	peers, _ := f.st.ListPeers(ctx)
	if n := countSealedPeers(peers, time.Now()); n != 0 {
		t.Fatalf("wg_peers_pq = %d", n)
	}
}

// TestSealedPSKNeverInResponsesOrLogs drives the HTTP API and scans every
// response body and every log line for the PSK.
func TestSealedPSKNeverInResponsesOrLogs(t *testing.T) {
	f := newSealedFixture(t)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	srv := httptest.NewServer(api.NewServer(f.cfg, f.svc, api.Identity{PeerID: testNodeID}).Router())
	defer srv.Close()
	call := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, _ := http.NewRequestWithContext(context.Background(), method, srv.URL+path, rdr)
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
	clientPub, psk := newKey(t), newKey(t)
	soon := time.Now().Add(5 * time.Minute).Unix()
	var bodies [][]byte

	code, body := call(http.MethodPut, "/api/v2/peers/p1", map[string]string{
		"name": "phone", "wg_public_key": clientPub,
		"wg_psk_sealed": sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, nodePub, testNodeID, soon)),
	})
	if code != http.StatusOK {
		t.Fatalf("sealed PUT = %d %s", code, body)
	}
	bodies = append(bodies, body)
	code, body = call(http.MethodGet, "/api/v2/peers/p1/credentials", nil)
	if code != http.StatusOK {
		t.Fatalf("credentials = %d", code)
	}
	bodies = append(bodies, body)
	// A rejected seal: generic error to the caller, cause in the log.
	code, body = call(http.MethodPut, "/api/v2/peers/p2", map[string]string{
		"name": "phone", "wg_public_key": clientPub,
		"wg_psk_sealed": sealTo(t, f.keys.Recipient(), sealedBody(t, psk, clientPub, nodePub, "someone-else", soon)),
	})
	if code != http.StatusBadRequest || !bytes.Contains(body, []byte("could not provision peer")) {
		t.Fatalf("rejected PUT = %d %s", code, body)
	}
	bodies = append(bodies, body)
	code, body = call(http.MethodGet, "/api/v2/status", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	bodies = append(bodies, body)

	pskBytes, _ := base64.StdEncoding.DecodeString(psk)
	for i, b := range bodies {
		if bytes.Contains(b, []byte(psk)) || bytes.Contains(b, pskBytes) {
			t.Fatalf("response %d contains the PSK", i)
		}
	}
	if bytes.Contains(logs.Bytes(), []byte(psk)) || bytes.Contains(logs.Bytes(), []byte("AGE-SECRET-KEY")) {
		t.Fatal("log output contains key material")
	}
	if !bytes.Contains(logs.Bytes(), []byte(pq.ErrSealedBinding.Error())) {
		t.Fatalf("rejection cause not logged: %s", logs.String())
	}
}

func TestHelloAndHeartbeatCarryPQ(t *testing.T) {
	f := newSealedFixture(t)
	ctx := t.Context()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	priv, err := crypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		t.Fatal(err)
	}
	pin := strings.Repeat("ab", 32)
	bridge := &GatewayBridge{svc: f.svc, peerID: testNodeID, status: "online"}
	bridge.SetPQ(&pq.Advertiser{Keys: f.keys, Priv: priv, NodeID: testNodeID, WGPublicKey: f.svc.wg.ServerPublicKey, SPKISHA256: pin})

	h := bridge.BuildHello(testNodeID)
	c := h.Capabilities.PQ
	if c == nil || c.V != 1 || c.PSKRecipient != f.keys.Recipient() || c.APITLSSPKISHA256 != pin {
		t.Fatalf("hello pq = %+v", c)
	}
	if !pq.VerifyRecipient(testNodeID, h.Endpoints.WireGuard.PublicKey, c.PSKRecipient, c.PSKRecipientSig) {
		t.Fatal("hello signature does not verify against node_id and the advertised WireGuard key")
	}
	raw, _ := json.Marshal(h)
	if bytes.Contains(raw, []byte("AGE-SECRET-KEY")) {
		t.Fatal("hello exposes the PQ identity")
	}

	clientPub := newKey(t)
	sealed := sealTo(t, f.keys.Recipient(), sealedBody(t, newKey(t), clientPub, f.svc.wg.ServerPublicKey(), testNodeID, time.Now().Add(time.Minute).Unix()))
	if _, err := f.svc.UpsertPeer(ctx, "pq-1", api.PeerRequest{Name: "a", WGPublicKey: clientPub, WGPSKSealed: sealed}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UpsertPeer(ctx, "plain-1", api.PeerRequest{Name: "b", WGPublicKey: newKey(t)}); err != nil {
		t.Fatal(err)
	}
	if hb := bridge.BuildHeartbeat("online"); hb.Load.WGPeersPQ == nil || *hb.Load.WGPeersPQ != 1 || hb.Load.WGPeersRegistered != 2 {
		t.Fatalf("heartbeat load = %+v", hb.Load)
	}
}

func TestFailedSealedUpdateWithholdsCredentialsUntilApplied(t *testing.T) {
	f := newSealedFixture(t)
	ctx := t.Context()
	pub := newKey(t)
	if _, err := f.svc.UpsertPeer(ctx, "existing", api.PeerRequest{Name: "phone", WGPublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	psk := newKey(t)
	sealed := sealTo(t, f.keys.Recipient(), sealedBody(t, psk, pub, f.svc.wg.ServerPublicKey(), testNodeID, time.Now().Add(time.Minute).Unix()))
	f.ctrl.failSync(errors.New("test sync failure"))
	if bundle, err := f.svc.UpsertPeer(ctx, "existing", api.PeerRequest{Name: "phone", WGPublicKey: pub, WGPSKSealed: sealed}); err == nil || bundle != nil {
		t.Fatal("failed sync returned a bundle or succeeded")
	}
	if got, ok := f.ctrl.installedPSK(pub); !ok || got != "" {
		t.Fatal("live peer changed after failed sync")
	}
	router := api.NewServer(f.cfg, f.svc, api.Identity{}).Router()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/peers/existing/credentials", nil))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), psk) {
		t.Fatal("pending peer credentials were not withheld")
	}
	bridge := &GatewayBridge{svc: f.svc}
	if count := bridge.BuildHeartbeat("online").Load.WGPeersPQ; count == nil || *count != 0 {
		t.Fatal("pending peer counted as PQ")
	}
	f.ctrl.failSync(nil)
	// Another successful reconciliation also installs the pending change.
	if err := f.svc.DeletePeer(ctx, "absent"); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.ctrl.installedPSK(pub); !ok || got != psk {
		t.Fatal("retry did not install desired PSK")
	}
	if b, err := f.svc.Credentials(ctx, "existing"); err != nil || b.WireGuard.PSKMode != api.PSKModeSealed {
		t.Fatal("confirmed peer credentials unavailable")
	}
	if count := bridge.BuildHeartbeat("online").Load.WGPeersPQ; count == nil || *count != 1 {
		t.Fatal("confirmed peer missing from heartbeat")
	}
}
