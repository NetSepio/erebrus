package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// Migrations run on every boot. psk_sealed must be added to an existing
// database once and survive later boots.
func TestPSKSealedColumnAddedOnceAndKept(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "node.db")

	// A database as an older node left it: base schema and one legacy peer.
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	base, err := migrationsFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(string(base)); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO peers(id,name,wg_public_key,wg_allowed_ip,wg_preshared_key,proxy_uuid,created_at,updated_at)
		VALUES('legacy','old','pub-legacy','10.0.0.2/32','psk','uuid-legacy',1,1)`); err != nil {
		t.Fatal(err)
	}
	_ = old.Close()

	for boot := 0; boot < 3; boot++ {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("boot %d: %v", boot, err)
		}
		p, err := st.GetPeer(ctx, "legacy")
		if err != nil || p.PSKSealed || p.WGPresharedKey != "psk" {
			t.Fatalf("boot %d: legacy peer = %+v, %v", boot, p, err)
		}
		if boot == 0 {
			if _, err := st.UpsertPeer(ctx, &Peer{ID: "sealed", Name: "new", WGPublicKey: "pub-sealed", WGPresharedKey: "k", PSKSealed: true, Enabled: true},
				"10.0.0.1/24", GeneratedCreds{ProxyUUID: "uuid-sealed"}); err != nil {
				t.Fatal(err)
			}
		}
		p, err = st.GetPeer(ctx, "sealed")
		if err != nil || !p.PSKSealed {
			t.Fatalf("boot %d: sealed peer = %+v, %v", boot, p, err)
		}
		_ = st.Close()
	}
}

func TestDeleteSettings(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSettings(ctx, map[string]string{"a": "1", "b": "2"}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteSettings(ctx, "a", "missing"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.GetSetting(ctx, "a"); v != "" {
		t.Fatal("a not deleted")
	}
	if v, _ := st.GetSetting(ctx, "b"); v != "2" {
		t.Fatal("b lost")
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// ND-04 (D1): a key reused under a new peer id re-keys the row, so a later
// delete of the new id removes the tunnel and a delete of the old id cannot.
func TestUpsertReusedKeyRekeysRow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	old, err := st.UpsertPeer(ctx, &Peer{ID: "old", Name: "phone", WGPublicKey: "key-a", Enabled: true},
		"100.64.0.1/24", GeneratedCreds{ProxyUUID: "u-old", ProxyPassword: "p-old"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCarrierCredential(ctx, CarrierCredential{Transport: "vless", SecretHash: "h", Active: true, PeerID: "old"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.UpsertPeer(ctx, &Peer{ID: "new", Name: "phone 2", WGPublicKey: "key-a", Enabled: true},
		"100.64.0.1/24", GeneratedCreds{ProxyUUID: "u-new", ProxyPassword: "p-new"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "new" || got.WGAllowedIP != old.WGAllowedIP || got.ProxyUUID != "u-old" || got.Name != "phone 2" {
		t.Fatalf("re-keyed peer = %+v", got)
	}
	if _, err := st.GetPeer(ctx, "old"); err != ErrNotFound {
		t.Fatalf("old id still present: %v", err)
	}
	creds, err := st.ListActiveCarrierCredentials(ctx)
	if err != nil || len(creds) != 1 || creds[0].PeerID != "new" {
		t.Fatalf("carrier credential not moved: %+v, %v", creds, err)
	}

	// Deleting the old id leaves the new client alone.
	if err := st.DeletePeer(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetPeer(ctx, "new"); err != nil {
		t.Fatalf("delete of old id removed the new peer: %v", err)
	}
	// Deleting the new id removes the tunnel.
	if err := st.DeletePeer(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	peers, _ := st.ListPeers(ctx)
	if len(peers) != 0 {
		t.Fatalf("peers left after delete: %d", len(peers))
	}
}

// ND-15: deleted secrets do not stay in free pages.
func TestSecureDeleteEnabled(t *testing.T) {
	st := openTestStore(t)
	var on int
	if err := st.db.QueryRow(`PRAGMA secure_delete`).Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != 1 {
		t.Fatalf("secure_delete = %d", on)
	}
}

// ND-05: padded keys stored before 7f5d0e4 are trimmed once; a row whose
// trimmed key belongs to another row is disabled.
func TestTrimPeerKeys(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	for _, q := range []string{
		`INSERT INTO peers(id,name,wg_public_key,wg_allowed_ip,wg_preshared_key,proxy_uuid,enabled,created_at,updated_at)
		 VALUES('pad','a',' key-a'||char(10),'100.64.0.2/32','psk ','u1',1,1,1)`,
		`INSERT INTO peers(id,name,wg_public_key,wg_allowed_ip,wg_preshared_key,proxy_uuid,enabled,created_at,updated_at)
		 VALUES('clean','b','key-b','100.64.0.3/32','','u2',1,1,1)`,
		`INSERT INTO peers(id,name,wg_public_key,wg_allowed_ip,wg_preshared_key,proxy_uuid,enabled,created_at,updated_at)
		 VALUES('dup','c','key-b ','100.64.0.4/32','','u3',1,1,1)`,
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	changed, err := st.TrimPeerKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 2 {
		t.Fatalf("changed = %v", changed)
	}
	p, _ := st.GetPeer(ctx, "pad")
	if p.WGPublicKey != "key-a" || p.WGPresharedKey != "psk" || !p.Enabled {
		t.Fatalf("pad = %+v", p)
	}
	d, _ := st.GetPeer(ctx, "dup")
	if d.Enabled {
		t.Fatal("colliding row not disabled")
	}
	// Later boots have nothing left to do: the disabled duplicate keeps its
	// padding, which is harmless while it is off.
	if again, err := st.TrimPeerKeys(ctx); err != nil || len(again) != 0 {
		t.Fatalf("second pass = %v, %v", again, err)
	}
}

func TestDisablePeers(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if _, err := st.UpsertPeer(ctx, &Peer{ID: "a", WGPublicKey: "k", Enabled: true}, "100.64.0.1/24", GeneratedCreds{ProxyUUID: "u"}); err != nil {
		t.Fatal(err)
	}
	if err := st.DisablePeers(ctx, []string{"a", "missing"}); err != nil {
		t.Fatal(err)
	}
	p, _ := st.GetPeer(ctx, "a")
	if p.Enabled || p.WGSynced {
		t.Fatalf("peer = %+v", p)
	}
	// Provisioning it again turns it back on.
	p, err := st.UpsertPeer(ctx, &Peer{ID: "a", WGPublicKey: "k", Enabled: true}, "100.64.0.1/24", GeneratedCreds{ProxyUUID: "u2"})
	if err != nil || !p.Enabled {
		t.Fatalf("re-provision = %+v, %v", p, err)
	}
}
