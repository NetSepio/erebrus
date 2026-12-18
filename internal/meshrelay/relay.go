// Package meshrelay forwards opaque datagrams between enrolled members.
// The payload is not decrypted. Listen stays off unless EREBRUS_MESH_RELAY
// is exactly "1" and mesh admission is enabled.
package meshrelay

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"github.com/NetSepio/erebrus/internal/networkpolicy"
)

const (
	envMeshRelay    = "EREBRUS_MESH_RELAY"
	datagramVersion = 1
	destKeyLen      = 32

	// Drop reasons from Forward. An empty reason means the payload was forwarded.
	DropShortPacket   = "short packet"
	DropVersion       = "unsupported version"
	DropEmptyPayload  = "empty payload"
	DropUnknownSource = "unknown source"
	DropUnknownDest   = "unknown destination"
	DropNoTable       = "no table"
)

var errDisabled = errors.New("mesh relay: disabled")

// Table routes enrolled member addresses and destination public keys.
// It is built only from a customer admission snapshot.
type Table struct {
	byAddr map[string]member
	byKey  map[[destKeyLen]byte]member
}

type member struct {
	address string
	key     [destKeyLen]byte
}

// NewTable enrolls members from a validated admission snapshot.
// A private_key, pre_shared_key, or mnemonic field is a hard error and
// produces no table, so Forward sends nothing.
func NewTable(s networkpolicy.AdmissionSnapshot, nowUnix int64) (*Table, error) {
	if err := networkpolicy.ValidateAdmissionSnapshot(s, nowUnix); err != nil {
		return nil, err
	}
	t := &Table{
		byAddr: make(map[string]member, len(s.Grants)),
		byKey:  make(map[[destKeyLen]byte]member, len(s.Grants)),
	}
	for _, g := range s.Grants {
		if g.Address == "" {
			return nil, errors.New("admission snapshot: member address is empty")
		}
		if _, ok := t.byAddr[g.Address]; ok {
			return nil, errors.New("admission snapshot: duplicate member address")
		}
		var key [destKeyLen]byte
		copy(key[:], g.PeerPublicKey)
		m := member{address: g.Address, key: key}
		t.byAddr[g.Address] = m
		t.byKey[key] = m
	}
	return t, nil
}

// Forward returns the destination member address and the opaque payload.
// A non-empty reason means the datagram was dropped and nothing is returned.
// The payload is copied unchanged and is not decrypted.
func Forward(table *Table, packet []byte, sourceAddr string) (dest string, payload []byte, reason string) {
	if table == nil {
		return "", nil, DropNoTable
	}
	key, body, reason := parseDatagram(packet)
	if reason != "" {
		return "", nil, reason
	}
	if _, ok := table.byAddr[sourceAddr]; !ok {
		return "", nil, DropUnknownSource
	}
	var destKey [destKeyLen]byte
	copy(destKey[:], key)
	dst, ok := table.byKey[destKey]
	if !ok {
		return "", nil, DropUnknownDest
	}
	out := make([]byte, len(body))
	copy(out, body)
	return dst.address, out, ""
}

func parseDatagram(packet []byte) (key, payload []byte, reason string) {
	if len(packet) == 0 {
		return nil, nil, DropShortPacket
	}
	if packet[0] != datagramVersion {
		return nil, nil, DropVersion
	}
	if len(packet) < 1+destKeyLen {
		return nil, nil, DropShortPacket
	}
	payload = packet[1+destKeyLen:]
	if len(payload) == 0 {
		return nil, nil, DropEmptyPayload
	}
	return packet[1 : 1+destKeyLen], payload, ""
}

func relayEnabled() bool {
	return os.Getenv(envMeshRelay) == "1" && networkpolicy.MeshAdmissionEnabled()
}

// Listen relays datagrams on addr. When the relay is disabled it returns
// before binding.
func Listen(ctx context.Context, addr string) error {
	if !relayEnabled() {
		return errDisabled
	}
	if ctx == nil {
		return errors.New("mesh relay: nil context")
	}
	snap, ok := networkpolicy.InstalledAdmissionSnapshot()
	if !ok {
		return errDisabled
	}
	table, err := NewTable(snap, time.Now().Unix())
	if err != nil {
		return err
	}
	return serve(ctx, addr, table)
}

func serve(ctx context.Context, addr string, table *Table) error {
	pc, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp", addr)
	if err != nil {
		return err
	}
	defer pc.Close()
	stop := context.AfterFunc(ctx, func() { _ = pc.Close() })
	defer stop()

	buf := make([]byte, 65535)
	for {
		n, src, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if src == nil {
			continue
		}
		dest, payload, reason := Forward(table, buf[:n], src.String())
		if reason != "" || dest == "" || len(payload) == 0 {
			continue
		}
		udpAddr, err := net.ResolveUDPAddr("udp", dest)
		if err != nil {
			continue
		}
		_, _ = pc.WriteTo(payload, udpAddr)
	}
}
