// Package apitls serves the node API over TLS 1.3 to every non-loopback caller
// while loopback callers (the container healthcheck and `erebrus status`) keep
// plain HTTP, on one socket. The certificate is self-signed and the gateway
// pins its SubjectPublicKeyInfo hash, which the node advertises in
// capabilities.pq.api_tls_spki_sha256 (closes security-audit finding F3).
package apitls

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"strings"

	"github.com/NetSepio/erebrus/internal/stealth"
)

// Settings keys. Separate from the Hysteria2 certificate on purpose.
const (
	keyCert = "api_tls_cert_pem"
	keyKey  = "api_tls_key_pem"
)

const commonName = "erebrus-node-api"

// Settings is the node_settings subset this package needs.
type Settings interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSettings(ctx context.Context, values map[string]string) error
}

// LoadOrCreate returns the API certificate, creating and persisting it on
// first use, and the lowercase hex SHA-256 of its SubjectPublicKeyInfo.
// host, when set, is a DNS name or IP placed on the certificate so operators
// connecting to that address do not also fail hostname checks. The gateway
// pins the SPKI and does not rely on the name. An existing certificate is
// left as stored.
func LoadOrCreate(ctx context.Context, st Settings, host string) (tls.Certificate, string, error) {
	certPEM, err := st.GetSetting(ctx, keyCert)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	keyPEM, err := st.GetSetting(ctx, keyKey)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if certPEM == "" || keyPEM == "" {
		if certPEM, keyPEM, err = stealth.GenerateSelfSigned(commonName, certificateNames(host)...); err != nil {
			return tls.Certificate{}, "", err
		}
		if err := st.SetSettings(ctx, map[string]string{keyCert: certPEM, keyKey: keyPEM}); err != nil {
			return tls.Certificate{}, "", err
		}
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return tls.Certificate{}, "", errors.New("stored API certificate is unreadable")
	}
	if cert.Leaf == nil {
		if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
			return tls.Certificate{}, "", err
		}
	}
	return cert, SPKISHA256(cert.Leaf), nil
}

func certificateNames(host string) []string {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		return nil
	}
	return []string{host}
}

// SPKISHA256 is the pin: lowercase hex SHA-256 of the certificate's
// SubjectPublicKeyInfo.
func SPKISHA256(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// ServerConfig is TLS 1.3 only with Go's default key exchanges, which put
// X25519MLKEM768 first. CurvePreferences is deliberately left unset.
func ServerConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"http/1.1"},
		VerifyConnection: func(cs tls.ConnectionState) error {
			// Runs once per handshake, so once per connection.
			slog.Debug("node API TLS handshake", "group", cs.CurveID.String())
			return nil
		},
	}
}

// Split wraps ln so connections from a loopback address are served as plain
// HTTP and every other connection is wrapped in TLS with cfg. It decides by
// address only and never inspects the bytes. A plain HTTP request from a
// non-loopback address fails the TLS handshake and is refused.
func Split(ln net.Listener, cfg *tls.Config) net.Listener {
	return &splitListener{Listener: ln, cfg: cfg, plain: IsLoopback}
}

type splitListener struct {
	net.Listener
	cfg   *tls.Config
	plain func(net.Addr) bool
}

func (l *splitListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.plain(c.RemoteAddr()) {
		return c, nil
	}
	// The handshake runs later in net/http's per-connection goroutine.
	return tls.Server(c, l.cfg), nil
}

// IsLoopback reports whether addr is a loopback TCP address (127.0.0.0/8, ::1
// or an IPv4-mapped loopback address).
func IsLoopback(addr net.Addr) bool {
	switch a := addr.(type) {
	case *net.TCPAddr:
		return a.IP.IsLoopback()
	default:
		host, _, err := net.SplitHostPort(addr.String())
		if err != nil {
			return false
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
}
