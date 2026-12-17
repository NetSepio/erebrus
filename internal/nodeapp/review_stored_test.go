package nodeapp

import (
	"context"
	"errors"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"testing"
)

func TestReviewCachedObservation(t *testing.T) {
	cfg, st := minimalEnv(t), testStore(t)
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		return gatewayclient.WhoamiResult{IP: "203.0.113.5"}, nil
	})
	if err := deriveSettings(t.Context(), cfg, st, testPeerID); err != nil {
		t.Fatal(err)
	}
	g := &gatewayRuntime{cfg: cfg, st: st}
	g.checkObservedIP(t.Context(), "hello_ack", "10.0.0.12")
	stubWhoami(t, func(context.Context, string) (gatewayclient.WhoamiResult, error) {
		return gatewayclient.WhoamiResult{}, errors.New("offline")
	})
	next := minimalEnv(t)
	if err := deriveSettings(t.Context(), next, st, testPeerID); err != nil {
		t.Fatal(err)
	}
	if next.WGEndpointHost != "203.0.113.5" {
		t.Errorf("Expected last public address, got %s", next.WGEndpointHost)
	}
}
