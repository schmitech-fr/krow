package oidc_test

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/oidc"
)

// A provider behind an internal CA: the case KROW_OIDC_CA_FILE exists for.
//
// httptest.NewTLSServer signs its certificate with a CA of its own that no system trusts, which is
// exactly an internal Keycloak as krow sees it. Discovery and the token exchange both go to it, so a
// successful sign-in proves the one client carries the CA to both calls.

func newTLSStub(t *testing.T) *stubProvider {
	t.Helper()
	s := newStub(t)
	// Same handlers, served over TLS instead: the plain server's URL would be loopback http, which
	// requireHTTPS permits and which would test nothing here.
	s.server.Close()
	tlsServer := httptest.NewUnstartedServer(s.server.Config.Handler)
	tlsServer.StartTLS()
	s.server = tlsServer
	t.Cleanup(tlsServer.Close)
	return s
}

func writeCA(t *testing.T, s *stubProvider) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.crt")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.server.Certificate().Raw})
	if err := os.WriteFile(path, block, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func tlsConfig(s *stubProvider, caFile string) oidc.Config {
	return oidc.Config{
		Issuer:       s.server.URL,
		ClientID:     "krow",
		ClientSecret: "s3cret",
		RedirectURL:  "https://krow.example.com/login/sso/callback",
		CAFile:       caFile,
	}
}

func TestAnInternalCAIsRefusedWithoutTheCAFile(t *testing.T) {
	s := newTLSStub(t)
	_, err := oidc.Discover(t.Context(), tlsConfig(s, ""))
	if err == nil {
		t.Fatal("discovery trusted a certificate signed by a CA nobody configured")
	}
	if !strings.Contains(err.Error(), "certificate") {
		t.Errorf("the refusal does not say it is the certificate: %v", err)
	}
}

func TestTheCAFileIsTrustedForDiscoveryAndTheExchange(t *testing.T) {
	s := newTLSStub(t)
	p, err := oidc.Discover(t.Context(), tlsConfig(s, writeCA(t, s)))
	if err != nil {
		t.Fatalf("discovery with the CA file: %v", err)
	}
	start, err := p.AuthCodeURL()
	if err != nil {
		t.Fatal(err)
	}
	s.claims = validClaims(s, start.Nonce)
	claims, err := p.Exchange(t.Context(), "the-code", start)
	if err != nil {
		t.Fatalf("the token exchange did not trust the CA discovery did: %v", err)
	}
	if claims.Subject != "8f2c-uuid" {
		t.Errorf("subject = %q", claims.Subject)
	}
}

// A file that cannot be read, or that holds no certificate, fails startup and names itself. Ignoring
// it would leave the system roots alone, and the operator would chase "unknown authority" against a
// file they believe is in use.
func TestACAFileThatCannotBeUsedNamesTheFile(t *testing.T) {
	s := newTLSStub(t)
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "key.der")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing": filepath.Join(dir, "absent.crt"),
		"not pem": notPEM,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := oidc.Discover(t.Context(), tlsConfig(s, path))
			if err == nil {
				t.Fatal("an unusable CA file was accepted")
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "KROW_OIDC_CA_FILE") {
				t.Errorf("the error names neither the file nor the variable: %v", err)
			}
		})
	}
}

func TestACAFileBesideAnInjectedClientIsRefused(t *testing.T) {
	s := newTLSStub(t)
	cfg := tlsConfig(s, writeCA(t, s))
	cfg.HTTPClient = &http.Client{}
	if _, err := oidc.Discover(t.Context(), cfg); err == nil {
		t.Fatal("a CA file that would be ignored was accepted")
	}
}
