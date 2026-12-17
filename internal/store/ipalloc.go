package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
)

// ErrSubnetExhausted is returned when no free address remains.
var ErrSubnetExhausted = errors.New("wireguard subnet exhausted")

// txAllocateIP finds the lowest free host address in subnet (CIDR with the
// server address as host bits, e.g. "100.64.0.1/24") not already assigned to a
// peer, and returns it as a /32 CIDR. Runs inside the caller's transaction so
// the read-then-insert is atomic against concurrent provisioning.
//
// The subnet's own host address (the server), the network address, the
// broadcast address, and .0/.255 hosts are reserved.
func txAllocateIP(ctx context.Context, tx *sql.Tx, subnet string) (string, error) {
	ipnet, err := netcidr.ParseIPv4Subnet(subnet)
	if err != nil {
		return "", err
	}
	serverIP, _, err := net.ParseCIDR(subnet)
	if err != nil {
		return "", err
	}

	reserved := map[string]struct{}{}
	reserved[ipnet.IP.String()] = struct{}{}
	reserved[broadcastAddr(ipnet).String()] = struct{}{}
	reserved[serverIP.String()] = struct{}{}

	rows, err := tx.QueryContext(ctx, `SELECT wg_allowed_ip FROM peers`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var cidr string
		if err := rows.Scan(&cidr); err != nil {
			return "", err
		}
		if ip, _, err := net.ParseCIDR(cidr); err == nil {
			reserved[ip.String()] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	for ip := cloneIP(ipnet.IP.Mask(ipnet.Mask)); ipnet.Contains(ip); incIP(ip) {
		addr := ip.String()
		if _, taken := reserved[addr]; taken {
			continue
		}
		if netcidr.SkipIPv4Host(ip) {
			continue
		}
		return addr + "/32", nil
	}
	return txReclaimExpiredIP(ctx, tx, ipnet)
}

// txReclaimExpiredIP frees the address of the peer that expired longest ago,
// deleting its row, when the pool has no unused address left. An expired peer
// has no tunnel; the gateway provisions it again if it is renewed.
func txReclaimExpiredIP(ctx context.Context, tx *sql.Tx, ipnet *net.IPNet) (string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, wg_allowed_ip FROM peers WHERE expires_at > 0 AND expires_at <= ? ORDER BY expires_at ASC`,
		time.Now().Unix())
	if err != nil {
		return "", err
	}
	var id, addr string
	for rows.Next() {
		var cidr string
		if err := rows.Scan(&id, &cidr); err != nil {
			rows.Close()
			return "", err
		}
		if ip, _, err := net.ParseCIDR(cidr); err == nil && ipnet.Contains(ip) && !netcidr.SkipIPv4Host(ip) {
			addr = ip.String() + "/32"
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if addr == "" {
		return "", ErrSubnetExhausted
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM peers WHERE id = ?`, id); err != nil {
		return "", err
	}
	slog.Info("reclaimed the address of an expired peer", "peer", id, "addr", addr)
	return addr, nil
}

func cloneIP(ip net.IP) net.IP {
	out := make(net.IP, len(ip))
	copy(out, ip)
	return out
}

func incIP(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]++
		if ip[j] > 0 {
			break
		}
	}
}

func broadcastAddr(n *net.IPNet) net.IP {
	var b net.IP
	if len(n.IP) == 4 {
		b = net.ParseIP("0.0.0.0").To4()
	} else {
		b = net.ParseIP("::")
	}
	for i := 0; i < len(n.IP); i++ {
		b[i] = n.IP[i] | ^n.Mask[i]
	}
	return b
}
