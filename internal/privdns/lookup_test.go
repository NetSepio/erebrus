package privdns

import (
	"errors"
	"net"
	"testing"
)

func ip(s string) net.IP { return net.ParseIP(s) }

func table(t *testing.T) Table {
	t.Helper()
	tb := Table{}
	if !tb.Add("Printer.Lab.erebrus.internal.", ip("10.0.0.5"), []net.IP{ip("10.0.0.5"), ip("10.0.0.7")}) {
		t.Fatal("record was not stored")
	}
	return tb
}

func TestLookupAnswersAllowedRequester(t *testing.T) {
	tb := table(t)
	for _, requester := range []string{"10.0.0.7", "10.0.0.7:53124", "10.0.0.5:9"} {
		got, err := tb.Lookup("printer.lab.erebrus.internal.", requester)
		if err != nil || !got.Equal(ip("10.0.0.5")) {
			t.Fatalf("Lookup from %s = %v, %v", requester, got, err)
		}
	}
	if got, err := tb.Lookup("PRINTER.lab.EREBRUS.internal", "10.0.0.7"); err != nil || !got.Equal(ip("10.0.0.5")) {
		t.Fatalf("case-insensitive Lookup = %v, %v", got, err)
	}
}

// A miss and a requester without access get the same error, so a name
// cannot be probed for existence.
func TestLookupHidesNamesFromOthers(t *testing.T) {
	tb := table(t)
	cases := []struct{ name, requester string }{
		{"printer.lab.erebrus.internal", "10.0.0.9"},
		{"printer.lab.erebrus.internal", ""},
		{"printer.lab.erebrus.internal", "not-an-address"},
		{"nothing.lab.erebrus.internal", "10.0.0.7"},
		{"lab.erebrus.internal", "10.0.0.7"},
		{"erebrus.internal", "10.0.0.7"},
		{"a.b.c.erebrus.internal", "10.0.0.7"},
	}
	for _, c := range cases {
		if _, err := tb.Lookup(c.name, c.requester); !errors.Is(err, ErrNoName) {
			t.Errorf("Lookup(%q, %q) err = %v, want ErrNoName", c.name, c.requester, err)
		}
	}
}

// Public names are never claimed, including ones that only contain ".local"
// or the zone as a substring.
func TestLookupLeavesPublicNamesAlone(t *testing.T) {
	tb := table(t)
	for _, name := range []string{
		"example.com", "www.localbitcoins.com", "api.localhost.run", "printer.local",
		"erebrus.internal.example.com", "noterebrus.internal", "internal", "", "a..b",
	} {
		if _, err := tb.Lookup(name, "10.0.0.7"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Lookup(%q) err = %v, want ErrNotFound", name, err)
		}
	}
	// A broken name inside the zone is still the zone. Forwarding it would
	// publish the name.
	if _, err := tb.Lookup("vpn..lab.erebrus.internal", "10.0.0.7"); !errors.Is(err, ErrNoName) {
		t.Fatalf("malformed in-zone name err = %v, want ErrNoName", err)
	}
}

func TestAddRefusesUnsafeRecords(t *testing.T) {
	tb := Table{}
	allowed := []net.IP{ip("10.0.0.7")}
	for name, addr := range map[string]net.IP{
		"a.lab.erebrus.internal":  ip("127.0.0.1"),
		"b.lab.erebrus.internal":  ip("::1"),
		"c.lab.erebrus.internal":  ip("0.0.0.0"),
		"d.lab.erebrus.internal":  nil,
		"erebrus.internal":        ip("10.0.0.5"),
		"printer.lab.example.com": ip("10.0.0.5"),
	} {
		if tb.Add(name, addr, allowed) {
			t.Errorf("Add(%q, %v) stored the record", name, addr)
		}
	}
	if !tb.Add("e.lab.erebrus.internal", ip("10.0.0.5"), allowed) {
		t.Fatal("valid record refused")
	}
	if tb.Add("e.lab.erebrus.internal", ip("10.0.0.6"), allowed) {
		t.Fatal("a second record replaced the first")
	}
}
