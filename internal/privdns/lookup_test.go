package privdns

import (
	"encoding/json"
	"errors"
	"testing"
)

func labSnapshot() Snapshot {
	return Snapshot{
		NetworkID: "net-1",
		DNSSuffix: "lab.erebrus.internal",
		Version:   4,
		Members: []Member{{
			DNSLabel:      "laptop",
			DNSName:       "laptop.lab.erebrus.internal",
			TunnelAddress: "100.96.4.2/32",
		}},
		Services: []Service{{
			DNSLabel: "ollama",
			DNSName:  "ollama.lab.erebrus.internal",
			Endpoint: "100.96.4.5",
		}},
	}
}

func TestLookupHit(t *testing.T) {
	s := labSnapshot()
	for _, name := range []string{
		"ollama.lab.erebrus.internal",
		"Ollama.Lab.Erebrus.Internal.",
	} {
		addr, err := s.Lookup(name, "100.96.4.2/32")
		if err != nil || addr != "100.96.4.5" {
			t.Fatalf("Lookup(%q) = %q, %v", name, addr, err)
		}
	}
	addr, err := s.Lookup("laptop.lab.erebrus.internal", "100.96.4.2")
	if err != nil || addr != "100.96.4.2" {
		t.Fatalf("member Lookup = %q, %v", addr, err)
	}

	byLabel := s
	byLabel.DNSSuffix = ""
	byLabel.DNSLabel = "lab"
	addr, err = byLabel.Lookup("ollama.lab.erebrus.internal", "100.96.4.2/32")
	if err != nil || addr != "100.96.4.5" {
		t.Fatalf("label-only Lookup = %q, %v", addr, err)
	}
}

func TestLookupMiss(t *testing.T) {
	s := labSnapshot()
	for _, name := range []string{
		"example.com",
		"example.com.",
		"missing.lab.erebrus.internal",
		"ollama.other.erebrus.internal",
		"extra.ollama.lab.erebrus.internal",
		"lab.erebrus.internal",
	} {
		addr, err := s.Lookup(name, "100.96.4.2/32")
		if addr != "" || !errors.Is(err, ErrNotFound) {
			t.Fatalf("Lookup(%q) = %q, %v; want not found and no address", name, addr, err)
		}
	}
	addr, err := s.Lookup("example.com", "203.0.113.9/32")
	if addr != "" || !errors.Is(err, ErrNotFound) {
		t.Fatalf("public name for a non-member = %q, %v", addr, err)
	}
	localNet := Snapshot{DNSSuffix: "foo.local", Members: s.Members}
	addr, err = localNet.Lookup("example.com", "100.96.4.2/32")
	if addr != "" || !errors.Is(err, ErrNotFound) {
		t.Fatalf(".local snapshot captured a public name: %q, %v", addr, err)
	}
}

func TestLookupNonMember(t *testing.T) {
	addr, err := labSnapshot().Lookup("ollama.lab.erebrus.internal", "100.96.4.9/32")
	if addr != "" || !errors.Is(err, ErrNotMember) {
		t.Fatalf("non-member = %q, %v", addr, err)
	}
	addr, err = labSnapshot().Lookup("laptop.lab.erebrus.internal", "")
	if addr != "" || !errors.Is(err, ErrNotMember) {
		t.Fatalf("empty requester = %q, %v", addr, err)
	}
}

func TestLookupLoopback(t *testing.T) {
	for _, endpoint := range []string{"127.0.0.1", "127.0.0.1:11434", "::1", "[::1]:80", "127.0.0.1/32", "::1/128"} {
		s := labSnapshot()
		s.Services[0].Endpoint = endpoint
		addr, err := s.Lookup("ollama.lab.erebrus.internal", "100.96.4.2/32")
		if addr != "" || !errors.Is(err, ErrLoopback) {
			t.Fatalf("endpoint %q = %q, %v", endpoint, addr, err)
		}
		if addr == "127.0.0.1" || addr == "::1" {
			t.Fatalf("loopback address returned for %q", endpoint)
		}
	}
	s := labSnapshot()
	s.Members[0].TunnelAddress = "127.0.0.1/32"
	s.Members[0].Address = ""
	addr, err := s.Lookup("laptop.lab.erebrus.internal", "127.0.0.1/32")
	if addr != "" || !errors.Is(err, ErrLoopback) {
		t.Fatalf("member loopback = %q, %v", addr, err)
	}
}

func TestLookupRejectsLocal(t *testing.T) {
	s := labSnapshot()
	for _, name := range []string{"printer.local", "printer.local.", "foo.LOCAL", "local"} {
		addr, err := s.Lookup(name, "100.96.4.2/32")
		if addr != "" || !errors.Is(err, ErrLocal) {
			t.Fatalf("Lookup(%q) = %q, %v", name, addr, err)
		}
	}
	s.Services[0].Endpoint = "printer.local"
	addr, err := s.Lookup("ollama.lab.erebrus.internal", "100.96.4.2/32")
	if addr != "" || !errors.Is(err, ErrLocal) {
		t.Fatalf("local endpoint = %q, %v", addr, err)
	}
}

func TestLookupReadsSyncSnapshot(t *testing.T) {
	const raw = `{
		"network_id": "net-1",
		"version": 4,
		"dns_suffix": "lab.erebrus.internal",
		"members": [{"dns_label": "laptop", "tunnel_address": "100.96.4.2/32"}],
		"services": [{"dns_label": "ollama", "endpoint": "100.96.4.5:11434"}]
	}`
	var s Snapshot
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	addr, err := s.Lookup("ollama.lab.erebrus.internal", "100.96.4.2/32")
	if err != nil || addr != "100.96.4.5" {
		t.Fatalf("sync snapshot Lookup = %q, %v", addr, err)
	}
}
