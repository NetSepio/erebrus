package gatewayclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type pqSnapshot struct{ recipient string }

func (p *pqSnapshot) BuildHello(nodeID string) Hello {
	return Hello{NodeID: nodeID, Capabilities: Capabilities{PQ: &PQCapability{
		V: 1, PSKRecipient: p.recipient, PSKRecipientSig: "c2ln", APITLSSPKISHA256: strings.Repeat("ab", 32),
	}}}
}
func (p *pqSnapshot) BuildHeartbeat(string) Heartbeat { return Heartbeat{} }
func (p *pqSnapshot) BuildUsageReport() UsageReport   { return UsageReport{} }

func TestPQFieldsOnTheWire(t *testing.T) {
	frame, err := wrap(TypeHello, (&pqSnapshot{recipient: "age1pq1xyz"}).BuildHello("node"))
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(frame, &env); err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Capabilities struct {
			PQ map[string]any `json:"pq"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(env.Data, &raw); err != nil {
		t.Fatal(err)
	}
	pq := raw.Capabilities.PQ
	if pq["v"] != float64(1) || pq["psk_recipient"] != "age1pq1xyz" || pq["psk_recipient_sig"] != "c2ln" || len(pq["api_tls_spki_sha256"].(string)) != 64 {
		t.Fatalf("capabilities.pq = %v", pq)
	}

	// Pin only: the recipient fields are omitted, not sent empty.
	b, _ := json.Marshal(Capabilities{PQ: &PQCapability{V: 1, APITLSSPKISHA256: "ab"}})
	if strings.Contains(string(b), "psk_recipient") {
		t.Fatalf("pin-only capability = %s", b)
	}
	// Older nodes: no pq object at all.
	b, _ = json.Marshal(Capabilities{AccessMode: "public"})
	if strings.Contains(string(b), `"pq"`) {
		t.Fatalf("capability without PQ = %s", b)
	}

	pqPeers := 3
	hb, _ := json.Marshal(Heartbeat{Load: Load{WGPeersPQ: &pqPeers}})
	if !strings.Contains(string(hb), `"wg_peers_pq":3`) {
		t.Fatalf("heartbeat = %s", hb)
	}
}

func TestRequestHelloResendsOnOpenConnection(t *testing.T) {
	client, server := wsPair(t)
	snap := &pqSnapshot{recipient: "age1pq1first"}
	c := New("http://gateway", "node", "token", snap, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.writePump(ctx, client) }()

	snap.recipient = "age1pq1rotated"
	c.RequestHello()
	env := readFrame(t, server)
	if env.Type != TypeHello || !strings.Contains(string(env.Data), "age1pq1rotated") {
		t.Fatalf("got %s %s", env.Type, env.Data)
	}
	cancel()
	<-done
}
