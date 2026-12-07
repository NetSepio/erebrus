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
