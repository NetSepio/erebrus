package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestAllocateIPSkipsReservedAndDotBroadcast(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "alloc.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	p, err := st.UpsertPeer(ctx, &Peer{
		ID: "a", Name: "a", WGPublicKey: "k1", Enabled: true,
	}, "100.64.0.1/24", GeneratedCreds{ProxyUUID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.WGAllowedIP != "100.64.0.2/32" {
		t.Fatalf("first alloc = %s", p.WGAllowedIP)
	}
}

// ND-17: a full pool takes the address of the peer that expired longest ago.
func TestAllocateReclaimsExpiredAddress(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "alloc.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	const subnet = "100.64.0.1/28" // .2 – .14: 13 addresses
	now := time.Now().Unix()
	for i := 0; i < 13; i++ {
		exp := int64(0)
		switch i {
		case 4:
			exp = now - 3600 // expired an hour ago
		case 7:
			exp = now - 60 // expired a minute ago
		}
		if _, err := st.db.Exec(`INSERT INTO peers(id,name,wg_public_key,wg_allowed_ip,wg_preshared_key,proxy_uuid,enabled,created_at,updated_at,expires_at)
			VALUES(?,?,?,?,?,?,1,1,1,?)`, fmt.Sprintf("p%d", i), "n", fmt.Sprintf("k%d", i), fmt.Sprintf("100.64.0.%d/32", i+2), "", fmt.Sprintf("u%d", i), exp); err != nil {
			t.Fatal(err)
		}
	}
	p, err := st.UpsertPeer(ctx, &Peer{ID: "new", WGPublicKey: "k-new", Enabled: true}, subnet, GeneratedCreds{ProxyUUID: "u-new"})
	if err != nil {
		t.Fatalf("full pool with expired peers: %v", err)
	}
	if p.WGAllowedIP != "100.64.0.6/32" {
		t.Fatalf("reclaimed %s, want the address of the longest-expired peer", p.WGAllowedIP)
	}
	if _, err := st.GetPeer(ctx, "p4"); err != ErrNotFound {
		t.Fatalf("expired row kept: %v", err)
	}
	if _, err := st.UpsertPeer(ctx, &Peer{ID: "new2", WGPublicKey: "k-new2", Enabled: true}, subnet, GeneratedCreds{ProxyUUID: "u-new2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertPeer(ctx, &Peer{ID: "new3", WGPublicKey: "k-new3", Enabled: true}, subnet, GeneratedCreds{ProxyUUID: "u-new3"}); err != ErrSubnetExhausted {
		t.Fatalf("pool without expired peers: %v", err)
	}
}
