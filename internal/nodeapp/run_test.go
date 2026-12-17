package nodeapp

import (
	"strings"
	"testing"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/p2p"
	"github.com/NetSepio/erebrus/internal/store"
)

func TestStartupRequiresReadableAPICertificate(t *testing.T) {
	mnemonic, err := p2p.GenerateMnemonic()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{StateDir: t.TempDir(), Mnemonic: mnemonic, HTTPPort: "invalid", WGEndpointHost: "127.0.0.1"}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	err = st.SetSettings(t.Context(), map[string]string{
		"api_tls_cert_pem": "invalid certificate",
		"api_tls_key_pem":  "invalid key",
	})
	if closeErr := st.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(cfg); err == nil || !strings.Contains(err.Error(), "initialize node API TLS") {
		t.Fatalf("startup with unreadable certificate: %v", err)
	}
}
