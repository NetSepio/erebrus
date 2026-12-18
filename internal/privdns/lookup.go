// Package privdns answers private names under erebrus.internal from the
// records the node holds for its private networks. It does not listen and
// it never asks an upstream resolver.
package privdns

import (
	"errors"
	"net"
	"strings"
)

// Zone is the private suffix. Every name under it is answered by the node
// and never forwarded.
const Zone = "erebrus.internal"

var (
	// ErrNotFound is a name outside Zone. The caller resolves it the way it
	// resolves any public name.
	ErrNotFound = errors.New("not a private name")
	// ErrNoName is a name inside Zone that has no answer for this requester:
	// it does not exist, or the requester may not resolve it. The two cases
	// are deliberately the same error, so a name cannot be probed.
	ErrNoName = errors.New("private name does not exist")
)

// Record is one private name. Allowed lists the tunnel addresses that may
// resolve it.
type Record struct {
	Address net.IP
	Allowed []net.IP
}

// Table maps a lower-case fully qualified name, without the trailing dot,
// to its record.
type Table map[string]Record

// Add stores a record. A name outside Zone, a malformed name, a loopback or
// unspecified address, and a name already present are ignored; it reports
// whether the record was stored.
func (t Table) Add(name string, addr net.IP, allowed []net.IP) bool {
	n, ok := normalize(name)
	if !ok || !InZone(n) || n == Zone || addr == nil || addr.IsLoopback() || addr.IsUnspecified() {
		return false
	}
	if _, dup := t[n]; dup {
		return false
	}
	t[n] = Record{Address: addr, Allowed: allowed}
	return true
}

// InZoneName reports whether name is Zone or under it, before the name is
// checked for a shape that can be stored. A malformed name in the zone is
// still the zone: the caller must not forward it.
func InZoneName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".")
	return n == Zone || strings.HasSuffix(n, "."+Zone)
}

// Lookup returns the address for name when requester may resolve it.
// requester is the client's address, with or without a port.
func (t Table) Lookup(name, requester string) (net.IP, error) {
	if !InZoneName(name) {
		return nil, ErrNotFound
	}
	n, ok := normalize(name)
	if !ok || !InZone(n) {
		return nil, ErrNoName
	}
	rec, ok := t[n]
	if !ok {
		return nil, ErrNoName
	}
	ip := requesterIP(requester)
	if ip == nil {
		return nil, ErrNoName
	}
	for _, a := range rec.Allowed {
		if a.Equal(ip) {
			return rec.Address, nil
		}
	}
	return nil, ErrNoName
}

// InZone reports whether a normalized name is Zone or under it.
func InZone(name string) bool {
	return name == Zone || strings.HasSuffix(name, "."+Zone)
}

func normalize(name string) (string, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".")
	if n == "" || len(n) > 253 || strings.Contains(n, "..") {
		return "", false
	}
	return n, true
}

func requesterIP(raw string) net.IP {
	raw = strings.TrimSpace(raw)
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	return net.ParseIP(strings.Trim(raw, "[]"))
}
