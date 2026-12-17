package nodeapp

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestStatusShowsDerivedSettingsAndProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
  "access_mode": "public",
  "readiness": {"ok": true, "checks": []},
  "derived": [
    {"key": "WG_ENDPOINT_HOST", "value": "203.0.113.7", "source": "gateway whoami"},
    {"key": "REGION", "value": "IS", "source": "gateway geoip"}
  ],
  "probe": {"ok": false, "error": "handshake_timeout", "hint": "open 51820/udp", "checked_at": "2026-12-17T10:00:00Z"}
}`)
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("HTTP_PORT", port)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	runErr := runStatusCLI(nil)
	os.Stdout = stdout
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatal(runErr)
	}
	for _, want := range []string{
		"WG_ENDPOINT_HOST=203.0.113.7 (gateway whoami)",
		"REGION=IS (gateway geoip)",
		"Gateway probe: FAIL handshake_timeout",
		"open 51820/udp",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("status output lacks %q:\n%s", want, out)
		}
	}
}
