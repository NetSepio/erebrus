package apitls

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/store"
)

// serve starts the API handler on a split listener. plain overrides the
// loopback test so a test on 127.0.0.1 can exercise the TLS side.
func serve(t *testing.T, plain func(net.Addr) bool) (addr, pin string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cert, pin, err := LoadOrCreate(context.Background(), st, "node.example")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	split := Split(ln, ServerConfig(cert)).(*splitListener)
	split.plain = plain
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(split) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), pin
}

// pinnedClient trusts only a leaf whose SPKI hash matches pin, the way the
// gateway calls the node.
func pinnedClient(pin string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, // replaced by the pin check below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if hex.EncodeToString(sum[:]) != pin {
				return errors.New("pin mismatch")
			}
			return nil
		},
	}}}
}

func TestPinnedClientNegotiatesHybridGroup(t *testing.T) {
	addr, pin := serve(t, func(net.Addr) bool { return false })
	if len(pin) != 64 || strings.ToLower(pin) != pin {
		t.Fatalf("pin %q is not lowercase hex SHA-256", pin)
	}
	resp, err := pinnedClient(pin).Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 || resp.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("negotiated %+v", resp.TLS)
	}

	// A wrong pin fails closed.
	wrong := strings.Repeat("0", 64)
	if _, err := pinnedClient(wrong).Get("https://" + addr + "/"); err == nil {
		t.Fatal("wrong pin accepted")
	}

	// A classical-only client still connects.
	classical := pinnedClient(pin)
	classical.Transport.(*http.Transport).TLSClientConfig.CurvePreferences = []tls.CurveID{tls.X25519}
	resp, err = classical.Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.TLS.CurveID != tls.X25519 {
		t.Fatalf("classical client negotiated %v", resp.TLS.CurveID)
	}
}

func TestPlainHTTPFromNonLoopbackIsRefused(t *testing.T) {
	addr, _ := serve(t, func(net.Addr) bool { return false })
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/")
	if err != nil {
		return // connection refused or reset is also a refusal
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || string(body) == "ok" {
		t.Fatalf("plain HTTP served: %d %q", resp.StatusCode, body)
	}
}

func TestLoopbackStaysPlainHTTP(t *testing.T) {
	addr, _ := serve(t, IsLoopback)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); string(body) != "ok" || resp.TLS != nil {
		t.Fatalf("loopback got %q", body)
	}
}

func TestCertificatePersists(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, first, err := LoadOrCreate(ctx, st, "")
	if err != nil {
		t.Fatal(err)
	}
	_, again, err := LoadOrCreate(ctx, st, "")
	if err != nil || again != first {
		t.Fatalf("pin changed: %s != %s (%v)", again, first, err)
	}
	if hys, _ := st.GetSetting(ctx, "stealth_hysteria2_cert_pem"); hys != "" {
		t.Fatal("API certificate written to the Hysteria2 key")
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:9080":        true,
		"127.8.9.10:1":          true,
		"[::1]:9080":            true,
		"[::ffff:127.0.0.1]:80": true,
		"172.17.0.1:5555":       false,
		"203.0.113.10:443":      false,
		"[2001:db8::1]:80":      false,
	} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := IsLoopback(tcp); got != want {
			t.Errorf("%s: loopback = %v", addr, got)
		}
	}
}
