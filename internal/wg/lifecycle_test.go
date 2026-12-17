package wg

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/store"
)

// flakyController fails bring-up a set number of times and can lose the
// device, like a host where wg-quick fails until a module loads.
type flakyController struct {
	recordingController
	mu         sync.Mutex
	failUps    int
	bringUps   int
	deviceGone bool
}

func (f *flakyController) BringUp(string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bringUps++
	if f.failUps > 0 {
		f.failUps--
		return errors.New("RTNETLINK answers: Operation not supported")
	}
	f.deviceGone = false
	return nil
}

func (f *flakyController) Stats(string) (DeviceStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deviceGone {
		return DeviceStats{}, errors.New("no such device")
	}
	return DeviceStats{}, nil
}

func (f *flakyController) ups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bringUps
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ND-01: a failed first bring-up is retried in the background, and Up
// reports the live state instead of the result captured at startup.
func TestRunRetriesFailedBringUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctrl := &flakyController{failUps: 2}
	m := New(testWGConfig(t), testStore(t), ctrl)
	m.retryMin, m.retryMax = time.Millisecond, 5*time.Millisecond
	var upCalls atomic.Int32
	m.SetOnUp(func() { upCalls.Add(1) })

	if err := m.Init(ctx); err == nil {
		t.Fatal("first bring-up should fail")
	}
	if m.Up() {
		t.Fatal("Up after a failed bring-up")
	}
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	waitFor(t, "bring-up retry", m.Up)
	if ctrl.ups() != 3 {
		t.Fatalf("bring-ups = %d, want 3", ctrl.ups())
	}
	waitFor(t, "onUp hook", func() bool { return upCalls.Load() == 1 })
	cancel()
	<-done
}

func TestRunNoticesLostDevice(t *testing.T) {
	ctrl := &flakyController{}
	m := New(testWGConfig(t), testStore(t), ctrl)
	if err := m.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctrl.mu.Lock()
	ctrl.deviceGone = true
	ctrl.mu.Unlock()
	m.tick(t.Context())
	if m.Up() {
		t.Fatal("Up with the device gone")
	}
	if err := m.Init(t.Context()); err != nil || !m.Up() {
		t.Fatalf("bring-up after loss: %v", err)
	}
}

// ND-05: one stored peer that cannot be parsed is quarantined instead of
// failing the sync, and the wg0.conf write, for every other peer.
func TestUnparseablePeerIsQuarantined(t *testing.T) {
	ctx := t.Context()
	st := testStore(t)
	good := mustPeerKey(t).String()
	if _, err := st.UpsertPeer(ctx, &store.Peer{ID: "good", WGPublicKey: good, Enabled: true}, "10.0.0.1/16", store.GeneratedCreds{ProxyUUID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertPeer(ctx, &store.Peer{ID: "bad", WGPublicKey: "not-a-key", Enabled: true}, "10.0.0.1/16", store.GeneratedCreds{ProxyUUID: "u2"}); err != nil {
		t.Fatal(err)
	}
	ctrl := &recordingController{}
	cfg := testWGConfig(t)
	m := New(cfg, st, ctrl)
	var quarantined int
	m.SetQuarantineHook(func(n int) { quarantined += n })
	if err := m.Init(ctx); err != nil {
		t.Fatalf("bring-up with a bad row: %v", err)
	}
	if quarantined != 1 {
		t.Fatalf("quarantined = %d", quarantined)
	}
	bad, _ := st.GetPeer(ctx, "bad")
	if bad.Enabled {
		t.Fatal("bad peer not disabled")
	}
	if err := m.expireOnce(ctx); err != nil {
		t.Fatal(err)
	}
	p := &store.Peer{ID: "next", WGPublicKey: mustPeerKey(t).String(), Enabled: true}
	if _, err := m.UpsertPeer(ctx, p, store.GeneratedCreds{ProxyUUID: "u3"}); err != nil {
		t.Fatalf("provision after quarantine: %v", err)
	}
	if len(ctrl.last) != 2 {
		t.Fatalf("synced peers = %d, want the two good ones", len(ctrl.last))
	}
}

func TestPeerSyncDiffSkipsUnparseablePeer(t *testing.T) {
	good := mustPeerKey(t).String()
	desired := []*store.Peer{
		{ID: "good", WGPublicKey: good, WGAllowedIP: "10.0.0.2/32", Enabled: true},
		{ID: "bad", WGPublicKey: " padded ", WGAllowedIP: "10.0.0.3/32", Enabled: true},
	}
	ops, err := peerSyncDiff(nil, desired)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || !strings.EqualFold(ops[0].PublicKey.String(), good) {
		t.Fatalf("ops = %+v", ops)
	}
}

// ND-06: a batch delete applies WireGuard once.
func TestDeletePeersAppliesOnce(t *testing.T) {
	ctx := t.Context()
	st := testStore(t)
	ctrl := &recordingController{}
	m := New(testWGConfig(t), st, ctrl)
	if err := m.Init(ctx); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i < 5; i++ {
		p := &store.Peer{ID: string(rune('a' + i)), WGPublicKey: mustPeerKey(t).String(), Enabled: true}
		if _, err := m.UpsertPeer(ctx, p, store.GeneratedCreds{ProxyUUID: p.ID}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	before := ctrl.syncs
	if err := m.DeletePeers(ctx, ids[:4]); err != nil {
		t.Fatal(err)
	}
	if ctrl.syncs-before != 1 {
		t.Fatalf("syncs for one batch = %d", ctrl.syncs-before)
	}
	if len(ctrl.last) != 1 {
		t.Fatalf("peers left = %d", len(ctrl.last))
	}
}
