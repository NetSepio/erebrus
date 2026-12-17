package gatewayclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWhoami(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/nodes/whoami" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ip":" 203.0.113.5 ","country":"IS","city":"Reykjavik"}`))
	}))
	defer srv.Close()
	got, err := Whoami(t.Context(), srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	if got != (WhoamiResult{IP: "203.0.113.5", Country: "IS", City: "Reykjavik"}) {
		t.Fatalf("whoami = %+v", got)
	}
}

func TestWhoamiOldGatewayAndBadAnswers(t *testing.T) {
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if _, err := Whoami(t.Context(), old.URL); !errors.Is(err, ErrWhoamiUnsupported) {
		t.Fatalf("old gateway: %v", err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ip":"not-an-ip"}`))
	}))
	defer bad.Close()
	if _, err := Whoami(t.Context(), bad.URL); err == nil {
		t.Fatal("accepted a non-IP answer")
	}
}

// I4: registration sends an empty access_mode when EREBRUS_ACCESS is unset
// and reads observed_ip, country and city from the response.
func TestRegisterAccessModeAndObservedFields(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	var step2 map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		if body["flow_id"] == "" {
			_, _ = w.Write([]byte(`{"flow_id":"f","message":"sign me","gateway_public_key":"aa"}`))
			return
		}
		step2 = body
		_, _ = w.Write([]byte(`{"peer_id":"12D3node","node_token":"t","node_key":"k","observed_ip":"203.0.113.5","country":"SE","city":"Stockholm"}`))
	}))
	defer srv.Close()
	for access, want := range map[string]string{"": "", "private": "private", "public": "public", "PUBLIC": "public"} {
		res, err := Register(t.Context(), RegistrationInput{
			GatewayURL: srv.URL, RegistrationToken: "tok", WalletChain: "SOLANA", Mnemonic: mnemonic,
			PeerID: "12D3node", AccessMode: access,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := step2["access_mode"]; !ok || got != want {
			t.Fatalf("access %q sent as %q (present=%v)", access, got, ok)
		}
		if res.ObservedIP != "203.0.113.5" || res.Country != "SE" || res.City != "Stockholm" || res.GatewayPublicKey != "aa" {
			t.Fatalf("result = %+v", res)
		}
	}
}

func TestRegisterErrorIsTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid registration token","code":"UNAUTHORIZED"}`))
	}))
	defer srv.Close()
	_, err := Register(t.Context(), RegistrationInput{GatewayURL: srv.URL, RegistrationToken: "bad", WalletChain: "SOLANA",
		Mnemonic: "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", PeerID: "p"})
	var re *RegisterError
	if !errors.As(err, &re) || re.Status != 401 || !re.Permanent() || !strings.Contains(err.Error(), "invalid registration token") {
		t.Fatalf("err = %v", err)
	}
}
